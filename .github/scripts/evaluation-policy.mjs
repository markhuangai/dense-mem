import { createHash } from "node:crypto";
import imagePolicy from "./image-release-policy.cjs";
import { workflowEvents } from "./workflow-events.cjs";

const repository = "markhuangai/dense-mem";
export const campaignPolicy = "manual_validated_pr_campaign";
export const campaignPacks = ["hotpotqa", "musique", "2wikimultihopqa", "nq_rear", "popqa"];
export const campaignStages = ["fixtures", "retrieval", "previous_prompt", "answers"];
const sha = /^[0-9a-f]{40}$/;
const positive = /^[1-9][0-9]*$/;

export function campaignLog(env, event, fields, level = "INFO") {
  const [owner, repo] = repository.split("/");
  const context = { repo: { owner, repo }, runId: env.GITHUB_RUN_ID, runAttempt: env.GITHUB_RUN_ATTEMPT, actor: env.GITHUB_ACTOR };
  const write = line => (level === "INFO" ? process.stdout : process.stderr).write(line + "\n");
  workflowEvents({ context, core: { info: write, error: write }, env })(event, {
    authorization_policy: campaignPolicy, level, source: sha.test(env.GITHUB_SHA) ? env.GITHUB_SHA : undefined,
    caller: env.GITHUB_WORKFLOW_REF, trigger: env.GITHUB_EVENT_NAME,
    pr_number: positive.test(env.EVAL_PR_NUMBER) ? env.EVAL_PR_NUMBER : undefined,
    stage: campaignStages.includes(env.EVAL_CAMPAIGN_STAGE) ? env.EVAL_CAMPAIGN_STAGE : undefined,
    phase: campaignStages.slice(1).includes(env.EVAL_PHASE) ? env.EVAL_PHASE : undefined,
    dataset: campaignPacks.includes(env.EVAL_DATASET) ? env.EVAL_DATASET : undefined,
    pass: retrievalPasses.includes(env.EVAL_RETRIEVAL_PASS) ? env.EVAL_RETRIEVAL_PASS : undefined, ...fields,
  });
}

export function requireCampaignCaller(env) {
  requireRunner(env);
  if (env.GITHUB_REPOSITORY !== repository || env.GITHUB_EVENT_NAME !== "workflow_dispatch" ||
      !positive.test(env.GITHUB_RUN_ID) || !/^refs\/heads\/.+/.test(env.GITHUB_REF) || env.GITHUB_REF === "refs/heads/main" ||
      env.GITHUB_WORKFLOW_REF !== `${repository}/.github/workflows/production-image-e2e.yml@${env.GITHUB_REF}` ||
      !sha.test(env.GITHUB_SHA) || env.GITHUB_SHA !== env.GITHUB_WORKFLOW_SHA ||
      env.EVAL_SOURCE_REVISION !== env.GITHUB_SHA || !positive.test(env.EVAL_PR_NUMBER) ||
      !imagePolicy.validatePinnedProductionImageReference(env.EVAL_IMAGE, repository).valid ||
      !env.EVAL_IMAGE.startsWith(`ghcr.io/${repository}-preview:test-${env.EVAL_PR_NUMBER}@`)) {
    throw new Error("Invalid campaign caller, PR source or image");
  }
}

export function authorizeCampaign({ env, context, pull, statuses, receipt, publisher, triggeringPermission }) {
  const inputs = context.payload.inputs;
  const pr = String(pull.number);
  requireCampaignCaller({ ...env, EVAL_SOURCE_REVISION: pull.head.sha, EVAL_PR_NUMBER: pr, EVAL_IMAGE: receipt.image });
  if (context.eventName !== "workflow_dispatch" || Number(context.runAttempt) !== 1 || context.sha !== env.GITHUB_SHA ||
      context.ref !== env.GITHUB_REF || String(context.runId) !== env.GITHUB_RUN_ID || triggeringPermission !== "admin" ||
      `${context.repo.owner}/${context.repo.repo}` !== repository || pull.base.sha !== receipt.trusted_revision ||
      publisher.head_sha !== pull.head.sha || receipt.source_sha !== pull.head.sha || String(receipt.pr_number) !== pr ||
      inputs.pr_number !== pr || inputs.evaluation !== "live" || inputs.end_campaign !== "true" ||
      inputs.evaluation_phase !== "answers" || inputs.answer_workers !== "6" ||
      !/^\d{8}T\d{9}Z-v\d+\.\d+\.\d+(?:-rc\.\d+)?$/.test(inputs.seed_version) ||
      campaignPacks.some(id => inputs["run_" + id] !== "true") ||
      env.INPUT_IMAGE || env.INPUT_REVISION || env.INPUT_REPOSITORY || env.INPUT_CANDIDATE || env.INPUT_PHASE !== "answers") {
    throw new Error("Invalid campaign settings, publisher or PR head");
  }
  for (const name of ["Repository CI", "Production image E2E", "PR test image policy"]) {
    const latest = statuses.filter(s => s.context === name).sort((a,b) => b.id - a.id)[0];
    if (latest?.state !== "success" || latest.creator?.login !== "github-actions[bot]" ||
        (name !== "Repository CI" && latest.target_url !== `${context.serverUrl}/${repository}/actions/runs/${publisher.id}`)) {
      throw new Error("Campaign requires successful current-head " + name);
    }
  }
}

