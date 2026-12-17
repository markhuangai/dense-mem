import { createHash } from "node:crypto";
import imagePolicy from "./image-release-policy.cjs";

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

const readers = ["single", "multi_turn"];
const isHash = value => typeof value === "string" && /^[a-f0-9]{64}$/.test(value);
const fraction = value => Number.isFinite(value) && value >= 0 && value <= 1;

export function splitManifest(datasets) {
  return { version: 1, recall_trial: "split", cells: datasets.flatMap(({ id }) =>
    readers.map(reader_policy => ({ dataset: id, strategy: "ordinary", reader_policy }))) };
}

export function validSourceMembership(value) {
  if (value?.version !== 1 || !isHash(value.ordinal_sha256) ||
      !Number.isSafeInteger(value.gold_count) || value.gold_count < 1 || value.gold_count > 16384) return false;
  const words = Math.ceil(value.gold_count / 32);
  const valid = bits => Array.isArray(bits) && bits.length === words &&
    bits.every(word => Number.isSafeInteger(word) && word >= 0 && word <= 0xffffffff) &&
    bits.at(-1) < 2 ** (value.gold_count % 32 || 32);
  return valid(value.candidate_union) && valid(value.returned_top10) &&
    value.returned_top10.every((word, index) => (word & ~value.candidate_union[index]) === 0);
}

const serverIntervals = ["sql_only", "provider_only", "overlap", "application", "queue", "backoff", "residual"];
const serverStages = [...serverIntervals, "embedding_http", "assessment_http", "rerank_http", "fusion", "selection", "space_merge"];
const readerStages = ["reader_http", "reader_queue", "reader_backoff"];
const count = value => Number.isSafeInteger(value) && value >= 0;

function trialMetrics(observed, eligible, expected) {
  if (!observed.length) return {};
  const valid = observed.reduce((sum, row) => sum + row.valid_citations, 0);
  const citations = observed.reduce((sum, row) => sum + row.citations, 0);
  const failed = observed.filter(row => !row.completed);
  const metrics = {
    em_with_all_gold_quotes: eligible.filter(row => row.exact_match === 1 && row.cited_gold_source_coverage === 1).length / expected,
    valid_quote_rate: citations > 0 ? valid / citations : null,
    total_time_to_failure_ms: failed.length ? failed.reduce((sum, row) => sum + row.full_ms, 0) : null,
  };
  if (!observed.every(row => validSplitTiming(row))) return metrics;
  const timings = observed.map(row => row.timing);
  const calls = timings.flatMap(timing => timing.calls);
  const totals = (rows, keys) => Object.fromEntries(keys.map(key => [key, rows.reduce((sum, row) => sum + row[key + "_us"], 0)]));
  metrics.server_provider_attempts = calls.reduce((sum, call) => sum + call.provider_attempts, 0);
  metrics.reader_retries = timings.reduce((sum, row) => sum + row.reader_retries, 0);
  metrics.reader_timeouts = timings.reduce((sum, row) => sum + row.reader_timeouts, 0);
  metrics.timing_us = { ...totals(calls, serverStages), ...totals(timings, readerStages) };
  return metrics;
}

