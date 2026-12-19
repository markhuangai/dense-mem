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

function singleReaderLines(rows) {
  const datasets = ["hotpotqa", "2wikimultihopqa", "musique", "nq_rear", "popqa"];
  const lines = ["| Equal-weight single-turn mean | R@5 | R@1 | R@10 | All@10 | EM | Initial text coverage |",
    "| --- | ---: | ---: | ---: | ---: | ---: | ---: |"];
  for (const n of [3, 5]) {
    const group = datasets.slice(0,n).map(d => rows.find(row => row.dataset === d));
    const mean = key => {
      const values = group.map(row => {
        const axis = row?.matrix?.find(a => a.policy === "single");
        if (!row?.cells?.some(c => c.reader_policy === "single" && c.complete && c.owned_cleanup)) return;
        return row.source_metrics?.single?.[key] ?? axis?.mean?.[key];
      });
      return values.every(Number.isFinite) ? fraction(values.reduce((a,b) => a+b,0)/n) : unavailable;
    };
    lines.push(`| ${n === 3 ? "HotpotQA, 2WikiMultiHopQA, MuSiQue" : "Five datasets"} | ${["recall_at_5","recall_at_1","recall_at_10","all_at_10","exact_match","initial_supporting_text_coverage"].map(mean).join(" | ")} |`);
  }
  return [...lines, ...replayLines(rows.map(row => [row.dataset, row.cells?.find(c => c.reader_policy === "single" && c.complete && c.owned_cleanup)?.weight_replay]))];
}

function selectionLines(report) {
  if (!report.scoring_method) return [];
  return [
    "- Scoring method: " + label(report.scoring_method),
    "- Requested image: " + label(report.requested_image, 300),
    "- Image revision: " + rerankSource(report.image_revision),
  ];
}

export function evaluationSummary(report, { heading, source, image, workers }) {
  if (report.recall_trial === "rerank") return rerankSummary(report, { source, image, workers });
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
    ...selectionLines(report),
    ...(["split", "hop"].includes(report.recall_trial) ? singleReaderLines(report.datasets) : []),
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
      lines.push(`| ${label(row.dataset)} | ${policy} | ${status} | ${number(axis?.completed)} / ${number(axis?.expected ?? row.expected / 2)} | ${number(axis?.failed)} | ${number(axis?.missing)} | ${fraction(mean?.recall_at_1)} | ${fraction(mean?.recall_at_5)} | ${fraction(mean?.recall_at_10)} | ${fraction(axis?.all_support_recovery_rate)} | ${fraction(mean?.exact_match)} | ${fraction(mean?.f1)} | ${fraction(mean?.cited_gold_source_coverage)} | ${tokens} |`);
    }
    if (row.unavailable || row.failure) {
      const capture = row.capture_failure;
      const detail = capture ? ` (phase ${label(capture.phase)}, record ${label(capture.kind)}, sequence ${number(capture.sequence)}, reason ${label(capture.reason)}${capture.protection ? `, protection ${label(capture.protection)}` : ""})` : "";
      failures.push(`- **${label(row.dataset)}** — ${label(row.unavailable || row.failure)}${detail}`);
    }
  }
  lines.push("", "Reported tokens cover available measurements. Each dataset report records usage limitations.");
  if (!split) {
    lines.push("", "| Dataset | Scoring (s) | Capture sink (s) | Runtime log preservation (s) |", "| --- | ---: | ---: | ---: |");
    for (const { dataset, timings_ms: timings } of report.datasets) {
      lines.push(`| ${label(dataset)} | ${seconds(timings?.ontology_off_scoring)} | ${seconds(timings?.capture_sink_ms)} | ${seconds(timings?.runtime_log_capture)} |`);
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
    "", `| Dataset | Policy | Available / expected | Failed / missing / degraded | Hit@1 / 5 / 10 | Recall@1 / 5 / 10 | ${split ? "All@1 / 5 / 10" : "All@5 / 10"} | Delivered text (initial / final) |`,
    "| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |");
  for (const row of report.datasets) {
    for (const policy of policies) {
      const metric = row.source_metrics?.[policy];
      const mean = row.matrix?.find(axis => axis.policy === policy)?.mean;
      const rates = (name, ranks) => ranks.map(k => fraction(metric?.[`${name}_at_${k}`])).join(" / ");
      lines.push(`| ${label(row.dataset)} | ${policy} | ${number(metric?.available)} / ${number(row.expected / 2)} | ${number(metric?.failed)} / ${number(metric?.missing)} / ${number(metric?.degraded)} | ${rates("hit", [1, 5, 10])} | ${rates("recall", [1, 5, 10])} | ${rates("all", split ? [1, 5, 10] : [5, 10])} | ${fraction(mean?.initial_supporting_text_coverage)} / ${fraction(mean?.final_supporting_text_coverage)} |`);
    }
  }
  lines.push("", split
    ? "Multi-turn EM versus single requires matching versioned, policy-neutral first-reader inputs. Independent jobs may disagree on the inputs; this does not make a complete run incomplete."
    : "Multi-turn EM versus single on completed answers with identical initial packets.", "",
    split ? "| Dataset | Wins | Losses | Ties | Unpaired | Input mismatches |" : "| Dataset | Wins | Losses | Ties | Unpaired |",
    split ? "| --- | ---: | ---: | ---: | ---: | ---: |" : "| --- | ---: | ---: | ---: | ---: |");
  for (const row of report.datasets) {
    const pair = row.source_metrics?.paired_em;
    const rowsMatched = Number.isSafeInteger(pair?.wins) && Number.isSafeInteger(pair?.losses) && Number.isSafeInteger(pair?.ties) &&
      pair.wins + pair.losses + pair.ties > 0;
    const showOutcome = !split || rowsMatched;
    lines.push(`| ${label(row.dataset)} | ${number(showOutcome ? pair?.wins : null)} | ${number(showOutcome ? pair?.losses : null)} | ${number(showOutcome ? pair?.ties : null)} | ${number(pair?.unpaired)} |${split ? ` ${number(pair?.mismatched)} |` : ""}`);
  }
  if (report.failure) failures.unshift(`- ${label(report.failure)}`);
  if (failures.length) lines.push("", "### Incomplete results", "", ...failures.map((line) => line.replaceAll("@", "&#64;")));
  const markdown = `${lines.join("\n")}\n`;
  if (Buffer.byteLength(markdown) > 48000) throw new Error("Summary exceeds the safe reporting limit");
  return markdown;
}

