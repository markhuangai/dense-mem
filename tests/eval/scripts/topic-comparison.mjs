import { isDeepStrictEqual } from "node:util";
import { aggregate, scoringRoster } from "../../../.github/scripts/evaluation-policy.mjs";

const hash = value => typeof value === "string" && /^[0-9a-f]{64}$/.test(value);
const fraction = n => Number.isFinite(n) && n >= 0 && n <= 1;
const arms = ["off", "enabled"];

function settled(row) {
  const s = row?.state;
  const c = s?.counts;
  return s?.enabled === true && s.paused === true && s.discovery_complete === true && s.coverage_complete === true &&
    s.active === 0 && s.usage?.unreconciled_attempts === 0 && c?.eligible > 0 && c.eligible === c.organized + c.uncategorized &&
    c.pending === 0 && c.failed === 0 && c.ambiguous === 0 && s.communities?.pending === 0 && s.communities.failed === 0 &&
    s.equivalence?.pending === 0 && s.equivalence.failed === 0 && s.work && Object.values(s.work).every(n => n === 0) &&
    row.maintenance_concurrency === 4 && hash(row.policy_sha256) && row.phases?.catch_up?.settled === true;
}

function measurements(report) {
  const data = report?.topic_baseline;
  if (data?.version !== 1 || !hash(report.scores_sha256) || !hash(data.decision_revision_sha256)) return null;
  // Only fixed measurement names and numbers, flags, digests or explicit nulls.
  const numeric = value => value === null || typeof value === "boolean" || hash(value) ||
    (Number.isFinite(value) && value >= 0) || (typeof value === "object" && !Array.isArray(value) &&
      Object.entries(value).every(([key, child]) => /^[a-zA-Z0-9_]{1,64}$/.test(key) && numeric(child)));
  return numeric(data) ? data : null;
}

function pairedRows(ids, a, b) {
  const metrics = ["recall_at_5", "recall_at_10", "all_support_at_10", "exact_match", "f1"];
  const paired = Object.fromEntries(metrics.map(name => [name, { wins: 0, losses: 0, ties: 0, unpaired: ids.length }]));
  const scores = [a, b].map(report => new Map(report.scores.map(row => [row.question_id, row])));
  const rows = [];
  for (const [index, id] of ids.entries()) {
    const row = { question_id: id };
    for (const [i, report] of [a, b].entries()) {
      const initial = report.initial_recall.outcomes[index], answer = scores[i].get(id);
      const source = initial.sources;
      if (initial.status !== "validated" || !fraction(source?.recall_at_5) || !fraction(source?.recall_at_10) ||
          source.recall_at_5 > source.recall_at_10 || source.all_support_at_10 !== (source.recall_at_10 === 1) ||
          answer?.recall_at_5 !== source.recall_at_5 || answer.recall_at_10 !== source.recall_at_10 ||
          answer.all_support_retrieved !== source.all_support_at_10 || !answer.completed || !fraction(answer.f1) ||
          answer.membership?.ordinal_sha256 !== scores[0].get(id)?.membership?.ordinal_sha256) return null;
      row[arms[i]] = { recall_at_5: source.recall_at_5, recall_at_10: source.recall_at_10,
        all_support_at_10: source.all_support_at_10, exact_match: answer.exact_match, f1: answer.f1,
        degraded: initial.degraded, elapsed_ns: initial.elapsed_ns };
    }
    for (const name of metrics) {
      const delta = row.enabled[name] - row.off[name];
      paired[name][delta > 0 ? "wins" : delta < 0 ? "losses" : "ties"]++;
      paired[name].unpaired--;
    }
    rows.push(row);
  }
  return { paired, rows };
}

