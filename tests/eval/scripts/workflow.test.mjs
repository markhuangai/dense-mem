import { topicComparison, topicSummary } from "./topic-comparison.mjs";
import { checkSmokeReport } from "./heading-backfill.mjs";
import { headingPolicy } from "./heading-admission.mjs";
import { readArchivedTrial } from "./archived-trial.mjs";
import { evaluationSummary } from "./report.mjs";
import { renderTrialComparison } from "./trial-comparison.mjs";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import workflowEvents from "../../../.github/scripts/workflow-events.cjs";
import dispatch from "../../../.github/scripts/evaluation-dispatch.cjs";
import imagePolicy from "../../../.github/scripts/image-release-policy.cjs";
import { initialAssignment, resolveSetting, resolveImportWorkers, requireEvaluationImportSupport, configuration, requireRunner, registryMatrix, scoringRoster, aggregate, aggregateSplit, splitManifest, aggregateRetrieval, retrievalPasses, ownedResource, resolveEvaluationImage, sha256 } from "../../../.github/scripts/evaluation-policy.mjs";
import { readWorkflow, workflowJob, runStep } from "../../uat/workflow_helpers.mjs";
import { serverEnvironment, decisionEnvironment, privateEnvironment, databaseCapacity, startupTimings, control, location, main, setup, runBinary, retrievalCampaign } from "./workflow.mjs";

const registry = JSON.parse(fs.readFileSync(new URL("../datasets.json", import.meta.url)));
const valid = { DENSE_MEM_EVAL_MODEL: "configured-model", DENSE_MEM_EVAL_CONTEXT_WINDOW_TOKENS: "300000", DENSE_MEM_EVAL_IMPORT_WORKERS: "10", DENSE_MEM_EVAL_VERIFIER_URL: "https://provider.example/v1", DENSE_MEM_EVAL_EMBED_URL: "https://api.openai.com/v1", DENSE_MEM_EVAL_API_KEY: "generation-canary", DENSE_MEM_EVAL_EMBED_API_KEY: "embedding-canary", WORKFLOW_EMBEDDING_MODEL: "text-embedding-3-small", WORKFLOW_EMBEDDING_DIMENSIONS: "1536" };

const repository = "markhuangai/dense-mem";
const taggedImage = `ghcr.io/${repository}:candidate`;
const pinnedImage = `ghcr.io/${repository}@sha256:${"a".repeat(64)}`;
const revision = "b".repeat(40);
const inspectedImage = { Os: "linux", Architecture: "amd64", RepoDigests: [pinnedImage], Config: { Labels: { "org.opencontainers.image.variant": "production", "org.opencontainers.image.source": `https://github.com/${repository}`, "org.opencontainers.image.revision": revision } } };

test("the local runtime rejects the retired ontology preparation operation", async (t) => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "retired-ontology-"));
  t.after(() => fs.rmSync(root, { recursive: true }));
  const env = { ...valid, EVAL_MODE: "live", EVAL_DATASET: "hotpotqa",
    EVAL_LOCAL_SEED_ID: `local-${"a".repeat(32)}`, EVAL_LOCAL_SEED_ROOT: root };
  await assert.rejects(setup(env, { operation: "bake-ontology" }), /only public seed preparation and restore verification/);
  assert.equal(fs.existsSync(location(env).stateFile), false);
});

test("startup measurements separate migration from subsequent readiness and reject unavailable boundaries", () => {
  const start = Date.parse("2026-11-16T16:00:00Z");
  const logs = ["non-JSON startup output", { time: new Date(start).toISOString(), msg: "running postgres migrations" }, { time: new Date(start + 1200).toISOString(), msg: "postgres migrations completed" }].map((event) => typeof event === "string" ? event : JSON.stringify(event)).join("\n");
  assert.deepEqual(startupTimings(logs, start + 2000), { migration: 1200, readiness: 800 });
  for (const invalid of ["", logs.split("\n").slice(0, -1).join("\n"), logs.replace("16:00:01.200", "15:59:59.000")]) assert.throws(() => startupTimings(invalid, start + 2000), /unavailable/);
  assert.throws(() => startupTimings(logs, start + 1000), /unavailable/);
});

test("evaluation requires an image supporting configurable import admission", () => {
  for (const marker of [undefined, "", "unknown", "configurable"]) {
    const inspected = structuredClone(inspectedImage);
    if (marker !== undefined) inspected.Config.Labels["io.dense-mem.postgres-advisory-lock-concurrency"] = marker;
    if (marker === "configurable") assert.doesNotThrow(() => requireEvaluationImportSupport(inspected));
    else assert.throws(() => requireEvaluationImportSupport(inspected), /newer.*image/i);
  }
  const inspected = structuredClone(inspectedImage);
  const labels = inspected.Config.Labels;
  labels["io.dense-mem.postgres-advisory-lock-concurrency"] = "configurable";
  assert.throws(() => requireEvaluationImportSupport(inspected, { skipAISecurityReview: true }), /locked public seed admission/);
  labels["io.dense-mem.public-seed-admission"] = "locked-requests-v1";
  assert.doesNotThrow(() => requireEvaluationImportSupport(inspected, { skipAISecurityReview: true }));
});

test("manual evaluation resolves release and preview image references", () => {
  const resolve = image => dispatch.imageReference(image, repository);
  const previewTagged = `ghcr.io/${repository}-preview:test-777`;
  const previewPinned = `ghcr.io/${repository}-preview@sha256:${"a".repeat(64)}`;
  assert.equal(resolve("test-777"), previewTagged);
  for (const image of [taggedImage, previewTagged, previewPinned, pinnedImage]) assert.equal(resolve(image), image);
  for (const tag of ["v2.8.1-rc.6", "v2.8.1"]) {
    const image = `ghcr.io/${repository}:${tag}`;
    assert.equal(resolve(tag), image);
    assert.equal(resolve(image), image);
  }
  for (const image of ["ghcr.io/other/project:latest", `ghcr.io/${repository}-e2e:run-1-1`,
    `ghcr.io/${repository}-preview:latest`, `${taggedImage}\ncommand`]) assert.throws(() => resolve(image));
});

test("image resolution freezes a production or preview digest and rejects changed or unrelated metadata", () => {
  for (const reference of [taggedImage, pinnedImage, `${taggedImage}@${pinnedImage.split("@")[1]}`]) {
    assert.deepEqual(resolveEvaluationImage(reference, repository, inspectedImage), { image: pinnedImage, revision });
  }
  const previewTagged = `ghcr.io/${repository}-preview:test-777`;
  const previewPinned = `ghcr.io/${repository}-preview@sha256:${"a".repeat(64)}`;
  const previewInspected = { ...inspectedImage, Config: { Labels: { ...inspectedImage.Config.Labels, "io.dense-mem.preview.pr": "777", "io.dense-mem.preview.head": revision } }, RepoDigests: [previewPinned] };
  for (const reference of [previewTagged, previewPinned, `${previewTagged}@${previewPinned.split("@")[1]}`]) {
    assert.deepEqual(resolveEvaluationImage(reference, repository, previewInspected), { image: previewPinned, revision });
  }
  assert.throws(() => resolveEvaluationImage(previewTagged, repository, inspectedImage), /Preview identity/);
  assert.throws(() => resolveEvaluationImage(`ghcr.io/${repository}-e2e:run-1-1`, repository, inspectedImage), /Dense-Mem GHCR repository/);
  for (const change of [
    { Os: "windows" }, { Architecture: "arm64" }, { Config: {} },
    { RepoDigests: [] }, { RepoDigests: ["ghcr.io/other/project@sha256:" + "a".repeat(64)] },
    { RepoDigests: [pinnedImage, `ghcr.io/${repository}@sha256:${"c".repeat(64)}`] },
  ]) assert.throws(() => resolveEvaluationImage(taggedImage, repository, { ...inspectedImage, ...change }));
  for (const [key, value] of [["variant", "development"], ["source", "https://github.com/other/project"], ["revision", "main"]]) {
    const labels = { ...inspectedImage.Config.Labels, [`org.opencontainers.image.${key}`]: value };
    assert.throws(() => resolveEvaluationImage(taggedImage, repository, { ...inspectedImage, Config: { Labels: labels } }));
  }
  assert.throws(() => resolveEvaluationImage(`ghcr.io/${repository}@sha256:${"c".repeat(64)}`, repository, inspectedImage), /digest/);
});

test("evaluation runner setup accepts pinned production and preview images and rejects non-preview or E2E repositories", async (t) => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "eval-image-validation-"));
  t.after(() => fs.rmSync(root, { recursive: true, force: true }));
  const digest = `sha256:${"a".repeat(64)}`;
  const baseEnv = {
    ...valid,
    EVAL_MODE: "live",
    EVAL_DATASET: "hotpotqa",
    EVAL_LOCAL_SEED_ID: `local-${"a".repeat(32)}`,
    EVAL_LOCAL_SEED_ROOT: root,
    EVAL_SOURCE_REVISION: revision,
    EVAL_SEED_IMAGE: `ghcr.io/markhuangai/dense-mem-eval-postgres@${digest}`,
    EVAL_MODEL_DEADLINE_EPOCH: "0",
  };
  for (const accepted of [
    `ghcr.io/${repository}@${digest}`,
    `ghcr.io/${repository}-preview@${digest}`,
    `ghcr.io/${repository}-preview:test-42@${digest}`,
  ]) {
    await assert.rejects(
      setup({ ...baseEnv, EVAL_IMAGE: accepted }, { operation: "verify-seed" }),
      /Runner model deadline is invalid/,
      `expected ${accepted} to pass image validation`,
    );
  }
  for (const rejected of [
    `ghcr.io/${repository}-e2e@${digest}`,
    `ghcr.io/${repository}-preview:latest@${digest}`,
    `ghcr.io/${repository}-preview:test-42`,
  ]) {
    await assert.rejects(
      setup({ ...baseEnv, EVAL_IMAGE: rejected }, { operation: "verify-seed" }),
      /Immutable runner source and image are required/,
      `expected ${rejected} to fail image validation`,
    );
  }
});

test("manual workflow accepts an image without PR inputs and keeps credentials in the reusable job", async () => {
  const workflow = await readWorkflow("run-evaluation.yml");
  assert.deepEqual(Object.keys(workflow.on), ["workflow_dispatch"]);
  const inputs = workflow.on.workflow_dispatch.inputs;
  assert.equal(inputs.image.required, true); assert.equal(inputs.pr_number, undefined);
  assert.equal(inputs.mode.default, "live"); assert.deepEqual(inputs.mode.options, ["live", "fixtures"]);
  assert.equal(inputs.scoring_set.type, "choice");
  assert.deepEqual(inputs.scoring_set.options, ["full", "quick-100", "smoke-10"]);
  assert.equal(inputs.smoke, undefined);
  const authorize = workflowJob(workflow, "authorize");
  const request = authorize.steps.find((step) => step.id === "request");
  assert.match(request.with.script, /authorizeDispatch/);
  assert.equal(authorize.steps[0].with.ref, "${{ github.workflow_sha }}");
  assert.equal(workflow.jobs.evaluation.with.pr_number, "${{ needs.authorize.outputs.pr_number }}");
  assert.equal(workflow.jobs.evaluation.with.benchmark_base, undefined);
  assert.match(request.with.script, /core.setOutput\("source_revision", context.sha\)/);
  for (const step of authorize.steps) {
    assert.doesNotMatch(JSON.stringify(step.env || {}), /secrets\./);
    if (step.uses?.startsWith("docker/login-action@") || step.id === "image") assert.equal(step.if, undefined);
  }
  const resolve = runStep(authorize, "docker pull");
  assert.equal(resolve.env.REQUESTED_IMAGE, "${{ steps.request.outputs.image }}");
  assert.match(resolve.run, /resolveEvaluationImage/); assert.match(resolve.run, /"\$\{REQUESTED_IMAGE\}"/);
  assert.doesNotMatch(resolve.run, /\$\{\{ inputs\./);
  const evaluation = workflowJob(workflow, "evaluation");
  assert.equal(evaluation.uses, "./.github/workflows/evaluation.yml");
  assert.equal(evaluation.with.image, "${{ needs.authorize.outputs.image }}");
  assert.equal(evaluation.with.source_revision, "${{ needs.authorize.outputs.source_revision }}");
  assert.equal(evaluation.with.model, "dense-mem-testing"); assert.equal(evaluation.with.context_window_tokens, "500000");
});

test("manual evaluation withholds all live settings and credentials from fixtures", async () => {
  const sources = {
    "eval-model": "secrets.DENSE_MEM_EVAL_MODEL",
    "eval-context-window": "secrets.DENSE_MEM_EVAL_CONTEXT_WINDOW_TOKENS",
    "eval-verifier-url": "(vars.DENSE_MEM_EVAL_VERIFIER_URL || secrets.DENSE_MEM_EVAL_VERIFIER_URL)",
    "eval-embedding-url": "'https://api.openai.com/v1'",
    "eval-api-key": "secrets.DENSE_MEM_EVAL_API_KEY",
    "eval-embedding-api-key": "secrets.DENSE_MEM_EVAL_EMBED_API_KEY",
    "eval-decision-api-key": "inputs.enable_decision_api && secrets.DENSE_MEM_EVAL_DECISION_API_KEY",
    "eval-team-api-key": "secrets.DENSE_MEM_EVAL_TEAM_API_KEY",
    "eval-database-password": "secrets.DENSE_MEM_EVAL_DATABASE_PASSWORD",
  };
  const job = workflowJob(await readWorkflow("run-evaluation.yml"), "evaluation");
  assert.equal(job.with.mode, "${{ inputs.mode }}");
  const expected = Object.fromEntries(Object.entries(sources).map(([name, source]) =>
    [name, "${{ inputs.mode == 'live' && " + source + " || '' }}"]));
  assert.deepEqual(job.secrets, expected);
  const workflow = await readWorkflow("evaluation.yml");
  assert.equal(workflow.on.workflow_call.secrets["eval-decision-api-key"].required, false);
  const datasets = workflowJob(workflow, "datasets");
  assert.equal(datasets.env.EVAL_SOURCE_PR, "${{ inputs.pr_number }}");
  assert.equal(datasets.env.EVAL_PR_NUMBER, undefined);
  const score = runStep(datasets, "exec node tests/eval/scripts/workflow.mjs run");
  assert.equal(score.env.DENSE_MEM_EVAL_DECISION_API_KEY, "${{ inputs.mode == 'live' && inputs.enable_decision_api && secrets.eval-decision-api-key || '' }}");
  assert.equal(JSON.stringify(workflow.jobs).match(/secrets\.eval-decision-api-key/g)?.length, 1);
  const authorization = datasets.steps.findIndex(step => step.id === "authorization");
  assert.ok(authorization >= 0 && authorization < datasets.steps.indexOf(score));
});

async function standaloneRequest() {
  const workflow = await readWorkflow("run-evaluation.yml");
  const script = workflowJob(workflow, "authorize").steps.find((step) => step.id === "request").with.script;
  const execute = new (Object.getPrototypeOf(async () => {}).constructor)("github", "context", "core", "require", "process", script);
  return async (github, context, env) => {
    const outputs = {};
    await execute(github, context, { setOutput: (key, value) => { outputs[key] = value; } }, file => {
      assert.equal(file, "./.github/scripts/evaluation-dispatch.cjs");
      return dispatch;
    }, { env });
    return outputs;
  };
}

test("main accepts both modes without PR lookups and checks both dispatch actors", async () => {
  const run = await standaloneRequest();
  const context = { repo: { owner: "markhuangai", repo: "dense-mem" }, eventName: "workflow_dispatch",
    actor: "initiator", ref: "refs/heads/main", runAttempt: 1, sha: revision };
  const github = { rest: { repos: { getCollaboratorPermissionLevel: async ({ username }) =>
    ({ data: { permission: username === "writer" ? "write" : "admin" } }) } } };
  const env = { INPUT_IMAGE: "candidate", INPUT_MODE: "live", TRIGGERING_ACTOR: "trigger" };
  for (const mode of ["live", "fixtures"]) {
    assert.deepEqual(await run(github, context, { ...env, INPUT_MODE: mode }), { source_revision: revision, image: taggedImage });
  }
  const both = { reader_mode: "single+multiple" };
  const dispatchSet = (inputs, mode = "live") => run(github, { ...context, payload: { inputs } }, { ...env, INPUT_MODE: mode });
  await dispatchSet({ scoring_set: "quick-100" });
  await dispatchSet({ scoring_set: "quick-100", ...both, multi_hop: "false" });
  for (const scoring_set of ["smoke-10", "quick-100", "full"]) {
    for (const enable_topics of [true, false]) for (const enable_decision_api of [true, false]) {
      await dispatchSet({ scoring_set, enable_topics, enable_decision_api });
    }
  }
  await dispatchSet({ scoring_set: "full" }, "fixtures");
  for (const fields of [{ smoke: "true" }, { smoke: false }, { scoring_set: "100" }, { scoring_set: "" },
    { topic_baseline: false }, { decision_provider: "configured" }, { scoring_set: "smoke-10", multi_hop: "false" }]) {
    await assert.rejects(dispatchSet(fields), /retired|scoring_set|Smoke requires/);
  }
  for (const scoring_set of ["quick-100", "smoke-10"]) {
    await assert.rejects(dispatchSet({ scoring_set, enable_decision_api: true }, "fixtures"), /Fixtures require|Smoke requires/);
  }
  for (const multi_hop of [true, "true", undefined]) {
    const request = { ...context, payload: { inputs: { ...both, multi_hop } } };
    await assert.rejects(run(github, request, env), /reader_mode=single.*multi_hop=false/);
    await run(github, request, { ...env, INPUT_MODE: "fixtures" });
  }
  for (const multi_hop of [false, "false"]) {
    await run(github, { ...context, payload: { inputs: { ...both, multi_hop } } }, env);
  }
  for (const change of [{ ref: "refs/tags/main" }, { runAttempt: 2 }, { actor: "writer" }]) {
    await assert.rejects(run(github, { ...context, ...change }, env), /Select a branch|fresh workflow|admins/);
  }
  await assert.rejects(run(github, { ...context, payload: { inputs: { recall_trial: "split" } } }, env), /retired/);
  for (const change of [{ TRIGGERING_ACTOR: "writer" }, { TRIGGERING_ACTOR: "" }, { INPUT_MODE: "none" }, { INPUT_MODE: "unknown" }, { INPUT_MODE: "replay" }]) {
    await assert.rejects(run(github, context, { ...env, ...change }), /admins|actor|mode/);
  }
});

test("production authorization rejects candidate artifacts on every non-release caller", async () => {
  const workflow = await readWorkflow("production-image-e2e.yml");
  const script = workflowJob(workflow, "authorize").steps.find((step) => step.id === "resolve").with.script;
  const execute = new (Object.getPrototypeOf(async () => {}).constructor)("github", "context", "core", "require", "process", script);
  for (const eventName of ["pull_request_target", "pull_request", "workflow_dispatch", "push"]) {
    const logs = [];
    const context = { repo: { owner: "markhuangai", repo: "dense-mem" }, eventName, runId: 100, runAttempt: 1, actor: "owner" };
    const core = { info: line => logs.push(JSON.parse(line)), error: line => logs.push(JSON.parse(line)),
      setOutput: () => assert.fail("Rejected candidate must not publish outputs") };
    const requirePolicy = file => {
      if (file.endsWith("workflow-events.cjs")) return workflowEvents;
      if (file.endsWith("image-release-policy.cjs")) return imagePolicy;
      assert.fail(`Unexpected helper: ${file}`);
    };
    await assert.rejects(execute({}, context, core, requirePolicy, { env: { INPUT_CANDIDATE: "{}" } }), /candidate artifacts require the automatic release caller/);
    assert.equal(logs.at(-1).event, "production_authorization");
    assert.equal(logs.at(-1).outcome, "failure");
    assert.equal(logs.at(-1).run_id, 100);
  }
});

test("manual production E2E still requires the trusted preview publishing attempt", async () => {
  const workflow = await readWorkflow("production-image-e2e.yml");
  const script = workflowJob(workflow, "authorize").steps.find((step) => step.id === "resolve").with.script;
  const execute = new (Object.getPrototypeOf(async () => {}).constructor)("github", "context", "core", "require", "process", script);
  const target = `https://github.com/${repository}/actions/runs/100`;
  const pull = { number: 42, state: "open", draft: false, user: { login: "owner" }, base: { ref: "main", sha: "c".repeat(40) }, head: { ref: "feature", sha: revision, repo: { full_name: repository } } };
  const context = { repo: { owner: "markhuangai", repo: "dense-mem" }, actor: "owner", serverUrl: "https://github.com", eventName: "workflow_dispatch", ref: "refs/heads/feature", sha: revision, runAttempt: 1 };
  const statuses = [{ id: 2, context: "PR test image policy", state: "success", description: "Published test-42 (run 100, attempt 1).", target_url: target }, { id: 3, context: "Production image E2E", state: "success", creator: { login: "github-actions[bot]" }, target_url: target }];
  const published = { id: 100, head_sha: revision, run_attempt: 1, event: "pull_request_target", path: ".github/workflows/pr-test-image.yml", display_title: "PR test image: PR #42", conclusion: "failure" };
  const jobs = [{ name: "Publish trusted preview", status: "completed", conclusion: "success", run_attempt: 1 }];
  const previewPinnedImage = `ghcr.io/${repository}-preview:test-42@sha256:${"a".repeat(64)}`;
  const receipt = { version: 1, pr_number: 42, source_sha: revision, image: previewPinnedImage, run_id: "100", run_attempt: "1", trusted_revision: "c".repeat(40) };
  const comments = [{ user: { login: "github-actions[bot]" }, body: imagePolicy.formatPreviewReceipt(receipt, target) }];
  const github = { paginate: (method, args) => method(args), rest: {
    repos: { getCollaboratorPermissionLevel: async () => ({ data: { permission: "admin" } }), listCommitStatusesForRef: async () => statuses }, pulls: { get: async () => ({ data: pull }) }, issues: { listComments: async () => comments },
    actions: { getWorkflowRunAttempt: async ({ run_id, attempt_number }) => { assert.equal(run_id, 100); assert.equal(attempt_number, 1); return { data: published }; }, listJobsForWorkflowRunAttempt: async ({ run_id, attempt_number }) => { assert.equal(run_id, 100); assert.equal(attempt_number, 1); return jobs; } },
  } };
  let outputs;
  const env = { INPUT_PR_NUMBER: "42", TRIGGERING_ACTOR: "owner" };
  const run = () => {
    outputs = {};
    return execute(github, context, { info() {}, error() {}, setOutput: (key, value) => { outputs[key] = value; } }, (file) => file.endsWith("workflow-events.cjs") ? workflowEvents : file.endsWith("evaluation-dispatch.cjs") ? dispatch : imagePolicy, { env });
  };
  for (const state of ["failure", "pending", "success"]) {
    statuses[1].state = state;
    await run();
    assert.equal(outputs.image, previewPinnedImage);
  }
  statuses.pop();
  for (const change of [{ state: "closed" }, { draft: true }, { head: { ...pull.head, repo: { full_name: "other/fork" } } }]) {
    const original = { ...pull }; Object.assign(pull, change);
    await assert.rejects(run(), /own open/); Object.assign(pull, original);
  }
  const base = pull.base.sha;
  pull.base.sha = "d".repeat(40);
  await assert.rejects(run(), /trusted base/);
  pull.base.sha = base;
  statuses[0].state = "pending";
  await assert.rejects(run(), /policy status is pending/); statuses[0].state = "success";
  for (const change of [{ head_sha: "d".repeat(40) }, { path: ".github/workflows/other.yml" }, { display_title: "PR test image: PR #43" }]) {
    const original = { ...published }; Object.assign(published, change);
    await assert.rejects(run(), /workflow receipt is invalid/); Object.assign(published, original);
  }
  published.run_attempt = 2;
  await assert.rejects(run(), /workflow receipt is invalid/); published.run_attempt = 1;
  jobs[0].conclusion = "failure";
  await assert.rejects(run(), /publish job did not pass/); jobs[0].conclusion = "success";
  comments[0].body = imagePolicy.formatPreviewReceipt({ ...receipt, run_attempt: "2" }, target);
  await assert.rejects(run(), /preview receipt is missing/); comments[0].body = imagePolicy.formatPreviewReceipt(receipt, target);
  await run(); assert.equal(outputs.image, previewPinnedImage);
});

test("isolated server admits configured import workers while preserving other limits and private routing", () => {
  const environment = serverEnvironment({ ...configuration(valid), importWorkers: 10 }, { EVAL_CONTROL_TOKEN: "control-canary", EVAL_DATABASE_PASSWORD: "database-canary", ...valid });
  const maximumCalls = Math.max(...registry.datasets.map((dataset) => dataset.corpus.rows * 6 + dataset.questions.rows * 2 * 8 + 1));
  assert.ok(Number(environment.RATE_LIMIT_PER_MINUTE) >= maximumCalls);
  assert.equal(environment.AI_VERIFIER_MAX_CONCURRENCY, "10");
  assert.equal(environment.AI_API_URL, "https://api.openai.com/v1");
  assert.equal(environment.AI_API_EMBEDDING_MODEL, "text-embedding-3-small");
  assert.equal(environment.AI_API_EMBEDDING_DIMENSIONS, "1536");
  assert.equal(environment.AI_API_EMBEDDING_MAX_CONCURRENCY, "2");
  assert.equal(environment.AI_VERIFIER_API_KEY, valid.DENSE_MEM_EVAL_API_KEY);
  assert.equal(environment.AI_API_KEY, valid.DENSE_MEM_EVAL_EMBED_API_KEY);
  assert.equal(environment.CONTROL_PORTAL_TOKEN, "control-canary");
  assert(!Object.hasOwn(environment, "RECALL_MULTI_HOP_ENABLED"));
  assert.equal(environment.POSTGRES_PASSWORD, "database-canary");
  const fixture = serverEnvironment({ model: "fixture", context: 300000, importWorkers: 10, verifier: "http://fixture-provider:8787/v1", embedding: "http://fixture-provider:8787/v1" }, {});
  assert.equal(fixture.AI_VERIFIER_API_URL, "http://fixture-provider:8787/v1");
  assert.equal(fixture.AI_API_URL, "http://fixture-provider:8787/v1");
  assert.equal(fixture.AI_API_EMBEDDING_MODEL, "text-embedding-3-small");
  assert.equal(fixture.AI_API_EMBEDDING_DIMENSIONS, "1536");
});

test("live scoring configures the same OpenAI Decisions route for every image and isolates the key", () => {
  const env = { ...valid, EVAL_MODE: "live", EVAL_PHASE: "answers" };
  for (const image of ["test-1100", "v3.0.0-rc.1", "v3.0.0"]) {
    for (const key of [valid.DENSE_MEM_EVAL_EMBED_API_KEY, valid.DENSE_MEM_EVAL_API_KEY, "decision-canary"]) {
      const scoring = { ...env, EVAL_DECISION_PROVIDER: "configured", EVAL_REQUESTED_IMAGE: image, DENSE_MEM_EVAL_DECISION_API_KEY: key };
      const server = serverEnvironment({ ...configuration(scoring), decisions: decisionEnvironment(scoring, "run") }, env);
      assert.deepEqual(Object.fromEntries(Object.entries(server).filter(([name]) => name.startsWith("AI_DECISION_"))), {
        AI_DECISION_PROVIDER: "openai", AI_DECISION_API_URL: "https://api.openai.com/v1",
        AI_DECISION_API_KEY: key, AI_DECISION_MODEL: "gpt-6-luna",
        AI_DECISION_MAX_INPUT_TOKENS: "32000", AI_DECISION_MAX_QUESTION_INPUT_TOKENS: "32000",
        AI_DECISION_TIMEOUT_SECONDS: "10", AI_DECISION_MAX_CONCURRENCY: "4",
      });
      assert.equal(Object.hasOwn(privateEnvironment({ environment: {} }, scoring), "DENSE_MEM_EVAL_DECISION_API_KEY"), false);
    }
  }
  assert.deepEqual(decisionEnvironment({ EVAL_MODE: "fixtures" }, "run"), {});
  assert.deepEqual(decisionEnvironment({ ...env, EVAL_PHASE: "retrieval" }, "run"), {});
  for (const operation of ["bootstrap", "prepare", "verify-seed", "recover", "cleanup", "validate"]) {
    assert.deepEqual(decisionEnvironment(env, operation), {});
  }
});

test("a missing or invalid Decision key stops live setup before Docker without disclosing the input", async () => {
  const env = { ...valid, ...hostedTest, EVAL_MODE: "live", EVAL_DATASET: "hotpotqa", EVAL_SEED_IMAGE: seedPin, RUNNER_TEMP: os.tmpdir(),
    DENSE_MEM_EVAL_TEAM_API_KEY: "team-canary", DENSE_MEM_EVAL_DATABASE_PASSWORD: "db-canary", GITHUB_TOKEN: "git-canary" };
  for (const key of [undefined, "", " padded-canary", "a\nb", "a\rb", "a\0b", "team-canary", "db-canary", "git-canary"]) {
    await assert.rejects(main("run", { ...env, EVAL_DECISION_PROVIDER: "configured", DENSE_MEM_EVAL_DECISION_API_KEY: key }), {
      reason: "decision_api_key", message: "Live scoring requires a valid Decision API key",
    });
  }
});

test("scoring setup launches the bound image without a startup hop override", () => {
  const source = setup.toString();
  assert.doesNotMatch(source, /RECALL_MULTI_HOP_ENABLED|\/config\/recall/);
  assert.match(source, /target=\/run\/dense-mem-recall\.json,readonly/);
  assert.match(source, /fs\.writeFileSync\(serverFile,\s*Object\.entries\(serverEnv\)/);
  const calls = source.match(/docker\(\[\s*"run",[^;]+\]\s*\);/g) ?? [];
  const server = calls.filter(call => call.includes('`${prefix}-server`'));
  const postgres = calls.filter(call => call.includes('`${prefix}-postgres`'));
  assert.equal(server.length, 1);
  assert.equal(postgres.length, 1);
  assert.doesNotMatch(server[0], /"--entrypoint"/);
  assert.match(source, /const logOptions = topicBuild \? topicLogOptions\(paths\.dataset, docker\(\["exec".*"df", "-Pk", "\/"\]\)\) : \[\];/);
  assert.match(server[0], /\.\.\.logOptions,/);
  assert.match(server[0], /"--env-file",\s*serverFile,\s*\.\.\.admissionMount,\s*env\.EVAL_IMAGE\s*\]\s*\);$/);
  assert.doesNotMatch(postgres[0], /"--entrypoint"/);
  assert.match(postgres[0], /bootable \? seedImage : postgresImage,\s*"postgres",\s*"-c",\s*`max_connections=\$\{databaseCapacity\(configured\.importWorkers\)\.postgres\}`\s*\]\s*\);$/);
  assert.match(source, /configured\.importWorkers\s*=\s*preparing\s*\?[^;]+:\s*0;/);
  assert.equal(databaseCapacity(0).postgres, 100);
});

