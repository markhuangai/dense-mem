import { guardSeedVerification, reserveHeadingStartup, verifyHeadingRole } from "./heading-admission.mjs";
import { buildBootableSeed, dumpSeed, postgresImage, sealSeed } from "../../../.github/scripts/evaluation-seeds.mjs";
import { docker as workflowDocker, seedSecrets, waitForServer } from "./workflow.mjs";
import assert from "node:assert/strict";
import { createHash, randomUUID } from "node:crypto";
import fs from "node:fs";
import { createServer } from "node:http";
import os from "node:os";
import path from "node:path";
import { spawn, spawnSync } from "node:child_process";
import { once } from "node:events";
import test from "node:test";
import { setTimeout as delay } from "node:timers/promises";
import { requireRunner } from "../../../.github/scripts/evaluation-policy.mjs";
import { cleanup, location, main, prepareFixtureSeed, runBinary, saveRuntimeJSON, setup } from "./workflow.mjs";

const image = "busybox:1.37.0-musl";
const ownershipLabel = "io.dense-mem.eval.run";

function docker(...args) {
  const result = spawnSync("docker", args, { encoding: "utf8", timeout: 120_000 });
  assert.equal(result.status, 0, `Docker ${args[0]} failed (${result.signal || result.status})`);
  return result.stdout.trim();
}

function exists(kind, name) {
  const args = [kind, "ls", ...(kind === "container" ? ["--all"] : []), "--format", kind === "container" ? "{{.Names}}" : "{{.Name}}"];
  return docker(...args).split("\n").includes(name);
}

function scope(t, foreign = false, local = false) {
  const dataset = `cleanup_${randomUUID().replaceAll("-", "")}`;
  const seedBuildID = `local-${randomUUID().replaceAll("-", "")}`;
  const env = local ? { EVAL_MODE: "live", EVAL_DATASET: dataset, EVAL_LOCAL_SEED_ID: seedBuildID, EVAL_LOCAL_SEED_ROOT: os.tmpdir() }
    : { ...process.env, EVAL_MODE: "fixtures", EVAL_DATASET: dataset };
  const { runID, directory, checkpointFile } = location(env);
  const prefix = `densemem-eval-${runID}`;
  const container = `${prefix}-server`;
  const network = `${prefix}-network`;
  const volume = `${prefix}-postgres`;
  const owner = foreign ? `foreign-${runID}` : runID;
  fs.mkdirSync(directory, { mode: 0o700 });
  t.after(() => {
    if (exists("container", container)) {
      assert.equal(JSON.parse(docker("container", "inspect", container))[0].Config.Labels[ownershipLabel], owner);
      docker("container", "rm", "--force", "--volumes", container);
    }
    for (const [kind, name] of [["network", network], ["volume", volume]]) {
      if (!exists(kind, name)) continue;
      assert.equal(JSON.parse(docker(kind, "inspect", name))[0].Labels[ownershipLabel], runID);
      docker(kind, "rm", name);
    }
    fs.rmSync(directory, { recursive: true });
  });
  docker("network", "create", "--label", `${ownershipLabel}=${runID}`, network);
  docker("volume", "create", "--label", `${ownershipLabel}=${runID}`, volume);
  docker("run", "--detach", "--name", container, "--label", `${ownershipLabel}=${owner}`, "--network", network,
    "--mount", `type=volume,source=${volume},target=/owned`, image, "sh", "-c",
    local ? "trap 'exit 0' TERM; while :; do sleep 1; done" : 'trap "" TERM; echo ready; while :; do sleep 1; done');
  const state = { runID, containers: [container], network, volume, environment: { EVAL_API_KEY: randomUUID() } };
  fs.writeFileSync(path.join(directory, "runtime.json"), JSON.stringify(state), { mode: 0o600 });
  for (const file of ["server.env", "postgres.env"]) fs.writeFileSync(path.join(directory, file), "private fixture configuration", { mode: 0o600 });
  return { env, runID, directory, container, network, volume, checkpointFile };
}

test("owned cleanup bounds an unresponsive instance and removes only its runtime", { timeout: 180_000 }, async (t) => {
  requireRunner(process.env);
  docker("image", "pull", image);
  const runtime = scope(t);
  const deadline = Date.now() + 10_000;
  while (!docker("container", "logs", runtime.container).includes("ready")) {
    assert.ok(Date.now() < deadline, "fixture process did not install its signal handler");
    await new Promise((resolve) => setTimeout(resolve, 100));
  }
  await main("cleanup", runtime.env);
  for (const [kind, name] of [["container", runtime.container], ["network", runtime.network], ["volume", runtime.volume]]) assert.equal(exists(kind, name), false);
  assert.equal(JSON.parse(fs.readFileSync(path.join(runtime.directory, "runtime.json"))).environment, undefined);
  for (const file of ["server.env", "postgres.env"]) assert.equal(fs.existsSync(path.join(runtime.directory, file)), false);
  assert.ok(docker("image", "inspect", image));
});

test("cleanup rejects a foreign container before stopping or removing resources", { timeout: 30_000 }, async (t) => {
  requireRunner(process.env);
  const runtime = scope(t, true);
  await assert.rejects(main("cleanup", runtime.env), /ownership/);
  assert.equal(JSON.parse(docker("container", "inspect", runtime.container))[0].State.Running, true);
  for (const [kind, name] of [["network", runtime.network], ["volume", runtime.volume]]) assert.equal(exists(kind, name), true);
  assert.ok(JSON.parse(fs.readFileSync(path.join(runtime.directory, "runtime.json"))).environment);
  assert.equal(fs.existsSync(path.join(runtime.directory, "server.env")), true);
});

