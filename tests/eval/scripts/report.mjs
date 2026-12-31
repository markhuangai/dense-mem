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

export function reportedTokens(axis) {
  if (!axis) return unavailable;
  const { provider_calls: calls, usage_unavailable: missing, usage_unreconciled: unreconciled } = axis;
  if (![calls, missing, unreconciled].every((value) => Number.isSafeInteger(value) && value >= 0)) return unavailable;
  const measured = calls - missing - unreconciled;
  if (measured <= 0) return unavailable;
  const totals = [axis.reported_input_tokens, axis.reported_output_tokens, axis.reported_total_tokens];
  if (!totals.every(value => Number.isSafeInteger(value) && value >= 0)) return unavailable;
  const tokens = totals.map(number).join(" / ");
  return measured === calls ? tokens : `${tokens} (${number(measured)} of ${number(calls)} calls)`;
}

export function replayLines(entries) {
  const lines = ["", "### Same-packet replay", "",
    "Single reader, reduced versus full. Wins, losses and ties use R@5. Recovered and displaced sources use the top ten. SE groups identical trimmed queries within each dataset.",
    "", "| Dataset / subset | Matched / groups | R@5 reduced / full / zero / removed | Wins / losses / ties | Recovered / displaced | SE |",
    "| --- | ---: | ---: | ---: | ---: | ---: |"];
  const exclusions = [];
  for (const [dataset, value] of entries) {
    if (!value) {
      exclusions.push(label(dataset) + " unavailable");
      continue;
    }
    for (const key of ["all", "rare_name", "four_sources"]) {
      const row = value[key];
      const rates = ["reduced", "full", "zero", "removed"].map(arm => fraction(row[arm]?.r5)).join(" / ");
      lines.push(`| ${label(dataset)} / ${key} | ${number(row.n)} / ${number(row.groups)} | ${rates} | ${[row.wins, row.losses, row.ties].map(number).join(" / ")} | ${number(row.recovered)} / ${number(row.displaced)} | ${fraction(row.standard_error)} |`);
    }
    exclusions.push(label(dataset) + " " + (Object.entries(value.excluded).map(([k,v]) => label(k) + " " + number(v)).join(", ") || "0"));
  }
  return [...lines, "", "Exclusions by dataset — " + exclusions.join(" · "), ""];
}

function singleReaderLines(rows, shared) {
  const datasets = ["hotpotqa", "2wikimultihopqa", "musique", "nq_rear", "popqa"];
  const lines = ["| Equal-weight single-turn mean | R@5 | R@1 | R@10 | All@10 | EM | F1 | Initial text coverage |",
    "| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |"];
  for (const n of [3, 5]) {
    const group = datasets.slice(0,n).map(d => rows.find(row => row.dataset === d));
    const mean = key => {
      const values = group.map(row => {
        const axis = row?.matrix?.find(a => a.policy === "single");
        if (shared ? !row?.complete || !row.owned_cleanup : !row?.cells?.some(c => c.reader_policy === "single" && c.complete && c.owned_cleanup)) return;
        return row.source_metrics?.single?.[key] ?? axis?.mean?.[key];
      });
      return values.every(Number.isFinite) ? fraction(values.reduce((a,b) => a+b,0)/n) : unavailable;
    };
    lines.push(`| ${n === 3 ? "HotpotQA, 2WikiMultiHopQA, MuSiQue" : "Five datasets"} | ${["recall_at_5","recall_at_1","recall_at_10","all_at_10","exact_match","f1","initial_supporting_text_coverage"].map(mean).join(" | ")} |`);
  }
  if (shared) return [...lines, ""];
  return [...lines, ...replayLines(rows.map(row => [row.dataset, row.cells?.find(c => c.reader_policy === "single" && c.complete && c.owned_cleanup)?.weight_replay]))];
}

function selectionLines(report) {
  if (!report.scoring_method) return [];
  return [
    "- Scoring method: " + label(report.scoring_method),
    "- Requested image: " + label(report.requested_image, 300),
    "- Image revision: " + sourceRevision(report.image_revision),
  ];
}

