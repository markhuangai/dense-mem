import { createHash } from "node:crypto";
import { validSourceMembership, validHopScore, summarizeHop } from "../../../.github/scripts/evaluation-policy.mjs";
import { isDeepStrictEqual } from "node:util";
import { summarizeWeightReplay } from "./weight_replay.mjs";
import { closedDecisionTransport, pairRerankReaders, rerankCellEvidence, rerankDecisionTransport, rerankEmbeddingEvidence, validRerankJob, validRerankScore } from "./rerank-aggregate.mjs";
import { reportedTokens, replayLines } from "./report.mjs";
import { mkdirSync, openSync, fstatSync, closeSync, readSync, writeFileSync } from "node:fs";
import path from "node:path";
import { pathToFileURL, fileURLToPath } from "node:url";

const datasets = ["hotpotqa", "2wikimultihopqa", "musique", "nq_rear", "popqa"];
const readers = ["single", "multi_turn"];
const hash = /^[0-9a-f]{64}$/;
const rev = /^[0-9a-f]{40}$/;
const runNumber = /^[1-9][0-9]{0,19}$/;
const digestImage = /^ghcr\.io\/markhuangai\/[A-Za-z0-9_.:/-]+@sha256:[0-9a-f]{64}$/;
const maxBytes = 64 * 1024 * 1024; // bounded numeric cell, including at most three ranking projections per question
const none = "Unavailable";
const sourceScoreKeys = ["recall_at_1", "recall_at_5", "recall_at_10", "hit_at_1", "hit_at_5", "hit_at_10",
  "all_at_1", "all_at_5", "all_at_10", "initial_supporting_text_coverage", "final_supporting_text_coverage"];
const answerScoreKeys = ["exact_match", "f1", "cited_gold_source_coverage", "em_with_all_gold_quotes", "valid_quote_rate"];
const scoreKeys = [...sourceScoreKeys, ...answerScoreKeys];
const stageKeys = ["sql_only", "provider_only", "overlap", "application", "queue", "backoff", "residual",
  "embedding_http", "assessment_http", "rerank_http", "fusion", "selection", "space_merge", "reader_http", "reader_queue", "reader_backoff"];
const timingKeys = ["initial_search", "returned_recall", "time_to_answer"];
const percentiles = ["p50_ms", "p95_ms", "p99_ms"];
const identityKeys = ["registry_sha256", "canonical_sha256", "mapping_sha256", "seed_image", "scoring_policy", "prompt_sha256",
  "model", "embedding_model", "embedding_dimensions", "context_window_tokens", "answer_workers", "history_policy",
  "text_followup_policy", "seed_version", "retrieval_strategy"];
const isObject = v => v && typeof v === "object" && !Array.isArray(v);
const count = v => Number.isSafeInteger(v) && v >= 0;
const duration = v => Number.isFinite(v) && v >= 0;
const fraction = v => duration(v) && v <= 1;
const digest = bytes => createHash("sha256").update(bytes).digest("hex");
const show = (v, width = 180) => typeof v === "string" && v.length <= width && /^[A-Za-z0-9_.:/@=-]+$/.test(v) ? v : none;

function requireValid(ok, reason) {
  if (!ok) throw new Error(reason);
}

export function readTrialReceipt(filename, expected) {
  requireValid(hash.test(expected || ""), "A locked SHA-256 is required for each saved receipt");
  const fd = openSync(filename, "r");
  try {
    const info = fstatSync(fd);
    requireValid(info.isFile() && info.size <= maxBytes, "Numeric receipt is not a bounded regular file");
    const buffer = Buffer.alloc(info.size + 1);
    let used = 0;
    while (used < buffer.length) {
      const n = readSync(fd, buffer, used, buffer.length - used, null);
      if (n === 0) break;
      used += n;
    }
    const observed = buffer.subarray(0, used);
    requireValid(used === info.size && digest(observed) === expected, "Saved numeric receipt identity mismatch");
    try {
      return { report: JSON.parse(observed.toString("utf8")), sha256: expected };
    } catch {
      throw new Error("Saved numeric receipt is not valid JSON");
    }
  } finally {
    closeSync(fd);
  }
}

// The membership bitset format is shared, but the measured set is not. Derive
// the semantics from the authenticated scorer/trial identity and verified hop
// projection; arbitrary per-row labels cannot grant comparability.
function candidateUnionSemantics(identity, row) {
  if (identity.scoring_policy !== "public-rag-em-f1-canonical-sources-v2") return null;
  if (identity.version === 4 && identity.recall_trial === "rerank") {
    if (row.rerank?.final_union !== "verified") return null;
    if (identity.retrieval_strategy === "decision_hop") return "rerank-decision-hop-rechecked-union-v1";
    if (identity.retrieval_strategy === "ordinary") return "rerank-ordinary-channel-union-v1";
    return null;
  }
  const split = identity.version === 2 && identity.recall_trial === "split";
  const hop = identity.version === 3 && identity.recall_trial === "hop";
  if (identity.retrieval_strategy === "ordinary" && (split || (hop && identity.reader_policy === "multi_turn"))) {
    return "ordinary-prehydration-channel-union-v1";
  }
  if (hop && identity.retrieval_strategy === "generation_hop" && identity.reader_policy === "single" &&
      row.hop?.version === 1 && row.hop.candidate_union_verified === true) {
    return "hop-rechecked-authorized-candidate-union-v1";
  }
  return null;
}

function projectCaseScores(report, identity, axis, dataset, policy) {
  const content = report?.scores;
  requireValid(isObject(report?.identity) && report.identity.run_id === identity.run_id &&
    report.identity.dataset === dataset && report.identity.reader_policy === policy &&
    identityKeys.every(key => report.identity[key] === identity[key]) &&
    report.identity.source_revision === identity.source_revision &&
    report.identity.image === identity.image && report.identity.manifest_sha256 === identity.manifest_sha256 &&
    ["recall_trial","version","source_repository","base_revision","pr_number"].every(key => report.identity[key] === identity[key]) &&
    String(report.identity.workflow_run_id) === String(identity.workflow_run_id) &&
    report.identity.run_attempt === identity.run_attempt &&
    (identity.recall_trial !== "rerank" || isDeepStrictEqual(report.identity.rerank_binding, identity.rerank_binding)) &&
    report.expected_answers === axis.expected && report.completed_answers === axis.completed &&
    Array.isArray(content) && content.length <= axis.expected, "Saved scores differ from the attested reader cell");
  const rows = new Map();
  let completed = 0;
  for (const row of content) {
    requireValid(typeof row?.question_id === "string" && /^[a-z0-9_]+:[0-9]{1,8}$/.test(row.question_id) &&
      row.policy === policy && !rows.has(row.question_id) && typeof row.completed === "boolean" &&
      (!row.completed || [0, 1].includes(row.exact_match)) &&
      (!row.initial_sha256 || hash.test(row.initial_sha256)), "Invalid or duplicate saved question score");
    if (identity.recall_trial === "hop" && row.completed) requireValid(validHopScore(row, identity.retrieval_strategy), "Invalid hop question measurements");
    if (identity.recall_trial === "rerank") {
      const ordinal = row.question_id.slice(dataset.length + 1);
      requireValid(row.question_id.startsWith(`${dataset}:`) && /^(?:0|[1-9][0-9]*)$/.test(ordinal) &&
        Number(ordinal) < axis.expected && validRerankScore(row, identity.retrieval_strategy), "Invalid rerank question measurements");
    }
    if (row.completed) completed++;
    rows.set(row.question_id, { completed: row.completed, exact: row.exact_match, initial: row.initial_sha256,
      rerankProved: row.rerank?.complete === true,
      unionSemantics: candidateUnionSemantics(identity, row),
      membership: projectMembership(row.membership) });
  }
  requireValid(completed === axis.completed && rows.size - completed === axis.failed && axis.expected - rows.size === axis.missing,
    "Saved scores do not account for the verified reader counts");
  return rows;
}

function projectMembership(value) {
  if (value == null) return null;
  requireValid(validSourceMembership(value), "Invalid saved source membership bits or contract");
  return value;
}