const closedDatasets = ["hotpotqa", "musique", "2wikimultihopqa", "nq_rear", "popqa"];
const exactHash = value => typeof value === "string" && /^[a-f0-9]{64}$/.test(value) ? value : unavailable;
const rerankSource = value => typeof value === "string" && /^[a-f0-9]{40}$/.test(value) ? value : unavailable;
const rerankImage = value => typeof value === "string" &&
  /^ghcr\.io\/markhuangai\/dense-mem-preview:test-[1-9]\d*@sha256:[0-9a-f]{64}$/.test(value) ? value : unavailable;

// Render only closed/known fields. Neither failure details, arbitrary strings,
// per-question identifiers, nor provider inputs/results form part of Markdown.
function rerankSummary(report, { source, image, workers }) {
  const lines = [
    "**Decision reranking: live PR evaluation**",
    "", number(report.completed_answers) + " / " + number(report.expected_answers) + " answers. " +
      (report.complete === true && report.rerank_complete === true ? "Complete." : "Incomplete; do not treat this as a complete run."),
    "", "- Source: `" + rerankSource(source) + "`", "- Preview image: `" + rerankImage(image) + "`",
    ...selectionLines(report),
    "- Decision route requested: gpt-6-luna; reported identities counted separately below.",
    "- Answer workers per cell: " + number(workers),
    "- Five datasets, independent single (decision_hop) and multi-turn (ordinary) cells. This is not a full public campaign or a controlled reader-only performance delta.",
    "", "### Final answer and initially returned canonical sources",
    "", "EM/F1 refer to the final answer. Source rankings here use the initial returned canonical sources, not final answer history or the same-shortlist replay.",
    "", "| Dataset | Reader | Status | Answers / expected | Final EM / F1 | Initial returned source Recall@1 / 5 / 10 | All sources@10 |",
    "| --- | --- | --- | ---: | ---: | ---: | ---: |",
  ];
  const rows = closedDatasets.map(id => [id, report.datasets?.find(row => row?.dataset === id)]);
  const rates = (m, name) => [1, 5, 10].map(k => fraction(m?.[name + "_at_" + k])).join(" / ");
  const fields = (m, keys) => keys.map(k => number(m?.[k])).join(" / ");
  const cells = rows.flatMap(([id, row]) => policies.map(reader => [id, row, reader, row?.cells?.find(c => c.reader_policy === reader)]));
  const writeRow = (...values) => lines.push("| " + values.join(" | ") + " |");
  for (const [id, row, reader, cell] of cells) {
    const axis = row?.matrix?.find(a => a.policy === reader), initial = row?.source_metrics?.[reader];
    writeRow(id, reader, cell?.complete === true && cell?.owned_cleanup === true ? "Complete" : "Incomplete",
      number(axis?.completed) + " / " + number(axis?.expected), fraction(axis?.mean?.exact_match) + " / " + fraction(axis?.mean?.f1),
      rates(initial, "recall"), fraction(initial?.all_at_10));
  }

  lines.push("", "### Same admitted shortlist, before and after Decision ordering", "",
    "Rates are conditional on measured stages. Unmeasured, degraded and skipped stages are not scored as zero. Later Recall is not the initial hop.",
    "", "| Dataset | Reader | Stage | Attempted / measured | Scored / degraded / skipped / failed / unscored | Before R@1 / 5 / 10 | After R@1 / 5 / 10 | Before / after complete sources@10 |",
    "| --- | --- | --- | ---: | ---: | ---: | ---: | ---: |");
  for (const [id, , reader, cell] of cells) {
    const summary = cell?.rerank_summary;
    for (const stage of ["initial", "hop_1", "hop_2", "later_recall"]) {
      const measure = stage === "initial" ? summary?.initial : summary?.followups?.[stage];
      writeRow(id, reader, stage, fields(measure, ["attempted","measured"]),
        fields(measure, ["scored","degraded","skipped","failed","unscored"]), rates(measure?.before, "recall"), rates(measure?.after, "recall"),
        fraction(measure?.before?.all_at_10) + " / " + fraction(measure?.after?.all_at_10));
    }
  }
  lines.push("", "### Final consumed source union", "",
    "This is tracked separately from initial returned rank and final answer quality.",
    "", "| Dataset | Reader | Verified / lower bound / unavailable rows | Optional fallback rows |", "| --- | --- | ---: | ---: |");
  for (const [id, , reader, cell] of cells) {
    const summary = cell?.rerank_summary;
    writeRow(id, reader, fields(summary?.final_union, ["verified","lower_bound","unavailable"]), number(summary?.optional_fallback_rows));
  }

  lines.push("", "### Independent cell timings and numeric artifact custody", "",
    "| Dataset | Reader | Server initial search p50 / p95 / p99 (ms) | Client returned Recall p50 / p95 / p99 (ms) | Time to answer p50 / p95 / p99 (ms) | Scores SHA-256 | Verified cleanup SHA-256 |",
    "| --- | --- | ---: | ---: | ---: | --- | --- |");
  for (const [id, , reader, cell] of cells) {
    const quantiles = key => ["p50_ms","p95_ms","p99_ms"].map(k => {
      const value = cell?.successful_timings?.[key]?.[k];
      return Number.isFinite(value) && value >= 0 ? value.toFixed(1) : unavailable;
    }).join(" / ");
    writeRow(id, reader, quantiles("initial_search"), quantiles("returned_recall"), quantiles("time_to_answer"),
      exactHash(cell?.scores_sha256), cell?.owned_cleanup === true ? exactHash(cell?.cleanup_sha256) : unavailable);
  }

  lines.push("", "### Decision work, separate from reader work", "",
    "| Dataset | Reader | Phase | Requests / retries / timeouts | Model reported (configured / other) | Input / output tokens | Requests missing input / output usage |",
    "| --- | --- | --- | ---: | ---: | ---: | ---: |");
  for (const [id, , reader, cell] of cells) for (const phase of ["reranking","assessment"]) {
    const work = cell?.rerank_summary?.work?.[phase];
    writeRow(id, reader, phase, fields(work, ["requests","retries","timeouts"]), fields(work, ["model_configured","model_other"]),
      fields(work, ["input_tokens","output_tokens"]), fields(work, ["unknown_input_requests","unknown_output_requests"]));
  }

  lines.push("", "Missing provider usage is unknown, not free or zero. Request counts are not monetary cost.",
    "", "### Paired EM with equal first-reader input", "",
    "Pairs require an identical versioned, policy-neutral first-reader input digest, the same question/ordinal, and verified job receipts. The initial Recall packets need not be identical, and later retrieval or tool use may differ. This is not a reader-only causal estimate. Input mismatches and incomplete or unpaired rows are counted separately.",
    "", "| Dataset | Wins / losses / ties | Unpaired / input mismatches / incomplete |", "| --- | ---: | ---: |");
  for (const [id, row] of rows) {
    const pair = row?.source_metrics?.paired_em;
    const outcomes = Number.isSafeInteger(pair?.wins) && Number.isSafeInteger(pair?.losses) && Number.isSafeInteger(pair?.ties) &&
      pair.wins + pair.losses + pair.ties > 0 ? fields(pair, ["wins","losses","ties"]) : unavailable;
    writeRow(id, outcomes, fields(pair, ["unpaired","mismatched","incomplete"]));
  }
  lines.push("", "Numeric detail, including stage loss and coverage, is in the evaluation-comparison artifact for two days.");
  const markdown = lines.join("\n") + "\n";
  if (Buffer.byteLength(markdown) > 48000) throw new Error("Summary exceeds the safe reporting limit");
  return markdown;
}
