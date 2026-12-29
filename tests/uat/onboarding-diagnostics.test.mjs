import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import test from "node:test";
import { assertNoCredentials, assertPublicOnboarding, decodeOnboardingDiagnosticBody, diagnoseOnboardingWindow, maximumOnboardingBodyBytes } from "./onboarding-diagnostics.mjs";
import { reconstructDiagnosticBody } from "./topic_assessment_diagnostics.mjs";

function parts(raw) {
  const sha = createHash("sha256").update(raw).digest("hex");
  const chunks = raw.match(/.{1,2}/gs);
  return chunks.map((body, index) => ({ level: "DEBUG", transport_capture_state: "captured", payload_chunk: {
    index, count: chunks.length, sha256: sha, body, state: "captured", original_bytes: Buffer.byteLength(raw),
  } }));
}

test("onboarding requires complete, ordered protected diagnostic bytes before decoding", () => {
  const entries = parts('{"secret":"benign admitted label"}');
  assert.equal(reconstructDiagnosticBody(entries).secret, "benign admitted label");
  assert.equal(decodeOnboardingDiagnosticBody(entries, []).secret, "benign admitted label");
  assert.throws(() => decodeOnboardingDiagnosticBody(entries.slice(0, -1), []), /incomplete/);
  const interrupted = structuredClone(entries);
  interrupted[1].transport_capture_state = "interrupted";
  assert.throws(() => decodeOnboardingDiagnosticBody(interrupted, []), /interrupted/);
  assert.throws(() => reconstructDiagnosticBody(entries.slice(0, -1)), /incomplete/);
  const duplicate = structuredClone(entries);
  duplicate[2] = duplicate[1];
  assert.throws(() => reconstructDiagnosticBody(duplicate), /duplicated or reordered/);
  const unknown = structuredClone(entries);
  unknown[1].payload_chunk.state = "unavailable";
  assert.throws(() => reconstructDiagnosticBody(unknown), /unavailable/);
  const oversized = structuredClone(entries);
  oversized[1].payload_chunk.body = "x".repeat(2049);
  assert.throws(() => reconstructDiagnosticBody(oversized));
  const malformed = parts('not-json');
  assert.throws(() => reconstructDiagnosticBody(malformed), SyntaxError);
  malformed[1].payload_chunk.body = "ej";
  assert.throws(() => reconstructDiagnosticBody(malformed), /hash mismatch/);
});

test("onboarding rejects joined bytes over 16 MiB even when parsing would discard them", () => {
  const spaces = " ".repeat(2048);
  const fragments = ["{}", ...Array(maximumOnboardingBodyBytes / spaces.length).fill(spaces)];
  const hash = createHash("sha256");
  for (const fragment of fragments) hash.update(fragment);
  const digest = hash.digest("hex");
  const records = fragments.map((body, index) => ({
    level: "DEBUG", transport_capture_state: "captured",
    payload_chunk: { index, count: fragments.length, body, state: "captured", sha256: digest, original_bytes: 2 },
  }));
  // This is valid JSON with whitespace, not a syntax error. An underreported
  // manifest cannot make the actual oversized joined text pass.
  assert.throws(() => decodeOnboardingDiagnosticBody(records, []), /joined diagnostic body exceeds the byte budget/);
  records.forEach((record) => { record.payload_chunk.original_bytes = maximumOnboardingBodyBytes + 2; });
  assert.throws(() => decodeOnboardingDiagnosticBody(records, []), /original diagnostic body length.*byte budget/);
});

test("onboarding scans private reconstructed chunks and the decoded envelope", () => {
  const canary = "fixture-only-joined-canary";
  const fragments = parts(JSON.stringify({ secret: canary }));
  const outer = fragments.map((record) => JSON.stringify(record)).join("\n");
  assert.doesNotThrow(() => assertNoCredentials(outer, [canary]));
  assert.throws(() => decodeOnboardingDiagnosticBody(fragments, [canary]), /protected credential/);

  const escaped = parts('{"secret":"fixture-only-joined-\\u0063anary"}');
  assert.throws(() => decodeOnboardingDiagnosticBody(escaped, [canary]), /protected credential/);
  assert.throws(() => decodeOnboardingDiagnosticBody(parts('not-json'), []), /not a valid JSON envelope/);
});

