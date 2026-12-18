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
import { main } from "./workflow.mjs";

const repository = "markhuangai/dense-mem";
const head = "b".repeat(40);
const base = "c".repeat(40);
const image = `ghcr.io/${repository}-preview:test-42@sha256:${"a".repeat(64)}`;
const pull = { number: 42, state: "open", draft: false, user: { login: "owner" },
  base: { ref: "main", sha: base, repo: { full_name: repository } },
  head: { ref: "feature", sha: head, repo: { full_name: repository } } };

test("split requires the trusted publisher's successful full E2E for this preview, including a same-image validation retry", async t => {
  const context = { repo: { owner: "markhuangai", repo: "dense-mem" }, eventName: "workflow_dispatch",
    ref: "refs/heads/feature", sha: head, runAttempt: 1, actor: "owner", serverUrl: "https://github.com" };
  const target = `https://github.com/${repository}/actions/runs/100`;
  const bot = { login: "github-actions[bot]" };
  const receipt = { version: 1, pr_number: 42, source_sha: head, trusted_revision: base, image, run_id: "100", run_attempt: "1" };
  const preview = { id: 2, context: "PR test image policy", state: "success", creator: bot, target_url: target,
    description: "Published test-42 (run 100, attempt 1)." };
  const e2e = { id: 3, context: "Production image E2E", state: "success", creator: bot, target_url: target };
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
  const manual = await readWorkflow("run-evaluation.yml");
  const request = manual.jobs.authorize.steps.find(step => step.id === "request");
  const execute = new (Object.getPrototypeOf(async () => {}).constructor)("github", "context", "core", "require", "process", request.with.script);
  const run = async ({ statuses = [preview, e2e], validation = published, jobs = [publisher, authorize, aggregate, reporter],
    trial = "split", pageTotal = rows => rows.length } = {}) => {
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
    await execute(github, context, { setOutput: (key, value) => { outputs[key] = value; } }, file => {
      assert.equal(file, "./.github/scripts/evaluation-dispatch.cjs");
      return dispatch;
    }, { env: { TRIGGERING_ACTOR: "owner", INPUT_MODE: "live", INPUT_IMAGE: "test-42", INPUT_RECALL_TRIAL: trial } });
    return outputs;
  };
  const accepted = await run();
  assert.deepEqual(accepted, { pr_number: "42", benchmark_base: base, source_revision: head, image });
  const retry = { ...published, run_attempt: 2 };
  const retried = [publisher, authorize, { ...aggregate, run_attempt: 2 }, { ...reporter, run_attempt: 2 }];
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
    await assert.rejects(run({ pageTotal: () => 5 }), /Incomplete/);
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

  await t.test("hop uses exactly the same trusted publisher and full E2E, never a fixture route", async () => {
    const ci = { ...e2e, id: 4, context: "Repository CI" };
    const full = {statuses:[preview,e2e,ci], jobs:[publisher,authorize,aggregate,reporter,success(prefix+"CI / Aggregate repository CI")]};
    const hop = await run({ trial: "hop", ...full });
    assert.equal(hop.image, (await run({trial:"split"})).image);
    assert.equal(hop.hop_gate, [preview.id,e2e.id,ci.id].join(":"));
    await assert.rejects(run({trial:"hop"}), /Repository CI/);
    await assert.rejects(run({ trial: "hop", statuses: [preview] }), /full production-image E2E/);
    await assert.rejects(run({ trial: "hop", jobs: [publisher, authorize, reporter] }), /full production-image E2E/);
  });

  await t.test("standalone inspection preserves the trusted split pin through the matrix", async t => {
    const step = runStep(manual.jobs.authorize, "docker pull");
    assert.equal(request.env.INPUT_RECALL_TRIAL, "${{ inputs.recall_trial }}");
    assert.deepEqual(step.env, {
      INPUT_RECALL_TRIAL: "${{ inputs.recall_trial }}",
      PR_NUMBER: "${{ steps.request.outputs.pr_number }}",
      REQUESTED_IMAGE: "${{ steps.request.outputs.image }}",
    });
    assert.equal(manual.jobs.authorize.outputs.image, "${{ steps.image.outputs.image }}");
    assert.equal(manual.jobs.evaluation.with.image, "${{ needs.authorize.outputs.image }}");
    assert.equal(manual.jobs.evaluation.with.recall_trial, "${{ inputs.recall_trial }}");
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
    const resolve = (pin, { trial = "split", metadata = inspected } = {}) => {
      writeFileSync(join(dir, "evaluation-image.json"), JSON.stringify([metadata]));
      writeFileSync(env.GITHUB_OUTPUT, "");
      const result = spawnSync(process.execPath, ["--input-type=module"], {
        input: policy, encoding: "utf8", cwd: new URL("../../../", import.meta.url),
        env: { ...env, INPUT_RECALL_TRIAL: trial, PR_NUMBER: pin.pr_number, REQUESTED_IMAGE: pin.image },
      });
      assert.ifError(result.error);
      return { ...result, output: readFileSync(env.GITHUB_OUTPUT, "utf8") };
    };
    const split = resolve(accepted);
    assert.equal(split.status, 0, split.stderr);
    assert.equal(split.output, `image=${image}\n`);
    const shared = resolve(await run({ trial: "", statuses: [preview] }), { trial: "" });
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
      EVAL_MODE: "live", EVAL_PHASE: "answers", EVAL_RECALL_TRIAL: "split", EVAL_ANSWER_WORKERS: "6",
      EVAL_SOURCE_REPOSITORY: repository, EVAL_PR_NUMBER: accepted.pr_number, EVAL_BASE_REVISION: accepted.benchmark_base,
      EVAL_SOURCE_REVISION: accepted.source_revision, EVAL_SEED_VERSION: "20261217T022244000Z-v2.9.6",
      EVAL_IMAGE: split.output.trim().slice("image=".length) });
    const matrix = /^matrix=(.*)$/m.exec(readFileSync(env.GITHUB_OUTPUT, "utf8"))?.[1];
    assert.deepEqual(JSON.parse(matrix).include, splitManifest(datasets).cells);
  });
});

