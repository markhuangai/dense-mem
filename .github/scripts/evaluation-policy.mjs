import { createHash } from "node:crypto";
import imagePolicy from "./image-release-policy.cjs";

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
    if (identity.retrieval_pass || identity.evaluation_phase !== "answers" ||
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
