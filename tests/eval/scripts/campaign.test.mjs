import assert from "node:assert/strict";
import fs from "node:fs";
import { createRequire } from "node:module";
import { spawnSync } from "node:child_process";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { readWorkflow, runStep } from "../../uat/workflow_helpers.mjs";
import { workflowEvents } from "../../../.github/scripts/workflow-events.cjs";
import imagePolicy from "../../../.github/scripts/image-release-policy.cjs";
import { aggregate, aggregateRetrieval, campaignPacks, campaignPrompts, campaignStages, retrievalPasses, sha256, verifyCampaignImage } from "../../../.github/scripts/evaluation-policy.mjs";
import { campaignSeed, checkPins, liveRegistry, stagePlan, campaignSettings, campaignCleanup, campaignIdentity } from "./campaign.mjs";
import { aggregateCampaignStage, compareReaders, finishCampaign } from "./campaign-report.mjs";
import { location, main, recordCleanup } from "./workflow.mjs";

const repository = "markhuangai/dense-mem";
const source = "b".repeat(40), base = "c".repeat(40), digest = "sha256:" + "a".repeat(64);
const image = "ghcr.io/" + repository + "-preview:test-42@" + digest;
const version = "20261215T154439000Z-v2.9.6";
const pins = Object.fromEntries(liveRegistry.data.datasets.map(({ id, corpus }) => [id, campaignSeed(
  "ghcr.io/" + repository + "-eval-postgres@sha256:" + sha256(id), {
    dataset: id, registry_sha256: liveRegistry.hash, corpus_rows: corpus.rows, search_sha256: sha256("search"),
    canonical_sha256: sha256("canonical"), mapping_sha256: sha256("mapping"), dump_sha256: sha256("dump"),
  }, version)]));
const common = { GITHUB_REPOSITORY: repository, GITHUB_EVENT_NAME: "workflow_dispatch", GITHUB_ACTIONS: "true",
  GITHUB_RUN_ID: "1234", GITHUB_RUN_ATTEMPT: "1", GITHUB_ACTOR: "owner", GITHUB_REF: "refs/heads/feature",
  GITHUB_WORKFLOW_REF: repository + "/.github/workflows/production-image-e2e.yml@refs/heads/feature",
  RUNNER_ENVIRONMENT: "github-hosted", GITHUB_SHA: source, GITHUB_WORKFLOW_SHA: source,
  EVAL_SOURCE_REPOSITORY: repository, EVAL_SOURCE_REVISION: source, EVAL_IMAGE: image, EVAL_PR_NUMBER: "42",
  EVAL_ANSWER_WORKERS: "6", EVAL_SEED_VERSION: version, EVAL_CAMPAIGN_PINS: JSON.stringify(pins),
  EVAL_MODEL_DEADLINE_EPOCH: "1800000000", EVAL_DATASET_RESULT: "success", EVAL_DOWNLOAD_OUTCOME: "success" };
const context = { repo: { owner: "markhuangai", repo: "dense-mem" }, actor: "owner", serverUrl: "https://github.com",
  eventName: "workflow_dispatch", ref: common.GITHUB_REF, sha: source, runId: 1234, runAttempt: 1 };
const preview = { version: 1, pr_number: 42, source_sha: source, image, run_id: "100", run_attempt: "1", trusted_revision: base };

function workspace(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "end-campaign-"));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return { ...common, RUNNER_TEMP: dir, GITHUB_OUTPUT: path.join(dir, "output"), GITHUB_STEP_SUMMARY: path.join(dir, "summary") };
}

function stageEnv(env, stage) {
  const plan = stagePlan(stage);
  return { ...env, EVAL_CAMPAIGN_STAGE: stage, EVAL_PHASE: plan.phase, EVAL_MODE: plan.mode,
    EVAL_PINNED_SEEDS: env.EVAL_CAMPAIGN_PINS,
    EVAL_DATASET_SELECTION: JSON.stringify(Object.fromEntries(plan.datasets.map(d => [d.id, true]))) };
}