export function verifyCampaignImage(env, inspected, receipt) {
  requireCampaignCaller(env);
  const resolved = resolveEvaluationImage(env.EVAL_IMAGE, repository, inspected);
  const labels = inspected.Config.Labels;
  const expected = { pr: env.EVAL_PR_NUMBER, head: env.GITHUB_SHA, main: receipt.trusted_revision,
    "run-id": String(receipt.run_id), "run-attempt": String(receipt.run_attempt) };
  if (resolved.revision !== env.GITHUB_SHA || env.EVAL_IMAGE !== receipt.image || receipt.version !== 1 ||
      receipt.source_sha !== env.GITHUB_SHA || String(receipt.pr_number) !== env.EVAL_PR_NUMBER ||
      labels["org.opencontainers.image.version"] !== "test-" + env.EVAL_PR_NUMBER ||
      !sha.test(expected.main) || !positive.test(receipt.run_id) || !positive.test(receipt.run_attempt) ||
      Object.entries(expected).some(([key,value]) => labels["io.dense-mem.preview." + key] !== value)) {
    throw new Error("Campaign image differs from the trusted PR preview");
  }
  return resolved;
}

export function manualEvaluationRequest({ image, mode = "live", repository, ref, runAttempt, actorPermission, triggeringPermission }) {
  if (ref !== "refs/heads/main" || Number(runAttempt) !== 1) throw new Error("Manual evaluation requires a fresh workflow dispatch from main");
  if (actorPermission !== "admin" || triggeringPermission !== "admin") throw new Error("Manual evaluation requires initiating and triggering repository admins");
  let reference = image;
  if (typeof image === "string" && typeof repository === "string" && !image.includes("/") && image.trim() === image && image.length > 0) {
    const tag = image.includes("@") ? image.slice(0, image.indexOf("@")) : image;
    const repoName = imagePolicy.isPreviewTag(tag)
      ? imagePolicy.previewImageName(repository)
      : imagePolicy.productionImageName(repository);
    reference = image.startsWith("@") ? `${repoName}${image}` : `${repoName}:${image}`;
  }
  const decision = imagePolicy.validateProductionImageReference(reference, repository);
  if (!decision.valid) throw new Error(decision.reason);
  if (!["fixtures", "live"].includes(mode)) throw new Error("Invalid evaluation mode");
  return { image: reference, mode };
}

export function resolveEvaluationImage(reference, repository, inspected) {
  const decision = imagePolicy.validateProductionImageReference(reference, repository);
  if (!decision.valid) throw new Error(decision.reason);
  const labels = inspected.Config?.Labels || {};
  if (inspected.Os !== "linux" || inspected.Architecture !== "amd64" ||
      labels["org.opencontainers.image.variant"] !== "production" ||
      labels["org.opencontainers.image.source"] !== `https://github.com/${repository}` ||
      !/^[0-9a-f]{40}$/.test(labels["org.opencontainers.image.revision"] || "")) throw new Error("Evaluation requires a Linux amd64 Dense-Mem production image with source metadata");
  const requestedDigest = reference.includes("@") ? reference.split("@")[1] : undefined;
  const matches = [...new Set(inspected.RepoDigests || [])].filter((candidate) => {
    return candidate.startsWith(`${decision.repository}@`) &&
      imagePolicy.validatePinnedProductionImageReference(candidate, repository).valid &&
      (!requestedDigest || candidate.split("@")[1] === requestedDigest);
  });
  if (matches.length !== 1) throw new Error("Evaluation image digest is missing, ambiguous or differs from the requested image");
  return { image: matches[0], revision: labels["org.opencontainers.image.revision"] };
}

