import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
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

test("split requires the trusted publisher's successful full E2E for this preview, including a same-image validation retry", async () => {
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
  const run = ({ statuses = [preview, e2e], validation = published, jobs = [publisher, authorize, aggregate, reporter] } = {}) =>
    dispatch.authorizeDispatch({ context, triggeringActor: "owner", mode: "live", prNumber: 42, recallTrial: "split",
      github: { paginate: (method, args) => method(args), rest: {
        pulls: { get: () => ({ data: pull }) },
        issues: { listComments: () => [{ user: bot, body: imagePolicy.formatPreviewReceipt(receipt, target) }] },
        repos: { getCollaboratorPermissionLevel: () => ({ data: { permission: "admin" } }),
          listCommitStatusesForRef: ({ ref }) => { assert.equal(ref, head); return statuses; } },
        actions: { getWorkflowRunAttempt: () => ({ data: published }), getWorkflowRun: () => ({ data: validation }),
          listJobsForWorkflowRunAttempt: ({ attempt_number }) => jobs.filter(job => job.run_attempt === attempt_number) },
      } } });
  assert.equal((await run()).image, image);
  const retry = { ...published, run_attempt: 2 };
  const retried = [publisher, authorize, { ...aggregate, run_attempt: 2 }, { ...reporter, run_attempt: 2 }];
  assert.equal((await run({ validation: retry, jobs: retried })).image, image);
  for (const change of [
    { statuses: [preview] },
    ...[{ state: "pending" }, { state: "failure" }, { creator: null }, { target_url: target + "1" }]
      .map(update => ({ statuses: [preview, e2e, { ...e2e, id: 4, ...update }] })),
    { validation: { ...published, head_sha: base } }, { validation: { ...published, conclusion: "failure" } },
    { jobs: [publisher, authorize, reporter] }, { jobs: [publisher, authorize, { ...aggregate, steps: [] }, reporter] },
    { jobs: [publisher, authorize, { ...aggregate, conclusion: "skipped" }, reporter] },
    { validation: retry, jobs: [...retried, { ...publisher, run_attempt: 2 }] },
  ]) await assert.rejects(run(change), /full production-image E2E|publish job/);
});

test("split cell authorization precedes credential handoff and rejects a changed PR before scoring", async t => {
  const job = (await readWorkflow("evaluation.yml")).jobs.datasets;
  const gate = runStep(job, "workflow.mjs authorize-split");
  const score = runStep(job, "workflow.mjs run");
  assert.equal(gate.if, "inputs.recall_trial == 'split'");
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
    GITHUB_WORKFLOW_REF: `${repository}/.github/workflows/production-image-e2e.yml@refs/heads/feature`,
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