test("end campaign orders exactly four stage receipts and isolates routes, artifacts and secrets", async () => {
  const parent = await readWorkflow("production-image-e2e.yml");
  const child = await readWorkflow("evaluation.yml");
  assert.equal(parent.on.workflow_dispatch.inputs.end_campaign.default, false);
  const { jobs } = parent;
  assert.deepEqual(Object.keys(jobs).filter(key => jobs[key].with?.campaign_stage), campaignStages);
  assert.match(jobs.evaluation.if, /!inputs.end_campaign/);
  assert.match(jobs["evaluation-comment"].if, /!inputs.end_campaign/);
  assert.match(jobs.campaign_summary.if, /always\(\).*needs.authorize.result == 'success'/);
  assert.deepEqual(jobs.campaign_summary.needs, ["authorize", "campaign_pins", ...campaignStages]);
  assert.equal(jobs.campaign_pins.steps[0].with.ref, "${{ needs.authorize.outputs.source_revision }}");
  assert.equal(jobs.campaign_pins.env.EVAL_CAMPAIGN_PREVIEW, "${{ needs.authorize.outputs.preview }}");
  assert.match(runStep(child.jobs.registry, "pin-seeds").if, /inputs.campaign_stage == ''/);
  assert.match(child.jobs.registry.outputs.seed_images, /inputs.campaign_pins \|\| steps.seeds.outputs.images/);
  let previous;
  for (const stage of campaignStages) {
    const job = jobs[stage], planned = stagePlan(stage);
    assert.equal(job.uses, "./.github/workflows/evaluation.yml");
    assert.equal(job.with.source_revision, "${{ needs.authorize.outputs.source_revision }}");
    assert.equal(job.with.image, "${{ needs.authorize.outputs.image }}");
    assert.match(job.with.pr_number, /inputs.pr_number/);
    assert.equal(job.with.campaign_stage, stage);
    assert.equal(job.with.mode, planned.mode);
    assert.equal(job.with.evaluation_phase, planned.phase);
    assert.equal(job.with.answer_workers, "6");
    assert.equal(job.with.campaign_pins, "${{ needs.campaign_pins.outputs.pins }}");
    assert.deepEqual(job.needs, ["authorize", "campaign_pins", ...(previous ? [previous] : [])]);
    assert.doesNotMatch(job.if, /always|failure|cancelled/);
    if (previous) {
      assert.ok(job.if.includes("needs." + previous + ".outputs.completed_stage == '" + previous + "'"));
      assert.ok(job.if.includes("needs." + previous + ".outputs.comparison_artifact_id != ''"));
    }
    if (stage === "fixtures") assert.equal(job.secrets, undefined);
    else {
      assert.equal(job.with.context_window_tokens, "500000");
      assert.equal(job.with.model, "dense-mem-testing");
      assert.ok(job.secrets["eval-embedding-api-key"]);
      assert.equal(Boolean(job.secrets["eval-api-key"]), stage !== "retrieval");
      assert.equal(Boolean(job.secrets["eval-verifier-url"]), stage !== "retrieval");
    }
    campaignSettings({ ...stageEnv(common, stage), EVAL_DATASET_SELECTION: job.with.dataset_selection }, "matrix");
    previous = stage;
  }
  const { datasets, aggregate } = child.jobs;
  assert.match(datasets.steps.at(-1).with.name, /evaluation-\{0\}-dataset-\{1\}-off/);
  const download = aggregate.steps.find(step => step.id === "download");
  const fixtureName = "evaluation-fixtures-dataset-hotpotqa-off";
  assert.equal(download.with.name, "${{ inputs.campaign_stage == 'fixtures' && '" + fixtureName + "' || '' }}");
  assert.equal(download.with.path, "${{ runner.temp }}/evaluation-reports${{ inputs.campaign_stage == 'fixtures' && '/" + fixtureName + "' || '' }}");
  assert.match(download.with.pattern, /inputs.campaign_stage != 'fixtures'.*evaluation-\{0\}-dataset-\*-off/);
  assert.equal(aggregate.steps.find(step => step.id === "aggregate").env.EVAL_DOWNLOAD_OUTCOME, "${{ steps.download.outcome }}");
  const summary = jobs.campaign_summary.steps;
  assert.equal(summary.find(step => step.id === "download").uses, "actions/download-artifact@v8");
  assert.equal(summary.find(step => step.env?.EVAL_CAMPAIGN_JOBS).env.EVAL_DOWNLOAD_OUTCOME, "${{ steps.download.outcome }}");
  assert.match(aggregate.steps.at(-1).with.name, /evaluation-\{0\}-comparison/);
  assert.equal(aggregate.steps.at(-1).with["retention-days"], 2);
  assert.equal(runStep(datasets, "workflow_docker.test.mjs").env.EVAL_CAMPAIGN_STAGE, "");
  assert.equal(runStep(datasets, "TestScoreCheckpoint").env.EVAL_CAMPAIGN_PINS, "");
  assert.equal(runStep(datasets, "TestScoreCheckpoint").env.EVAL_PR_NUMBER, undefined);
  assert.equal(child.jobs.datasets["timeout-minutes"], 360);
  assert.equal(child.jobs.datasets.strategy["fail-fast"], false);
  assert.equal(jobs.campaign_summary.steps.at(-1).with.name, "evaluation-end-campaign");
  assert.ok(jobs.report.needs.includes("campaign_summary"));
  assert.equal(jobs.report.steps[0].env.CAMPAIGN_RESULT, "${{ needs.campaign_summary.result }}");
  assert.equal((await readWorkflow("run-evaluation.yml")).on.workflow_dispatch.inputs.end_campaign, undefined);
});