function sourceMetrics(dataset, report, pass = "", split = false) {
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
  const axes = pass ? [pass] : readers;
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
    if (split) Object.assign(pairs, { mismatched: 0, unavailable: 0 });
    let ordinalConflicts = 0;
    for (const [id, single] of groups.get("single")) {
      const multi = groups.get("multi_turn").get(id);
      if (!single.completed || !multi?.completed) continue;
      if (split) {
        const a = single.membership, b = multi.membership;
        const invalid = (a !== undefined && !validSourceMembership(a)) || (b !== undefined && !validSourceMembership(b));
        const incompatible = a && b && (a.ordinal_sha256 !== b.ordinal_sha256 || a.gold_count !== b.gold_count);
        if (invalid || incompatible) ordinalConflicts++;
        if (!a || !b || invalid || incompatible) {
          pairs.unavailable++;
          continue;
        }
        if (![single, multi].every(row => row.first_reader_version === "first-reader-v1" && isHash(row.first_reader_sha256))) {
          pairs.unavailable++;
          continue;
        }
        if (single.first_reader_sha256 !== multi.first_reader_sha256) {
          pairs.mismatched++;
          continue;
        }
      } else if (single.initial_sha256 !== multi.initial_sha256) continue;
      const delta = multi.exact_match - single.exact_match;
      pairs[delta > 0 ? "wins" : delta < 0 ? "losses" : "ties"]++;
      pairs.unpaired--;
    }
    result.paired_em = pairs;
    if (ordinalConflicts) {
      result.incompatible_source_ordinals = ordinalConflicts;
      console.warn("source_metric_summary", JSON.stringify({ ...scope, reason: "incompatible_source_ordinals", pairs: ordinalConflicts }));
    }
  }
  for (const [axis, group] of groups) {
    const observed = [...group.values()];
    const eligible = observed.filter(row => row.completed && (!pass || !row.degraded));
    const credited = pass ? eligible : observed;
    const counts = { expected, available: observed.length, failed: observed.length - eligible.length,
      missing: expected - observed.length, degraded: observed.filter(row => row.degraded).length };
    if (split && observed.length === 0) {
      result[axis] = counts;
      continue;
    }
    const metrics = split ? { ...counts, ...trialMetrics(observed, eligible, expected) } : { ...counts };
    for (const k of [1, 5, 10]) {
      const values = credited.map(row => row[`recall_at_${k}`]);
      const hits = values.filter(v => v > 0).length;
      const all = values.filter(v => v === 1).length;
      const recall_sum = values.reduce((sum, v) => sum + v, 0);
      metrics[`hit_at_${k}`] = hits / expected;
      metrics[`recall_at_${k}`] = recall_sum / expected;
      if (split || k > 1) metrics[`all_at_${k}`] = all / expected;
      console.info("source_metric_summary", JSON.stringify({ ...scope, axis, k, ...counts, hits, all, recall_sum, unpaired: result.paired_em?.unpaired }));
    }
    if (pass) return metrics;
    result[axis] = metrics;
  }
  return result;
}