export function requireEvaluationImportSupport(inspected, { skipAISecurityReview = false } = {}) {
  if (inspected.Config?.Labels?.["io.dense-mem.postgres-advisory-lock-concurrency"] !== "configurable") {
    throw new Error("Evaluation requires a newer production image with configurable import admission");
  }
  if (skipAISecurityReview && inspected.Config?.Labels?.["io.dense-mem.public-seed-admission"] !== "locked-requests-v1") {
    throw new Error("Evaluation requires a production image supporting locked public seed admission");
  }
}

export function requireRunner(env = process.env) {
  if (env.GITHUB_ACTIONS !== "true" || env.RUNNER_ENVIRONMENT !== "github-hosted" || !env.GITHUB_RUN_ID || env.GITHUB_RUN_ATTEMPT !== "1") {
    throw new Error("Evaluation requires a fresh GitHub-hosted workflow run. Local execution and job reruns are unsupported.");
  }
}

export function resolveSetting(name, candidates, validate) {
  const value = candidates.find((candidate) => candidate !== undefined && candidate !== "");
  if (value === undefined) throw new Error(`Missing required Actions setting: ${name}`);
  if (!validate(value)) throw new Error(`Invalid Actions setting: ${name}`);
  return value;
}

export function resolveImportWorkers(value) {
  return Number(resolveSetting("DENSE_MEM_EVAL_IMPORT_WORKERS", [value], (v) => /^[1-9][0-9]*$/.test(v) && Number(v) <= 100));
}

export function resolveAnswerWorkers(value) {
  return Number(resolveSetting("EVAL_ANSWER_WORKERS", [value, "4"], (v) => /^(?:[4-9]|10)$/.test(v)));
}

export function configuration(env, { allowHTTPVerifier = false } = {}) {
  const model = resolveSetting("DENSE_MEM_EVAL_MODEL", [env.DENSE_MEM_EVAL_MODEL], (v) => /^[A-Za-z0-9@][A-Za-z0-9_./:-]{0,127}$/.test(v) && !v.includes("://"));
  const context = resolveSetting("DENSE_MEM_EVAL_CONTEXT_WINDOW_TOKENS", [env.DENSE_MEM_EVAL_CONTEXT_WINDOW_TOKENS], (v) => /^[1-9][0-9]*$/.test(v) && Number.isSafeInteger(Number(v)) && Number(v) >= 16384);
  const providerURL = (value, allowHTTP = false) => {
    try {
      const url = new URL(value);
      const schemeAllowed = url.protocol === "https:" || (allowHTTP && url.protocol === "http:");
      return schemeAllowed && !url.username && !url.password && !url.search && !url.hash;
    } catch { return false; }
  };
  const verifier = resolveSetting("DENSE_MEM_EVAL_VERIFIER_URL", [env.DENSE_MEM_EVAL_VERIFIER_URL], (value) => providerURL(value, allowHTTPVerifier));
  const embedding = resolveSetting("DENSE_MEM_EVAL_EMBED_URL", [env.DENSE_MEM_EVAL_EMBED_URL], (value) => providerURL(value) && /^https:\/\/api\.openai\.com\/v1\/?$/.test(value));
  for (const key of ["DENSE_MEM_EVAL_API_KEY", "DENSE_MEM_EVAL_EMBED_API_KEY"]) resolveSetting(key, [env[key]], (v) => v.length > 0 && !/[\r\n]/.test(v));
  if (env.WORKFLOW_EMBEDDING_MODEL !== "text-embedding-3-small" || env.WORKFLOW_EMBEDDING_DIMENSIONS !== "1536") throw new Error("Workflow embedding pins are invalid");
  return { model, context: Number(context), verifier, embedding };
}

export const sha256 = (bytes) => createHash("sha256").update(bytes).digest("hex");

