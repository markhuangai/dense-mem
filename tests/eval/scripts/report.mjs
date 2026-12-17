const policies = ["single", "multi_turn"];
const unavailable = "Unavailable";

function label(value, limit = 160) {
  return typeof value === "string" && value && !/[^A-Za-z0-9 ,./_:@=-]/.test(value)
    ? value.slice(0, limit) : unavailable;
}

function number(value) {
  return Number.isSafeInteger(value) && value >= 0 ? value.toLocaleString("en-US") : unavailable;
}

function fraction(value) {
  return Number.isFinite(value) && value >= 0 && value <= 1 ? `${(100 * value).toFixed(2)}%` : unavailable;
}

function seconds(value) {
  return Number.isFinite(value) && value >= 0 ? (value / 1000).toFixed(2) : unavailable;
}

function reportedTokens(axis) {
  if (!axis) return unavailable;
  const { provider_calls: calls, usage_unavailable: missing, usage_unreconciled: unreconciled } = axis;
  if (![calls, missing, unreconciled].every((value) => Number.isSafeInteger(value) && value >= 0)) return unavailable;
  const measured = calls - missing - unreconciled;
  if (measured <= 0) return unavailable;
  const tokens = [axis.reported_input_tokens, axis.reported_output_tokens, axis.reported_total_tokens].map(number).join(" / ");
  return measured === calls ? tokens : `${tokens} (${number(measured)} of ${number(calls)} calls)`;
}

export function evaluationSummary(report, { heading, source, image, workers }) {
  const setting = (key) => {
    const values = new Set(report.datasets.map(row => row.identity?.[key]).filter(Boolean));
    return values.size === 1 ? label(values.values().next().value) : values.size > 1 ? "Mixed settings" : unavailable;
  };
  const count = report.completed_answers == null ? `has no verified counts for ${report.expected_answers} expected` :
    `completed ${report.completed_answers}/${report.expected_answers}`;
  const lines = [
    `**${heading}** ${count} answers. The run ${report.complete ? "passed" : "is incomplete"}.`,
    "",
    `- Runner source: \`${label(source)}\``,
    `- Image: \`${label(image)}\``,
    `- Model: \`${setting("model")}\``,
    `- Scoring policy: \`${setting("scoring_policy")}\``,
    `- Answer workers per dataset: ${number(workers)}`,
    "- This run’s numeric results are in `evaluation-comparison` for two days.",
    "",
    "| Dataset | Policy | Status | Completed / expected | Failed | Missing | R@1 | R@5 | R@10 | All support | EM | F1 | Cited gold | Reported tokens (in / out / total) |",
    "| --- | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |",
  ];
  const failures = [];
  for (const row of report.datasets) {
    const status = row.unavailable ? "Unavailable" : row.complete ? "Complete" : "Incomplete";
    for (const policy of policies) {
      const axis = row.matrix?.find((entry) => entry.policy === policy);
      const mean = axis?.mean;
      const tokens = reportedTokens(axis);
      lines.push(`| ${label(row.dataset)} | ${policy} | ${status} | ${number(axis?.completed)} / ${number(row.expected / 2)} | ${number(axis?.failed)} | ${number(axis?.missing)} | ${fraction(mean?.recall_at_1)} | ${fraction(mean?.recall_at_5)} | ${fraction(mean?.recall_at_10)} | ${fraction(axis?.all_support_recovery_rate)} | ${fraction(mean?.exact_match)} | ${fraction(mean?.f1)} | ${fraction(mean?.cited_gold_source_coverage)} | ${tokens} |`);
    }
    if (row.unavailable || row.failure) {
      const capture = row.capture_failure;
      const detail = capture ? ` (phase ${label(capture.phase)}, record ${label(capture.kind)}, sequence ${number(capture.sequence)}, reason ${label(capture.reason)}${capture.protection ? `, protection ${label(capture.protection)}` : ""})` : "";
      failures.push(`- **${label(row.dataset)}** — ${label(row.unavailable || row.failure)}${detail}`);
    }
  }
  lines.push("", "Reported tokens cover available measurements. Each dataset report records usage limitations.",
    "", "| Dataset | Scoring (s) | Capture sink (s) | Runtime log preservation (s) |",
    "| --- | ---: | ---: | ---: |");
  for (const { dataset, timings_ms: timings } of report.datasets) {
    lines.push(`| ${label(dataset)} | ${seconds(timings?.ontology_off_scoring)} | ${seconds(timings?.capture_sink_ms)} | ${seconds(timings?.runtime_log_capture)} |`);
  }
  lines.push("", "### Initial canonical sources", "",
    "Hit counts questions with any labeled source. Recall averages the fraction of distinct labeled sources found. All requires every label, even when passages are alternatives. Each uses all expected questions and the first k Evidence slots. Multiple fragments of one source count once.",
    "", "| Dataset | Policy | Available / expected | Failed / missing / degraded | Hit@1 / 5 / 10 | Recall@1 / 5 / 10 | All@5 / 10 | Delivered text (initial / final) |",
    "| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |");
  for (const row of report.datasets) {
    for (const policy of policies) {
      const metric = row.source_metrics?.[policy];
      const mean = row.matrix?.find(axis => axis.policy === policy)?.mean;
      const rates = (name, ranks) => ranks.map(k => fraction(metric?.[`${name}_at_${k}`])).join(" / ");
      lines.push(`| ${label(row.dataset)} | ${policy} | ${number(metric?.available)} / ${number(row.expected / 2)} | ${number(metric?.failed)} / ${number(metric?.missing)} / ${number(metric?.degraded)} | ${rates("hit", [1, 5, 10])} | ${rates("recall", [1, 5, 10])} | ${rates("all", [5, 10])} | ${fraction(mean?.initial_supporting_text_coverage)} / ${fraction(mean?.final_supporting_text_coverage)} |`);
    }
  }
  lines.push("", "Multi-turn EM versus single on completed answers with identical initial packets.", "",
    "| Dataset | Wins | Losses | Ties | Unpaired |", "| --- | ---: | ---: | ---: | ---: |");
  for (const row of report.datasets) {
    const pair = row.source_metrics?.paired_em;
    lines.push(`| ${label(row.dataset)} | ${number(pair?.wins)} | ${number(pair?.losses)} | ${number(pair?.ties)} | ${number(pair?.unpaired)} |`);
  }
  if (report.failure) failures.unshift(`- ${label(report.failure)}`);
  if (failures.length) lines.push("", "### Incomplete results", "", ...failures.map((line) => line.replaceAll("@", "&#64;")));
  return `${lines.join("\n")}\n`;
}