test("import worker settings are explicit, bounded and shared with the server generation limit", () => {
  for (const workers of [1, 4, 10, 20, 100]) {
    assert.equal(resolveImportWorkers(String(workers)), workers);
    const configured = { ...configuration(valid), importWorkers: resolveImportWorkers(String(workers)) };
    assert.equal(configured.importWorkers, workers);
    assert.equal(serverEnvironment(configured, {}).AI_VERIFIER_MAX_CONCURRENCY, String(Math.max(4, workers)));
    assert.equal(serverEnvironment(configured, {}).POSTGRES_ADVISORY_LOCK_CONCURRENCY, String(workers));
    const capacity = databaseCapacity(workers);
    assert.equal(serverEnvironment(configured, {}).POSTGRES_MAX_OPEN_CONNS, String(capacity.application));
    assert.ok(capacity.application - workers >= workers + 10, "each held advisory connection leaves room for a foreground transaction and background activity");
    assert.ok(capacity.postgres >= capacity.application + 2 + 2 + 10, "operation logs, observer and administrative headroom must fit");
  }
  assert.equal(databaseCapacity(20).application, 50);
  assert.equal(databaseCapacity().application, 25);
  for (const value of [undefined, "", "0", "-1", "101", "1.5", "20.0", " 20", "20\n", "invalid-canary"]) {
    assert.throws(() => resolveImportWorkers(value), (error) => /DENSE_MEM_EVAL_IMPORT_WORKERS/.test(error.message) && !error.message.includes("invalid-canary"));
  }
});

test("evaluation accepts only the pinned OpenAI embedding endpoint, model and dimensions", () => {
  assert.equal(configuration(valid).embedding, "https://api.openai.com/v1");
  assert.equal(configuration({ ...valid, DENSE_MEM_EVAL_EMBED_URL: "https://api.openai.com/v1/" }).embedding, "https://api.openai.com/v1/");
  for (const url of [
    `https://api.cloudflare.com/client/v4/accounts/${"a".repeat(32)}/ai/v1`,
    "https://api.openai.com.attacker.example/v1", "http://api.openai.com/v1",
    "https://credential-canary@api.openai.com/v1", "https://api.openai.com/v1?key=credential-canary",
    "https://api.openai.com/v1/embeddings",
  ]) assert.throws(() => configuration({ ...valid, DENSE_MEM_EVAL_EMBED_URL: url }), { message: "Invalid Actions setting: DENSE_MEM_EVAL_EMBED_URL" });
  for (const change of [
    { WORKFLOW_EMBEDDING_MODEL: "@cf/baai/bge-m3" },
    { WORKFLOW_EMBEDDING_DIMENSIONS: "1024" },
    { WORKFLOW_EMBEDDING_DIMENSIONS: "1536.0" },
  ]) assert.throws(() => configuration({ ...valid, ...change }), /Workflow embedding pins are invalid/);
});

test("only absence permits configuration fallback; invalid values never escape errors", () => {
  assert.equal(resolveSetting("model", ["workflow", "variable", "secret"], Boolean), "workflow");
  assert.equal(resolveSetting("model", ["", "variable", "secret"], Boolean), "variable");
  assert.equal(resolveSetting("model", [undefined, "", "secret"], Boolean), "secret");
  assert.throws(() => resolveSetting("model", ["", ""], Boolean), /Missing required/);
  assert.throws(() => resolveSetting("context", ["invalid-canary", "300000"], (v) => /^[0-9]+$/.test(v)), (error) => !error.message.includes("invalid-canary"));
  assert.equal(configuration(valid).context, 300000);
  for (const key of ["DENSE_MEM_EVAL_MODEL", "DENSE_MEM_EVAL_CONTEXT_WINDOW_TOKENS", "DENSE_MEM_EVAL_VERIFIER_URL", "DENSE_MEM_EVAL_EMBED_URL", "DENSE_MEM_EVAL_API_KEY", "DENSE_MEM_EVAL_EMBED_API_KEY"]) {
    assert.throws(() => configuration({ ...valid, [key]: "" }), new RegExp(key));
  }
  for (const value of [" ", "0", "16383", "300000.5", "-1", "9007199254740992"]) assert.throws(() => configuration({ ...valid, DENSE_MEM_EVAL_CONTEXT_WINDOW_TOKENS: value }));
  assert.throws(() => configuration({ ...valid, DENSE_MEM_EVAL_VERIFIER_URL: "https://credential-canary@provider.example/v1" }), (error) => !error.message.includes("credential-canary"));
});

test("local seed preparation accepts an HTTP verifier and retains credential and embedding validation", () => {
  const verifier = "http://verifier.example.test/v1";
  const env = { ...valid, DENSE_MEM_EVAL_VERIFIER_URL: verifier };
  const local = { allowHTTPVerifier: true };
  assert.equal(configuration(env, local).verifier, verifier);
  assert.throws(() => configuration(env), /DENSE_MEM_EVAL_VERIFIER_URL/);
  for (const value of ["http://credential-canary@verifier.example.test/v1", verifier + "?key=credential-canary", verifier + "#credential-canary", "ftp://verifier.example.test/v1"]) {
    assert.throws(() => configuration({ ...env, DENSE_MEM_EVAL_VERIFIER_URL: value }, local), { message: "Invalid Actions setting: DENSE_MEM_EVAL_VERIFIER_URL" });
  }
  assert.throws(() => configuration({ ...env, DENSE_MEM_EVAL_EMBED_URL: "http://api.openai.com/v1" }, local), /DENSE_MEM_EVAL_EMBED_URL/);
});

test("registry additions and removals change the matrix and all public denominators", () => {
  assert.equal(registry.datasets.reduce((sum, d) => sum + d.corpus.rows, 0), 45895);
  assert.equal(registry.datasets.reduce((sum, d) => sum + d.questions.rows, 0), 5000);
  assert.deepEqual(registryMatrix(registry).dataset, registry.datasets.map((d) => d.id));
  assert.equal(registryMatrix({ ...registry, datasets: registry.datasets.slice(1) }).dataset.length, 4);
  const extension = { ...registry.datasets[0], id: "new_pack" };
  assert.equal(registryMatrix({ ...registry, datasets: [...registry.datasets, extension] }).dataset.length, 6);
  assert.throws(() => registryMatrix({ ...registry, datasets: [...registry.datasets, registry.datasets[0]] }), /duplicate/);
  const empty = aggregate(registry, [], { reader_mode: "single+multiple" });
  assert.equal(empty.expected_answers, 10000);
  assert.equal(empty.completed_answers, null);
  assert.equal(empty.complete, false);
  assert.equal(empty.datasets.length, 5);
});

test("execution and cleanup fail closed outside the owning hosted run", () => {
  assert.throws(() => requireRunner({}), /GitHub-hosted/);
  const runner = { GITHUB_ACTIONS: "true", RUNNER_ENVIRONMENT: "github-hosted", GITHUB_RUN_ID: "42", GITHUB_RUN_ATTEMPT: "1" };
  assert.doesNotThrow(() => requireRunner(runner));
  assert.throws(() => requireRunner({ ...runner, GITHUB_RUN_ATTEMPT: "2" }), /reruns/);
  assert.throws(() => requireRunner({ ...runner, RUNNER_ENVIRONMENT: "self-hosted" }));
  assert.equal(ownedResource({ Labels: { "io.dense-mem.eval.run": "42-hotpotqa" } }, "42-hotpotqa"), true);
  assert.throws(() => ownedResource({ Labels: { "io.dense-mem.eval.run": "41-hotpotqa" } }, "42-hotpotqa"), /ownership/);
});