function pairedComparison(current, previous, mode) {
  if (!current?.cases || !previous?.cases) return null;
  const rerank = current.isRerank || previous.isRerank;
  if (rerank ? mode === "historical" || !current.custody || !previous.custody ||
      !compatibleRerankScope(current, previous) : comparisonLevel(current, previous, mode) !== "Matched aggregate scope") return null;
  const result = { wins: 0, losses: 0, ties: 0, initialCompared: 0, initialChanged: 0, completedPairs: 0,
    membershipPairs: 0, unionPairs: 0, previousPartial: 0, partialToComplete: 0, previousComplete: 0, completeLost: 0, unionRecovered: 0, unionDisplaced: 0, topRecovered: 0, topDisplaced: 0 };
  for (const [id, a] of current.cases) {
    const b = previous.cases.get(id);
    if (!a.completed || !b?.completed || rerank && (!a.rerankProved || !b.rerankProved)) continue;
    result.completedPairs++;
    result[a.exact > b.exact ? "wins" : a.exact < b.exact ? "losses" : "ties"]++;
    if (a.initial && b.initial) {
      result.initialCompared++;
      if (a.initial !== b.initial) result.initialChanged++;
    }
    const x = a.membership, y = b.membership;
    if (!x || !y || x.version !== y.version || x.ordinal_sha256 !== y.ordinal_sha256 || x.gold_count !== y.gold_count) continue;
    result.membershipPairs++;
    const union = a.unionSemantics !== null && a.unionSemantics === b.unionSemantics;
    if (union) result.unionPairs++;
    let currentHits = 0, previousHits = 0;
    for (let bit = 0; bit < x.gold_count; bit++) {
      const word = bit >>> 5, mask = 1 << (bit & 31);
      const u = Boolean(x.candidate_union[word] & mask), v = Boolean(y.candidate_union[word] & mask);
      const r = Boolean(x.returned_top10[word] & mask), s = Boolean(y.returned_top10[word] & mask);
      if (union && u && !v) result.unionRecovered++;
      if (union && v && !u) result.unionDisplaced++;
      currentHits += Number(r); previousHits += Number(s);
      if (r && !s) result.topRecovered++;
      if (s && !r) result.topDisplaced++;
    }
    if (previousHits > 0 && previousHits < y.gold_count) { result.previousPartial++; if (currentHits === x.gold_count) result.partialToComplete++; }
    if (previousHits === y.gold_count) {result.previousComplete++; if (currentHits < x.gold_count) result.completeLost++;}
  }
  return result;
}

function reportedServerTokens(phases) {
  if (!isObject(phases)) return none;
  const fields = ["input", "output", "total"];
  const totals = { input: 0, output: 0, total: 0 };
  const observed = { input: 0, output: 0, total: 0 };
  let attempts = 0, partial = 0, fully = 0, unknown = false;
  for (const phase of Object.values(phases)) {
    if (!isObject(phase) || ![phase.attempts, phase.available, phase.unavailable, phase.partial].every(count) ||
      phase.attempts !== phase.available + phase.unavailable + phase.partial) return none;
    attempts += phase.attempts;
    partial += phase.partial;
    fully += phase.available;
    const fieldCountsPresent = fields.some(k => phase[`reported_${k}_attempts`] !== undefined);
    for (const k of fields) {
      const total = phase[`reported_${k}_tokens`], reported = phase[`reported_${k}_attempts`];
      if (!count(total)) return none;
      if (fieldCountsPresent) {
        const n = reported ?? 0;
        if (!count(n) || n < phase.available || n > phase.available + phase.partial || (!n && total !== 0)) return none;
        observed[k] += n;
      } else if (phase.partial === 0) {
        observed[k] += phase.available;
      } else {
        // Older partial receipts do not state which zero-valued fields were measured.
        unknown = true;
        observed[k] += phase.available;
      }
      totals[k] += total;
    }
  }
  if (![attempts, partial, fully, ...fields.flatMap(k => [totals[k], observed[k]])].every(count) ||
      !attempts || !fields.some(k => observed[k] || (unknown && totals[k]))) return none;
  const show = fields.map(k => observed[k] || (unknown && totals[k]) ? totals[k].toLocaleString("en-US") : none).join(" / ");
  if (fully === attempts) return show;
  const coverage = unknown ? "some per-field coverage unavailable" : `field attempts ${fields.map(k => observed[k]).join("/")}`;
  return `${show} (${fully} of ${attempts} fully reported, ${partial} partial; ${coverage})`;
}

function projectHostedProvenance(input, campaign, run) {
  if (input == null) return { jobs: new Map(), created: none, sha256: null };
  const { report, sha256 } = input;
  requireValid(hash.test(sha256 || "") && isObject(report) && String(report.run_id) === run &&
    report.run_attempt === 1 && (campaign.run_attempt === undefined || campaign.run_attempt === report.run_attempt) &&
    report.source_revision === campaign.source_revision &&
    typeof report.created_at === "string" && /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d{1,6})?Z$/.test(report.created_at) &&
    Number.isFinite(Date.parse(report.created_at)) && Array.isArray(report.jobs) && report.jobs.length <= 10,
  "Saved Actions metadata differs from the attested campaign");
  const jobs = new Map();
  const jobIDs = new Set();
  for (const { dataset, reader_policy: reader, job_id: job, job_name: name } of report.jobs) {
    requireValid(datasets.includes(dataset) && readers.includes(reader) && runNumber.test(String(job)) &&
      typeof name === "string" && (name === `Evaluate ${dataset} ontology off ${reader}` || name.endsWith(` / Evaluate ${dataset} ontology off ${reader}`)),
    "Saved Actions job does not match an expected reader cell");
    const key = `${dataset}/${reader}`;
    requireValid(!jobs.has(key) && !jobIDs.has(String(job)), "Duplicate job in saved Actions metadata");
    jobs.set(key, String(job));
    jobIDs.add(String(job));
  }
  return { jobs, created: report.created_at, sha256 };
}

