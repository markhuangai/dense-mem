import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { parseTrialComparisonArgs, readTrialReceipt, renderTrialComparison } from "./trial-comparison.mjs";
import { sha256, splitManifest, summarizeHop } from "../../../.github/scripts/evaluation-policy.mjs";
import { aggregateRerank, pairRerankReaders, rerankCellEvidence, validRerankJob, validRerankScore } from "./rerank-aggregate.mjs";

const h = (c = "a") => c.repeat(64);
const sha = bytes => createHash("sha256").update(bytes).digest("hex");
const scan = lines => lines.split("\n").filter(line => line.startsWith("| hotpotqa/single | "));
const names = ["hotpotqa", "2wikimultihopqa", "musique", "nq_rear", "popqa"];

function receipt(run, { model = "synthetic", value = 0.75, split = true, hop = false, artifactDir, mask = 1 } = {}) {
  const source = (run === "1" ? "a" : "b").repeat(40);
  const image = `ghcr.io/markhuangai/dense-mem-preview@sha256:${h(run === "1" ? "a" : "b")}`;
  const rows = names.map(dataset => {
    const matrix = [], cells = [], source_metrics = {};
    for (const policy of ["single", "multi_turn"]) {
      const generation = hop && policy === "single";
      const identity = { version: hop ? 3 : split ? 2 : 1, workflow_run_id: run, source_revision: source, image, dataset,
        registry_sha256: h(), canonical_sha256: h("b"), mapping_sha256: h("c"),
        seed_image: `ghcr.io/markhuangai/dense-mem-eval-seeds@sha256:${h("d")}`,
        scoring_policy: "public-rag-em-f1-canonical-sources-v2", prompt_sha256: h("e"),
        model, embedding_model: "text-embedding-3-small", embedding_dimensions: 1536,
        context_window_tokens: 16384, answer_workers: 6, history_policy: "default",
        text_followup_policy: "default", retrieval_strategy: generation ? "generation_hop" : "ordinary", seed_version: "20261216T230000000Z-v2.9.6",
        recall_trial: hop ? "hop" : split ? "split" : undefined, reader_policy: split ? policy : undefined,
        run_id: `${run}-${dataset}-off-${policy}`, manifest_sha256: h("f"), run_attempt: 1 };
      matrix.push({ policy, expected: 1000, completed: 1000, failed: 0, missing: 0, provider_calls: 2,
        usage_unavailable: policy === "single" ? 1 : 2, usage_unreconciled: 0,
        reported_input_tokens: 7, reported_output_tokens: 3, reported_total_tokens: 10,
        mean: { recall_at_10: value, exact_match: 0.5 } });
      const cell = { reader_policy: policy, identity, complete: true, expected: 1000, completed: 1000,
        owned_cleanup: true, scores_sha256: h("e"), cleanup_sha256: h("b"),
        server_usage: { embedding: { attempts: 2, available: 0, unavailable: 1, partial: 1,
          reported_input_tokens: 5, reported_total_tokens: 5, reported_output_tokens: 0,
          reported_input_attempts: 1, reported_total_attempts: 1 } },
        successful_timings: { version: hop ? "hop-timing-v1" : "split-timing-v1",
          time_to_answer: { p50_ms: run === "1" ? 100 : 120, p95_ms: 150, p99_ms: 175 } } };
      if (artifactDir) {
        const artifact = path.join(artifactDir, `evaluation-${dataset}-off-${policy}`, "scores.json");
        mkdirSync(path.dirname(artifact), { recursive: true });
        const scores = Array.from({ length: 1000 }, (_, i) => ({ policy, question_id: `${dataset}:${i}`, completed: true,
          exact_match: i === 0 && run === "2" ? 1 : 0, initial_sha256: h(i === 0 && run === "2" ? "d" : "a"),
          membership: i === 0 ? { version: 1, ordinal_sha256: h("a"), gold_count: 2, candidate_union: [mask], returned_top10: [mask] } : undefined }));
        if (hop) for (const row of scores) {
          row.membership ??= {version: 1, ordinal_sha256: h("a"), gold_count: 2, candidate_union: [0], returned_top10: [0]};
          const v = row.membership.returned_top10[0] ? 0.5 : 0;
          Object.assign(row, {degraded: false, memory_calls: 1, recall_at_1: v, recall_at_5: v, recall_at_10: v,
            initial_supporting_text_coverage: 0, all_support_at_5: false, cited_gold_source_coverage: 0,
            timing: {reader_timeouts: 0, calls: [{server_us: 1000, rerank_http_us: 0, assessment_http_us: 0}]},
            trial_outcome: {version: 1, hit_at_1: v > 0, hit_at_5: v > 0, hit_at_10: v > 0,
              all_at_1: false, exact_match_with_all_valid_quotes: false, reader_timed_out: false}});
          if (generation) row.hop = {version: 1, initial_search_us: 1, stop_reason: "sufficient", rounds: 1, lookups: 0, attempted_lookups: 0,
            assessment: {attempts: 1, retries: 0, timeouts: 0}, optional_degradation: false, first_rank_changed: false, candidate_union_verified: true, recovered_top10: [0], displaced_top10: [0],
            stages: [{lookup: 0, recall: [v,v,v], text_coverage: 0, candidate_union_verified: true, membership: row.membership}]};
        }
        if (generation) cell.hop_summary = summarizeHop(scores);
        const payload = JSON.stringify({ identity, expected_answers: 1000, completed_answers: 1000, scores });
        writeFileSync(artifact, payload);
        cell.scores_sha256 = sha(payload);
        const cleaned = JSON.stringify({version:1, complete:true, run_attempt:1, run_id:identity.run_id,
          manifest_sha256:identity.manifest_sha256, scores_sha256:cell.scores_sha256});
        writeFileSync(path.join(path.dirname(artifact), "cleanup.json"), cleaned);
        cell.cleanup_sha256 = sha(cleaned);
      }
      cells.push(cell);
      source_metrics[policy] = { valid_quote_rate: 0.9, reader_retries: 2, reader_timeouts: 1, timing_us: { sql_only: 2000, overlap: 5000 } };
    }
    source_metrics.paired_em = { wins: 0, losses: 0, ties: 0, unpaired: 1000, mismatched: 998, unavailable: 2 };
    return { dataset, identity: cells[0].identity, expected: 2000, completed: 2000, complete: true, owned_cleanup: true, matrix, cells, source_metrics };
  });
  const report = { workflow_run_id: run, run_attempt: 1, source_revision: source, image,
    created_at: "2026-12-16T20:08:10Z", recall_trial: hop ? "hop" : split ? "split" : undefined,
    ...(hop ? { hop_version: 1, hop_complete: true } : { split_version: split ? 1 : undefined, split_complete: split }),
    expected_answers: 10000, completed_answers: 10000, complete: true,
    full_public_campaign: !split, datasets: rows };
  const hosted = { run_id: run, run_attempt: 1, source_revision: source, created_at: "2026-12-16T20:08:10Z",
    jobs: [{ dataset: "hotpotqa", reader_policy: "single", job_id: "123", job_name: "Evaluate hotpotqa ontology off single" }] };
  return { report, sha256: sha(JSON.stringify(report)), artifacts: artifactDir,
    provenance: { report: hosted, sha256: sha(JSON.stringify(hosted)) } };
}

test("matched receipts display current metrics and separated percentages, milliseconds, and percent deltas", () => {
  const events = [];
  const report = renderTrialComparison({ current: receipt("2"), reference: receipt("1", { value: 0.5 }), referenceType: "accepted",
    emit: (...event) => events.push(event) });
  assert.ok(scan(report).some(row => row.includes("recall_at_10 | 75.00% | 50.00% | 25.00 pp")));
  assert.ok(scan(report).some(row => row.includes("time_to_answer.p50_ms | 120.0 ms | 100.0 ms | 20.0 ms (20.0%)")));
  assert.ok(report.includes("| Three multi-hop datasets | recall_at_10 | 75.00% | 50.00% | 25.00 pp |"));
  assert.ok(report.includes("| hotpotqa | Unavailable | 1000 | 998 | 2 |"));
  assert.ok(report.includes("valid_quote_rate | 90.00%"));
  assert.ok(report.includes("2026-12-16T20:08:10Z"));
  assert.ok(report.includes("[Job 123](https://github.com/markhuangai/dense-mem/actions/runs/2/job/123)"));
  assert.ok(scan(report).some(line => line.includes("7 / 3 / 10 (1 of 2 calls) | 5 / Unavailable / 5 (0 of 2 fully reported, 1 partial; field attempts 1/0/1)")));
  assert.ok(report.split("\n").some(line => line.startsWith("| hotpotqa/multi_turn |") && line.includes("Unavailable | 5 / Unavailable / 5 (0 of 2 fully reported, 1 partial; field attempts 1/0/1)")));
  assert.deepEqual(events, [["INFO", "eval_comparison", { run_id: "2", reference_run_id: "1", matched_cells: 10, expected_cells: 10 }]]);
  assert.ok(Buffer.byteLength(report, "utf8") <= 48000);
});