test("runner workflow reserves shutdown time, retains numeric artifacts and aggregates failures", async () => {
  const workflow = await readWorkflow("evaluation.yml");
  const datasets = workflowJob(workflow, "datasets");
  assert.equal(datasets.env.WORKFLOW_EMBEDDING_MODEL, "text-embedding-3-small");
  assert.equal(datasets.env.WORKFLOW_EMBEDDING_DIMENSIONS, "1536");
  assert.equal(datasets.env.DENSE_MEM_EVAL_IMPORT_WORKERS, undefined);
  assert.equal(Object.hasOwn(workflow.on.workflow_call.inputs, "import_workers"), false);
  assert.equal(Object.hasOwn(workflow.on.workflow_call.inputs, "ontology_seed_version"), false);
  assert.equal(Object.hasOwn(datasets.env, "EVAL_CONDITION"), false);
  const workerInput = workflow.on.workflow_call.inputs.answer_workers;
  assert.deepEqual(workerInput, { type: "string", default: "" });
  assert.equal(workflow.env.EVAL_PHASE, "answers");
  const results = workflowJob(workflow, "aggregate");
  const download = results.steps.find(step => step.id === "download");
  assert.equal(download.with.pattern, "${{ inputs.enable_topics && 'evaluation-*-enabled' || 'evaluation-*-off' }}");
  assert.match(datasets.steps.find(step => step.uses?.startsWith("actions/upload-artifact@")).with.name, /matrix.dataset/);
  assert.equal(download.with["run-id"], undefined);
  const aggregateStep = runStep(results, "workflow.mjs aggregate");
  assert.equal(aggregateStep.env.EVAL_DOWNLOAD_OUTCOME, "${{ steps.download.outcome }}");
  assert.equal(aggregateStep.env.EVAL_DATASET_RESULT, "${{ needs.datasets.result }}");
  const caller = await readWorkflow("run-evaluation.yml");
  const inputs = caller.on.workflow_dispatch.inputs;
  const evaluation = workflowJob(caller, "evaluation");
  const call = evaluation.with;
  assert.deepEqual(Object.values(caller.jobs).filter(job => job.uses === "./.github/workflows/evaluation.yml"), [evaluation]);
  assert.equal(call.mode, "${{ inputs.mode }}");
  assert.deepEqual(inputs.reader_mode.options, ["single", "single+multiple"]);
  for (const [key, value] of [["reader_mode", "single"], ["multi_hop", true], ["scoring_set", "full"]]) {
    assert.equal(inputs[key].default, value);
    assert.equal(workflow.on.workflow_call.inputs[key].default, value);
    assert.equal(call[key], "${{ inputs." + key + " }}");
    assert.equal(workflow.env["EVAL_" + key.toUpperCase()], call[key]);
  }
  for (const key of ["enable_topics", "enable_decision_api"]) {
    for (const form of [inputs, workflow.on.workflow_call.inputs]) {
      assert.equal(form[key].default, false);
      assert.equal(form[key].type, "boolean");
    }
    assert.equal(call[key], "${{ inputs." + key + " }}");
  }
  assert.equal(inputs.topic_baseline, undefined);
  assert.equal(inputs.decision_provider, undefined);
  assert.equal(Object.hasOwn(inputs, "recall_trial"), false);
  assert.equal(call.evaluation_policy, undefined);
  assert.equal(evaluation.permissions["pull-requests"], "read");
  assert.equal(workflow.permissions["pull-requests"], "read");
  assert.equal(call.image, "${{ needs.authorize.outputs.image }}");
  assert.equal(call.source_revision, "${{ needs.authorize.outputs.source_revision }}");
  for (const key of ["end_campaign", "evaluation_phase", "campaign_stage", "campaign_pins"]) {
    for (const fields of [inputs, call, workflow.on.workflow_call.inputs]) assert.equal(Object.hasOwn(fields, key), false);
  }
  assert.equal(Object.hasOwn(inputs, "import_workers"), false);
  assert.equal(Object.hasOwn(call, "import_workers"), false);
  assert.equal(Object.hasOwn(inputs, "ontology_seed_version"), false);
  assert.equal(Object.hasOwn(call, "ontology_seed_version"), false);
  assert.equal(inputs.answer_workers.type, workerInput.type);
  assert.equal(inputs.answer_workers.default, workerInput.default);
  assert.equal(call.answer_workers, "${{ needs.authorize.outputs.answer_workers }}");
  const chosen = {};
  for (const { id } of registry.datasets) {
    assert.equal(inputs[`run_${id}`]?.type, "boolean");
    assert.equal(inputs[`run_${id}`].default, true);
    chosen[id] = id === "hotpotqa";
  }
  const selection = call.dataset_selection.replace(/\$\{\{ inputs\.run_([a-z0-9_]+) \}\}/g, (_, id) => JSON.stringify(chosen[id]));
  assert.deepEqual(JSON.parse(selection), chosen);
  assert.equal(workflow.env.EVAL_DATASET_SELECTION, "${{ inputs.dataset_selection }}");
  assert.equal(datasets["runs-on"], "ubuntu-latest"); assert.equal(datasets["timeout-minutes"], 360); assert.equal(datasets.strategy["fail-fast"], false);
  assert.equal(datasets.strategy["max-parallel"], "${{ fromJSON(needs.registry.outputs.max_parallel) }}");
  assert.equal(datasets.env.EVAL_ANSWER_WORKERS, "${{ needs.registry.outputs.answer_workers }}");
  const deadline = datasets.steps.find((step) => step.name === "Freeze model deadline").run;
  assert.equal(datasets.env.EVAL_ROSTER_SHA256, "${{ matrix.roster_sha256 }}");
  assert.equal(workflow.on.workflow_call.inputs.smoke, undefined);
  assert.equal(call.smoke, undefined);
  assert.equal(workflow.env.EVAL_SMOKE, undefined);
  for (const [set, minutes] of [["smoke-10", 30], ["quick-100", 330], ["full", 330]]) {
    const job = fs.mkdtempSync(path.join(os.tmpdir(), "deadline-"));
    try {
      const envFile = path.join(job, "env");
      const run = spawnSync("bash", ["-ec", "date() { echo 10000; }\n" + deadline], {
        env: { EVAL_SCORING_SET: set, GITHUB_ENV: envFile, RUNNER_TEMP: job },
      });
      assert.equal(run.status, 0);
      assert.ok(fs.readFileSync(envFile, "utf8").split("\n").includes("EVAL_MODEL_DEADLINE_EPOCH=" + (10000 + 60 * minutes)));
    } finally { fs.rmSync(job, { recursive: true }); }
  }
  assert.ok(datasets.steps.filter((step) => step.uses?.startsWith("actions/upload-artifact@")).every((step) => step.with["retention-days"] === 90));
  const comparisonUpload = workflow.jobs.aggregate.steps.find(step => step.id === "comparison");
  assert.equal(comparisonUpload.with["retention-days"], 90);
  assert.match(comparisonUpload.with.name, /smoke-10.*evaluation-smoke-comparison.*quick-100.*evaluation-quick-comparison.*evaluation-comparison/);
  assert.match(datasets.steps.find(step => step.uses?.startsWith("actions/upload-artifact@")).with.name,
    /evaluation-.*smoke-10.*smoke-.*quick-100.*quick-.*matrix.dataset.*enable_topics.*enabled.*off/);
  const scoring = datasets.steps.filter(step => step.run?.includes("workflow.mjs run"));
  assert.equal(scoring.length, 1);
  assert.equal(scoring[0].id, "score");
  assert.match(runStep(datasets, "node tests/eval/scripts/workflow.mjs diagnostics").if, /failure\(\).*steps.score.outputs.startup_logs_captured != 'true'/);
  assert.equal(scoring[0].run, "exec node tests/eval/scripts/workflow.mjs run");
  assert.ok(!scoring[0]["continue-on-error"]);
  const recovery = runStep(datasets, "node tests/eval/scripts/workflow.mjs recover");
  assert.equal(recovery.id, "recover_scores");
  const sharedUpload = datasets.steps.find(step => step.uses?.startsWith("actions/upload-artifact@"));
  for (const step of [recovery, datasets.steps.find(step => step.id === "cleanup"), sharedUpload]) {
    assert.match(step.if, /always\(\)/);
  }
  assert.match(sharedUpload.with.path, /\/public\//);
  for (const job of [datasets, results]) {
    for (const step of job.steps.filter(step => /always\(\)|failure\(\)/.test(step.if))) {
      assert.match(step.if, /steps.authorization.outcome == 'success'/);
    }
  }
  assert.ok(datasets.steps.indexOf(recovery) < datasets.steps.findIndex((step) => step.name === "Remove this job's runtime"));
  assert.ok(datasets.steps.indexOf(recovery) < datasets.steps.findIndex((step) => step.uses?.startsWith("actions/upload-artifact@")));
  assert.equal(runStep(datasets, "node --test tests/eval/scripts/workflow_docker.test.mjs").if, "inputs.mode == 'fixtures'");
  assert.match(workflowJob(workflow, "aggregate").if, /always/);
  assert.deepEqual(inputs.mode.options, ["live", "fixtures"]);
  assert.match(datasets.env.DENSE_MEM_EVAL_MODEL, /inputs\.model \|\| vars\.DENSE_MEM_EVAL_MODEL \|\| secrets\.eval-model/);
  assert.match(datasets.env.DENSE_MEM_EVAL_CONTEXT_WINDOW_TOKENS, /inputs\.context_window_tokens \|\| vars\.DENSE_MEM_EVAL_CONTEXT_WINDOW_TOKENS \|\| secrets\.eval-context-window/);
});

const hostedTest = { GITHUB_ACTIONS: "true", RUNNER_ENVIRONMENT: "github-hosted", GITHUB_RUN_ID: "42", GITHUB_RUN_ATTEMPT: "1" };
const successfulJobs = { EVAL_DOWNLOAD_OUTCOME: "success", EVAL_DATASET_RESULT: "success" };

test("retired evaluation requests cannot start work on main or a PR branch", async () => {
  await assert.rejects(setup({ EVAL_PHASE: "previous_prompt" }), /Unsupported evaluation phase/);
  for (const name of ["EVAL_RECALL_TRIAL", "EVAL_READER_POLICY", "EVAL_TRIAL_STRATEGY", "EVAL_TRIAL_MANIFEST", "EVAL_MANIFEST_SHA256"]) {
    await assert.rejects(setup({ EVAL_PHASE: "retrieval", EVAL_RETRIEVAL_PASS: "l-fixed-1", [name]: "obsolete" }), /historical protocols/);
  }
  for (const pr of ["", "42"]) {
    const job = { ...hostedTest, EVAL_MODE: "live", EVAL_PR_NUMBER: pr };
    for (const change of [{ EVAL_PHASE: "previous_prompt" }, { EVAL_PHASE: "retrieval" }, { EVAL_CAMPAIGN_STAGE: "answers" },
      { EVAL_RETRIEVAL_PASS: "b-live-1" }, { EVAL_CAMPAIGN_PINS: "{}" }]) {
      for (const operation of ["matrix", "pin-seeds", "run"]) {
        await assert.rejects(main(operation, { ...job, ...change }), /only supports current answers/);
      }
    }
  }
});

test("the matrix supports selected public datasets and requires at least one", async (t) => {
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), "evaluation-matrix-test-"));
  t.after(() => fs.rmSync(directory, { recursive: true, force: true }));
  const output = path.join(directory, "output");
  const env = { ...hostedTest, GITHUB_OUTPUT: output };
  const liveSelection = { hotpotqa: true, musique: false, "2wikimultihopqa": true, nq_rear: false, popqa: false };
  for (const [mode, selection, expected, workers, maxParallel] of [
    ["live", undefined, registry.datasets.map(({ id }) => id), undefined, 5],
    ["live", undefined, registry.datasets.map(({ id }) => id), "10", 2],
    ["live", JSON.stringify(liveSelection), ["hotpotqa", "2wikimultihopqa"], "6", 3],
    ["fixtures", '{"hotpotqa":false}', ["hotpotqa"], "4", 5],
  ]) {
    fs.writeFileSync(output, "");
    await main("matrix", { ...env, EVAL_MODE: mode, EVAL_DATASET_SELECTION: selection, EVAL_ANSWER_WORKERS: workers });
    const [matrix, answerWorkers, parallelism] = fs.readFileSync(output, "utf8").trim().split("\n");
    const jobs = JSON.parse(matrix.slice("matrix=".length)).include;
    assert.deepEqual(jobs.map(job => job.dataset), expected);
    for (const job of jobs) {
      const ids = Array.from({ length: 1000 }, (_, i) => job.dataset + ":" + i);
      assert.equal(job.roster_sha256, mode === "live" ? sha256(JSON.stringify(ids)) : undefined);
    }
    assert.equal(answerWorkers, `answer_workers=${workers ?? 4}`);
    assert.equal(parallelism, `max_parallel=${maxParallel}`);
  }
  fs.writeFileSync(output, "");
  for (const selection of ['{"hotpotqa":false}', '{"hotpotqa":"true"}', '{"qasper":true}', "null", "not-json"]) {
    await assert.rejects(main("matrix", { ...env, EVAL_MODE: "live", EVAL_DATASET_SELECTION: selection }), /Dataset selection/);
    assert.equal(fs.readFileSync(output, "utf8"), "");
  }
  for (const workers of ["0", "3", "11", "4.5", "invalid"]) {
    await assert.rejects(main("matrix", { ...env, EVAL_MODE: "live", EVAL_ANSWER_WORKERS: workers }), /EVAL_ANSWER_WORKERS/);
    assert.equal(fs.readFileSync(output, "utf8"), "");
  }
  for (const mode of ["replay", "none", "unknown", ""]) await assert.rejects(main("matrix", { ...env, EVAL_MODE: mode }), /Invalid evaluation mode/);
});

test("pinning reports a missing selected seed without looking up unselected tags", async (t) => {
  const manifests = [];
  t.mock.method(globalThis, "fetch", async (url) => {
    const pathname = new URL(url).pathname;
    if (pathname === "/token") return Response.json({ token: "fixture" });
    manifests.push(pathname);
    return new Response(null, { status: 404 });
  });
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), "evaluation-pins-"));
  t.after(() => fs.rmSync(directory, { recursive: true, force: true }));
  await main("pin-seeds", { ...hostedTest, EVAL_MODE: "live", RUNNER_TEMP: directory, GITHUB_OUTPUT: path.join(directory, "output"),
    EVAL_DATASET_SELECTION: '{"hotpotqa":false,"popqa":true}' });
  const pins = JSON.parse(fs.readFileSync(path.join(directory, "output"), "utf8").trim().slice("images=".length));
  assert.deepEqual(pins, { popqa: { failure: "published_seed_missing" } });
  assert.deepEqual(manifests, ["/v2/markhuangai/dense-mem-eval-postgres/manifests/popqa-latest"]);
});

const campaign = { reader_mode: "single+multiple", multi_hop: true, runID: "42", source: revision, image: pinnedImage,
  registryHash: sha256(fs.readFileSync(new URL("../datasets.json", import.meta.url))), answerWorkers: 10 };
const seedPin = `ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:${"d".repeat(64)}`;

function bindInitial(report) {
  const assignment = initialAssignment(report);
  for (const row of report.initial_recall.outcomes) row.assignment_sha256 = assignment(row.ordinal);
  return report;
}

function frozenReport({ id, adapter, questions, corpus, question_ids = Array.from({ length: questions.rows }, (_, i) => `${adapter}:${i}`) }) {
  return bindInitial({
    initial_recall: { version: 1, roster_sha256: sha256(JSON.stringify(question_ids)),
      outcomes: question_ids.map((question_id, ordinal) => ({ordinal, question_id,
        initial_sha256: "a".repeat(64), elapsed_ns: 400000000, status: "validated", support: null, degraded: false, hits: 1})) },
    server_settings: { decision_route: "openai/gpt-6-luna", decision_configured: true, multi_hop: true, recall_reranking: false },
    identity: { job: "datasets", run_attempt: 1, decision_provider: "default", reader_mode: "single+multiple", multi_hop: true, dataset: id, condition: "off", run_id: `42-${id}-off`, workflow_run_id: "42", source_revision: campaign.source,
      scoring_set: "full", selection_version: 1, image: campaign.image, registry_sha256: campaign.registryHash, answer_workers: 10, seed_image: seedPin,
      canonical_sha256: "c".repeat(64), model: "fixture", embedding_model: "text-embedding-3-small",
      embedding_dimensions: 1536, context_window_tokens: 500000, scoring_policy: "public-rag-em-f1-canonical-sources-v2",
      evaluation_phase: "answers", prompt_sha256: "e".repeat(64) },
    scores: ["single", "multi_turn"].flatMap(policy => question_ids.map((question_id, i) => ({
      question_id, condition: "off", policy, completed: true, degraded: false,
      initial_sha256: "a".repeat(64), exact_match: Number(i % 10 < 3),
      recall_at_1: 0.5, recall_at_5: 0.6, recall_at_10: 0.7,
    }))),
    corpus_rows: corpus.rows, restored_rows: corpus.rows, expected_answers: questions.rows * 2, completed_answers: questions.rows * 2,
    complete: true, capture_complete: true, owned_cleanup: true, model_verified_before_cutoff: true,
    timings_ms: { ontology_off_scoring: 7000, capture_sink_ms: 80, runtime_log_capture: 2700 },
    comparison_matrix: ["single", "multi_turn"].map((policy) => ({
      policy, condition: "off", expected: questions.rows, completed: questions.rows, failed: 0, missing: 0,
      provider_calls: questions.rows, usage_unavailable: 0, usage_unreconciled: 0,
      mean: { recall_at_1: 0.5, recall_at_5: 0.6, recall_at_10: 0.7, exact_match: 0.3, f1: 0.4, cited_gold_source_coverage: 0.2 },
      all_support_recovery_rate: 0.25, reported_input_tokens: 3000, reported_output_tokens: 2000, reported_total_tokens: 5000,
    })),
  });
}

test("a complete single-dataset run keeps its actual denominator and proves cleanup", async (t) => {
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), "evaluation-aggregate-test-"));
  t.after(() => fs.rmSync(directory, { recursive: true, force: true }));
  const artifact = path.join(directory, "evaluation-reports", "evaluation-hotpotqa-off");
  fs.mkdirSync(artifact, { recursive: true });
  const fixture = frozenReport(registry.datasets[0]);
  fs.writeFileSync(path.join(artifact, "scores.json"), JSON.stringify(fixture));
  const cleanupReceipt = path.join(artifact, "cleanup.json");
  fs.writeFileSync(cleanupReceipt, JSON.stringify({ run_id: fixture.identity.run_id, complete: true, scores_sha256: sha256(JSON.stringify(fixture)) }));
  const env = { ...hostedTest, ...successfulJobs, EVAL_MODE: "live", EVAL_READER_MODE: "single+multiple", EVAL_DATASET_SELECTION: '{"hotpotqa":true}', RUNNER_TEMP: directory,
    EVAL_SOURCE_REVISION: campaign.source, EVAL_IMAGE: campaign.image, EVAL_ANSWER_WORKERS: "10",
    EVAL_PINNED_SEEDS: JSON.stringify({ hotpotqa: { image: seedPin } }), GITHUB_STEP_SUMMARY: path.join(directory, "summary") };
  const resultPath = path.join(directory, "evaluation-reports", "aggregate", "comparison.json");
  const originalCode = process.exitCode;
  t.after(() => { process.exitCode = originalCode; });
  await main("aggregate", env);
  const result = JSON.parse(fs.readFileSync(resultPath));
  assert.equal(result.complete, true);
  assert.equal(result.full_public_campaign, false);
  assert.equal(result.seed_version, "latest");
  assert.equal(result.expected_answers, 2000);
  assert.equal(result.completed_answers, 2000);
  assert.deepEqual(result.datasets.map(({ dataset }) => dataset), ["hotpotqa"]);
  assert.match(fs.readFileSync(env.GITHUB_STEP_SUMMARY, "utf8"), /hotpotqa \| single \| Complete \| 1,000 \/ 1,000/);

  await main("aggregate", { ...env, EVAL_PINNED_SEEDS: JSON.stringify({ hotpotqa: { failure: "published_seed_missing" } }) });
  const missingSeed = JSON.parse(fs.readFileSync(resultPath));
  assert.equal(missingSeed.complete, false);
  assert.equal(missingSeed.datasets[0].unavailable, "published_seed_missing");
  assert.equal(missingSeed.completed_answers, null);

  const partial = structuredClone(fixture);
  partial.complete = false;
  for (const row of partial.scores.slice(-2)) row.completed = false;
  partial.completed_answers = 1998;
  Object.assign(partial.comparison_matrix[1], { completed: 998, failed: 2 });
  fs.writeFileSync(path.join(artifact, "scores.json"), JSON.stringify(partial));
  fs.writeFileSync(cleanupReceipt, JSON.stringify({ run_id: partial.identity.run_id, complete: true, scores_sha256: sha256(JSON.stringify(partial)) }));
  fs.writeFileSync(env.GITHUB_STEP_SUMMARY, "");
  await main("aggregate", env);
  const scoringFailure = JSON.parse(fs.readFileSync(resultPath));
  assert.equal(scoringFailure.complete, false);
  assert.equal(scoringFailure.completed_answers, 1998);
  assert.equal(scoringFailure.datasets[0].owned_cleanup, true);
  const partialSummary = fs.readFileSync(env.GITHUB_STEP_SUMMARY, "utf8");
  assert.match(partialSummary, /hotpotqa \| multi_turn \| Incomplete \| 998 \/ 1,000 \| 2 \| 0/);
  assert.match(partialSummary, /policy answers failed or missing/);
  assert.doesNotMatch(partialSummary, /verification, capture or cleanup incomplete/);

  const zero = structuredClone(fixture);
  zero.complete = false;
  zero.completed_answers = 0;
  zero.scores = [];
  for (const axis of zero.comparison_matrix) Object.assign(axis, { completed: 0, missing: axis.expected });
  fs.writeFileSync(path.join(artifact, "scores.json"), JSON.stringify(zero));
  fs.writeFileSync(cleanupReceipt, JSON.stringify({ run_id: zero.identity.run_id, complete: true, scores_sha256: sha256(JSON.stringify(zero)) }));
  fs.writeFileSync(env.GITHUB_STEP_SUMMARY, "");
  await main("aggregate", env);
  assert.equal(JSON.parse(fs.readFileSync(resultPath)).completed_answers, 0);
  assert.match(fs.readFileSync(env.GITHUB_STEP_SUMMARY, "utf8"), /completed 0\/2000 answers/);

  fs.writeFileSync(path.join(artifact, "scores.json"), JSON.stringify(fixture));
  fs.writeFileSync(cleanupReceipt, "{");
  await main("aggregate", env);
  const incomplete = JSON.parse(fs.readFileSync(resultPath));
  assert.equal(incomplete.complete, false);
  assert.equal(incomplete.completed_answers, 2000);
  assert.equal(incomplete.datasets[0].owned_cleanup, false);
  assert.equal(process.exitCode, 1);
});