function projectReceipt(input, role) {
  if (input == null) return null;
  const { report, sha256 } = input;
  requireValid(isObject(report) && hash.test(sha256 || ""), "Invalid saved comparison receipt");
  const run = String(report.workflow_run_id ?? "");
  requireValid(runNumber.test(run) && rev.test(report.source_revision || "") && digestImage.test(report.image || ""),
    "Saved comparison receipt is missing trusted run, source, or image identity");
  requireValid(Array.isArray(report.datasets) && report.datasets.length <= datasets.length, "Invalid dataset rows in saved receipt");
  const hosted = projectHostedProvenance(input.provenance, report, run);
  const seen = new Set();
  const rows = new Map();
  const isHop = report.recall_trial === "hop";
  const isRerank = report.recall_trial === "rerank";
  const supported = isRerank ? report.rerank_version === 1 && report.hop_complete === undefined && report.split_complete === undefined :
    isHop ? report.hop_version === 1 && report.split_complete === undefined :
    report.recall_trial === "split" && report.split_version === 1 && report.hop_complete === undefined;
  const versioned = supported && (isRerank ? report.rerank_complete === true : isHop ? report.hop_complete === true : report.split_complete === true);
  if (isRerank) requireValid(supported && report.full_public_campaign === false && report.run_attempt === 1 &&
    report.condition === "off" && report.expected_answers === 10000 && report.datasets.length === datasets.length &&
    report.source_repository === "markhuangai/dense-mem" && rev.test(report.base_revision || "") &&
    runNumber.test(report.pr_number || "") && hash.test(report.registry_sha256 || "") && hash.test(report.manifest_sha256 || "") &&
    report.answer_workers === 6, "Invalid saved rerank campaign identity");
  if (run === "50186711595") requireValid(sha256 === "4671792424c4dde602af72dd59c1ffc5ff13756e824934b71c41161b8e53fa9a" &&
    report.source_revision === "fcaa342444cd55d354269ab76a3c6b4adedcaddc", "Locked accepted ordinary reference differs");
  const splitVerified = versioned &&
    report.complete === true && report.full_public_campaign === false && report.run_attempt === 1 &&
    report.datasets.length === datasets.length && report.expected_answers === 10000 && report.completed_answers === report.expected_answers &&
    report.datasets.every(row => row?.complete === true && row.owned_cleanup === true && row.expected === 2000 && row.completed === 2000 &&
      Array.isArray(row.cells) && row.cells.length === 2 && Array.isArray(row.matrix) && row.matrix.length === 2 &&
      readers.every(reader => row.cells.some(cell => cell?.reader_policy === reader && cell.complete === true && cell.expected === 1000 &&
        cell.completed === 1000 && cell.owned_cleanup === true && !cell.failure) && row.matrix.some(axis => axis?.policy === reader &&
          axis.expected === 1000 && axis.completed === 1000 && axis.failed === 0 && axis.missing === 0)));
  for (const row of report.datasets) {
    requireValid(isObject(row) && datasets.includes(row.dataset) && !seen.has(row.dataset), "Unknown or duplicate dataset in saved receipt");
    seen.add(row.dataset);
    if (row.unavailable !== undefined && row.unavailable !== false) continue;
    const id = row.identity;
    requireValid(isObject(id) && id.dataset === row.dataset && String(id.workflow_run_id ?? "") === run &&
      id.source_revision === report.source_revision && id.image === report.image &&
      hash.test(id.registry_sha256 || "") && hash.test(id.canonical_sha256 || ""),
    "Dataset report identity differs from the campaign receipt");
    requireValid(Array.isArray(row.matrix) && row.matrix.length <= readers.length, "Invalid reader rows in saved receipt");
    const rerankFiles = new Map();
    for (const axis of row.matrix) {
      const p = axis?.policy;
      const key = `${row.dataset}/${p}`;
      requireValid(readers.includes(p) && !rows.has(key), "Unknown or duplicate reader axis in saved receipt");
      requireValid([axis.expected, axis.completed, axis.failed, axis.missing].every(count) && axis.expected > 0 &&
        axis.expected === axis.completed + axis.failed + axis.missing, "Reader counts do not reconcile");
      const cell = row.cells?.find(cell => cell.reader_policy === p);
      const identity = axis.identity ?? cell?.identity ?? id;
      requireValid(isObject(identity) && identity.dataset === row.dataset && String(identity.workflow_run_id ?? "") === run &&
        identity.source_revision === report.source_revision && identity.image === report.image &&
        identity.registry_sha256 === id.registry_sha256 && identity.canonical_sha256 === id.canonical_sha256 &&
        (identity.reader_policy === undefined || identity.reader_policy === p), "Reader report identity differs from the dataset");
      const metrics = row.source_metrics?.[p];
      const timing = axis.successful_timings ?? cell?.successful_timings ?? row.successful_timings?.[p];
      const numeric = {};
      for (const metric of scoreKeys) {
        const value = metrics?.[metric] ?? axis.mean?.[metric] ?? axis[metric];
        if (value !== undefined && value !== null) {
          requireValid(fraction(value), "Score outside its numeric range");
          numeric[metric] = value;
        }
      }
      const times = {};
      for (const group of [...timingKeys, "time_to_failure"]) for (const quantile of percentiles) {
        const value = timing?.[group]?.[quantile];
        if (value !== undefined && value !== null) {
          requireValid(duration(value), "Timing outside its numeric range");
          times[`${group}.${quantile}`] = value;
        }
      }
      const axisIdentity = Object.fromEntries(identityKeys.map(k => [k, identity[k]]));
      const stages = Object.fromEntries(stageKeys.map(k => [k, duration(metrics?.timing_us?.[k]) ? metrics.timing_us[k] / 1000 : undefined]));
      const withFailures = timing?.version === "hop-timing-v1" || timing?.version === "rerank-timing-v1";
      const activity = { timedObservations:cell?.timed_observations,
        failedAnswers:withFailures ? (timing.failed_answers ?? 0) : undefined,
        timedOutAnswers:withFailures ? (timing.timed_out_answers ?? 0) : undefined,
        degraded: metrics?.degraded, retries: metrics?.reader_retries, timeouts: metrics?.reader_timeouts,
        elapsedFailure: duration(metrics?.total_time_to_failure_ms) ? metrics.total_time_to_failure_ms : undefined,
        calls: axis.memory_calls, readerAttempts: axis.provider_calls, serverAttempts: metrics?.server_provider_attempts, readerUsage: reportedTokens(axis),
        serverUsage: isRerank ? none : reportedServerTokens(cell?.server_usage) };
      const boundRerank = isRerank && cell?.owned_cleanup === true && cell.completed === axis.completed &&
        cell.expected === axis.expected && cell.expected === 1000 && row.cells.filter(c => c?.reader_policy === p).length === 1 &&
        hash.test(cell.scores_sha256 || "") && hash.test(cell.cleanup_sha256 || "") && identity.reader_policy === p &&
        identity.version === 4 && identity.run_attempt === 1 && identity.recall_trial === "rerank" &&
        identity.retrieval_strategy === (p === "single" ? "decision_hop" : "ordinary") && identity.condition === "off" &&
        identity.evaluation_phase === "answers" && identity.pr_number === report.pr_number && identity.base_revision === report.base_revision &&
        identity.source_repository === report.source_repository && identity.manifest_sha256 === report.manifest_sha256 &&
        identity.registry_sha256 === report.registry_sha256 && identity.seed_version === report.seed_version &&
        validRerankJob(identity.rerank_binding, run, report.source_revision) && cell.identity === identity;
      if (isRerank && hosted.jobs.has(key)) {
        requireValid(validRerankJob(identity.rerank_binding, run, report.source_revision) &&
          hosted.jobs.get(key) === identity.rerank_binding.job_id, "Saved Actions job differs from the rerank score cell");
      }
      const individuallyVerified = isRerank ?
        boundRerank && cell.complete === true && !cell.failure && axis.failed === 0 && axis.missing === 0 :
        supported && report.full_public_campaign === false && report.run_attempt === 1 &&
        cell?.complete === true && cell.owned_cleanup === true && !cell.failure &&
        cell.completed === axis.completed && cell.expected === axis.expected && cell.expected === 1000 &&
        row.cells.filter(item => item?.reader_policy === p).length === 1 &&
        axis.failed === 0 && axis.missing === 0 && hash.test(cell.scores_sha256 || "") && hash.test(cell.cleanup_sha256 || "") &&
        identity.version === (isHop ? 3 : 2) && identity.run_attempt === 1 && identity.recall_trial === report.recall_trial &&
        identity.retrieval_strategy === (isHop && p === "single" ? "generation_hop" : "ordinary") && identity.reader_policy === p;
      const completeCell = splitVerified && row.complete === true && row.owned_cleanup === true && individuallyVerified;
      const meta = { seedVersion: show(identity.seed_version ?? report.seed_version), jobID: hosted.jobs.get(key) ?? "",
        scoresHash: show(cell?.scores_sha256), cleanupHash: show(cell?.cleanup_sha256) };
      const rawPairs = row.source_metrics?.paired_em;
      const pairs = [rawPairs?.wins, rawPairs?.losses, rawPairs?.ties, rawPairs?.unpaired].every(count) &&
        rawPairs.wins + rawPairs.losses + rawPairs.ties + rawPairs.unpaired === axis.expected ?
        [rawPairs.wins, rawPairs.losses, rawPairs.ties, rawPairs.unpaired] : null;
      // A partial rerank cell may still have hash-verified observations.
      const artifact = (isRerank ? boundRerank : completeCell || role === "current" && individuallyVerified) && input.artifacts ?
        readTrialReceipt(path.join(input.artifacts, `evaluation-${row.dataset}-off-${p}`, "scores.json"), cell.scores_sha256).report : null;
      if (artifact) {
        const cleanup = readTrialReceipt(path.join(input.artifacts, `evaluation-${row.dataset}-off-${p}`, "cleanup.json"), cell.cleanup_sha256).report;
        requireValid(cleanup.version === (isRerank ? 2 : 1) && cleanup.complete === true && cleanup.run_attempt === 1 &&
          cleanup.run_id === identity.run_id && cleanup.manifest_sha256 === identity.manifest_sha256 &&
          cleanup.scores_sha256 === cell.scores_sha256 &&
          (!isRerank || isDeepStrictEqual(cleanup.rerank_binding, identity.rerank_binding)), "Saved cleanup differs from its attested score artifact");
      }
      const cases = artifact ? projectCaseScores(artifact, identity, axis, row.dataset, p) : null;
      const custody = Boolean(isRerank && artifact && meta.jobID && meta.jobID === identity.rerank_binding.job_id);
      let rerank, decisionTransport, embeddingTransport;
      if (isRerank && artifact) {
        if (custody) rerankFiles.set(p, { scores: artifact.scores, prompt: identity.prompt_sha256 });
        const d = rerankCellEvidence(artifact.scores, axis.expected);
        decisionTransport = rerankDecisionTransport(artifact, d, p);
        const embedding = rerankEmbeddingEvidence(artifact, individuallyVerified);
        requireValid(isDeepStrictEqual(d.rerank_summary, cell.rerank_summary) &&
          isDeepStrictEqual(decisionTransport, cell.decision_transport) &&
          isDeepStrictEqual(d.successful_timings, cell.successful_timings) && d.timed_observations === cell.timed_observations &&
          isDeepStrictEqual(d.metrics, metrics) && isDeepStrictEqual({ policy: p, ...d.axis }, axis) &&
          isDeepStrictEqual(embedding.server_usage, cell.server_usage) &&
          isDeepStrictEqual(embedding.embedding_transport, cell.embedding_transport), "Inconsistent saved rerank metrics");
        if (custody) {
          activity.serverUsage = reportedServerTokens(embedding.server_usage);
          embeddingTransport = embedding.embedding_transport;
        }
        requireValid(!individuallyVerified || (d.rerank_summary.proof_rows === axis.expected &&
          d.rerank_summary.work.reranking?.validated_tasks > 0 && (p !== "single" || d.rerank_summary.work.assessment?.validated_tasks > 0) &&
          closedDecisionTransport(decisionTransport, p)), "Unproven Decision work or transport on a complete rerank cell");
        rerank = d.rerank_summary;
      }
      const verified = completeCell && (!isRerank || custody && hosted.jobs.size === datasets.length * readers.length);
      let hop;
      if (isHop && p === "single" && artifact) {
        hop = summarizeHop(artifact.scores);
        requireValid(hop && isDeepStrictEqual(hop, cell.hop_summary), "Inconsistent hop summary");
      }
      let replay;
      if (artifact && (cell.weight_replay !== undefined || artifact.scores.some(score => score.weight_replay !== undefined))) {
        requireValid(!isHop && !isRerank && p === "single", "Unexpected weight comparison");
        replay = summarizeWeightReplay(artifact.scores);
        requireValid(isDeepStrictEqual(replay, cell.weight_replay), "Inconsistent weight comparison");
      }
      rows.set(key, { hop, isHop, isRerank, rerank, decisionTransport, embeddingTransport, custody, run, base: identity.base_revision, replay, axis, identity: axisIdentity,
        numeric, times, pairs: isRerank ? null : pairs, cases, stages, activity, verified, meta, parity: isRerank ? null : rawPairs,
        timingVersion: show(timing?.version ?? identity.timing_version, 60),
        split: ["split", "hop", "rerank"].includes(identity.recall_trial) || ["split", "hop", "rerank"].includes(report.recall_trial) });
    }
    if (isRerank && rerankFiles.size === readers.length) {
      const a = rerankFiles.get("single"), b = rerankFiles.get("multi_turn");
      const comparable = a.prompt === b.prompt;
      const parity = pairRerankReaders(comparable ? a.scores : [], comparable ? b.scores : []);
      requireValid(isDeepStrictEqual(parity, row.source_metrics?.paired_em), "Inconsistent saved first-reader pairing");
      const current = rows.get(`${row.dataset}/single`);
      current.parity = parity;
      current.pairs = [parity.wins, parity.losses, parity.ties, parity.unpaired];
      current.pairVerified = true;
    }
  }
  return { rows, run, source: report.source_revision, image: report.image, sha256, role, trial: report.recall_trial,
    created: hosted.created, provenanceSha: hosted.sha256 };
}

