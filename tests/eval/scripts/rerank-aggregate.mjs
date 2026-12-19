import { isDeepStrictEqual } from "node:util";
import { sha256, splitManifest, validSourceMembership } from "../../../.github/scripts/evaluation-policy.mjs";

const datasets = ["hotpotqa", "musique", "2wikimultihopqa", "nq_rear", "popqa"];
const readers = ["single", "multi_turn"];
const cutoffs = [1, 5, 10];
const expected = 1000;
const repository = "markhuangai/dense-mem";
const hash = value => typeof value === "string" && /^[0-9a-f]{64}$/.test(value);
const rev = value => typeof value === "string" && /^[0-9a-f]{40}$/.test(value);
const id = value => typeof value === "string" && /^[1-9][0-9]{0,19}$/.test(value) && BigInt(value) <= 18446744073709551615n;
const seed = value => typeof value === "string" && /^[0-9]{8}T[0-9]{9}Z-v[0-9]+\.[0-9]+\.[0-9]+(?:-rc\.[0-9]+)?$/.test(value);
const object = value => value !== null && typeof value === "object" && !Array.isArray(value);
const count = value => Number.isSafeInteger(value) && value >= 0;
const duration = value => Number.isFinite(value) && value >= 0;
const fraction = value => duration(value) && value <= 1;
const sum = (rows, key) => rows.reduce((n, row) => n + row[key], 0);
const equalWords = (a, b) => Array.isArray(a) && Array.isArray(b) && a.length === b.length && a.every((v, i) => v === b[i]);
const subset = (a, b) => Array.isArray(a) && Array.isArray(b) && a.length === b.length &&
  a.every((v, i) => count(v) && v <= 0xffffffff && (v & ~b[i]) === 0);
const pop = words => words.reduce((n, word) => {
  for (let bits = word; bits; bits &= bits - 1) n++;
  return n;
}, 0);
const shape = (value, fields, optional = []) => object(value) && fields.every(key => Object.hasOwn(value, key)) &&
  Object.keys(value).every(key => fields.includes(key) || optional.includes(key));
const strategy = reader => reader === "single" ? "decision_hop" : "ordinary";
const cellKey = (dataset, reader) => `${dataset}/${reader}`;
const stops = new Set(["limit_one", "empty", "topic_only", "initial_degraded", "sufficient", "no_clue", "no_progress",
  "repeat_query", "exclusion_limit", "query_limit", "exhausted", "deadline", "assessment_unavailable", "stale_evidence", "search_degraded"]);
const reasons = ["complete_valid_score_distribution", "optional_provider_failure", "empty_shortlist", "projection_unhealthy"];
const unavailableReasons = ["initial_recall_failed", "call_failed", "timing_unavailable", "projection_unavailable",
  "authorization_changed", "physical_capture_unavailable", "replay_conflict"];
const serverPartition = ["sql_only", "provider_only", "overlap", "application", "queue", "backoff", "residual"];
const serverStages = [...serverPartition, "embedding_http", "assessment_http", "rerank_http", "fusion", "selection", "space_merge"];
const readerStages = ["reader_http", "reader_queue", "reader_backoff"];
const meanFields = ["recall_at_1", "recall_at_5", "recall_at_10", "initial_supporting_text_coverage", "final_supporting_text_coverage",
  "exact_match", "f1", "cited_gold_source_coverage"];
const scoreRequired = ["question_id", "condition", "policy", "completed", "degraded", "initial_ms", "initial_sha256", "initial_empty",
  "answer_words", "full_ms", "elapsed_ms", "all_support_at_5", "all_support_retrieved", "trial_outcome"];
const optionalScore = ["rerank", "rerank_unavailable", "rerank_partial", "timing", "membership", "reader_input_version", "reader_input_sha256", "first_reader_version", "first_reader_sha256"];
const answerCounts = ["citations", "valid_citations", "memory_calls", "provider_calls", "usage_unavailable", "usage_unreconciled",
  "reported_input_tokens", "reported_output_tokens", "reported_total_tokens"];
const workCounts = ["tasks", "validated_tasks", "interrupted_tasks", "batches", "requests", "retries", "not_dispatched", "validated", "failed", "timeouts", "model_reported",
  "model_configured", "model_other", "input_reports", "output_reports", "cached_reports", "cache_write_reports"];
const tokenKinds = ["input", "output", "cached", "cache_write"];
const workKeys = [...workCounts, ...tokenKinds.map(kind => `${kind}_tokens`)];

export function validRerankJob(binding, run, source) {
  const fields = ["version", "workflow_run_id", "run_attempt", "job_id", "workflow_sha", "head_ref", "preview_status_id",
    "production_e2e_status_id", "repository_ci_status_id"];
  if (!shape(binding, fields) || binding.version !== 3 || binding.run_attempt !== 1 ||
      binding.workflow_run_id !== run || !id(run) || binding.workflow_sha !== source || !rev(source) ||
      !id(binding.job_id) || typeof binding.head_ref !== "string" || binding.head_ref.length > 1024 ||
      !/^refs\/heads\/[^\s\0]+$/.test(binding.head_ref) || binding.head_ref === "refs/heads/main") return false;
  const statuses = [binding.preview_status_id, binding.production_e2e_status_id, binding.repository_ci_status_id];
  return statuses.every(id) && new Set(statuses).size === statuses.length;
}

const emptyWork = w => workKeys.every(k => w[k] === 0);
const prepackRejections = w => w.requests + w.not_dispatched - w.batches - w.retries;

function validWork(w) {
  if (!shape(w, workKeys) || !workCounts.every(k => count(w[k]) && w[k] <= 4096) ||
      w.requests + w.not_dispatched !== w.validated + w.failed || w.validated > w.requests || w.timeouts > w.failed ||
      w.model_reported > w.requests || w.model_configured + w.model_other !== w.model_reported) return false;
  if (w.tasks === 0) return emptyWork(w);
  const prepack = prepackRejections(w);
  // Go attests each pure interruption as a valid body followed by logical cancellation, without a failed receipt.
  const failedWithReceipt = w.tasks - w.validated_tasks - w.interrupted_tasks;
  if (failedWithReceipt < 0 || failedWithReceipt > w.failed || w.validated_tasks + w.interrupted_tasks > w.validated ||
      w.interrupted_tasks === w.tasks && w.failed !== 0 ||
      prepack < 0 || prepack > Math.min(w.not_dispatched, failedWithReceipt) || w.tasks > w.batches + prepack ||
      w.retries > w.batches) return false;
  return tokenKinds.every(k => count(w[`${k}_tokens`]) && w[`${k}_reports`] <= w.requests &&
    w[`${k}_tokens`] <= w[`${k}_reports`] * 2 ** 31);
}