test("local seed cleanup preserves only its owned checkpoint until completion", { timeout: 40_000 }, async (t) => {
  const runtime = scope(t, false, true);
  docker("exec", runtime.container, "sh", "-c", "printf committed-row > /owned/receipt");
  const checkpoint = { run_id: runtime.runID, volume: runtime.volume };
  fs.writeFileSync(runtime.checkpointFile, JSON.stringify({ ...checkpoint, volume: "foreign" }), { mode: 0o600 });
  await assert.rejects(cleanup(runtime.env, { retainVolume: true }), /ownership differs/);
  assert.equal(exists("container", runtime.container), true);
  fs.writeFileSync(runtime.checkpointFile, JSON.stringify(checkpoint), { mode: 0o600 });
  await cleanup(runtime.env, { retainVolume: true });
  assert.equal(exists("container", runtime.container), false);
  assert.equal(exists("network", runtime.network), false);
  assert.equal(exists("volume", runtime.volume), true);
  for (const file of ["server.env", "postgres.env"]) assert.equal(fs.existsSync(path.join(runtime.directory, file)), false);
  assert.equal(docker("run", "--rm", "--mount", `type=volume,source=${runtime.volume},target=/owned,readonly`, image, "cat", "/owned/receipt"), "committed-row");
  await cleanup(runtime.env);
  assert.equal(exists("volume", runtime.volume), false);
});