test("end campaign executes the trusted own-PR gate with both admins and rejects caller or receipt drift", async t => {
  const dir = workspace(t).RUNNER_TEMP;
  fs.symlinkSync(fileURLToPath(new URL("../../../", import.meta.url)), path.join(dir, ".ci-policy"), "dir");
  const workflow = await readWorkflow("production-image-e2e.yml");
  const script = workflow.jobs.authorize.steps.find(step => step.id === "resolve").with.script;
  const execute = new (Object.getPrototypeOf(async () => {}).constructor)("github", "context", "core", "require", "process", script);
  const target = "https://github.com/" + repository + "/actions/runs/100";
  const pull = { number: 42, state: "open", user: { login: "owner" }, base: { ref: "main", sha: base },
    head: { ref: "feature", sha: source, repo: { full_name: repository } } };
  const publisher = { id: 100, run_attempt: 1, event: "pull_request_target", path: ".github/workflows/pr-test-image.yml",
    display_title: "PR test image: PR #42", conclusion: "success", head_sha: source };
  const statuses = ["PR test image policy", "Production image E2E", "Repository CI"].map((context, id) => ({
    context, id, state: "success", creator: { login: "github-actions[bot]" }, target_url: target, description: "Published test-42 (run 100, attempt 1)." }));
  const comments = [{ user: { login: "github-actions[bot]" }, body: imagePolicy.formatPreviewReceipt(preview, target) }];
  const permissions = { owner: "admin", dispatcher: "admin" };
  const github = { paginate: method => method(), rest: {
    repos: { getCollaboratorPermissionLevel: ({ username }) => ({ data: { permission: permissions[username] } }), listCommitStatusesForRef: () => statuses },
    pulls: { get: () => ({ data: pull }) }, issues: { listComments: () => comments },
    actions: { getWorkflowRun: () => ({ data: publisher }), getWorkflowRunAttempt: () => ({ data: publisher }),
      listJobsForWorkflowRunAttempt: () => [{ name: "Publish trusted preview", status: "completed", conclusion: "success", run_attempt: 1 }] },
  } };
  const inputs = { end_campaign: "true", pr_number: "42", evaluation: "live", evaluation_phase: "answers", answer_workers: "6",
    seed_version: version, ...Object.fromEntries(campaignPacks.map(id => ["run_" + id, "true"])) };
  const env = { ...common, GITHUB_WORKSPACE: dir, INPUT_END_CAMPAIGN: "true", INPUT_PR_NUMBER: "42", INPUT_EVALUATION: "live",
    TRIGGERING_ACTOR: "dispatcher", INPUT_PHASE: "answers" };
  const events = [], outputs = {};
  const log = line => events.push(JSON.parse(line));
  const run = () => execute(github, { ...context, payload: { inputs } }, { info: log, error: log, setOutput: (k,v) => outputs[k] = v },
    createRequire(path.join(dir, "entry.cjs")), { env });
  await run();
  assert.equal(outputs.image, image);
  assert.deepEqual(JSON.parse(outputs.preview), preview);
  const admission = events.find(e => e.event === "evaluation_campaign_authorized");
  assert.equal(admission.authorization_policy, "manual_validated_pr_campaign");
  assert.equal(admission.actor_permission, "admin");
  assert.equal(admission.triggering_permission, "admin");
  for (const [object, key, value] of [[permissions,"owner","read"], [permissions,"dispatcher","write"], [env,"GITHUB_WORKFLOW_REF","wrong"],
    [env,"GITHUB_RUN_ATTEMPT","2"], [env,"GITHUB_REPOSITORY","elsewhere/project"], [env,"GITHUB_WORKFLOW_SHA",base],
    [env,"GITHUB_REF","refs/heads/main"], [env,"INPUT_REVISION",source], [env,"INPUT_PHASE","retrieval"], [env,"RUNNER_ENVIRONMENT","self-hosted"],
    [pull,"draft",true], [pull,"state","closed"], [pull.head,"sha",base], [pull.head.repo,"full_name","fork/repo"],
    [pull.user,"login","another"], [pull.base,"sha",source], [publisher,"head_sha",base], [statuses[2],"state","pending"],
    [inputs,"pr_number","43"], [inputs,"run_popqa","false"], [inputs,"seed_version","latest"], [inputs,"answer_workers","4"],
    [inputs,"evaluation_phase","retrieval"], [inputs,"seed_version","provider-canary"]]) {
    const before = object[key];
    object[key] = value;
    await assert.rejects(run(), undefined, key);
    object[key] = before;
    assert.equal(events.at(-1).event, "evaluation_campaign_rejected");
    assert.equal(events.at(-1).level, "ERROR");
    assert.ok(events.at(-1).next_action);
  }
  assert.doesNotMatch(JSON.stringify(events), /provider-canary/);
});

test("end campaign validates image metadata, pinning, worker settings and isolated phase identity", async t => {
  const env = workspace(t);
  const labels = { "org.opencontainers.image.variant": "production", "org.opencontainers.image.source": "https://github.com/" + repository,
    "org.opencontainers.image.revision": source, "org.opencontainers.image.version": "test-42", "io.dense-mem.preview.pr": "42",
    "io.dense-mem.preview.head": source, "io.dense-mem.preview.main": base, "io.dense-mem.preview.run-id": "100", "io.dense-mem.preview.run-attempt": "1" };
  const inspected = { Os: "linux", Architecture: "amd64", RepoDigests: [image.replace(":test-42","")], Config: { Labels: labels } };
  assert.equal(verifyCampaignImage(env, inspected, preview).revision, source);
  for (const key of Object.keys(labels)) {
    assert.throws(() => verifyCampaignImage(env, { ...inspected, Config: { Labels: { ...labels, [key]: "other" } } }, preview));
  }
  assert.throws(() => verifyCampaignImage({ ...env, EVAL_IMAGE: image.replace(digest, "sha256:" + sha256("new")) }, inspected, preview));
  assert.throws(() => verifyCampaignImage(env, { ...inspected, Architecture: "arm64" }, preview));
  await assert.rejects(main("pin-seeds", { ...env, EVAL_MODE: "live", EVAL_CAMPAIGN_STAGE: "", EVAL_CAMPAIGN_PINS: "", EVAL_CAMPAIGN_PREVIEW: "" }), /Missing campaign image/);
  assert.equal(checkPins(pins, version), pins);
  for (const mutate of [p => delete p.popqa, p => p.musique.failure = "missing", p => p.hotpotqa.registry_sha256 = sha256("other"),
    p => p.musique.image = p.popqa.image, p => delete p.nq_rear.mapping_sha256, p => p.popqa.version = "latest"]) {
    const copy = structuredClone(pins);
    mutate(copy);
    assert.throws(() => checkPins(copy, version));
  }
  const answers = { ...stageEnv(env, "answers"), EVAL_DATASET: "hotpotqa", EVAL_SEED_IMAGE: pins.hotpotqa.image,
    DENSE_MEM_EVAL_MODEL: "dense-mem-testing", DENSE_MEM_EVAL_CONTEXT_WINDOW_TOKENS: "500000" };
  assert.deepEqual(campaignSettings(answers, "run"), pins);
  for (const change of [{ EVAL_PHASE: "previous_prompt" }, { EVAL_SEED_IMAGE: pins.popqa.image }, { EVAL_PR_NUMBER: "" },
    { EVAL_ANSWER_WORKERS: "10" }, { EVAL_SOURCE_REVISION: base }, { EVAL_CAMPAIGN_STAGE: "unknown" }, { EVAL_MODE: "fixtures" }]) {
    assert.throws(() => campaignSettings({ ...answers, ...change }, "run"));
  }
  await main("matrix", stageEnv(env, "retrieval"));
  assert.match(fs.readFileSync(env.GITHUB_OUTPUT, "utf8"), /answer_workers=6\nmax_parallel=3/);
  const runID = "1234-hotpotqa-off";
  const state = { runID, campaign: campaignIdentity(answers, runID, pins.hotpotqa.image) };
  assert.equal(campaignCleanup(answers, state, { identity: state.campaign }).complete, true);
  assert.throws(() => campaignCleanup(answers, state, { identity: { ...state.campaign, campaign_stage: "previous_prompt" } }));
});