function compatibleRerankScope(a, b) {
  return a.isRerank && b.isRerank && a.run !== b.run && a.base === b.base && a.axis.expected === b.axis.expected &&
    identityKeys.every(key => a.identity[key] !== undefined && a.identity[key] !== "" && a.identity[key] === b.identity[key]);
}

function comparisonLevel(current, previous, mode) {
  if (!current || !previous) return "No paired reference";
  if (mode === "historical" || !current.split || !previous.split) return "Descriptive only";
  if (current.isRerank || previous.isRerank) {
    if (!current.isRerank || !previous.isRerank) return "Descriptive only (different Decision route)";
    if (!current.verified || !previous.verified) return "Incomplete or unverified rerank evidence";
    return compatibleRerankScope(current, previous) ? "Matched aggregate scope" : "Incompatible rerank scope or base";
  }
  if (!current.verified || !previous.verified) return "Incomplete or unverified split evidence";
  // Retrieval strategy is the named intervention, not an exclusion criterion. All other settings must match.
  const intervention = current.isHop && !previous.isHop && current.axis.policy === "single" &&
    previous.axis.policy === "single" && current.identity.retrieval_strategy === "generation_hop" &&
    previous.identity.retrieval_strategy === "ordinary";
  const diverged = identityKeys.filter(key => !(intervention && key === "retrieval_strategy")).filter(k => current.identity[k] === undefined || previous.identity[k] === undefined ||
    current.identity[k] === "" || previous.identity[k] === "" || current.identity[k] !== previous.identity[k]);
  if (current.axis.expected !== previous.axis.expected) diverged.push("expected");
  return diverged.length ? `Incompatible: ${diverged.join(", ")}` : "Matched aggregate scope";
}

const fmtCount = value => count(value) ? value : none;

function pretty(value, format) {
  if (value === undefined) return none;
  return format === "percent" ? `${(value * 100).toFixed(2)}%` : `${value.toFixed(1)} ms`;
}
function triple(a, b, comparability, format, separator = " | ", missing = none) {
  const present = value => value === undefined ? missing : pretty(value, format);
  const showDelta = a !== undefined && b !== undefined && comparability;
  const delta = !showDelta ? missing : format === "percent" ?
    `${((a - b) * 100).toFixed(2)} pp` :
    `${(a - b).toFixed(1)} ms${b > 0 ? ` (${((a - b) * 100 / b).toFixed(1)}%)` : ""}`;
  return [present(a), present(b), delta].join(separator);
}

function comparableTiming(x, y, matched, group) {
  return matched && x.timingVersion !== none && (x.timingVersion === y.timingVersion ||
    (x.timingVersion === "hop-timing-v1" && y.timingVersion === "split-timing-v1" &&
      (group !== "initial_search" || x.identity.retrieval_strategy === "ordinary")));
}

// Rerank also publishes order, physical-work and custody tables. Put metric
// names in headers instead of repeating a row per field and cell. The compact
// tables carry the same numeric values, missingness and suppressed deltas.
function rerankComparisonLines(next, prev, referenceType) {
  const cells = datasets.flatMap(set => readers.map(policy => {
    const key = `${set}/${policy}`, current = next.rows.get(key), reference = prev?.rows.get(key);
    return { key, current, reference, matched: comparisonLevel(current, reference, referenceType) === "Matched aggregate scope" };
  }));
  const cellTriple = (x, y, matched, format) => triple(x, y, matched, format, " / ", "n/a");
  const lines = ["", "### Final returned source and reader metrics", "",
    "Each value is current / reference / difference; n/a means unavailable, including differences without compatible evidence. Zero is a measured value.", ""];
  for (const [title, keys] of [["Final returned source scores", sourceScoreKeys], ["Reader answer scores", answerScoreKeys]]) {
    lines.push(`#### ${title}`, "", `| Dataset / reader | ${keys.join(" | ")} |`,
      `| --- | ${keys.map(() => "---:").join(" | ")} |`);
    for (const { key, current, reference, matched } of cells) {
      const values = keys.map(metric => cellTriple(current?.numeric[metric], reference?.numeric[metric], matched, "percent"));
      lines.push(`| ${key} | ${values.join(" | ")} |`);
    }
    lines.push("");
  }
  lines.push("### Latency by clock and outcome", "",
    "| Dataset / reader | Clock | p50 | p95 | p99 |", "| --- | --- | ---: | ---: | ---: |");
  for (const { key, current, reference, matched } of cells) {
    const hasFailure = current?.times["time_to_failure.p50_ms"] !== undefined ||
      reference?.times["time_to_failure.p50_ms"] !== undefined;
    for (const group of hasFailure ? [...timingKeys, "time_to_failure"] : timingKeys) {
      const comparable = comparableTiming(current, reference, matched, group);
      const values = percentiles.map(q => {
        const field = `${group}.${q}`;
        return cellTriple(current?.times[field], reference?.times[field], comparable, "ms");
      });
      lines.push(`| ${key} | ${group} | ${values.join(" | ")} |`);
    }
  }
  return lines;
}