test("aggregate renders and publishes output only for a verified complete public campaign", async (t) => {
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), "evaluation-full-summary-"));
  const originalCode = process.exitCode;
  t.after(() => { fs.rmSync(directory, { recursive: true, force: true }); process.exitCode = originalCode; });
  const inputs = { ...hostedTest, ...successfulJobs, EVAL_MODE: "live", EVAL_READER_MODE: "single+multiple", RUNNER_TEMP: directory,
    EVAL_SOURCE_REVISION: campaign.source, EVAL_IMAGE: campaign.image, EVAL_ANSWER_WORKERS: "10",
    EVAL_PINNED_SEEDS: JSON.stringify(Object.fromEntries(registry.datasets.map(({ id }) => [id, { image: seedPin }]))),
    GITHUB_STEP_SUMMARY: path.join(directory, "summary"), GITHUB_OUTPUT: path.join(directory, "output"),
  };
  const work = path.join(directory, "evaluation-reports");
  const numeric = () => JSON.parse(fs.readFileSync(path.join(work, "aggregate", "comparison.json")));
  for (const [index, row] of registry.datasets.entries()) {
    const folder = path.join(work, `evaluation-${row.id}-off`);
    fs.mkdirSync(folder, { recursive: true });
    const result = frozenReport(row);
    if (index === 0) {
      result.capture_complete = false;
      result.capture_failure = { phase: "log capture", kind: "runtime_log", sequence: 37, reason: "enqueue_interrupted" };
      const [single, multiTurn] = result.comparison_matrix;
      Object.assign(single, { provider_calls: 1_000, usage_unavailable: 700, usage_unreconciled: 300,
        reported_input_tokens: 0, reported_output_tokens: 0, reported_total_tokens: 0 });
      Object.assign(multiTurn, { provider_calls: 1_200, usage_unreconciled: 200 });
    }
    fs.writeFileSync(path.join(folder, "cleanup.json"), JSON.stringify({ run_id: result.identity.run_id, complete: true, scores_sha256: sha256(JSON.stringify(result)) }));
    if (index !== 1) fs.writeFileSync(path.join(folder, "scores.json"), JSON.stringify(result));
  }
  await main("aggregate", { ...inputs, EVAL_DATASET_RESULT: "failure" });
  assert.equal(process.exitCode, 1);
  assert.equal(numeric().completed_answers, 8000);
  assert.equal(numeric().datasets[1].completed, null);
  assert.equal(numeric().datasets[2].complete, true);
  const summary = fs.readFileSync(inputs.GITHUB_STEP_SUMMARY, "utf8");
  assert.match(summary, /dataset jobs did not succeed/);
  assert.match(summary, /completed 8000\/10000 answers/);
  assert.match(summary, /hotpotqa \| single \| Incomplete \| 1,000 \/ 1,000/);
  assert.match(summary, /musique \| multi_turn \| Unavailable \| Unavailable \/ 1,000/);
  assert.match(summary, /verification, capture or cleanup incomplete/);
  assert.match(summary, /phase log capture, record runtime_log, sequence 37, reason enqueue_interrupted/);
  assert.match(summary, /hotpotqa \| single .*50\.00%.*60\.00%.*70\.00%.*\| Unavailable \|/);
  assert.match(summary, /hotpotqa \| multi_turn .*3,000 \/ 2,000 \/ 5,000 \(1,000 of 1,200 calls\)/);
  assert.match(summary, /hotpotqa \| 7\.00 \| 0\.08 \| 2\.70/);
  assert.equal(fs.existsSync(inputs.GITHUB_OUTPUT), false);
  for (const row of registry.datasets.slice(0, 2)) {
    const folder = path.join(work, `evaluation-${row.id}-off`);
    const scores = JSON.stringify(frozenReport(row));
    fs.writeFileSync(path.join(folder, "scores.json"), scores);
    fs.writeFileSync(path.join(folder, "cleanup.json"), JSON.stringify({
      run_id: JSON.parse(scores).identity.run_id, complete: true, scores_sha256: sha256(scores),
    }));
  }
  for (const [change, reason, count] of [
    [{ EVAL_DOWNLOAD_OUTCOME: "failure" }, /artifact download did not succeed/, null],
    [{ EVAL_DATASET_RESULT: "failure" }, /dataset jobs did not succeed/, 10000],
  ]) {
    process.exitCode = 0;
    fs.writeFileSync(inputs.GITHUB_STEP_SUMMARY, "");
    await main("aggregate", { ...inputs, ...change });
    const failed = numeric();
    assert.equal(process.exitCode, 1);
    assert.equal(failed.complete, false);
    assert.equal(failed.expected_answers, 10000);
    assert.equal(failed.completed_answers, count);
    assert.match(failed.failure, reason);
    assert.match(fs.readFileSync(inputs.GITHUB_STEP_SUMMARY, "utf8"), reason);
    assert.equal(fs.existsSync(inputs.GITHUB_OUTPUT), false);
    if (count === null) {
      assert.ok(failed.datasets.every(row => row.unavailable && !row.matrix));
      assert.match(fs.readFileSync(inputs.GITHUB_STEP_SUMMARY, "utf8"), /no verified counts/);
    }
  }
  process.exitCode = 0;
  fs.writeFileSync(inputs.GITHUB_STEP_SUMMARY, "");
  inputs.EVAL_IMAGE_REVISION = "e".repeat(40);
  inputs.EVAL_REQUESTED_IMAGE = "v2.9.7";
  await main("aggregate", inputs);
  assert.equal(numeric().image_revision, inputs.EVAL_IMAGE_REVISION);
  assert.equal(numeric().requested_image, "v2.9.7");
  assert.equal(numeric().scoring_method, "shared");
  assert.equal(process.exitCode, 0);
  const receipt = JSON.parse(fs.readFileSync(inputs.GITHUB_OUTPUT, "utf8").trim().slice("complete_report=".length));
  assert.equal(receipt.source, campaign.source);
  assert.equal(receipt.image, campaign.image);
  assert.equal(receipt.datasets, 5);
  assert.equal(receipt.answers, 10000);
  assert.equal(receipt.markdown, fs.readFileSync(inputs.GITHUB_STEP_SUMMARY, "utf8"));
  assert.match(receipt.markdown, /completed 10000\/10000 answers\. The run passed/);
  assert.match(receipt.markdown, /public-rag-em-f1-canonical-sources-v2/);
  assert.match(receipt.markdown, /evaluation-comparison.*90 days/);
  assert.equal(numeric().datasets[0].identity.seed_image, seedPin);
  assert.equal(numeric().image, campaign.image);
  assert.equal(numeric().source_revision, campaign.source);

  // The default reader can complete a full campaign on its own.
  delete inputs.EVAL_READER_MODE;
  inputs.EVAL_SEED_VERSION = "20261217T022244000Z-v2.9.6";
  fs.writeFileSync(inputs.GITHUB_OUTPUT, "");
  fs.writeFileSync(inputs.GITHUB_STEP_SUMMARY, "");
  fs.writeFileSync(path.join(work, "archived-trial.json"), "{");
  for (const row of registry.datasets) {
    const result = frozenReport(row);
    result.identity.reader_mode = "single";
    bindInitial(result);
    result.scores = result.scores.filter(score => score.policy === "single");
    result.comparison_matrix = result.comparison_matrix.slice(0, 1);
    result.expected_answers = result.completed_answers = row.questions.rows;
    const folder = path.join(work, `evaluation-${row.id}-off`);
    const scores = JSON.stringify(result);
    fs.writeFileSync(path.join(folder, "scores.json"), scores);
    fs.writeFileSync(path.join(folder, "cleanup.json"), JSON.stringify({
      run_id: JSON.parse(scores).identity.run_id, complete: true, scores_sha256: sha256(scores),
    }));
  }
  await main("aggregate", inputs);
  const current = numeric();
  assert.equal(current.complete, true);
  assert.equal(current.full_public_campaign, true);
  assert.equal(current.seed_version, inputs.EVAL_SEED_VERSION);
  assert.equal(current.expected_answers, 5000);
  const single = JSON.parse(fs.readFileSync(inputs.GITHUB_OUTPUT, "utf8").trim().slice("complete_report=".length));
  assert.equal(single.answers, 5000);
  assert.ok(single.markdown.includes(inputs.EVAL_SEED_VERSION));
  assert.doesNotMatch(single.markdown, /multi_turn/);
  assert.equal(single.markdown, fs.readFileSync(inputs.GITHUB_STEP_SUMMARY, "utf8"));
  await assert.rejects(main("aggregate", { ...inputs, EVAL_SEED_VERSION: "latest,other" }), /Invalid seed version/);
});

test("only the standalone manual workflow can call evaluation", async () => {
  const directory = new URL("../../../.github/workflows/", import.meta.url);
  const callers = [];
  for (const file of fs.readdirSync(directory).filter(name => /\.ya?ml$/.test(name))) {
    const workflow = await readWorkflow(file);
    for (const job of Object.values(workflow.jobs)) {
      if (job.uses === "./.github/workflows/evaluation.yml") callers.push(file);
      if (job.uses === "./.github/workflows/production-image-e2e.yml") {
        assert.equal(job.permissions["pull-requests"], "read");
      }
    }
  }
  assert.deepEqual(callers, ["run-evaluation.yml"]);
  assert.deepEqual(Object.keys((await readWorkflow("run-evaluation.yml")).on), ["workflow_dispatch"]);
  assert.deepEqual(Object.keys((await readWorkflow("evaluation.yml")).on), ["workflow_call"]);
  const production = await readWorkflow("production-image-e2e.yml");
  assert.deepEqual(Object.keys(production.on.workflow_dispatch.inputs), ["pr_number"]);
  assert.doesNotMatch(JSON.stringify(production), /DENSE_MEM_EVAL_|inputs\.evaluation|evaluation-comment/);
  for (const workflow of [production, await readWorkflow("run-evaluation.yml"), await readWorkflow("evaluation.yml")]) {
    for (const job of Object.values(workflow.jobs)) {
      assert.ok(Object.values(job.permissions ?? workflow.permissions).every(permission => permission === "read"));
    }
  }
});

test("a verified PR report requires its own current image, complete rows and matching PR", () => {
  const dataset = registry.datasets[0];
  const report = frozenReport(dataset);
  report.identity.pr_number = "42";
  const run = () => aggregate({ datasets: [dataset] }, [report], { ...campaign, pr: "42", pins: { hotpotqa: { image: seedPin } } });
  assert.equal(run().complete, true);
  report.identity.pr_number = "43";
  assert.equal(run().complete, false);
  report.identity.pr_number = "42";
  const last = report.scores.pop();
  assert.equal(run().complete, false);
  report.scores.push({ ...last, initial_sha256: "b".repeat(64) });
  assert.equal(run().complete, false);
  report.scores[report.scores.length - 1] = last;
  report.scores.push(last);
  assert.equal(run().complete, false);
});

test("a failed or missing dataset preserves a frozen denominator and other scores", () => {
  const reports = registry.datasets.map(frozenReport);
  for (const [index, report] of reports.entries()) report.identity.seed_preparation_workers = index + 4;
  const pins = Object.fromEntries(registry.datasets.map(({ id }) => [id, { image: seedPin }]));
  const all = (rows) => aggregate(registry, rows, { ...campaign, pins });
  const complete = all(reports);
  assert.equal(complete.complete, true);
  assert.equal(complete.expected_answers, 10000);
  assert.equal(complete.completed_answers, 10000);

  const shortened = structuredClone(reports);
  shortened[0].comparison_matrix[0].completed--;
  shortened[0].completed_answers--;
  shortened[0].capture_complete = false;
  shortened[0].capture_failure = { reason: "matching_work_exceeded" };
  const partial = all(shortened);
  assert.equal(partial.complete, false);
  assert.equal(partial.expected_answers, 10000);
  assert.equal(partial.completed_answers, 9999);
  assert.equal(partial.datasets[0].capture_failure.reason, "matching_work_exceeded");
  assert.equal(partial.datasets[1].complete, true);

  assert.equal(all(reports.slice(1)).completed_answers, 8000);
  assert.equal(all([...reports, reports[0]]).datasets[0].unavailable, "duplicate reports");

  for (const change of [
    (row) => { row.identity.condition = "on"; },
    (row) => { row.identity.answer_workers = 4; },
    (row) => { row.identity.seed_image = "other"; },
    (row) => { row.identity.run_id = "foreign-off"; },
    (row) => { row.identity.image = "other"; },
    (row) => { row.identity.evaluation_phase = "previous_prompt"; },
    (row) => { row.identity.retrieval_pass = "b-live-1"; },
    (row) => { delete row.identity.prompt_sha256; },
    (row) => { row.identity.pr_number = "9"; },
    (row) => { row.expected_answers = 1999; },
    (row) => { row.comparison_matrix[1] = null; },
  ]) {
    const invalid = structuredClone(reports);
    change(invalid[0]);
    const result = all(invalid);
    assert.equal(result.complete, false);
    assert.equal(result.expected_answers, 10000);
    assert.equal(result.completed_answers, 8000);
    assert.equal(result.datasets[1].complete, true);
  }

  const historical = structuredClone(reports);
  for (const row of historical) row.identity.scoring_policy = "public-rag-em-f1-canonical-sources-v1";
  assert.equal(all(historical).complete, false);

  const mixed = structuredClone(reports);
  mixed[0].identity.model = "other";
  assert.equal(all(mixed).complete, false);
  assert.match(all(mixed).failure, /different scoring settings/);
});

test("retrieval retains scores and fails closed when cleanup rejects an unrelated runtime", async t => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "retrieval-cleanup-"));
  t.after(() => fs.rmSync(root, { recursive: true }));
  const env = { ...hostedTest, RUNNER_TEMP: root, EVAL_PHASE: "retrieval", EVAL_MODE: "live", EVAL_PR_NUMBER: "12", EVAL_DATASET: "hotpotqa" };
  const pass = retrievalPasses[0];
  const paths = location({ ...env, EVAL_RETRIEVAL_PASS: pass }, true);
  const scores = { identity: { run_id: paths.runID }, completed_questions: 1000 };
  fs.mkdirSync(path.join(paths.directory, "public"), { recursive: true });
  fs.writeFileSync(paths.stateFile, JSON.stringify({ runID: "different-job" }));
  fs.writeFileSync(path.join(paths.directory, "public", "scores.json"), JSON.stringify(scores));
  await assert.rejects(retrievalCampaign("cleanup", env), error => {
    assert(error instanceof AggregateError);
    assert.match(error.errors[0].message, /does not belong to this job/);
    return true;
  });
  const artifact = path.join(location(env, true).directory, "public", pass);
  assert.deepEqual(JSON.parse(fs.readFileSync(path.join(artifact, "scores.json"))), scores);
  assert.equal(fs.existsSync(path.join(artifact, "cleanup.json")), false);
});

test("retrieval requires every fresh pass, stable replay, matching images and cleanup", () => {
  const ds = { id: "hotpotqa", adapter: "hotpotqa", corpus: { rows: 2 }, questions: { rows: 1 } };
  const identity = { runID: "43", source: revision, image: pinnedImage, registryHash: "d".repeat(64), answerWorkers: 6, pins: { hotpotqa: { image: "seed" } }, pr: "12" };
  const reports = retrievalPasses.map(pass => ({
    identity: { dataset: ds.id, run_id: `43-hotpotqa-off-${pass}`, workflow_run_id: "43", retrieval_pass: pass,
      evaluation_phase: "retrieval", pr_number: "12", condition: "off", source_revision: revision, image: pinnedImage,
      registry_sha256: identity.registryHash, answer_workers: 6, seed_image: "seed", scoring_policy: "initial-recall-canonical-sources-v1",
      canonical_sha256: "e".repeat(64), embedding_model: "text-embedding-3-small", embedding_dimensions: 1536, model: "dense-mem-testing", context_window_tokens: 500000 },
    complete: true, capture_complete: true, owned_cleanup: true, model_verified_before_cutoff: true,
    corpus_rows: 2, restored_rows: 2, expected_searches: 1, expected_answers: 0,
    retrieval_counters: { recall_timing: 1, recall_embedding_time: 1, sql_statements: 1 },
    search_summary: { completed: 1, failed: 0, missing: 0, degraded: 0 },
    searches: [{ question_id: "hotpotqa:0", completed: true, degraded: false, initial_sha256: "a".repeat(64), elapsed_ms: 1,
      recall_at_1: 0, recall_at_5: 0.5, recall_at_10: 1, initial_supporting_text_coverage: 0.5 }],
  }));
  const check = rows => aggregateRetrieval([ds], rows, identity).complete;
  const breakdown = rows => aggregateRetrieval([ds], rows, identity).passes[0].source_metrics;
  assert.equal(breakdown(reports).recall_at_5, 0.5);
  const degraded = structuredClone(reports);
  degraded[0].searches[0].degraded = true;
  assert.equal(breakdown(degraded).failed, 1);
  assert.equal(breakdown(degraded).hit_at_5, 0);
  degraded[0].searches = [];
  assert.equal(breakdown(degraded).missing, 1);
  assert.equal(new Set(retrievalPasses).size, 28);
  assert.equal(check(reports), true);
  assert.equal(check(reports.slice(1)), false);
  assert.equal(check([...reports, reports[0]]), false);
  for (const change of [r => r.identity.image = "other", r => r.owned_cleanup = false,
    r => r.searches[0].degraded = true, r => r.searches[0].initial_sha256 = "f".repeat(64)]) {
    const copy = structuredClone(reports);
    change(copy.find(r => r.identity.retrieval_pass === "overlap-fixed-2"));
    assert.equal(check(copy), false);
  }
});

test("a fresh boot must preserve the original import and full migration history even on a no-op release", async () => {
  const { refreshLabels, verifyImport, verifyHistory } = await import("./refresh-seeds.mjs");
  const seed = { dataset: "hotpotqa", mapping_sha256: "a", canonical_sha256: "b", search_sha256: "c", scope: { team_id: "team" },
    schema_version: 1, source_revision: revision, base_release: "v2.9.4" };
  verifyImport(seed, { ...seed, schema_version: 2, dump_bytes: 3, dump_sha256: "d" });
  for (const key of ["mapping_sha256", "search_sha256", "canonical_sha256", "base_release", "source_revision", "scope"]) {
    assert.throws(() => verifyImport(seed, { ...seed, [key]: "changed" }));
  }
  const history = { version: 2, entries: 3, hash: "a" };
  verifyHistory(history, { ...history });
  assert.throws(() => verifyHistory(history, { ...history, hash: "b" }));
  const parents = { hotpotqa: { image: seedPin } };
  const labels = tag => refreshLabels({ release: { tag }, parents }, "hotpotqa", history);
  assert.notDeepEqual(labels("v2.9.5"), labels("v2.9.6"));
});