function weightReceipts(counters) {
  for (const split of ["cal", "confirm"]) {
    const prefix = "weight_v1." + split + ".";
    const n = 500;
    counters[prefix + "questions"] = counters[prefix + "parity"] = n;
    for (const arm of ["default", "b", "l", "removed", "conditional", "zero", "w16", "w8", "w4"]) {
      const key = prefix + arm + ".";
      const wins = arm === "w8" ? 20 : arm === "w4" && split === "confirm" ? 50 : 0;
      counters[key + "d1.count"] = counters[key + "groups"] = counters[key + "size.1"] = counters[key + "n2"] = n;
      counters[key + "wins"] = wins;
      counters[key + "ties"] = n - wins;
      counters[key + "sum_n"] = counters[key + "sum2"] = wins * 1e9;
      for (const name of ["r1", "r5", "r10", "all5", "all10", "text"]) {
        counters[key + "d1." + name] = name === "r1" ? 100 : name === "r5" || name === "all5" ? 250 + wins : 400;
      }
    }
  }
}

function reportFor(stage, dataset, pass = "") {
  const { id, adapter, corpus, questions } = dataset;
  const fixture = stage === "fixtures", count = questions.rows;
  const env = { ...stageEnv(common, stage), EVAL_DATASET: id, EVAL_RETRIEVAL_PASS: pass };
  const identity = { ...campaignIdentity(env, "1234-" + id + "-off" + (pass ? "-" + pass : ""), fixture ? digest : pins[id].image),
    version: 1, condition: "off", model: fixture ? "fixture" : "dense-mem-testing", context_window_tokens: fixture ? 300000 : 500000,
    embedding_model: "text-embedding-3-small", embedding_dimensions: 1536, answer_workers: 6, canonical_sha256: pins[id].canonical_sha256,
    registry_sha256: stagePlan(stage).registryHash, scoring_policy: pass ? "initial-recall-canonical-sources-v1" : "public-rag-em-f1-canonical-sources-v2" };
  const snapshot = { canonical_hash: identity.canonical_sha256, foreign_sources: 0, foreign_work: 0, active_batches: 0,
    active_preparations: 0, unreconciled_attempts: 0, provider_attempts: null, ontology: { enabled: false, paused: true, active_work: 0, counts: { organized: 0 } },
    search: { status: "converged", expected_documents: corpus.rows, current_documents: corpus.rows, drifted_documents: 0,
      contract: { model: identity.embedding_model, dimensions: 1536 } } };
  const report = { identity, complete: true, owned_cleanup: true, capture_complete: true, model_verified_before_cutoff: true,
    native_measurements: [snapshot, snapshot], corpus_rows: corpus.rows, restored_rows: corpus.rows, elapsed_ms: 50,
    timings_ms: { ontology_off_scoring: 10, final_verification: 1, capture_sink_ms: 4, runtime_log_capture: 2 },
    expected_answers: pass ? 0 : 2 * count, completed_answers: pass ? 0 : 2 * count };
  const search = { completed: true, degraded: false, initial_sha256: sha256("packet"), elapsed_ms: 2, recall_at_1: .5,
    recall_at_5: 1, recall_at_10: 1, initial_supporting_text_coverage: .5 };
  const rows = Array.from({ length: count }, (_, i) => ({ ...search, question_id: adapter + ":" + i }));
  if (pass) {
    const counters = { recall_timing: count, recall_embedding_time: count, sql_statements: 1, "stage_v1.questions": count };
    if (pass.startsWith("default-fixed")) {
      counters["partition_v1.questions"] = count;
      if (count === 1000) weightReceipts(counters);
      for (const policy of ["single", "multiple"]) {
        const key = "partition_v1." + policy + ".";
        for (const metric of ["all", "whole"]) counters[key + metric + ".total"] = counters[key + metric + ".unchanged"] = count;
        counters[key + "facts.unavailable"] = count;
      }
    }
    return { ...report, expected_searches: count, searches: rows, retrieval_counters: counters,
      search_summary: { completed: count, missing: 0, failed: 0, degraded: 0, p95_ms: 2, recall_at_1: .5, recall_at_5: 1, recall_at_10: 1,
        all_support_at_5: 1, all_support_at_10: 1, initial_supporting_text_coverage: .5 } };
  }
  Object.assign(identity, { history_policy: "incremental-history-v1", text_followup_policy: "unseen-text-v1", prompt_sha256: campaignPrompts[env.EVAL_PHASE] });
  const answer = { condition: "off", reader_input_version: "memory-calls-v1", answer_words: 1, exact_match: 1, f1: 1, full_ms: 7,
    citations: 1, valid_citations: 1, cited_gold_source_coverage: .5, final_supporting_text_coverage: 1, memory_calls: 1,
    provider_calls: 1, usage_unavailable: 0, usage_unreconciled: 0, reported_input_tokens: 10, reported_output_tokens: 4, reported_total_tokens: 14 };
  const axes = ["single", "multi_turn"];
  return { ...report, scores: axes.flatMap(policy => {
    const hash = sha256(policy);
    return rows.map(row => ({ ...row, ...answer, policy, reader_input_sha256: hash }));
  }), comparison_matrix: axes.map(policy => ({ policy, condition: "off", expected: count, observed: count,
    completed: count, failed: 0, missing: 0, degraded_initial_searches: 0, mean: { ...answer, ...search },
    provider_calls: count, memory_calls: count, citations: count, valid_citations: count, usage_unavailable: 0, usage_unreconciled: 0,
    reported_input_tokens: 10 * count, reported_output_tokens: 4 * count, reported_total_tokens: 14 * count })) };
}