function validTiming(row, mode) {
  const t = row.timing;
  if (!shape(t, ["version", "calls", "reader_attempts", "reader_retries", "reader_timeouts", ...readerStages.map(k => k + "_us")]) ||
      t.version !== 2 || !Array.isArray(t.calls) || t.calls.length !== row.memory_calls || t.reader_attempts !== row.provider_calls ||
      ![t.reader_attempts, t.reader_retries, t.reader_timeouts].every(count) || t.reader_retries > t.reader_attempts ||
      t.reader_timeouts > t.reader_attempts || !readerStages.every(k => count(t[k + "_us"])) ||
      readerStages.reduce((n, k) => n + t[k + "_us"], 0) > Math.trunc(row.elapsed_ms * 1000) ||
      row.trial_outcome.reader_timed_out !== (t.reader_timeouts > 0)) return false;
  return t.calls.every((call, i) => validCallTiming(call, i, row, mode));
}

function validCallTiming(call, i, row, mode) {
  const fields = ["tool", "successful", "client_us", "server_us", "statements", "provider_attempts", ...serverStages.map(k => k + "_us")];
  if (!shape(call, fields) || call.tool !== "recall_memory" && (!i || call.tool !== "trace_memory") ||
      typeof call.successful !== "boolean" || !count(call.client_us) || !count(call.server_us) || call.server_us > 21600000000 ||
      !count(call.statements) || call.statements > (call.tool === "recall_memory" ? 4096 : 256) ||
      call.successful && call.statements === 0 || !count(call.provider_attempts) || call.provider_attempts > (call.tool === "recall_memory" ? 512 : 64) ||
      !serverStages.every(k => count(call[k + "_us"]) && call[k + "_us"] <= call.server_us) ||
      serverPartition.reduce((n, k) => n + call[k + "_us"], 0) !== call.server_us ||
      !i && (Math.abs(call.client_us - row.initial_ms * 1000) > 1 || call.successful && row.trial_outcome.failure === "initial_recall")) return false;
  const { embedding_http_us: e, assessment_http_us: a, rerank_http_us: r } = call;
  const provider = call.provider_only_us + call.overlap_us;
  return Math.max(e, a, r) <= provider && provider <= e + a + r && (call.provider_attempts > 0 || e + a + r === 0) &&
    (call.statements > 0 || call.sql_only_us + call.overlap_us === 0) &&
    (mode !== "ordinary" || a === 0) && (call.tool !== "trace_memory" || a + r === 0);
}

function validMembership(m, recall) {
  return shape(m, ["version", "ordinal_sha256", "gold_count", "candidate_union", "returned_top10"]) &&
    validSourceMembership(m) && pop(m.returned_top10) <= 10 && pop(m.returned_top10) / m.gold_count === recall;
}

function validSourceCounts(recall, gold) {
  let lastHits = 0, lastCutoff = 0;
  for (const [i, cutoff] of cutoffs.entries()) {
    const value = recall[i], hits = Math.round(value * gold);
    if (!fraction(value) || hits / gold !== value || hits < lastHits || hits - lastHits > cutoff - lastCutoff) return false;
    lastHits = hits;
    lastCutoff = cutoff;
  }
  return true;
}

function validOrder(value, scope, l) {
  const m = value?.membership;
  return shape(value, ["recall", "text_coverage", "membership"]) && fraction(value.text_coverage) &&
    Array.isArray(value.recall) && value.recall.length === 3 && validMembership(m, value.recall[2]) &&
    m.ordinal_sha256 === scope.ordinal_sha256 && m.gold_count === scope.gold_count &&
    equalWords(m.candidate_union, l.channels) && subset(m.returned_top10, l.shortlist) &&
    validSourceCounts(value.recall, m.gold_count);
}

function validLookup(l, i, scope) {
  if (!shape(l, ["lookup", "scored", "degraded", "skipped", "failed", "unscored", "reasons", "channels", "hydrated", "grouping", "before_grouping", "after_grouping", "after_refinement", "preselection", "shortlist", "before", "after", "reranking"]) ||
      !validWork(l.reranking) || l.reranking.validated_tasks !== l.scored || l.reranking.tasks - l.reranking.validated_tasks !== l.degraded ||
      l.lookup !== i || ![l.scored, l.degraded, l.skipped].every(count) || l.failed !== 0 || l.unscored !== 0) return false;
  const total = l.scored + l.degraded + l.skipped, counts = l.reasons;
  return total >= 1 && total <= (i > 0 ? 1 : 2) && shape(counts, [], reasons) &&
    (i > 0 || (counts.projection_unhealthy ?? 0) === 0) &&
    Object.values(counts).every(n => count(n) && n > 0 && n <= total) &&
    (counts.complete_valid_score_distribution ?? 0) === l.scored &&
    (counts.optional_provider_failure ?? 0) === l.degraded &&
    (counts.empty_shortlist ?? 0) + (counts.projection_unhealthy ?? 0) === l.skipped &&
    validOrder(l.before, scope, l) && validOrder(l.after, scope, l) &&
    (l.scored > 0 || isDeepStrictEqual(l.before, l.after)) &&
    l.grouping === "disabled" && subset(l.hydrated, l.channels) &&
    subset(l.before_grouping, l.hydrated) && equalWords(l.before_grouping, l.after_grouping) &&
    subset(l.preselection, l.hydrated) && subset(l.after_refinement, l.preselection) &&
    equalWords(l.shortlist, l.after_refinement) &&
    pop(l.before_grouping) <= 50 * total && pop(l.after_refinement) <= 50 * total;
}

const callFields = ["call", "stop", "rounds", "attempted_lookups", "lookups", "reranking", "assessment", "abandoned_reranking", "target_decision_fallback"];
const unfinishedTargetStops = new Set(["stale_evidence", "deadline", "search_degraded"]);
const preAssessmentStops = new Set(["limit_one", "empty", "topic_only", "initial_degraded"]);