function lineFor(receipt, title) {
  return receipt ? `- ${title}: [run ${receipt.run}](https://github.com/markhuangai/dense-mem/actions/runs/${receipt.run}), date ${receipt.created}, runner source \`${receipt.source}\`, image \`${receipt.image}\`, SHA-256 \`${receipt.sha256}\`${receipt.provenanceSha ? `, Actions metadata SHA-256 \`${receipt.provenanceSha}\`` : ""}.` :
    `- ${title}: ${none}.`;
}

function rerankLines(receipt) {
  const rows = datasets.flatMap(d => readers.map(p => {
    const key = `${d}/${p}`, row = receipt.rows.get(key);
    return [key, row?.custody ? row.rerank : null, row?.custody ? row.decisionTransport : null, row?.embeddingTransport];
  }));
  const metric = (stage, name, ranks) => ranks.map(k =>
    `${pretty(stage.before[`${name}_at_${k}`], "percent")}→${pretty(stage.after[`${name}_at_${k}`], "percent")}`).join(" / ");
  const conditional = stage => stage?.measured ? `${stage.measured}/${stage.attempted}: ${metric(stage, "recall", [10])}` :
    stage ? `0/${stage.attempted} measured` : none;
  const lines = ["", "### Same-shortlist Decision reranking", "",
    "Initial compares the first lookup of the first Recall on the same authorized candidates. These before→after rates use only proven order pairs; the full roster and missing proof remain visible. Final returned Recall and answer metrics below are separate. Subsequent lookups are conditional, not another initial measurement.", "",
    "| Dataset / reader | Proof rows / roster (unavailable) | Initial scored / fallback / skipped | R@1 / 5 / 10 | Hit@1 / 5 / 10 | All@1 / 5 / 10 | Complete supporting text |",
    "| --- | ---: | ---: | --- | --- | --- | --- |"];
  for (const [key, row] of rows) {
    const s = row?.initial;
    if (!s?.measured) {
      lines.push(`| ${key} | ${row ? `0/${row.expected} (${row.proof_unavailable})` : none} | ${none} | ${none} | ${none} | ${none} | ${none} |`);
      continue;
    }
    const text = [s.before, s.after].map(v => pretty(v.supporting_text_coverage, "percent")).join("→");
    lines.push(`| ${key} | ${row.proof_rows}/${row.expected} (${row.proof_unavailable}) | ${s.scored} / ${s.degraded} / ${s.skipped} | ${metric(s, "recall", [1,5,10])} | ${metric(s, "hit", [1,5,10])} | ${metric(s, "all", [1,5,10])} | ${text} |`);
  }
  const unknown = rows.flatMap(([key, row]) => {
    if (!row?.proof_unavailable) return [];
    const counts = Object.entries(row.unavailable_reasons).filter(([, n]) => n > 0);
    return [`- ${key}: ${counts.map(([reason, n]) => `${reason.replaceAll("_", " ")} ${n}`).join(", ")}.`];
  });
  if (unknown.length) lines.push("", "Unavailable order proof, by category:", ...unknown);
  lines.push("", "Conditional R@10 before→after uses the observed lookup count. Final union coverage is verified / lower bound / unavailable; a lower bound is not a verified union.", "",
    "| Dataset / reader | Hop lookup 1 | Hop lookup 2 | Later Recall calls | Final union coverage |",
    "| --- | --- | --- | --- | ---: |");
  for (const [key, row] of rows) {
    const f = row?.followups, u = row?.final_union;
    lines.push(`| ${key} | ${conditional(f?.hop_1)} | ${conditional(f?.hop_2)} | ${conditional(f?.later_recall)} | ${u ? `${u.verified} / ${u.lower_bound} / ${u.unavailable}` : none} |`);
  }
  lines.push("", "Initial stage counts are distinct labeled sources, not Evidence fragments. Refinement compares the same cutoff after removing ineligible sources; the below-shortlist count includes displaced eligible sources, with the remaining below-cutoff sources shown separately.", "",
    "| Dataset / reader | Outside channels / missed hydration | Grouping | Refinement gained / displaced | Preselection excluded | Below shortlist (other) | Shortlisted not retained before / after | Recovered / displaced |",
    "| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: |");
  for (const [key, row] of rows) {
    const l = row?.initial.losses;
    lines.push(`| ${key} | ${l ? `${l.outside_channels} / ${l.hydration_loss}` : none} | ${row?.initial.grouping === "disabled" ? "Disabled, verified equal" : none} | ${l ? `${l.refinement_gained} / ${l.refinement_displaced}` : none} | ${fmtCount(l?.preselection_loss)} | ${l ? `${l.below_shortlist} (${l.other_below_shortlist})` : none} | ${l ? `${l.before_not_retained} / ${l.after_not_retained}` : none} | ${l ? `${l.recovered} / ${l.displaced}` : none} |`);
  }
  lines.push("", "### Verified Decision work", "",
    "Configured route: OpenAI Decisions, requested gpt-6-luna, 32,000 request and question input tokens, 10-second timeout, concurrency 4. Returned model counts distinguish the configured identity, another reported identity, and omission; they do not substitute the requested model. Token figures are reported usage, not pricing. Failed logical tasks are distinct from failed attempts. The interruption count covers only tasks canceled or expired after a valid response with no failed receipt. Abandoned target work never counts as a retained comparison. Non-dispatched work does not count as HTTP.", "",
    "| Dataset / reader | Phase | Logical tasks / validated tasks / interruptions / batches / physical HTTP | Not dispatched (prepack) / retries / failed / timeouts | Returned model: configured / other / unavailable | Input / output tokens (unreported requests) |",
    "| --- | --- | ---: | ---: | ---: | --- |");
  for (const [key, row] of rows) for (const phase of ["reranking", "assessment", "abandoned_reranking"]) {
    const w = row?.work[phase];
    if (phase === "abandoned_reranking" && !w?.tasks) continue;
    lines.push(`| ${key} | ${phase} | ${w ? `${w.tasks} / ${w.validated_tasks} / ${w.interrupted_tasks} / ${w.batches} / ${w.requests}` : none} | ${w ? `${w.not_dispatched} (${w.prepack_rejections}) / ${w.retries} / ${w.failed} / ${w.timeouts}` : none} | ${w ? `${w.model_configured} / ${w.model_other} / ${w.unknown_model_requests}` : none} | ${w ? `${fmtCount(w.input_tokens)} / ${fmtCount(w.output_tokens)} (${w.unknown_input_requests} / ${w.unknown_output_requests})` : none} |`);
  }
  lines.push("", "### Independently matched Decision HTTP (lower bounds)", "",
    "These authenticated exchanges may include work without a usable order proof. They overlap with the certified work above and the lookup prefixes below; do not add them. Complete rosters reconcile exactly to their certified physical attempts and reported input/output usage. Unmatched HTTP is unknown when a phase applies. Counts do not show model success or billing, and missing token reports are not zero.", "",
    "| Dataset / reader | Phase | Score / verified timing / order proof rows (roster) | Matched HTTP (minimum) | Reported input / output tokens | Matched attempts missing input / output usage | Certified work reconciliation |",
    "| --- | --- | ---: | ---: | ---: | ---: | --- |");
  for (const [key, , transport] of rows) for (const phase of ["reranking", "assessment"]) {
    const p = transport?.phases[phase], coverage = transport?.coverage;
    const observed = p?.state === "matched_http_lower_bound", usage = p?.usage;
    const matched = observed ? fmtCount(p.matched_http_attempts) :
      p?.state === "not_applicable" ? "Not applicable" : p?.state === "invalid" ? "Invalid receipt" : none;
    const roster = coverage ? `${coverage.score_rows} / ${coverage.rows_with_verified_timing} / ${coverage.rows_with_order_proof} (${coverage.expected_rows})` : none;
    const reconciled = !observed ? none : p.reconciliation === "exact_closed_roster" ? "Exact closed roster" : "Includes certified floor";
    lines.push(`| ${key} | ${phase} | ${roster} | ${matched} | ${observed ? `${fmtCount(usage.input.reported_tokens)} / ${fmtCount(usage.output.reported_tokens)}` : none} | ${observed ? `${usage.input.unreported_matched_attempts} / ${usage.output.unreported_matched_attempts}` : none} | ${reconciled} |`);
  }
  const partialEmbedding = rows.filter(([, , , embedding]) => embedding);
  if (partialEmbedding.length) {
    lines.push("", "### Matched embedding HTTP from incomplete cells (lower bounds)", "",
      "An owned physical attempt can survive a missing reply, timing gap, or missing order proof. Missing usage is unknown, not zero. These attempts are not added to Decision work, complete embedding tokens, or timed server counts; the true total and charges are unknown.", "",
      "| Dataset / reader | Matched HTTP (minimum) | Fully reported / partial / usage unavailable | Reported input / output / total tokens | Matched attempts missing input / output / total usage |",
      "| --- | ---: | ---: | ---: | ---: |");
    for (const [key, , , embedding] of partialEmbedding) {
      const fields = ["input", "output", "total"].map(k => embedding.usage[k]);
      lines.push(`| ${key} | ${embedding.matched_http_attempts} | ${embedding.fully_reported_attempts} / ${embedding.partially_reported_attempts} / ${embedding.unavailable_usage_attempts} | ${fields.map(f => fmtCount(f.reported_tokens)).join(" / ")} | ${fields.map(f => f.unreported_matched_attempts).join(" / ")} |`);
    }
  }
  const prefixes = rows.filter(([, row]) => row?.certified_lower_bound);
  if (prefixes.length) {
    lines.push("", "### Certified lower bounds from incomplete rows", "",
      "Only independently proved lookup prefixes and physical work are shown here. These rows remain unavailable for full comparisons and do not supply an initial-search latency sample. The counts are observed minimums, not a bill.", "",
      "| Dataset / reader | Incomplete rows with proof | Initial / targeted / later Recall lookups | Verified HTTP: rerank / assessment / abandoned target | Observed input / output tokens |",
      "| --- | ---: | ---: | ---: | ---: |");
    for (const [key, row] of prefixes) {
      const p = row.certified_lower_bound;
      const work = ["reranking", "assessment", "abandoned_reranking"].map(k => p.work[k]).filter(Boolean);
      const http = ["reranking", "assessment", "abandoned_reranking"].map(k => fmtCount(p.work[k]?.requests)).join(" / ");
      const tokens = ["input_tokens", "output_tokens"].map(k => {
        const observed = work.map(w => w[k]).filter(count);
        return observed.length ? fmtCount(observed.reduce((n, v) => n + v, 0)) : none;
      }).join(" / ");
      lines.push(`| ${key} | ${p.rows} | ${p.initial_lookups} / ${p.targeted_lookups} / ${p.later_recall_lookups} | ${http} | ${tokens} |`);
    }
  }
  return lines;
}

// Uses only preselected, hash-verified numeric evidence. It does not retrieve
// artifacts, run evaluations, select a control by score, or edit a PR.
export function renderTrialComparison({ current, reference = null, referenceType = "historical", emit = () => {} }) {
  requireValid(["accepted", "saved", "historical"].includes(referenceType), "Invalid saved-reference category");
  const next = projectReceipt(current, "current");
  requireValid(next !== null, "A current locked receipt is required");
  const prev = projectReceipt(reference, referenceType);
  const hop = [...next.rows.values()].some(row => row.isHop);
  const rerank = next.trial === "rerank";
  if (rerank && prev?.run === "50330398182") {
    requireValid(prev.source === "7c28bb307b509fef3f69e3f3f61ab6909f60817c" &&
      prev.sha256 === "3dc1e9e3f40190d68a0cfd633cf0046833dd4c277c58ea11a6710ec94826bf8c" &&
      (!prev.provenanceSha || prev.provenanceSha === "c3f5918f69ff9f5c929f33e8f8ba54e2327b470d11351590df40940513254d90"),
    "Locked historical generation-hop evidence differs");
  }
  const lines = [rerank ? "## Decision rerank evaluation" : hop ? "## Hop Recall evaluation" : "## Split Recall evaluation", "", lineFor(next, "Current"), lineFor(prev, `Reference (${referenceType})`), "",
    "Single-turn is primary. Historical shared-search values are descriptive; aggregate differences do not establish causation. Missing or incompatible values stay unavailable.", "",
  ];
  lines.push("", "| Equal-weight single-turn mean | Metric | Current | Reference | Difference |", "| --- | --- | ---: | ---: | ---: |");
  for (const [title, group] of [["Three multi-hop datasets", datasets.slice(0, 3)], ["Five datasets", datasets]]) {
    for (const metric of ["recall_at_5", "recall_at_1", "recall_at_10", "all_at_10", "exact_match", "initial_supporting_text_coverage", "f1"]) {
      const mean = receipt => {
        const values = group.map(d => receipt?.rows.get(`${d}/single`)?.numeric[metric]);
        return values.every(fraction) ? values.reduce((sum, value) => sum + value, 0) / values.length : undefined;
      };
      const compatible = group.every(d => comparisonLevel(next.rows.get(`${d}/single`), prev?.rows.get(`${d}/single`), referenceType) === "Matched aggregate scope");
      lines.push(`| ${title} | ${metric} | ${triple(mean(next), mean(prev), compatible, "percent")} |`);
    }
  }
  if (hop) {
    lines.push("", "The intervention is generation_hop/single versus ordinary/single. Multi-turn remains ordinary in both runs. Decision adapters are tested synthetically, not used in the live measurements.",
      "", "| Dataset | Partial → all / initially partial | Complete lost / initially complete | First item changed | Top ten recovered / displaced sources | Attempted / completed lookup histograms (0/1/2) | Attested optional degradations | Stops (count) |",
      "| --- | ---: | ---: | ---: | ---: | --- | ---: | --- |");
    for (const d of datasets) {
      const a = next.rows.get(`${d}/single`)?.hop;
      lines.push(a ? `| ${d} | ${a.partial_to_complete} / ${a.initial_partial} | ${a.initially_complete_lost} / ${a.initial_complete} | ${a.first_rank_changed} | ${a.top10_recovered} / ${a.top10_displaced} | ${a.attempted_lookups.join("/")} / ${a.lookups.join("/")} | ${fmtCount(a.optional_degradations)} | ${Object.entries(a.stops).map(([k,n]) => k+":"+n).join(", ")} |` : `| ${d} | ${none} | ${none} | ${none} | ${none} | ${none} | ${none} | ${none} |`);
    }
    lines.push("", "Assessment counts are totals over rows with verified receipts; timeout coverage can be smaller. These counts exclude reader calls and other server work.",
      "", "| Dataset | Assessment attempts / retries / timeouts | Verified count / timeout rows |", "| --- | --- | --- |");
    for (const d of datasets) {
      const a = next.rows.get(`${d}/single`)?.hop?.assessment;
      lines.push(`| ${d} | ${fmtCount(a?.attempts)} / ${fmtCount(a?.retries)} / ${fmtCount(a?.timeouts)} | ${fmtCount(a?.observed)} / ${fmtCount(a?.timeout_observed)} |`);
    }
    lines.push("", "Ranking stages show measured questions and verified candidate unions, then R@1 / R@5 / R@10 / complete-text coverage. Each lookup uses only questions reaching it; the final column is the actual returned ten.",
      "", "| Dataset | Initial | After lookup 1 | After lookup 2 | Final returned |", "| --- | --- | --- | --- | --- |");
    for (const d of datasets) {
      const stages = next.rows.get(`${d}/single`)?.hop?.stages;
      const entries = Array.from({length:4},(_,i) => {
        const b=stages?.[i];
        return !b?.observed ? none : `${b.observed} (${b.verified_candidate_unions} unions): ${[...b.recall_sum,b.text_sum].map(x => pretty(x/b.observed,"percent")).join(" / ")}`;
      });
      lines.push(`| ${d} | ${entries.join(" | ")} |`);
    }
    lines.push("", "Single-request quality versus ordinary multi-turn (same trial, independent retrieval; not a reader-only or causal estimate). Costs are observed work, not prices.",
      "", "| Dataset | Single / multi EM | Single share of multi EM | Single / multi F1 | Single / multi p95 time to answer | Single / multi reader attempts |",
      "| --- | ---: | ---: | ---: | ---: | ---: |");
    for (const d of datasets) {
      const s = next.rows.get(`${d}/single`), m = next.rows.get(`${d}/multi_turn`);
      const pct = v => pretty(v, "percent");
      const ratio = s?.verified && m?.verified && fraction(s.numeric.exact_match) && m.numeric.exact_match > 0 ? pct(s.numeric.exact_match/m.numeric.exact_match) : none;
      lines.push(`| ${d} | ${pct(s?.numeric.exact_match)} / ${pct(m?.numeric.exact_match)} | ${ratio} | ${pct(s?.numeric.f1)} / ${pct(m?.numeric.f1)} | ${pretty(s?.times["time_to_answer.p95_ms"],"ms")} / ${pretty(m?.times["time_to_answer.p95_ms"],"ms")} | ${s?.activity.readerAttempts ?? none} / ${m?.activity.readerAttempts ?? none} |`);
    }
    lines.push("", "Failure timing: measured rows / failed answers / failed answers with one or more reader timeouts. Missing timestamps are not zero.",
      ...datasets.flatMap(d=>readers.map(p=>{const a=next.rows.get(`${d}/${p}`)?.activity;
          return `- ${d}/${p}: ${count(a?.timedObservations) ? a.timedObservations : none} / ${count(a?.failedAnswers) ? a.failedAnswers : none} / ${count(a?.timedOutAnswers) ? a.timedOutAnswers : none}`;})));
    lines.push("", "Initial search is measured before the first hop assessment. Its definition differs from historical single-turn full server Recall; that timing delta is unavailable. Returned Recall and time to answer retain their client clock definitions.", "");
  }
  if (rerank) lines.push(...rerankLines(next));
  lines.push(...(hop || rerank ? [] : replayLines(datasets.map(d => [d, next.rows.get(`${d}/single`)?.replay]))),
    "| Dataset / reader | Current completed / expected | Current failed / missing / degraded | Reference completed / expected | Reference failed / missing / degraded | Reference status |",
    "| --- | ---: | ---: | ---: | ---: | --- |");
  const failures = row => row ? [row.axis.failed, row.axis.missing, row.activity.degraded].map(fmtCount).join(" / ") : none;
  const answers = row => row ? `${row.axis.completed}/${row.axis.expected}` : none;
  let matchedCells = 0;
  for (const set of datasets) for (const policy of readers) {
    const key = `${set}/${policy}`, x = next.rows.get(key), y = prev?.rows.get(key);
    const state = comparisonLevel(x, y, referenceType);
    if (state === "Matched aggregate scope") matchedCells++;
    else emit("WARN", "eval_reference_unavailable", { run_id: next.run, reference_run_id: prev?.run, dataset: set, reader_policy: policy, reason: state });
    lines.push(`| ${key} | ${answers(x)} | ${failures(x)} | ${answers(y)} | ${failures(y)} | ${state} |`);
  }
  lines.push("", "### Selected seed and measurement provenance", "",
    "Run dates and job links require separately verified Actions metadata. Before publishing a comparison, the PR owner records any missing exact run date and cell job links from the matching GitHub Actions attempt.", "",
    ...(rerank ? ["Same as single refers to the same dataset and result. Job links and artifact hashes always identify the individual reader cell.", ""] : []),
    "| Result | Dataset / reader | Dated seed / image | Registry / canonical / mapping SHA-256 | Scoring / prompt | Model / embeddings / dimensions / context / workers | Job | Scores / cleanup SHA-256 |",
    "| --- | --- | --- | --- | --- | --- | --- | --- |");
  for (const receipt of [next, prev]) {
    if (!receipt) continue;
    for (const [key, row] of receipt.rows) {
      const id = row.identity;
      const hashes = [id.registry_sha256, id.canonical_sha256, id.mapping_sha256].map(value => show(value)).join(" / ");
      const settings = [show(id.model), show(id.embedding_model), fmtCount(id.embedding_dimensions), fmtCount(id.context_window_tokens), fmtCount(id.answer_workers)].join(" / ");
      const job = runNumber.test(row.meta.jobID) ? `[Job ${row.meta.jobID}](https://github.com/markhuangai/dense-mem/actions/runs/${receipt.run}/job/${row.meta.jobID})` : none;
      const sibling = (hop || rerank) && row.axis.policy === "multi_turn" ? receipt.rows.get(key.replace(/multi_turn$/, "single")) : null;
      const same = sibling && (!rerank || sibling.meta.seedVersion === row.meta.seedVersion) &&
        identityKeys.filter(k => k !== "retrieval_strategy").every(k => sibling.identity[k] === id[k]);
      lines.push(same ? `| ${receipt.role} | ${key} | Same as single | Same as single | Same as single | Same as single | ${job} | ${row.meta.scoresHash} / ${row.meta.cleanupHash} |` :
        `| ${receipt.role} | ${key} | ${row.meta.seedVersion} / ${show(id.seed_image)} | ${hashes} | ${show(id.scoring_policy)} / ${show(id.prompt_sha256)} | ${settings} | ${job} | ${row.meta.scoresHash} / ${row.meta.cleanupHash} |`);
    }
  }
  if (rerank) {
    lines.push(...rerankComparisonLines(next, prev, referenceType));
  } else {
    lines.push("", "| Dataset / reader | Metric | Current | Reference | Difference |", "| --- | --- | ---: | ---: | ---: |");
    for (const set of datasets) for (const policy of readers) {
      const key = `${set}/${policy}`, x = next.rows.get(key), y = prev?.rows.get(key);
      const matched = comparisonLevel(x, y, referenceType) === "Matched aggregate scope";
      for (const metric of scoreKeys) {
        lines.push(`| ${key} | ${metric} | ${triple(x?.numeric[metric], y?.numeric[metric], matched, "percent")} |`);
      }
      for (const group of (hop && (x?.times["time_to_failure.p50_ms"] !== undefined || y?.times["time_to_failure.p50_ms"] !== undefined) ? [...timingKeys, "time_to_failure"] : timingKeys)) for (const quantile of percentiles) {
        const k = `${group}.${quantile}`;
        lines.push(`| ${key} | ${k} | ${triple(x?.times[k], y?.times[k], comparableTiming(x, y, matched, group), "ms")} |`);
      }
    }
  }
  lines.push("", "### Current work and measured decomposition", "",
    `Stage totals are sums of verified per-process intervals in ms, not per-answer latency. Concurrent and residual time are explicit; missing values are not zero. ${rerank ? "Decision retries and timeouts are listed separately; other server retry and timeout counts are unavailable." : `${hop ? "Aggregate server" : "Server"} retry and timeout counts are unavailable; server backoff time is measured separately from reader waits.`}`, "",
    `| Dataset / reader | Calls: MCP / reader HTTP / server provider attempts | Reader retries / timeouts | Total time to failure | Reader tokens: in / out / total | ${rerank ? "Server embedding" : "Server"} tokens: in / out / total | SQL-only / provider-only / concurrent / application / residual (ms) | Queue / backoff / embedding / assessment / rerank (ms) | Fusion / selection / merge / reader HTTP / reader queue / reader backoff (ms) |`,
    "| --- | --- | --- | ---: | --- | --- | --- | --- | --- |");
  for (const dataset of datasets) for (const policy of readers) {
    const key = `${dataset}/${policy}`, row = next.rows.get(key), a = row?.activity;
    const ms = (...keys) => keys.map(k => row?.stages[k] === undefined ? none : row.stages[k].toFixed(1)).join(" / ");
    lines.push(`| ${key} | ${fmtCount(a?.calls)} / ${fmtCount(a?.readerAttempts)} / ${fmtCount(a?.serverAttempts)} | ${fmtCount(a?.retries)} / ${fmtCount(a?.timeouts)} | ${pretty(a?.elapsedFailure,"ms")} | ${a?.readerUsage ?? none} | ${a?.serverUsage ?? none} | ${ms("sql_only","provider_only","overlap","application","residual")} | ${ms("queue","backoff","embedding_http","assessment_http","rerank_http")} | ${ms("fusion","selection","space_merge","reader_http","reader_queue","reader_backoff")} |`);
  }
  lines.push("", "This comparison pairs equal policy-neutral first-reader inputs. Later tool use and retrieval can differ; the paired EM difference is not a reader-only causal effect.",
    "", "| Dataset | Paired EM wins / losses / ties (equal first-reader input) | Unpaired | Mismatched | Unavailable |",
    "| --- | --- | ---: | ---: | ---: |");
  for (const d of datasets) {
    const row = next.rows.get(`${d}/single`);
    const comparable = (row?.isRerank ? row.pairVerified : row?.verified) && row.pairs && row.pairs.slice(0, 3).some(n => n > 0);
    lines.push(`| ${d} | ${comparable ? row.pairs.slice(0, 3).join(" / ") : none} | ${fmtCount(row?.parity?.unpaired)} | ${fmtCount(row?.parity?.mismatched)} | ${fmtCount(row?.parity?.unavailable)} |`);
  }
  lines.push("", "### Current versus saved per-question evidence",
    rerank ? "Pairs exclude missing or unproven rerank rows. A saved earlier split or generation-hop route is descriptive only; verified same-route pairs require trusted job and artifact evidence, compatible pinned settings and matching source ordinals for membership changes." :
      "Pairs require verified score artifacts and comparable scopes. Membership changes count gold-source ordinals only in pairs with identical ordinal receipts.", "",
    "| Dataset / reader | Completed pairs | EM wins / losses / ties | Initial digest changes / compared | Membership pairs | Union recovered / displaced | Top ten recovered / displaced |",
    "| --- | ---: | ---: | ---: | ---: | ---: | ---: |");
  for (const dataset of datasets) for (const policy of readers) {
    const key = `${dataset}/${policy}`, pair = pairedComparison(next.rows.get(key), prev?.rows.get(key), referenceType);
    const membership = pair?.membershipPairs;
    lines.push(`| ${key} | ${pair?.completedPairs ?? none} | ${pair?.completedPairs ? `${pair.wins} / ${pair.losses} / ${pair.ties}` : none} | ${pair?.initialCompared ? `${pair.initialChanged} / ${pair.initialCompared}` : none} | ${membership ?? none} | ${pair?.unionPairs ? `${pair.unionRecovered} / ${pair.unionDisplaced}${pair.unionPairs !== membership ? " ("+pair.unionPairs+"/"+membership+" proven pairs)" : ""}` : none} | ${membership ? `${pair.topRecovered} / ${pair.topDisplaced}` : none} |`);
  }
  if (hop) {
    lines.push("", "Candidate-union changes require two verified unions with identical capture semantics. An ordinary pre-hydration union and a hop rechecked eligible union are not comparable. This does not invalidate returned-ten differences.",
      "", "| Single-turn dataset | Previous partial → complete / previous partial | Previous complete lost / previous complete |",
      "| --- | ---: | ---: |");
    for (const d of datasets) {
      const key=d+"/single", r=pairedComparison(next.rows.get(key),prev?.rows.get(key),referenceType);
      lines.push(`| ${d} | ${r?.membershipPairs ? r.partialToComplete+" / "+r.previousPartial : none} | ${r?.membershipPairs ? r.completeLost+" / "+r.previousComplete : none} |`);
    }
  }
  lines.push("", "Human decision: pending. This report does not authorize merge, deployment, evaluation retries, or baseline promotion.");
  const markdown = lines.join("\n") + "\n";
  requireValid(Buffer.byteLength(markdown, "utf8") <= 48000, "Comparison exceeds the safe reporting limit");
  emit("INFO", "eval_comparison", { run_id: next.run, reference_run_id: prev?.run, matched_cells: matchedCells, expected_cells: datasets.length * readers.length });
  return markdown;
}