function probeEvidence({ probes, phases }) {
  const searches = probes?.searches;
  if (!searches || searches.off_direct?.available !== false || !searches.enabled_alias?.alias_route ||
      !searches.enabled_direct?.member_visible || !searches.repaired_direct?.member_visible) return false;
  for (const phase of ["off", "enabled", "immediate", "repaired"]) {
    for (const kind of ["ordinary", "alias", "direct", "paraphrases"]) {
      if (phase === "off" && kind === "direct") continue;
      const result = searches[phase + "_" + kind];
      if (result?.available !== true || !Number.isInteger(result.hits) ||
          (kind === "paraphrases" && !Number.isInteger(result.repeated_slots))) return false;
    }
  }
  return [probes.stale_upper_ms, probes.last_stale_ms, probes.paused_ms].every(Number.isFinite) &&
    Math.max(probes.last_stale_ms, probes.paused_ms) <= probes.stale_upper_ms &&
    [probes.remember, probes.recall].every(l => Number.isInteger(l?.count) && l.count > 0 &&
      Number.isFinite(l.p50_ms) && Number.isFinite(l.p95_ms) && l.p50_ms <= l.p95_ms) &&
    ["idle", "repair", "unrelated"].every(name => phases[name]?.settled === true) &&
    ["new", "replay", "same_text", "semantic", "private"].every(name =>
      Number.isFinite(phases[name]?.wall_ms) && phases[name].stages?.remember?.requests === 1) &&
    Object.entries(phases.replay.stages).every(([stage, usage]) => stage === "remember" || usage?.requests === 0) &&
    phases.private.stages.foreground_assignment?.requests === 0;
}