function validAssessment(c, done) {
  const w = c.assessment, attempted = c.attempted_lookups, prepack = prepackRejections(w);
  // One assessment batch per task, even if a prior failed attempt preceded a discarded valid body.
  if (w.tasks !== c.rounds || w.batches + prepack !== w.tasks ||
      w.validated > w.tasks - prepack || w.validated_tasks < attempted || c.rounds > attempted + 1) return false;
  if (done < attempted) return unfinishedTargetStops.has(c.stop) && c.rounds === attempted && w.validated_tasks === c.rounds;
  const extra = c.rounds > attempted;
  if (preAssessmentStops.has(c.stop)) return c.rounds === 0;
  switch (c.stop) {
    case "exhausted": return done === 2 && !extra;
    case "no_progress": return done > 0 && !extra;
    case "repeat_query": case "exclusion_limit": case "query_limit": return done < 2 && !extra;
    case "sufficient": return extra && w.validated_tasks === c.rounds;
    case "no_clue": return done < 2 && w.validated_tasks === c.rounds;
    case "assessment_unavailable": return extra && w.validated_tasks === c.rounds - 1;
    case "deadline": case "search_degraded": return true;
    case "stale_evidence": return extra;
    default: return false;
  }
}

function validCertifiedCall(c, index, t, mode, scope, partial = false, tail = false) {
  const fields = partial ? [...callFields, "timing"] : callFields;
  const prefix = partial && tail && c?.stop === "prefix_only";
  if (!shape(c, fields) || c.call !== index || !t.successful || t.client_us > 21600000000 ||
      typeof c.target_decision_fallback !== "boolean" || ![c.reranking, c.assessment, c.abandoned_reranking].every(validWork) ||
      c.reranking.requests + c.assessment.requests + c.abandoned_reranking.requests > t.provider_attempts ||
      !prefix && t.rerank_http_us > 0 && c.reranking.requests + c.abandoned_reranking.requests === 0 ||
      !prefix && t.assessment_http_us > 0 && c.assessment.requests === 0 ||
      !count(c.rounds) || c.rounds > 2 || !count(c.attempted_lookups) || c.attempted_lookups > c.rounds ||
      !Array.isArray(c.lookups) || c.lookups.length < 1 || c.lookups.length > 1 + c.attempted_lookups ||
      1 + c.attempted_lookups - c.lookups.length > 1 || !c.lookups.every((l, n) => validLookup(l, n, scope))) return false;
  const scored = sum(c.lookups, "scored"), degraded = sum(c.lookups, "degraded"), done = c.lookups.length - 1;
  if (c.reranking.tasks !== scored + degraded || c.reranking.validated_tasks !== scored ||
      !workKeys.every(k => c.reranking[k] === c.lookups.reduce((n, l) => n + l.reranking[k], 0)) ||
      c.abandoned_reranking.tasks > 1 || done === c.attempted_lookups && !emptyWork(c.abandoned_reranking)) return false;
  if (c.target_decision_fallback) {
    const target = c.lookups.at(-1);
    if (mode !== "decision_hop" || prefix || c.stop !== "search_degraded" ||
        done === 0 || c.rounds !== done || c.attempted_lookups !== done ||
        target.degraded !== 1 || target.reasons.optional_provider_failure !== 1 ||
        (target.reasons.projection_unhealthy ?? 0) !== 0 || !emptyWork(c.abandoned_reranking)) return false;
  }
  if (mode === "ordinary") return !prefix && c.stop === "off" && c.rounds === 0 && emptyWork(c.assessment) && emptyWork(c.abandoned_reranking);
  if (prefix) return c.rounds === c.assessment.tasks && c.rounds === c.assessment.validated_tasks &&
    c.assessment.validated === c.assessment.validated_tasks && c.rounds === c.attempted_lookups && done === c.attempted_lookups &&
    emptyWork(c.abandoned_reranking) && c.assessment.batches + prepackRejections(c.assessment) === c.assessment.tasks;
  return stops.has(c.stop) && validAssessment(c, done);
}

function validCertifiedPrefix(row, mode) {
  const p = row.rerank_partial;
  if (!shape(p, ["version", "scope", "calls"]) || p.version !== 1 || p.scope !== "certified_lower_bound" ||
      !unavailableReasons.includes(row.rerank_unavailable) || row.trial_outcome.failure === "initial_recall" || !Array.isArray(p.calls) ||
      p.calls.length < 1 || p.calls.length > row.memory_calls) return false;
  const scope = p.calls[0]?.lookups?.[0]?.before?.membership;
  if (!validSourceMembership(scope)) return false;
  const recallIndices = row.timing?.calls.flatMap((c, i) => c.tool === "recall_memory" ? [i] : []);
  return p.calls.every((c, i) => count(c?.call) && c.call < row.memory_calls && c.timing?.tool === "recall_memory" &&
    (i > 0 ? c.call > p.calls[i-1].call : c.call === 0) &&
    (!recallIndices || c.call === recallIndices[i] && isDeepStrictEqual(c.timing, row.timing.calls[c.call])) &&
    validCallTiming(c.timing, c.call, row, mode) &&
    validCertifiedCall(c, c.call, c.timing, mode, scope, true, i === p.calls.length - 1));
}

// A generic search_degraded stop can be a projection/SQL failure or an abandoned target, not a healthy optional rerank.
const fallbackStops = new Set(["initial_degraded", "assessment_unavailable", "deadline", "search_degraded"]);

function optionalFallbackProved(c, mode) {
  if (!c) return false;
  if (mode === "ordinary") return c.lookups[0].degraded > 0;
  switch (c.stop) {
    case "initial_degraded": return c.lookups[0].degraded > 0;
    case "assessment_unavailable": return c.rounds > c.attempted_lookups && c.assessment.validated_tasks === c.rounds - 1 &&
      c.assessment.failed + c.assessment.interrupted_tasks > 0;
    case "deadline": return true; // The independently attested whole budget may expire before any Decision dispatch.
    case "search_degraded": return c.target_decision_fallback === true;
    default: return false;
  }
}

function healthyReturnedRecall(row) {
  const first = row.rerank?.calls[0];
  const optional = row.rerank?.optional_fallback_only === true && optionalFallbackProved(first, strategy(row.policy));
  return row.timing?.calls[0]?.successful === true &&
    !["projection_unavailable", "authorization_changed"].includes(row.rerank_unavailable) &&
    (optional || !row.degraded && !fallbackStops.has(first?.stop));
}

function validOrdinaryFinal(row) {
  const m = row.rerank;
  const after = m.calls[0].lookups[0].after;
  return m.final_union === "verified" && isDeepStrictEqual(after.membership, row.membership) &&
    after.text_coverage === row.initial_supporting_text_coverage &&
    cutoffs.every((k, n) => after.recall[n] === row["recall_at_" + k]);
}