export function registryMatrix(registry) {
  if (registry.version !== 1 || registry.revision !== "5ec05b38deecc3318bb432c69865959c56058990" || !registry.datasets?.length) throw new Error("Invalid public dataset registry");
  const ids = new Set();
  for (const dataset of registry.datasets) {
    if (!/^[a-z0-9_]+$/.test(dataset.id) || ids.has(dataset.id)) throw new Error("Invalid or duplicate dataset registration");
    ids.add(dataset.id);
    for (const source of [dataset.corpus, dataset.questions]) {
      if (!/^[a-z0-9_.]+\.json$/.test(source.path) || !/^[a-f0-9]{64}$/.test(source.sha256) || !Number.isSafeInteger(source.rows) || source.rows < 1) throw new Error("Invalid source lock");
    }
  }
  return { dataset: [...ids] };
}

export function evaluationDatasets(registry, selection = "") {
  const { dataset: registered } = registryMatrix(registry);
  if (selection === "") return registry.datasets;
  let flags;
  try {
    flags = JSON.parse(selection);
  } catch {
    throw new Error("Dataset selection must be a JSON object of public dataset flags");
  }
  if (!flags || typeof flags !== "object" || Array.isArray(flags) ||
      Object.entries(flags).some(([id, enabled]) => !registered.includes(id) || typeof enabled !== "boolean")) {
    throw new Error("Dataset selection must name registered public datasets with boolean flags");
  }
  const selected = registry.datasets.filter(({ id }) => flags[id] === true);
  if (selected.length === 0) throw new Error("Dataset selection requires at least one public seed");
  return selected;
}

export function ownedResource(resource, runID) {
  if (resource?.Labels?.["io.dense-mem.eval.run"] !== runID) throw new Error("Cleanup ownership differs from this dataset job");
  return true;
}

function sourceMetrics(dataset, report, pass = "") {
  const expected = dataset.questions.rows;
  const { workflow_run_id: run, scoring_policy: scorer } = report.identity;
  const scope = {
    run: /^[1-9][0-9]{0,19}$/.test(String(run)) ? String(run) : undefined,
    dataset: ["hotpotqa", "2wikimultihopqa", "musique", "popqa", "nq_rear"].includes(dataset.id) ? dataset.id : undefined,
    scorer: ["initial-recall-canonical-sources-v1", "public-rag-em-f1-canonical-sources-v1", "public-rag-em-f1-canonical-sources-v2"].includes(scorer) ? scorer : undefined,
    expected,
  };
  const unavailable = reason => {
    console.warn("source_metric_summary", JSON.stringify({ ...scope, pass, reason }));
    return { unavailable: reason };
  };
  const rows = pass ? report.searches : report.scores;
  if (!Array.isArray(rows) || !scope.scorer || Boolean(pass) !== scorer.startsWith("initial-")) return unavailable("unsupported_format");
  const axes = pass ? [pass] : ["single", "multi_turn"];
  const groups = new Map(axes.map(axis => [axis, new Map()]));
  const ids = new Set(Array.from({ length: expected }, (_, i) => `${dataset.adapter}:${i}`));
  for (const row of rows) {
    const group = groups.get(pass || row?.policy);
    if (!group || !ids.has(row?.question_id) || (!pass && row.condition !== "off")) return unavailable("invalid_identity");
    if (group.has(row.question_id)) return unavailable("duplicate_observation");
    const values = [row.recall_at_1, row.recall_at_5, row.recall_at_10];
    if (typeof row.completed !== "boolean" || typeof row.degraded !== "boolean" ||
        typeof row.initial_sha256 !== "string" || !/^[a-f0-9]{64}$/.test(row.initial_sha256) ||
        (!pass && ![0, 1].includes(row.exact_match)) ||
        !values.every((v, i) => Number.isFinite(v) && v >= 0 && v <= 1 && (!i || values[i - 1] <= v))) {
      return unavailable("invalid_or_missing_fields");
    }
    group.set(row.question_id, row);
  }

  const result = {};
  if (!pass) {
    const pairs = { wins: 0, losses: 0, ties: 0, unpaired: expected };
    for (const [id, single] of groups.get("single")) {
      const multi = groups.get("multi_turn").get(id);
      if (!single.completed || !multi?.completed || single.initial_sha256 !== multi.initial_sha256) continue;
      const delta = multi.exact_match - single.exact_match;
      pairs[delta > 0 ? "wins" : delta < 0 ? "losses" : "ties"]++;
      pairs.unpaired--;
    }
    result.paired_em = pairs;
  }
  for (const [axis, group] of groups) {
    const observed = [...group.values()];
    const eligible = observed.filter(row => row.completed && (!pass || !row.degraded));
    const credited = pass ? eligible : observed;
    const counts = { expected, available: observed.length, failed: observed.length - eligible.length,
      missing: expected - observed.length, degraded: observed.filter(row => row.degraded).length };
    const metrics = { ...counts };
    for (const k of [1, 5, 10]) {
      const values = credited.map(row => row[`recall_at_${k}`]);
      const hits = values.filter(v => v > 0).length;
      const all = values.filter(v => v === 1).length;
      const recall_sum = values.reduce((sum, v) => sum + v, 0);
      metrics[`hit_at_${k}`] = hits / expected;
      metrics[`recall_at_${k}`] = recall_sum / expected;
      if (k > 1) metrics[`all_at_${k}`] = all / expected;
      console.info("source_metric_summary", JSON.stringify({ ...scope, axis, k, ...counts, hits, all, recall_sum, unpaired: result.paired_em?.unpaired }));
    }
    if (pass) return metrics;
    result[axis] = metrics;
  }
  return result;
}

