import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { reconstructDiagnosticText, structuredLogRecords } from "./topic_assessment_diagnostics.mjs";

export const maximumOnboardingBodyBytes = 16 * 1024 * 1024;
const synthetic = "Dense-Mem diagnostic sample. The sample notebook is green.";

export function captureOnboardingWindow(since) {
  const project = process.env.DENSE_MEM_E2E_COMPOSE_PROJECT;
  const file = process.env.DENSE_MEM_E2E_COMPOSE_FILE;
  assert(project && file, "private Compose identity is missing");
  const result = spawnSync("docker", ["compose", "-p", project, "-f", file, "logs",
    "--no-color", "--no-log-prefix", "--since", since, "server"], {
    encoding: "utf8", maxBuffer: 192 * 1024 * 1024, timeout: 20_000,
  });
  assert.equal(result.status, 0, "complete private onboarding log window is unavailable");
  return result.stdout + "\n" + result.stderr;
}

export function assertNoCredentials(value, known) {
  for (const secret of known) {
    if (typeof secret !== "string" || secret.length < 8) continue;
    const bytes = Buffer.from(secret);
    const variants = [secret, encodeURIComponent(secret), JSON.stringify(secret).slice(1,-1),
      bytes.toString("base64"), bytes.toString("base64url")];
    assert(variants.every((variant) => !value.includes(variant)), "protected credential found in onboarding evidence");
  }
}

export function assertPublicOnboarding(value, known) {
  assertNoCredentials(value, known);
  assert(!value.includes(synthetic) && !value.includes("payload_chunk") && !value.includes("upstream_response"),
    "private exchange content found on a public onboarding surface");
}

export function decodeOnboardingDiagnosticBody(records, known) {
  const originalBytes = records[0]?.payload_chunk?.original_bytes;
  assert(Number.isSafeInteger(originalBytes) && originalBytes >= 0 && originalBytes <= maximumOnboardingBodyBytes,
    "original diagnostic body length is unavailable or exceeds the byte budget");
  for (const record of records) {
    assert.equal(record.transport_capture_state, "captured", "interrupted or absent body cannot count as verified");
    assert.equal(record.payload_chunk?.original_bytes, originalBytes, "diagnostic original body length changed");
  }

  // Check the original joined text exactly as captured. Reserializing parsed
  // JSON first could remove whitespace or hide a split credential.
  const raw = reconstructDiagnosticText(records, maximumOnboardingBodyBytes);
  assertNoCredentials(raw, known);
  let body;
  try {
    body = JSON.parse(raw);
  } catch {
    throw new Error("complete diagnostic body is not a valid JSON envelope");
  }
  assertNoCredentials(JSON.stringify(body), known);
  for (const message of [...(body?.messages ?? []), ...(body?.choices ?? []).map((choice) => choice.message)]) {
    if (typeof message?.content === "string") assertNoCredentials(message.content, known);
  }
  return body;
}

// Mirror the explicit request contracts in onboarding.Probe, not the count of chat calls.
const partitionSchema = "dense_mem_semantic_partition_response";
const semanticAssessmentSchema = "dense_mem_evidence_assessment_response";
// Probe.partition wraps the partition review's first bounded validator issue.
const missingPartitionSecurityResult = "evidence_security_results: must contain exactly one result per evidence item";

function checkedProbeFeedback({ request, assessmentID }, schema) {
  assert(Array.isArray(request?.messages), "protected probe request has no structured messages");
  const [input, ...feedback] = request.messages.filter((message) => message?.role === "user").map(({ content }) => {
    assert(typeof content === "string", "protected probe user content was not structured JSON");
    try {
      return JSON.parse(content);
    } catch {
      throw new Error("protected probe user content was not structured JSON");
    }
  });
  const partition = schema === partitionSchema;
  const items = partition ? input?.items : input?.evidence;
  const item = Array.isArray(items) && items.length === 1 ? items[0] : undefined;
  const required = request.response_format?.json_schema?.schema?.required;
  assert(
    input?.request_id === assessmentID && Array.isArray(required) && required.includes("evidence_security_results") &&
    (partition
      ? input.review_security === true && item?.item_id === "item:0" && typeof item.boundary_text === "string" &&
        item.boundary_text.replace(/⟦p[0-9a-f]{12}_[0-9a-z]{1,3}⟧/g, "") === synthetic
      : item?.evidence_id === "synthetic-sample" && item.content === synthetic),
    "protected probe request did not contain the exact synthetic review item",
  );
  return feedback;
}