test("split cell authorization precedes credential handoff and rejects a changed PR before scoring", async t => {
  const job = (await readWorkflow("evaluation.yml")).jobs.datasets;
  const gate = runStep(job, "workflow.mjs authorize-split");
  const score = runStep(job, "workflow.mjs run");
  assert.equal(gate.if, "inputs.recall_trial == 'split' || inputs.recall_trial == 'hop'");
  assert.equal(job.steps.indexOf(gate) + 1, job.steps.indexOf(score));
  for (const suffix of ["API_KEY", "EMBED_API_KEY", "TEAM_API_KEY", "DATABASE_PASSWORD", "VERIFIER_URL", "EMBED_URL"]) {
    const key = "DENSE_MEM_EVAL_" + suffix;
    assert.equal(job.env[key], undefined);
    assert.deepEqual(job.steps.filter(step => step.env?.[key]), [score]);
  }

  const { datasets } = JSON.parse(readFileSync(new URL("../datasets.json", import.meta.url)));
  const wire = JSON.stringify(splitManifest(datasets));
  const pins = Object.fromEntries(datasets.map(({ id }) => [id, { image: `${seedRepository}@sha256:${"d".repeat(64)}`,
    canonical_sha256: "1".repeat(64), mapping_sha256: "2".repeat(64) }]));
  const env = { GITHUB_ACTIONS: "true", RUNNER_ENVIRONMENT: "github-hosted", GITHUB_RUN_ID: "43", GITHUB_RUN_ATTEMPT: "1",
    GITHUB_ACTOR: "owner", GITHUB_TOKEN: "synthetic", GITHUB_REPOSITORY: repository, GITHUB_EVENT_NAME: "workflow_dispatch",
    GITHUB_REF: "refs/heads/feature", GITHUB_SHA: head, GITHUB_WORKFLOW_SHA: head,
    GITHUB_WORKFLOW_REF: `${repository}/.github/workflows/run-evaluation.yml@refs/heads/feature`,
    EVAL_MODE: "live", EVAL_PHASE: "answers", EVAL_RECALL_TRIAL: "split", EVAL_SOURCE_REPOSITORY: repository,
    EVAL_PR_NUMBER: "42", EVAL_IMAGE: image, EVAL_SOURCE_REVISION: head, EVAL_BASE_REVISION: base,
    EVAL_SEED_VERSION: "20261217T022244000Z-v2.9.6", EVAL_ANSWER_WORKERS: "6", EVAL_DATASET: "hotpotqa", EVAL_READER_POLICY: "single",
    EVAL_TRIAL_MANIFEST: wire, EVAL_MANIFEST_SHA256: sha256(wire), EVAL_PINNED_SEEDS: JSON.stringify(pins), EVAL_SEED_IMAGE: pins.hotpotqa.image };
  let current = pull;
  t.mock.method(globalThis, "fetch", async url => {
    if (url.endsWith("/pulls/42")) return Response.json(current);
    const isMain = url.endsWith("/main");
    return Response.json({ ref: isMain ? "refs/heads/main" : env.GITHUB_REF, object: { sha: isMain ? base : head } });
  });
  await main("authorize-split", env);
  current = { ...pull, state: "closed" };
  await assert.rejects(main("authorize-split", env), /no longer authorized/);
  await assert.rejects(main("authorize-split", { ...env, GITHUB_RUN_ATTEMPT: "2" }), /fresh/);
});