const small = { ...liveRegistry.data.datasets[0], questions: { rows: 2 } };
const options = stage => ({ runID: common.GITHUB_RUN_ID, pr: "42", source, image, registryHash: liveRegistry.hash,
  answerWorkers: 6, pins, phase: stage, stage, pinsHash: sha256(common.EVAL_CAMPAIGN_PINS) });

test("end campaign aggregate checks all 28 retrieval passes, strict L/overlap parity and missing denominators", () => {
  const reports = retrievalPasses.map(pass => reportFor("retrieval", small, pass));
  const check = rows => aggregateRetrieval([small], rows, options("retrieval"));
  assert.equal(check(reports).complete, true);
  assert.equal(check(reports.slice(1)).complete, false);
  assert.equal(check([...reports, reports[0]]).complete, false);
  const row = reports.find(r => r.identity.retrieval_pass === "overlap-fixed-2").searches[1];
  row.initial_sha256 = sha256("drift");
  const changed = check(reports);
  assert.equal(changed.complete, false);
  assert.deepEqual(changed.passes.find(p => p.pass === "overlap-fixed-2").parity,
    { reference: "l-fixed-1", compared: 2, mismatches: 1, first_question: "hotpotqa:1" });
  row.initial_sha256 = sha256("packet");
  reports.at(-1).identity.campaign_pins_sha256 = sha256("other");
  assert.equal(check(reports).complete, false);
});

test("end campaign compares only the same actual initial packet and first user message by question and policy", () => {
  const prior = reportFor("previous_prompt", small), current = reportFor("answers", small);
  const compare = () => compareReaders([small], [prior], [current]);
  const verify = report => aggregate({ datasets: [small] }, [report], options("answers")).complete;
  assert.equal(verify(current), true);
  assert.equal(verify(prior), false);
  assert.equal(compare().full_pairing, true);
  for (const mutate of [r => r.identity.prompt_sha256 = campaignPrompts.answers,
    r => r.identity.scoring_policy = "retired", r => r.identity.history_policy = "retired",
    r => r.identity.text_followup_policy = "retired", r => r.scores[0].reader_input_version = "retired",
    r => delete r.scores[0].reader_input_sha256, r => delete r.scores[0].initial_sha256]) {
    const a = structuredClone(prior), b = structuredClone(current);
    mutate(a);
    mutate(b);
    const result = compareReaders([small], [a], [b]);
    assert.equal(result.full_pairing, false);
    assert.ok(result.by_policy[0].unmatched > 0);
  }
  current.scores.reverse();
  assert.equal(compare().full_pairing, true);
  for (const mutate of [r => r.identity.pr_number = "", r => r.identity.scoring_policy = "retired", r => r.identity.prompt_sha256 = sha256("different"),
    r => r.identity.text_followup_policy = "other", r => r.identity.history_policy = "retired", r => r.identity.seed_image = pins.popqa.image,
    r => r.comparison_matrix[0].reported_total_tokens++, r => r.scores[0].degraded = true, r => r.scores[1] = r.scores[0], r => r.scores.pop(), r => r.capture_complete = false,
    r => r.owned_cleanup = false, r => r.native_measurements[0].ontology.enabled = true, r => r.model_verified_before_cutoff = false]) {
    const copy = structuredClone(current);
    mutate(copy);
    assert.equal(verify(copy), false);
  }
  prior.scores[0].answer_words = 0;
  prior.scores[1].reader_input_sha256 = sha256("different");
  prior.scores[2].completed = false;
  prior.scores.pop();
  const pair = compare();
  assert.equal(pair.full_pairing, false);
  assert.equal(pair.by_policy[0].unmatched, 1);
  assert.equal(pair.by_policy[0].blank_previous, 1);
  assert.equal(pair.by_policy[1].failed, 1);
  assert.equal(pair.by_policy[1].missing, 1);
});

function saveArtifact(env, artifact, file, data) {
  const dest = path.join(env.RUNNER_TEMP, "evaluation-reports", artifact, file);
  fs.mkdirSync(path.dirname(dest), { recursive: true });
  fs.writeFileSync(dest, JSON.stringify(data));
  return dest;
}

function saveReport(env, data, pass = "") {
  const { identity } = data;
  const name = "evaluation-" + identity.campaign_stage + "-dataset-" + identity.dataset + "-off";
  const { owned_cleanup, ...report } = data;
  saveArtifact(env, name, path.join(pass, "scores.json"), report);
  const cleanup = { run_id: identity.run_id, complete: owned_cleanup, identity };
  return saveArtifact(env, name, path.join(pass, "cleanup.json"), cleanup);
}

