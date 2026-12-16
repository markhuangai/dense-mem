import fs from "node:fs";
import path from "node:path";
import { isDeepStrictEqual } from "node:util";
import { aggregate, aggregateRetrieval, campaignLog, campaignReaderIdentity, campaignReaderInput, campaignStages, requireCampaignCaller, retrievalPasses, sha256 } from "../../../.github/scripts/evaluation-policy.mjs";
import { checkPins, stagePlan } from "./campaign.mjs";
import { evaluationSummary } from "./report.mjs";
import { selectWeight } from "./weight_replay.mjs";

const datasetName = (stage, id) => "evaluation-" + stage + "-dataset-" + id + "-off";
const comparisonName = stage => "evaluation-" + stage + "-comparison";
const policies = ["single", "multi_turn"];
const root = env => path.join(env.RUNNER_TEMP, "evaluation-reports");
const expected = plan => plan.datasets.reduce((n, d) => n + d.questions.rows, 0) *
  (plan.phase === "retrieval" ? retrievalPasses.length : policies.length);
const files = dir => fs.existsSync(dir) ? fs.readdirSync(dir, { recursive: true, withFileTypes: true })
  .filter(f => !f.isDirectory()).map(f => path.relative(dir, path.join(f.parentPath, f.name))).sort() : [];

function readDataset(env, stage, id, failures, hashes) {
  const name = datasetName(stage, id);
  const dir = path.join(root(env), name);
  const passes = stage === "retrieval" ? retrievalPasses : [""];
  const allowed = new Set(passes.flatMap(pass => ["scores.json", "cleanup.json"].map(file => path.join(pass, file))));
  if (files(dir).some(file => !allowed.has(file))) failures.push(id + "/unexpected_file");
  const reports = [];
  for (const pass of passes) {
    const key = pass ? id + "/" + pass : id;
    const read = file => {
      const bytes = fs.readFileSync(path.join(dir, pass, file));
      hashes[key + "/" + file] = sha256(bytes);
      return JSON.parse(bytes);
    };
    let report;
    try {
      report = read("scores.json");
      if (report?.identity?.dataset !== id || report.identity.campaign_stage !== stage ||
          (report.identity.retrieval_pass ?? "") !== pass || !Array.isArray(pass ? report.searches : report.scores)) {
        failures.push(key + "/identity_mismatch");
        continue;
      }
    } catch {
      failures.push(key + "/missing_or_invalid_scores");
      continue;
    }
    let clean = false;
    try {
      const cleanup = read("cleanup.json");
      clean = cleanup.complete === true && cleanup.run_id === report.identity.run_id &&
        isDeepStrictEqual(cleanup.identity, report.identity);
    } catch {
      failures.push(key + "/missing_or_invalid_cleanup");
    }
    if (!clean) failures.push(key + "/cleanup_mismatch");
    if (!report.capture_complete || report.capture_failure) failures.push(key + "/capture_incomplete");
    if (!report.model_verified_before_cutoff) failures.push(key + "/deadline_unverified");
    const rows = pass ? report.searches : report.scores;
    if (new Set(rows.map(row => JSON.stringify([row.question_id, row.policy]))).size !== rows.length) failures.push(key + "/duplicate_rows");
    reports.push({ ...report, owned_cleanup: clean });
  }
  return reports;
}

const countersFor = (item, prefix) => Object.fromEntries(Object.entries(item.counters ?? {}).filter(([k]) => k.startsWith(prefix)));

function verifyPacking(comparison, failures) {
  for (const first of comparison.passes.filter(p => p.pass === "default-fixed-1")) {
    const second = comparison.passes.find(p => p.dataset === first.dataset && p.pass === "default-fixed-2");
    const left = countersFor(first, "partition_v1.");
    const right = countersFor(second, "partition_v1.");
    if (!isDeepStrictEqual(left, right) || left["partition_v1.questions"] !== first.expected ||
        !["single", "multiple"].every(policy => {
          const count = key => left["partition_v1." + policy + "." + key] ?? 0;
          return count("all.total") + count("all.unavailable") === first.expected &&
            ["all", "whole", "facts"].every(metric => {
              const n = key => count(metric + "." + key);
              return n("unchanged") + n("lost") + n("gained") === n("total") &&
                n("before") - n("lost") + n("gained") === n("after") && n("total") + n("unavailable") > 0;
            });
        })) failures.push(first.dataset + "/partition_receipt_mismatch");
  }
}