test("historical, incompatible, failed and unsupported split references never yield a delta", () => {
  const next = receipt("2");
  const failed = receipt("1", { value: 0.5 });
  failed.report.datasets[0].cells[0].owned_cleanup = false;
  const stale = receipt("1", { value: 0.5 });
  stale.report.split_version = 7;
  const partial = receipt("1", { value: 0.5 });
  partial.report.split_complete = false;
  partial.report.complete = false;
  partial.report.completed_answers = 9999;
  partial.report.datasets[0].matrix[0].completed = 999;
  partial.report.datasets[0].matrix[0].failed = 1;
  for (const reference of [receipt("1", { split: false, value: 0.5 }), receipt("1", { model: "other", value: 0.5 }), failed, stale, partial]) {
    const events = [];
    const report = renderTrialComparison({ current: next, reference, referenceType: "accepted", emit: (...args) => events.push(args) });
    assert.ok(scan(report).some(row => row.includes("recall_at_10 | 75.00% | 50.00% | Unavailable")));
    assert.ok(events.some(event => event[0] === "WARN" && event[1] === "eval_reference_unavailable" &&
      event[2].dataset === "hotpotqa" && event[2].reader_policy === "single"));
  }
  assert.ok(scan(renderTrialComparison({ current: next })).some(row => row.includes("recall_at_10 | 75.00% | Unavailable | Unavailable")));
});

