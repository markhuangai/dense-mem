import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import dispatch from "../../../.github/scripts/evaluation-dispatch.cjs";
import imagePolicy from "../../../.github/scripts/image-release-policy.cjs";
import { sha256, splitManifest } from "../../../.github/scripts/evaluation-policy.mjs";
import { seedRepository } from "../../../.github/scripts/evaluation-seeds.mjs";
import { readWorkflow, readPreviewWorkflow, runStep } from "../../uat/workflow_helpers.mjs";
import { currentRerankJobs } from "./rerank-job.mjs";
import { main, requireCurrentSplitSource } from "./workflow.mjs";

const repository = "markhuangai/dense-mem";
const head = "b".repeat(40);
const base = "c".repeat(40);
const image = `ghcr.io/${repository}-preview:test-42@sha256:${"a".repeat(64)}`;
const pull = { number: 42, state: "open", draft: false, user: { login: "owner" },
  base: { ref: "main", sha: base, repo: { full_name: repository } },
  head: { ref: "feature", sha: head, repo: { full_name: repository } } };

test("rerank requires the trusted publisher's successful full E2E for this preview, including a same-image validation retry", async t => {
  const context = { repo: { owner: "markhuangai", repo: "dense-mem" }, eventName: "workflow_dispatch",
    ref: "refs/heads/feature", sha: head, runAttempt: 1, actor: "owner", serverUrl: "https://github.com" };
  const target = `https://github.com/${repository}/actions/runs/100`;
  const bot = { login: "github-actions[bot]" };
  const receipt = { version: 1, pr_number: 42, source_sha: head, trusted_revision: base, image, run_id: "100", run_attempt: "1" };
  const preview = { id: 2, context: "PR test image policy", state: "success", creator: bot, target_url: target,
    description: "Published test-42 (run 100, attempt 1)." };
  const e2e = { id: 3, context: "Production image E2E", state: "success", creator: bot, target_url: target };
  const ci = { ...e2e, id: 4, context: "Repository CI" };
  const published = { id: 100, head_sha: head, run_attempt: 1, event: "pull_request_target", path: ".github/workflows/pr-test-image.yml",
    display_title: "PR test image: PR #42", status: "completed", conclusion: "success" };
  const controller = await readPreviewWorkflow();
  const production = await readWorkflow("production-image-e2e.yml");
  const prefix = controller.jobs.validation.name + " / ";
  const route = prefix + controller.jobs["production-e2e"].name + " / ";
  const success = name => ({ name, run_attempt: 1, status: "completed", conclusion: "success" });
  const publisher = success(prefix + controller.jobs.publish.name);
  const authorize = success(route + production.jobs.authorize.name);
  const aggregate = { ...success(route + production.jobs.report.name),
    steps: [{ name: production.jobs.report.steps.find(step => step.id === "membership").name, conclusion: "success" }] };
  const reporter = success(controller.jobs["report-e2e"].name);
  const ciAggregate = success(prefix+"CI / Aggregate repository CI");
  const manual = await readWorkflow("run-evaluation.yml");
  const request = manual.jobs.authorize.steps.find(step => step.id === "request");
  const execute = new (Object.getPrototypeOf(async () => {}).constructor)("github", "context", "core", "require", "process", request.with.script);
  const run = async ({ statuses = [preview, e2e, ci], validation = published, jobs = [publisher, authorize, aggregate, reporter, ciAggregate],
    mode = "live", inputs = {}, workers = "", seed = "20261215T154439000Z-v2.9.6", pageTotal = rows => rows.length } = {}) => {
    const github = { paginate: (method, args, map) => {
      const rows = method(args);
      if (!map) return rows;
      assert.equal(args.per_page, 20);
      const all = [];
      for (let offset = 0; offset < rows.length; offset += args.per_page) {
        const data = rows.slice(offset, offset + args.per_page);
        data.total_count = pageTotal(rows, offset);
        all.push(...map({ data }));
      }
      return all;
    }, rest: {
      pulls: { get: () => ({ data: pull }) },
      issues: { listComments: () => [{ user: bot, body: imagePolicy.formatPreviewReceipt(receipt, target) }] },
      repos: { getCollaboratorPermissionLevel: () => ({ data: { permission: "admin" } }),
        listCommitStatusesForRef: ({ ref }) => { assert.equal(ref, head); return statuses; } },
      actions: { getWorkflowRunAttempt: () => ({ data: published }), getWorkflowRun: () => ({ data: validation }),
        listJobsForWorkflowRunAttempt: ({ attempt_number }) => jobs.map((job, i) =>
          ({ id: i + 1, run_id: 100, head_sha: head, ...job })).filter(job => job.run_attempt === attempt_number) },
    } };
    const outputs = {};
    await execute(github, { ...context, payload: { inputs } }, { setOutput: (key, value) => { outputs[key] = value; } }, file => {
      assert.equal(file, "./.github/scripts/evaluation-dispatch.cjs");
      return dispatch;
    }, { env: { TRIGGERING_ACTOR: "owner", INPUT_MODE: mode, INPUT_IMAGE: "test-42", INPUT_ANSWER_WORKERS: workers, SEED_VERSION: seed } });
    return outputs;
  };
  const accepted = await run();
  assert.deepEqual(accepted, { pr_number: "42", benchmark_base: base, source_revision: head, image, eligibility_gate: "2:3:4", evaluation_policy: "rerank", answer_workers: "6" });
  const retry = { ...published, run_attempt: 2 };
  const retried = [publisher, authorize, { ...aggregate, run_attempt: 2 }, { ...reporter, run_attempt: 2 }, ciAggregate];
  assert.equal((await run({ validation: retry, jobs: retried })).image, image);
  await t.test("paginated validation retains the original publisher only for a copied job on a selective retry", async () => {
    const original = { ...publisher, runner_id: 19, started_at: "2026-12-17T21:16:20Z", completed_at: "2026-12-17T21:16:44Z",
      steps: [{ name: "Validate and publish preview", conclusion: "success" }] };
    const copy = { ...structuredClone(original), run_attempt: 2, created_at: "2026-12-17T21:44:57Z" };
    const other = Array.from({ length: 20 }, (_, i) => ({ ...success(`Scenario ${i}`), run_attempt: 2 }));
    const jobs = [original, authorize, ...other, ...retried.slice(2)];
    assert.equal((await run({ validation: retry, jobs: [...jobs, copy] })).image, image);
    for (const change of [
      { started_at: copy.created_at, completed_at: "2026-12-17T21:46:00Z" },
      { created_at: original.started_at }, { runner_id: null }, { runner_id: 20 },
      { steps: [] }, { conclusion: "failure" }, { head_sha: base }, { run_id: 101 },
    ]) {
      await assert.rejects(run({ validation: retry, jobs: [...jobs, { ...copy, ...change }] }), /publish job|inconsistent split/);
    }
    await assert.rejects(run({ validation: retry, jobs: [...jobs, copy, copy] }), /publish job/);
    await assert.rejects(run({ validation: retry, jobs: [...jobs.slice(1), copy] }), /publish job/);
    await assert.rejects(run({ pageTotal: () => 6 }), /Incomplete/);
    await assert.rejects(run({ validation: retry, jobs, pageTotal: (rows, offset) => rows.length + offset }), /changed split validation job count/);
    await assert.rejects(run({ validation: retry, jobs, pageTotal: (rows, offset) => {
      if (offset) throw new Error("HTTP 502");
      return rows.length;
    } }), /HTTP 502/);
    await assert.rejects(run({ jobs: [publisher, authorize, aggregate, { ...reporter, id: 1 }] }), /inconsistent split/);
  });
  for (const change of [
    { statuses: [preview] },
    ...[{ state: "pending" }, { state: "failure" }, { creator: null }, { target_url: target + "1" }]
      .map(update => ({ statuses: [preview, e2e, { ...e2e, id: 4, ...update }] })),
    { validation: { ...published, head_sha: base } }, { validation: { ...published, conclusion: "failure" } },
    { jobs: [publisher, authorize, reporter] }, { jobs: [publisher, authorize, { ...aggregate, steps: [] }, reporter] },
    { jobs: [publisher, authorize, { ...aggregate, conclusion: "skipped" }, reporter] },
    { validation: retry, jobs: [...retried, { ...publisher, run_attempt: 2 }] },
  ]) await assert.rejects(run(change), /full production-image E2E|publish job/);

  await t.test("only derived own-PR live with the original three green statuses is entitled", async () => {
    assert.equal((await run({ workers: "6" })).evaluation_policy, "rerank");
    for (const recall_trial of ["", "split", "hop", "rerank", "unknown"])
      await assert.rejects(run({ inputs: { recall_trial } }), /retired/);
    for (const workers of ["4","7","10","06"]) await assert.rejects(run({ workers }), /six workers/);
    for (const seed of ["","latest"]) await assert.rejects(run({ seed }), /dated seed/);
    for (const statuses of [[preview,e2e], [preview,e2e,{...ci,state:"pending"}], [preview,e2e,{...ci,creator:null}]])
      await assert.rejects(run({ statuses }), /Repository CI/);
    await assert.rejects(run({ jobs: [publisher, authorize, aggregate, reporter] }), /Repository CI/);
    const shared = await run({ mode: "fixtures", statuses: [preview] });
    assert.equal(shared.evaluation_policy, ""); assert.equal(shared.answer_workers, "4");
    assert.equal((await run({ mode: "fixtures", statuses: [preview], workers: "10" })).answer_workers, "10");
  });

  await t.test("standalone inspection preserves the trusted split pin through the matrix", async t => {
    const step = runStep(manual.jobs.authorize, "docker pull");
    assert.equal(request.env.INPUT_RECALL_TRIAL, undefined);
    assert.deepEqual(step.env, {
      EVALUATION_POLICY: "${{ steps.request.outputs.evaluation_policy }}",
      PR_NUMBER: "${{ steps.request.outputs.pr_number }}",
      REQUESTED_IMAGE: "${{ steps.request.outputs.image }}",
    });
    assert.equal(manual.jobs.authorize.outputs.image, "${{ steps.image.outputs.image }}");
    assert.equal(manual.jobs.evaluation.with.image, "${{ needs.authorize.outputs.image }}");
    assert.equal(manual.jobs.evaluation.with.evaluation_policy, "${{ needs.authorize.outputs.evaluation_policy }}");
    const registry = (await readWorkflow("evaluation.yml")).jobs.registry;
    assert.equal(registry.steps.find(step => step.id === "registry").env.EVAL_IMAGE, "${{ inputs.image }}");

    const policy = /^node --input-type=module <<'NODE'\n([\s\S]*?)^NODE$/m.exec(step.run)?.[1];
    assert.ok(policy, "The workflow's inspection policy must be executable without Docker");
    const dir = mkdtempSync(join(tmpdir(), "split-dispatch-image-"));
    t.after(() => rmSync(dir, { recursive: true, force: true }));
    const env = { RUNNER_TEMP: dir, GITHUB_REPOSITORY: repository, GITHUB_SHA: context.sha,
      GITHUB_OUTPUT: join(dir, "output"), GITHUB_STEP_SUMMARY: join(dir, "summary") };
    const canonical = `ghcr.io/${repository}-preview@${image.split("@")[1]}`;
    const release = `ghcr.io/${repository}@${image.split("@")[1]}`;
    const inspected = { Os: "linux", Architecture: "amd64", RepoDigests: [canonical], Config: { Labels: {
      "org.opencontainers.image.variant": "production", "org.opencontainers.image.source": `https://github.com/${repository}`,
      "org.opencontainers.image.revision": head,
    } } };
    const resolve = (pin, { trial = "rerank", metadata = inspected } = {}) => {
      writeFileSync(join(dir, "evaluation-image.json"), JSON.stringify([metadata]));
      writeFileSync(env.GITHUB_OUTPUT, "");
      const result = spawnSync(process.execPath, ["--input-type=module"], {
        input: policy, encoding: "utf8", cwd: new URL("../../../", import.meta.url),
        env: { ...env, EVALUATION_POLICY: trial, PR_NUMBER: pin.pr_number, REQUESTED_IMAGE: pin.image },
      });
      assert.ifError(result.error);
      return { ...result, output: readFileSync(env.GITHUB_OUTPUT, "utf8") };
    };
    const split = resolve(accepted);
    assert.equal(split.status, 0, split.stderr);
    assert.equal(split.output, `image=${image}\n`);
    const shared = resolve(await run({ mode: "fixtures", statuses: [preview] }), { trial: "" });
    assert.equal(shared.status, 0, shared.stderr);
    assert.equal(shared.output, `image=${canonical}\n`);
    for (const [pin, options, failure] of [
      [{ ...accepted, pr_number: "43" }, {}, /Split preview receipt differs/],
      [{ ...accepted, image: release }, { metadata: { ...inspected, RepoDigests: [release] } }, /Split preview receipt differs/],
      [accepted, { metadata: { ...inspected, RepoDigests: [canonical.replace(/a{64}$/, "d".repeat(64))] } }, /digest/],
      [accepted, { metadata: { ...inspected, Config: { Labels: { ...inspected.Config.Labels,
        "org.opencontainers.image.revision": base } } } }, /Preview revision differs/],
    ]) {
      const result = resolve(pin, options);
      assert.equal(result.status, 1, result.stderr);
      assert.equal(result.output, "");
      assert.match(result.stderr, failure);
    }

    const { datasets } = JSON.parse(readFileSync(new URL("../datasets.json", import.meta.url)));
    writeFileSync(env.GITHUB_OUTPUT, "");
    await main("matrix", { ...env, GITHUB_ACTIONS: "true", RUNNER_ENVIRONMENT: "github-hosted", GITHUB_RUN_ID: "43",
      GITHUB_RUN_ATTEMPT: "1", GITHUB_EVENT_NAME: context.eventName, GITHUB_REF: context.ref, GITHUB_WORKFLOW_SHA: context.sha,
      GITHUB_WORKFLOW_REF: `${repository}/.github/workflows/run-evaluation.yml@${context.ref}`,
      EVAL_MODE: "live", EVAL_PHASE: "answers", EVAL_RECALL_TRIAL: "rerank", EVAL_ANSWER_WORKERS: "",
      EVAL_SOURCE_REPOSITORY: repository, EVAL_PR_NUMBER: accepted.pr_number, EVAL_BASE_REVISION: accepted.benchmark_base,
      EVAL_SOURCE_REVISION: accepted.source_revision, EVAL_SEED_VERSION: "20261217T022244000Z-v2.9.6",
      EVAL_IMAGE: split.output.trim().slice("image=".length) });
    const matrix = /^matrix=(.*)$/m.exec(readFileSync(env.GITHUB_OUTPUT, "utf8"))?.[1];
    assert.deepEqual(JSON.parse(matrix).include, splitManifest(datasets, "rerank").cells);
  });
});