function retrievalSummary(result) {
  return { ...result, passes: result.passes.map(item => {
    const live = item.pass.includes("-live-");
    const counters = Object.fromEntries(Object.entries(item.counters ?? {}).filter(([key]) =>
      !key.startsWith("weight_v1.") && (live || key.startsWith("stage_v1.") || key.startsWith("partition_v1."))));
    const summary = item.summary && Object.fromEntries(Object.entries(item.summary).filter(([key]) => live || !key.endsWith("_ms")));
    return { ...item, summary, counters, timings_ms: live ? item.timings_ms : undefined };
  }) };
}

function verifyStage(env, stage, pins, result, recordNomination) {
  const plan = stagePlan(stage);
  const failures = [], hashes = {};
  const names = plan.datasets.map(d => datasetName(stage, d.id));
  if (fs.existsSync(root(env)) && fs.readdirSync(root(env)).some(name =>
    name.startsWith("evaluation-" + stage + "-dataset-") && !names.includes(name))) failures.push("unexpected_dataset");
  const downloaded = env.EVAL_DOWNLOAD_OUTCOME === "success";
  if (!downloaded) failures.push("artifact_download_failed");
  const reports = downloaded ? plan.datasets.flatMap(d => readDataset(env, stage, d.id, failures, hashes)) : [];
  const options = { runID: env.GITHUB_RUN_ID, pr: env.EVAL_PR_NUMBER, source: env.EVAL_SOURCE_REVISION, image: env.EVAL_IMAGE,
    registryHash: plan.registryHash, answerWorkers: 6, pins: plan.mode === "live" ? pins : undefined,
    stage, phase: plan.phase, pinsHash: sha256(env.EVAL_CAMPAIGN_PINS) };
  const search = stage === "retrieval";
  const raw = search ? aggregateRetrieval(plan.datasets, reports, options) : aggregate(plan, reports, options);
  if (search) {
    failures.push(...raw.failures);
    verifyPacking(raw, failures);
  } else {
    for (const d of raw.datasets) {
      if (!d.complete) failures.push(d.dataset + "/" + (d.unavailable || "incomplete_reader"));
    }
    if (raw.failure) failures.push(raw.failure);
  }
  if (result !== "success") failures.push("dataset_job_incomplete");
  const comparison = search ? retrievalSummary(raw) : raw;
  const completed = search ? raw.passes.reduce((sum, p) => sum + (p.source_metrics.available === undefined ? 0 :
    p.source_metrics.available - p.source_metrics.failed), 0) : raw.completed_answers;
  const all = reports.length === names.length * (search ? retrievalPasses.length : 1);
  const capture = all && reports.every(r => r.capture_complete === true && !r.capture_failure);
  const cleanup = all && reports.every(r => r.owned_cleanup);
  const verified = raw.complete && !failures.length && completed === expected(plan) && capture && cleanup;
  if (search && verified) {
    comparison.weights = selectedWeights(raw, recordNomination);
    if (!comparison.weights.confirmation) failures.push("weight_evidence_incomplete");
  }
  const complete = verified && !failures.length;
  return { reports, comparison: { ...comparison, stage, hashes, expected: expected(plan), completed, capture, cleanup, failures,
    pins_sha256: options.pinsHash, complete, full_public_campaign: stage === "answers" && complete } };
}

export function aggregateCampaignStage(env) {
  const started = Date.now();
  const stage = env.EVAL_CAMPAIGN_STAGE;
  const pins = checkPins(JSON.parse(env.EVAL_CAMPAIGN_PINS), env.EVAL_SEED_VERSION);
  const { comparison } = verifyStage(env, stage, pins, env.EVAL_DATASET_RESULT, candidate => {
    const record = { rule: "weight_v1", run: env.GITHUB_RUN_ID, candidate, pins_sha256: sha256(env.EVAL_CAMPAIGN_PINS) };
    fs.writeFileSync(path.join(env.RUNNER_TEMP, "evaluation-nomination.json"), JSON.stringify(record), { flag: "wx", flush: true });
    campaignLog(env, "evaluation_weight_nominated", record);
  });
  const artifact = comparisonName(stage);
  const markdown = stage === "retrieval"
    ? "### Initial Recall\n\n" + comparison.completed + "/" + comparison.expected + " searches. See `" + artifact + "` for live and fixed results.\n"
    : evaluationSummary(comparison, { heading: stage, source: env.EVAL_SOURCE_REVISION, image: env.EVAL_IMAGE, workers: 6, artifact });
  if (Buffer.byteLength(markdown) > 48_000) throw new Error("Campaign QA summary exceeds its output limit");
  fs.appendFileSync(env.GITHUB_STEP_SUMMARY, markdown);
  return { ...comparison, elapsed_ms: Date.now() - started };
}