test("hosted cutoff stops the owned server before capture and preserves verified scores", { timeout: 900_000 }, async (t) => {
  requireRunner(process.env);
  const fixture = fs.mkdtempSync(path.join(process.env.RUNNER_TEMP, "evaluation-deadline-"));
  const answerWorkers = 6;
  const questionCount = 7;
  const env = { ...process.env, EVAL_MODE: "fixtures", EVAL_DATASET: "hotpotqa" };
  const fixtureEnv = () => ({ ...env, GITHUB_RUN_ID: `${env.GITHUB_RUN_ID}-fixture-${randomUUID()}` });
  const preparedEnv = fixtureEnv();
  const runEnvs = Array.from({ length: 3 }, () => ({ ...fixtureEnv(), EVAL_ANSWER_WORKERS: String(answerWorkers) }));
  const teardownEnvs = [preparedEnv, ...runEnvs];
  let seed, unsafeImage;
  t.after(async () => {
    const failures = [];
    for (const ownedEnv of teardownEnvs) {
      const scoring = ownedEnv !== preparedEnv;
      const { directory, stateFile } = location(ownedEnv, scoring);
      try {
        if (fs.existsSync(stateFile)) await cleanup(ownedEnv, { scoring });
        fs.rmSync(directory, { recursive: true, force: true });
      } catch (error) {
        failures.push(error);
      }
    }
    for (const id of [unsafeImage, seed?.seedImage].filter(Boolean)) {
      try {
        const stored = JSON.parse(docker("image", "inspect", id))[0];
        assert.equal(stored.Id, id);
        docker("image", "rm", id);
      } catch (error) {
        failures.push(error);
      }
    }
    if (failures.length) throw new AggregateError(failures, "Fixture teardown failed");
    fs.rmSync(fixture, { recursive: true });
  });
  seed = await prepareFixtureSeed(preparedEnv);
  // Simulate a stopped builder after an unclean shutdown with admission open.
  // Reuse the real fixture server and its migrated volume without scoring.
  const interrupted = fixtureEnv();
  teardownEnvs.push(interrupted);
  const restored = await setup(interrupted, seed);
  const server = restored.state.environment.EVAL_SERVER_CONTAINER;
  const pg = "densemem-eval-" + restored.paths.runID + "-postgres";
  const query = (sql, container = pg) => workflowDocker(["exec", "-i", "--user", "postgres", container, "psql", "-XAtq",
    "-v", "ON_ERROR_STOP=1", "-U", "densemem", "-d", "densemem"], { input: "SET app.tx_mode='system'; " + sql });
  docker("stop", server);
  query("UPDATE equivalence_maintenance_state SET paused=false; UPDATE app_config SET value='true' WHERE key='EQUIVALENCE_MAINTENANCE_ENABLED'");
  docker("restart", pg);
  const readyBy = Date.now() + 60000;
  while (spawnSync("docker", ["exec", pg, "pg_isready", "-h", "127.0.0.1", "-U", "densemem", "-d", "densemem"], { stdio: "ignore" }).status !== 0) {
    assert.ok(Date.now() < readyBy);
    await delay(200);
  }
  const { migrationHistory, verifyHistory } = await import("./refresh-seeds.mjs");
  const parent = migrationHistory(pg);
  // Run the actual restore and prelaunch checks against fresh storage.
  // A stopped server would still be visible here if either check ran too late.
  const refused = async (seedImage, beforeStartup, expected) => {
    const job = { ...fixtureEnv(), EVAL_REFRESH_IMAGE: seedImage };
    const paths = location(job);
    const prefix = "densemem-eval-" + paths.runID;
    try {
      await assert.rejects(setup(job, { operation: "verify-seed", seedImage, apiKey: seed.apiKey, beforeStartup }), expected);
      assert.equal(exists("container", prefix + "-server"), false);
      assert.equal(query("SELECT (SELECT count(*) FROM equivalence_maintenance_attempts), (SELECT count(*) FROM equivalence_maintenance_batches)", prefix + "-postgres"), "0|0");
    } finally {
      await cleanup(job);
      fs.rmSync(paths.directory, { recursive: true, force: true });
    }
  };
  const metadata = path.join(restored.seedDir, "seed.json");
  saveRuntimeJSON(metadata, { ...JSON.parse(fs.readFileSync(metadata)), version: 1, schema_version: parent.version });
  dumpSeed(workflowDocker, pg, restored.seedDir, { peer: true });
  await sealSeed(restored.seedDir);
  unsafeImage = await buildBootableSeed(workflowDocker, pg, restored.seedDir, seedSecrets(restored.state));
  await refused(unsafeImage, () => assert.fail("admission was open at history verification"),
    error => error.diagnostic?.includes("Seed must be disabled and paused before startup"));
  await refused(seed.seedImage, container => verifyHistory({ ...parent, hash: "0".repeat(64) }, migrationHistory(container)),
    /history changed/);

  query("UPDATE equivalence_maintenance_state SET paused=true; UPDATE app_config SET value='false' WHERE key='EQUIVALENCE_MAINTENANCE_ENABLED'");
  query("UPDATE goose_db_version SET is_applied=NOT is_applied WHERE id=(SELECT min(id) FROM goose_db_version)");
  assert.throws(() => verifyHistory(parent, migrationHistory(pg)), /history changed/);
  assert.equal(docker("inspect", "--format", "{{.State.Running}}", server), "false");
  assert.equal(query("SELECT count(*) FROM equivalence_maintenance_attempts"), "0");
  query("UPDATE goose_db_version SET is_applied=NOT is_applied WHERE id=(SELECT min(id) FROM goose_db_version)");
  assert.deepEqual(migrationHistory(pg), parent);
  docker("start", server);
  await waitForServer("http://" + docker("port", server, "8080/tcp"), server, () => {});
  assert.equal(query("SELECT paused, (SELECT count(*) FROM equivalence_maintenance_attempts), (SELECT count(*) FROM equivalence_maintenance_batches) FROM equivalence_maintenance_state"), "t|0|0");
  const runtimeEnv = JSON.parse(docker("inspect", "--format", "{{json .Config.Env}}", server));
  assert.ok(runtimeEnv.includes("AI_VERIFIER_MAX_CONCURRENCY=4"));
  assert.ok(runtimeEnv.includes("AI_API_EMBEDDING_MAX_CONCURRENCY=2"));
  assert.equal(runtimeEnv.some(key => key.startsWith("AI_DECISION_")), false);
  await cleanup(interrupted, { scoring: true });
  if (env.EVAL_PR_NUMBER) {
    const job = { ...env, EVAL_PHASE: "retrieval", GITHUB_RUN_ID: `${env.GITHUB_RUN_ID}01` };
    const passes = ["b-live-1", "l-fixed-1", "default-fixed-1"].map(pass => ({ ...job, EVAL_RETRIEVAL_PASS: pass }));
    teardownEnvs.push(...passes);
    const first = location(passes[0], true);
    const vectors = path.join(first.directory, "vectors.json");
    try {
      for (const [index, pass] of passes.entries()) {
        const runtime = await setup(pass, seed);
        const { directory, runID } = runtime.paths;
        const result = path.join(directory, "public", "scores.json");
        const load = file => JSON.parse(fs.readFileSync(file, "utf8"));
        if (index === 1) {
          const controller = new AbortController();
          const pending = runBinary("run", runtime, pass, controller.signal);
          const checkpoint = path.join(directory, "score-checkpoint", "verified-seed.json");
          const reached = async () => {
            while (!fs.existsSync(checkpoint)) await delay(10, undefined, { signal: controller.signal });
          };
          try {
            await Promise.race([reached(), pending.then(() => assert.fail("pass completed before interruption"))]);
          } finally { controller.abort(); }
          await assert.rejects(pending);
          if (!fs.existsSync(result)) {
            const recovered = spawnSync(env.EVAL_RUNNER_BINARY, ["recover", runtime.paths.manifestFile], { env: pass });
            assert.equal(recovered.status, 0);
          }
          assert.equal(load(result).complete, false);
        } else {
          await runBinary("run", runtime, pass);
          const report = load(result);
          assert.equal(report.complete, true);
          assert.equal(report.searches.length, questionCount);
          assert.equal(report.expected_answers, 0);
          assert.equal(report.identity.run_id, runID);
          assert.equal(fs.existsSync(vectors), true);
        }
        await cleanup(pass, { scoring: true });
        assert.deepEqual(load(path.join(directory, "public", "cleanup.json")), { run_id: runID, complete: true, scores_sha256: createHash("sha256").update(fs.readFileSync(result)).digest("hex") });
        assert.equal(exists("volume", runtime.state.volume), false);
        assert.equal(load(path.join(first.directory, "public", "scores.json")).complete, true);
      }
    } finally { fs.rmSync(vectors, { force: true }); }
  }
  const foreign = scope(t, true);
  const realDocker = spawnSync("sh", ["-c", "command -v docker"], { encoding: "utf8" }).stdout.trim();
  assert.ok(path.isAbsolute(realDocker));
  const instrumentedDocker = path.join(fixture, "docker");
  fs.writeFileSync(instrumentedDocker, `#!/bin/sh
set -eu
if [ "$1" = container ] && [ "$2" = stop ]; then
  printf "%s\\n" "$5" > "$EVAL_FIXTURE_STOP_PROOF"
fi
if [ "$1" = container ] && [ "$2" = logs ]; then
  "$EVAL_FIXTURE_DOCKER" container inspect --format '{{.State.Running}}' "$3" > "$EVAL_FIXTURE_EXIT_PROOF"
  while [ "$(date +%s)" -le "$EVAL_FIXTURE_PRESERVE_UNTIL" ]; do sleep 1; done
fi
exec "$EVAL_FIXTURE_DOCKER" "$@"
`, { mode: 0o700 });
  const runner = path.join(fixture, "runner");
  fs.writeFileSync(runner, `#!/bin/sh
"$EVAL_FIXTURE_RUNNER" "$@" > "$EVAL_FIXTURE_LOG" 2>&1 &
pid=$!
printf "%s\\n" "$pid" > "$EVAL_FIXTURE_PID_FILE"
trap 'printf "SIGTERM\\n" > "$EVAL_FIXTURE_SIGNAL_PROOF"; kill -TERM "$pid"; wait "$pid"; exit "$?"' TERM
wait "$pid"
`, { mode: 0o700 });

  const saturated = Promise.withResolvers();
  const firstWave = [];
  let released = false;
  let active = 0;
  let peak = 0;
  let interruptedRequestObserved = false;
  const heldAnswer = createServer(async (request, response) => {
    let body = "";
    for await (const chunk of request) body += chunk;
    const messages = JSON.parse(body).messages;
    const question = JSON.parse(messages.findLast(({ role }) => role === "user").content).question;
    const coordination = question.includes("coordination");
    const respond = () => {
      const answer = { action: "answer", query: "", evidence_id: "", answer: coordination ? "Redis" : "PostgreSQL", citations: [] };
      response.writeHead(200, { "content-type": "application/json" });
      response.end(JSON.stringify({ choices: [{ message: { content: JSON.stringify(answer) }, finish_reason: "stop" }],
        usage: { prompt_tokens: 1, completion_tokens: 1, total_tokens: 2 } }));
    };
    if (request.url.startsWith("/interrupted/")) {
      if (coordination) interruptedRequestObserved = true;
      else respond();
      return;
    }
    active++;
    peak = Math.max(peak, active);
    const reply = () => { respond(); active--; };
    if (released) reply();
    else {
      firstWave.push({ question, reply });
      if (active === answerWorkers) saturated.resolve(true);
    }
  });
  await new Promise((resolve) => heldAnswer.listen(0, "127.0.0.1", resolve));
  t.after(() => { heldAnswer.closeAllConnections(); heldAnswer.close(); });
  for (const [index, runEnv] of runEnvs.entries()) {
    const verified = index === 1;
    const direct = index === 2;
    interruptedRequestObserved = false;
    const pidFile = path.join(fixture, `go-pid-${index}`);
    const runtime = await setup(runEnv, seed);
    const container = `densemem-eval-${runtime.paths.runID}-server`;
    const marker = JSON.stringify({ level: "WARN", msg: "terminal capture canary", detail: runtime.state.environment.EVAL_CONTROL_TOKEN });
    docker("container", "exec", container, "sh", "-c", 'printf "%s\n" "$1" >> /proc/1/fd/1', "fixture", marker);
    const deadline = Math.floor(Date.now() / 1000) + 150;
    runtime.manifest.model_deadline = new Date(deadline * 1000).toISOString();
    saveRuntimeJSON(runtime.paths.manifestFile, runtime.manifest);
    const proof = path.join(fixture, `exit-${index}`);
    const stopProof = path.join(fixture, `stop-${index}`);
    const ownedID = docker("container", "inspect", "--format", "{{.Id}}", container);
    const output = path.join(fixture, `console-${index}`);
    const signalProof = path.join(fixture, `signal-${index}`);
    const environment = {
      ...runEnv, PATH: `${fixture}:${runEnv.PATH}`, EVAL_MODEL_DEADLINE_EPOCH: String(deadline),
      EVAL_RUNNER_BINARY: runner, EVAL_FIXTURE_DOCKER: realDocker, EVAL_FIXTURE_EXIT_PROOF: proof,
      EVAL_FIXTURE_LOG: output, EVAL_FIXTURE_RUNNER: runEnv.EVAL_RUNNER_BINARY,
      EVAL_FIXTURE_SIGNAL_PROOF: signalProof, EVAL_FIXTURE_PID_FILE: pidFile, EVAL_FIXTURE_STOP_PROOF: stopProof,
      EVAL_FIXTURE_PRESERVE_UNTIL: verified ? String(deadline) : "0",
    };
    const provider = `http://127.0.0.1:${heldAnswer.address().port}/${verified ? "saturated" : "interrupted"}/v1`;
    const runRuntime = {
      ...runtime,
      state: { ...runtime.state, environment: { ...runtime.state.environment, DENSE_MEM_EVAL_VERIFIER_URL: provider } },
    };
    if (verified) {
      const run = runBinary("run", runRuntime, environment);
      try {
        const reached = await Promise.race([
          saturated.promise, run.then(() => false), delay(20_000, false, { ref: false }),
        ]);
        assert.equal(reached, true, "six questions must reach the provider before any reply");
        await delay(750);
        assert.equal(firstWave.length, answerWorkers, "the seventh question must wait for a worker");
        assert.equal(new Set(firstWave.map(({ question }) => question)).size, answerWorkers);
      } finally {
        released = true;
        for (const { reply } of firstWave) reply();
        await run;
      }
      assert.equal(peak, answerWorkers, "provider concurrency must reach and respect the configured worker count");
    } else {
      const module = new URL("./workflow.mjs", import.meta.url).href;
      const child = spawn(process.execPath, ["--input-type=module", "-e", `
        import { runBinary, withScoringSignals } from ${JSON.stringify(module)};
        const runtime = JSON.parse(process.env.EVAL_FIXTURE_RUNTIME);
        delete process.env.EVAL_FIXTURE_RUNTIME;
        await withScoringSignals((signal) => runBinary("run", runtime, process.env, signal)).catch((error) => {
          process.stderr.write(error.message);
          process.exitCode = 1;
        });
      `], { env: { ...environment, EVAL_FIXTURE_RUNTIME: JSON.stringify(runRuntime) }, stdio: ["ignore", "pipe", "pipe"] });
      let messages = "";
      child.stderr.on("data", (data) => { messages += data; });
      child.stdout.on("data", (data) => { messages += data; });
      const run = once(child, "close");
      const completedQuestions = () => {
        if (!fs.existsSync(output)) return 0;
        const observations = fs.readFileSync(output, "utf8").split("\n").slice(0, -1)
          .filter((line) => line.includes('"kind":"observation"'));
        return new Set(observations.map((line) => JSON.parse(line).sequence)).size;
      };
      let outcome;
      try {
        while (!(interruptedRequestObserved && completedQuestions() === questionCount - 1)) {
          assert.equal(await Promise.race([run, delay(100)]), undefined, "runner must enter the intended scoring state before cutoff");
        }
        if (direct) {
          const pid = Number(fs.readFileSync(pidFile, "utf8"));
          assert.ok(Number.isSafeInteger(pid) && pid > 1);
          assert.ok(Date.now() + 90_000 < deadline * 1000);
          process.kill(pid, "SIGTERM");
          outcome = await Promise.race([run, delay(90_000, null, { ref: false })]);
          assert.ok(outcome, "direct signal exhausted the early shutdown budget");
          assert.ok(Date.now() < deadline * 1000);
          assert.doesNotMatch(messages, /eval_runner_stop_requested/);
        }
      } finally {
        if (!outcome) {
          child.kill("SIGTERM");
          outcome = await run;
        }
      }
      assert.deepEqual(outcome, [1, null]);
      if (!direct) assert.match(messages, /"cause":"external_signal","signal":"SIGTERM"/);
      assert.match(messages, /Runner binary operation failed/);
    }
    const report = JSON.parse(fs.readFileSync(path.join(runtime.manifest.output_dir, "scores.json"), "utf8"));
    const console = fs.readFileSync(output, "utf8");
    assert.equal(fs.readFileSync(proof, "utf8").trim(), "false", "capture opened only after owned exit");
    if (direct) assert.equal(fs.readFileSync(stopProof, "utf8").trim(), ownedID);
    if (direct) assert.equal(fs.existsSync(signalProof), false, "parent wrapper was not signalled");
    else assert.equal(fs.readFileSync(signalProof, "utf8").trim(), "SIGTERM");
    assert.ok(console.includes("terminal capture canary"));
    assert.equal(console.includes(runtime.state.environment.EVAL_CONTROL_TOKEN), false, "terminal capture protects credentials");
    assert.equal(report.complete, verified);
    assert.equal(report.model_verified_before_cutoff, verified);
    assert.equal(report.identity.answer_workers, answerWorkers);
    assert.equal(report.expected_answers, questionCount * 2);
    const reachedPhases = ["seed_verification", "scoring", "runtime_shutdown", "runtime_log_capture"];
    if (verified) reachedPhases.push("final_verification");
    else assert.equal(Object.hasOwn(report.timings_ms, "final_verification"), false);
    for (const phase of reachedPhases) {
      const duration = report.timings_ms[phase];
      assert.ok(Number.isFinite(duration) && duration >= 0, `expected a finite, nonnegative ${phase} duration`);
    }
    if (verified) {
      assert.equal(report.capture_complete, true);
      assert.equal(report.completed_answers, questionCount * 2);
      assert.equal(report.identity.condition, "off");
      assert.ok(report.timings_ms.scoring_through_flush > 0);
      assert.ok(Date.now() > deadline * 1000, "completed model result finished capture in the preservation window");
    } else {
      assert.equal(report.failure, "scoring incomplete");
      assert.equal(report.capture_complete, true);
      assert.equal(report.completed_answers, (questionCount - 1) * 2);
      const records = console.split("\n").filter((line) => line.startsWith("{")).map(JSON.parse);
      const final = records.find((record) => record.msg === "eval_dataset_outcome");
      if (direct) assert.equal(final?.interrupted_before_deadline, true);
      assert.equal(final?.completed_answers, report.completed_answers);
      assert.equal(final?.capture_complete, true);
      assert.ok(Number.isFinite(final?.timings_ms?.runtime_log_capture));
      const terminal = records.find(({ kind, payload }) => kind === "answer_wire_unavailable" && payload?.state === "no_response");
      assert.ok(terminal, "cutoff must preserve the explicit no-response outcome");
      assert.ok(records.some(({ kind, payload }) => kind === "answer_response" && payload.operation_id === terminal.payload.operation_id &&
        payload.attempt.number === terminal.payload.attempt), "cutoff must preserve the attempt usage state");
      const requests = records.filter(({ kind }) => kind === "answer_wire_request");
      const sequences = new Set(requests.map(({ sequence }) => sequence));
      const decoded = [...sequences].map((sequence) => {
        const group = requests.filter((record) => record.sequence === sequence);
        if (group[0].payload) return group[0].payload;
        const chunks = group.map(({ payload_chunk }) => payload_chunk).sort((a, b) => a.index - b.index);
        const body = chunks.map((chunk) => chunk.body).join("");
        assert.equal(chunks.length, chunks[0].count);
        assert.equal(createHash("sha256").update(body).digest("hex"), chunks[0].sha256);
        return JSON.parse(body).payload;
      });
      assert.ok(decoded.some(({ exchange_id, operation_id, attempt }) => exchange_id === terminal.payload.exchange_id &&
        operation_id === terminal.payload.operation_id && attempt === terminal.payload.attempt), "wire request and terminal must share an exchange and attempt");
      const scores = path.join(runtime.manifest.output_dir, "scores.json");
      fs.unlinkSync(scores);
      await main("recover", runEnv);
      const recoveredText = fs.readFileSync(scores, "utf8");
      const recovered = JSON.parse(recoveredText);
      assert.equal(recovered.completed_answers, report.completed_answers);
      assert.equal(recovered.expected_answers, report.expected_answers);
      assert.equal(recovered.complete, false);
      assert.equal(recovered.capture_complete, false);
      assert.deepEqual(recovered.identity, report.identity);
      await main("recover", { ...runEnv, EVAL_RUNNER_BINARY: path.join(fixture, "missing-binary") });
      assert.equal(fs.readFileSync(scores, "utf8"), recoveredText);
    }
    await cleanup(runEnv, { scoring: true });
    const receipt = JSON.parse(fs.readFileSync(path.join(runtime.manifest.output_dir, "cleanup.json"), "utf8"));
    assert.deepEqual(receipt, { run_id: report.identity.run_id, complete: true, scores_sha256: createHash("sha256").update(fs.readFileSync(path.join(runtime.manifest.output_dir, "scores.json"))).digest("hex") });
  }
  assert.equal(docker("container", "inspect", "--format", "{{.State.Running}}", foreign.container), "true");
});