test("refresh admission recovers original predecessors and rejects stale or split batches", async () => {
  const { freezeBatch, promoteAliases, datasets, verifyAdmission } = await import("../../../.github/scripts/seed-refresh.mjs");
  const { seedReference, seedRepository } = await import("../../../.github/scripts/evaluation-seeds.mjs");
  const release = { version: "20261201T120000000Z-v2.9.5", run: 101 };
  const prior = "20261101T120000000Z-v2.9.4";
  const digests = new Map(), labels = new Map();
  const image = index => seedRepository + "@sha256:" + index.toString(16).padStart(64, "0");
  const versions = [];
  const github = { request: async () => ({ data: versions }) };
  const client = {
    image: seedRepository,
    async head(tag) {
      if (!digests.has(tag)) throw Object.assign(new Error("absent"), { status: 404 });
      return digests.get(tag).split("@")[1];
    },
    async labels(pin) { return labels.get(pin); },
    async runRegctl() { assert.fail("No writes permitted for conflicts or already verified retries"); },
  };
  const candidates = datasets.map((dataset, index) => {
    const previous = image(index + 1);
    labels.set(previous, {});
    digests.set(seedReference(dataset), previous);
    digests.set(seedReference(dataset, prior), previous);
    versions.push({ name: previous.split("@")[1], metadata: { container: { tags: [dataset + "-" + prior] } } });
    return { dataset, previous, version: release.version, image: image(index + 10) };
  });
  labels.set(candidates[0].previous, { "io.dense-mem.eval.topics": "{}" });
  await assert.rejects(freezeBatch(github, client, release), /Incomplete Topic alias batch/);
  labels.set(candidates[0].previous, {});
  const { batch } = await freezeBatch(github, client, release);
  const jobs = [{ name: "admit", status: "completed", conclusion: "success" },
    { name: "Migrate " + datasets[0] + " " + sha256(JSON.stringify(batch)), conclusion: "failure" }];
  verifyAdmission(batch, jobs);
  assert.throws(() => verifyAdmission(batch, jobs.slice(0, 1)), /admission/);
  const moved = structuredClone(batch);
  moved.parents[datasets[4]].image = image(99);
  assert.throws(() => verifyAdmission(moved, jobs), /admission/);
  for (const [index, item] of candidates.entries()) {
    const { dataset, image, version } = item;
    assert.deepEqual(batch.parents[dataset], { image: item.previous, version: prior });
    labels.set(image, { "io.dense-mem.eval.refresh": JSON.stringify(batch), "io.dense-mem.eval.dataset": dataset });
    digests.set(seedReference(dataset, version), image);
    if (index < 2) digests.set(seedReference(dataset), image);
    assert.deepEqual((await freezeBatch(github, client, release)).batch, batch);
  }
  await assert.rejects(freezeBatch(github, client, { ...release, run: 102 }), /another batch/);
  const tags = versions[0].metadata.container.tags;
  tags.push(datasets[0] + "-" + release.version);
  await assert.rejects(freezeBatch(github, client, release), /ambiguous/);
  tags.shift();
  await assert.rejects(freezeBatch(github, client, release), /newer/);
  tags[0] = datasets[0] + "-" + prior;
  digests.set(seedReference(datasets[4]), image(99));
  await assert.rejects(freezeBatch(github, client, release), /predecessor changed/);
  const events = [];
  const log = (event, fields) => events.push({ event, ...fields });
  await assert.rejects(promoteAliases(client, github, candidates, log), /predecessor changed/);
  assert.deepEqual(events.at(-1).pending, datasets);
  for (const { dataset, image } of candidates) digests.set(seedReference(dataset), image);
  await assert.rejects(promoteAliases(client, github, candidates, (event, fields) => {
    log(event, fields);
    if (event === "seed_alias_verified" && fields.dataset === datasets[1]) throw new Error("interrupted");
  }), /interrupted/);
  assert.deepEqual(events.at(-1).pending, datasets.slice(2));
  await promoteAliases(client, github, candidates, log);
  assert.deepEqual(events.at(-1), { event: "seed_alias_progress", held: datasets, changed: [], pending: [] });
});

test("source metrics keep canonical fractions, shared input integrity and full public denominators", t => {
  const output = [];
  for (const method of ["info", "warn"]) t.mock.method(console, method, (...args) => output.push(args.join(" ")));
  const reports = registry.datasets.map(dataset => {
    const report = frozenReport(dataset);
    report.identity.scoring_policy = "public-rag-em-f1-canonical-sources-v2";
    report.scores = ["single", "multi_turn"].flatMap(policy => Array.from({ length: 1000 }, (_, i) => ({
      question_id: `${dataset.adapter}:${i}`, condition: "off", policy, completed: true, degraded: false,
      initial_sha256: "a".repeat(64), exact_match: Number(i === (policy === "single" ? 0 : 1)),
      initial_ms: i + 1, full_ms: 1001 + i, valid_citations: 1, citations: 2, cited_gold_source_coverage: 1,
      // An alternative passage or multiple fragments from one of two sources still earns half.
      recall_at_1: i < 987 ? 0.5 : 0, recall_at_5: i < 987 ? 0.5 : 0,
      recall_at_10: i < 976 ? 0.5 : i < 987 ? 1 : 0,
    }))).reverse();
    return report;
  });
  const run = () => aggregate(registry, reports, campaign);
  const pop = reports.find(r => r.identity.dataset === "popqa");
  const metrics = () => run().datasets.find(d => d.dataset === "popqa").source_metrics;
  const full = run();
  assert.equal(full.complete, true);
  const { single, incomplete_questions } = metrics();
  assert.deepEqual([single.hit_at_10, single.recall_at_10, single.all_at_10], [0.987, 0.499, 0.011]);
  assert.deepEqual([single.hit_at_1, single.recall_at_5, single.all_at_5], [0.987, 0.4935, 0]);
  assert.equal(incomplete_questions, 0);
  const markdown = evaluationSummary(full, { heading: "QA", source: revision, image: pinnedImage, workers: 10 });
  for (const term of ["Hit@1", "Recall@1", "All@1 / 5 / 10", "98.70%", "49.90%", "1.10%", "hop_1", "hop_2"]) assert.ok(markdown.includes(term));
  assert.ok(Buffer.byteLength(JSON.stringify({ run_id: "42", source: revision, image: pinnedImage, datasets: 5, answers: 10000, markdown })) <= 48_000);
  assert.doesNotMatch(markdown, /later_recall|Wins|Losses|Before R@|After R@/);
  assert.equal(markdown.match(/\| hop_1 \|/g).length, 5);
  assert.match(markdown, /popqa \| hop_2 \| Unavailable/);
  const render = () => evaluationSummary(run(), { heading: "QA", source: revision, image: pinnedImage, workers: 10 });
  for (const report of reports) report.server_settings = { decision_configured: false, recall_reranking: false, multi_hop: true, expansion: false, private_field: "unsafe-canary" };
  assert.match(render(), /Decision provider off, Recall reranking off, multi-hop on, expansion off/);
  assert.ok(!JSON.stringify(run()).includes("unsafe-canary"));
  assert.deepEqual(single.returned_recall_ms, [500, 950, 990]);
  assert.deepEqual(single.time_to_answer_ms, [1500, 1950, 1990]);
  assert.equal(single.valid_quote_rate, 0.5);
  assert.equal(single.em_with_all_gold_quotes, 0.001);
  assert.equal(single.all_at_1, 0);
  assert.match(markdown, /Five datasets \| 49\.35%/);
  assert.match(markdown, /Unavailable measurements include server initial search/);
  assert.match(markdown, /500.00 \/ 950.00 \/ 990.00/);
  const failed = pop.scores.find(row => row.policy === "single" && row.initial_ms === 1000);
  failed.completed = false;
  failed.full_ms = 99000;
  assert.deepEqual(metrics().single.time_to_failure_ms, [99000, 99000, 99000]);
  assert.deepEqual(metrics().single.time_to_answer_ms, [1500, 1950, 1990]);
  failed.completed = true;
  delete failed.full_ms;
  assert.equal(metrics().single.time_to_answer_ms, null);
  failed.full_ms = 2000;
  const other = pop.scores.find(row => row.policy === pop.scores[0].policy && row.question_id !== pop.scores[0].question_id);
  const originalID = other.question_id;
  other.question_id = pop.scores[0].question_id;
  assert.equal(pop.scores.length, 2000);
  assert.equal(run().complete, false);
  assert.equal(metrics().unavailable, "duplicate_observation");
  other.question_id = originalID;
  pop.initial_hops = Array.from({ length: 1000 }, (_, i) => ({
    question_id: `popqa:${i}`, disabled: true, attempted: 0, recall: [null, null],
  }));
  assert.equal(metrics().hop_1.status, "Disabled");
  assert.ok(render().includes("| popqa | hop_1 | Disabled | 0 / 0 | Unavailable |"));
  for (const row of pop.initial_hops) row.disabled = false;
  assert.equal(metrics().hop_2.status, "No attempts");
  assert.ok(render().includes("| popqa | hop_2 | No attempts | 0 / 0 | Unavailable |"));
  Object.assign(pop.initial_hops[0], { attempted: 1, recall: [[0, 0.5, 1], null] });
  assert.ok(render().includes("| popqa | hop_1 | Measured | 1 / 1 | 0.00% / 50.00% / 100.00% |"));
  Object.assign(pop.initial_hops[1], { attempted: 2, recall: [[1, 1, 1], [0, 0, 0.5]] });
  assert.deepEqual(metrics().hop_1, { attempted: 2, measured: 2, recall: [0.5, 0.75, 1], status: "Measured" });
  assert.deepEqual(metrics().hop_2, { attempted: 1, measured: 1, recall: [0, 0, 0.5], status: "Measured" });
  assert.ok(render().includes("| popqa | hop_2 | Measured | 1 / 1 | 0.00% / 0.00% / 50.00% |"));
  assert.ok(render().includes("49.90%"));
  pop.initial_hops[1].recall[1] = null;
  assert.ok(render().includes("| popqa | hop_2 | Partial | 1 / 0 | Unavailable |"));
  assert.equal(metrics().hop_2.status, "Partial");
  assert.equal(metrics().hop_2.recall, null);
  const wiki = reports.find(r => r.identity.dataset === "2wikimultihopqa");
  wiki.scores = wiki.scores.filter(row => {
    const i = Number(row.question_id.split(":")[1]);
    row.completed = i < (row.policy === "single" ? 347 : 344);
    return i < (row.policy === "single" ? 348 : 347);
  });
  wiki.completed_answers = 691;
  wiki.complete = false;
  for (const axis of wiki.comparison_matrix) axis.completed = axis.policy === "single" ? 347 : 344;
  const partial = run().datasets.find(d => d.dataset === wiki.identity.dataset);
  assert.equal(partial.complete, false);
  for (const [policy, n, failed] of [["single", 348, 1], ["multi_turn", 347, 3]]) {
    const m = partial.source_metrics[policy];
    assert.deepEqual([m.available, m.failed, m.missing, m.expected, m.hit_at_10], [n, failed, 1000 - n, 1000, n / 1000]);
  }
  assert.equal(partial.source_metrics.incomplete_questions, 656);
  assert.match(render(), /2wikimultihopqa \| single \| Incomplete/);
  pop.scores[0].initial_sha256 = "b".repeat(64);
  assert.equal(metrics().incomplete_questions, 1);
  pop.identity.scoring_policy = "public-rag-em-f1-canonical-sources-v1";
  assert.equal(run().complete, false);
  assert.deepEqual(metrics().single, single);
  pop.scores.push(pop.scores[0]);
  assert.equal(metrics().unavailable, "duplicate_observation");
  pop.scores.pop();
  pop.scores[0].recall_at_5 = 2;
  assert.equal(metrics().unavailable, "invalid_or_missing_fields");
  delete pop.scores[0].recall_at_5;
  assert.equal(metrics().unavailable, "invalid_or_missing_fields");
  pop.scores[0].question_id = "unsafe-canary";
  assert.equal(metrics().unavailable, "invalid_identity");
  delete pop.scores;
  assert.equal(metrics().unavailable, "unsupported_format");
  assert.ok(output.some(line => line.includes("source_metric_summary") && line.includes('"missing":652')));
  assert.ok(output.every(line => !line.includes("unsafe-canary") && !line.includes("popqa:")));
});

const splitEnv = {
  ...hostedTest, ...successfulJobs, EVAL_MODE: "live", EVAL_READER_MODE: "single+multiple", EVAL_PHASE: "answers", EVAL_RECALL_TRIAL: "split",
  EVAL_PR_NUMBER: "42", EVAL_IMAGE_REVISION: revision, EVAL_IMAGE: `ghcr.io/${repository}-preview:test-42@sha256:${"a".repeat(64)}`,
  EVAL_SEED_VERSION: "20261217T022244000Z-v2.9.6", EVAL_ANSWER_WORKERS: "6",
  EVAL_SOURCE_REPOSITORY: repository, EVAL_SOURCE_REVISION: revision, EVAL_BASE_REVISION: "d".repeat(40),
  GITHUB_REPOSITORY: repository, GITHUB_EVENT_NAME: "workflow_dispatch", GITHUB_REF: "refs/heads/feature",
  GITHUB_SHA: revision, GITHUB_WORKFLOW_SHA: revision,
  GITHUB_WORKFLOW_REF: `${repository}/.github/workflows/run-evaluation.yml@refs/heads/feature`,
};
const splitPins = Object.fromEntries(registry.datasets.map(({ id }, i) =>
  [id, { image: seedPin.replace("d".repeat(64), String(i).repeat(64)), canonical_sha256: "c".repeat(64), mapping_sha256: "1".repeat(64) }]));
const trialWire = JSON.stringify(splitManifest(registry.datasets));
const splitPlan = { ...campaign, pr: "42", image: splitEnv.EVAL_IMAGE, base: splitEnv.EVAL_BASE_REVISION,
  repository, seedVersion: splitEnv.EVAL_SEED_VERSION, answerWorkers: 6, manifestHash: sha256(trialWire), pins: splitPins };

test("split summary retains known missing seed pins without labeling a valid pin as failed", t => {
  const errors = t.mock.method(console, "error", () => {});
  t.mock.method(console, "info", () => {});
  const report = aggregateSplit(registry, [], { ...splitPlan, pins: {
    ...splitPins, popqa: { failure: "published_seed_missing" }, musique: { failure: "unrecognized diagnostic" },
  } });
  const rows = Object.fromEntries(report.datasets.map(row => [row.dataset, row]));
  assert.equal(report.complete, false);
  assert.equal(report.split_complete, false);
  assert.equal(report.completed_answers, null);
  assert.equal(rows.popqa.unavailable, "published_seed_missing");
  assert.equal(rows.musique.unavailable, "seed pin missing");
  assert.equal(rows.hotpotqa.unavailable, "no verified reader cell");
  for (const [dataset, failure] of [["popqa", "published_seed_missing"], ["musique", "seed pin missing"],
    ["hotpotqa", "missing or timed-out reader"]]) {
    assert.deepEqual(rows[dataset].cells.map(cell => [cell.complete, cell.failure]), [[false, failure], [false, failure]]);
  }
  const diagnostics = errors.mock.calls.map(call => JSON.parse(call.arguments[1]));
  const popqaDiagnostics = diagnostics.filter(event => event.dataset === "popqa");
  assert.equal(popqaDiagnostics.length, 2);
  assert.ok(popqaDiagnostics.every(event => event.reason === "published_seed_missing" &&
    event.action === "Inspect the seed pinning step; do not use as a complete trial"));
  assert.ok(!JSON.stringify(diagnostics).includes("unrecognized diagnostic"));
  const markdown = evaluationSummary(report, { heading: "QA", source: revision, image: splitPlan.image, workers: 6 });
  assert.ok(markdown.includes("**popqa** — published_seed_missing"));
});

function splitReport(dataset, policy) {
  const report = frozenReport(dataset);
  const id = dataset.id;
  Object.assign(report.identity, { version: 2, recall_trial: "split", reader_policy: policy, run_attempt: 1,
    run_id: `42-${id}-off-${policy}`, source_repository: repository, base_revision: splitPlan.base, pr_number: "42",
    image: splitPlan.image, manifest_sha256: splitPlan.manifestHash, seed_version: splitPlan.seedVersion,
    seed_image: splitPins[id].image, mapping_sha256: splitPins[id].mapping_sha256,
    history_policy: "incremental-history-v1", text_followup_policy: "unseen-text-v1",
    retrieval_strategy: "ordinary", model: "dense-mem-testing", answer_workers: 6 });
  const recall = { p50_ms: 500, p95_ms: 950, p99_ms: 990 };
  report.successful_timings = { version: "split-timing-v1", initial_search: { ...recall }, returned_recall: { ...recall },
    time_to_answer: { p50_ms: 501, p95_ms: 951, p99_ms: 991 } };
  report.expected_answers = report.completed_answers = dataset.questions.rows;
  report.scores = report.scores.filter(s => s.policy === policy);
  for (const [index, score] of report.scores.entries()) {
    const elapsedMS = index + 1, elapsedUS = elapsedMS * 1000;
    if (policy === "single") score.weight_replay = { version: 1, query_group: index + 1,
      arms: Object.fromEntries(["reduced", "full", "zero", "removed"].map(name =>
        [name, { recall: [0.5, 0.5, 1], text: 0.5, returned: [3] }])) };
    Object.assign(score, { reader_input_version: "memory-calls-v1", reader_input_sha256: "9".repeat(64),
      first_reader_version: "first-reader-v1", first_reader_sha256: (policy === "single" ? "a" : "b").repeat(64),
      initial_supporting_text_coverage: 0.5, final_supporting_text_coverage: 0.5, f1: 0.4, cited_gold_source_coverage: 0.2,
      recall_at_5: 0.5, recall_at_10: 1, all_support_retrieved: true,
      membership: { version: 1, gold_count: 2, ordinal_sha256: "6".repeat(64), candidate_union: [3], returned_top10: [3] },
      memory_calls: 1, provider_calls: 1, citations: 1, valid_citations: 1, elapsed_ms: 1, full_ms: elapsedMS + 1, initial_ms: elapsedMS,
      timing: { version: 1, reader_attempts: 1, reader_retries: 0, reader_timeouts: 0,
        reader_http_us: 400, reader_queue_us: 50, reader_backoff_us: 0,
        calls: [{ tool: "recall_memory", successful: true, client_us: elapsedUS, server_us: elapsedUS, statements: 1, provider_attempts: 1,
          embedding_http_us: 15, assessment_http_us: 0, rerank_http_us: 0, fusion_us: 0, selection_us: 0, space_merge_us: 0,
          sql_only_us: 10, provider_only_us: 10, overlap_us: 5, application_us: 0, queue_us: 0, backoff_us: 0, residual_us: elapsedUS - 25 }] } });
  }
  report.comparison_matrix = report.comparison_matrix.filter(axis => axis.policy === policy);
  report.comparison_matrix[0].observed = dataset.questions.rows;
  report.comparison_matrix[0].memory_calls = dataset.questions.rows;
  report.comparison_matrix[0].all_support_recovery_rate = 1;
  Object.assign(report.comparison_matrix[0].mean, { recall_at_5: 0.5, recall_at_10: 1, initial_supporting_text_coverage: 0.5,
    final_supporting_text_coverage: 0.5 });
  return report;
}

