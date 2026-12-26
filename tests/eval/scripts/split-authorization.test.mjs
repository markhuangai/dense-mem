import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import dispatch from "../../../.github/scripts/evaluation-dispatch.cjs";
import { scoringRoster } from "../../../.github/scripts/evaluation-policy.mjs";
import { readWorkflow, runStep } from "../../uat/workflow_helpers.mjs";
import { main } from "./workflow.mjs";

const repository = "markhuangai/dense-mem";
const head = "b".repeat(40);
const base = "c".repeat(40);
const image = `ghcr.io/${repository}-preview:test-42@sha256:${"a".repeat(64)}`;
const pull = { number: 42, state: "open", draft: false, user: { login: "owner" },
  base: { ref: "main", sha: base, repo: { full_name: repository } },
  head: { ref: "feature", sha: head, repo: { full_name: repository } } };

test("standalone evaluation pins any supported image without consulting PR validation", async t => {
  const context = { repo: { owner: "markhuangai", repo: "dense-mem" }, eventName: "workflow_dispatch",
    ref: "refs/heads/feature", sha: head, runAttempt: 1, actor: "owner" };
  const manual = await readWorkflow("run-evaluation.yml");
  const request = manual.jobs.authorize.steps.find(step => step.id === "request");
  const execute = new (Object.getPrototypeOf(async () => {}).constructor)("github", "context", "core", "require", "process", request.with.script);
  const run = async (tag, source = context, pulls = [pull]) => {
    const github = { paginate: (fn, args) => fn(args), rest: {
      pulls: { list: args => {
        assert.equal(args.head, "markhuangai:feature");
        assert.equal(args.base, "main");
        return pulls;
      } },
      repos: { getCollaboratorPermissionLevel: () => ({ data: { permission: "admin" } }),
        listCommitStatusesForRef: () => assert.fail("Unexpected PR validation lookup") },
    } };
    const outputs = {};
    await execute(github, source, { setOutput: (key, value) => { outputs[key] = value; } }, () => dispatch,
      { env: { TRIGGERING_ACTOR: "owner", INPUT_MODE: "live", INPUT_IMAGE: tag } });
    return outputs;
  };
  for (const inputs of [{ reader_mode: "both" }, { reader_mode: "single multiple" }, { multi_hop: "0" }]) {
    await assert.rejects(run("test-42", { ...context, payload: { inputs } }), /Invalid reader_mode|Invalid multi_hop/);
  }
  const accepted = await run("test-42");
  assert.deepEqual(accepted, { pr_number: "42", source_revision: head, image: image.split("@")[0] });
  for (const pulls of [[], [pull,pull], [{...pull, draft:true}], [{...pull, user:{login:"other"}}],
    [{...pull, head:{...pull.head, sha:base}}], [{...pull, head:{...pull.head, repo:{full_name:"other/fork"}}}]])
    await assert.rejects(run("v2.9.7", context, pulls), /own open/);
  for (const inputs of [{recall_trial:""}, {recall_trial:"rerank"}, {end_campaign:"true"}, {evaluation_phase:"retrieval"}])
    await assert.rejects(run("test-42", {...context, payload:{inputs}}), /retired/);
  await assert.rejects(run("ghcr.io/other/image:v1"), /outside/);
  assert.equal(manual.jobs.authorize.permissions.statuses, undefined);
  assert.equal(manual.jobs.evaluation.with.eligibility_gate, undefined);
  assert.equal(manual.jobs.authorize.outputs.evaluation_policy, undefined);
  assert.equal(manual.jobs.evaluation.with.image, "${{ needs.authorize.outputs.image }}");
  const step = runStep(manual.jobs.authorize, "docker pull");
  const policy = /^node --input-type=module <<'NODE'\n([\s\S]*?)^NODE$/m.exec(step.run)?.[1];
  assert.ok(policy);
  const dir = mkdtempSync(join(tmpdir(), "eval-dispatch-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const env = { RUNNER_TEMP: dir, GITHUB_REPOSITORY: repository, GITHUB_SHA: head,
    GITHUB_OUTPUT: join(dir, "output"), GITHUB_STEP_SUMMARY: join(dir, "summary") };
  const canonical = `ghcr.io/${repository}-preview@${image.split("@")[1]}`;
  const release = `ghcr.io/${repository}@${image.split("@")[1]}`;
  const resolve = (pin, { mode = "live", workers = "", number = "42", revision = head, digests = [canonical], labels = {} } = {}) => {
    const metadata = { Os: "linux", Architecture: "amd64", RepoDigests: digests, Config: { Labels: {
      "org.opencontainers.image.variant": "production", "org.opencontainers.image.source": `https://github.com/${repository}`,
      "org.opencontainers.image.revision": revision, "io.dense-mem.preview.pr": number,
      "io.dense-mem.preview.head": revision, "io.dense-mem.preview.main": base, ...labels,
    } } };
    writeFileSync(join(dir, "evaluation-image.json"), JSON.stringify([metadata]));
    writeFileSync(env.GITHUB_OUTPUT, "");
    const result = spawnSync(process.execPath, ["--input-type=module"], {
      input: policy, encoding: "utf8", cwd: new URL("../../../", import.meta.url),
      env: { ...env, INPUT_MODE: mode, INPUT_ANSWER_WORKERS: workers, REQUESTED_IMAGE: pin.image },
    });
    assert.ifError(result.error);
    return { ...result, output: Object.fromEntries(readFileSync(env.GITHUB_OUTPUT, "utf8").trim().split("\n").filter(Boolean).map(line => line.split("="))) };
  };
  const pinned = resolve(accepted);
  assert.equal(pinned.status, 0, pinned.stderr);
  assert.equal(resolve(accepted, { workers: "6" }).output.answer_workers, "6");
  const scoring = (await readWorkflow("evaluation.yml")).jobs.datasets;
  const authorization = scoring.steps.find(step => step.id === "authorization");
  assert.equal(authorization.env.SOURCE_PR, "${{ inputs.pr_number }}");
  const authorize = new (Object.getPrototypeOf(async () => {}).constructor)("github", "context", "core", "require", "process", authorization.with.script);
  const check = (pr, revision) => authorize({}, context, {}, name => name.endsWith("evaluation-dispatch.cjs") ? {
    evaluationSource: async () => ({ ...pull, base: { ...pull.base, sha: revision } }),
  } : { requireDispatchAdmins: async () => {} }, { env: {
    GITHUB_RUN_ATTEMPT: "1", GITHUB_JOB: "datasets", SOURCE_PR: pr,
  } });
  await check("42", base);
  await assert.rejects(check("43", base), /source changed/);
  await check("42", head);
  assert.deepEqual(pinned.output, {image:canonical, answer_workers:"4", image_revision:head});
  for (const tag of [image, canonical]) assert.deepEqual(resolve(await run(tag)).output, pinned.output);
  const moved = canonical.replace(/a{64}$/, "d".repeat(64));
  assert.notEqual(resolve(accepted, {digests:[moved]}).output.image, pinned.output.image);
  assert.equal(pinned.output.image, canonical);
  for (const ref of [context.ref, "refs/heads/main"]) {
    const source = {...context,ref};
    for (const tag of ["v2.9.7", "v2.9.7-rc.7", release, "test-43"]) {
      const preview = tag === "test-43";
      const target = preview ? canonical : release;
      const result = resolve(await run(tag,source), {number:"43", revision:base, digests:[target]});
      assert.equal(result.status, 0, result.stderr);
      assert.deepEqual(result.output,{image:target, answer_workers:"4",image_revision:base});
    }
  }
  assert.equal(resolve(await run("test-42", {...context,ref:"refs/heads/main"})).output.image,canonical);
  assert.equal(resolve(accepted, {mode:"fixtures"}).output.image,canonical);
  for (const result of [resolve(await run(image), {digests:[moved]}), resolve(accepted,{digests:[]}),
    resolve(accepted,{digests:[canonical,moved]}), resolve(accepted,{workers:"3"}), resolve(accepted,{number:"43"}),
    resolve(accepted,{labels:{"io.dense-mem.preview.head":base}})]) {
    assert.equal(result.status, 1);
    assert.deepEqual(result.output,{});
  }

  await t.test("the pinned preview drives the shared matrix", async () => {
    const { datasets } = JSON.parse(readFileSync(new URL("../datasets.json", import.meta.url)));
    writeFileSync(env.GITHUB_OUTPUT, "");
    await main("matrix", { ...env, GITHUB_ACTIONS: "true", RUNNER_ENVIRONMENT: "github-hosted", GITHUB_RUN_ID: "43",
      GITHUB_RUN_ATTEMPT: "1", GITHUB_EVENT_NAME: context.eventName, GITHUB_REF: context.ref, GITHUB_WORKFLOW_SHA: context.sha,
      GITHUB_WORKFLOW_REF: `${repository}/.github/workflows/run-evaluation.yml@${context.ref}`,
      EVAL_MODE: "live", EVAL_PHASE: "answers", EVAL_ANSWER_WORKERS: "6",
      EVAL_SOURCE_REPOSITORY: repository,
      EVAL_SOURCE_REVISION: accepted.source_revision, EVAL_SEED_VERSION: "20261217T022244000Z-v2.9.6",
      EVAL_IMAGE: pinned.output.image, EVAL_IMAGE_REVISION: pinned.output.image_revision });
    const matrix = /^matrix=(.*)$/m.exec(readFileSync(env.GITHUB_OUTPUT, "utf8"))?.[1];
    assert.deepEqual(JSON.parse(matrix).include, datasets.map(dataset => ({
      dataset: dataset.id, roster_sha256: scoringRoster(dataset, "full").roster_sha256,
    })));
  });
});