function validVerifiedHopUnion(row) {
  if (row.rerank.final_union !== "verified") return true;
  const lookups = row.rerank.calls.flatMap(c => c.lookups);
  const hydrated = row.membership.candidate_union.map((_, i) =>
    lookups.reduce((seen, l) => (seen | l.hydrated[i]) >>> 0, 0));
  return subset(row.membership.candidate_union, hydrated);
}

// A missing measurement is not a proven empty shortlist. Legacy rows do not use this reader.
export function validRerankScore(row, mode) {
  const o = row?.trial_outcome;
  if (!shape(row, [...scoreRequired, ...meanFields, ...answerCounts], optionalScore) ||
      typeof row.initial_empty !== "boolean" || !count(row.answer_words) || row.initial_empty && row.recall_at_10 !== 0 ||
      mode !== "decision_hop" && mode !== "ordinary" || row?.policy !== (mode === "decision_hop" ? "single" : "multi_turn") ||
      row.condition !== "off" || typeof row.completed !== "boolean" || typeof row.degraded !== "boolean" ||
      !hash(row.initial_sha256) ||
      !meanFields.every(k => fraction(row[k])) || ![0, 1].includes(row.exact_match) ||
      row.recall_at_1 > row.recall_at_5 || row.recall_at_5 > row.recall_at_10 ||
      !answerCounts.every(k => count(row[k])) || row.valid_citations > row.citations ||
      row.usage_unavailable + row.usage_unreconciled > row.provider_calls ||
      row.memory_calls < 1 || row.memory_calls > 8 || mode === "decision_hop" && row.memory_calls !== 1 ||
      ![row.initial_ms, row.full_ms, row.elapsed_ms].every(v => duration(v) && v <= 21600000) ||
      (row.completed || Object.hasOwn(row, "reader_input_version") || Object.hasOwn(row, "reader_input_sha256")) &&
        (row.reader_input_version !== "memory-calls-v1" || !hash(row.reader_input_sha256)) ||
      row.first_reader_version !== "first-reader-v1" || !hash(row.first_reader_sha256) ||
      !shape(o, ["version", "hit_at_1", "hit_at_5", "hit_at_10", "all_at_1", "exact_match_with_all_valid_quotes", "reader_timed_out"], ["failure"]) ||
      o.version !== 1 || typeof o.reader_timed_out !== "boolean" ||
      !cutoffs.every(k => o[`hit_at_${k}`] === (row[`recall_at_${k}`] > 0)) ||
      o.all_at_1 !== (row.recall_at_1 === 1) || row.all_support_at_5 !== (row.recall_at_5 === 1) ||
      row.all_support_retrieved !== (row.recall_at_10 === 1) ||
      o.exact_match_with_all_valid_quotes !== (row.completed && row.exact_match === 1 && row.cited_gold_source_coverage === 1) ||
      o.exact_match_with_all_valid_quotes && !row.valid_citations ||
      (row.completed ? o.failure !== undefined : !["initial_recall", "reader_error"].includes(o.failure) || row.exact_match !== 0 || row.f1 !== 0) ||
      row.timing !== undefined && !validTiming(row, mode)) return false;
  const m = row.rerank;
  if (m === undefined) return row.membership === undefined &&
    (!Object.hasOwn(row, "rerank_unavailable") || unavailableReasons.includes(row.rerank_unavailable)) &&
    (!Object.hasOwn(row, "rerank_partial") || validCertifiedPrefix(row, mode));
  if (Object.hasOwn(row, "rerank_unavailable") || Object.hasOwn(row, "rerank_partial") || !shape(m, ["version", "complete", "initial_search_us", "optional_fallback_only", "final_union", "calls"]) ||
      m.version !== 1 || m.complete !== true || !["verified", "lower_bound"].includes(m.final_union) ||
      !validMembership(row.membership, row.recall_at_10) ||
      !validSourceCounts(cutoffs.map(k => row[`recall_at_${k}`]), row.membership.gold_count) ||
      typeof m.optional_fallback_only !== "boolean" ||
      m.optional_fallback_only && (!row.degraded || !row.timing?.calls[0]?.successful) ||
      !row.timing || !count(m.initial_search_us) || m.initial_search_us > row.timing.calls[0].server_us ||
      m.final_union === "lower_bound" && !equalWords(row.membership.candidate_union, row.membership.returned_top10) ||
      !Array.isArray(m.calls)) return false;
  const calls = row.timing.calls.flatMap(({ tool }, i) => tool === "recall_memory" ? [i] : []);
  return m.calls.length === calls.length &&
    m.calls.every((c, i) => validCertifiedCall(c, calls[i], row.timing.calls[calls[i]], mode, row.membership)) &&
    (!m.optional_fallback_only || optionalFallbackProved(m.calls[0], mode)) &&
    (!fallbackStops.has(m.calls[0].stop) || row.degraded) &&
    (m.calls[0].stop !== "initial_degraded" || m.optional_fallback_only) &&
    (mode === "ordinary" ? validOrdinaryFinal(row) : validVerifiedHopUnion(row));
}

function orderMetrics(orders) {
  if (!orders.length) return null;
  const out = { supporting_text_coverage: sum(orders, "text_coverage") / orders.length };
  for (const [index, k] of cutoffs.entries()) {
    const r = orders.map(order => order.recall[index]);
    out[`recall_at_${k}`] = r.reduce((s, v) => s + v, 0) / r.length;
    out[`hit_at_${k}`] = r.filter(v => v > 0).length / r.length;
    out[`all_at_${k}`] = r.filter(v => v === 1).length / r.length;
  }
  return out;
}