test("ten split jobs reconcile without reader parity; reject duplicates, score drift, failed evidence and stale ownership", async t => {
  t.mock.method(console, "info", () => {});
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "split-aggregate-"));
  const prior = process.exitCode;
  t.after(() => { process.exitCode = prior; fs.rmSync(dir, { recursive: true, force: true }); });
  const env = { ...splitEnv, RUNNER_TEMP: dir, GITHUB_OUTPUT: path.join(dir, "out"), GITHUB_STEP_SUMMARY: path.join(dir, "summary"),
    EVAL_TRIAL_MANIFEST: trialWire, EVAL_MANIFEST_SHA256: splitPlan.manifestHash, EVAL_PINNED_SEEDS: JSON.stringify(splitPins) };
  const root = path.join(dir, "evaluation-reports");
  const reports = [];
  for (const dataset of registry.datasets) for (const reader of ["single", "multi_turn"]) {
    const report = splitReport(dataset, reader);
    const folder = path.join(root, `evaluation-${dataset.id}-off-${reader}`);
    fs.mkdirSync(folder, { recursive: true });
    const bytes = JSON.stringify(report);
    const cleanup = JSON.stringify({ version: 1, complete: true, run_attempt: 1, run_id: report.identity.run_id,
      manifest_sha256: splitPlan.manifestHash, scores_sha256: sha256(bytes) });
    fs.writeFileSync(path.join(folder, "scores.json"), bytes);
    fs.writeFileSync(path.join(folder, "cleanup.json"), cleanup);
    reports.push({ ...report, cleanup_sha256: sha256(cleanup), scores_sha256: sha256(bytes) });
  }
  await readArchivedTrial(env);
  const result = () => JSON.parse(fs.readFileSync(path.join(root, "aggregate/comparison.json")));
  const complete = result();
  assert.ok(complete.complete && complete.split_complete && !complete.full_public_campaign);
  assert.equal(complete.completed_answers, 10000);
  assert.equal(complete.datasets[0].source_metrics.single.valid_quote_rate, 1);
  assert.equal(complete.datasets[0].cells[0].weight_replay.all.ties, 1000);
  assert.equal(complete.datasets[0].cells[1].weight_replay, undefined);
  assert.match(fs.readFileSync(env.GITHUB_STEP_SUMMARY, "utf8"), /Same-packet replay/);
  // The first call took two server HTTP attempts and a backoff, but the reader never retried.
  const serverRetried = structuredClone(reports[0]);
  const first = serverRetried.scores[0].timing.calls[0];
  first.provider_attempts = 2;
  first.backoff_us = 5;
  first.residual_us -= 5;
  const serverSummary = aggregateSplit(registry, [serverRetried, ...reports.slice(1)], splitPlan);
  assert.equal(serverSummary.complete, true);
  assert.equal(serverSummary.datasets[0].source_metrics.single.server_provider_attempts, 1001);
  assert.equal(serverSummary.datasets[0].source_metrics.single.reader_retries, 0);
  assert.equal(serverSummary.datasets[0].source_metrics.single.timing_us.backoff, 5);
  const serverMarkdown = renderTrialComparison({ current: { report: serverSummary, sha256: sha256(JSON.stringify(serverSummary)) } });
  assert.match(serverMarkdown, /hotpotqa\/single \| [0-9]+ \/ [0-9]+ \/ 1001 \| 0 \/ 0 \|/);
  assert.match(serverMarkdown, /Server retry and timeout counts are unavailable/);
  assert.equal(complete.datasets[0].source_metrics.single.timing_us.residual, 500475000);
  assert.deepEqual(complete.datasets[0].source_metrics.paired_em, { wins: 0, losses: 0, ties: 0, unpaired: 1000, mismatched: 1000, unavailable: 0 });
  const receipt = fs.readFileSync(env.GITHUB_OUTPUT, "utf8").trim().slice("complete_report=".length);
  assert.ok(Buffer.byteLength(receipt) <= 48_000);
  assert.equal(JSON.parse(receipt).cells.length, 10);
  assert.match(JSON.parse(receipt).markdown, /Unavailable \| Unavailable \| Unavailable \| 1,000 \| 1,000/);
  const historical = structuredClone(complete);
  historical.complete = historical.split_complete = false;
  historical.completed_answers--;
  historical.datasets[0].complete = false;
  historical.datasets[0].completed--;
  historical.datasets[0].matrix[0].completed--;
  historical.datasets[0].matrix[0].failed++;
  const comparisonEvents = [];
  const provenance = { run_id: "42", run_attempt: 1, source_revision: revision, created_at: "2026-12-16T20:08:10Z",
    jobs: [{ dataset: "hotpotqa", reader_policy: "single", job_id: "123", job_name: "Evaluate hotpotqa ontology off single" }] };
  const offline = renderTrialComparison({ current: { report: complete, sha256: sha256(fs.readFileSync(path.join(root, "aggregate/comparison.json"))), artifacts: root,
    provenance: { report: provenance, sha256: sha256(JSON.stringify(provenance)) } },
    reference: { report: historical, sha256: sha256(JSON.stringify(historical)) }, referenceType: "historical",
    emit: (...event) => comparisonEvents.push(event) });
  assert.ok(Buffer.byteLength(offline) <= 48_000);
  const stale = structuredClone(complete);
  stale.datasets[0].cells[0].weight_replay.all.ties--;
  assert.throws(() => renderTrialComparison({ current: { report: stale, sha256: sha256(JSON.stringify(stale)), artifacts: root } }), /Inconsistent weight comparison/);
  assert.ok(offline.includes("2026-12-16T20:08:10Z"));
  assert.ok(offline.includes("[Job 123](https://github.com/markhuangai/dense-mem/actions/runs/42/job/123)"));
  assert.match(offline, /hotpotqa\/single \| 1000\/1000 \| 0 \/ 0 \/ 0 \| 999\/1000 \| 1 \/ 0 \/ 0 \| Descriptive only/);
  assert.match(offline, /hotpotqa \| Unavailable \| 1000 \| 1000 \| 0/);
  assert.ok(comparisonEvents.some(event => event[1] === "eval_reference_unavailable" && event[2].reason === "Descriptive only"));
  assert.ok(comparisonEvents.some(event => event[1] === "eval_comparison" && event[2].matched_cells === 0));
  const summarize = rows => aggregateSplit(registry, rows, splitPlan);
  assert.equal(summarize(reports.slice(1)).completed_answers, 9000);
  const firstArtifact = path.join(root, "evaluation-hotpotqa-off-single");
  const secondArtifact = path.join(root, "evaluation-hotpotqa-off-multi_turn");
  const original = new Map(["scores.json", "cleanup.json"].map(name => [name, fs.readFileSync(path.join(firstArtifact, name))]));
  fs.rmSync(path.join(root, "aggregate"), { recursive: true });
  fs.writeFileSync(env.GITHUB_OUTPUT, "");
  for (const name of original.keys()) fs.copyFileSync(path.join(secondArtifact, name), path.join(firstArtifact, name));
  // Historical split receipts cannot enter the hosted aggregation path.
  await assert.rejects(main("aggregate", env), /historical protocols are read-only/);
  assert.equal(fs.existsSync(path.join(root, "aggregate")), false);
  const archiveModule = JSON.stringify(new URL("./archived-trial.mjs", import.meta.url).href);
  const archiveCommand = `import { readArchivedTrial } from ${archiveModule}; await readArchivedTrial(process.env);`;
  const child = spawnSync(process.execPath, ["--input-type=module", "--eval", archiveCommand], { env, encoding: "utf8" });
  assert.ifError(child.error);
  assert.equal(child.status, 1);
  assert.equal(fs.readFileSync(env.GITHUB_OUTPUT, "utf8"), "");
  assert.equal(result().split_complete, false);
  const duplicate = child.stderr.split("\n").filter(line => line.startsWith("eval_cell_invalid "))
    .map(line => JSON.parse(line.slice("eval_cell_invalid ".length))).find(event => event.reason === "duplicate reports");
  assert.ok(duplicate, "duplicate reader evidence must emit an ERROR diagnostic on workflow stderr");
  assert.equal(duplicate.dataset, "hotpotqa");
  assert.equal(duplicate.reader_policy, "multi_turn");
  assert.equal(duplicate.run_identity, "matches");
  assert.equal(Object.hasOwn(duplicate, "expected"), false);
  assert.equal(Object.hasOwn(duplicate, "observed"), false);
  const outcomes = child.stdout.split("\n").filter(line => line.startsWith("eval_dataset_outcome "))
    .map(line => JSON.parse(line.slice("eval_dataset_outcome ".length)));
  assert.equal(outcomes.length, registry.datasets.length);
  assert.ok(outcomes.every(event => !Object.hasOwn(event, "run_id")));
  assert.equal(result().workflow_run_id, splitPlan.runID);
  assert.equal(duplicate.reports, 2);
  assert.equal(duplicate.expected_attempt, 1);
  assert.equal(duplicate.observed_attempt, 1);
  assert.equal(duplicate.action, "Inspect the attempt, cell result, capture and owned cleanup; do not use as a complete trial");
  for (const [name, bytes] of original) fs.writeFileSync(path.join(firstArtifact, name), bytes);
  for (const change of [r => { r.identity.run_attempt = 2; }, r => { r.identity.base_revision = revision; },
    r => { delete r.scores[0].weight_replay; }, r => { r.scores[0].weight_replay.arms.full.gold = "label"; },
    r => { r.scores[0].question_id = r.scores[1].question_id; }, r => { r.scores[0].membership.candidate_union = [1]; },
    r => { delete r.successful_timings.time_to_answer; },
    r => { r.scores[0].membership.returned_top10 = [1]; }, r => { delete r.scores[0].timing; }, r => { r.owned_cleanup = false; },
    r => { r.capture_complete = false; }, r => { r.scores[0].completed = false; }, r => { r.comparison_matrix[0].mean.f1 = 0.9; }]) {
    const damaged = structuredClone(reports[0]);
    change(damaged);
    assert.equal(summarize([damaged, ...reports.slice(1)]).complete, false);
  }
  const timingChanges = {
    "successful call without a SQL statement": (t, c) => { c.statements = 0; },
    "missing provider attempt count": (t, c) => { delete c.provider_attempts; },
    "provider HTTP without a provider attempt": (t, c) => { c.provider_attempts = 0; },
    "provider union smaller than one measured HTTP stage": (t, c) => { c.embedding_http_us++; },
    "provider union larger than the measured HTTP sum": (t, c) => { c.embedding_http_us--; },
    "broken server partition": (t, c) => { c.residual_us++; },
    "client interval disagrees with initial Recall": (t, c) => { c.client_us += 2; },
    "too many retries": t => { t.reader_retries = 2; },
    "too many timeouts": t => { t.reader_timeouts = 2; },
    "reader intervals exceed elapsed time": t => { t.reader_queue_us = 601; },
  };
  for (const [reason, change] of Object.entries(timingChanges)) {
    const damaged = structuredClone(reports[0]), timing = damaged.scores[0].timing;
    change(timing, timing.calls[0]);
    const outdated = summarize([damaged, ...reports.slice(1)]);
    assert.equal(outdated.complete, false, reason);
    assert.equal(outdated.datasets[0].cells[0].successful_timings, undefined, reason);
    assert.equal(outdated.datasets[0].cells[1].complete, true, reason);
  }
  const recovered = structuredClone(reports[1]);
  recovered.scores = recovered.scores.slice(0, 250);
  for (const score of recovered.scores) {
    delete score.membership;
    delete score.timing;
  }
  delete recovered.successful_timings;
  recovered.complete = recovered.capture_complete = recovered.model_verified_before_cutoff = false;
  recovered.failure = "scoring or preservation interrupted before the terminal report";
  const [recoveredAxis] = recovered.comparison_matrix;
  recovered.completed_answers = recoveredAxis.completed = recoveredAxis.observed = 250;
  recoveredAxis.missing = 750;
  recoveredAxis.all_support_recovery_rate = 0.25;
  for (const key of Object.keys(recoveredAxis.mean)) recoveredAxis.mean[key] *= 0.25;
  const interrupted = summarize([reports[0], recovered, ...reports.slice(2)]);
  assert.equal(interrupted.split_complete, false);
  assert.equal(interrupted.completed_answers, 9250);
  const partial = interrupted.datasets[0];
  assert.equal(partial.cells[0].complete, true);
  assert.equal(partial.cells[1].complete, false);
  assert.equal(partial.cells[1].successful_timings, undefined);
  const partialSummary = evaluationSummary(interrupted, { heading: "QA", source: revision, image: pinnedImage, workers: 6 });
  assert.match(partialSummary, /\| hotpotqa \| single \| Complete \| 1,000 \/ 1,000 \|/);
  assert.match(partialSummary, /\| hotpotqa \| multi_turn \| Incomplete \| 250 \/ 1,000 \|/);
  assert.equal(partial.source_metrics.single.all_at_10, 1);
  assert.equal(partial.source_metrics.single.timing_us.residual, 500475000);
  assert.equal(partial.source_metrics.multi_turn.recall_at_10, 0.25);
  assert.equal(partial.source_metrics.multi_turn.timing_us, undefined);
  assert.equal(partial.source_metrics.incompatible_source_ordinals, undefined);
  assert.deepEqual(partial.source_metrics.paired_em, { wins: 0, losses: 0, ties: 0, unpaired: 1000, mismatched: 0, unavailable: 250 });

  const wrongOrdinal = structuredClone(reports[0]);
  wrongOrdinal.scores[0].membership.ordinal_sha256 = "f".repeat(64);
  const inconsistent = summarize([wrongOrdinal, ...reports.slice(1)]);
  assert.equal(inconsistent.split_complete, false);
  assert.equal(inconsistent.datasets[0].source_metrics.incompatible_source_ordinals, 1);
  assert.equal(inconsistent.datasets[0].source_metrics.multi_turn.all_at_10, 1);
  assert.equal(inconsistent.datasets[0].source_metrics.paired_em.unavailable, 1);

  const wrongSupport = structuredClone(reports[0]);
  wrongSupport.comparison_matrix[0].all_support_recovery_rate = 0.95;
  const unsupported = summarize([wrongSupport, ...reports.slice(1)]);
  assert.equal(unsupported.complete, false);
  assert.equal(unsupported.datasets[0].matrix[0].all_support_recovery_rate, undefined);
  const wrongQuantile = structuredClone(reports[0]);
  wrongQuantile.successful_timings.initial_search.p95_ms = 951;
  const invalidTiming = summarize([wrongQuantile, ...reports.slice(1)]);
  assert.equal(invalidTiming.complete, false);
  assert.equal(invalidTiming.datasets[0].cells[0].successful_timings, undefined);
  assert.equal(invalidTiming.datasets[0].matrix[0].all_support_recovery_rate, 1);
  const multi = reports[1].scores;
  multi[0].first_reader_sha256 = reports[0].scores[0].first_reader_sha256;
  multi[1].first_reader_version = "unsupported";
  const pairs = summarize(reports).datasets[0].source_metrics.paired_em;
  assert.deepEqual(pairs, { wins: 0, losses: 0, ties: 1, unpaired: 999, mismatched: 998, unavailable: 1 });
  fs.writeFileSync(env.GITHUB_OUTPUT, "");
  fs.rmSync(path.join(root, "aggregate"), { recursive: true });
  fs.appendFileSync(path.join(root, "evaluation-hotpotqa-off-single/scores.json"), "\n");
  await readArchivedTrial(env);
  assert.equal(process.exitCode, 1);
  assert.equal(result().split_complete, false);
  assert.equal(fs.readFileSync(env.GITHUB_OUTPUT, "utf8"), "");
});

const hopPlan = { ...splitPlan, trial: "hop", manifestHash: sha256(JSON.stringify(splitManifest(registry.datasets, "hop"))) };

function hopReport(d, reader) {
  const r = splitReport(d, reader), single = reader === "single";
  Object.assign(r.identity, {recall_trial:"hop",version:3,retrieval_strategy:single?"generation_hop":"ordinary",manifest_sha256:hopPlan.manifestHash});
  Object.assign(r, {scores_sha256:"a".repeat(64),cleanup_sha256:"b".repeat(64),owned_cleanup:true});
  r.successful_timings.version = "hop-timing-v1";
  if (single) r.successful_timings.initial_search = {p50_ms:0.001,p95_ms:0.001,p99_ms:0.001};
  for (const score of r.scores) {
    delete score.weight_replay;
    score.all_support_at_5=false;
    score.trial_outcome={version:1,hit_at_1:true,hit_at_5:true,hit_at_10:true,all_at_1:false,exact_match_with_all_valid_quotes:false,reader_timed_out:false};
    if (single) score.hop={version:1,stop_reason:"sufficient",rounds:2,lookups:1,attempted_lookups:1,assessment:{attempts:3,retries:1,timeouts:0},optional_degradation:false,initial_search_us:1,
      candidate_union_verified:true,first_rank_changed:false,recovered_top10:[2],displaced_top10:[0],
      stages:[{lookup:0,recall:[.5,.5,.5],text_coverage:0,candidate_union_verified:true,membership:{...score.membership,returned_top10:[1]}},
        {lookup:1,recall:[.5,.5,1],text_coverage:.5,candidate_union_verified:true,membership:score.membership}]};
  }
  return r;
}


test("hop requires exactly ten independently verified receipts and measures ordinary initial versus final, not fused weight replay", t => {
  t.mock.method(console,"info",()=>{}); t.mock.method(console,"error",()=>{});
  const reports = registry.datasets.flatMap(dataset => ["single", "multi_turn"].map(reader => hopReport(dataset, reader)));
  const run = (rows=reports) => aggregateSplit(registry,rows,hopPlan);
  const good=run(); assert.equal(good.hop_complete,true); assert.equal(good.full_public_campaign,false); assert.equal(good.split_complete,undefined);
  assert.equal(good.datasets[0].cells[0].hop_summary.partial_to_complete,1000);
  assert.deepEqual(good.datasets[0].cells[0].hop_summary.assessment,
    {observed:1000,timeout_observed:1000,attempts:3000,retries:1000,timeouts:0});
  assert.equal(good.datasets[0].source_metrics.paired_em.mismatched,1000);
  const first=reports[0], score=first.scores[0], previous=score.hop;
  for (const broken of [{...previous,stages:[]},{...previous,recovered_top10:[0]},{...previous,initial_search_us:2000},
    {...previous,stop_reason:"unexpected-private-text"}, {...previous,stop_reason:"exhausted"}, {...previous,stop_reason:"no_progress"},
    {...previous,attempted_lookups:2}, {...previous,assessment:{attempts:7,retries:1,timeouts:0}},
    {...previous,assessment:{attempts:3,retries:1,timeouts:4}},
    {...previous,stop_reason:"exhausted",attempted_lookups:2,lookups:2,stages:[...previous.stages,{...previous.stages[1],lookup:2}],
      assessment:{attempts:0,retries:0,timeouts:0}},
    {...previous,stop_reason:"exhausted",attempted_lookups:2,lookups:2,stages:[...previous.stages,{...previous.stages[1],lookup:2}],
      assessment:{attempts:2,retries:1,timeouts:0}}]) { score.hop=broken; assert.equal(run().hop_complete,false); }
  score.hop={...previous,attempted_lookups:2,stop_reason:"deadline",incomplete_lookup:"deadline",optional_degradation:true,
    assessment:{attempts:3,retries:1,timeouts:null}};
  assert.equal(run().hop_complete,false); // retained Recall's optional marker is serialized as degraded
  score.degraded = true;
  const attestedOptional = score.hop;
  score.hop = {...attestedOptional,assessment:null};
  assert.equal(run().hop_complete,false);
  score.hop = attestedOptional;
  const partial=run();
  assert.equal(partial.hop_complete,true);
  assert.equal(partial.datasets[0].cells[0].hop_summary.incomplete_lookups.deadline,1);
  assert.equal(partial.datasets[0].cells[0].hop_summary.assessment.timeout_observed,999);
  assert.equal(partial.datasets[0].cells[0].hop_summary.optional_degradations,1);
  assert.equal(partial.datasets[0].source_metrics.single.degraded,1);
  score.hop=previous; assert.equal(run().hop_complete,false);
  score.degraded=false;
  // The real initial 'pending' state can have no degradation code.
  // Even with valid observation/timing and an answer it is not an eligible cell.
  score.hop={...previous,stop_reason:"initial_degraded",rounds:0,lookups:0,attempted_lookups:0,
    assessment:{attempts:0,retries:0,timeouts:0},stages:[previous.stages[0]]};
  assert.equal(run().hop_complete,false);
  score.hop=previous; score.weight_replay={version:1}; assert.equal(run().hop_complete,false); delete score.weight_replay;
  assert.equal(run([reports[0],...reports.slice(0,9)]).hop_complete,false);
  assert.equal(run(reports.slice(1)).hop_complete,false);
  first.identity.retrieval_strategy="ordinary"; assert.equal(run().hop_complete,false);
});

test("only the bound initial generation-hop Recall can exceed the ordinary SQL statement cap", t => {
  t.mock.method(console, "info", () => {});
  t.mock.method(console, "error", () => {});
  const dataset = registry.datasets[0];
  const scoped = { ...registry, datasets: [dataset] };
  const generation = hopReport(dataset, "single");
  const control = hopReport(dataset, "multi_turn");
  const split = splitReport(dataset, "single");
  Object.assign(split, { scores_sha256: "a".repeat(64), cleanup_sha256: "b".repeat(64) });

  for (const n of [256, 257, 4096, 4097]) {
    for (const report of [generation, control, split]) report.scores[0].timing.calls[0].statements = n;
    // Both hop cells share the same phase and matrix hash, but not the same SQL allowance.
    const current = aggregateSplit(scoped, [generation, control], hopPlan).datasets[0];
    assert.equal(current.cells[0].complete, n <= 4096, `generation-hop initial: ${n}`);
    assert.equal(current.cells[1].complete, n <= 256, `ordinary hop control initial: ${n}`);
    if (n <= 4096) {
      assert.equal(current.cells[0].timed_observations, 1000);
      assert.equal(current.cells[0].successful_timings.initial_search.p99_ms, 0.001);
      assert.equal(current.source_metrics.single.timing_us.sql_only, 10_000);
    }
    const baseline = aggregateSplit(scoped, [split], splitPlan).datasets[0].cells[0];
    assert.equal(baseline.complete, n <= 256, `ordinary legacy split initial: ${n}`);
  }

  const initial = control.scores[0].timing.calls[0];
  initial.statements = 256;
  const followup = { ...initial };
  control.scores[0].timing.calls.push(followup);
  control.scores[0].memory_calls++;
  control.comparison_matrix[0].memory_calls++;
  for (const tool of ["recall_memory", "trace_memory"]) for (const n of [256, 257, 4096, 4097]) {
    Object.assign(followup, { tool, statements: n });
    const later = aggregateSplit(scoped, [control], hopPlan).datasets[0].cells[1];
    assert.equal(later.complete, n <= 256, `${tool} follow-up: ${n}`);
  }

  generation.scores[0].timing.calls[0] = { ...generation.scores[0].timing.calls[0], tool: "trace_memory", statements: 257 };
  assert.equal(aggregateSplit(scoped, [generation], hopPlan).datasets[0].cells[0].complete, false);
  generation.scores[0].timing.calls[0].tool = "recall_memory";
  generation.identity.evaluation_phase = "retrieval";
  const forged = aggregateSplit(scoped, [generation], hopPlan).datasets[0].cells[0];
  assert.equal(forged.complete, false);
  assert.equal(forged.identity, undefined);
});