test("split cell authorization precedes credential handoff and rejects a changed PR before scoring", async t => {
  const job = (await readWorkflow("evaluation.yml")).jobs.datasets;
  const gate = runStep(job, "workflow.mjs authorize-cell");
  const score = runStep(job, "workflow.mjs run");
  assert.equal(gate.if, "inputs.evaluation_policy == 'rerank'");
  assert.equal(job.steps.indexOf(gate) + 1, job.steps.indexOf(score));
  for (const suffix of ["DECISION_API_KEY", "API_KEY", "EMBED_API_KEY", "TEAM_API_KEY", "DATABASE_PASSWORD", "VERIFIER_URL", "EMBED_URL"]) {
    const key = "DENSE_MEM_EVAL_" + suffix;
    assert.equal(job.env[key], undefined);
    assert.deepEqual(job.steps.filter(step => step.env?.[key]), [score]);
  }

  const { datasets } = JSON.parse(readFileSync(new URL("../datasets.json", import.meta.url)));
  const wire = JSON.stringify(splitManifest(datasets, "rerank"));
  const pins = Object.fromEntries(datasets.map(({ id }) => [id, { image: `${seedRepository}@sha256:${"d".repeat(64)}`,
    canonical_sha256: "1".repeat(64), mapping_sha256: "2".repeat(64) }]));
  const env = { GITHUB_ACTIONS: "true", RUNNER_ENVIRONMENT: "github-hosted", GITHUB_RUN_ID: "43", GITHUB_RUN_ATTEMPT: "1",
    GITHUB_ACTOR: "owner", GITHUB_TOKEN: "synthetic", GITHUB_REPOSITORY: repository, GITHUB_EVENT_NAME: "workflow_dispatch",
    GITHUB_REF: "refs/heads/feature", GITHUB_SHA: head, GITHUB_WORKFLOW_SHA: head,
    GITHUB_WORKFLOW_REF: `${repository}/.github/workflows/run-evaluation.yml@refs/heads/feature`,
    EVAL_MODE: "live", EVAL_PHASE: "answers", EVAL_RECALL_TRIAL: "rerank", EVAL_SOURCE_REPOSITORY: repository,
    EVAL_PR_NUMBER: "42", EVAL_IMAGE: image, EVAL_SOURCE_REVISION: head, EVAL_BASE_REVISION: base,
    EVAL_SEED_VERSION: "20261217T022244000Z-v2.9.6", EVAL_ANSWER_WORKERS: "6", EVAL_DATASET: "hotpotqa", EVAL_READER_POLICY: "single",
    EVAL_TRIAL_MANIFEST: wire, EVAL_MANIFEST_SHA256: sha256(wire), EVAL_PINNED_SEEDS: JSON.stringify(pins), EVAL_SEED_IMAGE: pins.hotpotqa.image };
  assert.match(score.if, /steps\.current_cell\.outcome == 'success'/);
  assert.match(score.env.DENSE_MEM_EVAL_DECISION_API_KEY, /steps\.current_cell\.outcome == 'success'/);
  const dir = mkdtempSync(join(tmpdir(), "rerank-cell-"));
  t.after(() => rmSync(dir, { force: true, recursive: true }));
  Object.assign(env, { GITHUB_JOB: "datasets", RUNNER_NAME: "native", GITHUB_TRIGGERING_ACTOR: "second", EVAL_HOP_GATE: "2:3:4",
    GITHUB_ENV: join(dir,"action.env"), EVAL_TRIAL_STRATEGY: "decision_hop" });
  let current = pull;
  t.mock.method(globalThis, "fetch", async url => {
    if (url.includes("/permission")) return Response.json({ permission: "admin" });
    if (url.includes("/status?")) return Response.json({ sha: head, statuses: ["PR test image policy","Production image E2E","Repository CI"]
      .map((context,i) => ({ context, id: i+2, state: "success" })) });
    if (url.includes("/attempts/")) return Response.json({ total_count: 1, jobs: [hostedJob("hotpotqa","single",12)] });
    if (url.endsWith("/actions/runs/43")) return Response.json(hostedRun());
    if (url.endsWith("/pulls/42")) return Response.json(current);
    const isMain = url.endsWith("/main");
    return Response.json({ ref: isMain ? "refs/heads/main" : env.GITHUB_REF, object: { sha: isMain ? base : head } });
  });
  for (const workers of ["", "4", "10"]) {
    await assert.rejects(main("authorize-cell", { ...env, EVAL_ANSWER_WORKERS: workers }), /six workers/);
  }
  await main("authorize-cell", env);
  const binding = JSON.parse(readFileSync(env.GITHUB_ENV,"utf8").split("=")[1]);
  assert.equal(binding.job_id, "12");
  await requireCurrentSplitSource({ ...env, EVAL_RERANK_JOB_BINDING: JSON.stringify(binding) });
  await assert.rejects(requireCurrentSplitSource({ ...env, EVAL_RERANK_JOB_BINDING: JSON.stringify({...binding, job_id:"13"}) }), /binding changed/);
  current = { ...pull, state: "closed" };
  await assert.rejects(main("authorize-cell", env), /no longer authorized/);
  await assert.rejects(main("authorize-cell", { ...env, GITHUB_RUN_ATTEMPT: "2" }), /fresh/);
});