export function aggregate(registry, reports, { runID, source, image, registryHash, answerWorkers, pins, pr }) {
  const configs = new Set();
  const datasets = registry.datasets.map(dataset => {
    const { id, questions, corpus } = dataset;
    const expected = questions.rows * 2;
    const unavailable = (reason) => ({ dataset: id, expected, completed: null, complete: false, unavailable: reason });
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
    if (identity.recall_trial || identity.reader_policy || identity.retrieval_pass || identity.evaluation_phase !== "answers" ||
        (identity.pr_number || "") !== (pr || "") || !/^[a-f0-9]{64}$/.test(identity.prompt_sha256 || "")) {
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
    const verified = report.capture_complete === true && !report.capture_failure && report.model_verified_before_cutoff === true &&
      report.owned_cleanup === true && report.restored_rows === corpus.rows &&
      /^[a-f0-9]{64}$/.test(identity.canonical_sha256 || "");
    const scored = report.completed_answers === expected;
    const metrics = sourceMetrics(dataset, report);
    const complete = report.complete === true && !report.failure && verified && scored && metrics.paired_em?.unpaired === 0;
    let failure = report.failure || "";
    if (!complete && !failure) {
      if (!verified) failure = "verification, capture or cleanup incomplete";
      else if (!scored) failure = "policy answers failed or missing";
      else if (metrics.paired_em?.unpaired !== 0) failure = "missing or inconsistent current answer rows";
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
    workflow_run_id: runID, source_revision: source, image, answer_workers: answerWorkers,
    condition: "off",
    complete: datasets.every((row) => row.complete) && configs.size === 1,
    expected_answers: datasets.reduce((sum, row) => sum + row.expected, 0),
    completed_answers: datasets.some(row => row.completed !== null) ?
      datasets.reduce((sum, row) => sum + (row.completed ?? 0), 0) : null,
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

export function aggregateRetrieval(datasets, reports, { runID, source, image, registryHash, answerWorkers, pins, pr }) {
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
        !ident.recall_trial && !ident.reader_policy && ident.evaluation_phase === "retrieval" && ident.pr_number === pr && ident.condition === "off" &&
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
        validSearchRows(report.searches, dataset));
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
      if (kind !== "fixed") continue;
      const prior = byPass.get(`${name === "overlap" ? "l" : name}-fixed-1`);
      const stable = (row) => [row.initial_sha256, row.recall_at_1, row.recall_at_5, row.recall_at_10, row.initial_supporting_text_coverage];
      if (!prior || [...rows].some(([key, row]) => JSON.stringify(stable(row)) !== JSON.stringify(stable(prior.get(key))))) {
        failures.push(`${id}/${item.pass}: fixed vector ordering or score mismatch`);
        item.complete = false;
      }
    }
  }
  if (reports.length !== passes.length) failures.push("Unexpected retrieval report count");
  return { evaluation_phase: "retrieval", complete: passes.length > 0 && failures.length === 0, full_public_campaign: false, passes, failures };
}

// Mirror the bounds and elapsed-time reconciliation in evalharness.TrialTiming.Validate.
function validSplitCallTiming(call, index, initialMS) {
  if ((call?.tool !== "recall_memory" && (index === 0 || call?.tool !== "trace_memory")) ||
      typeof call.successful !== "boolean" || !count(call.client_us) || !count(call.server_us) ||
      call.server_us > 6 * 60 * 60 * 1_000_000 ||
      (index === 0 && Math.abs(call.client_us - initialMS * 1000) > 1) ||
      !count(call.statements) || call.statements > 256 || (call.successful && call.statements === 0) ||
      !count(call.provider_attempts) || call.provider_attempts > 64 ||
      !serverStages.every(key => count(call[key + "_us"]) && call[key + "_us"] <= call.server_us) ||
      serverIntervals.reduce((sum, key) => sum + call[key + "_us"], 0) !== call.server_us) return false;
  const { embedding_http_us: embedding, assessment_http_us: assessment, rerank_http_us: rerank } = call;
  const provider = call.provider_only_us + call.overlap_us;
  const http = embedding + assessment + rerank;
  return Math.max(embedding, assessment, rerank) <= provider && provider <= http &&
    (call.provider_attempts > 0 || http === 0) && (call.statements > 0 || call.sql_only_us + call.overlap_us === 0);
}

function validSplitTiming(row) {
  const t = row.timing;
  const elapsedUS = Math.trunc(row.elapsed_ms * 1000);
  return t?.version === 1 && Number.isFinite(row.elapsed_ms) && row.elapsed_ms >= 0 && count(elapsedUS) &&
    Number.isFinite(row.initial_ms) && row.initial_ms >= 0 &&
    count(t.reader_attempts) && t.reader_attempts === row.provider_calls &&
    count(t.reader_retries) && t.reader_retries <= t.reader_attempts &&
    count(t.reader_timeouts) && t.reader_timeouts <= t.reader_attempts &&
    readerStages.every(stage => count(t[stage + "_us"])) &&
    readerStages.reduce((sum, stage) => sum + t[stage + "_us"], 0) <= elapsedUS &&
    Array.isArray(t.calls) && t.calls.length === row.memory_calls && t.calls.length > 0 && t.calls.length <= 8 &&
    t.calls.every((call, i) => validSplitCallTiming(call, i, row.initial_ms));
}

export function validWeightReplay(row) {
  const value = row.weight_replay;
  if (row.policy !== "single") return value === undefined;
  if (value?.version !== 1 || !validSourceMembership(row.membership)) return false;
  if (value.excluded !== undefined) {
    return Object.keys(value).length === 2 && ["multiple_spaces", "reranking", "organization", "unsupported_branch",
      "incomplete_default", "missing_hydration"].includes(value.excluded);
  }
  if (!count(value.query_group) || value.query_group < 1 || value.query_group > 1000 ||
      (value.rare_name !== undefined && typeof value.rare_name !== "boolean") ||
      Object.keys(value).some(key => !["version", "query_group", "rare_name", "arms"].includes(key)) ||
      !value.arms || Object.keys(value.arms).length !== 4) return false;
  for (const name of ["reduced", "full", "zero", "removed"]) {
    const arm = value.arms[name];
    if (!arm || Object.keys(arm).length !== 3 || !Array.isArray(arm.recall) || arm.recall.length !== 3 ||
        !arm.recall.every(fraction) || !fraction(arm.text) ||
        !validSourceMembership({ ...row.membership, returned_top10: arm.returned })) return false;
    const [one, five, ten] = arm.recall;
    const n = row.membership.gold_count;
    let hits = 0;
    for (let word of arm.returned) while (word) { word &= word - 1; hits++; }
    if (one > five || five > ten || hits > 10 || hits / n !== ten ||
        [one, five].some((r, i) => Math.round(r*n) / n !== r || Math.round(r*n) > [1,5][i])) return false;
    if (name === "reduced" && (one !== row.recall_at_1 || five !== row.recall_at_5 || ten !== row.recall_at_10 ||
        arm.text !== row.initial_supporting_text_coverage || arm.returned.some((bits, i) => bits !== row.membership.returned_top10[i]))) return false;
  }
  return true;
}

function validSplitScore(row) {
  if (!validWeightReplay(row) || !validSourceMembership(row.membership) || row.reader_input_version !== "memory-calls-v1" ||
      !isHash(row.reader_input_sha256) || row.degraded || !validSplitTiming(row) ||
      !row.timing.calls[0].successful ||
      !count(row.citations) || !count(row.valid_citations) || row.valid_citations > row.citations ||
      ![row.f1, row.cited_gold_source_coverage, row.initial_supporting_text_coverage, row.final_supporting_text_coverage].every(fraction)) return false;
  let hits = 0;
  for (let word of row.membership.returned_top10) {
    while (word) { word &= word - 1; hits++; }
  }
  return hits <= 10 && hits / row.membership.gold_count === row.recall_at_10 &&
    row.all_support_retrieved === (hits === row.membership.gold_count);
}

function validSplitSummary(timing, scores) {
  if (timing?.version !== "split-timing-v1" || !scores.every(validSplitTiming)) return false;
  const recalled = scores.filter(row => row.timing.calls[0].successful && !row.degraded);
  const values = {
    initial_search: recalled.map(row => row.timing.calls[0].server_us / 1000),
    returned_recall: recalled.map(row => row.initial_ms),
    time_to_answer: scores.filter(row => row.completed).map(row => row.full_ms),
  };
  return Object.entries(values).every(([name, times]) => {
    const group = timing[name];
    if (times.length === 0) return group === undefined;
    if (!group || !times.every(ms => Number.isFinite(ms) && ms >= 0)) return false;
    times.sort((a, b) => a - b);
    return [50, 95, 99].every(p => group[`p${p}_ms`] === times[Math.ceil(times.length * p / 100) - 1]);
  });
}

function validSplitAxisMetrics(axis, scores) {
  const all = scores.filter(row => row.all_support_retrieved === true).length;
  return scores.every(row => typeof row.all_support_retrieved === "boolean") &&
    axis.all_support_recovery_rate === all / axis.expected &&
    ["recall_at_1", "recall_at_5", "recall_at_10", "initial_supporting_text_coverage", "final_supporting_text_coverage",
      "exact_match", "f1", "cited_gold_source_coverage"].every(key =>
      fraction(axis.mean?.[key]) && Math.abs(axis.mean[key] - scores.reduce((sum, row) => sum + row[key], 0) / axis.expected) < 1e-10);
}

function validSplitAxis(axis, scores) {
  return axis.failed === 0 && axis.missing === 0 && axis.observed === axis.expected &&
    axis.completed === axis.expected && scores.length === axis.expected &&
    scores.every(row => row.completed && validSplitScore(row)) && validSplitAxisMetrics(axis, scores);
}

const splitSeedFailures = [
  "published_seed_missing", "registry_lookup_failed", "seed_extraction_failed", "seed_verification_failed",
  "seed_file_missing", "seed_metadata_invalid_json", "ontology_preparation_present",
  "seed_admission_incompatible", "seed_dump_checksum_mismatch", "seed_fingerprint_missing",
  "seed_format_incompatible", "seed_generation_invalid", "seed_identity_incompatible",
  "seed_mapping_checksum_mismatch", "seed_runtime_incompatible", "seed_scope_incomplete",
];

function splitSeedFailure(pin) {
  if (pin?.image) return undefined;
  return splitSeedFailures.find(reason => reason === pin?.failure) || "seed pin missing";
}

function splitCell(dataset, policy, reports, plan) {
  const { id, corpus, questions: { rows: expected } } = dataset;
  const pin = plan.pins?.[id];
  const run = `${plan.runID}-${id}-off-${policy}`;
  const matches = reports.filter(report => report.identity?.dataset === id && report.identity?.reader_policy === policy);
  const invalid = (reason, verified = {}) => {
    const actual = matches[0];
    // Keep run identifiers in the verified artifact, not workflow console output.
    const observed = actual?.identity?.run_id;
    const runIdentity = observed === run ? "matches" : typeof observed === "string" ? "mismatches" : "unavailable";
    const action = !matches.length && splitSeedFailure(pin)
      ? "Inspect the seed pinning step; do not use as a complete trial"
      : "Inspect the attempt, cell result, capture and owned cleanup; do not use as a complete trial";
    console.error("eval_cell_invalid", JSON.stringify({ dataset: id, reader_policy: policy, reports: matches.length, reason,
      run_identity: runIdentity,
      expected_attempt: 1, observed_attempt: count(actual?.identity?.run_attempt) ? actual.identity.run_attempt : null,
      capture_complete: actual?.capture_complete === true, owned_cleanup: actual?.owned_cleanup === true,
      action }));
    return { reader_policy: policy, expected, completed: null, ...verified, complete: false, failure: reason };
  };
  if (matches.length === 0) return invalid(splitSeedFailure(pin) || "missing or timed-out reader");
  if (matches.length > 1) return invalid("duplicate reports");
  const report = matches[0], identity = report.identity;
  if (report.transfer_mismatch) return invalid("artifact directory or cleanup digest mismatch");
  if (identity.version !== 2 || identity.recall_trial !== "split" || identity.run_id !== run ||
      identity.run_attempt !== 1 || identity.workflow_run_id !== plan.runID ||
      identity.pr_number !== plan.pr || identity.source_revision !== plan.source ||
      identity.source_repository !== plan.repository || identity.base_revision !== plan.base ||
      identity.image !== plan.image || identity.registry_sha256 !== plan.registryHash ||
      identity.manifest_sha256 !== plan.manifestHash || identity.seed_version !== plan.seedVersion ||
      !pin?.image || identity.seed_image !== pin.image || !isHash(pin.mapping_sha256) || !isHash(pin.canonical_sha256) ||
      identity.mapping_sha256 !== pin.mapping_sha256 || identity.canonical_sha256 !== pin.canonical_sha256 ||
      identity.condition !== "off" || identity.evaluation_phase !== "answers" || identity.retrieval_pass ||
      identity.retrieval_strategy !== "ordinary" || identity.answer_workers !== 6 ||
      identity.model !== "dense-mem-testing" || identity.context_window_tokens !== 500000 ||
      identity.embedding_model !== "text-embedding-3-small" || identity.embedding_dimensions !== 1536 ||
      identity.scoring_policy !== "public-rag-em-f1-canonical-sources-v2" || !isHash(identity.prompt_sha256) ||
      identity.history_policy !== "incremental-history-v1" || identity.text_followup_policy !== "unseen-text-v1") {
    return invalid("stale or mismatched reader identity");
  }
  const axis = report.comparison_matrix?.[0];
  const ids = new Set(Array.from({ length: expected }, (_, index) => `${dataset.adapter}:${index}`));
  if (!Array.isArray(report.comparison_matrix) || report.comparison_matrix.length !== 1 ||
      axis?.policy !== policy || axis.condition !== "off" || axis.expected !== expected ||
      report.expected_answers !== expected || report.corpus_rows !== corpus.rows ||
      !Array.isArray(report.scores) || report.scores.some(row => row?.policy !== policy || !ids.delete(row.question_id)) ||
      axis.completed !== report.completed_answers || axis.completed !== report.scores.filter(row => row.completed === true).length) {
    return invalid("invalid reader denominator or scores");
  }
  const verifiedSummary = validSplitSummary(report.successful_timings, report.scores);
  const cell = { reader_policy: policy, identity, expected, completed: axis.completed,
    timings_ms: report.timings_ms, successful_timings: verifiedSummary ? report.successful_timings : undefined,
    server_usage: report.server_usage, owned_cleanup: report.owned_cleanup,
    scores_sha256: report.scores_sha256, cleanup_sha256: report.cleanup_sha256 };
  if (report.complete !== true || report.failure || report.capture_complete !== true || report.capture_failure ||
      report.model_verified_before_cutoff !== true || report.restored_rows !== corpus.rows ||
      report.owned_cleanup !== true || !isHash(report.scores_sha256) || !isHash(report.cleanup_sha256) ||
      !verifiedSummary || !validSplitAxis(axis, report.scores)) {
    return invalid("incomplete scores, evidence, capture or cleanup", cell);
  }
  return { ...cell, complete: true };
}

export function aggregateSplit(registry, reports, plan) {
  const prompts = new Set();
  const datasets = registry.datasets.map(dataset => {
    const cells = readers.map(policy => splitCell(dataset, policy, reports, plan));
    const admitted = cells.filter(cell => cell.identity).map(cell => reports.find(report => report.identity === cell.identity));
    const identity = admitted[0]?.identity;
    for (const report of admitted) prompts.add(report.identity.prompt_sha256);
    const source_metrics = identity ? sourceMetrics(dataset, { identity, scores: admitted.flatMap(r => r.scores) }, "", true) : {};
    const complete = cells.every(cell => cell.complete) && !source_metrics.incompatible_source_ordinals && readers.every(reader =>
      source_metrics[reader]?.available === dataset.questions.rows && source_metrics[reader].failed === 0);
    const row = { dataset: dataset.id, expected: dataset.questions.rows * 2,
      unavailable: identity ? undefined : splitSeedFailure(plan.pins?.[dataset.id]) || "no verified reader cell",
      completed: admitted.length ? admitted.reduce((sum, report) => sum + report.completed_answers, 0) : null,
      complete, identity, cells, matrix: admitted.map(r => {
        const [axis] = r.comparison_matrix;
        return validSplitAxisMetrics(axis, r.scores) ? axis : {
          policy: axis.policy, expected: axis.expected, completed: axis.completed, failed: axis.failed, missing: axis.missing,
        };
      }), source_metrics,
      owned_cleanup: cells.every(cell => cell.owned_cleanup), failure: complete ? "" : "missing or invalid reader evidence" };
    console.info("eval_dataset_outcome", JSON.stringify({ dataset: row.dataset, expected: row.expected,
      completed: row.completed, complete: row.complete }));
    return row;
  });
  const expected = splitManifest(registry.datasets);
  const publicIDs = ["hotpotqa", "musique", "2wikimultihopqa", "nq_rear", "popqa"];
  const complete = registry.datasets.length === publicIDs.length &&
    publicIDs.every(id => registry.datasets.some(dataset => dataset.id === id && dataset.questions.rows === 1000)) &&
    plan.manifestHash === sha256(JSON.stringify(expected)) && plan.answerWorkers === 6 && prompts.size === 1 &&
    reports.length === expected.cells.length && datasets.every(row => row.complete);
  return { workflow_run_id: plan.runID, run_attempt: 1, source_revision: plan.source, source_repository: plan.repository,
    base_revision: plan.base, pr_number: plan.pr, image: plan.image, answer_workers: plan.answerWorkers,
    registry_sha256: plan.registryHash, manifest_sha256: plan.manifestHash, seed_version: plan.seedVersion,
    recall_trial: "split", split_version: 1, full_public_campaign: false, split_complete: complete, complete,
    condition: "off", expected_answers: datasets.reduce((sum, row) => sum + row.expected, 0),
    completed_answers: datasets.some(row => row.completed !== null) ? datasets.reduce((sum, row) => sum + (row.completed ?? 0), 0) : null,
    datasets, failure: complete ? "" : "split manifest, settings or reader evidence incomplete" };
}