function readerStats(rows) {
  const n = rows.length;
  const total = key => rows.reduce((sum, row) => sum + row[key], 0);
  const times = rows.map(row => row.full_ms).sort((a,b) => a-b);
  const buckets = {};
  for (const row of rows) {
    const answer = !row.answer_words ? "blank" : row.exact_match ? "exact" : row.f1 ? "partial" : "zero";
    const citation = !row.citations ? "missing" : !row.valid_citations ? "invalid" :
      row.valid_citations === row.citations ? "valid" : "partial";
    const key = [row.initial_supporting_text_coverage === 1 ? "initial_full" : "initial_incomplete",
      row.final_supporting_text_coverage === 1 ? "final_full" : "final_incomplete", answer, citation].join("/");
    buckets[key] = (buckets[key] ?? 0) + 1;
  }
  const fields = ["provider_calls", "memory_calls", "usage_unavailable", "usage_unreconciled", "reported_input_tokens",
    "reported_output_tokens", "reported_total_tokens", "citations", "valid_citations"];
  return { n, ...Object.fromEntries(fields.map(key => [key, total(key)])),
    usage_available: total("provider_calls") - total("usage_unavailable") - total("usage_unreconciled"),
    p95_ms: times[Math.ceil(n * .95)-1] ?? null, timeouts: null, new_slots: null, repeated_slots: null,
    exact_match: n ? total("exact_match") / n : null, f1: n ? total("f1") / n : null,
    initial_text: n ? total("initial_supporting_text_coverage") / n : null,
    final_text: n ? total("final_supporting_text_coverage") / n : null, buckets };
}

export function compareReaders(datasets, previous, current) {
  const byPolicy = [];
  for (const { id, adapter, questions } of datasets) {
    const [prior, now] = [previous, current].map(reports => reports.find(r => r.identity.dataset === id));
    const shared = ["image", "source_revision", "seed_image", "canonical_sha256", "registry_sha256", "campaign_pins_sha256",
      "workflow_run_id", "pr_number", "model", "answer_workers", "context_window_tokens", "embedding_model", "embedding_dimensions",
      "scoring_policy", "history_policy", "text_followup_policy"];
    const comparable = prior && now && campaignReaderIdentity(prior.identity, "previous_prompt") &&
      campaignReaderIdentity(now.identity, "answers") &&
      shared.every(key => prior.identity[key] && prior.identity[key] === now.identity[key]);
    for (const policy of policies) {
      const [left, right] = [prior, now].map(r => new Map((r?.scores ?? []).filter(row => row.policy === policy).map(row => [row.question_id, row])));
      const counts = { dataset: id, policy, expected: questions.rows, missing: 0, failed: 0, unmatched: 0,
        matched: 0, blank_previous: 0, blank_current: 0, wins: 0, losses: 0, ties: 0 };
      for (let i = 0; i < questions.rows; i++) {
        const key = adapter + ":" + i, a = left.get(key), b = right.get(key);
        if (!a || !b) { counts.missing++; continue; }
        if (!a.completed || !b.completed || a.degraded || b.degraded) { counts.failed++; continue; }
        if (!a.answer_words) counts.blank_previous++;
        if (!b.answer_words) counts.blank_current++;
        if (!comparable || !campaignReaderInput(a) || !campaignReaderInput(b) || a.initial_sha256 !== b.initial_sha256 ||
            a.reader_input_sha256 !== b.reader_input_sha256) { counts.unmatched++; continue; }
        counts.matched++;
        counts[a.exact_match > b.exact_match ? "losses" : a.exact_match < b.exact_match ? "wins" : "ties"]++;
      }
      byPolicy.push(counts);
    }
  }
  return { full_pairing: byPolicy.every(c => c.matched === c.expected), by_policy: byPolicy };
}

function selectedWeights(raw, recordNomination) {
  const result = selectWeight(raw, recordNomination);
  if (!result.confirmation) return result;
  const visible = new Set(["n", "default", "b", "removed", result.candidate]);
  return { ...result, confirmation: result.confirmation.map(row => Object.fromEntries(Object.entries(row).filter(([key]) => visible.has(key)))) };
}