function hostedRun() {
  return { id: 43, run_attempt: 1, event: "workflow_dispatch", head_sha: head, head_branch: "feature",
    path: ".github/workflows/run-evaluation.yml", status: "in_progress", repository: { full_name: repository },
    head_repository: { full_name: repository }, actor: { login: "owner" }, triggering_actor: { login: "second" } };
}

function hostedJob(dataset, reader, id) {
  return { id, run_id: 43, head_sha: head, run_attempt: 1, name: "Public RAG evaluation / Evaluate " + dataset + " ontology off " + reader,
    status: "in_progress", labels: ["ubuntu-latest"], runner_id: 54, runner_name: "native" };
}

test("native job identities cannot be copied across queue, attempts or workflows", async () => {
  const cell = { dataset: "musique", reader_policy: "single" }, run = hostedRun(), job = hostedJob(cell.dataset, cell.reader_policy,88);
  const env = { GITHUB_RUN_ID: "43", GITHUB_SHA: head, GITHUB_WORKFLOW_SHA: head, EVAL_SOURCE_REVISION: head, GITHUB_REF: "refs/heads/feature",
    GITHUB_WORKFLOW_REF: repository+"/.github/workflows/run-evaluation.yml@refs/heads/feature", GITHUB_RUN_ATTEMPT: "1", GITHUB_JOB: "datasets",
    GITHUB_ACTIONS: "true", RUNNER_ENVIRONMENT: "github-hosted", RUNNER_NAME: "native", GITHUB_ACTOR: "owner", GITHUB_TRIGGERING_ACTOR: "second", EVAL_HOP_GATE: "2:3:4" };
  const bind = (run,rows,extra={},scoring=true) => currentRerankJobs({ ...env, ...extra },
    async k => k.includes("/attempts/") ? { total_count: rows.length, jobs: rows } : run, [cell], scoring);
  const binding = (await bind(run,[job]))["musique/single"];
  assert.deepEqual(binding, { version: 3, workflow_run_id: "43", job_id: "88", run_attempt: 1, workflow_sha: head, head_ref: env.GITHUB_REF,
    preview_status_id: "2", production_e2e_status_id: "3", repository_ci_status_id: "4" });
  for (const diff of [{id:44}, {run_attempt:2}, {head_branch:"other"}, {head_sha:"a".repeat(40)}, {head_repository:{full_name:"fork/x"}},
    {actor:{login:"other"}}, {triggering_actor:{login:"other"}}, {event:"push"}, {path:"other.yml"}])
      await assert.rejects(bind({...run,...diff},[job]));
  for (const diff of [{run_id:42}, {run_attempt:2}, {runner_id:null}, {runner_name:"other"}, {name:"Unknown"}, {status:"queued"}, {labels:["self-hosted","ubuntu-latest"]}])
    await assert.rejects(bind(run,[{...job,...diff}]));
  for (const diff of [{GITHUB_JOB:"aggregate"}, {GITHUB_RUN_ATTEMPT:"2"}, {EVAL_HOP_GATE:"2:3:2"}, {RUNNER_NAME:""}, {RUNNER_ENVIRONMENT:"self-hosted"}])
    await assert.rejects(bind(run,[job],diff));
  await assert.rejects(bind(run,[job,{...job,id:89}]));
  await assert.rejects(bind(run,[job,{...job,id:89,name:"decoy"}]), /unique active job/);
  assert.equal((await bind(run,[{...job,status:"completed"}],{},false))["musique/single"].job_id, "88");
  await assert.rejects(bind(run,[{...job,status:"completed"},{...hostedJob("bad","single",99),status:"completed"}],{},false));
});