export function parseTrialComparisonArgs(args) {
  const positional = [], options = {};
  const widths = new Map([["--current-actions", 2], ["--reference-actions", 2],
    ["--current-artifacts", 1], ["--reference-artifacts", 1]]);
  for (let i = 0; i < args.length; i++) {
    const part = args[i];
    if (!part.startsWith("--")) {
      positional.push(part);
      continue;
    }
    const width = widths.get(part);
    requireValid(width && !options[part] && i + width < args.length &&
      args.slice(i + 1, i + 1 + width).every(value => value && !value.startsWith("--")),
      "Invalid or duplicate evidence input option");
    options[part] = args.slice(i + 1, i + 1 + width);
    i += width;
  }
  requireValid([3, 6, 8].includes(positional.length),
    "Usage: node tests/eval/scripts/trial-comparison.mjs OUTPUT_NAME CURRENT_JSON CURRENT_SHA256 [REFERENCE_JSON REFERENCE_SHA256 accepted|saved|historical [CURRENT_ARTIFACTS_DIR REFERENCE_ARTIFACTS_DIR]] [--current-artifacts DIR] [--reference-artifacts DIR] [--current-actions JSON SHA256] [--reference-actions JSON SHA256]");
  const [filename, currentPath, currentHash, referencePath, referenceHash, referenceType, legacyCurrent, legacyReference] = positional;
  requireValid(referencePath || (!options["--reference-actions"] && !options["--reference-artifacts"]),
    "Reference evidence requires a reference receipt");
  requireValid(!(legacyCurrent && options["--current-artifacts"]) && !(legacyReference && options["--reference-artifacts"]),
    "Duplicate artifact directory");
  return {filename, currentPath, currentHash, referencePath, referenceHash, referenceType, options,
    currentArtifacts: options["--current-artifacts"]?.[0] ?? legacyCurrent,
    referenceArtifacts: options["--reference-artifacts"]?.[0] ?? legacyReference};
}

