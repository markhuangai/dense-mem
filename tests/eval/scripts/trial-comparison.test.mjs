import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { readTrialReceipt, renderTrialComparison } from "./trial-comparison.mjs";

const h = (c = "a") => c.repeat(64);
const sha = bytes => createHash("sha256").update(bytes).digest("hex");
const scan = lines => lines.split("\n").filter(line => line.startsWith("| hotpotqa/single | "));
const names = ["hotpotqa", "2wikimultihopqa", "musique", "nq_rear", "popqa"];

function receipt(run, { model = "synthetic", value = 0.75, split = true, artifactDir, mask = 1 } = {}) {
  const source = (run === "1" ? "a" : "b").repeat(40);
  const image = `ghcr.io/markhuangai/dense-mem-preview@sha256:${h(run === "1" ? "a" : "b")}`;
  const rows = names.map(dataset => {
    const matrix = [], cells = [], source_metrics = {};
    for (const policy of ["single", "multi_turn"]) {
      const identity = { version: split ? 2 : 1, workflow_run_id: run, source_revision: source, image, dataset,
        registry_sha256: h(), canonical_sha256: h("b"), mapping_sha256: h("c"),
        seed_image: `ghcr.io/markhuangai/dense-mem-eval-seeds@sha256:${h("d")}`,
        scoring_policy: "public-rag-em-f1-canonical-sources-v2", prompt_sha256: h("e"),
        model, embedding_model: "text-embedding-3-small", embedding_dimensions: 1536,
        context_window_tokens: 16384, answer_workers: 6, history_policy: "default",
        text_followup_policy: "default", retrieval_strategy: "ordinary", seed_version: "20261216T230000000Z-v2.9.6",
        recall_trial: split ? "split" : undefined, reader_policy: split ? policy : undefined,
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
        successful_timings: { version: "split-timing-v1",
          time_to_answer: { p50_ms: run === "1" ? 100 : 120, p95_ms: 150, p99_ms: 175 } } };
      if (artifactDir) {
        const artifact = path.join(artifactDir, `evaluation-${dataset}-off-${policy}`, "scores.json");
        mkdirSync(path.dirname(artifact), { recursive: true });
        const scores = Array.from({ length: 1000 }, (_, i) => ({ policy, question_id: `${dataset}:${i}`, completed: true,
          exact_match: i === 0 && run === "2" ? 1 : 0, initial_sha256: h(i === 0 && run === "2" ? "d" : "a"),
          membership: i === 0 ? { version: 1, ordinal_sha256: h("a"), gold_count: 2, candidate_union: [mask], returned_top10: [mask] } : undefined }));
        const payload = JSON.stringify({ identity, expected_answers: 1000, completed_answers: 1000, scores });
        writeFileSync(artifact, payload);
        cell.scores_sha256 = sha(payload);
      }
      cells.push(cell);
      source_metrics[policy] = { valid_quote_rate: 0.9, reader_retries: 2, reader_timeouts: 1, timing_us: { sql_only: 2000, overlap: 5000 } };
    }
    source_metrics.paired_em = { wins: 0, losses: 0, ties: 0, unpaired: 1000, mismatched: 998, unavailable: 2 };
    return { dataset, identity: cells[0].identity, expected: 2000, completed: 2000, complete: true, owned_cleanup: true, matrix, cells, source_metrics };
  });
  const report = { workflow_run_id: run, run_attempt: 1, source_revision: source, image,
    created_at: "2026-12-16T20:08:10Z", recall_trial: split ? "split" : undefined, split_version: split ? 1 : undefined,
    expected_answers: 10000, completed_answers: 10000, complete: true, split_complete: split,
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