export function evaluationSummary(report, { heading, source, image, workers }) {
  const policies = report.reader_mode === "single" && !report.recall_trial ? ["single"] : ["single", "multi_turn"];
  const setting = (key) => {
    const values = new Set(report.datasets.map(row => row.identity?.[key]).filter(Boolean));
    return values.size === 1 ? label(values.values().next().value) : values.size > 1 ? "Mixed settings" : unavailable;
  };
  const feature = key => {
    const values = new Set(report.datasets.map(row => row.server_settings?.[key]));
    if (values.size !== 1) return "mixed or unavailable";
    const value = values.values().next().value;
    return value === true ? "on" : value === false ? "off" : unavailable;
  };
  const count = report.completed_answers == null ? `has no verified counts for ${report.expected_answers} expected` :
    `completed ${report.completed_answers}/${report.expected_answers}`;
  const lines = [
    `**${heading}** ${count} answers. The run ${report.complete ? "passed" : "is incomplete"}.`,
    "",
    `- Runner source: \`${label(source)}\``,
    `- Image: \`${label(image)}\``,
    `- Model: \`${setting("model")}\``,
    `- Server settings: Decision provider ${feature("decision_configured")}, Recall reranking ${feature("recall_reranking")}, multi-hop ${feature("multi_hop")}, expansion ${feature("expansion")}`,
    `- Scoring policy: \`${setting("scoring_policy")}\``,
    `- Answer workers per dataset: ${number(workers)}`,
    ...(report.scoring_set ? [
      `- Scoring set: \`${label(report.scoring_set)}\` (selection v${number(report.selection_version)}), ${number(report.expected_questions)} questions.`,
      ...report.datasets.map(row => `- ${label(row.dataset)} · ${number(row.expected_questions)} questions · planned roster SHA-256 \`${label(row.roster_sha256)}\``),
    ] : []),
    report.scoring_set === "quick-100" ? "- Fixed sample only. Compare matching rosters. The evaluation-quick-comparison artifact requests 90 days of retention." :
    report.smoke ? "- Smoke sample only. The evaluation-smoke-comparison artifact requests 90 days of retention." :
      "- Numeric artifacts including `evaluation-comparison` request 90 days of retention. Check Actions for expiry.",
    ...(report.initial_recall ? [
      `- Initial Recall under 500 ms, ${report.initial_recall.under_500_ms}/${report.initial_recall.assigned} assigned. Validated returns ${report.initial_recall.validated}.`,
      `- Validated p50 / p95 (ns) ${report.initial_recall.p50_ns ?? unavailable} / ${report.initial_recall.p95_ns ?? unavailable}.`,
      `- Timely nondegraded returns with any / all support ${report.initial_recall.timely_any_support ?? unavailable} / ${report.initial_recall.timely_all_support ?? unavailable}. Unmeasured ${report.initial_recall.support_unavailable}.`,
    ] : []),
    "",
    ...selectionLines(report),
    ...(report.reader_mode && report.seed_version ? [`- Requested seed version: ${label(report.seed_version)}`] : []),
    `- Topic reads: ${report.condition === "enabled" ? "on" : "off"}`,
    ...(report.reader_mode ? [`- Readers: ${["single", "single+multiple"].includes(report.reader_mode) ? report.reader_mode : unavailable}. Requested multi-hop: ${report.multi_hop ? "on" : "off"}.`] : []), "",
    ...singleReaderLines(report.datasets, !report.recall_trial),
    "| Dataset | Policy | Status | Completed / expected | Failed | Missing | R@1 | R@5 | R@10 | All support | EM | F1 | Cited gold | Reported tokens (in / out / total) |",
    "| --- | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |",
  ];
  const hop = report.recall_trial === "hop";
  const split = ["split", "hop"].includes(report.recall_trial);
  const failures = [];
  for (const row of report.datasets) {
    for (const policy of policies) {
      const axis = row.matrix?.find((entry) => entry.policy === policy);
      const cell = split ? row.cells?.find((entry) => entry.reader_policy === policy) : row;
      const status = !cell || (split ? !axis && cell.completed == null : row.unavailable) ? unavailable :
        cell.complete ? "Complete" : "Incomplete";
      const mean = axis?.mean;
      const tokens = reportedTokens(axis);
      lines.push(`| ${label(row.dataset)} | ${policy} | ${status} | ${number(axis?.completed)} / ${number(axis?.expected ?? row.expected / policies.length)} | ${number(axis?.failed)} | ${number(axis?.missing)} | ${fraction(mean?.recall_at_1)} | ${fraction(mean?.recall_at_5)} | ${fraction(mean?.recall_at_10)} | ${fraction(axis?.all_support_recovery_rate)} | ${fraction(mean?.exact_match)} | ${fraction(mean?.f1)} | ${fraction(mean?.cited_gold_source_coverage)} | ${tokens} |`);
    }
    if (row.unavailable || row.failure) {
      const capture = row.capture_failure;
      const detail = capture ? ` (phase ${label(capture.phase)}, record ${label(capture.kind)}, sequence ${number(capture.sequence)}, reason ${label(capture.reason)}${capture.protection ? `, protection ${label(capture.protection)}` : ""})` : "";
      failures.push(`- **${label(row.dataset)}** — ${label(row.unavailable || row.failure)}${detail}`);
    }
  }
  lines.push("", "Reported tokens cover available measurements. Each dataset report records usage limitations.");
  if (report.datasets.some(row => row.headings)) {
    lines.push("", "### Frozen heading verification", "", "Historical model and embedding costs belong to the seed build.",
      "", "| Dataset | Verification (s) | Titles | Generated | Skips | Vectors |",
      "| --- | ---: | ---: | ---: | ---: | ---: |");
    for (const row of report.datasets) {
      const h = row.headings;
      if (!h) continue;
      const counts = [h.titles, h.generated, h.skipped, h.vectors];
      lines.push(`| ${label(row.dataset)} | ${seconds(row.timings_ms?.heading_verification)} | ${counts.map(value => number(value)).join(" | ")} |`);
    }
    lines.push("", "### Shared initial Recall", "", "Union coverage uses the final authorized lookup lists. Returned coverage uses the first ten Evidence slots. Historical source changes require matching membership receipts.",
      "", "| Dataset | Measured / expected | Union recall | Returned R@10 |", "| --- | ---: | ---: | ---: |");
    for (const row of report.datasets) {
      const m = row.source_metrics?.membership;
      const coverage = value => Number.isFinite(value) ? (100 * value).toFixed(2) + "%" : "Unavailable";
      if (m) lines.push(`| ${label(row.dataset)} | ${m.measured} / ${m.expected} | ${coverage(m.union_recall)} | ${coverage(m.returned_recall)} |`);
    }
  }
  if (!split) {
    lines.push("", "| Dataset | Scoring (s) | Capture sink (s) | Runtime log preservation (s) |", "| --- | ---: | ---: | ---: |");
    for (const { dataset, timings_ms: timings } of report.datasets) {
      lines.push(`| ${label(dataset)} | ${seconds(timings?.topics_enabled_scoring ?? timings?.ontology_off_scoring)} | ${seconds(timings?.capture_sink_ms)} | ${seconds(timings?.runtime_log_capture)} |`);
    }
  }
  if (split) {
    lines.push("", "### Independent job timing and receipt hashes", "",
      "| Dataset | Reader | Scoring (s) | Protected capture (s) | Scores SHA-256 | Cleanup SHA-256 |",
      "| --- | --- | ---: | ---: | --- | --- |");
    for (const row of report.datasets) for (const policy of policies) {
      const cell = row.cells?.find(item => item.reader_policy === policy);
      lines.push(`| ${label(row.dataset)} | ${policy} | ${seconds(cell?.timings_ms?.ontology_off_scoring)} | ${seconds(cell?.timings_ms?.capture_sink_ms)} | ${label(cell?.scores_sha256, 64)} | ${label(cell?.cleanup_sha256, 64)} |`);
    }
    lines.push("", "| Dataset | Reader | Server first Recall p50 / p95 / p99 (ms) | Client first Recall p50 / p95 / p99 (ms) | Time to answer p50 / p95 / p99 (ms) | Server provider attempts | Reader retries / timeouts | Total time to failure (s) |",
      "| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |");
    for (const row of report.datasets) for (const policy of policies) {
      const cell = row.cells?.find(item => item.reader_policy === policy);
      const stats = row.source_metrics?.[policy];
      const quantiles = key => ["p50_ms", "p95_ms", "p99_ms"].map(name => {
        const v = cell?.successful_timings?.[key]?.[name];
        return Number.isFinite(v) && v >= 0 ? v.toFixed(1) : unavailable;
      }).join(" / ");
      lines.push(`| ${label(row.dataset)} | ${policy} | ${quantiles("initial_search")} | ${quantiles("returned_recall")} | ${quantiles("time_to_answer")} | ${number(stats?.server_provider_attempts)} | ${number(stats?.reader_retries)} / ${number(stats?.reader_timeouts)} | ${seconds(stats?.total_time_to_failure_ms)} |`);
    }
    lines.push("", `Successful percentiles exclude failed attempts. Client and server elapsed times are measured separately. ${hop ? "Aggregate server" : "Server"} retry and timeout counts are unavailable; observed server backoff time is reported in the numeric receipt.`);
    if (hop) {
      lines.push("", "| Dataset | Assessment attempts / retries / timeouts | Verified count / timeout rows |",
        "| --- | --- | --- |");
      for (const row of report.datasets) {
        const stats = row.source_metrics?.single?.assessment;
        lines.push(`| ${label(row.dataset)} | ${number(stats?.attempts)} / ${number(stats?.retries)} / ${number(stats?.timeouts)} | ${number(stats?.observed)} / ${number(stats?.timeout_observed)} |`);
      }
      lines.push("", "Only protected assessment receipts are counted here. These are not reader counts or all-server retries. A missing count is not zero.");
    }
  }
  lines.push("", "### Initial canonical sources", "",
    "Hit counts questions with any labeled source. Recall averages the fraction of distinct labeled sources found. All requires every label, even when passages are alternatives. Each uses all expected questions and the first k Evidence slots. Multiple fragments of one source count once.",
    "", `| Dataset | Policy | Available / expected | Failed / missing / degraded | Hit@1 / 5 / 10 | Recall@1 / 5 / 10 | All@1 / 5 / 10 | Delivered text (initial / final) |`,
    "| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |");
  for (const row of report.datasets) {
    for (const policy of policies) {
      const metric = row.source_metrics?.[policy];
      const mean = row.matrix?.find(axis => axis.policy === policy)?.mean;
      const rates = (name, ranks) => ranks.map(k => fraction(metric?.[`${name}_at_${k}`])).join(" / ");
      lines.push(`| ${label(row.dataset)} | ${policy} | ${number(metric?.available)} / ${number(row.expected / policies.length)} | ${number(metric?.failed)} / ${number(metric?.missing)} / ${number(metric?.degraded)} | ${rates("hit", [1, 5, 10])} | ${rates("recall", [1, 5, 10])} | ${rates("all", [1, 5, 10])} | ${fraction(mean?.initial_supporting_text_coverage)} / ${fraction(mean?.final_supporting_text_coverage)} |`);
    }
  }
  if (!split) {
    lines.push("", "### Shared first Recall and reader outcomes", "",
      "Client elapsed times show p50 / p95 / p99 in milliseconds. Recall and answer times cover completed answers only. Failure times cover failed answers separately. Missing answers have no timing.",
      "Unavailable measurements include server initial search, SQL, embedding, assessment, reranking, reader HTTP, queue, backoff, overlap, unattributed time and timeout counts.", "",
      "| Dataset | Reader | Valid quotes | EM with all gold quotes | First Recall (ms) | Answer including Recall (ms) | Failure (ms) |",
      "| --- | --- | ---: | ---: | ---: | ---: | ---: |");
    const times = values => values?.map(ms => ms.toFixed(2)).join(" / ") ?? unavailable;
    for (const row of report.datasets) for (const policy of policies) {
      const m = row.source_metrics?.[policy];
      lines.push(`| ${label(row.dataset)} | ${policy} | ${fraction(m?.valid_quote_rate)} | ${fraction(m?.em_with_all_gold_quotes)} | ${times(m?.returned_recall_ms)} | ${times(m?.time_to_answer_ms)} | ${times(m?.time_to_failure_ms)} |`);
    }
    lines.push("", "### Server lookups inside the shared initial Recall", "",
      "Recall averages distinct gold source coverage over measured lookups only. Counts exclude subsequent reader calls.", "",
      "| Dataset | Lookup | Status | Attempted / measured | R@1 / 5 / 10 |",
      "| --- | --- | --- | ---: | ---: |");
    for (const row of report.datasets) {
      for (const key of ["hop_1", "hop_2"]) {
        const hop = row.source_metrics?.[key];
        const rates = hop?.measured ? hop.recall.map(fraction).join(" / ") : unavailable;
        lines.push(`| ${label(row.dataset)} | ${key} | ${hop?.status ?? unavailable} | ${number(hop?.attempted)} / ${number(hop?.measured)} | ${rates} |`);
      }
    }
  } else {
    lines.push("", "Multi-turn EM versus single requires matching versioned, policy-neutral first-reader inputs. Independent jobs may disagree on the inputs; this does not make a complete run incomplete.", "",
      "| Dataset | Wins | Losses | Ties | Unpaired | Input mismatches |",
      "| --- | ---: | ---: | ---: | ---: | ---: |");
    for (const row of report.datasets) {
      const pair = row.source_metrics?.paired_em;
      const rowsMatched = Number.isSafeInteger(pair?.wins) && Number.isSafeInteger(pair?.losses) && Number.isSafeInteger(pair?.ties) &&
        pair.wins + pair.losses + pair.ties > 0;
      lines.push(`| ${label(row.dataset)} | ${number(rowsMatched ? pair?.wins : null)} | ${number(rowsMatched ? pair?.losses : null)} | ${number(rowsMatched ? pair?.ties : null)} | ${number(pair?.unpaired)} | ${number(pair?.mismatched)} |`);
    }
  }
  if (report.failure) failures.unshift(`- ${label(report.failure)}`);
  if (failures.length) lines.push("", "### Incomplete results", "", ...failures.map((line) => line.replaceAll("@", "&#64;")));
  const markdown = `${lines.join("\n")}\n`;
  if (Buffer.byteLength(markdown) > 48000) throw new Error("Summary exceeds the safe reporting limit");
  return markdown;
}

const sourceRevision = value => typeof value === "string" && /^[a-f0-9]{40}$/.test(value) ? value : unavailable;