test("end campaign stage rejects lost cleanup, duplicate files, interrupted capture and failed dataset jobs before advancing", async t => {
  const env = stageEnv(workspace(t), "fixtures");
  const fixture = reportFor("fixtures", stagePlan("fixtures").datasets[0]);
  const cleanup = saveReport(env, fixture);
  const wrong = { ...fixture.identity, campaign_stage: "answers" };
  fs.writeFileSync(cleanup, JSON.stringify({ run_id: wrong.run_id, complete: true, identity: wrong }));
  const mismatch = aggregateCampaignStage(env);
  assert.equal(mismatch.cleanup, false);
  assert.ok(mismatch.failures.includes("hotpotqa/cleanup_mismatch"));
  fs.unlinkSync(cleanup);
  assert.equal(aggregateCampaignStage(env).complete, false);
  saveReport(env, { ...fixture, capture_complete: false });
  assert.equal(aggregateCampaignStage(env).capture, false);
  saveReport(env, fixture);
  await assert.rejects(main("aggregate", { ...env, EVAL_DATASET_RESULT: "failure" }), /stage incomplete/);
  assert.equal(fs.existsSync(env.GITHUB_OUTPUT), false);
  for (const outcome of ["failure", "skipped", undefined]) {
    await assert.rejects(main("aggregate", { ...env, EVAL_DOWNLOAD_OUTCOME: outcome }), /stage incomplete/);
    const failed = JSON.parse(fs.readFileSync(path.join(env.RUNNER_TEMP, "evaluation-reports/aggregate/comparison.json")));
    assert.ok(failed.failures.includes("artifact_download_failed"));
    assert.equal(failed.completed, 0);
    assert.equal(fs.existsSync(env.GITHUB_OUTPUT), false);
  }
  await main("aggregate", env);
  assert.equal(fs.readFileSync(env.GITHUB_OUTPUT, "utf8"), "completed_stage=fixtures\n");
  saveArtifact(env, "evaluation-fixtures-dataset-hotpotqa-off", "copy/scores.json", fixture);
  assert.equal(aggregateCampaignStage(env).complete, false);
});

test("end campaign always publishes missing denominators even when the first pin fails", async t => {
  const env = { ...workspace(t), EVAL_CAMPAIGN_PINS: "", EVAL_CAMPAIGN_JOBS: "{}" };
  await assert.rejects(finishCampaign({}, context, env), /Incomplete campaign/);
  const receipt = JSON.parse(fs.readFileSync(path.join(env.RUNNER_TEMP, "evaluation-end-campaign.json")));
  assert.deepEqual(Object.values(receipt.stages).map(row => row.expected), [14, 84000, 6000, 10000]);
  assert.equal(receipt.complete, false);
  assert.equal(receipt.prompts.full_pairing, false);
  assert.deepEqual(receipt.failures, ["missing_or_invalid_pins"]);
  assert.equal(receipt.weights.outcome, "inconclusive");
});