function summarizeReaders(stage, reports, comparison) {
  return reports.flatMap(report => policies.map(policy => ({
    stage, dataset: report.identity.dataset, policy,
    ...comparison.datasets.find(d => d.dataset === report.identity.dataset).source_metrics[policy],
    ...readerStats(report.scores.filter(row => row.policy === policy)),
  })));
}

function verifyJobs(jobs, stage, reports, source, run) {
  const relevant = jobs.filter(job => job.name.startsWith("Campaign " + stage + " / "));
  const required = ["registry", "Aggregate selected dataset outcomes", ...stagePlan(stage).datasets.map(d =>
    stage === "fixtures" ? "Prepare and score synthetic off seed" : "Evaluate " + d.id + " ontology off")];
  return required.map(name => {
    const matches = relevant.filter(job => job.name === "Campaign " + stage + " / " + name);
    const job = matches[0];
    if (matches.length !== 1 || job.status !== "completed" || job.conclusion !== "success" || job.head_sha !== source ||
        String(job.run_id) !== run || job.run_attempt !== 1 || !Number.isSafeInteger(job.id)) throw new Error("job_identity");
    for (const { identity } of reports) {
      if (name !== (stage === "fixtures" ? "Prepare and score synthetic off seed" : "Evaluate " + identity.dataset + " ontology off")) continue;
      const start = Date.parse(job.started_at), end = Date.parse(job.completed_at);
      const froze = identity.model_deadline_epoch * 1000 - 330 * 60_000;
      if (!(start - 1000 <= froze && froze <= end && end - start <= 360 * 60_000)) throw new Error("job_deadline");
    }
    return job.id;
  });
}