// These pins are checked against the runner's answerInstruction in TestEndCampaignReport.
export const campaignPrompts = {
  previous_prompt: "4c39746206934cc87577648fb8ab3323293ff127d949a09ef1f2b407583c7cee",
  answers: "6da96d5a3090757fb4763f081830579e1eff0a04ab58f4405522529d7dfddbe2",
};

const hash = value => typeof value === "string" && /^[a-f0-9]{64}$/.test(value);
const count = value => Number.isSafeInteger(value) && value >= 0;
const ratio = value => Number.isFinite(value) && value >= 0 && value <= 1;

function campaignEvidence(report, stage, pinsHash, pin) {
  const id = report.identity;
  const fixture = stage === "fixtures";
  if (!campaignStages.includes(stage) || id.campaign_stage !== stage || !hash(pinsHash) || id.campaign_pins_sha256 !== pinsHash ||
      id.version !== 1 || !positive.test(id.pr_number) || !positive.test(id.workflow_run_id) ||
      !count(id.model_deadline_epoch) || !id.model_deadline_epoch || id.answer_workers !== 6 ||
      !Number.isFinite(report.elapsed_ms) || report.elapsed_ms < 0 ||
      !["ontology_off_scoring", "final_verification", "runtime_log_capture", "capture_sink_ms"].every(key =>
        Number.isFinite(report.timings_ms?.[key]) && report.timings_ms[key] >= 0) ||
      id.evaluation_phase !== (fixture ? "answers" : stage) ||
      id.model !== (fixture ? "fixture" : "dense-mem-testing") || id.context_window_tokens !== (fixture ? 300000 : 500000) ||
      id.embedding_model !== "text-embedding-3-small" || id.embedding_dimensions !== 1536 ||
      !hash(id.canonical_sha256) || (fixture ? !/^sha256:[0-9a-f]{64}$/.test(id.seed_image) : id.canonical_sha256 !== pin?.canonical_sha256) ||
      report.failure || report.capture_failure || report.model_verified_before_cutoff !== true ||
      report.capture_complete !== true || report.owned_cleanup !== true || report.native_measurements?.length !== 2) return false;
  return report.native_measurements.every(snapshot => {
    const search = snapshot.search, topics = snapshot.ontology;
    return snapshot.canonical_hash === id.canonical_sha256 && snapshot.foreign_sources === 0 && snapshot.foreign_work === 0 &&
      snapshot.active_batches === 0 && snapshot.active_preparations === 0 && snapshot.unreconciled_attempts === 0 &&
      !snapshot.provider_attempts?.length && topics?.enabled === false && topics.paused === true &&
      topics.active_work === 0 && topics.counts?.organized === 0 && search?.status === "converged" &&
      count(search.expected_documents) && search.expected_documents === search.current_documents && search.drifted_documents === 0 &&
      search.contract?.model === id.embedding_model && search.contract.dimensions === id.embedding_dimensions;
  });
}

const agrees = (a, b) => Number.isFinite(a) && Math.abs(a - b) < 1e-10;
const mean = (rows, key) => rows.reduce((sum, row) => sum + row[key], 0) / rows.length;