test("onboarding scans protected encodings and separates private logs from public evidence", () => {
  const canary = "fixture-only!+/?token";
  for (const value of [canary, encodeURIComponent(canary), Buffer.from(canary).toString("base64"), Buffer.from(canary).toString("base64url")]) {
    assert.throws(() => assertNoCredentials(value,[canary]), /protected credential/);
  }
  assert.doesNotThrow(() => assertPublicOnboarding('{"secret":"benign admitted label"}',[canary]));
  assert.throws(() => assertPublicOnboarding('{"payload_chunk":{"index":0}}',[canary]), /private exchange/);
});

test("onboarding logs must match the actual probe identities and the token-session actor class", () => {
  const responses = [1, 2].map((n) => ({
    runID: `11050000-0000-4000-8000-00000000000${n}`,
    correlationID: `11050000-0000-4000-8000-00000000001${n}`,
  }));
  const [first, retest] = responses.map(({ runID, correlationID }) => ({
    msg: "onboarding.probe.started", level: "INFO", model: "fixture", policy: "fixture",
    run_id: runID, operation_id: runID, correlation_id: correlationID, actor_class: "token_session",
  }));
  const log = (change = {}) => [first, { ...first, msg: "ai_exchange_payload", ...change }, retest]
    .map((record) => JSON.stringify(record)).join("\n");
  // A correctly bound but deliberately incomplete window reaches the existing terminal receipt gate.
  assert.throws(() => diagnoseOnboardingWindow(log(), [], responses), /probe terminal receipt is incomplete/);
  for (const change of [
    { actor_class: undefined }, { actor_class: "sso" },
    { correlation_id: undefined }, { correlation_id: responses[1].correlationID },
  ]) {
    assert.throws(() => diagnoseOnboardingWindow(log(change), [], responses), /authenticated token-session response/);
  }
  assert.throws(() => diagnoseOnboardingWindow(log(), []), /browser probe response identities are required/);
  assert.throws(() => diagnoseOnboardingWindow(log(), [], [...responses].reverse()), /authenticated token-session response/);
  assert.throws(() => diagnoseOnboardingWindow(log(), [], [responses[0], { ...responses[1], correlationID: responses[0].correlationID }]),
    /reused the initial request correlation/);
});