const digestPattern = /^sha256:[0-9a-f]{64}$/;
export async function finishCampaign(github, context, env) {
  requireCampaignCaller(env);
  const started = Date.now();
  const run = env.GITHUB_RUN_ID, source = env.EVAL_SOURCE_REVISION;
  const url = "https://github.com/" + env.GITHUB_REPOSITORY + "/actions/runs/" + run;
  const summary = { run: url + "/attempts/1", source, image: env.EVAL_IMAGE, pr: env.EVAL_PR_NUMBER, complete: false,
    stages: {}, artifacts: {}, failures: [], readers: [], weights: { outcome: "inconclusive" },
    limitations: ["Only live latency and recorded usage are measured. Fixed repeats add no samples.",
      "Literal citation validity does not establish semantic support. Slot counts, timeouts and semantic judgments require protected observations.",
      "Prompt comparisons cover shared inputs only. No pre-change host arm or cross-system comparison."] };
  for (const stage of campaignStages) {
    summary.stages[stage] = { expected: expected(stagePlan(stage)), completed: null, complete: false, capture: null, cleanup: null };
  }
  const readers = {};
  let reason = "missing_or_invalid_pins";
  try {
    const needs = JSON.parse(env.EVAL_CAMPAIGN_JOBS);
    for (const stage of campaignStages) {
      const job = needs[stage];
      if (!["success", "failure", "cancelled", "skipped"].includes(job?.result)) continue;
      const outcome = summary.stages[stage];
      outcome.job_result = job.result;
      outcome.stage_reported_complete = job.result === "success" && job.outputs?.completed_stage === stage &&
        /^[1-9][0-9]*$/.test(job.outputs?.comparison_artifact_id);
    }
    const pins = checkPins(JSON.parse(env.EVAL_CAMPAIGN_PINS), env.EVAL_SEED_VERSION);
    if (needs.authorize.result !== "success" || needs.campaign_pins.result !== "success" ||
        needs.campaign_pins.outputs.pins !== env.EVAL_CAMPAIGN_PINS) throw new Error(reason);
    summary.pins = pins;
    summary.pins_sha256 = sha256(env.EVAL_CAMPAIGN_PINS);
    reason = "artifact_download_failed";
    if (env.EVAL_DOWNLOAD_OUTCOME !== "success") throw new Error(reason);
    reason = "job_or_artifact_listing_failed";
    const args = { ...context.repo, run_id: Number(run), per_page: 100 };
    const jobs = await github.paginate(github.rest.actions.listJobsForWorkflowRunAttempt, { ...args, attempt_number: 1 });
    const artifacts = (await github.paginate(github.rest.actions.listWorkflowRunArtifacts, args)).filter(a => a.name.startsWith("evaluation-"));
    const ids = new Set();
    const artifact = (name, output) => {
      const matches = artifacts.filter(a => a.name === name);
      const item = matches[0];
      if (matches.length !== 1 || !Number.isSafeInteger(item.id) || ids.has(item.id) || item.expired !== false ||
          !digestPattern.test(item.digest) || String(item.workflow_run?.id) !== run || item.workflow_run.head_sha !== source ||
          (output !== undefined && String(item.id) !== output)) throw new Error("invalid_artifact");
      ids.add(item.id);
      summary.artifacts[name] = { url: url + "/artifacts/" + item.id, digest: item.digest };
    };
    for (const stage of campaignStages) {
      const outcome = summary.stages[stage], plan = stagePlan(stage);
      let gate = "report_verification";
      try {
        const { reports, comparison } = verifyStage(env, stage, pins, needs[stage].result);
        const { completed, capture, cleanup, failures } = comparison;
        Object.assign(outcome, { completed, capture, cleanup, failures });
        if (stage === "retrieval") {
          outcome.parity = comparison.passes.filter(p => p.parity?.mismatches).map(p => ({ dataset: p.dataset, pass: p.pass, ...p.parity }));
        }
        gate = "artifact_membership";
        for (const { id } of plan.datasets) artifact(datasetName(stage, id));
        const name = comparisonName(stage);
        artifact(name, needs[stage].outputs.comparison_artifact_id || "");
        const dir = path.join(root(env), name);
        if (!isDeepStrictEqual(files(dir), ["comparison.json"])) throw new Error(gate);
        const bytes = fs.readFileSync(path.join(dir, "comparison.json"));
        const { elapsed_ms, ...saved } = JSON.parse(bytes);
        outcome.comparison_sha256 = sha256(bytes);
        gate = "stage_receipt";
        if (!comparison.complete || !outcome.stage_reported_complete ||
            !Number.isSafeInteger(elapsed_ms) || elapsed_ms < 0 ||
            !isDeepStrictEqual(saved, JSON.parse(JSON.stringify(comparison)))) throw new Error(gate);
        gate = "job_membership_or_deadline";
        outcome.jobs = verifyJobs(jobs, stage, reports, source, run).map(id => url + "/job/" + id);
        if (stage === "previous_prompt" || stage === "answers") {
          readers[stage] = reports;
          summary.readers.push(...summarizeReaders(stage, reports, comparison));
        }
        if (stage === "retrieval") summary.weights = comparison.weights;
        outcome.complete = true;
      } catch {
        summary.failures.push(stage + "/" + gate);
      }
    }
    if (ids.size !== 16 || artifacts.length !== 16) summary.failures.push("artifact_count");
  } catch {
    summary.failures.push(reason);
  }
  summary.prompts = compareReaders(stagePlan("previous_prompt").datasets, readers.previous_prompt ?? [], readers.answers ?? []);
  summary.complete = !summary.failures.length && campaignStages.every(stage => summary.stages[stage].complete);
  summary.prompts.full_pairing &&= summary.complete;
  if (!summary.prompts.full_pairing) campaignLog(env, "evaluation_pair_unavailable", {
    counts: summary.prompts.by_policy, next_action: "inspect matched ordinal inputs and unavailable rows" }, "WARN");
  const lines = ["## End campaign", "", "| Stage | Job | Stage reported complete | Completed | Expected | Verified |",
    "|---|---|---|---:|---:|---|",
    ...Object.entries(summary.stages).map(([stage, row]) => [stage, row.job_result ?? "unavailable",
      row.stage_reported_complete ?? "unavailable", row.completed ?? "unavailable", row.expected, row.complete].join("|")),
    "", "Full prompt pairing: " + summary.prompts.full_pairing + ". Numeric receipt: `evaluation-end-campaign`.", ""];
  fs.writeFileSync(path.join(env.RUNNER_TEMP, "evaluation-end-campaign.json"), JSON.stringify(summary) + "\n");
  fs.appendFileSync(env.GITHUB_STEP_SUMMARY, lines.join("\n"));
  campaignLog(env, "evaluation_campaign_summary", { complete: summary.complete, stages: summary.stages,
    failures: summary.failures, elapsed_ms: Date.now() - started }, summary.complete ? "INFO" : "ERROR");
  if (!summary.complete) throw new Error("Incomplete campaign. Inspect the numeric receipt before considering any new run.");
}