export function topicComparison(registry, reports, plan) {
  if (plan.headingPolicy !== "remember.heading.v1") throw new Error("Topic comparison requires prepared headings");
  const [off, enabled] = arms.map(condition => aggregate(registry,
    reports.filter(r => r.identity?.condition === condition), { ...plan, condition, archivedPair: true }));
  const select = (id, condition) => {
    const matches = reports.filter(r => r.identity?.dataset === id && r.identity.condition === condition);
    return matches.length === 1 ? matches[0] : null;
  };
  const probe = select("topic_probes", "probes"), pi = probe?.identity, details = measurements(probe);
  const checks = details?.probes;
  const settings = probe?.server_settings;
  const verified = pi?.run_id === `${plan.runID}-topic_probes-probes` && pi.source_revision === plan.source &&
    pi.image === plan.image && pi.registry_sha256 === plan.registryHash && pi.workflow_run_id === plan.runID &&
    pi.job === "datasets" && pi.run_attempt === 1 && pi.answer_workers === 4 && pi.scoring_set === "quick-100" &&
    pi.reader_mode === "single" && pi.decision_provider === "configured" && pi.multi_hop === true && !pi.seed_image &&
    pi.model === "dense-mem-testing" && pi.embedding_model === "text-embedding-3-small" &&
    pi.embedding_dimensions === 1536 && pi.context_window_tokens === 500000 && pi.heading_policy === plan.headingPolicy &&
    (pi.pr_number || "") === (plan.pr || "") && !probe.capture_failure && !probe.failure &&
    settings?.decision_configured === true && settings.decision_route === "openai/gpt-6-luna" &&
    settings.recall_reranking === true && settings.multi_hop === true &&
    probe.owned_cleanup === true && probe.complete === true && probe.capture_complete === true && probe.model_verified_before_cutoff === true &&
    settled(details) && checks?.idle_verified && checks.repair_verified && checks.unrelated_verified && checks.semantic_reuse_verified &&
    probeEvidence(details) && details.decisions?.recall_reranking === true &&
    registry.datasets.every(({ id }) => arms.every(arm => {
      const row = select(id, arm)?.topic_baseline;
      return row?.decision_revision_sha256 === details.decision_revision_sha256 && isDeepStrictEqual(row.decisions, details.decisions);
    }));
  const datasets = registry.datasets.map((dataset, i) => {
    const { id } = dataset;
    const a = select(id, "off"), b = select(id, "enabled"), pin = plan.pins[id];
    const left = measurements(a), right = measurements(b);
    const { question_ids, roster_sha256 } = scoringRoster(dataset, "quick-100");
    const summary = { dataset: id, expected: 200, completed: (off.datasets[i].completed ?? 0) + (enabled.datasets[i].completed ?? 0),
      roster_sha256, seed_image: pin?.image, off: left, enabled: right, repeated_slots: null,
      off_sha256: left && a.scores_sha256, enabled_sha256: right && b.scores_sha256 };
    const comparable = hash(pin?.headings?.digest) && off.datasets[i].complete && enabled.datasets[i].complete && left && right &&
      !left.state.enabled && left.state.paused && left.state.counts.organized === 0 && left.state.usage.attempts === 0 &&
      settled(right) && hash(right.derived_sha256) && hash(pin?.mapping) && hash(pin.search) &&
      [a, b].every(r => r.identity.canonical_sha256 === pin.canonical && r.topic_baseline.mapping_sha256 === pin.mapping &&
        r.topic_baseline.search_sha256 === pin.search && r.identity.model === "dense-mem-testing" &&
        r.identity.embedding_model === "text-embedding-3-small" && r.identity.embedding_dimensions === 1536 &&
        r.identity.context_window_tokens === 500000) &&
      a.identity.prompt_sha256 === b.identity.prompt_sha256 && isDeepStrictEqual(a.server_settings, b.server_settings) &&
      left.decision_revision_sha256 === right.decision_revision_sha256 && isDeepStrictEqual(left.decisions, right.decisions);
    const result = comparable && pairedRows(question_ids, a, b);
    if (!result) return { ...summary, complete: false, unpaired: question_ids.length, unavailable: "Incomplete or mismatched Topic pair" };
    return { ...summary, complete: true, ...result, canonical_sha256: pin.canonical, prompt_sha256: a.identity.prompt_sha256,
      headings_sha256: pin.headings?.digest, server_settings: off.datasets[i].server_settings,
      scores: { off: off.datasets[i].matrix, enabled: enabled.datasets[i].matrix },
      latency: { off: a.initial_recall.summary, enabled: b.initial_recall.summary } };
  });
  const complete = Boolean(verified && off.complete && enabled.complete && reports.length === datasets.length * 2 + 1 &&
    datasets.every(d => d.complete));
  return { version: 1, workflow_run_id: plan.runID, source_revision: plan.source, image: plan.image,
    run_url: `https://github.com/markhuangai/dense-mem/actions/runs/${plan.runID}`, scoring_set: "quick-100", reader_mode: "single",
    multi_hop: true, decision_provider: "configured", answer_workers: 4, max_parallel: 5, model: "dense-mem-testing",
    embedding_model: "text-embedding-3-small", decision_model: "gpt-6-luna", context_window_tokens: 500000,
    expected_answers: 200 * datasets.length, completed_answers: datasets.reduce((n, d) => n + d.completed, 0),
    probes: details, probes_verified: Boolean(verified), probes_sha256: details && probe.scores_sha256, datasets, complete,
    limitations: ["Fixed sample only. Provider load and model outputs can vary.", "Only judged probes have repetition labels.",
      "Only direct USD reports are counted. Unknown or partial usage and ambiguous joins limit totals."],
    failure: complete ? "" : "Topic comparison incomplete" };
}

export function topicSummary(report) {
  const rows = report.datasets.map(d => {
    const { wins, losses, ties } = d.paired?.recall_at_10 ?? {};
    return `| ${d.dataset} | ${d.completed}/${d.expected} | ${d.enabled?.state?.counts?.organized ?? "—"} | ${d.complete ? [wins, losses, ties].join(" / ") : "Unavailable"} |`;
  });
  return ["## Topic comparison · Quick 100", "", `Comparison complete: ${report.complete}. Write and repair probes verified: ${report.probes_verified}.`, "",
    "| Dataset | Answers | Organized | Recall@10 wins / losses / ties |", "|---|---:|---:|---|", ...rows, "",
    "See evaluation-topics-comparison for paired rows, coverage, phases, usage and limitations.", ""].join("\n");
}