function stage(values, attempted) {
  const losses = { outside_channels: 0, hydration_loss: 0, grouping_loss: 0, refinement_gained: 0,
    refinement_displaced: 0, preselection_loss: 0, below_shortlist: 0, other_below_shortlist: 0,
    before_not_retained: 0, after_not_retained: 0, recovered: 0, displaced: 0 };
  const reasonCounts = Object.fromEntries(reasons.map(reason => [reason, 0]));
  for (const l of values) {
    for (const reason of reasons) reasonCounts[reason] += l.reasons[reason] ?? 0;
    const channels = pop(l.channels), hydrated = pop(l.hydrated), shortlist = pop(l.shortlist);
    const before = l.before.membership.returned_top10, after = l.after.membership.returned_top10;
    losses.outside_channels += l.before.membership.gold_count - channels;
    losses.hydration_loss += channels - hydrated;
    losses.grouping_loss += pop(l.before_grouping.map((v, i) => (v & ~l.after_grouping[i]) >>> 0));
    losses.refinement_gained += pop(l.after_refinement.map((v, i) => (v & ~l.after_grouping[i]) >>> 0));
    losses.refinement_displaced += pop(l.after_grouping.map((v, i) => (v & l.preselection[i] & ~l.after_refinement[i]) >>> 0));
    losses.preselection_loss += pop(l.after_grouping.map((v, i) => (v & ~l.preselection[i]) >>> 0));
    losses.below_shortlist += pop(l.preselection.map((v, i) => (v & ~l.shortlist[i]) >>> 0));
    losses.other_below_shortlist += pop(l.preselection.map((v, i) => (v & ~(l.after_grouping[i] | l.after_refinement[i])) >>> 0));
    losses.before_not_retained += shortlist - pop(before);
    losses.after_not_retained += shortlist - pop(after);
    losses.recovered += pop(after.map((v, i) => (v & ~before[i]) >>> 0));
    losses.displaced += pop(before.map((v, i) => (v & ~after[i]) >>> 0));
  }
  return { attempted, measured: values.length, scored: sum(values, "scored"), degraded: sum(values, "degraded"),
    skipped: sum(values, "skipped"), failed: sum(values, "failed"), unscored: attempted - values.length,
    grouping: values.length ? "disabled" : null,
    reasons: reasonCounts, before: orderMetrics(values.map(l => l.before)), after: orderMetrics(values.map(l => l.after)),
    losses: values.length ? losses : null };
}

function work(calls, phase) {
  if (!calls.length) return null;
  const values = calls.map(call => call[phase]);
  const total = Object.fromEntries(workKeys.map(k => [k, sum(values, k)]));
  if (!Object.values(total).every(count)) return null;
  total.prepack_rejections = total.requests + total.not_dispatched - total.batches - total.retries;
  total.unknown_model_requests = total.requests - total.model_reported;
  for (const k of tokenKinds) {
    total[`unknown_${k}_requests`] = total.requests - total[`${k}_reports`];
    if (total[`${k}_reports`] === 0) total[`${k}_tokens`] = null;
  }
  return total;
}

function quantiles(values) {
  if (!values.length) return undefined;
  values.sort((a, b) => a - b);
  return Object.fromEntries([50, 95, 99].map(p => [`p${p}_ms`, values[Math.ceil(values.length * p / 100) - 1]]));
}

function certifiedLowerBound(rows) {
  const prefixes = rows.flatMap(row => row.rerank_partial ? [row.rerank_partial] : []);
  if (!prefixes.length) return null;
  const calls = prefixes.flatMap(p => p.calls);
  return { scope: "certified_lower_bound", rows: prefixes.length, recall_calls: calls.length,
    initial_lookups: calls.filter(c => c.call === 0).length,
    targeted_lookups: calls.reduce((n, c) => n + c.lookups.length - 1, 0),
    later_recall_lookups: calls.filter(c => c.call > 0).length,
    work: { reranking: work(calls, "reranking"), assessment: work(calls, "assessment"),
      abandoned_reranking: work(calls, "abandoned_reranking") } };
}

// rows must already be roster- and score-validated. Projection contains no per-question IDs or raw exchange data.
export function rerankCellEvidence(rows, roster = expected) {
  const proved = rows.filter(row => row.rerank !== undefined), timed = rows.filter(row => row.timing !== undefined);
  const first = proved.map(row => row.rerank.calls[0]);
  const calls = proved.flatMap(row => row.rerank.calls);
  const later = proved.flatMap(row => row.rerank.calls.slice(1));
  const reasonCounts = Object.fromEntries(unavailableReasons.map(reason =>
    [reason, rows.filter(row => row.rerank_unavailable === reason).length]));
  reasonCounts.unclassified = rows.filter(row => row.rerank === undefined && row.rerank_unavailable === undefined).length;
  reasonCounts.missing_score = roster - rows.length;
  const rerank_summary = { version: 1, expected: roster, proof_rows: proved.length, proof_unavailable: roster - proved.length,
    optional_fallback_rows: proved.filter(row => row.rerank.optional_fallback_only).length,
    unavailable_reasons: reasonCounts,
    certified_lower_bound: certifiedLowerBound(rows),
    final_union: { verified: proved.filter(row => row.rerank.final_union === "verified").length,
      lower_bound: proved.filter(row => row.rerank.final_union === "lower_bound").length, unavailable: roster - proved.length },
    initial: stage(first.map(c => c.lookups[0]), roster),
    followups: { hop_1: stage(first.flatMap(c => c.lookups.slice(1, 2)), first.filter(c => c.attempted_lookups >= 1).length),
      hop_2: stage(first.flatMap(c => c.lookups.slice(2, 3)), first.filter(c => c.attempted_lookups >= 2).length),
      later_recall: stage(later.flatMap(c => c.lookups), sum(later, "attempted_lookups") + later.length) },
    work: { reranking: work(calls, "reranking"), assessment: work(calls, "assessment"),
      abandoned_reranking: work(calls, "abandoned_reranking") } };
  const best = timed.filter(healthyReturnedRecall);
  const failed = timed.filter(row => !row.completed);
  const latencies = Object.fromEntries(Object.entries({
    initial_search: best.flatMap(row => count(row.rerank?.initial_search_us) ? [row.rerank.initial_search_us / 1000] : []),
    returned_recall: best.map(row => row.initial_ms), time_to_answer: timed.filter(row => row.completed).map(row => row.full_ms),
    time_to_failure: failed.map(row => row.full_ms),
  }).map(([key, v]) => [key, quantiles(v)]).filter(([, v]) => v !== undefined));
  const successful_timings = timed.length ? { version: "rerank-timing-v1", ...latencies,
    failed_answers: failed.length, timed_out_answers: failed.filter(r => r.trial_outcome.reader_timed_out).length,
    reader_timeouts: sum(timed.map(row => row.timing), "reader_timeouts") } : undefined;
  const completed = rows.filter(row => row.completed).length;
  const axis = { condition: "off", expected: roster, observed: rows.length, completed,
    missing: roster - rows.length, failed: rows.length - completed, degraded_initial_searches: rows.filter(row => row.degraded).length,
    all_support_recovery_rate: rows.filter(row => row.all_support_retrieved).length / roster,
    mean: Object.fromEntries(meanFields.map(key => [key, rows.length ? sum(rows, key) / roster : null])),
    ...Object.fromEntries(answerCounts.map(key => [key, rows.length ? sum(rows, key) : null])) };
  const metrics = { expected: roster, available: rows.length, failed: axis.failed, missing: axis.missing,
    degraded: axis.degraded_initial_searches, verified_source_rows: proved.length };
  if (rows.length) {
    for (const k of cutoffs) {
      metrics[`recall_at_${k}`] = axis.mean[`recall_at_${k}`];
      metrics[`hit_at_${k}`] = rows.filter(row => row[`recall_at_${k}`] > 0).length / roster;
      metrics[`all_at_${k}`] = rows.filter(row => row[`recall_at_${k}`] === 1).length / roster;
    }
    metrics.em_with_all_gold_quotes = rows.filter(row => row.trial_outcome.exact_match_with_all_valid_quotes).length / roster;
    metrics.valid_quote_rate = axis.citations ? axis.valid_citations / axis.citations : null;
  }
  if (timed.length) {
    const timings = timed.map(row => row.timing), stages = timings.flatMap(t => t.calls);
    metrics.timing_us = { ...Object.fromEntries(serverStages.map(k => [k, sum(stages, k + "_us")])),
      ...Object.fromEntries(readerStages.map(k => [k, sum(timings, k + "_us")])) };
    metrics.server_provider_attempts = sum(stages, "provider_attempts");
    metrics.reader_retries = sum(timings, "reader_retries");
    metrics.reader_timeouts = sum(timings, "reader_timeouts");
    metrics.total_time_to_failure_ms = failed.length ? sum(failed, "full_ms") : null;
  }
  return { axis, metrics, rerank_summary, successful_timings, timed_observations: timed.length };
}