function readerAxisMatches(axis, rows) {
  const scores = rows.filter(r => r.policy === axis.policy);
  const totals = ["citations", "valid_citations", "provider_calls", "memory_calls", "usage_unavailable", "usage_unreconciled",
    "reported_input_tokens", "reported_output_tokens", "reported_total_tokens"];
  return axis.failed === 0 && axis.missing === 0 && axis.degraded_initial_searches === 0 && axis.observed === axis.expected &&
    totals.every(key => scores.reduce((sum, r) => sum + r[key], 0) === axis[key]) &&
    ["recall_at_1", "recall_at_5", "recall_at_10", "exact_match", "f1", "initial_supporting_text_coverage",
      "final_supporting_text_coverage", "cited_gold_source_coverage"].every(key => agrees(axis.mean?.[key], mean(scores, key)));
}

export function campaignReaderIdentity(id, stage) {
  const phase = stage === "fixtures" ? "answers" : stage;
  return id.campaign_stage === stage && id.evaluation_phase === phase && Object.hasOwn(campaignPrompts, phase) &&
    id.scoring_policy === "public-rag-em-f1-canonical-sources-v2" &&
    id.history_policy === "incremental-history-v1" && id.text_followup_policy === "unseen-text-v1" &&
    id.prompt_sha256 === campaignPrompts[phase];
}

export function campaignReaderInput(row) {
  return row.reader_input_version === "memory-calls-v1" && hash(row.initial_sha256) && hash(row.reader_input_sha256);
}

function completeReaderRows(report, metrics) {
  return campaignReaderIdentity(report.identity, report.identity.campaign_stage) && metrics.paired_em?.unpaired === 0 &&
    report.scores?.length === report.expected_answers && report.comparison_matrix.every(axis => readerAxisMatches(axis, report.scores)) &&
    report.scores.every(row => row.completed === true && row.degraded === false && campaignReaderInput(row) && [row.f1, row.initial_supporting_text_coverage, row.final_supporting_text_coverage, row.cited_gold_source_coverage].every(ratio) &&
      [row.answer_words, row.citations, row.valid_citations, row.provider_calls, row.memory_calls, row.usage_unavailable, row.usage_unreconciled,
        row.reported_input_tokens, row.reported_output_tokens, row.reported_total_tokens].every(count) &&
      row.memory_calls >= 1 && row.memory_calls <= (row.policy === "single" ? 1 : 8) && row.provider_calls >= 1 &&
      row.valid_citations <= row.citations && row.usage_unavailable + row.usage_unreconciled <= row.provider_calls &&
      Number.isFinite(row.full_ms) && row.full_ms >= 0);
}

