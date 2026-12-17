import { createHash } from "node:crypto";
import { validSourceMembership } from "../../../.github/scripts/evaluation-policy.mjs";
import { isDeepStrictEqual } from "node:util";
import { summarizeWeightReplay } from "./weight_replay.mjs";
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
const maxBytes = 16 * 1024 * 1024;
const none = "Unavailable";
const scoreKeys = ["recall_at_1", "recall_at_5", "recall_at_10", "hit_at_1", "hit_at_5", "hit_at_10",
  "all_at_1", "all_at_5", "all_at_10", "initial_supporting_text_coverage", "final_supporting_text_coverage",
  "exact_match", "f1", "cited_gold_source_coverage", "em_with_all_gold_quotes", "valid_quote_rate"];
const stageKeys = ["sql_only", "provider_only", "overlap", "application", "queue", "backoff", "residual",
  "embedding_http", "assessment_http", "rerank_http", "fusion", "selection", "space_merge", "reader_http", "reader_queue", "reader_backoff"];
const timingKeys = ["initial_search", "returned_recall", "time_to_answer"];
const percentiles = ["p50_ms", "p95_ms", "p99_ms"];
const identityKeys = ["registry_sha256", "canonical_sha256", "mapping_sha256", "seed_image", "scoring_policy", "prompt_sha256",
  "model", "embedding_model", "embedding_dimensions", "context_window_tokens", "answer_workers", "history_policy",
  "text_followup_policy", "retrieval_strategy"];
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