test("a real older PostgreSQL seed migrates once and survives re-export, recovery and a no-op release", { timeout: 900_000 }, async t => {
  requireRunner(process.env);
  const { refreshSeed } = await import("./refresh-seeds.mjs");
  const env = { ...process.env, GITHUB_RUN_ID: process.env.GITHUB_RUN_ID + "-migration-" + randomUUID(), EVAL_MODE: "fixtures", EVAL_DATASET: "hotpotqa" };
  const old = { ...env, EVAL_IMAGE: "ghcr.io/markhuangai/dense-mem@sha256:64d19663fd27e67017c1aac55525ddfa19fe15e9a48d7be00d6cf311076c1b2c",
    EVAL_SOURCE_REVISION: "5fbfc3ed8d78f90a4693cfd4bb96ad268a6f729f", EVAL_BASE_RELEASE: "v2.9.4", EVAL_PR_NUMBER: "" };
  const imageIDs = () => new Set(docker("image", "ls", "--all", "--quiet", "--no-trunc").split("\n"));
  const existing = imageIDs();
  const images = new Map();
  const tagsOf = id => JSON.parse(docker("image", "inspect", "--format", "{{json .RepoTags}}", id)) ?? [];
  function track(id) {
    assert.match(id, /^sha256:[a-f0-9]{64}$/);
    assert.ok(!existing.has(id) && !images.has(id), "expected a new fixture image");
    assert.deepEqual(tagsOf(id), [], "fixture build must be untagged");
    images.set(id, []);
  }
  function release(id) {
    const tags = images.get(id);
    assert.deepEqual(tagsOf(id).sort(), tags.toSorted(), "unexpected fixture image aliases");
    if (!tags.length) docker("image", "rm", id);
    for (const tag of tags) {
      assert.equal(docker("image", "inspect", "--format", "{{.Id}}", tag), id);
      docker("image", "rm", tag);
    }
    images.delete(id);
    assert.ok(!imageIDs().has(id), "fixture image survived removal of its final reference");
  }
  t.after(async () => {
    try { await cleanup(env); } finally {
      for (const id of images.keys()) release(id);
      fs.rmSync(location(env).directory, { recursive: true, force: true });
    }
  });
  const { seedImage, apiKey } = await prepareFixtureSeed(old);
  track(seedImage);
  const batch = { release: { image: env.EVAL_IMAGE, source: env.EVAL_SOURCE_REVISION, tag: "v2.9.5" }, parents: { hotpotqa: { image: seedImage } } };
  const owned = "densemem-eval-" + location(env).runID;
  const log = (event, fields) => {
    if (event === "seed_verified") {
      assert.equal(exists("container", owned + "-provider"), false);
      const state = JSON.parse(fs.readFileSync(location(env).stateFile));
      assert.equal(state.environment.AI_API_URL, "https://127.0.0.1:1/v1");
      assert.equal(state.environment.AI_VERIFIER_API_URL, "https://127.0.0.1:1/v1");
    }
    process.stdout.write(JSON.stringify({ event, ...fields }) + "\n");
  };
  const first = await refreshSeed(env, batch, null, log, apiKey);
  track(first.image);
  assert.ok(first.history.entries > first.original.entries);
  assert.ok(first.history.version > first.original.version);
  const reused = await refreshSeed(env, batch, first.image, log, apiKey);
  assert.equal(reused.image, first.image);
  const { seedReference, extractSeed, verifySeedFiles } = await import("../../../.github/scripts/evaluation-seeds.mjs");
  const { docker: runDocker } = await import("./workflow.mjs");
  const { sha256 } = await import("../../../.github/scripts/evaluation-policy.mjs");
  const bytes = fs.readFileSync("tests/eval/fixtures/datasets.json");
  const rows = JSON.parse(bytes).datasets.find(entry => entry.id === "hotpotqa").corpus.rows;
  const versions = ["20261116T150001234Z-v2.9.4", "20261201T150001234Z-v2.9.5", undefined];
  const prefix = "localhost/" + randomUUID() + "/";
  for (const [index, version] of versions.entries()) {
    const tag = prefix + seedReference("hotpotqa", version);
    const expected = index ? first.image : seedImage;
    try {
      const tags = images.get(expected);
      assert.deepEqual(tagsOf(expected).sort(), tags.toSorted());
      docker("tag", expected, tag);
      tags.push(tag);
      const resolved = docker("image", "inspect", "--format", "{{.Id}}", tag);
      assert.equal(resolved, expected);
      const directory = path.join(location(env).directory, "pin-" + index);
      extractSeed(runDocker, resolved, directory, "pin-" + env.GITHUB_RUN_ID, env.GITHUB_RUN_ID, { bootable: true, allowLocal: true });
      const pin = await verifySeedFiles(directory, "hotpotqa", sha256(bytes), rows, { bootable: true });
      assert.equal(pin.schema_version, (index ? first.history : first.original).version);
      // The old seed has no more readers. Its only tag demonstrates why the refreshed aliases must survive.
      if (index === 0) release(expected);
    } catch (error) {
      throw new Error("Migration fixture pin failed at index " + index, { cause: error });
    }
  }
  const next = { release: { ...batch.release, tag: "v2.9.6" }, parents: { hotpotqa: { image: first.image } } };
  const current = await refreshSeed(env, next, null, log, apiKey);
  track(current.image);
  assert.notEqual(current.image, first.image);
  assert.deepEqual(current.history, first.history);
  await assert.rejects(refreshSeed(env, next, first.image, log, apiKey), /lineage differs/);
  const damaged = path.join(location(env).directory, "pin-1");
  fs.appendFileSync(path.join(damaged, "mapping.json"), "corrupt");
  fs.writeFileSync(path.join(damaged, "Dockerfile"), 'FROM scratch\nLABEL io.dense-mem.eval.seed-format="postgres-v2"\nCOPY seed.json mapping.json NOTICE.md /seed/\n');
  const corrupt = docker("build", "--network=none", "--quiet", damaged);
  track(corrupt);
  const canary = "private-refresh-" + randomUUID();
  const encoded = Buffer.from(canary).toString("base64");
  const diagnostic = path.join(location(env).directory, "postgres-failure.log");
  fs.writeFileSync(diagnostic, "refresh corruption canary " + canary + " " + encoded, { mode: 0o600 });
  const attempt = spawnSync(process.execPath, ["--input-type=module", "-e", `
    import { refreshSeed } from "./tests/eval/scripts/refresh-seeds.mjs";
    await refreshSeed(process.env, { parents: { hotpotqa: { image: process.env.CORRUPT_IMAGE } } }, null,
      (event) => console.log(event), process.env.REFRESH_CANARY);
  `], { env: { ...env, CORRUPT_IMAGE: corrupt, REFRESH_CANARY: canary }, encoding: "utf8", timeout: 90_000 });
  assert.equal(attempt.status, 1);
  const output = attempt.stdout.split("\n").filter(line => !line.startsWith("::add-mask::")).join("\n");
  assert.match(output, /Seed mapping checksum differs/);
  assert.match(output, /refresh corruption canary/);
  assert.ok(output.indexOf("refresh corruption canary") < output.indexOf("seed_cleanup"));
  for (const value of [canary, encoded]) assert.equal((output + attempt.stderr).includes(value), false);
  for (const kind of ["volume", "network", "container"]) {
    assert.equal(docker(kind, "ls", ...(kind === "container" ? ["--all"] : []), "--filter", "label=" + ownershipLabel + "=" + location(env).runID, "--quiet"), "");
  }
});