export function aggregate(registry, reports, { runID, source, image, registryHash, answerWorkers, pins, phase, pr, stage, pinsHash }) {
  const configs = new Set();
  const datasets = registry.datasets.map(dataset => {
    const { id, questions, corpus } = dataset;
    const expected = questions.rows * 2;
    const unavailable = (reason) => ({ dataset: id, expected, completed: 0, complete: false, unavailable: reason });
    if (pins && !pins[id]?.image) return unavailable(pins[id]?.failure || "seed pin missing");
    const matches = reports.filter((report) => report.identity?.dataset === id);
    if (matches.length !== 1) return unavailable(matches.length ? "duplicate reports" : "missing or timed-out dataset");
    const report = matches[0];
    const identity = report.identity;
    if (identity.condition !== "off" || identity.run_id !== `${runID}-${id}-off` ||
        String(identity.workflow_run_id) !== String(runID) || identity.source_revision !== source ||
        identity.image !== image || identity.registry_sha256 !== registryHash ||
        identity.answer_workers !== answerWorkers || (pins && identity.seed_image !== pins[id].image)) {
      return unavailable("report identity differs from the planned dataset");
    }
    if (identity.retrieval_pass || (identity.evaluation_phase || "answers") !== (phase || "answers") ||
        (pr && (identity.pr_number !== pr || !/^[a-f0-9]{64}$/.test(identity.prompt_sha256 || "")))) {
      return unavailable("answer phase, PR or prompt identity mismatch");
    }
    const matrix = report.comparison_matrix;
    if (report.expected_answers !== expected || report.corpus_rows !== corpus.rows ||
        !Array.isArray(matrix) || matrix.length !== 2 ||
        !["single", "multi_turn"].every((policy) => matrix.some((axis) => axis?.policy === policy && axis.condition === "off" &&
          axis.expected === questions.rows && Number.isSafeInteger(axis.completed) && axis.completed >= 0 && axis.completed <= axis.expected)) ||
        report.completed_answers !== matrix.reduce((sum, axis) => sum + axis.completed, 0)) {
      return unavailable("invalid report denominator or scoring policies");
    }
    const verified = report.capture_complete === true && report.model_verified_before_cutoff === true &&
      report.owned_cleanup === true && report.restored_rows === corpus.rows &&
      /^[a-f0-9]{64}$/.test(identity.canonical_sha256 || "");
    const scored = report.completed_answers === expected;
    const metrics = sourceMetrics(dataset, report);
    const complete = report.complete === true && verified && scored && (stage
      ? campaignEvidence(report, stage, pinsHash, pins?.[id]) && completeReaderRows(report, metrics)
      : !identity.campaign_stage);
    let failure = report.failure || "";
    if (!complete && !failure) {
      if (!verified) failure = "verification, capture or cleanup incomplete";
      else if (!scored) failure = "policy answers failed or missing";
      else failure = "terminal report incomplete";
    }
    configs.add(JSON.stringify([identity.model, identity.embedding_model, identity.embedding_dimensions, identity.context_window_tokens, identity.scoring_policy, identity.prompt_sha256]));
    return {
      dataset: id, expected, completed: report.completed_answers, complete, identity, matrix, source_metrics: metrics,
      timings_ms: report.timings_ms, server_usage: report.server_usage, owned_cleanup: report.owned_cleanup,
      capture_failure: report.capture_failure, failure,
    };
  });
  return {
    condition: "off",
    complete: datasets.every((row) => row.complete) && configs.size === 1 && (!stage || reports.length === datasets.length),
    expected_answers: datasets.reduce((sum, row) => sum + row.expected, 0),
    completed_answers: datasets.reduce((sum, row) => sum + row.completed, 0),
    datasets,
    failure: configs.size > 1 ? "datasets used different scoring settings" : "",
  };
}

const profiles = ["b", "l", "overlap", "default", "legacy", "e", "le", "ler"];
export const retrievalPasses = Object.freeze([
  ...profiles.map(p => `${p}-live-1`),
  ...profiles.slice(0, 4).reverse().map(p => `${p}-live-2`),
  ...[1, 2].flatMap(n => profiles.map(p => `${p}-fixed-${n}`)),
]);

function validSearchRows(rows, dataset) {
  if (!Array.isArray(rows) || rows.length !== dataset.questions.rows) return false;
  const expected = new Set(rows.map((_, index) => `${dataset.adapter}:${index}`));
  return rows.every(row => expected.delete(row.question_id) && row.completed === true && row.degraded === false &&
    /^[a-f0-9]{64}$/.test(row.initial_sha256) && Number.isFinite(row.elapsed_ms) && row.elapsed_ms >= 0 &&
    [row.recall_at_1, row.recall_at_5, row.recall_at_10, row.initial_supporting_text_coverage].every(x => Number.isFinite(x) && x >= 0 && x <= 1) &&
    row.recall_at_1 <= row.recall_at_5 && row.recall_at_5 <= row.recall_at_10);
}