export function pairRerankReaders(single, multi, roster = expected) {
  const byID = new Map(multi.map(row => [row.question_id, row]));
  const pair = { wins: 0, losses: 0, ties: 0, unpaired: roster, mismatched: 0, unavailable: 0, incomplete: roster };
  for (const a of single) {
    const b = byID.get(a.question_id);
    if (!a.completed || !b?.completed) continue;
    pair.incomplete--;
    if (!a.rerank || !b.rerank || a.membership.ordinal_sha256 !== b.membership.ordinal_sha256 ||
        a.membership.gold_count !== b.membership.gold_count || !a.first_reader_sha256 || !b.first_reader_sha256) {
      pair.unavailable++;
      continue;
    }
    if (a.first_reader_sha256 !== b.first_reader_sha256) {
      pair.mismatched++;
      continue;
    }
    pair[b.exact_match > a.exact_match ? "wins" : b.exact_match < a.exact_match ? "losses" : "ties"]++;
    pair.unpaired--;
  }
  return pair;
}

const identityFields = ["version", "recall_trial", "run_id", "run_attempt", "workflow_run_id", "pr_number", "source_revision",
  "source_repository", "base_revision", "image", "registry_sha256", "manifest_sha256", "seed_version", "seed_image",
  "mapping_sha256", "canonical_sha256", "dataset", "reader_policy", "condition", "evaluation_phase", "retrieval_strategy",
  "answer_workers", "model", "context_window_tokens", "embedding_model", "embedding_dimensions", "scoring_policy", "prompt_sha256",
  "history_policy", "text_followup_policy", "rerank_binding"];

function boundIdentity(i, dataset, reader, plan, job) {
  const pin = plan.pins?.[dataset.id], name = dataset.id;
  return i?.version === 4 && i.recall_trial === "rerank" && i.run_id === `${plan.runID}-${name}-off-${reader}` && i.run_attempt === 1 &&
    i.workflow_run_id === plan.runID && i.source_repository === repository && i.source_revision === plan.source &&
    i.base_revision === plan.base && i.pr_number === plan.pr && i.image === plan.image && i.registry_sha256 === plan.registryHash &&
    i.manifest_sha256 === plan.manifestHash && i.seed_version === plan.seedVersion && i.dataset === name && i.reader_policy === reader &&
    pin?.image && i.seed_image === pin.image && /^ghcr\.io\/markhuangai\/dense-mem-eval-postgres@sha256:[0-9a-f]{64}$/.test(pin.image) &&
    hash(pin.mapping_sha256) && hash(pin.canonical_sha256) && pin.mapping_sha256 === i.mapping_sha256 &&
    pin.canonical_sha256 === i.canonical_sha256 && i.condition === "off" && i.evaluation_phase === "answers" &&
    !Object.hasOwn(i, "retrieval_pass") && i.retrieval_strategy === strategy(reader) && i.answer_workers === 6 &&
    i.model === "dense-mem-testing" && i.context_window_tokens === 500000 && i.embedding_model === "text-embedding-3-small" &&
    i.embedding_dimensions === 1536 && i.scoring_policy === "public-rag-em-f1-canonical-sources-v2" && hash(i.prompt_sha256) &&
    i.history_policy === "incremental-history-v1" && i.text_followup_policy === "unseen-text-v1" &&
    validRerankJob(job, plan.runID, plan.source) && isDeepStrictEqual(i.rerank_binding, job);
}

// Decision work is derived from separate typed receipts. Owned embedding usage is never included in Decision accounting.
const embeddingAmounts = ["input", "output", "total"];
function rerankEmbeddingUsage(usage) {
  const v = usage?.embedding, amounts = embeddingAmounts;
  const mandatory = ["attempts", "available", "unavailable", "partial", ...amounts.map(k => `reported_${k}_tokens`)];
  const optional = amounts.map(k => `reported_${k}_attempts`);
  if (!shape(v, mandatory, optional) || !Object.values(v).every(count) || !v.attempts || v.attempts > maxMatchedAttempts ||
      v.attempts !== v.available + v.unavailable + v.partial) return undefined;
  for (const k of amounts) {
    const reports = v[`reported_${k}_attempts`] ?? 0;
    if (reports < v.available || reports > v.available + v.partial || !reports && v[`reported_${k}_tokens`] !== 0) return undefined;
  }
  return v;
}