function main(args) {
  const {filename, currentPath, currentHash, referencePath, referenceHash, referenceType, options,
    currentArtifacts, referenceArtifacts} = parseTrialComparisonArgs(args);
  const hosted = name => options[name] ? readTrialReceipt(...options[name]) : null;
  requireValid(/^[A-Za-z0-9_-]{1,64}\.md$/.test(filename), "Use a plain .md filename; output is written under ignored tmp/evaluation-reports");
  const output = renderTrialComparison({
    current: { ...readTrialReceipt(currentPath, currentHash), artifacts: currentArtifacts,
      provenance: hosted("--current-actions") },
    reference: referencePath ? { ...readTrialReceipt(referencePath, referenceHash), artifacts: referenceArtifacts,
      provenance: hosted("--reference-actions") } : null,
    referenceType,
    emit: (level, event, fields) => process.stderr.write(JSON.stringify({ level, event, ...fields }) + "\n"),
  });
  const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../../..", "tmp/evaluation-reports");
  mkdirSync(root, { recursive: true, mode: 0o700 });
  writeFileSync(path.join(root, filename), output, { flag: "wx", mode: 0o600 });
}

if (process.argv[1] && import.meta.url === pathToFileURL(path.resolve(process.argv[1])).href) main(process.argv.slice(2));