export function aggregateRetrieval(datasets, reports, { runID, source, image, registryHash, answerWorkers, pins, pr, stage, pinsHash }) {
  const passes = [];
  const failures = [];
  for (const dataset of datasets) {
    const { id, questions, corpus } = dataset;
    const byPass = new Map();
    const settings = new Set();
    for (const pass of retrievalPasses) {
      const matches = reports.filter(r => r.identity?.dataset === id && r.identity.retrieval_pass === pass);
      const report = matches.length === 1 ? matches[0] : null;
      const ident = report?.identity;
      const summary = report?.search_summary;
      const validIdentity = Boolean(ident && ident.run_id === `${runID}-${id}-off-${pass}` && ident.workflow_run_id === runID &&
        ident.evaluation_phase === "retrieval" && ident.pr_number === pr && ident.condition === "off" &&
        ident.source_revision === source && ident.registry_sha256 === registryHash && ident.image === image &&
        ident.answer_workers === answerWorkers && ident.seed_image && ident.seed_image === pins?.[id]?.image &&
        ident.scoring_policy === "initial-recall-canonical-sources-v1" && !ident.prompt_sha256 &&
        /^[a-f0-9]{64}$/.test(ident.canonical_sha256) && ident.embedding_model === "text-embedding-3-small" &&
        ident.embedding_dimensions === 1536 && ident.model === "dense-mem-testing" && ident.context_window_tokens === 500000 && report.corpus_rows === corpus.rows &&
        report.expected_searches === questions.rows && report.expected_answers === 0);
      const complete = Boolean(validIdentity &&
        report.model_verified_before_cutoff && report.capture_complete && !report.capture_failure && report.owned_cleanup &&
        report.restored_rows === corpus.rows && report.complete === true &&
        !report.comparison_matrix?.length &&
        report.retrieval_counters?.recall_timing === questions.rows && report.retrieval_counters?.recall_embedding_time === questions.rows &&
        report.retrieval_counters?.sql_statements > 0 && summary?.completed === questions.rows && summary.missing === 0 && summary.failed === 0 && summary.degraded === 0 &&
        validSearchRows(report.searches, dataset) && (stage
          ? campaignEvidence(report, stage, pinsHash, pins[id]) && report.retrieval_counters["stage_v1.questions"] === questions.rows &&
            ["recall_at_1", "recall_at_5", "recall_at_10", "initial_supporting_text_coverage"].every(key =>
              agrees(summary[key], mean(report.searches, key))) &&
            [5, 10].every(k => agrees(summary["all_support_at_" + k], report.searches.filter(r => r["recall_at_" + k] === 1).length / questions.rows))
          : !ident.campaign_stage));
      const item = { dataset: id, pass, expected: questions.rows, complete, identity: ident, summary, failure: report?.failure,
        source_metrics: validIdentity ? sourceMetrics(dataset, report, pass) : { unavailable: "invalid_identity" },
        counters: report?.retrieval_counters,
        server_usage: pass.includes("-live-") ? report?.server_usage : undefined, timings_ms: report?.timings_ms };
      passes.push(item);
      if (!complete) { failures.push(`${id}/${pass}: missing, invalid or incomplete`); continue; }
      settings.add(ident.canonical_sha256);
      byPass.set(pass, new Map(report.searches.map(row => [row.question_id, row])));
    }
    if (settings.size !== 1) failures.push(`${id}: inconsistent canonical state`);
    for (const item of passes.filter(p => p.dataset === id && p.complete)) {
      const [name, kind, ordinal] = item.pass.split("-");
      const rows = byPass.get(item.pass);
      const reference = byPass.get(`b-${kind}-${ordinal}`);
      if (reference) {
        let wins = 0, losses = 0;
        for (const [key, row] of rows) {
          const delta = row.recall_at_5 - reference.get(key).recall_at_5;
          if (delta > 0) wins++;
          if (delta < 0) losses++;
        }
        item.paired_r5 = { wins, losses, ties: rows.size - wins - losses };
      }
      if (stage && ["e", "le"].includes(name)) {
        const control = (name === "e" ? "b" : "l") + "-" + kind + "-" + ordinal;
        const baseline = byPass.get(control);
        if (baseline) {
          const expansion = { control, wins: 0, losses: 0, ties: 0 };
          for (const [key, row] of rows) {
            const delta = row.recall_at_5 - baseline.get(key).recall_at_5;
            expansion[delta > 0 ? "wins" : delta < 0 ? "losses" : "ties"]++;
          }
          item.expansion_r5 = expansion;
        }
      }
      if (kind !== "fixed") continue;
      const prior = byPass.get(`${name === "overlap" ? "l" : name}-fixed-1`);
      const stable = (row) => [row.initial_sha256, row.recall_at_1, row.recall_at_5, row.recall_at_10, row.initial_supporting_text_coverage];
      const differences = prior && [...rows].filter(([key, row]) => JSON.stringify(stable(row)) !== JSON.stringify(stable(prior.get(key))));
      if (stage) {
        item.parity = { reference: `${name === "overlap" ? "l" : name}-fixed-1`, compared: prior ? rows.size : 0,
          mismatches: differences?.length, first_question: differences?.[0]?.[0] };
      }
      if (!prior || differences.length) {
        failures.push(`${id}/${item.pass}: fixed vector ordering or score mismatch`);
        item.complete = false;
      }
    }
  }
  if (reports.length !== passes.length) failures.push("Unexpected retrieval report count");
  return { evaluation_phase: "retrieval", complete: passes.length > 0 && failures.length === 0, full_public_campaign: false, passes, failures };
}