function checkedStructuredReplies(receipt, exchanges, schema, passed) {
  const last = exchanges.at(-1);
  assert(
    receipt?.msg === (passed ? "structured_ai.completed" : "structured_ai.failed") && receipt.schema === schema &&
    receipt.attempt === last.attempt && receipt.exchange_id === last.exchangeID &&
    receipt.attempt_count === exchanges.length && Array.isArray(receipt.attempts) && receipt.attempts.length === exchanges.length &&
    exchanges.every(({ request, assessmentID, exchangeID, attempt }, index) => {
      const logged = receipt.attempts[index];
      return assessmentID === receipt.assessment_id && request.response_format?.json_schema?.name === schema &&
        attempt === index + 1 && logged?.attempt === attempt && logged.exchange_id === exchangeID &&
        (passed ? logged.outcome === "validated" : logged.outcome === "invalid_response" &&
          logged.validation_stage === "partition_response" && logged.issue_count === 1);
    }),
    "generation receipt does not match the ordered probe exchanges and schema",
  );
  return exchanges.map(({ response, assessmentID }) => {
    const choice = response?.choices?.[0];
    assert(choice?.finish_reason === "stop" && typeof choice.message?.content === "string",
      "protected structured response did not finish completely");
    let reply;
    try {
      reply = JSON.parse(choice.message.content);
    } catch {
      throw new Error("protected structured response was not valid JSON");
    }
    assert(reply?.request_id === assessmentID && Array.isArray(reply.evidence_security_results),
      "protected structured response did not match its assessment");
    return reply;
  });
}