test("end campaign verifies the exact job and artifact set against raw rows and rejects a same-run cleanup swap", async t => {
  const env = workspace(t);
  const actions = { listJobsForWorkflowRunAttempt: () => jobs, listWorkflowRunArtifacts: () => artifacts };
  const github = { rest: { actions }, paginate: (fn, args) => {
    assert.equal(args.run_id, 1234);
    if (fn === actions.listJobsForWorkflowRunAttempt) assert.equal(args.attempt_number, 1);
    return fn();
  } };
  const needs = { authorize: { result: "success" }, campaign_pins: { result: "success", outputs: { pins: env.EVAL_CAMPAIGN_PINS } } };
  const jobs = [], artifacts = [], cleanup = {};
  const artifact = name => {
    const id = artifacts.length + 1;
    artifacts.push({ name, digest, id, expired: false, workflow_run: { id: 1234, head_sha: source } });
    return String(id);
  };
  for (const stage of campaignStages) {
    const job = name => jobs.push({ name: "Campaign " + stage + " / " + name, run_attempt: 1, run_id: 1234, head_sha: source,
      id: jobs.length + 1, status: "completed", conclusion: "success", started_at: new Date(1799980199000).toISOString(),
      completed_at: new Date(1799980299000).toISOString() });
    job("registry");
    job("Aggregate selected dataset outcomes");
    for (const d of stagePlan(stage).datasets) {
      job(stage === "fixtures" ? "Prepare and score synthetic off seed" : "Evaluate " + d.id + " ontology off");
      artifact("evaluation-" + stage + "-dataset-" + d.id + "-off");
      for (const pass of stage === "retrieval" ? retrievalPasses : [""]) {
        const file = saveReport(env, reportFor(stage, d, pass), pass);
        if (d.id === "hotpotqa") cleanup[stage] = file;
      }
    }
    const comparison = aggregateCampaignStage(stageEnv(env, stage));
    assert.equal(comparison.complete, true);
    assert.equal(comparison.full_public_campaign, stage === "answers");
    if (stage === "retrieval") {
      assert.doesNotMatch(JSON.stringify(comparison), /weight_v1/);
      assert.equal(comparison.passes.find(p => p.pass.includes("fixed")).summary.p95_ms, undefined);
    }
    const name = "evaluation-" + stage + "-comparison";
    saveArtifact(env, name, "comparison.json", comparison);
    needs[stage] = { result: "success", outputs: { completed_stage: stage, comparison_artifact_id: artifact(name) } };
  }
  env.EVAL_CAMPAIGN_JOBS = JSON.stringify(needs);
  const receipt = () => JSON.parse(fs.readFileSync(path.join(env.RUNNER_TEMP, "evaluation-end-campaign.json")));
  await assert.rejects(finishCampaign(github, context, { ...env, EVAL_DOWNLOAD_OUTCOME: "failure" }), /Incomplete campaign/);
  assert.deepEqual(receipt().failures, ["artifact_download_failed"]);
  assert.equal(receipt().complete, false);
  assert.equal(receipt().readers.length, 0);
  const unavailable = Object.values(receipt().stages);
  assert.ok(unavailable.every(s => !s.complete && s.completed === null && s.capture === null && s.cleanup === null));
  assert.ok(unavailable.every(s => s.job_result === "success" && s.stage_reported_complete));
  assert.match(fs.readFileSync(env.GITHUB_STEP_SUMMARY, "utf8"), /retrieval\|success\|true\|unavailable\|84000\|false/);
  await finishCampaign(github, context, env);
  const report = receipt();
  assert.equal(report.complete, true);
  assert.equal(report.prompts.full_pairing, true);
  assert.equal(report.prompts.by_policy.reduce((n, row) => n + row.matched, 0), 6000);
  assert.deepEqual(Object.values(report.stages).map(s => s.completed), [14, 84000, 6000, 10000]);
  assert.equal(Object.keys(report.artifacts).length, 16);
  assert.equal(report.readers.length, 16);
  assert.equal(report.readers[0].reported_total_tokens, 14000);
  for (const row of report.readers) {
    for (const k of [1, 5, 10]) {
      assert.equal(row["hit_at_" + k], 1);
      assert.equal(row["recall_at_" + k], k === 1 ? .5 : 1);
      if (k !== 1) assert.equal(row["all_at_" + k], 1);
    }
  }
  const nomination = JSON.parse(fs.readFileSync(path.join(env.RUNNER_TEMP, "evaluation-nomination.json")));
  assert.equal(nomination.candidate, "w8");
  assert.equal(nomination.pins_sha256, report.pins_sha256);
  assert.equal(report.weights.candidate, "w8");
  assert.equal(report.weights.outcome, "independent_test");
  assert.equal(report.weights.confirmation.length, 3);
  for (const row of report.weights.confirmation) {
    assert.deepEqual(Object.keys(row).sort(), ["b", "default", "n", "removed", "w8"]);
    assert.equal(row.n, 500);
  }
  assert.equal(report.readers[0].buckets["initial_incomplete/final_full/exact/valid"], 1000);
  assert.ok(fs.statSync(env.GITHUB_STEP_SUMMARY).size <= 48000);
  const scores = path.join(path.dirname(cleanup.previous_prompt), "scores.json");
  const original = fs.readFileSync(scores);
  const malformed = JSON.parse(original);
  malformed.scores[0] = null;
  fs.writeFileSync(scores, JSON.stringify(malformed));
  await assert.rejects(finishCampaign(github, context, env), /Incomplete campaign/);
  const partial = receipt();
  assert.ok(partial.failures.includes("previous_prompt/report_verification"));
  assert.equal(partial.stages.previous_prompt.completed, null);
  assert.equal(partial.stages.previous_prompt.stage_reported_complete, true);
  assert.equal(partial.stages.retrieval.completed, 84000);
  assert.equal(partial.stages.answers.complete, true);
  assert.equal(partial.prompts.full_pairing, false);
  fs.writeFileSync(scores, original);

  const fixtureScores = path.join(path.dirname(cleanup.fixtures), "scores.json");
  const fixture = fs.readFileSync(fixtureScores);
  fs.writeFileSync(fixtureScores, JSON.stringify({ ...JSON.parse(fixture), scores: [], complete: false, completed_answers: 0 }));
  const interrupted = { ...needs, fixtures: { result: "failure", outputs: {} } };
  await assert.rejects(finishCampaign(github, context, { ...env, EVAL_CAMPAIGN_JOBS: JSON.stringify(interrupted) }), /Incomplete campaign/);
  assert.equal(receipt().stages.fixtures.completed, 0);
  assert.equal(receipt().stages.fixtures.job_result, "failure");
  fs.writeFileSync(fixtureScores, fixture);

  fs.copyFileSync(cleanup.previous_prompt, cleanup.answers);
  jobs[0].conclusion = "skipped";
  artifacts[2].workflow_run.head_sha = base;
  needs.previous_prompt.outputs.completed_stage = "answers";
  env.EVAL_CAMPAIGN_JOBS = JSON.stringify(needs);
  await assert.rejects(finishCampaign(github, context, env), /Incomplete campaign/);
  const failed = receipt();
  assert.ok(Object.values(failed.stages).every(s => !s.complete));
  assert.equal(failed.stages.previous_prompt.stage_reported_complete, false);
  assert.ok(failed.failures.includes("fixtures/job_membership_or_deadline"));
  assert.equal(failed.stages.answers.cleanup, false);
  assert.equal(failed.prompts.full_pairing, false);
  assert.ok(failed.prompts.by_policy.every(row => row.matched === 0));
});

test("end campaign requires complete weight evidence before advancing and accepts measured inconclusive results", async t => {
  const env = stageEnv(workspace(t), "retrieval");
  const repeats = [];
  for (const d of stagePlan("retrieval").datasets) {
    for (const pass of retrievalPasses) {
      const report = reportFor("retrieval", d, pass);
      if (pass.startsWith("default-fixed")) {
        const counters = report.retrieval_counters;
        counters["weight_v1.confirm.w8.d1.text"] += d.id === "musique" ? -20 : 20;
        if (d.id === "musique") repeats.push(report);
      }
      saveReport(env, report, pass);
    }
  }
  const saveRepeats = () => repeats.forEach(r => saveReport(env, r, r.identity.retrieval_pass));
  const nomination = path.join(env.RUNNER_TEMP, "evaluation-nomination.json");
  const missing = "weight_v1.cal.missing";
  for (const repeat of repeats) {
    repeat.retrieval_counters[missing] = 1;
    saveRepeats();
    await assert.rejects(main("aggregate", env), /stage incomplete/);
    const result = JSON.parse(fs.readFileSync(path.join(env.RUNNER_TEMP, "evaluation-reports/aggregate/comparison.json")));
    assert.equal(result.completed, 84000);
    assert.deepEqual(result.failures, ["weight_evidence_incomplete"]);
    assert.deepEqual(result.weights, { outcome: "inconclusive" });
    assert.equal(fs.existsSync(nomination), false);
    assert.equal(fs.existsSync(env.GITHUB_OUTPUT), false);
  }
  for (const r of repeats) delete r.retrieval_counters[missing];
  saveRepeats();
  const result = aggregateCampaignStage(env);
  assert.equal(result.complete, true);
  assert.equal(result.weights.outcome, "inconclusive");
  assert.deepEqual(result.weights.flags, ["musique"]);
  assert.equal(result.weights.confirmation.length, 3);
  assert.equal(JSON.parse(fs.readFileSync(nomination)).candidate, result.weights.candidate);
});