test("a protected timing-only hop receipt keeps measured failures but cannot complete a reader cell", t => {
  t.mock.method(console, "info", () => {});
  t.mock.method(console, "error", () => {});
  const dataset = { ...registry.datasets[0], questions: { ...registry.datasets[0].questions, rows: 4 } };
  const r = hopReport(dataset, "single");
  for (const row of r.scores) {
    delete row.hop;
    delete row.membership;
  }
  const [answered, initialFailed, readerFailed, untimed] = r.scores;
  for (const row of [initialFailed, readerFailed, untimed]) {
    row.completed = false;
    row.trial_outcome.failure = "reader_error";
  }
  Object.assign(initialFailed, { provider_calls: 0, recall_at_1: 0, recall_at_5: 0, recall_at_10: 0,
    all_support_at_5: false, all_support_retrieved: false });
  Object.assign(initialFailed.timing, { reader_attempts: 0, reader_http_us: 0, reader_queue_us: 0 });
  Object.assign(initialFailed.trial_outcome, { failure: "initial_recall", hit_at_1: false, hit_at_5: false, hit_at_10: false });
  Object.assign(initialFailed.timing.calls[0], { successful: false, statements: 257 });
  readerFailed.timing.reader_timeouts = 1;
  readerFailed.trial_outcome.reader_timed_out = true;
  delete untimed.timing;
  untimed.full_ms = 100;
  Object.assign(r, { complete: false, completed_answers: 1, capture_complete: false });
  Object.assign(r.comparison_matrix[0], { completed: 1, failed: 3 });
  r.successful_timings = { version: "hop-timing-v1",
    returned_recall: {p50_ms: answered.initial_ms, p95_ms: readerFailed.initial_ms, p99_ms: readerFailed.initial_ms},
    time_to_answer: {p50_ms: 2, p95_ms: 2, p99_ms: 2},
    time_to_failure: {p50_ms: 3, p95_ms: 4, p99_ms: 4},
    failed_answers: 2, timed_out_answers: 1, reader_timeouts: 1 };
  const project = () => aggregateSplit({ ...registry, datasets: [dataset] }, [r], hopPlan).datasets[0];
  const row = project();
  assert.equal(row.cells[0].complete, false);
  assert.equal(row.cells[0].timed_observations, 3);
  assert.equal(row.cells[0].successful_timings.initial_search, undefined);
  assert.equal(row.cells[0].successful_timings.time_to_failure.p95_ms, 4);
  assert.equal(row.cells[0].hop_summary, undefined);
  assert.equal(row.source_metrics.single.timed_observations, 3);
  assert.equal(row.source_metrics.single.total_time_to_failure_ms, 7);
  r.successful_timings.initial_search = {p50_ms: 1, p95_ms: 1, p99_ms: 1};
  assert.equal(project().cells[0].successful_timings, undefined);
});

test("a killed scoring process fails without a restart", async t => {
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), "scoring-kill-"));
  t.after(() => fs.rmSync(directory, { recursive: true, force: true }));
  const probe = path.join(directory, "worker");
  fs.writeFileSync(probe, '#!/bin/sh\necho "$1" >> "$2"\nkill -KILL $$\n', { mode: 0o700 });
  const paths = { directory, manifestFile: path.join(directory, "starts"), runID: "42-hotpotqa-off", dataset: "hotpotqa" };
  await assert.rejects(runBinary("run", { paths, state: { environment: {} } }, {
    EVAL_RUNNER_BINARY: probe, EVAL_MODEL_DEADLINE_EPOCH: String(Math.floor(Date.now() / 1000) + 120),
  }), /Runner binary operation failed/);
  assert.equal(fs.readFileSync(paths.manifestFile, "utf8"), "run\n");
  assert.ok(!fs.existsSync(path.join(directory, "public")));
});

test("runner streams protected scoring diagnostics to Actions", t => {
  if (process.platform === "win32") {t.skip("hosted evaluation uses Linux file descriptors");return;}
  const root = fs.mkdtempSync(path.join(os.tmpdir(),"hop-console-"));
  t.after(() => fs.rmSync(root,{recursive:true,force:true}));
  const runID="42-hotpotqa-off", directory=path.join(root,"dense-mem-eval-"+runID);
  fs.mkdirSync(directory,{mode:0o700});
  const probe=path.join(root,"probe");
  fs.writeFileSync(probe,'#!/bin/sh\necho eval_progress\necho eval_failed >&2\nexit 17\n',{mode:0o700});
  const moduleURL=new URL("./workflow.mjs",import.meta.url).href;
  const script=`import {runBinary} from ${JSON.stringify(moduleURL)}; const directory=process.env.TEST_DIR; try { await runBinary("run", {paths:{runID:${JSON.stringify(runID)},dataset:"hotpotqa",directory,manifestFile:directory+"/manifest.json"},state:{environment:{}}}); } catch (e) { console.error(e.message);process.exitCode=17; }`;
  const proc=spawnSync(process.execPath,["--input-type=module","--eval",script],{encoding:"utf8",env:{...process.env,RUNNER_TEMP:root,
    EVAL_RUNNER_BINARY:probe,EVAL_MODEL_DEADLINE_EPOCH:String(Math.floor(Date.now()/1000)+120),TEST_DIR:directory}});
  assert.equal(proc.status,17); assert.match(proc.stderr,/inspect scoring diagnostics/);
  assert.equal(proc.stdout, "eval_progress\n");
  assert.match(proc.stderr, /eval_failed/);
  assert.ok(!fs.existsSync(path.join(directory, "protected-console.log")));
  assert.ok(!fs.existsSync(path.join(directory,"public")));
});

test("workflow exposes a bounded setup failure in the scoring step", () => {
  const result = spawnSync(process.execPath, ["tests/eval/scripts/workflow.mjs", "run"], {
    encoding: "utf8", env: { ...hostedTest, EVAL_DATASET: "popqa", EVAL_MODE: "live", RUNNER_TEMP: os.tmpdir(),
      EVAL_SEED_IMAGE: seedPin, DENSE_MEM_EVAL_MODEL: "invalid://private-canary", DENSE_MEM_EVAL_API_KEY: "private-canary" },
  });
  assert.equal(result.status, 1);
  const failure = JSON.parse(result.stderr);
  assert.deepEqual([failure.event, failure.stage, failure.reason], ["evaluation_failed", "run", "configuration"]);
  assert.doesNotMatch(result.stdout + result.stderr, /private-canary/);
});

test("live jobs enforce the Decision and multi-hop reader restriction before setup", async () => {
  for (const mode of ["matrix", "pin-seeds", "run"]) {
    await assert.rejects(main(mode, { ...hostedTest, EVAL_MODE: "live", EVAL_READER_MODE: "single+multiple", EVAL_MULTI_HOP: "true" }), /reader_mode=single.*multi_hop=false/);
  }
  assert.deepEqual(dispatch.liveScoringSelection("single", true), { decision_provider: "absent", reader_mode: "single", multi_hop: true });
  assert.deepEqual(dispatch.liveScoringSelection("single+multiple", false), { decision_provider: "absent", reader_mode: "single+multiple", multi_hop: false });
});

test("reports retain every historical reader and hop combination, including missing data", () => {
  assert.deepEqual(dispatch.scoringSelection(), { decision_provider: "default", reader_mode: "single", multi_hop: true });
  assert.throws(() => dispatch.scoringSelection("single multiple"), /reader_mode/);
  assert.throws(() => dispatch.scoringSelection("single", "0"), /multi_hop/);
  const dataset = { ...registry.datasets[0], questions: { rows: 1 } };
  for (const mode of ["single", "single+multiple"]) for (const hop of [true, false]) {
    const selection = dispatch.scoringSelection(mode, String(hop));
    const planned = { ...campaign, ...selection };
    const row = frozenReport(dataset);
    Object.assign(row.identity, selection);
    row.server_settings.multi_hop = hop;
    bindInitial(row);
    const expected = mode === "single" ? 1 : 2;
    row.expected_answers = row.completed_answers = row.scores.length = row.comparison_matrix.length = expected;
    const run = () => aggregate({ datasets: [dataset] }, [row], planned);
    const result = run();
    assert.equal(result.complete, true);
    assert.equal(result.expected_answers, expected);
    assert.equal(result.multi_hop, hop);
    const summary = evaluationSummary(result, { heading: "Test", source: revision, image: campaign.image, workers: 10 });
    assert.ok(summary.split("\n").includes(`- Readers: ${mode}. Requested multi-hop: ${hop ? "on" : "off"}.`));
    assert.equal(summary.includes("| multi_turn |"), expected === 2);
    row.server_settings.multi_hop = !hop;
    assert.equal(run().complete, false);
    row.server_settings.multi_hop = hop;
    row.identity.multi_hop = !hop;
    assert.equal(run().complete, false);
    row.identity.multi_hop = hop;
    row.scores.push({ ...row.scores[0], policy: "multi_turn" });
    assert.equal(run().complete, false);
    row.scores.pop();
    row.scores.pop();
    assert.equal(run().complete, false);
    assert.equal(run().expected_answers, expected);
  }
});

test("heading runs require a supported policy and matching preview revision", () => {
  const revision = "a".repeat(40);
  const manifest = { source_revision: revision };
  const labels = { "io.dense-mem.heading-policy": "remember.heading.v1", "io.dense-mem.preview.head": revision,
    "org.opencontainers.image.revision": revision };
  const preview = { ...labels, "io.dense-mem.preview.pr": "1082" };
  const bound = { ...manifest };
  headingPolicy(preview, bound, revision, "1082");
  assert.equal(bound.bound_source, true);
  const other = { source_revision: "b".repeat(40) };
  headingPolicy(preview, other, revision, "1083");
  assert.equal(other.bound_source, undefined);
  assert.throws(() => headingPolicy(preview, other, revision, "1082"));
  assert.equal(headingPolicy({}, manifest, revision), "");
  assert.equal(headingPolicy(labels, manifest, revision), "remember.heading.v1");
  assert.equal(headingPolicy(labels, { source_revision: "b".repeat(40) }, revision), "remember.heading.v1");
  assert.throws(() => headingPolicy(labels, { bound_source: true, source_revision: "b".repeat(40) }, revision));
  assert.throws(() => headingPolicy({ ...labels, "io.dense-mem.heading-policy": "unknown" }, manifest, revision));
});

test("a reader timeout preserves verified shared initial retrieval credit", t => {
  t.mock.method(console, "info", () => {});
  const dataset = { ...registry.datasets[0], questions: { rows: 2 } };
  const report = frozenReport(dataset);
  report.identity.heading_policy = "remember.heading.v1";
  report.headings = { policy: report.identity.heading_policy, digest: "d".repeat(64), vectors: 2 };
  for (const row of report.scores) {
    row.recall_at_10 = 1;
    row.membership = { version: 1, gold_count: 2, ordinal_sha256: "b".repeat(64), candidate_union: [3], returned_top10: [3] };
  }
  report.scores[0].completed = false;
  report.scores[0].exact_match = 0;
  report.complete = false;
  report.completed_answers--;
  report.comparison_matrix[0].completed--;
  report.comparison_matrix[0].failed++;
  const metrics = () => aggregate({ datasets: [dataset] }, [report], campaign).datasets[0].source_metrics;
  assert.deepEqual(metrics().membership, { measured: 2, missing: 0, expected: 2, union_recall: 1, returned_recall: 1 });
  assert.equal(metrics().single.failed, 1);
  assert.equal(metrics().incomplete_questions, 1);
  assert.equal(metrics().single.recall_at_10, 1);
  delete report.scores[0].membership;
  assert.equal(metrics().membership.measured, 2);
  report.scores[2].completed = false;
  delete report.scores[2].membership;
  assert.equal(metrics().membership.missing, 1);
});

test("explicit live routing keeps Decision secrets out of absent scoring and rejects drift", () => {
  const limits = serverEnvironment({ ...configuration(valid), importWorkers: 0 }, {});
  assert.equal(limits.AI_VERIFIER_MAX_CONCURRENCY, "4");
  assert.equal(limits.AI_API_EMBEDDING_MAX_CONCURRENCY, "2");
  const env = { EVAL_MODE: "live", EVAL_DECISION_PROVIDER: "absent", DENSE_MEM_EVAL_DECISION_API_KEY: "synthetic-canary" };
  assert.deepEqual(decisionEnvironment(env, "run"), {});
  assert.throws(() => decisionEnvironment({...env, EVAL_DECISION_PROVIDER: "other"}, "run"));
  const dataset = { ...registry.datasets[0], questions: { rows: 2 } };
  const report = frozenReport(dataset);
  const plan = {...campaign, decision_provider: "configured"};
  report.identity.decision_provider = "configured";
  const run = () => aggregate({datasets:[dataset]}, [report], plan);
  assert.equal(run().complete, false);
  report.server_settings.recall_reranking = true;
  bindInitial(report);
  const [first, second] = report.initial_recall.outcomes;
  first.elapsed_ns = 499999000;
  second.elapsed_ns = 500000000;
  assert.equal(run().initial_recall.under_500_rate, 0.5);
  second.status = "failed";
  assert.equal(run().complete, false);
  assert.equal(run().initial_recall.validated, 0);
  for (const score of report.scores) if (score.question_id === second.question_id) score.completed = false;
  assert.equal(run().initial_recall.under_500_rate, 0.5);
  second.question_id = first.question_id;
  assert.equal(run().complete, false);
});

test("mixed reranking, duplicate calls and interrupted initial-only records", () => {
  const datasets = registry.datasets.slice(0, 2).map(d => ({...d, questions:{rows:2}}));
  const reports = datasets.map(frozenReport);
  const run = () => aggregate({datasets}, reports, campaign);
  reports[1].server_settings.recall_reranking = true;
  assert.equal(run().initial_recall, null);
  reports[1].server_settings.recall_reranking = false;
  assert.equal(run().initial_recall.validated, 4);
  const first = reports[0];
  first.complete = false;
  first.completed_answers = 0;
  first.scores = [];
  for (const axis of first.comparison_matrix) Object.assign(axis,{completed:0,missing:2});
  assert.equal(run().initial_recall.validated,4);
  first.initial_recall.outcomes[1].status = "interrupted";
  assert.equal(run().initial_recall.statuses.interrupted,1);
  for (const row of first.initial_recall.outcomes) row.correlation_sha256 = "c".repeat(64);
  assert.equal(run().initial_recall.validated,2);
  assert.equal(run().initial_recall.assigned,4);
  for (const r of reports) r.identity.decision_provider="absent";
  assert.equal(aggregate({datasets},reports,{...campaign,decision_provider:"absent"}).initial_recall.validated,0);
});

test("identical Evidence cannot transfer latency between assignments even before the first reader", () => {
  const dataset = { ...registry.datasets[0], questions: {rows: 1} };
  const report = frozenReport(dataset);
  const run = () => aggregate({datasets: [dataset]}, [report], campaign);
  const [own] = report.initial_recall.outcomes;
  for (const key of ["workflow_run_id", "decision_provider", "canonical_sha256"]) {
    const foreign = structuredClone(report);
    foreign.identity[key] = key === "decision_provider" ? "absent" : "other";
    const [row] = bindInitial(foreign).initial_recall.outcomes;
    row.elapsed_ns = 1;
    report.initial_recall.outcomes[0] = row;
    assert.equal(run().complete, false);
    assert.equal(run().initial_recall.validated, 0);
    report.initial_recall.outcomes[0] = own;
  }
  const foreign = structuredClone(report);
  foreign.server_settings.recall_reranking = true;
  report.scores = [];
  report.complete = false;
  report.completed_answers = 0;
  for (const axis of report.comparison_matrix) Object.assign(axis, {completed: 0, missing: 1});
  assert.equal(run().initial_recall.validated, 1);
  report.initial_recall = bindInitial(foreign).initial_recall;
  assert.equal(run().initial_recall.validated, 0);
});

test("Quick v1 uses the same ordered IDs across jobs, seeds, readers and worker counts", async t => {
  const expected = {
    "hotpotqa": ["hotpotqa:588", "1012867eaf635c4bd94ad5ee76d1a5fcb45f987e396acd47b69d992842d97ca7"],
    "musique": ["musique:406", "ff316ff4b22f77436956b313081b2255700f61c69d8f8f0ebb75788b8043f8df"],
    "2wikimultihopqa": ["2wikimultihopqa:459", "86ca5f3f2f6976cdd9490b59c4d5cf5e7ddb40ea1aa1f4637ffec6e2ecae3242"],
    "nq_rear": ["nq_rear:519", "0845b9d6e6bb0411119a4d15823b1e5d230311ddd9ec2e9dd98f8b6e8eb379f3"],
    "popqa": ["popqa:632", "2adc1823de85b660578b9388800d22adaf82bafdc3d594062183881e48cb6f77"],
  };
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), "quick-matrix-"));
  t.after(() => fs.rmSync(directory, { recursive: true }));
  const env = { ...hostedTest, EVAL_MODE: "live", EVAL_SCORING_SET: "quick-100", GITHUB_OUTPUT: path.join(directory, "output") };
  for (const dataset of registry.datasets) {
    const { question_ids, roster_sha256 } = scoringRoster(dataset, "quick-100");
    assert.equal(question_ids.length, 100);
    assert.equal(new Set(question_ids).size, 100);
    assert.deepEqual([question_ids[0], roster_sha256], expected[dataset.id]);
    assert.equal(sha256(JSON.stringify(question_ids)), roster_sha256);
    assert.deepEqual(scoringRoster(dataset, "smoke-10").question_ids,
      Array.from({ length: 10 }, (_, i) => dataset.adapter + ":" + i));
  }
  for (const fields of [{}, { GITHUB_RUN_ID: "75", EVAL_ANSWER_WORKERS: "10", EVAL_READER_MODE: "single+multiple",
    EVAL_MULTI_HOP: "false", EVAL_SEED_VERSION: "20261225T031020000Z-v2.9.8", EVAL_IMAGE: pinnedImage }]) {
    fs.writeFileSync(env.GITHUB_OUTPUT, "");
    await main("matrix", { ...env, ...fields });
    const jobs = JSON.parse(fs.readFileSync(env.GITHUB_OUTPUT, "utf8").split("\n")[0].slice("matrix=".length)).include;
    assert.deepEqual(jobs, registry.datasets.map(({ id }) => ({ dataset: id, roster_sha256: expected[id][1] })));
  }
  for (const change of [{ EVAL_MODE: "fixtures" }, { EVAL_SMOKE: "true" }, { EVAL_SCORING_SET: "quick" }]) {
    await assert.rejects(main("matrix", { ...env, ...change }), /Fixtures require|retired|Invalid scoring_set/);
  }
  assert.throws(() => scoringRoster({ ...registry.datasets[0], questions: { rows: 999 } }, "quick-100"), /complete public pack/);
});

function quickReport(dataset, both) {
  const { question_ids } = scoringRoster(dataset, "quick-100");
  const report = frozenReport({ ...dataset, questions: { rows: 100 }, question_ids });
  Object.assign(report.identity, { scoring_set: "quick-100", reader_mode: both ? "single+multiple" : "single", multi_hop: !both });
  report.server_settings.multi_hop = !both;
  if (!both) {
    report.comparison_matrix.length = 1;
    report.scores.length = report.expected_answers = report.completed_answers = 100;
  }
  report.scores.reverse();
  report.initial_hops = question_ids.map(question_id => ({ question_id, disabled: both, attempted: both ? 0 : 1,
    recall: [both ? null : [0, 0.5, 1], null] }));
  return bindInitial(report);
}