test("heading admission blocks incomplete work and keeps verified decisions across interruption", { timeout: 240_000 }, async t => {
  requireRunner(process.env);
  const env = { ...process.env, EVAL_MODE: "fixtures", EVAL_DATASET: "heading_" + randomUUID().replaceAll("-", "") };
  const { directory, runID, stateFile } = location(env);
  const container = `densemem-eval-${runID}-postgres`;
  const volume = container, network = `densemem-eval-${runID}-network`;
  const label = `${ownershipLabel}=${runID}`;
  fs.mkdirSync(directory, { mode: 0o700 });
  saveRuntimeJSON(stateFile, { runID, containers: [container], volume, network, environment: {} });
  t.after(async () => {
    await cleanup(env);
    fs.rmSync(directory, { recursive: true });
  });
  docker("network", "create", "--label", label, network);
  docker("volume", "create", "--label", label, volume);
  const pgEnv = path.join(directory, "postgres.env");
  fs.writeFileSync(pgEnv, `POSTGRES_USER=densemem\nPOSTGRES_DB=densemem\nPOSTGRES_PASSWORD=${randomUUID()}\n`, { mode: 0o600 });
  docker("run", "--detach", "--name", container, "--label", label, "--network", network, "--env-file", pgEnv,
    "--mount", `type=volume,source=${volume},target=/var/lib/postgresql`, postgresImage);
  const ready = async () => {
    const until = Date.now() + 60_000;
    while (spawnSync("docker", ["exec", container, "pg_isready", "-h", "127.0.0.1", "-U", "densemem"], { timeout: 5000 }).status !== 0) {
      assert.ok(Date.now() < until);
      await delay(200);
    }
  };
  await ready();
  const sql = statement => workflowDocker(["exec", "-i", "--user", "postgres", container,
    "psql", "-XAtq", "-v", "ON_ERROR_STOP=1", "-U", "densemem", "-d", "densemem"], { input: statement });
  guardSeedVerification(workflowDocker, container);
  sql("CREATE TABLE heading_maintenance(attempts int); INSERT INTO heading_maintenance VALUES (2)");
  assert.throws(() => sql("UPDATE heading_maintenance SET attempts=attempts+1"));
  assert.equal(sql("SELECT attempts FROM heading_maintenance"), "2");
  guardSeedVerification(workflowDocker, container, true);
  assert.equal(sql("SELECT to_regnamespace('eval_guard') IS NULL"), "t");
  sql("DROP TABLE heading_maintenance");
  await reserveHeadingStartup(workflowDocker, container, createHash("sha256").update(randomUUID()).digest("base64url"));
  assert.equal(sql("SELECT pg_try_advisory_lock(hashtext('dense-mem.heading.v1'))"), "f");
  assert.equal(sql("SELECT pg_try_advisory_lock(hashtext('dense-mem.search-reconciliation'))"), "f");
  sql(`CREATE EXTENSION IF NOT EXISTS vector;
    CREATE TABLE heading_probe(embedding vector);
    SET statement_timeout = '10s';
    CREATE INDEX CONCURRENTLY heading_probe_idx ON heading_probe
      USING hnsw ((embedding::vector(1536)) vector_cosine_ops) WHERE embedding IS NOT NULL;`);
  assert.equal(sql("SELECT indisvalid FROM pg_index WHERE indexrelid='heading_probe_idx'::regclass"), "t");
  assert.equal(sql("SELECT pg_try_advisory_lock(hashtext('dense-mem.heading.v1'))"), "f");
  sql("ALTER ROLE eval_runtime BYPASSRLS");
  assert.throws(() => verifyHeadingRole(workflowDocker, container), /privileged/);
  sql("ALTER ROLE eval_runtime NOBYPASSRLS");
  verifyHeadingRole(workflowDocker, container);
  sql(`CREATE TABLE heading_maintenance(discovered boolean, backend integer, started_at timestamptz);
    INSERT INTO heading_maintenance VALUES(true,NULL);
    CREATE TABLE decisions(id integer PRIMARY KEY, status text, expected text, observed text, retry_at timestamptz);
    CREATE VIEW remember_headings AS SELECT id AS source_item_id, 1 AS team_id, status, retry_at, ''::text AS reason, now() AS checked_at FROM decisions;
    CREATE VIEW heading_maintenance_items AS SELECT id AS source_item_id, 1 AS team_id, status, retry_at, status IS NULL AS invalid_decision,
      status='ready' AND observed IS DISTINCT FROM expected AS needs_repair FROM decisions;
    INSERT INTO decisions VALUES (1,'ready','a','a',NULL),(2,'pending','b',NULL,NULL);`);
  const admission = fs.readFileSync(new URL("../../../internal/evalharness/heading_readiness.sql", import.meta.url), "utf8");
  assert.equal(sql(admission), "1|");
  const events = [];
  const controller = new AbortController();
  const url = "http://127.0.0.1:1";
  await assert.rejects(waitForServer(url, container, phase => {
    events.push(phase);
    controller.abort();
  }, controller.signal), { name: "AbortError" });
  assert.deepEqual(events, ["server_readiness"]);
  docker("stop", container);
  await assert.rejects(waitForServer(url, container, () => assert.fail()), { reason: "server_exited" });
  docker("start", container);
  await ready();
  assert.equal(sql("SELECT pg_try_advisory_lock(hashtext('dense-mem.heading.v1'))"), "t");
  assert.equal(sql("SELECT observed FROM decisions WHERE id=1"), "a");
  assert.equal(sql(admission), "1|");
  sql("UPDATE decisions SET status='ready',observed='wrong' WHERE id=2");
  assert.equal(sql(admission), "1|");
  sql("UPDATE decisions SET observed=expected WHERE id=2");
  assert.equal(sql(admission), "0|");
  await cleanup(env);
  for (const [kind, name] of [["container", container], ["volume", volume], ["network", network]]) assert.equal(exists(kind, name), false);
});