test("verified question artifacts report paired changes; changed bytes and duplicate datasets fail closed", t => {
  const dir = mkdtempSync(path.join(os.tmpdir(), "split-comparison-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const current = receipt("2", { artifactDir: path.join(dir, "current"), mask: 2 });
  const reference = receipt("1", { artifactDir: path.join(dir, "previous"), mask: 1 });
  const report = renderTrialComparison({ current, reference, referenceType: "accepted" });
  assert.ok(scan(report).some(row => row.includes("| 1000 | 1 / 0 / 999 | 1 / 1000 | 1 | 1 / 1 | 1 / 1 |")));
  const file = path.join(current.artifacts, "evaluation-hotpotqa-off-single", "scores.json");
  writeFileSync(file, "{}");
  assert.throws(() => renderTrialComparison({ current, reference, referenceType: "accepted" }), /identity mismatch/);
  assert.throws(() => readTrialReceipt(file, h()), /identity mismatch/);
  current.report.datasets[4] = current.report.datasets[0];
  delete current.artifacts;
  assert.throws(() => renderTrialComparison({ current }), /duplicate dataset/);
});

test("wrong run or duplicate cell metadata fails closed", () => {
  const bad = receipt("2");
  bad.provenance.report.run_id = "1";
  assert.throws(() => renderTrialComparison({ current: bad }), /metadata differs/);
  bad.provenance.report.run_id = "2";
  bad.provenance.report.jobs.push(bad.provenance.report.jobs[0]);
  assert.throws(() => renderTrialComparison({ current: bad }), /Duplicate job/);
});

test("server totals preserve known partial embedding usage and label mixed coverage", () => {
  const next = receipt("2");
  const usage = next.report.datasets[0].cells[0].server_usage;
  usage.assessment = { attempts: 1, available: 1, unavailable: 0, partial: 0,
    reported_input_tokens: 4, reported_output_tokens: 6, reported_total_tokens: 10,
    reported_input_attempts: 1, reported_output_attempts: 1, reported_total_attempts: 1 };
  const report = renderTrialComparison({ current: next });
  assert.ok(scan(report).some(line => line.includes("9 / 6 / 15 (1 of 3 fully reported, 1 partial; field attempts 2/1/2)")));
});

test("primary single-turn R@5 precedes historical details and older replay stays unavailable", () => {
  const markdown = renderTrialComparison({ current: receipt("2") });
  assert.ok(markdown.indexOf("| Three multi-hop datasets | recall_at_5 |") > 0);
  assert.ok(markdown.indexOf("recall_at_5") < markdown.indexOf("recall_at_10"));
  assert.match(markdown, /Same-packet replay[\s\S]+hotpotqa unavailable/);
});

test("a verified hop intervention can use an accepted ordinary reference; only equal timing definitions get deltas", () => {
  const current = receipt("2"), previous = receipt("1", { value: 0.5 });
  Object.assign(current.report, { recall_trial: "hop", hop_version: 1, hop_complete: true });
  delete current.report.split_complete;
  delete current.report.split_version;
  for (const row of current.report.datasets) for (const cell of row.cells) {
    Object.assign(cell.identity, { version: 3, recall_trial: "hop", retrieval_strategy: cell.reader_policy === "single" ? "generation_hop" : "ordinary" });
    cell.successful_timings.version = "hop-timing-v1";
    cell.successful_timings.initial_search = {p50_ms: 20};
  }
  for (const row of previous.report.datasets) for (const cell of row.cells) cell.successful_timings.initial_search = {p50_ms: 50};
  const render = () => renderTrialComparison({ current, reference: previous, referenceType: "accepted" });
  assert.match(render(), /generation_hop\/single versus ordinary\/single/);
  assert.ok(scan(render()).some(line => line.includes("recall_at_10 | 75.00% | 50.00% | 25.00 pp")));
  assert.ok(scan(render()).some(line => line.includes("initial_search.p50_ms | 20.0 ms | 50.0 ms | Unavailable")));
  assert.ok(scan(render()).some(line => line.includes("time_to_answer.p50_ms | 120.0 ms | 100.0 ms | 20.0 ms")));
  previous.report.datasets[0].cells[0].identity.mapping_sha256 = h("d");
  assert.ok(scan(render()).some(line => line.includes("recall_at_10 | 75.00% | 50.00% | Unavailable")));
});

test("an owned cleanup pair is verified from saved bytes before publishing a paired result", t => {
  const dir = mkdtempSync(path.join(os.tmpdir(), "cleanup-comparison-"));
  t.after(() => rmSync(dir, {recursive:true, force:true}));
  const current = receipt("2", {artifactDir:dir});
  writeFileSync(path.join(dir, "evaluation-hotpotqa-off-single", "cleanup.json"), "{}");
  assert.throws(() => renderTrialComparison({current}), /identity mismatch/);
});

test("identical gold ordinals do not make pre-hydration and rechecked candidate unions comparable", t => {
  const dir = mkdtempSync(path.join(os.tmpdir(), "union-semantics-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const current = receipt("2", { hop: true, artifactDir: path.join(dir, "current"), mask: 2 });
  const previous = receipt("1", { artifactDir: path.join(dir, "previous"), mask: 1 });
  const markdown = renderTrialComparison({ current, reference: previous, referenceType: "accepted" });
  assert.match(markdown, /pre-hydration union and a hop rechecked eligible union are not comparable/);
  assert.ok(scan(markdown).some(line => line.includes("| 1000 | 1 / 0 / 999 | 1 / 1000 | 1 | Unavailable | 1 / 1 |")));
  // The independent ordinary multi-turn control uses the same channel union as the saved ordinary control.
  assert.ok(markdown.split("\n").some(line => line.startsWith("| hotpotqa/multi_turn | 1000 |") &&
    line.includes("| 1 | 1 / 1 | 1 / 1 |")));
});

test("current hop evidence remains visible when history or an unrelated cell is unavailable", t => {
  const dir = mkdtempSync(path.join(os.tmpdir(), "current-only-hop-"));
  t.after(() => rmSync(dir, {recursive:true, force:true}));
  const args = parseTrialComparisonArgs(["comparison.md","aggregate.json",h(),"--current-artifacts",dir]);
  assert.equal(args.currentArtifacts,dir);
  assert.equal(args.referenceArtifacts,undefined);
  assert.throws(() => parseTrialComparisonArgs(["comparison.md","aggregate.json",h(),"--reference-artifacts",dir]),
    /Reference evidence requires a reference receipt/);
  const current = receipt("2", {hop:true,artifactDir:dir});
  assert.ok(renderTrialComparison({current}).includes("sufficient:1000"));
  const broken = current.report.datasets.find(row => row.dataset === "hotpotqa");
  broken.complete = broken.owned_cleanup = current.report.complete = current.report.hop_complete = false;
  broken.cells = broken.cells.filter(cell => cell.reader_policy === "single");
  broken.matrix = broken.matrix.filter(axis => axis.policy === "single");
  current.report.completed_answers = 9000;
  current.sha256 = sha(JSON.stringify(current.report));
  rmSync(path.join(dir,"evaluation-hotpotqa-off-multi_turn"),{recursive:true});
  const partial = renderTrialComparison({current});
  assert.ok(partial.split("\n").some(line => line.startsWith("| hotpotqa |") && line.includes("sufficient:1000")));
  assert.ok(scan(partial).some(line => line.includes("recall_at_10 | 75.00% | Unavailable | Unavailable")));
});

const workV4 = ({ calls = 0, rejected = 0, succeeded = calls, interrupted = false } = {}) => ({
  tasks: calls + rejected ? 1 : 0, validated_tasks: succeeded > 0 && !interrupted ? 1 : 0,
  interrupted_tasks: interrupted ? 1 : 0, batches: calls + rejected ? 1 : 0, requests: calls,
  retries: Math.max(0, calls + rejected - 1), not_dispatched: rejected, validated: succeeded, failed: calls + rejected - succeeded,
  timeouts: 0, model_reported: succeeded, model_configured: succeeded, model_other: 0, input_reports: succeeded, output_reports: 0, cached_reports: 0,
  cache_write_reports: 0, input_tokens: succeeded * 32, output_tokens: 0, cached_tokens: 0, cache_write_tokens: 0,
});

function v4Score(dataset, reader, i = 0) {
  const single = reader === "single";
  const membership = { version: 1, ordinal_sha256: h("a"), gold_count: 2, candidate_union: [3], returned_top10: [3] };
  const timing = { tool: "recall_memory", successful: true, client_us: 20000, server_us: 10000, statements: 5,
    provider_attempts: single ? 2 : 1, sql_only_us: 700, provider_only_us: single ? 350 : 200,
    overlap_us: 0, application_us: single ? 8800 : 8950, queue_us: 100, backoff_us: 40, residual_us: 10,
    embedding_http_us: 0, assessment_http_us: single ? 150 : 0, rerank_http_us: 200, fusion_us: 100,
    selection_us: 100, space_merge_us: 60 };
  const lookup = { lookup: 0, scored: 1, degraded: 0, skipped: 0, failed: 0, unscored: 0,
    reasons: { complete_valid_score_distribution: 1 }, channels: [3], hydrated: [3], grouping: "disabled",
    before_grouping: [3], after_grouping: [3], after_refinement: [3], preselection: [3], shortlist: [3],
    reranking: workV4({ calls: 1, rejected: 1 }),
    before: { recall: [0, 0.5, 0.5], text_coverage: 0.5, membership: { ...membership, returned_top10: [1] } },
    after: { recall: [0.5, 1, 1], text_coverage: 1, membership } };
  return {
    question_id: `${dataset}:${i}`, condition: "off", policy: reader, completed: true, degraded: false,
    initial_ms: 20, initial_sha256: h("a"), initial_empty: false, full_ms: 120, elapsed_ms: 100, answer_words: 4,
    recall_at_1: 0.5, recall_at_5: 1, recall_at_10: 1, all_support_at_5: true, all_support_retrieved: true,
    initial_supporting_text_coverage: 1, final_supporting_text_coverage: 1, exact_match: single ? 0 : 1, f1: single ? 0.5 : 1,
    citations: 2, valid_citations: 2, cited_gold_source_coverage: 1, memory_calls: 1, provider_calls: 1,
    usage_unavailable: 1, usage_unreconciled: 0, reported_input_tokens: 0, reported_output_tokens: 0, reported_total_tokens: 0,
    trial_outcome: { version: 1, hit_at_1: true, hit_at_5: true, hit_at_10: true, all_at_1: false,
      exact_match_with_all_valid_quotes: !single, reader_timed_out: false },
    first_reader_version: "first-reader-v1", first_reader_sha256: h("f"),
    reader_input_version: "memory-calls-v1", reader_input_sha256: h("e"), membership,
    timing: { version: 2, calls: [timing], reader_attempts: 1, reader_retries: 0, reader_timeouts: 0,
      reader_http_us: 50000, reader_queue_us: 1000, reader_backoff_us: 0 },
    rerank: { version: 1, complete: true, initial_search_us: 2500, final_union: "verified", optional_fallback_only: false,
      calls: [{ call: 0, stop: single ? "sufficient" : "off", rounds: single ? 1 : 0, attempted_lookups: 0, lookups: [lookup],
        reranking: workV4({ calls: 1, rejected: 1 }), assessment: workV4({ calls: single ? 1 : 0 }), abandoned_reranking: workV4(),
        target_decision_fallback: false }] },
  };
}

const withoutProof = row => {
  const { membership, rerank, ...partial } = row;
  return partial;
};

const matchedUsageV4 = (attempts, { partial = attempts, input = partial, output = 0, inputTokens = input * 32, outputTokens = 0 } = {}) => ({
  attempts, available: 0, unavailable: attempts - partial, partial,
  reported_input_tokens: inputTokens, reported_output_tokens: outputTokens, reported_total_tokens: 0,
  ...(input ? { reported_input_attempts: input } : {}), ...(output ? { reported_output_attempts: output } : {}),
});

const lostEmbeddingV4 = { attempts: 1, available: 0, unavailable: 1, partial: 0,
  reported_input_tokens: 0, reported_output_tokens: 0, reported_total_tokens: 0 };

function v4Campaign(run, { complete = true, dir, only = false, embedding, captureComplete = true } = {}) {
  const registry = { datasets: names.map(dataset => ({ id: dataset, adapter: dataset, corpus: { rows: 12000 }, questions: { rows: 1000 } })) };
  const plan = { trial: "rerank", repository: "markhuangai/dense-mem", base: "b".repeat(40),
    source: (run === "80" ? "a" : "c").repeat(40), seedVersion: "20261215T154439000Z-v2.9.6",
    registryHash: h("b"), runID: run, image: `ghcr.io/markhuangai/dense-mem-preview:test-100@sha256:${h("d")}`,
    pr: "100", answerWorkers: 6, manifestHash: sha256(JSON.stringify(splitManifest(registry.datasets, "rerank"))),
    pins: {}, jobs: {} };
  const reports = [], jobs = [];
  for (const d of registry.datasets) {
    plan.pins[d.id] = { image: `ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:${h("d")}`, mapping_sha256: h("c"), canonical_sha256: h("b") };
    for (const p of ["single", "multi_turn"]) {
      const job_id = String(200 + jobs.length);
      const bind = { version: 3, workflow_run_id: run, run_attempt: 1, job_id, workflow_sha: plan.source,
        head_ref: "refs/heads/feat/1081-decision-reranking", preview_status_id: "1", production_e2e_status_id: "2", repository_ci_status_id: "3" };
      jobs.push({ dataset: d.id, reader_policy: p, job_id, job_name: `Public RAG evaluation / Evaluate ${d.id} ontology off ${p}` });
      plan.jobs[`${d.id}/${p}`] = bind;
      if (only && d.id !== "hotpotqa") continue;
      const identity = { version: 4, recall_trial: "rerank", run_id: `${run}-${d.id}-off-${p}`, run_attempt: 1, workflow_run_id: run,
        pr_number: plan.pr, source_revision: plan.source, source_repository: plan.repository, base_revision: plan.base,
        image: plan.image, registry_sha256: plan.registryHash, manifest_sha256: plan.manifestHash, seed_version: plan.seedVersion,
        seed_image: plan.pins[d.id].image, mapping_sha256: h("c"), canonical_sha256: h("b"), dataset: d.id, reader_policy: p,
        condition: "off", evaluation_phase: "answers", retrieval_strategy: p === "single" ? "decision_hop" : "ordinary",
        answer_workers: 6, model: "dense-mem-testing", context_window_tokens: 500000,
        embedding_model: "text-embedding-3-small", embedding_dimensions: 1536,
        scoring_policy: "public-rag-em-f1-canonical-sources-v2", prompt_sha256: h("e"), history_policy: "incremental-history-v1",
        text_followup_policy: "unseen-text-v1", rerank_binding: bind };
      const base = v4Score(d.id, p);
      const scores = Array.from({ length: complete ? 1000 : 1 }, (_, i) => ({ ...base, question_id: `${d.id}:${i}` }));
      const result = { identity, scores, expected_answers: 1000, completed_answers: scores.length,
        corpus_rows: d.corpus.rows, restored_rows: d.corpus.rows, model_verified_before_cutoff: true,
        capture_complete: captureComplete, complete, comparison_matrix: [{ policy: p, ...rerankCellEvidence(scores).axis }],
        server_usage: { decision_rerank: matchedUsageV4(scores.length),
          ...(p === "single" ? { decision_assessment: matchedUsageV4(scores.length) } : {}),
          ...(embedding ? { embedding } : {}) } };
      const raw = dir ? JSON.stringify(result) : "";
      const scores_sha256 = dir ? sha(raw) : h("a");
      const cleanup = JSON.stringify({ version: 2, complete: true, run_attempt: 1, run_id: identity.run_id,
        manifest_sha256: identity.manifest_sha256, scores_sha256, rerank_binding: bind });
      if (dir) {
        const cell = path.join(dir, `evaluation-${d.id}-off-${p}`);
        mkdirSync(cell, { recursive: true });
        writeFileSync(path.join(cell, "scores.json"), raw);
        writeFileSync(path.join(cell, "cleanup.json"), cleanup);
      }
      reports.push({ ...result, scores_sha256, cleanup_sha256: sha(cleanup), owned_cleanup: true, transfer_mismatch: false });
    }
  }
  const provenance = { run_id: run, run_attempt: 1, source_revision: plan.source, created_at: "2026-12-18T22:00:00Z", jobs };
  return { registry, plan, reports, provenance };
}

test("rerank aggregate verifies ten owned cells and separates order, final matches, and physical work", () => {
  const { registry, reports, plan } = v4Campaign("80");
  const result = aggregateRerank(registry, reports, plan);
  assert.equal(result.rerank_complete, true);
  assert.equal(result.full_public_campaign, false);
  assert.equal(result.expected_answers, 10000);
  assert.equal(result.completed_answers, 10000);
  const { cells: [single, multi], source_metrics: metrics } = result.datasets[0];
  assert.equal(single.rerank_summary.initial.measured, 1000);
  assert.equal(single.rerank_summary.initial.before.recall_at_10, 0.5);
  assert.equal(single.rerank_summary.initial.after.recall_at_10, 1);
  assert.equal(single.rerank_summary.initial.losses.recovered, 1000);
  assert.equal(single.rerank_summary.followups.later_recall.attempted, 0);
  assert.equal(single.rerank_summary.work.reranking.tasks, 1000);
  assert.equal(single.rerank_summary.work.reranking.requests, 1000);
  assert.equal(single.rerank_summary.work.reranking.not_dispatched, 1000);
  assert.equal(single.rerank_summary.work.reranking.output_tokens, null);
  assert.equal(single.rerank_summary.work.reranking.unknown_output_requests, 1000);
  assert.equal(single.rerank_summary.work.assessment.requests, 1000);
  assert.equal(multi.rerank_summary.work.assessment.requests, 0);
  assert.equal(single.decision_transport.phases.reranking.reconciliation, "exact_closed_roster");
  assert.equal(single.decision_transport.phases.assessment.reconciliation, "exact_closed_roster");
  assert.equal(multi.decision_transport.phases.assessment.state, "not_applicable");
  assert.equal(single.successful_timings.initial_search.p95_ms, 2.5);
  assert.equal(single.successful_timings.returned_recall.p95_ms, 20);
  assert.equal(single.successful_timings.time_to_answer.p95_ms, 120);
  assert.equal(metrics.paired_em.wins, 1000);
  assert.equal(metrics.paired_em.unpaired, 0);
  assert.ok(!JSON.stringify(result).includes('"question_id"'));
  assert.ok(!JSON.stringify(result).includes('"returned_top10"'));
});

test("independent Decision transport survives missing order proof without inflating certified work", () => {
  const { registry, reports: [single, multi], plan } = v4Campaign("80", { complete: false, only: true });
  const partial = { ...single, capture_complete: false,
    scores: [{ ...withoutProof(single.scores[0]), rerank_unavailable: "replay_conflict" }],
    server_usage: { decision_rerank: matchedUsageV4(3, { partial: 2, input: 2, output: 1, inputTokens: 0, outputTokens: 7 }),
      decision_assessment: matchedUsageV4(1, { partial: 0 }) } };
  const project = (a, b = multi) => aggregateRerank(registry, [a, b], plan).datasets[0].cells;
  const [cell, ordinary] = project(partial);
  assert.equal(cell.complete, false);
  assert.equal(cell.rerank_summary.work.reranking, null);
  assert.equal(cell.rerank_summary.certified_lower_bound, null);
  assert.equal(cell.server_usage, undefined, "the embedding path cannot count Decision transport");
  const transport = cell.decision_transport;
  assert.equal(transport.capture_complete, false);
  assert.equal(transport.scope, "matched_http_lower_bound");
  assert.deepEqual(transport.coverage, { expected_rows: 1000, score_rows: 1, rows_with_verified_timing: 1, rows_with_order_proof: 0 });
  assert.deepEqual(transport.phases.reranking, { state: "matched_http_lower_bound", matched_http_attempts: 3, unmatched_http_attempts: null,
    reconciliation: "includes_certified_floor", usage: { attempts_with_some_usage: 2, attempts_without_usage: 1,
      input: { reported_attempts: 2, unreported_matched_attempts: 1, reported_tokens: 0 },
      output: { reported_attempts: 1, unreported_matched_attempts: 2, reported_tokens: 7 } } });
  assert.equal(transport.phases.assessment.matched_http_attempts, 1);
  assert.equal(transport.phases.assessment.usage.input.reported_tokens, null, "unreported usage is not zero");
  assert.equal(ordinary.decision_transport.phases.assessment.state, "not_applicable");
  assert.equal(ordinary.decision_transport.phases.assessment.matched_http_attempts, null);
  assert.equal(ordinary.rerank_summary.work.reranking.requests, 1, "overlapping transport is not added to work");

  const [missing] = project({ ...partial, server_usage: {} });
  assert.equal(missing.decision_transport.phases.reranking.state, "unavailable");
  assert.equal(missing.decision_transport.phases.reranking.matched_http_attempts, null);
  const [noCustody] = project({ ...partial, owned_cleanup: false });
  assert.equal(noCustody.decision_transport, undefined);
  for (const claim of [
    { ...partial.server_usage.decision_rerank, attempts: 4 },
    matchedUsageV4(3, { partial: 2, input: 1 }),
    { ...partial.server_usage.decision_rerank, reported_total_attempts: 1, reported_total_tokens: 7 },
    { ...partial.server_usage.decision_rerank, returned_model: "PRIVATE" },
  ]) {
    const [bad] = project({ ...partial, server_usage: { ...partial.server_usage, decision_rerank: claim } });
    const p = bad.decision_transport.phases.reranking;
    assert.deepEqual(p, { state: "invalid", matched_http_attempts: null, unmatched_http_attempts: null, reconciliation: null, usage: null });
    assert.equal(bad.decision_transport.phases.assessment.matched_http_attempts, 1);
  }
});

test("owned embedding HTTP survives a missing reply without crediting invented usage or timing", () => {
  const { registry, reports: [single], plan } = v4Campaign("80", { complete: false, only: true });
  const { timing, ...unproved } = withoutProof(single.scores[0]);
  const partialReport = { ...single, capture_complete: false,
    scores: [{ ...unproved, rerank_unavailable: "timing_unavailable" }],
    server_usage: { ...single.server_usage, embedding: lostEmbeddingV4 } };
  const project = r => aggregateRerank(registry, [r], plan).datasets[0].cells[0];
  const cell = project(partialReport);
  assert.equal(cell.complete, false);
  assert.equal(cell.timed_observations, 0);
  assert.equal(cell.rerank_summary.proof_rows, 0);
  assert.equal(cell.successful_timings, undefined);
  assert.equal(cell.server_usage, undefined);
  assert.equal(cell.decision_transport.phases.reranking.matched_http_attempts, 1);
  assert.deepEqual(cell.embedding_transport, { version: 1, scope: "matched_http_lower_bound",
    matched_http_attempts: 1, unmatched_http_attempts: null, fully_reported_attempts: 0,
    partially_reported_attempts: 0, unavailable_usage_attempts: 1,
    usage: Object.fromEntries(["input", "output", "total"].map(k =>
      [k, { reported_attempts: 0, unreported_matched_attempts: 1, reported_tokens: null }])) });

  const mixed = project({ ...partialReport, server_usage: { ...partialReport.server_usage,
    embedding: { attempts: 3, available: 1, unavailable: 1, partial: 1,
      reported_input_tokens: 7, reported_output_tokens: 0, reported_total_tokens: 7,
      reported_input_attempts: 2, reported_output_attempts: 1, reported_total_attempts: 2 } } }).embedding_transport;
  assert.equal(mixed.matched_http_attempts, 3);
  assert.equal(mixed.usage.output.reported_tokens, 0, "a genuinely reported zero remains zero");
  assert.equal(mixed.usage.output.unreported_matched_attempts, 2);
  assert.equal(mixed.usage.total.reported_tokens, 7);
  assert.equal(project({ ...partialReport, owned_cleanup: false }).embedding_transport, undefined);
  assert.equal(project({ ...partialReport, transfer_mismatch: true }).embedding_transport, undefined);
  assert.equal(project({ ...partialReport, server_usage: {} }).embedding_transport, undefined);
  const bad = { ...lostEmbeddingV4, reported_input_tokens: 7 };
  assert.equal(project({ ...partialReport, server_usage: { embedding: bad } }).embedding_transport, undefined);
});

test("whole-cell embedding usage and partial embedding transport are mutually exclusive", () => {
  const { registry, reports: [report], plan } = v4Campaign("80", { only: true });
  const scores = report.scores.map(row => {
    const first = row.timing.calls[0];
    return { ...row, timing: { ...row.timing, calls: [{ ...first, provider_attempts: first.provider_attempts + 1,
      embedding_http_us: 100, provider_only_us: first.provider_only_us + 100, application_us: first.application_us - 100 }] } };
  });
  const embedding = { attempts: 1000, available: 1000, unavailable: 0, partial: 0,
    reported_input_tokens: 7000, reported_output_tokens: 0, reported_total_tokens: 7000,
    reported_input_attempts: 1000, reported_output_attempts: 1000, reported_total_attempts: 1000 };
  const project = r => aggregateRerank(registry, [r], plan).datasets[0].cells[0];
  const evidence = { ...report, scores, server_usage: { ...report.server_usage, embedding } };
  const complete = project(evidence), incomplete = project({ ...evidence, complete: false });
  assert.equal(complete.complete, true);
  assert.deepEqual(complete.server_usage, { embedding });
  assert.equal(complete.embedding_transport, undefined);
  assert.equal(incomplete.complete, false);
  assert.equal(incomplete.server_usage, undefined);
  assert.equal(incomplete.embedding_transport.matched_http_attempts, 1000);
  assert.equal(incomplete.embedding_transport.unmatched_http_attempts, null);
});

test("transport receipt covers disjoint complete, abandoned target and partial physical work without adding it twice", () => {
  const { registry, reports: [single], plan } = v4Campaign("80", { complete: false, only: true });
  const completed = structuredClone(single.scores[0]), call = completed.rerank.calls[0];
  Object.assign(call, { stop: "deadline", attempted_lookups: 1, abandoned_reranking: workV4({ calls: 1, succeeded: 0 }) });
  completed.timing.calls[0].provider_attempts = 3;
  completed.degraded = completed.rerank.optional_fallback_only = true;
  completed.rerank.final_union = "lower_bound";
  const partialBase = v4Score("hotpotqa", "single", 1), source = partialBase.rerank.calls[0];
  const work = { ...source.reranking, output_reports: 1 };
  const prefix = { ...source, stop: "prefix_only", rounds: 0, assessment: workV4(), reranking: work,
    lookups: [{ ...source.lookups[0], reranking: { ...work } }], timing: partialBase.timing.calls[0] };
  const row = { ...withoutProof(partialBase), rerank_unavailable: "physical_capture_unavailable",
    rerank_partial: { version: 1, scope: "certified_lower_bound", calls: [prefix] } };
  assert.equal(validRerankScore(completed, "decision_hop"), true);
  assert.equal(validRerankScore(row, "decision_hop"), true);
  const scores = [completed, row];
  const report = { ...single, scores, completed_answers: 2, capture_complete: false,
    comparison_matrix: [{ policy: "single", ...rerankCellEvidence(scores).axis }] };
  const project = census => aggregateRerank(registry, [{ ...report,
    server_usage: { decision_rerank: census, decision_assessment: matchedUsageV4(1) } }], plan).datasets[0].cells[0];
  const good = project(matchedUsageV4(4, { partial: 3, input: 3, output: 1, inputTokens: 96 }));
  assert.equal(good.rerank_summary.work.reranking.requests, 1);
  assert.equal(good.rerank_summary.work.reranking.not_dispatched, 1);
  assert.equal(good.rerank_summary.work.abandoned_reranking.requests, 1);
  assert.equal(good.rerank_summary.certified_lower_bound.work.reranking.requests, 1);
  assert.equal(good.rerank_summary.certified_lower_bound.work.reranking.not_dispatched, 1);
  const matched = good.decision_transport.phases.reranking;
  assert.equal(matched.state, "matched_http_lower_bound");
  assert.equal(matched.matched_http_attempts, 4, "the independent census overlaps, not sums with, the three certified HTTP attempts");
  assert.equal(matched.usage.output.reported_tokens, 0, "this zero was independently reported");
  assert.equal(matched.usage.input.unreported_matched_attempts, 1);
  for (const bad of [
    matchedUsageV4(2, { output: 1 }), // Omits a certified physical attempt.
    matchedUsageV4(4, { partial: 1, input: 1, output: 1 }), // Erases a certified input token report.
    matchedUsageV4(4, { partial: 3, input: 3, output: 1, inputTokens: 63 }), // Erases known input tokens.
    matchedUsageV4(4, { partial: 3, input: 3, output: 0 }), // Erases a certified explicit output zero.
    matchedUsageV4(4, { partial: 4, input: 4, output: 1 }), // Relabels known missing input as a report.
    matchedUsageV4(4, { partial: 2, input: 2, output: 1, inputTokens: 65 }), // Adds tokens without a new input report.
  ]) {
    const phase = project(bad).decision_transport.phases.reranking;
    assert.equal(phase.state, "invalid");
    assert.equal(phase.matched_http_attempts, null);
  }
});

test("the matched census must reconcile exactly on an owned wholly complete cell", () => {
  const { registry, reports: [single], plan } = v4Campaign("80", { only: true });
  const project = v => aggregateRerank(registry, [{ ...single,
    server_usage: { ...single.server_usage, decision_rerank: v } }], plan).datasets[0].cells[0];
  const exact = project(matchedUsageV4(1000));
  assert.equal(exact.complete, true);
  assert.equal(exact.decision_transport.phases.reranking.reconciliation, "exact_closed_roster");
  assert.equal(exact.decision_transport.phases.reranking.unmatched_http_attempts, null);
  for (const wrong of [matchedUsageV4(1001), matchedUsageV4(1000, { inputTokens: 32001 }),
    matchedUsageV4(1000, { partial: 999 }), undefined]) {
    const cell = project(wrong);
    assert.equal(cell.complete, false);
    assert.equal(cell.rerank_summary.proof_rows, 1000, "the trusted order work remains a separate view");
    assert.equal(cell.decision_transport.phases.reranking.matched_http_attempts, null);
  }
});

test("rerank retains unavailable denominators and rejects mismatched jobs, invalid scopes and false physical claims", () => {
  const { registry, reports, plan } = v4Campaign("80", { complete: false, only: true });
  const [single, multi] = reports;
  const partial = { ...single, scores: [{ ...withoutProof(single.scores[0]), rerank_unavailable: "physical_capture_unavailable" }] };
  const result = aggregateRerank(registry, [partial, multi], plan);
  const d = result.datasets[0];
  assert.equal(result.rerank_complete, false);
  assert.equal(result.expected_answers, 10000);
  assert.equal(result.completed_answers, 2);
  assert.equal(d.cells[0].rerank_summary.initial.before, null);
  assert.equal(d.cells[0].rerank_summary.proof_unavailable, 1000);
  assert.equal(d.cells[0].rerank_summary.unavailable_reasons.physical_capture_unavailable, 1);
  assert.equal(d.cells[0].rerank_summary.unavailable_reasons.missing_score, 999);
  assert.equal(d.cells[0].rerank_summary.unavailable_reasons.unclassified, 0);
  assert.equal(d.source_metrics.paired_em.unpaired, 1000);
  assert.equal(d.source_metrics.paired_em.unavailable, 1);
  assert.equal(d.cells[0].successful_timings.initial_search, undefined);
  assert.equal(d.cells[0].successful_timings.returned_recall.p95_ms, 20);
  assert.equal(d.source_metrics.single.recall_at_10, 0.001);
  for (const patch of [
    { transfer_mismatch: true },
    { identity: { ...single.identity, rerank_binding: multi.identity.rerank_binding } },
    { scores: [{ ...single.scores[0], private_text: "NOT-A-NUMERIC-FIELD" }] },
  ]) {
    const r = aggregateRerank(registry, [{ ...single, ...patch }, multi], plan);
    assert.equal(r.datasets[0].cells[0].identity, undefined);
    assert.equal(r.rerank_complete, false);
    assert.ok(!JSON.stringify(r).includes("NOT-A-NUMERIC-FIELD"));
  }
  assert.equal(validRerankJob({ ...single.identity.rerank_binding, run_attempt: 2 }, plan.runID, plan.source), false);
  const changed = structuredClone(single.scores[0]);
  changed.rerank.calls[0].lookups[0].shortlist = [1];
  assert.equal(validRerankScore(changed, "decision_hop"), false);
  const fake = structuredClone(single.scores[0]);
  fake.rerank.calls[0].reranking.requests = 0;
  fake.rerank.calls[0].reranking.input_reports = 0;
  fake.rerank.calls[0].reranking.input_tokens = 0;
  assert.equal(validRerankScore(fake, "decision_hop"), false);
  assert.equal(validRerankScore({ ...single.scores[0], rerank_unavailable: "timing_unavailable" }, "decision_hop"), false);
  assert.equal(validRerankScore({ ...withoutProof(single.scores[0]), rerank_unavailable: "arbitrary-provider-text" }, "decision_hop"), false);
  const model = structuredClone(single.scores[0]);
  model.rerank.calls[0].reranking.model_other = 1;
  assert.equal(validRerankScore(model, "decision_hop"), false);
  model.rerank.calls[0].reranking.model_configured = 0;
  model.rerank.calls[0].lookups[0].reranking = { ...model.rerank.calls[0].reranking };
  assert.equal(validRerankScore(model, "decision_hop"), true);
  assert.equal(rerankCellEvidence([model]).rerank_summary.work.reranking.model_other, 1);
  assert.deepEqual(pairRerankReaders(single.scores, [{ ...multi.scores[0], first_reader_sha256: h("0") }]),
    { wins: 0, losses: 0, ties: 0, unpaired: 1000, mismatched: 1, unavailable: 0, incomplete: 999 });
});

test("rerank comparison verifies a partial score/cleanup/job receipt and does not treat a generation-only reference as causal", t => {
  const dir = mkdtempSync(path.join(os.tmpdir(), "rerank-comparison-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const campaign = v4Campaign("80", { complete: false, dir, only: true, embedding: lostEmbeddingV4, captureComplete: false });
  const report = aggregateRerank(campaign.registry, campaign.reports, campaign.plan);
  const current = { report, sha256: sha(JSON.stringify(report)), artifacts: dir,
    provenance: { report: campaign.provenance, sha256: sha(JSON.stringify(campaign.provenance)) } };
  const historical = receipt("1", { hop: true });
  const text = renderTrialComparison({ current, reference: historical, referenceType: "accepted" });
  assert.ok(Buffer.byteLength(text, "utf8") <= 48000);
  assert.ok(text.includes("## Decision rerank evaluation"));
  const sourceTable = text.split("#### Final returned source scores\n")[1].split("#### Reader answer scores")[0];
  assert.ok(sourceTable.includes("| recall_at_1 | recall_at_5 | recall_at_10 |"));
  assert.ok(sourceTable.includes("| hotpotqa/single | 0.05% / n/a / n/a | 0.10% / n/a / n/a | 0.10% / 75.00% / n/a |"));
  assert.ok(sourceTable.includes("| popqa/multi_turn | n/a / n/a / n/a |"));
  assert.ok(text.includes("| hotpotqa/single | initial_search | 2.5 ms / n/a / n/a |"));
  assert.ok(text.includes("1/1000 (999)"));
  assert.ok(text.includes("| hotpotqa | 1 / 0 / 0 | 999 | 0 | 0 |"));
  assert.ok(text.includes("Descriptive only (different Decision route)"));
  assert.ok(text.includes("### Verified Decision work"));
  assert.ok(text.includes("### Independently matched Decision HTTP (lower bounds)"));
  assert.ok(text.includes("hotpotqa/single | reranking | 1 / 1 / 1 (1000) | 1 | 32 / Unavailable | 0 / 1"));
  assert.ok(text.includes("### Matched embedding HTTP from incomplete cells (lower bounds)"));
  assert.ok(text.includes("| hotpotqa/single | 1 | 0 / 0 / 1 | Unavailable / Unavailable / Unavailable | 1 / 1 / 1 |"));
  assert.ok(!renderTrialComparison({ current: { ...current, provenance: undefined } }).includes("### Matched embedding HTTP from incomplete cells"));
  assert.ok(!text.includes("Decision adapters are tested synthetically"));
  const cell = report.datasets.find(d => d.dataset === "hotpotqa").cells[0];
  cell.embedding_transport.matched_http_attempts++;
  current.sha256 = sha(JSON.stringify(report));
  assert.throws(() => renderTrialComparison({ current }), /Inconsistent saved rerank metrics/);
  cell.embedding_transport.matched_http_attempts--;
  cell.decision_transport.phases.reranking.matched_http_attempts++;
  current.sha256 = sha(JSON.stringify(report));
  assert.throws(() => renderTrialComparison({ current }), /Inconsistent saved rerank metrics/);
  cell.decision_transport.phases.reranking.matched_http_attempts--;
  current.sha256 = sha(JSON.stringify(report));
  const cleanupPath = path.join(dir, "evaluation-hotpotqa-off-single", "cleanup.json");
  const bad = JSON.stringify({ version: 2, complete: true, run_attempt: 1, run_id: cell.identity.run_id,
    manifest_sha256: cell.identity.manifest_sha256, scores_sha256: cell.scores_sha256,
    rerank_binding: { ...cell.identity.rerank_binding, job_id: "999" } });
  writeFileSync(cleanupPath, bad);
  assert.throws(() => renderTrialComparison({ current }), /Saved numeric receipt identity mismatch/);
  cell.cleanup_sha256 = sha(bad);
  current.sha256 = sha(JSON.stringify(report));
  assert.throws(() => renderTrialComparison({ current }), /Saved cleanup differs/);
});

test("complete authenticated rerank comparison keeps the ten-cell score, timing and custody inventory within 48,000 bytes", t => {
  const dir = mkdtempSync(path.join(os.tmpdir(), "rerank-full-comparison-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const receiptV4 = run => {
    const artifacts = path.join(dir, run);
    const campaign = v4Campaign(run, { dir: artifacts });
    const report = aggregateRerank(campaign.registry, campaign.reports, campaign.plan);
    assert.equal(report.rerank_complete, true);
    const { provenance } = campaign;
    return { report, sha256: sha(JSON.stringify(report)), artifacts,
      provenance: { report: provenance, sha256: sha(JSON.stringify(provenance)) } };
  };
  const current = receiptV4("80"), reference = receiptV4("81"), events = [];
  const markdown = renderTrialComparison({ current, reference, referenceType: "saved", emit: (...entry) => events.push(entry) });
  assert.ok(Buffer.byteLength(markdown, "utf8") <= 48000);
  const section = (title, until) => markdown.split(title + "\n")[1].split(until)[0];
  const source = section("#### Final returned source scores", "#### Reader answer scores");
  const answers = section("#### Reader answer scores", "### Latency by clock and outcome");
  const clocks = section("### Latency by clock and outcome", "### Current work and measured decomposition");
  assert.ok(source.includes("| initial_supporting_text_coverage | final_supporting_text_coverage |"));
  assert.ok(answers.includes("| exact_match | f1 | cited_gold_source_coverage | em_with_all_gold_quotes | valid_quote_rate |"));
  assert.ok(answers.includes("| hotpotqa/single | 0.00% / 0.00% / 0.00 pp |"));
  assert.ok(answers.includes("| hotpotqa/multi_turn | 100.00% / 100.00% / 0.00 pp |"));
  assert.ok(markdown.includes("Exact closed roster"));
  assert.ok(markdown.includes("### Current versus saved per-question evidence"));
  for (const dataset of names) for (const policy of ["single", "multi_turn"]) {
    const key = `${dataset}/${policy}`;
    assert.ok(source.includes(`| ${key} |`) && answers.includes(`| ${key} |`));
    for (const clock of ["initial_search", "returned_recall", "time_to_answer"]) {
      assert.ok(clocks.includes(`| ${key} | ${clock} |`), `missing ${key} ${clock}`);
    }
    for (const r of [current, reference]) {
      const cell = r.report.datasets.find(d => d.dataset === dataset).cells.find(c => c.reader_policy === policy);
      const job = cell.identity.rerank_binding.job_id, run = r.report.workflow_run_id;
      assert.ok(markdown.includes(`[Job ${job}](https://github.com/markhuangai/dense-mem/actions/runs/${run}/job/${job}) | ${cell.scores_sha256} / ${cell.cleanup_sha256} |`));
    }
  }
  assert.deepEqual(events, [["INFO", "eval_comparison", { run_id: "80", reference_run_id: "81", matched_cells: 10, expected_cells: 10 }]]);
});

test("rerank follow-up measurements and timed failures cannot become another initial lookup or zero usage", () => {
  const single = v4Score("hotpotqa", "single");
  const first = single.rerank.calls[0];
  first.attempted_lookups = 1;
  first.stop = "no_progress";
  first.lookups.push({ ...first.lookups[0], lookup: 1 });
  Object.assign(first.reranking, { tasks: 2, batches: 2, requests: 2, retries: 2, not_dispatched: 2,
    validated_tasks: 2, validated: 2, failed: 2, model_reported: 2, model_configured: 2, input_reports: 2, input_tokens: 64 });
  single.timing.calls[0].provider_attempts = 3;
  assert.equal(validRerankScore(single, "decision_hop"), true);
  const stats = rerankCellEvidence([single]);
  assert.equal(stats.rerank_summary.initial.measured, 1);
  assert.equal(stats.rerank_summary.followups.hop_1.attempted, 1);
  assert.equal(stats.rerank_summary.followups.hop_1.measured, 1);
  assert.equal(stats.rerank_summary.followups.hop_2.measured, 0);
  assert.equal(stats.rerank_summary.work.reranking.input_tokens, 64);

  const multi = v4Score("hotpotqa", "multi_turn");
  multi.memory_calls = 2;
  multi.timing.calls.push({ ...multi.timing.calls[0] });
  multi.rerank.calls.push({ ...multi.rerank.calls[0], call: 1 });
  multi.completed = false;
  multi.exact_match = 0;
  multi.f1 = 0;
  multi.timing.reader_timeouts = 1;
  Object.assign(multi.trial_outcome, { exact_match_with_all_valid_quotes: false, failure: "reader_error", reader_timed_out: true });
  assert.equal(validRerankScore(multi, "ordinary"), true);
  const failed = rerankCellEvidence([multi]);
  assert.equal(failed.rerank_summary.initial.measured, 1);
  assert.equal(failed.rerank_summary.followups.later_recall.measured, 1);
  assert.equal(failed.rerank_summary.work.assessment.requests, 0);
  assert.equal(failed.rerank_summary.work.assessment.input_tokens, null);
  assert.equal(failed.successful_timings.timed_out_answers, 1);
  assert.equal(failed.successful_timings.time_to_failure.p95_ms, 120);
  assert.equal(failed.successful_timings.time_to_answer, undefined);
  assert.equal(failed.axis.failed, 1);
});

test("a proven prepack rejection is not counted as a batch, retry, HTTP request, or reported zero usage", () => {
  const row = v4Score("hotpotqa", "single");
  const call = row.rerank.calls[0], lookup = call.lookups[0], timing = row.timing.calls[0];
  call.reranking = { ...workV4({ rejected: 1 }), batches: 0 };
  lookup.reranking = { ...call.reranking };
  lookup.scored = 0;
  lookup.degraded = 1;
  lookup.reasons = { optional_provider_failure: 1 };
  lookup.after = lookup.before;
  row.membership = lookup.before.membership;
  row.recall_at_1 = 0;
  row.recall_at_5 = row.recall_at_10 = 0.5;
  row.all_support_at_5 = row.all_support_retrieved = false;
  row.initial_supporting_text_coverage = row.final_supporting_text_coverage = 0.5;
  row.trial_outcome.hit_at_1 = false;
  row.degraded = row.rerank.optional_fallback_only = true;
  Object.assign(call, { stop: "initial_degraded", rounds: 0, assessment: workV4() });
  Object.assign(timing, { provider_attempts: 0, provider_only_us: 0, rerank_http_us: 0, assessment_http_us: 0, application_us: 9150 });
  assert.equal(validRerankScore(row, "decision_hop"), true);
  const accounted = rerankCellEvidence([row]).rerank_summary.work.reranking;
  assert.equal(accounted.tasks, 1);
  assert.equal(accounted.batches, 0);
  assert.equal(accounted.requests, 0);
  assert.equal(accounted.retries, 0);
  assert.equal(accounted.not_dispatched, 1);
  assert.equal(accounted.prepack_rejections, 1);
  assert.equal(accounted.input_tokens, null);
  call.reranking.retries = 2;
  assert.equal(validRerankScore(row, "decision_hop"), false);
});

test("rerank logical completion cannot borrow a failed retry or an unrelated task", () => {
  const ordinary = v4Score("hotpotqa", "multi_turn");
  const c = ordinary.rerank.calls[0], l = c.lookups[0];
  assert.equal(c.reranking.failed, 1);
  assert.equal(c.reranking.validated_tasks, 1);
  l.scored = 0;
  l.degraded = 1;
  l.reasons = { optional_provider_failure: 1 };
  l.after = l.before;
  assert.equal(validRerankScore(ordinary, "ordinary"), false, "a prior failed attempt does not make this logical task fail");
  const orphan = v4Score("hotpotqa", "multi_turn");
  orphan.rerank.calls[0].reranking.tasks = 0;
  orphan.rerank.calls[0].reranking.validated_tasks = 0;
  assert.equal(validRerankScore(orphan, "ordinary"), false, "physical work needs a logical task");
  const nullTime = v4Score("hotpotqa", "multi_turn");
  nullTime.rerank.initial_search_us = null;
  assert.equal(validRerankScore(nullTime, "ordinary"), false, "full proof requires actually measured initial search");
});

test("numeric retry count permits at most one retry per actual provider batch", () => {
  const row = v4Score("hotpotqa", "multi_turn");
  const c = row.rerank.calls[0], lookup = c.lookups[0], timing = row.timing.calls[0];
  const setAttempts = calls => {
    c.reranking = workV4({ calls, succeeded: 1 });
    lookup.reranking = { ...c.reranking };
    timing.provider_attempts = calls;
  };
  setAttempts(2);
  assert.equal(validRerankScore(row, "ordinary"), true);
  assert.equal(rerankCellEvidence([row]).rerank_summary.work.reranking.retries, 1);
  // Keep the logical partition, physical totals and timing consistent so only the retry ceiling fails.
  setAttempts(3);
  assert.equal(validRerankScore(row, "ordinary"), false, "one batch cannot make three attempts");
});

test("assessment distinguishes post-response interruption from physical failure and accepted verdicts", () => {
  const row = v4Score("hotpotqa", "single");
  const c = row.rerank.calls[0];
  row.degraded = true;
  c.stop = "deadline";
  c.assessment = workV4({ calls: 1, interrupted: true });
  assert.equal(validRerankScore(row, "decision_hop"), true);
  const work = rerankCellEvidence([row]).rerank_summary.work.assessment;
  assert.equal(work.interrupted_tasks, 1);
  assert.equal(work.requests, 1);
  assert.equal(work.failed, 0);
  assert.equal(work.timeouts, 0, "a logical deadline is not an HTTP timeout");

  c.stop = "sufficient";
  assert.equal(validRerankScore(row, "decision_hop"), false, "a valid body discarded at the deadline is not a verdict");

  c.stop = "deadline";
  c.assessment = { ...workV4({ calls: 2, succeeded: 1 }), validated_tasks: 0 };
  row.timing.calls[0].provider_attempts = 3;
  assert.equal(validRerankScore(row, "decision_hop"), true, "a failed retry can precede a discarded valid body");
  c.assessment = workV4({ calls: 2, interrupted: true });
  assert.equal(validRerankScore(row, "decision_hop"), false, "one assessment task cannot produce two physically validated bodies");
});

test("assessment terminal stop and abandoned target work stay distinct", () => {
  const missing = v4Score("hotpotqa", "single");
  missing.rerank.calls[0].assessment = workV4({ calls: 1, succeeded: 0 });
  assert.equal(validRerankScore(missing, "decision_hop"), false, "sufficient needs a validated assessment");
  missing.rerank.calls[0].stop = "assessment_unavailable";
  missing.degraded = missing.rerank.optional_fallback_only = true;
  assert.equal(validRerankScore(missing, "decision_hop"), true);
  const row = v4Score("hotpotqa", "single");
  const c = row.rerank.calls[0];
  row.degraded = true;
  c.stop = "deadline";
  c.attempted_lookups = 1;
  c.abandoned_reranking = workV4({ calls: 1 });
  row.timing.calls[0].provider_attempts = 3;
  assert.equal(validRerankScore(row, "decision_hop"), true);
  const stats = rerankCellEvidence([row]).rerank_summary;
  assert.equal(stats.initial.measured, 1);
  assert.equal(stats.followups.hop_1.attempted, 1);
  assert.equal(stats.followups.hop_1.measured, 0);
  assert.equal(stats.work.reranking.requests, 1, "retained lookup work cannot absorb the abandoned target");
  assert.equal(stats.work.abandoned_reranking.requests, 1);
  c.stop = "sufficient";
  c.attempted_lookups = 0;
  assert.equal(validRerankScore(row, "decision_hop"), false, "no abandoned work without an attempted target");
});

test("per-lookup work and complete ordinary projection cannot disagree with certified results", () => {
  const row = v4Score("hotpotqa", "multi_turn");
  const l = row.rerank.calls[0].lookups[0];
  l.reranking = { ...l.reranking, input_tokens: l.reranking.input_tokens + 1 };
  assert.equal(validRerankScore(row, "ordinary"), false, "call must reconcile the exact work from each lookup");
  l.reranking = { ...row.rerank.calls[0].reranking };
  row.recall_at_1 = 0;
  row.trial_outcome.hit_at_1 = false;
  assert.equal(validRerankScore(row, "ordinary"), false, "primary recall cannot disagree with observed returned ranks");
  row.recall_at_1 = 0.5;
  row.trial_outcome.hit_at_1 = true;
  row.initial_supporting_text_coverage = 0.5;
  assert.equal(validRerankScore(row, "ordinary"), false, "returned text receipt is bound to lookup zero");
  row.initial_supporting_text_coverage = 1;
  row.rerank.final_union = "lower_bound";
  assert.equal(validRerankScore(row, "ordinary"), false, "a full ordinary call must prove its complete union");
});

test("rerank preserves certified in-call prefix costs without treating the incomplete assessment as measured", () => {
  const base = v4Score("hotpotqa", "single");
  const { timing, ...unavailable } = withoutProof(base);
  const source = base.rerank.calls[0];
  const prefix = { ...source, stop: "prefix_only", rounds: 0, attempted_lookups: 0,
    assessment: workV4(), timing: timing.calls[0] };
  const row = { ...unavailable, rerank_unavailable: "physical_capture_unavailable",
    rerank_partial: { version: 1, scope: "certified_lower_bound", calls: [prefix] } };
  assert.equal(validRerankScore(row, "decision_hop"), true);
  const d = rerankCellEvidence([row]);
  assert.equal(d.rerank_summary.proof_rows, 0);
  assert.equal(d.rerank_summary.initial.before, null);
  assert.equal(d.rerank_summary.work.reranking, null);
  assert.equal(d.rerank_summary.certified_lower_bound.initial_lookups, 1);
  assert.equal(d.rerank_summary.certified_lower_bound.work.reranking.requests, 1);
  assert.equal(d.rerank_summary.certified_lower_bound.work.assessment.requests, 0);
  assert.equal(d.successful_timings, undefined);
  const pretendTarget = structuredClone(row);
  pretendTarget.rerank_partial.calls[0].target_decision_fallback = true;
  assert.equal(validRerankScore(pretendTarget, "decision_hop"), false, "a certified prefix cannot claim a completed terminal target");
  const bad = structuredClone(row);
  bad.rerank_partial.calls[0].timing.provider_attempts = 0;
  assert.equal(validRerankScore(bad, "decision_hop"), false, "preserved work must fit its authenticated per-call timing anchor");
  delete bad.rerank_unavailable;
  assert.equal(validRerankScore(bad, "decision_hop"), false);
  assert.equal(validRerankScore({ ...base, rerank_partial: row.rerank_partial }, "decision_hop"), false);
});

test("stage-attributed source differences honor equal-cutoff moves and deliberate grouping-off proof", () => {
  const row = v4Score("hotpotqa", "multi_turn");
  const l = row.rerank.calls[0].lookups[0];
  const membership = { version: 1, ordinal_sha256: h("a"), gold_count: 4, candidate_union: [15], returned_top10: [4] };
  Object.assign(l, { channels: [15], hydrated: [15], grouping: "disabled", before_grouping: [3],
    after_grouping: [3], after_refinement: [4], shortlist: [4], preselection: [12],
    before: { recall: [0.25, 0.25, 0.25], text_coverage: 0.25, membership },
    after: { recall: [0.25, 0.25, 0.25], text_coverage: 0.25, membership } });
  Object.assign(row, { membership, recall_at_1: 0.25, recall_at_5: 0.25, recall_at_10: 0.25,
    initial_supporting_text_coverage: 0.25, all_support_at_5: false, all_support_retrieved: false });
  assert.equal(validRerankScore(row, "ordinary"), true);
  const stage = rerankCellEvidence([row]).rerank_summary.initial;
  assert.equal(stage.grouping, "disabled");
  assert.deepEqual(stage.losses, { outside_channels: 0, hydration_loss: 0, grouping_loss: 0, refinement_gained: 1,
    refinement_displaced: 0, preselection_loss: 2, below_shortlist: 1, other_below_shortlist: 1,
    before_not_retained: 0, after_not_retained: 0, recovered: 0, displaced: 0 });
  l.after_grouping = [7];
  assert.equal(validRerankScore(row, "ordinary"), false, "disabled grouping cannot change ordinal scope");
  l.before_grouping = [7];
  l.after_grouping = [7];
  l.preselection = [14];
  assert.equal(validRerankScore(row, "ordinary"), true);
  const independent = rerankCellEvidence([row]).rerank_summary.initial.losses;
  assert.equal(independent.preselection_loss, 1);
  assert.equal(independent.refinement_displaced, 1);
  assert.equal(independent.below_shortlist, 2);
  assert.equal(independent.other_below_shortlist, 1);
  l.after_refinement = [12];
  assert.equal(validRerankScore(row, "ordinary"), false, "locked post-refinement cutoff must match the proved shortlist");
});

test("initial optional provider fallback retains the verified original order, not a bad projection", () => {
  const row = v4Score("hotpotqa", "single");
  const c = row.rerank.calls[0], l = c.lookups[0], timing = row.timing.calls[0];
  c.stop = "initial_degraded";
  c.rounds = 0;
  c.assessment = workV4();
  c.reranking = { ...workV4({ rejected: 1 }), batches: 0 };
  l.reranking = { ...c.reranking };
  l.scored = 0;
  l.degraded = 1;
  l.reasons = { optional_provider_failure: 1 };
  l.after = l.before;
  Object.assign(row, { degraded: true, recall_at_1: 0, recall_at_5: 0.5, recall_at_10: 0.5,
    all_support_at_5: false, all_support_retrieved: false, initial_supporting_text_coverage: 0.5, membership: l.after.membership });
  row.trial_outcome.hit_at_1 = false;
  row.rerank.optional_fallback_only = true;
  Object.assign(timing, { provider_only_us: 0, application_us: 9150, provider_attempts: 0,
    rerank_http_us: 0, assessment_http_us: 0 });
  assert.equal(validRerankScore(row, "decision_hop"), true);
  const d = rerankCellEvidence([row]);
  assert.equal(d.rerank_summary.initial.measured, 1);
  assert.deepEqual(d.rerank_summary.initial.before, d.rerank_summary.initial.after);
  assert.equal(d.successful_timings.returned_recall.p95_ms, 20);
  const invalid = { ...row, rerank: { ...row.rerank, optional_fallback_only: false } };
  assert.equal(validRerankScore(invalid, "decision_hop"), false);
  const bad = { ...withoutProof(row), degraded: false, rerank_unavailable: "projection_unavailable" };
  assert.equal(validRerankScore(bad, "decision_hop"), true);
  assert.equal(rerankCellEvidence([bad]).successful_timings.returned_recall, undefined);
});

test("a validated rerank response interrupted before acceptance preserves observed fallback and physical usage", () => {
  const row = v4Score("hotpotqa", "multi_turn");
  const c = row.rerank.calls[0], l = c.lookups[0];
  c.reranking = workV4({ calls: 1, interrupted: true });
  l.reranking = { ...c.reranking };
  l.scored = 0;
  l.degraded = 1;
  l.reasons = { optional_provider_failure: 1 };
  l.after = l.before;
  Object.assign(row, { degraded: true, recall_at_1: 0, recall_at_5: 0.5, recall_at_10: 0.5,
    all_support_at_5: false, all_support_retrieved: false, initial_supporting_text_coverage: 0.5, membership: l.after.membership });
  row.trial_outcome.hit_at_1 = false;
  row.rerank.optional_fallback_only = true;
  assert.equal(validRerankScore(row, "ordinary"), true);
  const work = rerankCellEvidence([row]).rerank_summary.work.reranking;
  assert.equal(work.requests, 1);
  assert.equal(work.validated_tasks, 0);
  assert.equal(work.interrupted_tasks, 1);
  assert.equal(work.failed, 0);
  assert.equal(work.input_tokens, 32);

  for (const invalid of [
    { ...workV4({ calls: 1 }), validated_tasks: 0 },
    { ...workV4({ calls: 1 }), interrupted_tasks: 1 },
    workV4({ calls: 1, rejected: 1, interrupted: true }),
    { ...workV4({ rejected: 1 }), batches: 0, interrupted_tasks: 1 },
  ]) {
    c.reranking = invalid;
    l.reranking = { ...invalid };
    assert.equal(validRerankScore(row, "ordinary"), false);
  }
  c.reranking = workV4({ calls: 1, interrupted: true });
  l.reranking = { ...c.reranking };
  delete l.reranking.interrupted_tasks;
  assert.equal(validRerankScore(row, "ordinary"), false, "work proof cannot omit the required interruption count");
});

const sumDecisionFixtures = (left, right) =>
  Object.fromEntries(Object.keys(left).map(k => [k, left[k] + right[k]]));

test("only a completed healthy target with proved fallback can make a search-degraded stop optional", () => {
  const row = v4Score("hotpotqa", "single");
  const c = row.rerank.calls[0], original = c.lookups[0];
  const target = { ...original, lookup: 1, scored: 0, degraded: 1, after: original.before,
    reasons: { optional_provider_failure: 1 }, reranking: workV4({ calls: 1, succeeded: 0 }) };
  c.lookups.push(target);
  c.reranking = sumDecisionFixtures(original.reranking, target.reranking);
  Object.assign(c, { stop: "search_degraded", attempted_lookups: 1, target_decision_fallback: true });
  row.degraded = row.rerank.optional_fallback_only = true;
  row.timing.calls[0].provider_attempts = 3;
  assert.equal(validRerankScore(row, "decision_hop"), true);
  assert.equal(rerankCellEvidence([row]).successful_timings.returned_recall.p95_ms, 20);

  const noMarker = structuredClone(row);
  noMarker.rerank.calls[0].target_decision_fallback = false;
  assert.equal(validRerankScore(noMarker, "decision_hop"), false, "a stop name at a completed target is not enough");
  noMarker.rerank.optional_fallback_only = false;
  assert.equal(validRerankScore(noMarker, "decision_hop"), true);
  assert.equal(rerankCellEvidence([noMarker]).successful_timings.returned_recall, undefined);
  noMarker.degraded = false;
  assert.equal(validRerankScore(noMarker, "decision_hop"), false, "the returned degradation must be present");

  const missing = structuredClone(row);
  delete missing.rerank.calls[0].target_decision_fallback;
  assert.equal(validRerankScore(missing, "decision_hop"), false);

  const unfinished = structuredClone(row), pending = unfinished.rerank.calls[0];
  pending.lookups.pop();
  pending.reranking = { ...pending.lookups[0].reranking };
  assert.equal(validRerankScore(unfinished, "decision_hop"), false, "an attempted target is not a completed fallback");

  Object.assign(target, { degraded: 0, skipped: 1, reasons: { projection_unhealthy: 1 }, reranking: workV4() });
  c.reranking = { ...original.reranking };
  assert.equal(validRerankScore(row, "decision_hop"), false, "a genuine projection failure is not an optional reranker failure");
  c.target_decision_fallback = row.rerank.optional_fallback_only = false;
  assert.equal(validRerankScore(row, "decision_hop"), true);
  assert.equal(rerankCellEvidence([row]).successful_timings.returned_recall, undefined);
});

test("verified hop union cannot include channel-only sources but can include independently hydrated targeted sources", () => {
  const row = v4Score("hotpotqa", "single");
  const c = row.rerank.calls[0], original = c.lookups[0];
  Object.assign(row, { recall_at_5: 0.5, recall_at_10: 0.5, all_support_at_5: false, all_support_retrieved: false,
    initial_supporting_text_coverage: 0.5, membership: { ...row.membership, returned_top10: [1] } });
  original.after = { recall: [0.5, 0.5, 0.5], text_coverage: 0.5,
    membership: { ...original.after.membership, returned_top10: [1] } };
  Object.assign(original, { hydrated: [1], before_grouping: [1], after_grouping: [1], shortlist: [1], after_refinement: [1], preselection: [1] });
  assert.equal(validRerankScore(row, "decision_hop"), false);
  row.membership.candidate_union = [1];
  assert.equal(validRerankScore(row, "decision_hop"), true);

  const returned = { recall: [0.5, 0.5, 0.5], text_coverage: 0.5,
    membership: { ...original.before.membership, candidate_union: [2], returned_top10: [2] } };
  const target = { ...original, lookup: 1, channels: [2], hydrated: [2], before_grouping: [2], after_grouping: [2],
    shortlist: [2], after_refinement: [2], preselection: [2], before: returned, after: returned };
  c.lookups.push(target);
  Object.assign(c, { stop: "no_progress", attempted_lookups: 1, reranking: sumDecisionFixtures(original.reranking, target.reranking) });
  row.timing.calls[0].provider_attempts = 3;
  row.membership.candidate_union = [3];
  assert.equal(validRerankScore(row, "decision_hop"), true);
});

test("returned hop R@1 and R@5 must represent feasible distinct gold-source counts", () => {
  const row = v4Score("hotpotqa", "single"), l = row.rerank.calls[0].lookups[0];
  const membership = { ...row.membership, gold_count: 8, candidate_union: [255], returned_top10: [255] };
  const order = { ...l.after, recall: [1/8, 5/8, 1], membership };
  Object.assign(l, { channels: [255], hydrated: [255], before_grouping: [255], after_grouping: [255],
    after_refinement: [255], preselection: [255], shortlist: [255], before: order, after: order });
  Object.assign(row, { recall_at_1: 1/8, recall_at_5: 5/8, all_support_at_5: false, membership });
  assert.equal(validRerankScore(row, "decision_hop"), true);
  assert.equal(validRerankScore({ ...row, recall_at_1: 0.15 }, "decision_hop"), false, "fractional source count");
  assert.equal(validRerankScore({ ...row, recall_at_1: 2/8 }, "decision_hop"), false, "more than one source in one Evidence slot");
  assert.equal(validRerankScore({ ...row, recall_at_5: 6/8 }, "decision_hop"), false, "more than five sources in five slots");
});

test("each added cutoff slot can credit at most one new gold source in lookup and returned projections", () => {
  const row = v4Score("hotpotqa", "single"), l = row.rerank.calls[0].lookups[0];
  const membership = { ...row.membership, gold_count: 10, candidate_union: [1023], returned_top10: [1023] };
  const order = { ...l.after, recall: [0.1, 0.5, 1], membership };
  Object.assign(l, { channels: [1023], hydrated: [1023], before_grouping: [1023], after_grouping: [1023],
    after_refinement: [1023], preselection: [1023], shortlist: [1023], before: order, after: order });
  Object.assign(row, { recall_at_1: 0.1, recall_at_5: 0.5, all_support_at_5: false, membership });
  assert.equal(validRerankScore(row, "decision_hop"), true, "exactly four then five added sources are possible");
  for (const recall of [[0, 0.5, 1], [0.1, 0.4, 1]]) {
    l.before = { ...order, recall };
    assert.equal(validRerankScore(row, "decision_hop"), false, "lookup cannot add more sources than slots");
    l.before = order;
    const returned = { ...row, recall_at_1: recall[0], recall_at_5: recall[1],
      trial_outcome: { ...row.trial_outcome, hit_at_1: recall[0] > 0 } };
    assert.equal(validRerankScore(returned, "decision_hop"), false, "returned projection has the same slot bound");
  }
});

test("completed rerank rows require both exact versioned first-reader digests", () => {
  const row = v4Score("hotpotqa", "single");
  assert.equal(validRerankScore(row, "decision_hop"), true);
  for (const absent of [["first_reader_version", "first_reader_sha256"], ["reader_input_version", "reader_input_sha256"],
    ["first_reader_sha256"], ["reader_input_version"]]) {
    const bad = { ...row };
    for (const field of absent) delete bad[field];
    assert.equal(validRerankScore(bad, "decision_hop"), false);
  }
  const { reader_input_version, reader_input_sha256, ...interrupted } = row;
  Object.assign(interrupted, { completed: false, exact_match: 0, f1: 0,
    trial_outcome: { ...row.trial_outcome, failure: "reader_error" } });
  assert.equal(validRerankScore(interrupted, "decision_hop"), true, "a failed reader may never have produced its actual input receipt");
  assert.equal(validRerankScore({ ...interrupted, reader_input_sha256 }, "decision_hop"), false, "a partial digest/version pair grants no proof");
});