test("Quick aggregates original source IDs once per question without issuing a full receipt", async t => {
  t.mock.method(console, "info", () => {});
  const code = process.exitCode;
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), "quick-scores-"));
  t.after(() => { fs.rmSync(directory, { recursive: true }); process.exitCode = code; });
  const env = { ...hostedTest, ...successfulJobs, RUNNER_TEMP: directory, EVAL_MODE: "live", EVAL_SCORING_SET: "quick-100",
    EVAL_IMAGE: campaign.image, EVAL_SOURCE_REVISION: campaign.source, EVAL_ANSWER_WORKERS: "10",
    EVAL_PINNED_SEEDS: JSON.stringify(Object.fromEntries(registry.datasets.map(row => [row.id, { image: seedPin }]))),
    GITHUB_STEP_SUMMARY: path.join(directory, "summary"), GITHUB_OUTPUT: path.join(directory, "output") };
  for (const both of [false, true]) {
    const reports = registry.datasets.map(row => quickReport(row, both));
    for (const report of reports) {
      const folder = path.join(directory, "evaluation-reports", "evaluation-quick-" + report.identity.dataset + "-off");
      fs.mkdirSync(folder, { recursive: true });
      fs.writeFileSync(path.join(folder, "scores.json"), JSON.stringify(report));
      fs.writeFileSync(path.join(folder, "cleanup.json"), JSON.stringify({ run_id: report.identity.run_id, complete: true, scores_sha256: sha256(JSON.stringify(report)) }));
    }
    const options = { ...env, EVAL_READER_MODE: both ? "single+multiple" : "single", EVAL_MULTI_HOP: String(!both) };
    for (const count of [1, 5]) {
      fs.writeFileSync(env.GITHUB_STEP_SUMMARY, "");
      await main("aggregate", { ...options, EVAL_DATASET_SELECTION: count === 1 ? '{"hotpotqa":true}' : "" });
      const result = JSON.parse(fs.readFileSync(path.join(directory, "evaluation-reports/aggregate/comparison.json")));
      assert.equal(result.complete, true);
      assert.equal(result.full_public_campaign, false);
      assert.equal(result.smoke, undefined);
      assert.equal(result.initial_recall.assigned, count * 100);
      assert.equal(result.initial_recall.validated, count * 100);
      assert.equal(result.expected_answers, count * (both ? 200 : 100));
      assert.equal(result.completed_answers, result.expected_answers);
      assert.equal(result.datasets[0].source_metrics.single.expected, 100);
      assert.equal(result.datasets[0].source_metrics.hop_1.status, both ? "Disabled" : "Measured");
      assert.equal(result.datasets[0].roster_sha256, reports[0].initial_recall.roster_sha256);
      assert.equal(fs.existsSync(env.GITHUB_OUTPUT), false);
      const summary = fs.readFileSync(env.GITHUB_STEP_SUMMARY, "utf8");
      assert.match(summary, /quick-100.*selection v1/);
      assert.match(summary, /evaluation-quick-comparison/);
      assert.ok(summary.includes(reports[0].initial_recall.roster_sha256));
    }
    const missing = aggregate(registry, reports.slice(1), { ...campaign, scoring_set: "quick-100",
      reader_mode: options.EVAL_READER_MODE, multi_hop: !both });
    assert.equal(missing.complete, false);
    assert.equal(missing.initial_recall.statuses.missing, 100);
    assert.equal(missing.expected_answers, both ? 1000 : 500);
    assert.equal(missing.completed_answers, both ? 800 : 400);
  }
});

test("Quick rejects a self-consistent different sample, mixed identities and invalid scores", t => {
  t.mock.method(console, "info", () => {});
  const log = [];
  t.mock.method(console, "warn", (...parts) => log.push(parts.join(" ")));
  const dataset = registry.datasets[0];
  const run = report => aggregate({ datasets: [dataset] }, [report], { ...campaign, scoring_set: "quick-100", multi_hop: false });
  for (const mutate of [
    ids => { [ids[0], ids[1]] = [ids[1], ids[0]]; },
    ids => { ids[0] = ids[1]; },
    ids => { ids[0] = Array.from({ length: 1000 }, (_, i) => "hotpotqa:" + i).find(id => !ids.includes(id)); },
    ids => { ids[0] = "private-question-canary"; },
  ]) {
    const report = quickReport(dataset, true);
    const ids = report.initial_recall.outcomes.map(row => row.question_id);
    const old = [...ids];
    mutate(ids);
    for (const row of report.scores) row.question_id = ids[old.indexOf(row.question_id)];
    for (const row of report.initial_recall.outcomes) row.question_id = ids[row.ordinal];
    report.initial_recall.roster_sha256 = sha256(JSON.stringify(ids));
    const result = run(bindInitial(report));
    assert.equal(result.complete, false);
    assert.equal(result.initial_recall.validated, 0);
    assert.match(result.datasets[0].unavailable, /roster/);
    assert.ok(log.at(-1).includes(report.initial_recall.roster_sha256));
    assert.doesNotMatch(log.at(-1), /private-question-canary/);
  }
  for (const declared of ["a".repeat(64), "private-digest-canary"]) {
    const report = quickReport(dataset, true);
    const expected = report.initial_recall.roster_sha256;
    report.initial_recall.roster_sha256 = declared;
    assert.equal(run(report).complete, false);
    assert.doesNotMatch(log.at(-1), /private-digest-canary/);
    assert.deepEqual(JSON.parse(log.at(-1).slice("evaluation_roster_mismatch ".length)), {
      stage: "aggregate", run_id: campaign.runID, dataset: dataset.id, scoring_set: "quick-100",
      expected: 100, observed: 100, expected_sha256: expected, observed_sha256: expected,
      declared_sha256: declared.length === 64 ? declared : null,
    });
  }
  for (const mutate of [r => r.identity.scoring_set = "full", r => r.identity.selection_version++,
    r => r.identity.smoke = true, r => r.scores.pop(), r => r.initial_hops[0].question_id = "popqa:632",
    r => r.initial_hops.push(r.initial_hops[0]),
    r => r.scores.push(r.scores[0]), r => r.scores[0].question_id = "popqa:632", r => r.owned_cleanup = false]) {
    const report = quickReport(dataset, true);
    mutate(report);
    assert.equal(run(report).complete, false);
  }
  const interrupted = quickReport(dataset, true);
  interrupted.scores = [];
  interrupted.complete = false;
  interrupted.completed_answers = 0;
  for (const axis of interrupted.comparison_matrix) Object.assign(axis, { completed: 0, missing: 100 });
  interrupted.initial_recall.outcomes[0].status = "unissued";
  const result = run(interrupted);
  assert.equal(result.initial_recall.statuses.unissued, 1);
  assert.equal(result.datasets[0].source_metrics.incomplete_questions, 100);
  assert.equal(result.expected_answers, 200);
  assert.equal(result.complete, false);
});

test("live smoke requires ten ordered questions per selected pack and can only promote its exact five images", async t => {
  t.mock.method(console, "info", () => {});
  const directory = fs.mkdtempSync(path.join(os.tmpdir(), "smoke-aggregate-"));
  const code = process.exitCode;
  t.after(() => { fs.rmSync(directory, { recursive: true }); process.exitCode = code; });
  const image = "ghcr.io/markhuangai/dense-mem-preview@sha256:" + "1".repeat(64);
  const policy = "remember.heading.v1";
  const opts = { ...campaign, reader_mode: "single", decision_provider: "configured", image, answerWorkers: 4, headingPolicy: policy, scoring_set: "smoke-10", pins: {} };
  const reports = registry.datasets.map((row, index) => {
    const report = frozenReport({ ...row, questions: { rows: 10 } });
    const headings = { policy, digest: String(index).repeat(64), vectors: 20, titles: 2, generated: 1, skipped: 1,
      embedding_contract_sha256: "4".repeat(64), search_generation_sha256: "7".repeat(64) };
    const seed = seedPin.slice(0, -64) + String(index).repeat(64);
    opts.pins[row.id] = { image: seed, headings: structuredClone(headings) };
    Object.assign(report.identity, { image, answer_workers: 4, seed_image: seed, reader_mode: "single", decision_provider: "configured", scoring_set: "smoke-10", smoke: true, heading_policy: policy });
    report.server_settings.recall_reranking = true;
    report.headings = headings;
    report.scores.length = report.completed_answers = report.expected_answers = 10;
    report.comparison_matrix.length = 1;
    for (const score of report.scores) {
      score.recall_at_10 = 1;
      score.membership = { version: 1, gold_count: 1, ordinal_sha256: "a".repeat(64), candidate_union: [1], returned_top10: [1] };
    }
    bindInitial(report);
    const folder = path.join(directory, "evaluation-reports", "evaluation-smoke-" + row.id + "-off");
    fs.mkdirSync(folder, { recursive: true });
    fs.writeFileSync(path.join(folder, "cleanup.json"), JSON.stringify({ run_id: report.identity.run_id, complete: true, scores_sha256: sha256(JSON.stringify(report)) }));
    fs.writeFileSync(path.join(folder, "scores.json"), JSON.stringify(report));
    return report;
  });
  const env = { ...hostedTest, ...successfulJobs, RUNNER_TEMP: directory, EVAL_MODE: "live", EVAL_SCORING_SET: "smoke-10", EVAL_READER_MODE: "single",
    EVAL_MULTI_HOP: "true", EVAL_DECISION_PROVIDER: "configured", EVAL_IMAGE: image, EVAL_SOURCE_REVISION: revision, EVAL_IMAGE_REVISION: revision,
    EVAL_REQUESTED_IMAGE: "test-42", EVAL_HEADING_POLICY: policy, EVAL_PINNED_SEEDS: JSON.stringify(opts.pins),
    EVAL_SEED_VERSION: "20261225T031020000Z-v2.9.8", GITHUB_STEP_SUMMARY: path.join(directory, "summary"), GITHUB_OUTPUT: path.join(directory, "output") };
  for (const delta of [{ EVAL_MODE: "fixtures" }, { EVAL_MULTI_HOP: "false" }, { EVAL_DECISION_PROVIDER: "default" }, { EVAL_HEADING_POLICY: "" }]) {
    await assert.rejects(main("matrix", { ...env, ...delta }), /Smoke requires|Select configured/);
  }
  await main("matrix", env);
  await main("aggregate", env);
  assert.doesNotMatch(fs.readFileSync(env.GITHUB_OUTPUT, "utf8"), /complete_report=/);
  const aggregateReport = JSON.parse(fs.readFileSync(path.join(directory, "evaluation-reports/aggregate/comparison.json")));
  assert.equal(aggregateReport.completed_answers, 50);
  assert.equal(aggregateReport.full_public_campaign, false);
  const run = { id: 42, head_sha: revision, actor: { login: "owner" }, head_repository: { full_name: repository },
    event: "workflow_dispatch", run_attempt: 1, path: ".github/workflows/run-evaluation.yml", status: "completed", conclusion: "success" };
  const build = { checkout_revision: revision, source_revision: revision, dispatcher: "owner", version: env.EVAL_SEED_VERSION, image, pr: 42,
    datasets: registry.datasets.map(d => d.id), staged: opts.pins };
  checkSmokeReport(aggregateReport, run, build);
  const topicBuild = { ...structuredClone(build), topics: true, version: "20261230T031020000Z-v2.9.9" };
  const topicReports = structuredClone(reports);
  for (const row of topicReports) {
    const id = row.identity.dataset;
    Object.assign(row.identity, { condition: "enabled", decision_provider: "absent", run_id: `${run.id}-${id}-enabled` });
    row.server_settings = { decision_route: "absent", decision_configured: false, recall_reranking: false, multi_hop: true };
    row.prepared_topics = topicBuild.staged[id].topics = { version: 1, eligible: 100, assigned: 99, uncategorized: 1,
      digest: "a".repeat(64), notice_sha256: "c".repeat(64), policy_sha256: "d".repeat(64) };
    for (const score of row.scores) score.condition = "enabled";
    for (const axis of row.comparison_matrix) axis.condition = "enabled";
    bindInitial(row);
  }
  const prepared = aggregate(registry, topicReports, { ...opts, condition: "enabled", decision_provider: "absent", pins: topicBuild.staged });
  Object.assign(prepared, { scoring_method: "shared", full_public_campaign: false, image_revision: revision,
    requested_image: "test-42", seed_version: topicBuild.version });
  assert.equal(prepared.complete, true);
  checkSmokeReport(prepared, run, topicBuild);
  assert.throws(() => checkSmokeReport(prepared, run, build));
  assert.throws(() => checkSmokeReport(aggregateReport, run, topicBuild));
  for (const mutate of [
    row => { row.identity.decision_provider = "configured"; },
    row => { row.identity.run_id = `${run.id}-${row.dataset}-off`; },
    row => { row.identity.multi_hop = false; },
    row => { row.identity.smoke = false; },
    row => { row.identity.reader_mode = "single+multiple"; },
    row => { delete row.server_settings.multi_hop; },
    row => { row.prepared_topics.digest = "b".repeat(64); },
  ]) {
    const drift = structuredClone(prepared);
    mutate(drift.datasets[0]);
    assert.throws(() => checkSmokeReport(drift, run, topicBuild), /differs from staged/);
  }
  const mixed = structuredClone(aggregateReport);
  mixed.datasets[0].identity.scoring_set = "quick-100";
  assert.throws(() => checkSmokeReport(mixed, run, build), /differs from staged/);
  for (const change of [{ smoke: false }, { scoring_set: "quick-100" }, { scoring_set: "full" }, { image: pinnedImage }, { requested_image: "test-99" }, { seed_version: "latest" },
    { answer_workers: 5 }, { full_public_campaign: true }, { completed_answers: 49 }]) assert.throws(() => checkSmokeReport({ ...aggregateReport, ...change }, run, build));
  assert.throws(() => checkSmokeReport(aggregateReport, { ...run, run_attempt: 2 }, build));
  assert.throws(() => checkSmokeReport(aggregateReport, run, { ...build, staged: {} }));
  for (const mutate of [r => r.initial_recall.outcomes[2].ordinal++, r => r.scores.pop(), r => r.scores.push(r.scores[1]),
    r => r.owned_cleanup = false, r => delete r.headings, r => r.headings.digest = "a".repeat(64),
    r => r.identity.smoke = false, r => r.server_usage = { heading_embedding: { attempts: 1 } }]) {
    const copy = structuredClone(reports);
    mutate(copy[0]);
    assert.equal(aggregate(registry, copy, opts).complete, false);
  }
  assert.equal(aggregate(registry, reports, { ...opts, scoring_set: "full" }).expected_answers, 5000);
  delete opts.pins.hotpotqa.headings;
  assert.equal(aggregate(registry, reports, opts).complete, false);
});

test("each Topic selection produces one job with the same roster", async t => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "topic-matrix-"));
  t.after(() => fs.rmSync(root, { recursive: true }));
  const env = { ...hostedTest, EVAL_MODE: "live", EVAL_HEADING_POLICY: "remember.heading.v1", EVAL_SCORING_SET: "quick-100",
    EVAL_DATASET_SELECTION: '{"hotpotqa":true}', GITHUB_OUTPUT: path.join(root, "out"), RUNNER_TEMP: root };
  for (const flag of ["false", "true"]) await main("matrix", { ...env, EVAL_TOPICS_ENABLED: flag });
  const matrices = fs.readFileSync(env.GITHUB_OUTPUT, "utf8").split("\n").filter(s => s.startsWith("matrix=")).map(s => JSON.parse(s.slice(7)));
  assert.equal(matrices[0].include.length, 1);
  assert.deepEqual(matrices[0], matrices[1]);
  assert.throws(() => location({ ...env, EVAL_TOPIC_ARM: "probes", EVAL_DATASET: "hotpotqa" }, true));
  await assert.rejects(main("matrix", { ...env, EVAL_TOPICS_ENABLED: "true", EVAL_HEADING_POLICY: "" }));
});

test("Topic pairing requires matching complete inputs while allowing changed retrieval", () => {
  const dataset = registry.datasets[0], hash = "c".repeat(64);
  const headings = { policy: "remember.heading.v1", digest: hash, vectors: 2, titles: 2, generated: 0, skipped: 0,
    embedding_contract_sha256: hash, search_generation_sha256: hash };
  const plan = { ...campaign, headingPolicy: headings.policy, scoring_set: "quick-100", answerWorkers: 4, reader_mode: "single", decision_provider: "configured",
    live: true, pins: { [dataset.id]: { image: seedPin, headings, mapping: hash, canonical: hash, search: hash } } };
  const reports = ["off", "enabled", "probes"].map(condition => {
    const report = quickReport(dataset, false);
    const enabled = condition !== "off";
    const id = condition === "probes" ? "topic_probes" : dataset.id;
    Object.assign(report.identity, { model: "dense-mem-testing", condition, dataset: id, run_id: "42-" + id + "-" + condition,
      answer_workers: 4, decision_provider: "configured" });
    report.identity.heading_policy = headings.policy;
    if (condition !== "probes") report.headings = headings;
    report.server_settings.recall_reranking = true;
    report.scores_sha256 = hash;
    report.topic_baseline = { version: 1, decisions: { recall_reranking: true }, search_sha256: hash, mapping_sha256: hash, decision_revision_sha256: hash,
      policy_sha256: hash, maintenance_concurrency: 4, derived_sha256: hash, phases: { catch_up: { settled: enabled } },
      state: { enabled, paused: true, counts: { eligible: 2, organized: enabled ? 1 : 0, uncategorized: 1, failed: 0, pending: 0, ambiguous: 0 },
        coverage_complete: enabled, discovery_complete: enabled, active: 0, work: {}, usage: { attempts: 0, unreconciled_attempts: 0 },
        communities: { pending: 0, failed: 0 }, equivalence: { pending: 0, failed: 0 } } };
    if (condition === "probes") {
      delete report.identity.seed_image;
      const { phases } = report.topic_baseline;
      for (const key of ["idle", "repair", "unrelated"]) phases[key] = { settled: true };
      for (const key of ["new", "replay", "same_text", "semantic", "private"]) {
        phases[key] = { wall_ms: 20, stages: { remember: { requests: 1 }, foreground_assignment: { requests: 0 } } };
      }
      const searches = {};
      for (const phase of ["off", "enabled", "immediate", "repaired"]) {
        for (const kind of ["ordinary", "alias", "direct", "paraphrases"]) {
          searches[phase + "_" + kind] = { available: true, hits: 2, alias_route: kind === "alias",
            member_visible: phase !== "immediate", repeated_slots: kind === "paraphrases" ? 1 : null };
        }
      }
      searches.off_direct = { available: false };
      report.topic_baseline.probes = { idle_verified: true, repair_verified: true, unrelated_verified: true, semantic_reuse_verified: true,
        searches, stale_upper_ms: 30, last_stale_ms: 17, paused_ms: 10, remember: { count: 7, p50_ms: 5, p95_ms: 12 },
        recall: { count: 17, p50_ms: 2, p95_ms: 4 } };
    }
    report.comparison_matrix[0].condition = condition;
    for (const s of report.scores) Object.assign(s, { condition, f1: 0.5,
      membership: { version: 1, gold_count: 10, ordinal_sha256: hash, candidate_union: [1023], returned_top10: [enabled ? 1023 : 127] },
      recall_at_10: enabled ? 1 : 0.7, all_support_retrieved: enabled });
    for (const row of report.initial_recall.outcomes) row.sources = { recall_at_5: 0.6, recall_at_10: enabled ? 1 : 0.7, all_support_at_10: enabled };
    return bindInitial(report);
  });
  const compare = list => topicComparison({ datasets: [dataset] }, list, plan);
  assert.throws(() => topicComparison({ datasets: [dataset] }, reports, { ...plan, headingPolicy: "" }), /headings/);
  const result = compare(reports);
  assert.equal(result.complete, true);
  assert.equal(result.datasets[0].paired.recall_at_10.wins, 100);
  assert.equal(result.datasets[0].paired.f1.ties, 100);
  assert.match(topicSummary(result), /100 \/ 0 \/ 0/);
  for (const mutate of [
    r => { delete r[2].topic_baseline.probes.searches.immediate_ordinary; },
    r => { delete r[2].topic_baseline.probes.searches.enabled_paraphrases.repeated_slots; },
    r => { delete r[2].topic_baseline.probes.stale_upper_ms; },
    r => { delete r[2].topic_baseline.phases.semantic; },
    r => { r[2].topic_baseline.phases.replay.stages.foreground_assignment.requests = 1; },
    r => { r[2].topic_baseline.probes.remember.p95_ms = null; },
    r => { r[2].identity.model = "different"; }, r => { delete r[2].identity.heading_policy; },
    r => { r[2].server_settings.multi_hop = false; }, r => { r[2].capture_failure = {}; },
    r => { r[2].topic_baseline.decision_revision_sha256 = "d".repeat(64); },
    r => { delete r[0].headings; }, r => { delete r[1].identity.heading_policy; },
    r => { r[1].server_usage = { heading_embedding: { attempts: 1 } }; }, r => r.pop(), r => r.push(r[0]), r => r[1].initial_recall.outcomes.reverse(),
    r => { r[1].topic_baseline.state.counts.failed = 1; }, r => { r[0].owned_cleanup = false; },
    r => { r[1].topic_baseline.mapping_sha256 = "a".repeat(64); }, r => { r[1].topic_baseline.raw = "private-canary"; },
    r => { r[1].identity.seed_image = "wrong"; }, r => { r[1].topic_baseline.state.paused = false; }]) {
    const list = structuredClone(reports);
    mutate(list);
    const invalid = compare(list);
    assert.equal(invalid.complete, false);
    assert.doesNotMatch(JSON.stringify(invalid), /private-canary/);
  }
});