test("onboarding ties ordered attempts and real retest contracts to the protected exchanges", () => {
  const partition = "dense_mem_semantic_partition_response";
  const assessment = "dense_mem_evidence_assessment_response";
  const sample = "Dense-Mem diagnostic sample. The sample notebook is green.";
  const missingSecurity = "evidence_security_results: must contain exactly one result per evidence item";
  const missingItems = "partition review items must be an array";
  const partitionIssue = (fault) => ({ field: "partition", code: "invalid", message: fault === "missing-items" ? missingItems : missingSecurity });
  const bindings = [1, 2].map((n) => ({
    runID: `11050000-0000-4000-8000-00000000000${n}`,
    correlationID: `11050000-0000-4000-8000-00000000001${n}`,
  }));
  const [failed, retest] = bindings.map(({ runID, correlationID }) => ({
    run_id: runID, operation_id: runID, correlation_id: correlationID, actor_class: "token_session",
  }));
  const slot = (assessmentID, attempt = 1) => ({
    assessment_id: assessmentID, exchange_id: assessmentID + "-" + attempt, attempt,
  });
  const retries = [1, 2, 3].map((attempt) => slot("initial-partition", attempt));
  const partitionSlot = slot("retest-partition"), assessmentSlot = slot("retest-assessment"), embeddingSlot = slot("retest-embedding");
  const start = (scope) => ({ ...scope, structured_timeout_ms: 2000, embedding_timeout_ms: 3000, msg: "onboarding.probe.started", level: "INFO", model: "fixture", policy: "fixture" });
  const transport = (scope, row, request, response) => Object.entries({ request, response }).flatMap(([direction, body]) =>
    parts(JSON.stringify(body)).map((part) => ({ ...scope, ...row, ...part, msg: "ai_exchange_payload", direction, status_code: 200 })));
  const chat = (scope, row, schema, passed, fault) => {
    const partitionTurn = schema === partition;
    const id = partitionTurn ? "item:0" : "synthetic-sample";
    const input = partitionTurn ? {
      request_id: row.assessment_id, policy_version: "remember.semantic-partition.v1",
      review_security: !(passed && fault === "review-off"),
      items: [{
        item_id: id, start_ref: "p0123456789ab_0", end_ref: `p0123456789ab_${sample.length.toString(36)}`,
        boundary_text: sample.replace("The sample", "⟦p0123456789ab_t⟧The sample"),
      }],
    } : {
      request_id: row.assessment_id, candidate_context_tokens: 0, candidate_context_truncated: false,
      evidence: [{ evidence_id: id, content: fault === "changed-assessment-item" ? sample + " Extra content." : sample }],
    };
    const required = partitionTurn ? ["request_id", "items", "evidence_security_results"] :
      ["request_id", "evidence_security_results", "evidence_equivalence_results", "evidence_conflict_results"];
    const reply = {
      request_id: row.assessment_id,
      evidence_security_results: passed ? [{ evidence_id: id, decision: "pass", signals: [] }] : [],
      ...(partitionTurn ? (!passed && fault === "missing-items" ? {} : { items: [{ item_id: id, cut_refs: [] }] }) :
        { evidence_equivalence_results: [], evidence_conflict_results: [] }),
    };
    const feedback = Array.from({ length: row.attempt - 1 }, (_, i) => {
      const { field, message } = partitionIssue(fault === "wrong-feedback" && i === 1 ? "missing-items" : fault);
      return { role: "user", content: JSON.stringify({
        validation_errors: [{ field, message }], instruction: "Return one complete replacement for the unchanged request.",
      }) };
    });
    return transport(scope, row, {
      response_format: { json_schema: { name: schema, schema: {
        required: !partitionTurn && fault === "assessment-review-not-required" ? required.filter((field) => field !== "evidence_security_results") : required,
      } } },
      messages: [
        { role: "user", content: !passed && fault === "plain-text" ? sample : JSON.stringify(input) },
        ...feedback.flatMap((message) => [{ role: "assistant", content: JSON.stringify(reply) }, message]),
      ],
    }, {
      choices: [{ finish_reason: "stop", message: { content: JSON.stringify(reply) } }],
      secret: "admitted diagnostic label",
    });
  };
  const ledger = (scope, rows, schema, passed) => ({
    ...scope, ...rows.at(-1), schema, msg: passed ? "structured_ai.completed" : "structured_ai.failed",
    attempt_count: rows.length,
    attempts: rows.map(({ attempt, exchange_id }) => ({
      attempt, exchange_id, outcome: passed ? "validated" : "invalid_response",
      ...(passed ? {} : { validation_stage: "partition_response", issue_count: 1 }),
    })),
  });
  const fixture = (retestAssessmentSchema = assessment, fault) => [
    start(failed),
    ...retries.flatMap((row) => [
      ...chat(failed, row, partition, false, fault),
      {
        ...failed, ...row, schema: partition, msg: row.attempt === 3 ? "structured_ai.validation.exhausted" : "structured_ai.repair.requested",
        validation_stage: "partition_response", issue_count: 1, issues: [partitionIssue(fault)],
      },
    ]),
    ledger(failed, retries, partition, false),
    { ...failed, msg: "onboarding.probe.failed", elapsed_ms: 55, level: "ERROR", reason: "invalid_after_repair", attempts: 3 },
    start(retest),
    ...chat(retest, partitionSlot, partition, true, fault),
    ledger(retest, [partitionSlot], partition, true),
    ...chat(retest, assessmentSlot, retestAssessmentSchema, true, fault),
    ledger(retest, [assessmentSlot], retestAssessmentSchema, true),
    { ...retest, ...embeddingSlot, msg: "onboarding.probe.embedding", configured_dimensions: 2 },
    ...transport(retest, embeddingSlot, { input: [sample] }, { data: [{ embedding: [1, 0] }] }),
    { ...retest, ...embeddingSlot, msg: "onboarding.probe.embedding_validated", observed_dimensions: 2 },
    { ...retest, msg: "onboarding.probe.completed", elapsed_ms: 0, level: "INFO", last_completed_step: "embedding" },
  ];
  const verify = (records) => diagnoseOnboardingWindow(records.map((record) => JSON.stringify(record)).join("\n"), [], bindings);
  assert.deepEqual(verify(fixture()), {
    failed: "missing_security_results_after_three_complete_responses",
    repaired: "complete_security_and_assessment_with_valid_vector",
  });
  for (const [event, invalid] of [
    ["onboarding.probe.started", { structured_timeout_ms: 0 }],
    ["onboarding.probe.started", { embedding_timeout_ms: undefined }],
    ["onboarding.probe.failed", { elapsed_ms: -1 }],
    ["onboarding.probe.completed", { elapsed_ms: undefined }],
  ]) {
    assert.throws(() => verify(fixture().map((row) => row.msg === event ? { ...row, ...invalid } : row)), /invalid onboarding probe timing/);
  }
  assert.throws(() => verify(fixture(assessment, "missing-items")), /partition validator did not report the missing security result/);
  assert.throws(() => verify(fixture(assessment, "missing-items").map((record) => record.issues
    ? { ...record, issues: [partitionIssue()] } : record)), /protected log does not show the exact incompatible result/);
  assert.throws(() => verify(fixture().map((record) => record.msg === "structured_ai.validation.exhausted"
    ? { ...record, issues: [partitionIssue("missing-items")] } : record)), /partition validator did not report the missing security result/);
  assert.throws(() => verify(fixture(assessment, "wrong-feedback")), /repair feedback did not carry the earlier partition validator issue/);
  assert.throws(() => verify(fixture(assessment, "plain-text")), /protected probe user content was not structured JSON/);
  for (const fault of ["review-off", "changed-assessment-item", "assessment-review-not-required"]) {
    assert.throws(() => verify(fixture(assessment, fault)), /protected probe request did not contain the exact synthetic review item/);
  }
  const firstTransport = (record) => record.msg === "ai_exchange_payload" && record.run_id === failed.run_id;
  const wrongOrder = (record) => firstTransport(record) && record.attempt < 3 ? { ...record, attempt: 3 - record.attempt } : record;
  const duplicateAttempt = (record) => firstTransport(record) && record.attempt === 2 ? { ...record, attempt: 1 } : record;
  for (const mutate of [wrongOrder, duplicateAttempt]) {
    assert.throws(() => verify(fixture().map(mutate)), /generation receipt does not match/);
  }
  const interleaved = fixture();
  const firstResponse = interleaved.findIndex((record) => firstTransport(record) && record.direction === "response" && record.attempt === 1);
  const [delayedChunk] = interleaved.splice(firstResponse, 1);
  const secondRequest = interleaved.findIndex((record) => firstTransport(record) && record.direction === "request" && record.attempt === 2);
  interleaved.splice(secondRequest + 1, 0, delayedChunk);
  assert.throws(() => verify(interleaved), /protected exchange chunks were interleaved/);
  assert.throws(() => verify(fixture().map((record) => firstTransport(record) && record.direction === "response" && record.attempt === 2
    ? { ...record, assessment_id: "another-assessment" } : record)), /exchange changed assessment or attempt/);
  assert.throws(() => verify(fixture().map((record) => record.msg === "structured_ai.repair.requested" && record.attempt === 2
    ? { ...record, exchange_id: retries[0].exchange_id } : record)), /repairs and validation exhaustion did not match/);
  assert.throws(() => verify(fixture(partition)), /generation receipt does not match/);
  assert.throws(() => verify(fixture().map((record) => record.msg === "onboarding.probe.embedding_validated"
    ? { ...record, exchange_id: assessmentSlot.exchange_id } : record)), /embedding receipts do not match/);
});