// A qualifying lost response has an independently matched, owned request/span but no reported usage.
// Keep partial observations out of the complete cell's server-token view.
export function rerankEmbeddingEvidence(report, complete) {
  const v = rerankEmbeddingUsage(report.server_usage);
  if (!v) return {};
  if (complete && report.complete === true && report.capture_complete === true) return { server_usage: { embedding: v } };
  const fields = Object.fromEntries(embeddingAmounts.map(k => {
    const reported = v[`reported_${k}_attempts`] ?? 0;
    return [k, { reported_attempts: reported, unreported_matched_attempts: v.attempts - reported,
      reported_tokens: reported ? v[`reported_${k}_tokens`] : null }];
  }));
  return { embedding_transport: { version: 1, scope: "matched_http_lower_bound",
    matched_http_attempts: v.attempts, unmatched_http_attempts: null,
    fully_reported_attempts: v.available, partially_reported_attempts: v.partial, unavailable_usage_attempts: v.unavailable,
    usage: fields } };
}

const matchedUsageKeys = ["attempts", "available", "unavailable", "partial", "reported_input_tokens",
  "reported_output_tokens", "reported_total_tokens"];
const matchedUsageCounts = ["reported_input_attempts", "reported_output_attempts"];
// The run's protected ledger caps timing at 8 Recall calls per question and 512 intervals per call.
const maxMatchedAttempts = expected * 8 * 512;

function certifiedDecisionFloor(summary, phase) {
  const names = phase === "reranking" ? ["reranking", "abandoned_reranking"] : ["assessment"];
  // Full and prefix measurements come from disjoint rows; an abandoned target is disjoint from completed lookups.
  const values = [summary.work, summary.certified_lower_bound?.work].flatMap(group =>
    names.map(name => group?.[name]).filter(Boolean));
  const field = k => values.reduce((n, w) => n + (w[k] ?? 0), 0);
  // Logical tasks, prepack, and other non-dispatch work are never physical HTTP.
  return { attempts: field("requests"),
    input: { reports: field("input_reports"), tokens: field("input_tokens") },
    output: { reports: field("output_reports"), tokens: field("output_tokens") } };
}

function matchedDecisionPhase(v, applicable, floor, exactRoster) {
  const empty = state => ({ state, matched_http_attempts: null, unmatched_http_attempts: null, reconciliation: null, usage: null });
  if (!applicable) return empty(v === undefined ? "not_applicable" : "invalid");
  if (v === undefined) return empty("unavailable");
  if (!shape(v, matchedUsageKeys, matchedUsageCounts) || !Object.values(v).every(count) ||
      !v.attempts || v.attempts > maxMatchedAttempts || v.available !== 0 ||
      v.attempts !== v.partial + v.unavailable || v.reported_total_tokens !== 0) return empty("invalid");
  const inputs = v.reported_input_attempts ?? 0, outputs = v.reported_output_attempts ?? 0;
  if (Math.max(inputs, outputs) > v.partial || inputs + outputs < v.partial ||
      v.reported_input_tokens > inputs * 2 ** 31 || v.reported_output_tokens > outputs * 2 ** 31) return empty("invalid");
  const extraAttempts = v.attempts - floor.attempts;
  if (extraAttempts < 0 || exactRoster && extraAttempts !== 0) return empty("invalid");
  for (const k of ["input", "output"]) {
    const additionalReports = (v[`reported_${k}_attempts`] ?? 0) - floor[k].reports;
    const additionalTokens = v[`reported_${k}_tokens`] - floor[k].tokens;
    // Extra observations cannot turn an already-certified missing usage field into a newly reported one.
    if (additionalReports < 0 || additionalReports > extraAttempts ||
        additionalTokens < 0 || additionalTokens > additionalReports * 2 ** 31) return empty("invalid");
  }
  const usage = (reported, tokens) => ({ reported_attempts: reported, unreported_matched_attempts: v.attempts - reported,
    reported_tokens: reported ? tokens : null });
  return { state: "matched_http_lower_bound", matched_http_attempts: v.attempts, unmatched_http_attempts: null,
    reconciliation: exactRoster ? "exact_closed_roster" : "includes_certified_floor",
    usage: { attempts_with_some_usage: v.partial, attempts_without_usage: v.unavailable,
      input: usage(inputs, v.reported_input_tokens), output: usage(outputs, v.reported_output_tokens) } };
}

// Counts come from authenticated transport plus an independently matched HTTP interval, not from order or task outcome.
// Even if runtime capture or later ranking proof is incomplete, a verified receipt is an observed minimum for the cell.
export function rerankDecisionTransport(report, derived, reader) {
  const raw = report.server_usage, summary = derived.rerank_summary;
  const exactRoster = report.complete === true && report.capture_complete === true && !report.failure && !report.capture_failure &&
    derived.axis.completed === summary.expected && summary.proof_rows === summary.expected && derived.timed_observations === summary.expected;
  return { version: 1, scope: "matched_http_lower_bound", capture_complete: typeof report.capture_complete === "boolean" ? report.capture_complete : null,
    coverage: { expected_rows: summary.expected, score_rows: derived.axis.observed,
      rows_with_verified_timing: derived.timed_observations, rows_with_order_proof: summary.proof_rows },
    phases: { reranking: matchedDecisionPhase(raw?.decision_rerank, true, certifiedDecisionFloor(summary, "reranking"), exactRoster),
      assessment: matchedDecisionPhase(raw?.decision_assessment, reader === "single", certifiedDecisionFloor(summary, "assessment"), exactRoster) } };
}

export function closedDecisionTransport(transport, reader) {
  const exact = p => p?.state === "matched_http_lower_bound" && p.reconciliation === "exact_closed_roster";
  const phases = transport?.phases;
  return exact(phases?.reranking) && (reader === "single" ? exact(phases.assessment) : phases.assessment?.state === "not_applicable");
}

