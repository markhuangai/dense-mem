import { isDeepStrictEqual } from "node:util";
import { createHash } from "node:crypto";
import imagePolicy from "./image-release-policy.cjs";
import dispatch from "./evaluation-dispatch.cjs";

export function resolveEvaluationImage(reference, repository, inspected) {
  const decision = imagePolicy.validateProductionImageReference(reference, repository);
  if (!decision.valid) throw new Error(decision.reason);
  const labels = inspected.Config?.Labels || {};
  if (inspected.Os !== "linux" || inspected.Architecture !== "amd64" ||
      labels["org.opencontainers.image.variant"] !== "production" ||
      labels["org.opencontainers.image.source"] !== `https://github.com/${repository}` ||
      !/^[0-9a-f]{40}$/.test(labels["org.opencontainers.image.revision"] || "")) throw new Error("Evaluation requires a Linux amd64 Dense-Mem production image with source metadata");
  if (decision.repository === imagePolicy.previewImageName(repository)) {
    const number = labels["io.dense-mem.preview.pr"];
    const tag = reference.split("@")[0];
    if (!/^[1-9][0-9]*$/.test(number || "") || labels["io.dense-mem.preview.head"] !== labels["org.opencontainers.image.revision"] ||
        (tag !== decision.repository && tag !== decision.repository + ":test-" + number)) throw new Error("Preview identity differs from the selected image");
  }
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

function sourceQuestionIDs(dataset) {
  return Array.from({ length: dataset.questions.rows }, (_, i) => `${dataset.adapter}:${i}`);
}

// Rank original IDs only. Never shuffle by image, seed tag, run or worker.
export function scoringRoster(dataset, set) {
  if (set !== "full" && dataset.questions.rows !== 1000) throw new Error("Sampling requires a complete public pack");
  let ids = sourceQuestionIDs(dataset);
  if (set === "quick-100") {
    ids = ids.map((id, index) => ({ id, index, rank: sha256("dense-mem-quick-v1\n" + id) }))
      .sort((a, b) => a.rank < b.rank ? -1 : a.rank > b.rank ? 1 : a.index - b.index)
      .slice(0, 100).map(row => row.id);
  } else if (set === "smoke-10") {
    ids = ids.slice(0, 10);
  } else if (set !== "full") {
    throw new Error("Invalid scoring_set");
  }
  return { question_ids: ids, roster_sha256: goJSONHash(ids) };
}

export function ownedResource(resource, runID) {
  if (resource?.Labels?.["io.dense-mem.eval.run"] !== runID) throw new Error("Cleanup ownership differs from this dataset job");
  return true;
}

const readers = ["single", "multi_turn"];
const isHash = value => typeof value === "string" && /^[a-f0-9]{64}$/.test(value);
const fraction = value => Number.isFinite(value) && value >= 0 && value <= 1;

export function splitManifest(datasets, trial = "split") {
  if (!["split", "hop"].includes(trial)) throw new Error("Unknown independent Recall trial");
  if (new Set(datasets.map(row => row.id)).size !== datasets.length) throw new Error("Duplicate trial dataset");
  return { version: trial === "hop" ? 2 : 1, recall_trial: trial, cells: datasets.flatMap(({ id }) =>
    readers.map(reader_policy => ({ dataset: id, strategy: trial === "hop" && reader_policy === "single" ? "generation_hop" : "ordinary", reader_policy }))) };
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

function trialMetrics(observed, eligible, expected, cellIdentity) {
  if (!observed.length) return {};
  const valid = observed.reduce((sum, row) => sum + row.valid_citations, 0);
  const citations = observed.reduce((sum, row) => sum + row.citations, 0);
  const hopping = cellIdentity?.recall_trial === "hop";
  const measured = observed.filter(row => validSplitTiming(row, cellIdentity));
  const failed = (hopping ? measured : observed).filter(row => !row.completed);
  const metrics = {
    em_with_all_gold_quotes: eligible.filter(row => row.trial_outcome ? row.trial_outcome.exact_match_with_all_valid_quotes === true :
      row.exact_match === 1 && row.cited_gold_source_coverage === 1).length / expected,
    valid_quote_rate: citations > 0 ? valid / citations : null,
    total_time_to_failure_ms: failed.length ? failed.reduce((sum, row) => sum + row.full_ms, 0) : null,
  };
  if (!measured.length || (!hopping && measured.length !== observed.length)) return metrics;
  if (hopping) {
    metrics.timed_observations = measured.length;
    if (cellIdentity.retrieval_strategy === "generation_hop") {
      const proven = observed.filter(row => validHopScore(row, "generation_hop"));
      metrics.assessment = assessmentTotals(proven);
    }
  }
  const timings = measured.map(row => row.timing);
  const calls = timings.flatMap(timing => timing.calls);
  const totals = (rows, keys) => Object.fromEntries(keys.map(key => [key, rows.reduce((sum, row) => sum + row[key + "_us"], 0)]));
  metrics.server_provider_attempts = calls.reduce((sum, call) => sum + call.provider_attempts, 0);
  metrics.reader_retries = timings.reduce((sum, row) => sum + row.reader_retries, 0);
  metrics.reader_timeouts = timings.reduce((sum, row) => sum + row.reader_timeouts, 0);
  metrics.timing_us = { ...totals(calls, serverStages), ...totals(timings, readerStages) };
  return metrics;
}

function initialHopMetrics(rows, ids) {
  if (!Array.isArray(rows) || !rows.length) return {};
  const seen = new Set();
  const hops = [0, 1].map(() => ({ attempted: 0, measured: 0, recall: [0, 0, 0] }));
  for (const row of rows) {
    if (!ids.has(row?.question_id) || seen.has(row.question_id)) return null;
    if (typeof row.disabled !== "boolean" ||
        ![0, 1, 2].includes(row.attempted) || (row.disabled && row.attempted) ||
        !Array.isArray(row.recall) || row.recall.length !== 2) return {};
    seen.add(row.question_id);
    for (const [i, rates] of row.recall.entries()) {
      const hop = hops[i];
      if (i < row.attempted) hop.attempted++;
      if (rates === null) continue;
      if (i >= row.attempted || !Array.isArray(rates) || rates.length !== 3 ||
          !rates.every((v, j) => Number.isFinite(v) && v >= 0 && v <= 1 && (!j || v >= rates[j - 1]))) return {};
      hop.measured++;
      rates.forEach((v, j) => { hop.recall[j] += v; });
    }
  }
  for (const hop of hops) {
    hop.recall = hop.measured ? hop.recall.map(sum => sum / hop.measured) : null;
    hop.status = seen.size !== ids.size || hop.measured !== hop.attempted ? "Partial" :
      rows.every(row => row.disabled) ? "Disabled" : hop.attempted ? "Measured" : "No attempts";
  }
  return { hop_1: hops[0], hop_2: hops[1] };
}

function sharedReaderMetrics(rows, completed, expected) {
  function percentiles(samples, key) {
    const times = samples.map(row => row[key]);
    if (!times.length || !times.every(ms => Number.isFinite(ms) && ms >= 0)) return null;
    times.sort((a, b) => a - b);
    return [50, 95, 99].map(p => times[Math.ceil(times.length * p / 100) - 1]);
  }
  const quotes = rows.every(row => Number.isSafeInteger(row.citations) && Number.isSafeInteger(row.valid_citations) &&
    row.valid_citations >= 0 && row.valid_citations <= row.citations);
  const citations = quotes && rows.reduce((n, row) => n + row.citations, 0);
  const covered = completed.every(row => Number.isFinite(row.cited_gold_source_coverage) &&
    row.cited_gold_source_coverage >= 0 && row.cited_gold_source_coverage <= 1);
  return {
    valid_quote_rate: citations ? rows.reduce((n, row) => n + row.valid_citations, 0) / citations : null,
    em_with_all_gold_quotes: rows.length && quotes && covered ?
      completed.filter(row => row.exact_match === 1 && row.cited_gold_source_coverage === 1 && row.valid_citations > 0).length / expected : null,
    returned_recall_ms: percentiles(completed, "initial_ms"),
    time_to_answer_ms: percentiles(completed, "full_ms"),
    time_to_failure_ms: percentiles(rows.filter(row => !row.completed), "full_ms"),
  };
}

function sourceMetrics(dataset, report, pass = "", trialCells = null, selected = readers, questionIDs = sourceQuestionIDs(dataset)) {
  const split = trialCells !== null;
  const expected = questionIDs.length;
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
  const axes = pass ? [pass] : selected;
  const groups = new Map(axes.map(axis => [axis, new Map()]));
  const ids = new Set(questionIDs);
  for (const row of rows) {
    const group = groups.get(pass || row?.policy);
    if (!group || !ids.has(row?.question_id) || (!pass && row.condition !== (report.identity.condition ?? "off"))) return unavailable("invalid_identity");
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
  if (!pass && !split) {
    let incomplete = expected;
    let unions = 0, returned = 0, measured = 0;
    const headings = report.identity.heading_policy && report.identity.multi_hop;
    for (const id of ids) {
      const single = groups.get("single").get(id);
      const multi = groups.get("multi_turn")?.get(id);
      if (headings) {
        // The shared search precedes either reader. A later answer failure
        // cannot invalidate a verified search or create a second observation.
        const rows = [single, multi].filter(Boolean);
        const receipt = rows.find(row => row.membership?.candidate_union !== undefined);
        const m = receipt?.membership;
        for (const row of rows) {
          if (!row.completed && row.membership?.candidate_union === undefined) continue;
          if (!validSourceMembership(row.membership) || row.initial_sha256 !== receipt.initial_sha256 ||
              JSON.stringify(row.membership) !== JSON.stringify(m) ||
              bitCount(m.returned_top10) / m.gold_count !== row.recall_at_10) {
            return unavailable("unverified_source_membership");
          }
        }
        if (m) {
          unions += bitCount(m.candidate_union) / m.gold_count;
          returned += bitCount(m.returned_top10) / m.gold_count;
          measured++;
        }
      }
      if (single?.completed && (axes.length === 1 || (multi?.completed && single.initial_sha256 === multi.initial_sha256))) incomplete--;
    }
    if (headings) result.membership = { measured, missing: expected - measured, expected,
      union_recall: measured ? unions / expected : null, returned_recall: measured ? returned / expected : null };
    result.incomplete_questions = incomplete;
    const hops = initialHopMetrics(report.initial_hops, ids);
    if (!hops) return unavailable("invalid_hop_identity");
    Object.assign(result, hops);
  }
  if (split) {
    const pairs = { wins: 0, losses: 0, ties: 0, unpaired: expected };
    Object.assign(pairs, { mismatched: 0, unavailable: 0 });
    let ordinalConflicts = 0;
    for (const [id, single] of groups.get("single")) {
      const multi = groups.get("multi_turn").get(id);
      if (!single.completed || !multi?.completed) continue;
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
    const metrics = split ? { ...counts, ...trialMetrics(observed, eligible, expected, trialCells.get(axis)) } : { ...counts };
    if (!pass && !split) Object.assign(metrics, sharedReaderMetrics(observed, eligible, expected));
    for (const k of [1, 5, 10]) {
      const values = credited.map(row => row[`recall_at_${k}`]);
      const hits = values.filter(v => v > 0).length;
      const all = values.filter(v => v === 1).length;
      const recall_sum = values.reduce((sum, v) => sum + v, 0);
      metrics[`hit_at_${k}`] = hits / expected;
      metrics[`recall_at_${k}`] = recall_sum / expected;
      if (!pass || k > 1) metrics[`all_at_${k}`] = all / expected;
      console.info("source_metric_summary", JSON.stringify({ ...scope, axis, k, ...counts, hits, all, recall_sum, incomplete_questions: result.incomplete_questions }));
    }
    if (pass) return metrics;
    result[axis] = metrics;
  }
  return result;
}

// Pool question observations across the selected roster, including datasets
// whose artifacts never arrived. Readers share an initial call.
export function poolInitial(outcomes, assigned) {
  const latency = [];
  const distribution = {};
  const statuses = { missing: assigned - outcomes.length, unissued: 0, invalid: 0, failed: 0, interrupted: 0 };
  let under = 0, any = 0, all = 0, measured = 0, degraded = 0, empty = 0;
  for (const row of outcomes) {
    if (row.status !== "validated") { statuses[row.status]++; continue; }
    latency.push(row.elapsed_ns);
    const timely = row.elapsed_ns < 500_000_000;
    if (timely) under++;
    if (row.degraded) degraded++;
    if (!row.hits) empty++;
    if (!row.support) continue;
    const { delivered, mapped } = row.support;
    measured++;
    const pair = delivered + "/" + mapped;
    distribution[pair] = (distribution[pair] ?? 0) + 1;
    if (timely && !row.degraded && delivered > 0) {
      any++;
      if (delivered === mapped) all++;
    }
  }
  latency.sort((a, b) => a - b);
  const percentile = p => latency[Math.ceil(latency.length * p / 100) - 1] ?? null;
  return { assigned, statuses, late: latency.length - under, validated: latency.length, missing_or_failed: assigned - latency.length, degraded, empty,
    p50_ns: percentile(50), p95_ns: percentile(95), under_500_ms: under, under_500_rate: assigned ? under / assigned : null,
    timely_any_support: measured ? any : null, timely_all_support: measured ? all : null,
    support_unavailable: assigned - measured, distribution };
}

// Match Go encoding/json for the ordered identity projection, including HTML escaping.
function goJSONHash(value) {
  return sha256(JSON.stringify(value).replace(/[<>&\u2028\u2029]/g, c =>
    "\\u" + c.charCodeAt(0).toString(16).padStart(4, "0")));
}

export function initialAssignment(report) {
  const id = report.identity, s = report.server_settings;
  const header = goJSONHash([id.workflow_run_id, id.run_id, id.job, id.run_attempt, id.source_revision,
    id.image, id.registry_sha256, id.dataset, id.seed_image, id.canonical_sha256, id.heading_policy ?? "",
    report.headings?.digest ?? "", id.reader_mode, id.decision_provider, id.multi_hop, s?.decision_route,
    s?.decision_configured, s?.recall_reranking, s?.multi_hop, id.model, id.embedding_model,
    id.embedding_dimensions, id.prompt_sha256, report.initial_recall.roster_sha256,
    ...(report.prepared_topics ? [id.condition, report.prepared_topics.digest] : [])]);
  return ordinal => sha256(header + ":" + ordinal);
}

function verifiedInitial(report) {
  const initial = report.initial_recall;
  if (initial.version !== 1) return false;
  const ids = new Map();
  if (report.identity.job !== "datasets" || report.identity.run_attempt !== 1) return false;
  const assignment = initialAssignment(report);
  const correlations = new Set();
  for (const [i, row] of initial.outcomes.entries()) {
    if (row?.ordinal !== i || row.assignment_sha256 !== assignment(i) || typeof row.question_id !== "string" || !row.question_id || ids.has(row.question_id) ||
        !["validated", "missing", "unissued", "invalid", "failed", "interrupted"].includes(row.status) ||
        !Number.isSafeInteger(row.elapsed_ns) || row.elapsed_ns < 0 || typeof row.degraded !== "boolean" ||
        !Number.isInteger(row.hits) || row.hits < 0 || row.hits > 10) return false;
    if (row.correlation_sha256) {
      if (!/^[a-f0-9]{64}$/.test(row.correlation_sha256) || correlations.has(row.correlation_sha256)) return false;
      correlations.add(row.correlation_sha256);
    }
    ids.set(row.question_id, row);
    if (row.support !== null && (row.status !== "validated" || !Number.isSafeInteger(row.support?.delivered) ||
        !Number.isSafeInteger(row.support?.mapped) || row.support.mapped < 1 || row.support.delivered < 0 ||
        row.support.delivered > row.support.mapped || (!row.hits && row.support.delivered))) return false;
  }
  return Array.isArray(report.scores) && report.scores.every(score =>
    isHash(score?.initial_sha256) && ids.get(score.question_id)?.initial_sha256 === score.initial_sha256 &&
    (!score.completed || ids.get(score.question_id).status === "validated"));
}

export function aggregate(registry, reports, { runID, source, image, registryHash, answerWorkers, pins, pr, scoring_set = "full", headingPolicy = "",
    decision_provider = "default", reader_mode = "single", multi_hop = true, live = true, condition = "off", archivedPair = false }) {
  if (condition !== "off" && (condition !== "enabled" || !live || headingPolicy !== "remember.heading.v1")) throw new Error("Invalid prepared Topic condition");
  dispatch.scoringSet(scoring_set, live, { reader_mode, multi_hop, decision_provider });
  const smoke = scoring_set === "smoke-10";
  if (smoke && !headingPolicy) throw new Error("Smoke requires prepared headings");
  const pooled = [];
  const selected = reader_mode === "single" ? ["single"] : readers;
  const configs = new Set();
  const datasets = registry.datasets.map(dataset => {
    const { id, corpus } = dataset;
    const { question_ids, roster_sha256 } = scoringRoster(dataset, scoring_set);
    const expected = question_ids.length * selected.length;
    const plan = { dataset: id, expected, expected_questions: question_ids.length, roster_sha256 };
    const unavailable = (reason) => ({ ...plan, completed: null, complete: false, unavailable: reason });
    if (pins && !pins[id]?.image) return unavailable(pins[id]?.failure || "seed pin missing");
    const matches = reports.filter((report) => report.identity?.dataset === id);
    if (matches.length !== 1) return unavailable(matches.length ? "duplicate reports" : "missing or timed-out dataset");
    const report = matches[0];
    const identity = report.identity;
    if (live && (identity.scoring_set !== scoring_set || identity.selection_version !== 1)) {
      return unavailable("scoring set or selection version differs from plan");
    }
    if ((identity.smoke ?? false) !== smoke || (live && identity.decision_provider !== decision_provider) || identity.reader_mode !== reader_mode || identity.multi_hop !== multi_hop || identity.condition !== condition || identity.run_id !== `${runID}-${id}-${condition}` ||
        String(identity.workflow_run_id) !== String(runID) || identity.source_revision !== source ||
        identity.image !== image || identity.registry_sha256 !== registryHash ||
        identity.answer_workers !== answerWorkers || (pins && identity.seed_image !== pins[id].image)) {
      return unavailable("report identity differs from the planned dataset");
    }
    if (identity.recall_trial || identity.reader_policy || identity.retrieval_pass || identity.evaluation_phase !== "answers" ||
        (identity.pr_number || "") !== (pr || "") || !/^[a-f0-9]{64}$/.test(identity.prompt_sha256 || "")) {
      return unavailable("answer phase, PR or prompt identity mismatch");
    }
    if (live && (headingPolicy || pins?.[id]?.headings) &&
        (!pins?.[id]?.headings || identity.heading_policy !== headingPolicy || !isDeepStrictEqual(pins[id].headings, report.headings) ||
         report.server_usage?.heading_assessment?.attempts || report.server_usage?.heading_embedding?.attempts)) {
      return unavailable("prepared headings missing, changed or regenerated");
    }
    if (identity.heading_policy || report.headings) {
      const proof = report.headings;
      if (identity.heading_policy !== "remember.heading.v1" || proof?.policy !== identity.heading_policy ||
          !Number.isSafeInteger(proof.vectors) || proof.vectors < 1 || !/^[a-f0-9]{64}$/.test(proof.digest || "")) {
        return unavailable("heading preparation or identity incomplete");
      }
    }
    const topics = pins?.[id]?.topics;
    if ((condition === "enabled" && !topics && !archivedPair) || !isDeepStrictEqual(topics, report.prepared_topics) ||
        (decision_provider === "absent" && (report.server_usage?.recall_reranking?.attempts || report.server_usage?.recall_evidence_assessment?.attempts))) {
      return unavailable("prepared Topics or Decision route differs from plan");
    }
    const matrix = report.comparison_matrix;
    if (report.expected_answers !== expected || report.corpus_rows !== corpus.rows ||
        !Array.isArray(matrix) || matrix.length !== selected.length ||
        !selected.every((policy) => matrix.some((axis) => axis?.policy === policy && axis.condition === condition &&
          axis.expected === question_ids.length && Number.isSafeInteger(axis.completed) && axis.completed >= 0 && axis.completed <= axis.expected)) ||
        report.completed_answers !== matrix.reduce((sum, axis) => sum + axis.completed, 0)) {
      return unavailable("invalid report denominator or scoring policies");
    }
    const settings = report.server_settings;
    const initial = report.initial_recall?.outcomes;
    const declared = report.initial_recall?.roster_sha256;
    if (live && (!Array.isArray(initial) || initial.length !== question_ids.length ||
        declared !== roster_sha256 || initial.some((row, i) => row?.question_id !== question_ids[i]))) {
      console.warn("evaluation_roster_mismatch", JSON.stringify({ stage: "aggregate", run_id: runID, dataset: id, scoring_set,
        expected: question_ids.length, observed: Array.isArray(initial) ? initial.length : null, expected_sha256: roster_sha256,
        declared_sha256: isHash(declared) ? declared : null,
        observed_sha256: Array.isArray(initial) ? goJSONHash(initial.map(row => row?.question_id)) : null }));
      return unavailable("initial question roster differs from plan");
    }
    const initialVerified = !live || verifiedInitial(report);
    const verified = initialVerified && (!live || (identity.scoring_policy === "public-rag-em-f1-canonical-sources-v2" &&
      settings?.decision_configured === (decision_provider !== "absent") && typeof settings.recall_reranking === "boolean" &&
      (decision_provider === "default" || settings.recall_reranking === (decision_provider === "configured")) &&
      settings.decision_route === (decision_provider === "absent" ? "absent" : "openai/gpt-6-luna") &&
      settings.multi_hop === multi_hop)) && report.capture_complete === true && !report.capture_failure && report.model_verified_before_cutoff === true &&
      report.owned_cleanup === true && report.restored_rows === corpus.rows &&
      /^[a-f0-9]{64}$/.test(identity.canonical_sha256 || "");
    const scored = report.completed_answers === expected;
    const metrics = sourceMetrics(dataset, report, "", null, selected, question_ids);
    const complete = report.complete === true && !report.failure && verified && scored && metrics.incomplete_questions === 0;
    let failure = report.failure || "";
    if (!complete && !failure) {
      if (!verified) failure = "verification, capture or cleanup incomplete";
      else if (!scored) failure = "policy answers failed or missing";
      else if (metrics.incomplete_questions !== 0) failure = "missing or inconsistent current answer rows";
      else failure = "terminal report incomplete";
    }
    if (live && initialVerified && typeof settings?.recall_reranking === "boolean" && settings?.decision_configured === (decision_provider !== "absent") && settings.multi_hop === multi_hop &&
        settings.decision_route === (decision_provider === "absent" ? "absent" : "openai/gpt-6-luna") &&
        (decision_provider === "default" || settings.recall_reranking === (decision_provider === "configured"))) pooled.push(...initial);
    configs.add(JSON.stringify([settings?.decision_configured, settings?.recall_reranking, identity.model, identity.embedding_model, identity.embedding_dimensions, identity.context_window_tokens, identity.scoring_policy, identity.prompt_sha256]));
    return {
      ...plan, completed: report.completed_answers, complete, identity, matrix, source_metrics: metrics,
      ...(topics && { prepared_topics: topics }),
      server_settings: { decision_route: ["absent", "openai/gpt-6-luna"].includes(settings?.decision_route) ? settings.decision_route : null,
        ...Object.fromEntries(["decision_configured", "recall_reranking", "multi_hop", "expansion"].map(key =>
        [key, typeof report.server_settings?.[key] === "boolean" ? report.server_settings[key] : null])) },
      timings_ms: report.timings_ms, server_usage: report.server_usage, owned_cleanup: report.owned_cleanup,
      ...(report.headings?.policy === "remember.heading.v1" ? { headings: pins?.[id]?.headings ?? { digest: report.headings.digest, vectors: report.headings.vectors } } : {}),
      capture_failure: report.capture_failure, failure,
    };
  });
  const expected_questions = datasets.reduce((n, row) => n + row.expected_questions, 0);
  return {
    ...(smoke ? { smoke: true } : {}),
    ...(live ? { scoring_set, selection_version: 1, expected_questions,
      initial_recall: configs.size > 1 ? null : poolInitial(pooled, expected_questions) } : {}),
    decision_provider, reader_mode, multi_hop, workflow_run_id: runID, source_revision: source, image, answer_workers: answerWorkers,
    condition,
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

// Mirror the MCP SQL interval caps and evalharness.TrialTiming.Validate.
const maxSQLStatements = 256;
const maxHopSQLStatements = 4096;

function validSplitCallTiming(call, index, initialMS, generationHop) {
  const statementLimit = generationHop && index === 0 && call?.tool === "recall_memory" ?
    maxHopSQLStatements : maxSQLStatements;
  if ((call?.tool !== "recall_memory" && (index === 0 || call?.tool !== "trace_memory")) ||
      typeof call.successful !== "boolean" || !count(call.client_us) || !count(call.server_us) ||
      call.server_us > 6 * 60 * 60 * 1_000_000 ||
      (index === 0 && Math.abs(call.client_us - initialMS * 1000) > 1) ||
      !count(call.statements) || call.statements > statementLimit || (call.successful && call.statements === 0) ||
      !count(call.provider_attempts) || call.provider_attempts > 64 ||
      !serverStages.every(key => count(call[key + "_us"]) && call[key + "_us"] <= call.server_us) ||
      serverIntervals.reduce((sum, key) => sum + call[key + "_us"], 0) !== call.server_us) return false;
  const { embedding_http_us: embedding, assessment_http_us: assessment, rerank_http_us: rerank } = call;
  const provider = call.provider_only_us + call.overlap_us;
  const http = embedding + assessment + rerank;
  return Math.max(embedding, assessment, rerank) <= provider && provider <= http &&
    (call.provider_attempts > 0 || http === 0) && (call.statements > 0 || call.sql_only_us + call.overlap_us === 0);
}

function validSplitTiming(row, cellIdentity) {
  const t = row.timing;
  // Only the already admitted matrix cell can widen this bound, never a row's hop fields.
  const generationHop = cellIdentity?.version === 3 && cellIdentity.recall_trial === "hop" &&
    cellIdentity.evaluation_phase === "answers" && cellIdentity.condition === "off" && !cellIdentity.retrieval_pass &&
    cellIdentity.retrieval_strategy === "generation_hop" && cellIdentity.reader_policy === "single" &&
    row.policy === "single" && row.memory_calls === 1;
  const elapsedUS = Math.trunc(row.elapsed_ms * 1000);
  const hopping = cellIdentity?.recall_trial === "hop";
  if (hopping && (!validHopOutcome(row) || !Number.isFinite(row.full_ms) || row.full_ms < 0 ||
      (cellIdentity.retrieval_strategy === "generation_hop" && !generationHop))) return false;
  return t?.version === 1 && Number.isFinite(row.elapsed_ms) && row.elapsed_ms >= 0 && count(elapsedUS) &&
    Number.isFinite(row.initial_ms) && row.initial_ms >= 0 &&
    count(t.reader_attempts) && t.reader_attempts === row.provider_calls &&
    count(t.reader_retries) && t.reader_retries <= t.reader_attempts &&
    count(t.reader_timeouts) && t.reader_timeouts <= t.reader_attempts &&
    readerStages.every(stage => count(t[stage + "_us"])) &&
    readerStages.reduce((sum, stage) => sum + t[stage + "_us"], 0) <= elapsedUS &&
    Array.isArray(t.calls) && t.calls.length === row.memory_calls && t.calls.length > 0 && t.calls.length <= 8 &&
    t.calls.every((call, i) => validSplitCallTiming(call, i, row.initial_ms, generationHop));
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

const hopStops = new Set(["limit_one", "empty", "topic_only", "initial_degraded", "sufficient", "no_clue",
  "no_progress", "repeat_query", "exclusion_limit", "query_limit", "exhausted", "deadline",
  "assessment_unavailable", "stale_evidence", "search_degraded"]);
const onlyKeys = (o, keys) => o && !Array.isArray(o) && typeof o === "object" && Object.keys(o).every(k => keys.includes(k));
const sameWords = (a, b) => Array.isArray(a) && Array.isArray(b) && a.length === b.length && a.every((v, i) => v === b[i]);
function bitCount(words) {
  let total = 0;
  for (let bits of words) while (bits) { bits &= bits - 1; total++; }
  return total;
}

// Validate only the numeric/closed projection, never echoing provider text or IDs.
function validHopOutcome(row) {
  const o = row.trial_outcome;
  if (!onlyKeys(o, ["version", "hit_at_1", "hit_at_5", "hit_at_10", "all_at_1", "exact_match_with_all_valid_quotes", "reader_timed_out", "failure"]) ||
      o.version !== 1 || typeof o.reader_timed_out !== "boolean" || row.weight_replay !== undefined ||
      ![1, 5, 10].every(k => o[`hit_at_${k}`] === (row[`recall_at_${k}`] > 0)) ||
      o.all_at_1 !== (row.recall_at_1 === 1) || row.all_support_at_5 !== (row.recall_at_5 === 1) ||
      o.exact_match_with_all_valid_quotes !== Boolean(row.completed && row.exact_match === 1 && row.cited_gold_source_coverage === 1) ||
      (o.exact_match_with_all_valid_quotes && (row.exact_match !== 1 || row.cited_gold_source_coverage !== 1 || !row.valid_citations)) ||
      (row.completed ? o.failure !== undefined : !["initial_recall", "reader_error"].includes(o.failure)) ||
      (row.timing && o.reader_timed_out !== (row.timing.reader_timeouts > 0))) return false;
  return true;
}

const optionalDegradationStops = new Set(["deadline", "assessment_unavailable", "search_degraded"]);
const incompleteStops = new Map([["stale_parent", "stale_evidence"], ["deadline", "deadline"],
  ["search_unavailable", "search_degraded"]]);

function validAssessmentCount(value, rounds, attempted) {
  return value === null || (onlyKeys(value, ["attempts", "retries", "timeouts"]) &&
    count(value.attempts) && value.attempts >= attempted && value.attempts <= rounds * 3 &&
    count(value.retries) && value.retries <= rounds * 2 && value.retries <= value.attempts &&
    value.attempts - value.retries >= attempted && value.attempts - value.retries <= rounds &&
    (value.attempts === 0 || value.attempts > value.retries) &&
    (value.timeouts === null || (count(value.timeouts) && value.timeouts <= value.attempts)));
}

function assessmentTotals(rows) {
  const values = rows.map(row => row.hop.assessment).filter(value => value !== null);
  const timed = values.filter(value => value.timeouts !== null);
  const sum = (items, key) => items.length ? items.reduce((n, item) => n + item[key], 0) : null;
  return {observed: values.length, timeout_observed: timed.length,
    attempts: sum(values, "attempts"), retries: sum(values, "retries"), timeouts: sum(timed, "timeouts")};
}

export function validHopScore(row, strategy) {
  if (!validHopOutcome(row)) return false;
  const h = row.hop;
  if (Array.isArray(row.timing?.calls) &&
      row.timing.calls.some(call => call?.rerank_http_us !== 0 || (strategy === "ordinary" && call.assessment_http_us !== 0))) return false;
  if (strategy === "ordinary") return row.policy === "multi_turn" && h === undefined;
  if (strategy !== "generation_hop" || row.policy !== "single" || row.memory_calls !== 1 || !validSourceMembership(row.membership) ||
      !onlyKeys(h, ["version", "initial_search_us", "stop_reason", "rounds", "lookups", "attempted_lookups", "incomplete_lookup", "assessment", "optional_degradation", "stages",
        "recovered_top10", "displaced_top10", "candidate_union_verified", "first_rank_changed"]) ||
      h.version !== 1 || typeof h.first_rank_changed !== "boolean" || !hopStops.has(h.stop_reason) || typeof h.candidate_union_verified !== "boolean" ||
      typeof row.degraded !== "boolean" || typeof h.optional_degradation !== "boolean" ||
      h.optional_degradation !== row.degraded || h.optional_degradation !== optionalDegradationStops.has(h.stop_reason) ||
      (h.optional_degradation && (h.assessment === null || row.trial_outcome.failure === "initial_recall" ||
        row.timing?.calls?.length !== 1 || row.timing.calls[0].successful !== true)) ||
      !count(h.initial_search_us) || !count(row.timing?.calls?.[0]?.server_us) || h.initial_search_us > row.timing.calls[0].server_us ||
      !count(h.rounds) || h.rounds > 2 || !count(h.lookups) || !count(h.attempted_lookups) ||
      h.lookups > h.attempted_lookups || h.attempted_lookups > h.rounds || h.attempted_lookups - h.lookups > 1 ||
      (h.stop_reason === "exhausted" && (h.rounds !== 2 || h.attempted_lookups !== 2 || h.lookups !== 2)) ||
      (h.stop_reason === "no_progress" && (!h.lookups || h.rounds !== h.lookups || h.attempted_lookups !== h.lookups)) ||
      (h.lookups === h.attempted_lookups ? h.incomplete_lookup !== undefined :
        !incompleteStops.has(h.incomplete_lookup) || incompleteStops.get(h.incomplete_lookup) !== h.stop_reason) ||
      !validAssessmentCount(h.assessment, h.rounds, h.attempted_lookups) ||
      !Array.isArray(h.stages) || h.stages.length !== h.lookups + 1) return false;
  const m = row.membership;
  if (!h.stages.every((stage, index) => {
    if (!onlyKeys(stage, ["lookup", "recall", "text_coverage", "membership", "candidate_union_verified"]) || stage.lookup !== index ||
        typeof stage.candidate_union_verified !== "boolean" ||
        !fraction(stage.text_coverage) || !validSourceMembership(stage.membership) ||
        (!stage.candidate_union_verified && !sameWords(stage.membership.candidate_union, stage.membership.returned_top10)) ||
        stage.membership.ordinal_sha256 !== m.ordinal_sha256 || stage.membership.gold_count !== m.gold_count ||
        !Array.isArray(stage.recall) || stage.recall.length !== 3) return false;
    return stage.recall.every((r, i) => fraction(r) && (!i || r >= stage.recall[i-1]) &&
      Math.round(r*m.gold_count)/m.gold_count === r && Math.round(r*m.gold_count) <= [1,5,10][i]) &&
      bitCount(stage.membership.returned_top10)/m.gold_count === stage.recall[2];
  })) return false;
  const initial = h.stages[0].membership.returned_top10, final = m.returned_top10;
  return sameWords(h.recovered_top10, final.map((v,i) => (v & ~initial[i]) >>> 0)) &&
    sameWords(h.displaced_top10, initial.map((v,i) => (v & ~final[i]) >>> 0)) &&
    (h.candidate_union_verified || sameWords(m.candidate_union, final));
}

export function summarizeHop(scores) {
  if (!scores.length || !scores.every(row => row.completed && validHopScore(row, "generation_hop"))) return undefined;
  const out = { version: 1, measured: scores.length, initial_partial: 0, partial_to_complete: 0,
    initial_complete: 0, initially_complete_lost: 0, first_rank_changed: 0, top10_recovered: 0, top10_displaced: 0,
    verified_candidate_union: 0, rounds: [0,0,0], lookups: [0,0,0], attempted_lookups: [0,0,0],
    incomplete_lookups: {}, assessment: assessmentTotals(scores), optional_degradations: 0, stops: {},
    stages: Array.from({length:4}, () => ({observed:0, verified_candidate_unions:0, recall_sum:[0,0,0], text_sum:0})) };
  for (const row of scores) {
    const h = row.hop, initially = h.stages[0].recall[2], final = row.recall_at_10;
    if (!fraction(final)) return undefined;
    if (initially > 0 && initially < 1) { out.initial_partial++; if (final === 1) out.partial_to_complete++; }
    if (initially === 1) { out.initial_complete++; if (final < 1) out.initially_complete_lost++; }
    out.top10_recovered += bitCount(h.recovered_top10);
    out.top10_displaced += bitCount(h.displaced_top10);
    out.first_rank_changed += Number(h.first_rank_changed);
    out.verified_candidate_union += Number(h.candidate_union_verified);
    out.optional_degradations += Number(h.optional_degradation);
    out.lookups[h.lookups]++; out.attempted_lookups[h.attempted_lookups]++; out.rounds[h.rounds]++;
    if (h.incomplete_lookup) out.incomplete_lookups[h.incomplete_lookup] = (out.incomplete_lookups[h.incomplete_lookup] ?? 0) + 1;
    out.stops[h.stop_reason] = (out.stops[h.stop_reason] ?? 0) + 1;
    for (const stage of [...h.stages, {lookup:3, recall:[row.recall_at_1, row.recall_at_5, final],
      text_coverage:row.initial_supporting_text_coverage, candidate_union_verified:h.candidate_union_verified}]) {
      const bucket = out.stages[stage.lookup];
      if (!fraction(stage.text_coverage) || !stage.recall.every(fraction)) return undefined;
      bucket.observed++;
      bucket.verified_candidate_unions += Number(stage.candidate_union_verified);
      stage.recall.forEach((v,i) => {bucket.recall_sum[i] += v;});
      bucket.text_sum += stage.text_coverage;
    }
  }
  return out;
}

function onlyAttestedOptionalDegradation(row, cellIdentity) {
  return cellIdentity?.recall_trial === "hop" && cellIdentity.retrieval_strategy === "generation_hop" &&
    row.hop?.optional_degradation === true && validHopScore(row, "generation_hop");
}

function hasInitialProjectionDegradation(row, cellIdentity) {
  return cellIdentity?.recall_trial === "hop" && cellIdentity.retrieval_strategy === "generation_hop" &&
    row.hop?.stop_reason === "initial_degraded";
}

function validSplitScore(row, cellIdentity) {
  const specific = cellIdentity.recall_trial === "hop" ? validHopScore(row, cellIdentity.retrieval_strategy) :
    row.hop === undefined && row.trial_outcome === undefined && validWeightReplay(row);
  if (!specific || !validSourceMembership(row.membership) || row.reader_input_version !== "memory-calls-v1" ||
      !isHash(row.reader_input_sha256) || hasInitialProjectionDegradation(row, cellIdentity) ||
      (row.degraded && !onlyAttestedOptionalDegradation(row, cellIdentity)) ||
      !validSplitTiming(row, cellIdentity) ||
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

function validSplitSummary(timing, scores, cellIdentity) {
  const hopping = cellIdentity.recall_trial === "hop";
  const timed = row => validSplitTiming(row, cellIdentity);
  if (timing?.version !== (hopping ? "hop-timing-v1" : "split-timing-v1") || (!hopping && !scores.every(timed))) return false;
  // An interrupted job can still attest a strict subset of measured durations. Never turn it into a complete cell.
  if (hopping) scores = scores.filter(timed);
  if (hopping && !scores.length) return false;
  const recalled = scores.filter(row => row.timing.calls[0].successful &&
    !hasInitialProjectionDegradation(row, cellIdentity) &&
    (!row.degraded || onlyAttestedOptionalDegradation(row, cellIdentity)));
  const generationHop = hopping && cellIdentity.retrieval_strategy === "generation_hop";
  const values = {
    // A complete elapsed call can be attested even when its stopped-server rank
    // capture wasn't preserved. Never guess the initial search time from that call.
    initial_search: generationHop ?
      recalled.filter(row => validHopScore(row, "generation_hop")).map(row => row.hop.initial_search_us / 1000) :
      recalled.map(row => row.timing.calls[0].server_us / 1000),
    returned_recall: recalled.map(row => row.initial_ms),
    time_to_answer: scores.filter(row => row.completed).map(row => row.full_ms),
  };
  if (hopping) {
    const failed = scores.filter(row => !row.completed);
    values.time_to_failure = failed.map(row => row.full_ms);
    if ((timing.failed_answers ?? 0) !== failed.length ||
        (timing.timed_out_answers ?? 0) !== failed.filter(row => row.trial_outcome?.reader_timed_out).length ||
        (timing.reader_timeouts ?? 0) !== scores.reduce((n, row) => n + row.timing.reader_timeouts, 0)) return false;
  }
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

function validSplitAxis(axis, scores, cellIdentity) {
  return axis.failed === 0 && axis.missing === 0 && axis.observed === axis.expected &&
    axis.completed === axis.expected && scores.length === axis.expected &&
    scores.every(row => row.completed && validSplitScore(row, cellIdentity)) && validSplitAxisMetrics(axis, scores);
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
  const trial = plan.trial ?? "split";
  const strategy = trial === "hop" && policy === "single" ? "generation_hop" : "ordinary";
  if (identity.version !== (trial === "hop" ? 3 : 2) || identity.recall_trial !== trial || identity.run_id !== run ||
      identity.run_attempt !== 1 || identity.workflow_run_id !== plan.runID ||
      identity.pr_number !== plan.pr || identity.source_revision !== plan.source ||
      identity.source_repository !== plan.repository || identity.base_revision !== plan.base ||
      identity.image !== plan.image || identity.registry_sha256 !== plan.registryHash ||
      identity.manifest_sha256 !== plan.manifestHash || identity.seed_version !== plan.seedVersion ||
      !pin?.image || identity.seed_image !== pin.image || !isHash(pin.mapping_sha256) || !isHash(pin.canonical_sha256) ||
      identity.mapping_sha256 !== pin.mapping_sha256 || identity.canonical_sha256 !== pin.canonical_sha256 ||
      identity.condition !== "off" || identity.evaluation_phase !== "answers" || identity.retrieval_pass ||
      identity.retrieval_strategy !== strategy || identity.answer_workers !== 6 ||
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
  const verifiedSummary = validSplitSummary(report.successful_timings, report.scores, identity);
  const cell = { reader_policy: policy, identity, expected, completed: axis.completed,
    timings_ms: report.timings_ms, successful_timings: verifiedSummary ? report.successful_timings : undefined,
    ...(trial === "hop" && verifiedSummary ? {timed_observations:report.scores.filter(row => validSplitTiming(row, identity)).length} : {}),
    server_usage: report.server_usage, owned_cleanup: report.owned_cleanup,
    scores_sha256: report.scores_sha256, cleanup_sha256: report.cleanup_sha256 };
  if (report.complete !== true || report.failure || report.capture_complete !== true || report.capture_failure ||
      report.model_verified_before_cutoff !== true || report.restored_rows !== corpus.rows ||
      report.owned_cleanup !== true || !isHash(report.scores_sha256) || !isHash(report.cleanup_sha256) ||
      !verifiedSummary || !validSplitAxis(axis, report.scores, identity)) {
    return invalid("incomplete scores, evidence, capture or cleanup", cell);
  }
  return { ...cell, ...(strategy === "generation_hop" ? { hop_summary: summarizeHop(report.scores) } : {}), complete: true };
}

export function aggregateSplit(registry, reports, plan) {
  const prompts = new Set();
  const datasets = registry.datasets.map(dataset => {
    const cells = readers.map(policy => splitCell(dataset, policy, reports, plan));
    const admitted = cells.filter(cell => cell.identity).map(cell => reports.find(report => report.identity === cell.identity));
    const identity = admitted[0]?.identity;
    for (const report of admitted) prompts.add(report.identity.prompt_sha256);
    const trialCells = new Map(admitted.map(report => [report.identity.reader_policy, report.identity]));
    const source_metrics = identity ? sourceMetrics(dataset, { identity, scores: admitted.flatMap(r => r.scores) }, "", trialCells) : {};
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
  const trial = plan.trial ?? "split";
  const expected = splitManifest(registry.datasets, trial);
  const publicIDs = ["hotpotqa", "musique", "2wikimultihopqa", "nq_rear", "popqa"];
  const complete = registry.datasets.length === publicIDs.length &&
    publicIDs.every(id => registry.datasets.some(dataset => dataset.id === id && dataset.questions.rows === 1000)) &&
    plan.manifestHash === sha256(JSON.stringify(expected)) && plan.answerWorkers === 6 && prompts.size === 1 &&
    reports.length === expected.cells.length && datasets.every(row => row.complete);
  return { workflow_run_id: plan.runID, run_attempt: 1, source_revision: plan.source, source_repository: plan.repository,
    base_revision: plan.base, pr_number: plan.pr, image: plan.image, answer_workers: plan.answerWorkers,
    registry_sha256: plan.registryHash, manifest_sha256: plan.manifestHash, seed_version: plan.seedVersion,
    recall_trial: trial, ...(trial === "hop" ? { hop_version: 1, hop_complete: complete } : { split_version: 1, split_complete: complete }), full_public_campaign: false, complete,
    condition: "off", expected_answers: datasets.reduce((sum, row) => sum + row.expected, 0),
    completed_answers: datasets.some(row => row.completed !== null) ? datasets.reduce((sum, row) => sum + (row.completed ?? 0), 0) : null,
    datasets, failure: complete ? "" : "split manifest, settings or reader evidence incomplete" };
}