// Derive the failure, correction, and successful retest from private logs
// alone. The browser response binds each probe, not its diagnostic outcome.
export function diagnoseOnboardingWindow(window, known, responseBindings) {
  assertNoCredentials(window, known);
  const records = structuredLogRecords(window);
  const starts = records.filter((record) => record.msg === "onboarding.probe.started");
  assert.equal(starts.length, 2, "the two explicit onboarding probe starts are required");
  const generatedID = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
  assert(
    Array.isArray(responseBindings) && responseBindings.length === starts.length &&
    responseBindings.every((binding) => typeof binding?.runID === "string" && generatedID.test(binding.runID) &&
      typeof binding.correlationID === "string" && generatedID.test(binding.correlationID)),
    "both browser probe response identities are required",
  );
  assert(responseBindings[0].correlationID !== responseBindings[1].correlationID, "retest reused the initial request correlation");
  assert(starts[0].run_id !== starts[1].run_id, "retest reused the initial run identity");
  const shapes = starts.map((start, index) => {
    const scoped = records.filter((record) => record.run_id === start.run_id);
    const { runID, correlationID } = responseBindings[index];
    assert(scoped.every((record) => record.run_id === runID && record.correlation_id === correlationID &&
      record.actor_class === "token_session"), "probe logs do not match the authenticated token-session response");
    assert(start.level === "INFO" && start.operation_id && start.model && start.policy, "probe settings and operation identity are missing");
    assert(scoped.every((record) => record.operation_id === start.operation_id && !record.team_id), "operation scope changed or a synthetic identifier became an actor");
    const terminal = scoped.filter((record) => ["onboarding.probe.failed", "onboarding.probe.completed"].includes(record.msg));
    assert.equal(terminal.length, 1, "probe terminal receipt is incomplete");
    assert([start.structured_timeout_ms, start.embedding_timeout_ms].every((ms) => Number.isSafeInteger(ms) && ms > 0) &&
      Number.isSafeInteger(terminal[0].elapsed_ms) && terminal[0].elapsed_ms >= 0, "invalid onboarding probe timing");
    const logged = new Map();
    let currentExchange;
    for (const record of scoped.filter((item) => item.msg === "ai_exchange_payload")) {
      const { assessment_id: assessmentID, exchange_id: exchangeID, attempt, direction } = record;
      assert(typeof assessmentID === "string" && assessmentID && typeof exchangeID === "string" && exchangeID &&
        Number.isSafeInteger(attempt) && attempt > 0, "exchange is unbound");
      assert.equal(record.transport_capture_state, "captured", "interrupted or absent body cannot count as verified");
      if (exchangeID !== currentExchange) {
        assert(!logged.has(exchangeID), "protected exchange chunks were interleaved or reordered");
        currentExchange = exchangeID;
      }
      const row = logged.get(exchangeID) ?? { request: [], response: [], assessmentID, exchangeID, attempt };
      assert(assessmentID === row.assessmentID && attempt === row.attempt, "protected exchange changed assessment or attempt");
      assert((direction === "request" && row.response.length === 0) || (direction === "response" && row.request.length > 0),
        "unexpected protected exchange direction or order");
      assert(record.payload_chunk, "missing exchange chunk manifest");
      row[direction].push(record);
      logged.set(exchangeID, row);
    }
    assert.equal(logged.size, 3, "each probe requires three complete private exchanges");
    const exchanges = [...logged.values()].map(({ request, response, ...binding }) => {
      assert(response.every((record) => record.status_code === 200), "probe fixture response is not a successful HTTP envelope");
      return { ...binding, request: decodeOnboardingDiagnosticBody(request, known), response: decodeOnboardingDiagnosticBody(response, known) };
    });
    const generation = scoped.filter((item) => item.msg === "structured_ai.failed" || item.msg === "structured_ai.completed");
    if (index === 0) {
      assert(terminal[0].msg === "onboarding.probe.failed" && terminal[0].level === "ERROR" &&
        terminal[0].reason === "invalid_after_repair" && terminal[0].attempts === 3, "first probe failed for a different reason");
      assert.equal(generation.length, 1, "first probe requires one failed generation receipt");
      const replies = checkedStructuredReplies(generation[0], exchanges, partitionSchema, false);
      const decisions = scoped.filter((item) => ["structured_ai.repair.requested", "structured_ai.validation.exhausted"].includes(item.msg));
      assert(decisions.length === exchanges.length && decisions.every((item, i) => {
        const { assessmentID, exchangeID, attempt } = exchanges[i];
        return item.msg === (i < 2 ? "structured_ai.repair.requested" : "structured_ai.validation.exhausted") &&
          item.schema === partitionSchema && item.assessment_id === assessmentID && item.exchange_id === exchangeID && item.attempt === attempt;
      }), "bounded repairs and validation exhaustion did not match the same three attempts");
      assert(decisions.every(({ validation_stage, issue_count, issues }) =>
        validation_stage === "partition_response" && issue_count === 1 && Array.isArray(issues) && issues.length === 1 &&
        issues[0]?.field === "partition" && issues[0].code === "invalid" && issues[0].message === missingPartitionSecurityResult,
      ), "partition validator did not report the missing security result on every attempt");
      assert(exchanges.every(({ response }, i) => {
        const { items, evidence_security_results: security } = replies[i];
        return security.length === 0 && response.secret === "admitted diagnostic label" &&
          Array.isArray(items) && items.length === 1 && items[0]?.item_id === "item:0" &&
          Array.isArray(items[0].cut_refs) && items[0].cut_refs.length === 0;
      }), "protected log does not show the exact incompatible result");
      const feedback = exchanges.map((exchange) => checkedProbeFeedback(exchange, partitionSchema));
      assert(feedback.every((messages, i) => messages.length === i && messages.every((message, earlier) => {
        const issues = message?.validation_errors;
        const expected = decisions[earlier].issues[0];
        return Array.isArray(issues) && issues.length === 1 && issues[0]?.field === expected.field && issues[0].message === expected.message;
      })), "ordered repair feedback did not carry the earlier partition validator issue");
      return "missing_security_results_after_three_complete_responses";
    }
    assert(terminal[0].msg === "onboarding.probe.completed" && terminal[0].level === "INFO" &&
      terminal[0].last_completed_step === "embedding", "explicit retest did not verify embeddings");
    assert.equal(generation.length, 2, "retest requires two structured generation receipts");
    const [partition, assessment, embedding] = exchanges;
    const [partitionReply] = checkedStructuredReplies(generation[0], [partition], partitionSchema, true);
    const [assessmentReply] = checkedStructuredReplies(generation[1], [assessment], semanticAssessmentSchema, true);
    assert(checkedProbeFeedback(partition, partitionSchema).length === 0 && checkedProbeFeedback(assessment, semanticAssessmentSchema).length === 0,
      "successful retest unexpectedly carried partition repair feedback");
    assert(new Set(exchanges.map(({ assessmentID }) => assessmentID)).size === 3 &&
      partitionReply.evidence_security_results.length === 1 && assessmentReply.evidence_security_results.length === 1,
      "retest did not restore complete security results for distinct stages");
    const embeddingReceipts = scoped.filter((item) => ["onboarding.probe.embedding", "onboarding.probe.embedding_validated"].includes(item.msg));
    assert(embeddingReceipts.length === 2 && embeddingReceipts[0].msg === "onboarding.probe.embedding" &&
      embeddingReceipts[1].msg === "onboarding.probe.embedding_validated" && embedding.attempt === 1 &&
      embeddingReceipts.every((item) => item.exchange_id === embedding.exchangeID && item.attempt === embedding.attempt),
      "embedding receipts do not match the actual retest exchange");
    const expected = embeddingReceipts[0].configured_dimensions;
    const observed = embeddingReceipts[1].observed_dimensions;
    assert(expected > 0 && expected === observed && !embedding.request.response_format &&
      Array.isArray(embedding.request.input) && embedding.request.input.length === 1 && embedding.request.input[0] === synthetic &&
      Array.isArray(embedding.response.data) && embedding.response.data.length === 1 &&
      Array.isArray(embedding.response.data[0]?.embedding) && embedding.response.data[0].embedding.length === observed &&
      embedding.response.data[0].embedding.every(Number.isFinite), "retest log does not prove the configured embedding contract");
    return "complete_security_and_assessment_with_valid_vector";
  });
  return { failed: shapes[0], repaired: shapes[1] };
}