function parseCell(dataset, reader, reports, plan, validPlan, jobs) {
  const matches = reports.filter(r => r?.identity?.dataset === dataset.id && r.identity.reader_policy === reader);
  const bad = failure => ({ public: { reader_policy: reader, expected, completed: null, complete: false, failure }, rows: [] });
  if (!validPlan || !dataset.corpus) return bad("invalid locked campaign");
  if (matches.length !== 1) return bad(matches.length ? "duplicate reader reports" : "reader report missing");
  const r = matches[0], key = cellKey(dataset.id, reader);
  if (r.transfer_mismatch !== false || !boundIdentity(r.identity, dataset, reader, plan, jobs.get(key)) || !hash(r.scores_sha256)) {
    return bad("artifact transfer or reader identity mismatch");
  }
  if (r.expected_answers !== expected || r.corpus_rows !== dataset.corpus.rows || !Array.isArray(r.comparison_matrix) ||
      r.comparison_matrix.length !== 1 || !Array.isArray(r.scores) || r.scores.length > expected) return bad("invalid reader roster");
  const seen = new Set(), ids = new Set(Array.from({ length: expected }, (_, n) => `${dataset.adapter}:${n}`));
  for (const row of r.scores) {
    if (!ids.has(row?.question_id) || seen.has(row.question_id) || !validRerankScore(row, strategy(reader))) return bad("invalid numeric reader evidence");
    seen.add(row.question_id);
  }
  const derived = rerankCellEvidence(r.scores), axis = r.comparison_matrix[0], observed = derived.axis;
  if (axis?.policy !== reader || axis.condition !== "off" || ["expected", "observed", "completed", "failed", "missing"].some(k => axis[k] !== observed[k]) ||
      r.completed_answers !== observed.completed || r.scores.length && (axis.all_support_recovery_rate !== observed.all_support_recovery_rate ||
        meanFields.some(k => !fraction(axis.mean?.[k]) || Math.abs(axis.mean[k] - observed.mean[k]) > 1e-10))) {
    return bad("reader score summary does not reconcile");
  }
  const identity = Object.fromEntries(identityFields.map(field => [field, r.identity[field]]));
  const owned_cleanup = r.owned_cleanup === true && hash(r.cleanup_sha256);
  const m = derived.rerank_summary;
  const decision_transport = owned_cleanup ? rerankDecisionTransport(r, derived, reader) : undefined;
  const complete = r.complete === true && r.capture_complete === true && !r.failure && !r.capture_failure &&
    r.model_verified_before_cutoff === true && r.restored_rows === dataset.corpus.rows && owned_cleanup &&
    observed.completed === expected && m.proof_rows === expected && m.work.reranking?.validated_tasks > 0 &&
    (reader !== "single" || m.work.assessment?.validated_tasks > 0) &&
    r.scores.every(healthyReturnedRecall) && closedDecisionTransport(decision_transport, reader);
  return { public: { reader_policy: reader, identity, expected, completed: observed.completed, complete, owned_cleanup,
    scores_sha256: r.scores_sha256, cleanup_sha256: hash(r.cleanup_sha256) ? r.cleanup_sha256 : undefined,
    rerank_summary: m, successful_timings: derived.successful_timings, timed_observations: derived.timed_observations,
    ...(owned_cleanup ? rerankEmbeddingEvidence(r, complete) : {}),
    decision_transport,
    failure: complete ? "" : "incomplete scores, Decisions proof, capture or cleanup" },
    axis: { policy: reader, ...observed }, metrics: derived.metrics, rows: r.scores };
}

export function aggregateRerank(registry, reports, plan) {
  const roster = Array.isArray(registry?.datasets) ? registry.datasets : [];
  const boundedReports = Array.isArray(reports) && reports.length <= 20 ? reports : [];
  const locked = roster.length === datasets.length && datasets.every(name => roster.filter(d =>
    d?.id === name && d.adapter === name && d.questions?.rows === expected && count(d.corpus?.rows) && d.corpus.rows > 0).length === 1);
  const keys = datasets.flatMap(name => readers.map(reader => cellKey(name, reader)));
  const known = new Map(keys.map(key => [key, plan.jobs?.[key]]).filter(([, job]) => validRerankJob(job, plan.runID, plan.source)));
  const distinct = new Set([...known.values()].map(job => job.job_id));
  const bindings = new Set([...known.values()].map(job => JSON.stringify([job.head_ref, job.preview_status_id, job.production_e2e_status_id, job.repository_ci_status_id])));
  const imageBound = id(plan.pr) && typeof plan.image === "string" &&
    plan.image.startsWith(`ghcr.io/${repository}-preview:test-${plan.pr}@sha256:`) && hash(plan.image.split(":").at(-1));
  const valid = locked && plan.trial === "rerank" && plan.repository === repository && id(plan.runID) && id(plan.pr) && rev(plan.source) &&
    rev(plan.base) && seed(plan.seedVersion) && hash(plan.registryHash) && plan.answerWorkers === 6 &&
    imageBound && plan.manifestHash === sha256(JSON.stringify(splitManifest(roster, "rerank"))) &&
    distinct.size === known.size && bindings.size <= 1;
  const prompts = new Set();
  const result = (locked ? roster : datasets.map(name => ({ id: name }))).map(d => {
    const [single, multi] = readers.map(reader => parseCell(d, reader, boundedReports, plan, valid, known));
    const cells = [single, multi].map(c => c.public);
    const admitted = cells.filter(c => c.identity);
    for (const c of admitted) prompts.add(c.identity.prompt_sha256);
    const complete = cells.every(c => c.complete);
    const pairable = admitted.length === 2 && cells.every(c => c.owned_cleanup) &&
      cells[0].identity.prompt_sha256 === cells[1].identity.prompt_sha256;
    return { dataset: d.id, expected: 2 * expected, completed: admitted.length ? sum(admitted, "completed") : null,
      identity: admitted[0]?.identity, complete, owned_cleanup: cells.every(c => c.owned_cleanup === true), cells,
      matrix: [single.axis, multi.axis].filter(Boolean),
      source_metrics: { single: single.metrics, multi_turn: multi.metrics,
        paired_em: pairRerankReaders(pairable ? single.rows : [], pairable ? multi.rows : []) },
      unavailable: admitted.length ? undefined : "no verified reader cell", failure: complete ? "" : "missing or invalid reader evidence" };
  });
  const complete = valid && prompts.size === 1 && known.size === keys.length && Object.keys(plan.jobs).length === keys.length &&
    boundedReports.length === keys.length && result.every(d => d.complete);
  return { workflow_run_id: id(plan.runID) ? plan.runID : undefined, run_attempt: 1,
    source_revision: rev(plan.source) ? plan.source : undefined, source_repository: repository, base_revision: rev(plan.base) ? plan.base : undefined,
    pr_number: id(plan.pr) ? plan.pr : undefined, image: imageBound ? plan.image : undefined, answer_workers: 6,
    registry_sha256: hash(plan.registryHash) ? plan.registryHash : undefined, manifest_sha256: hash(plan.manifestHash) ? plan.manifestHash : undefined,
    seed_version: seed(plan.seedVersion) ? plan.seedVersion : undefined, recall_trial: "rerank", rerank_version: 1, rerank_complete: complete,
    full_public_campaign: false, complete, condition: "off", expected_answers: keys.length * expected,
    completed_answers: result.some(d => d.completed !== null) ? result.reduce((n, d) => n + (d.completed ?? 0), 0) : null,
    datasets: result, failure: complete ? "" : "rerank manifest, settings or reader evidence incomplete" };
}