function projectCaseScores(report, identity, axis, dataset, policy) {
  const content = report?.scores;
  requireValid(isObject(report?.identity) && report.identity.run_id === identity.run_id &&
    report.identity.dataset === dataset && report.identity.reader_policy === policy &&
    identityKeys.every(key => report.identity[key] === identity[key]) &&
    report.identity.source_revision === identity.source_revision &&
    report.identity.image === identity.image && report.identity.manifest_sha256 === identity.manifest_sha256 &&
    String(report.identity.workflow_run_id) === String(identity.workflow_run_id) &&
    report.identity.run_attempt === identity.run_attempt &&
    report.expected_answers === axis.expected && report.completed_answers === axis.completed &&
    Array.isArray(content) && content.length <= axis.expected, "Saved scores differ from the attested reader cell");
  const rows = new Map();
  let completed = 0;
  for (const row of content) {
    requireValid(typeof row?.question_id === "string" && /^[a-z0-9_]+:[0-9]{1,8}$/.test(row.question_id) &&
      row.policy === policy && !rows.has(row.question_id) && typeof row.completed === "boolean" &&
      (!row.completed || [0, 1].includes(row.exact_match)) &&
      (!row.initial_sha256 || hash.test(row.initial_sha256)), "Invalid or duplicate saved question score");
    if (row.completed) completed++;
    rows.set(row.question_id, { completed: row.completed, exact: row.exact_match, initial: row.initial_sha256,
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
  if (!current?.cases || !previous?.cases || comparisonLevel(current, previous, mode) !== "Matched aggregate scope") return null;
  const result = { wins: 0, losses: 0, ties: 0, initialCompared: 0, initialChanged: 0, completedPairs: 0,
    membershipPairs: 0, unionRecovered: 0, unionDisplaced: 0, topRecovered: 0, topDisplaced: 0 };
  for (const [id, a] of current.cases) {
    const b = previous.cases.get(id);
    if (!a.completed || !b?.completed) continue;
    result.completedPairs++;
    result[a.exact > b.exact ? "wins" : a.exact < b.exact ? "losses" : "ties"]++;
    if (a.initial && b.initial) {
      result.initialCompared++;
      if (a.initial !== b.initial) result.initialChanged++;
    }
    const x = a.membership, y = b.membership;
    if (!x || !y || x.ordinal_sha256 !== y.ordinal_sha256 || x.gold_count !== y.gold_count) continue;
    result.membershipPairs++;
    for (let bit = 0; bit < x.gold_count; bit++) {
      const word = bit >>> 5, mask = 1 << (bit & 31);
      const u = Boolean(x.candidate_union[word] & mask), v = Boolean(y.candidate_union[word] & mask);
      const r = Boolean(x.returned_top10[word] & mask), s = Boolean(y.returned_top10[word] & mask);
      if (u && !v) result.unionRecovered++;
      if (v && !u) result.unionDisplaced++;
      if (r && !s) result.topRecovered++;
      if (s && !r) result.topDisplaced++;
    }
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
  const splitVerified = report.recall_trial === "split" && report.split_version === 1 && report.split_complete === true &&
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
      for (const group of timingKeys) for (const quantile of percentiles) {
        const value = timing?.[group]?.[quantile];
        if (value !== undefined && value !== null) {
          requireValid(duration(value), "Timing outside its numeric range");
          times[`${group}.${quantile}`] = value;
        }
      }
      const axisIdentity = Object.fromEntries(identityKeys.map(k => [k, identity[k]]));
      const stages = Object.fromEntries(stageKeys.map(k => [k, duration(metrics?.timing_us?.[k]) ? metrics.timing_us[k] / 1000 : undefined]));
      const activity = { degraded: metrics?.degraded, retries: metrics?.reader_retries, timeouts: metrics?.reader_timeouts,
        elapsedFailure: duration(metrics?.total_time_to_failure_ms) ? metrics.total_time_to_failure_ms : undefined,
        calls: axis.memory_calls, readerAttempts: axis.provider_calls, serverAttempts: metrics?.server_provider_attempts, readerUsage: reportedTokens(axis),
        serverUsage: reportedServerTokens(cell?.server_usage) };
      const verified = splitVerified && row.complete === true && row.owned_cleanup === true &&
        cell?.complete === true && cell.owned_cleanup === true && !cell.failure &&
        cell.completed === axis.completed && cell.expected === axis.expected &&
        axis.failed === 0 && axis.missing === 0 && hash.test(cell.scores_sha256 || "") && hash.test(cell.cleanup_sha256 || "") &&
        identity.version === 2 && identity.run_attempt === 1 && identity.recall_trial === "split" && identity.reader_policy === p;
      const meta = { seedVersion: show(identity.seed_version ?? report.seed_version), jobID: hosted.jobs.get(key) ?? "",
        scoresHash: show(cell?.scores_sha256), cleanupHash: show(cell?.cleanup_sha256) };
      const rawPairs = row.source_metrics?.paired_em;
      const pairs = [rawPairs?.wins, rawPairs?.losses, rawPairs?.ties, rawPairs?.unpaired].every(count) &&
        rawPairs.wins + rawPairs.losses + rawPairs.ties + rawPairs.unpaired === axis.expected ?
        [rawPairs.wins, rawPairs.losses, rawPairs.ties, rawPairs.unpaired] : null;
      const artifact = verified && input.artifacts ?
        readTrialReceipt(path.join(input.artifacts, `evaluation-${row.dataset}-off-${p}`, "scores.json"), cell.scores_sha256).report : null;
      const cases = artifact ? projectCaseScores(artifact, identity, axis, row.dataset, p) : null;
      let replay;
      if (artifact && (cell.weight_replay !== undefined || artifact.scores.some(score => score.weight_replay !== undefined))) {
        requireValid(p === "single", "Unexpected weight comparison");
        replay = summarizeWeightReplay(artifact.scores);
        requireValid(isDeepStrictEqual(replay, cell.weight_replay), "Inconsistent weight comparison");
      }
      rows.set(key, { replay, axis, identity: axisIdentity, numeric, times, pairs, cases, stages, activity, verified, meta,
        parity: rawPairs,
        timingVersion: show(timing?.version ?? identity.timing_version, 60),
        split: identity.recall_trial === "split" || report.recall_trial === "split" });
    }
  }
  return { rows, run, source: report.source_revision, image: report.image, sha256, role,
    created: hosted.created, provenanceSha: hosted.sha256 };
}

function comparisonLevel(current, previous, mode) {
  if (!current || !previous) return "No paired reference";
  if (mode === "historical" || !current.split || !previous.split) return "Descriptive only";
  if (!current.verified || !previous.verified) return "Incomplete or unverified split evidence";
  const diverged = identityKeys.filter(k => current.identity[k] === undefined || previous.identity[k] === undefined ||
    current.identity[k] === "" || previous.identity[k] === "" || current.identity[k] !== previous.identity[k]);
  if (current.axis.expected !== previous.axis.expected) diverged.push("expected");
  return diverged.length ? `Incompatible: ${diverged.join(", ")}` : "Matched aggregate scope";
}

function pretty(value, format) {
  if (value === undefined) return none;
  return format === "percent" ? `${(value * 100).toFixed(2)}%` : `${value.toFixed(1)} ms`;
}
function triple(a, b, comparability, format) {
  const showDelta = a !== undefined && b !== undefined && comparability;
  const delta = !showDelta ? none : format === "percent" ?
    `${((a - b) * 100).toFixed(2)} pp` :
    `${(a - b).toFixed(1)} ms${b > 0 ? ` (${((a - b) * 100 / b).toFixed(1)}%)` : ""}`;
  return [pretty(a, format), pretty(b, format), delta].join(" | ");
}

function lineFor(receipt, title) {
  return receipt ? `- ${title}: [run ${receipt.run}](https://github.com/markhuangai/dense-mem/actions/runs/${receipt.run}), date ${receipt.created}, runner source \`${receipt.source}\`, image \`${receipt.image}\`, SHA-256 \`${receipt.sha256}\`${receipt.provenanceSha ? `, Actions metadata SHA-256 \`${receipt.provenanceSha}\`` : ""}.` :
    `- ${title}: ${none}.`;
}

// Uses only preselected, hash-verified numeric evidence. It does not retrieve
// artifacts, run evaluations, select a control by score, or edit a PR.
export function renderTrialComparison({ current, reference = null, referenceType = "historical", emit = () => {} }) {
  requireValid(["accepted", "saved", "historical"].includes(referenceType), "Invalid saved-reference category");
  const next = projectReceipt(current, "current");
  requireValid(next !== null, "A current locked receipt is required");
  const prev = projectReceipt(reference, referenceType);
  const lines = ["## Split Recall evaluation", "", lineFor(next, "Current"), lineFor(prev, `Reference (${referenceType})`), "",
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
  lines.push(...replayLines(datasets.map(d => [d, next.rows.get(`${d}/single`)?.replay])),
    "| Dataset / reader | Current completed / expected | Current failed / missing / degraded | Reference completed / expected | Reference failed / missing / degraded | Reference status |",
    "| --- | ---: | ---: | ---: | ---: | --- |");
  const fmtCount = v => count(v) ? v : none;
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
    "| Result | Dataset / reader | Dated seed / image | Registry / canonical / mapping SHA-256 | Scoring / prompt | Model / embeddings / dimensions / context / workers | Job | Scores / cleanup SHA-256 |",
    "| --- | --- | --- | --- | --- | --- | --- | --- |");
  for (const receipt of [next, prev]) {
    if (!receipt) continue;
    for (const [key, row] of receipt.rows) {
      const id = row.identity;
      const hashes = [id.registry_sha256, id.canonical_sha256, id.mapping_sha256].map(value => show(value)).join(" / ");
      const settings = [show(id.model), show(id.embedding_model), fmtCount(id.embedding_dimensions), fmtCount(id.context_window_tokens), fmtCount(id.answer_workers)].join(" / ");
      const job = runNumber.test(row.meta.jobID) ? `[Job ${row.meta.jobID}](https://github.com/markhuangai/dense-mem/actions/runs/${receipt.run}/job/${row.meta.jobID})` : none;
      lines.push(`| ${receipt.role} | ${key} | ${row.meta.seedVersion} / ${show(id.seed_image)} | ${hashes} | ${show(id.scoring_policy)} / ${show(id.prompt_sha256)} | ${settings} | ${job} | ${row.meta.scoresHash} / ${row.meta.cleanupHash} |`);
    }
  }
  lines.push("", "| Dataset / reader | Metric | Current | Reference | Difference |", "| --- | --- | ---: | ---: | ---: |");
  for (const set of datasets) for (const policy of readers) {
    const key = `${set}/${policy}`, x = next.rows.get(key), y = prev?.rows.get(key);
    const matched = comparisonLevel(x, y, referenceType) === "Matched aggregate scope";
    for (const metric of scoreKeys) {
      lines.push(`| ${key} | ${metric} | ${triple(x?.numeric[metric], y?.numeric[metric], matched, "percent")} |`);
    }
    for (const group of timingKeys) for (const quantile of percentiles) {
      const k = `${group}.${quantile}`;
      const comparableTiming = matched && x.timingVersion !== none && x.timingVersion === y.timingVersion;
      lines.push(`| ${key} | ${k} | ${triple(x?.times[k], y?.times[k], comparableTiming, "ms")} |`);
    }
  }
  lines.push("", "### Current work and measured decomposition", "",
    "Stage totals are sums of verified per-process intervals in ms, not per-answer latency. Concurrent and residual time are explicit; missing values are not zero. Server retry and timeout counts are unavailable; server backoff time is measured separately from reader waits.", "",
    "| Dataset / reader | Calls: MCP / reader HTTP / server provider attempts | Reader retries / timeouts | Total time to failure | Reader tokens: in / out / total | Server tokens: in / out / total | SQL-only / provider-only / concurrent / application / residual (ms) | Queue / backoff / embedding / assessment / rerank (ms) | Fusion / selection / merge / reader HTTP / reader queue / reader backoff (ms) |",
    "| --- | --- | --- | ---: | --- | --- | --- | --- | --- |");
  for (const dataset of datasets) for (const policy of readers) {
    const key = `${dataset}/${policy}`, row = next.rows.get(key), a = row?.activity;
    const ms = (...keys) => keys.map(k => row?.stages[k] === undefined ? none : row.stages[k].toFixed(1)).join(" / ");
    lines.push(`| ${key} | ${fmtCount(a?.calls)} / ${fmtCount(a?.readerAttempts)} / ${fmtCount(a?.serverAttempts)} | ${fmtCount(a?.retries)} / ${fmtCount(a?.timeouts)} | ${pretty(a?.elapsedFailure,"ms")} | ${a?.readerUsage ?? none} | ${a?.serverUsage ?? none} | ${ms("sql_only","provider_only","overlap","application","residual")} | ${ms("queue","backoff","embedding_http","assessment_http","rerank_http")} | ${ms("fusion","selection","space_merge","reader_http","reader_queue","reader_backoff")} |`);
  }
  lines.push("", "| Dataset | Verified reader-only EM wins / losses / ties | Unpaired | Mismatched | Unavailable |", "| --- | --- | ---: | ---: | ---: |");
  for (const d of datasets) {
    const row = next.rows.get(`${d}/single`);
    const comparable = row?.verified && row.pairs && row.pairs.slice(0, 3).some(n => n > 0);
    lines.push(`| ${d} | ${comparable ? row.pairs.slice(0, 3).join(" / ") : none} | ${fmtCount(row?.parity?.unpaired)} | ${fmtCount(row?.parity?.mismatched)} | ${fmtCount(row?.parity?.unavailable)} |`);
  }
  lines.push("", "### Current versus saved per-question evidence",
    "Pairs require verified score artifacts and comparable scopes. Membership changes count gold-source ordinals only in pairs with identical ordinal receipts.", "",
    "| Dataset / reader | Completed pairs | EM wins / losses / ties | Initial digest changes / compared | Membership pairs | Union recovered / displaced | Top ten recovered / displaced |",
    "| --- | ---: | ---: | ---: | ---: | ---: | ---: |");
  for (const dataset of datasets) for (const policy of readers) {
    const key = `${dataset}/${policy}`, pair = pairedComparison(next.rows.get(key), prev?.rows.get(key), referenceType);
    const membership = pair?.membershipPairs;
    lines.push(`| ${key} | ${pair?.completedPairs ?? none} | ${pair?.completedPairs ? `${pair.wins} / ${pair.losses} / ${pair.ties}` : none} | ${pair?.initialCompared ? `${pair.initialChanged} / ${pair.initialCompared}` : none} | ${membership ?? none} | ${membership ? `${pair.unionRecovered} / ${pair.unionDisplaced}` : none} | ${membership ? `${pair.topRecovered} / ${pair.topDisplaced}` : none} |`);
  }
  lines.push("", "Human decision: pending. This report does not authorize merge, deployment, evaluation retries, or baseline promotion.");
  const markdown = lines.join("\n") + "\n";
  requireValid(Buffer.byteLength(markdown, "utf8") <= 48000, "Comparison exceeds the safe reporting limit");
  emit("INFO", "eval_comparison", { run_id: next.run, reference_run_id: prev?.run, matched_cells: matchedCells, expected_cells: datasets.length * readers.length });
  return markdown;
}

function main(args) {
  const positional = [], options = {};
  for (let i = 0; i < args.length; i++) {
    const part = args[i];
    if (!part.startsWith("--")) {
      positional.push(part);
      continue;
    }
    requireValid(["--current-actions", "--reference-actions"].includes(part) && !options[part] && i + 2 < args.length,
      "Invalid or duplicate Actions metadata option");
    options[part] = args.slice(i + 1, i + 3);
    i += 2;
  }
  requireValid([3, 6, 8].includes(positional.length),
    "Usage: node tests/eval/scripts/trial-comparison.mjs OUTPUT_NAME CURRENT_JSON CURRENT_SHA256 [REFERENCE_JSON REFERENCE_SHA256 accepted|saved|historical [CURRENT_ARTIFACTS_DIR REFERENCE_ARTIFACTS_DIR]] [--current-actions JSON SHA256] [--reference-actions JSON SHA256]");
  const [filename, currentPath, currentHash, referencePath, referenceHash, referenceType, currentArtifacts, referenceArtifacts] = positional;
  requireValid(referencePath || !options["--reference-actions"], "Reference Actions metadata requires a reference receipt");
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