test("end campaign logs distinguish caller, phase, lost cleanup and failed pins without publishing inputs", t => {
  const env = stageEnv(workspace(t), "fixtures");
  const fixture = reportFor("fixtures", stagePlan("fixtures").datasets[0]);
  fs.unlinkSync(saveReport(env, fixture));
  const run = (operation, changes) => {
    const result = spawnSync(process.execPath, ["tests/eval/scripts/workflow.mjs", operation], {
      encoding: "utf8", env: { ...env, ...changes, GITHUB_TOKEN: "log-canary", DENSE_MEM_EVAL_API_KEY: "private-provider-canary" } });
    assert.equal(result.status, 1);
    assert.doesNotMatch(result.stdout + result.stderr, /canary/);
    assert.ok(Buffer.byteLength(result.stderr) < 12000);
    return result.stderr.trim().split("\n").filter(line => line.startsWith("{")).map(line => JSON.parse(line));
  };
  for (const [changes, reason] of [[{ GITHUB_WORKFLOW_REF: "wrong-parent" }, "invalid_caller"],
    [{ EVAL_PHASE: "previous_prompt" }, "invalid_phase_settings"], [{ EVAL_CAMPAIGN_PINS: "{}" }, "invalid_seed_pins"]]) {
    const events = run("matrix", changes);
    assert.equal(events[0].event, "evaluation_campaign_rejected");
    assert.equal(events[0].reason, reason);
    assert.equal(events[0].level, "ERROR");
    assert.equal(events[0].run_id, "1234");
    assert.equal(events[0].stage, "fixtures");
    assert.ok(events[0].next_action);
  }
  const [phase, rejected] = run("aggregate", {});
  assert.equal(phase.event, "evaluation_phase_finished");
  assert.equal(phase.cleanup, false);
  assert.equal(phase.completed, 14);
  assert.ok(phase.failures.includes("hotpotqa/missing_or_invalid_cleanup"));
  assert.equal(rejected.reason, "incomplete_stage");
});

test("end campaign workflow diagnostic chunks preserve a protected digest and reject oversized events", () => {
  const chunks = [], log = line => chunks.push(JSON.parse(line));
  const event = workflowEvents({ context, env: { ...common, GITHUB_TOKEN: "workflow-canary" }, core: { info: log, error: log } });
  event("evaluation_campaign_summary", { level: "INFO", evidence: "workflow-canary" + "x".repeat(26000) });
  const body = chunks.map((c, i) => {
    assert.equal(c.event, "diagnostic_chunk");
    assert.equal(c.count, chunks.length);
    assert.equal(c.index, i);
    assert.ok(c.payload.length <= 12000);
    return c.payload;
  }).join("");
  assert.ok(chunks.every(c => c.digest === sha256(body)));
  assert.doesNotMatch(body, /workflow-canary/);
  assert.equal(JSON.parse(body).level, "INFO");
  assert.throws(() => event("evaluation_campaign_summary", { evidence: "x".repeat(256 * 1024) }), /bounded/);
  assert.equal(chunks.at(-1).reason, "event_size_limit");
});

test("end campaign parent reports the terminal result and propagates denial and missing stages", async t => {
  const env = workspace(t);
  const script = (await readWorkflow("production-image-e2e.yml")).jobs.report.steps[0].run;
  for (const [authorization, outcome] of [["success","success"], ["success","failure"], ["success","skipped"], ["failure","skipped"]]) {
    fs.writeFileSync(env.GITHUB_STEP_SUMMARY, "");
    const execution = spawnSync("bash", ["-c", script], { encoding: "utf8", env: {
      ...env, END_CAMPAIGN: "true", AUTH_RESULT: authorization, CAMPAIGN_RESULT: outcome, EVALUATION_MODE: "live",
      EVALUATION_RESULT: "skipped", IMAGE: image, SOURCE_REVISION: source } });
    assert.equal(execution.status, outcome === "success" ? 0 : 1, execution.stderr);
    const summary = fs.readFileSync(env.GITHUB_STEP_SUMMARY, "utf8");
    assert.ok(summary.includes("| End campaign | " + outcome + " |"));
    assert.doesNotMatch(summary, /Public RAG evaluation/);
  }
});

test("end campaign retrieval cleanup scrubs the runtime when startup failed before scoring", t => {
  const env = { ...stageEnv(workspace(t), "retrieval"), EVAL_DATASET: "hotpotqa", EVAL_RETRIEVAL_PASS: "b-live-1",
    EVAL_SEED_IMAGE: pins.hotpotqa.image };
  const paths = location(env, true);
  fs.mkdirSync(path.join(paths.directory, "public"), { recursive: true });
  const state = { runID: paths.runID, environment: { private: "test-canary" }, campaign: campaignIdentity(env, paths.runID, env.EVAL_SEED_IMAGE) };
  fs.writeFileSync(paths.stateFile, JSON.stringify(state));
  recordCleanup(env, paths, state);
  assert.equal(JSON.parse(fs.readFileSync(paths.stateFile)).environment, undefined);
  assert.equal(fs.existsSync(path.join(paths.directory, "public", "cleanup.json")), false);
});
