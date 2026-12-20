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

// Derive the failure, correction, and successful retest from private logs
// alone, not from the browser result, provider fixture, or a persistence read.
export function diagnoseOnboardingWindow(window, known) {
  assertNoCredentials(window, known);
  const records = structuredLogRecords(window);
  const starts = records.filter((record) => record.msg === "onboarding.probe.started");
  assert.equal(starts.length, 2, "the two explicit onboarding probe starts are required");
  assert.notEqual(starts[0].run_id, starts[1].run_id, "retest reused the initial run identity");
  const shapes = starts.map((start, index) => {
    const scoped = records.filter((record) => record.run_id === start.run_id);
    assert(start.level === "INFO" && start.operation_id && start.model && start.policy, "probe settings and operation identity are missing");
    assert(scoped.every((record) => record.operation_id === start.operation_id && !record.team_id), "operation scope changed or a synthetic identifier became an actor");
    const terminal = scoped.filter((record) => ["onboarding.probe.failed", "onboarding.probe.completed"].includes(record.msg));
    assert.equal(terminal.length, 1, "probe terminal receipt is incomplete");
    const logged = new Map();
    for (const record of scoped.filter((item) => item.msg === "ai_exchange_payload")) {
      assert(record.assessment_id && record.exchange_id && record.attempt > 0, "exchange is unbound");
      assert.equal(record.transport_capture_state, "captured", "interrupted or absent body cannot count as verified");
      const key = record.exchange_id;
      const row = logged.get(key) ?? { request: [], response: [], attempt: record.attempt };
      assert(["request", "response"].includes(record.direction) && record.attempt === row.attempt, "unexpected exchange direction or attempt");
      assert(record.payload_chunk, "missing exchange chunk manifest");
      row[record.direction].push(record);
      logged.set(key,row);
    }
    assert.equal(logged.size, 3, "each probe requires three complete private exchanges");
    const body = [...logged.values()].map(({ request, response, attempt }) => {
      assert(response.every((record) => record.status_code === 200), "probe fixture response is not a successful HTTP envelope");
      const req = decodeOnboardingDiagnosticBody(request, known);
      const res = decodeOnboardingDiagnosticBody(response, known);
      return { req, res, attempt };
    });
    if (index === 0) {
      assert(terminal[0].level === "ERROR" && terminal[0].reason === "invalid_after_repair" && terminal[0].attempts === 3,
        "first probe failed for a different reason");
      assert(scoped.filter((item) => item.msg === "structured_ai.repair.requested").length === 2, "bounded complete repairs were not observed");
      assert(scoped.some((item) => item.msg === "structured_ai.validation.exhausted"), "missing exhausted schema validation event");
      assert(body.every(({ req, res }) =>
        req.response_format?.json_schema?.name === "dense_mem_semantic_partition_response"
        && res.choices?.[0]?.finish_reason === "stop"
        && JSON.parse(res.choices[0].message.content).evidence_security_results.length === 0
        && res.secret === "admitted diagnostic label"
        && req.messages.some((message) => message.content.includes("The sample notebook is")),
      ), "protected log does not show the exact incompatible result");
      assert(body.filter(({ req }) => req.messages.some((message) => message.content.includes('"validation_errors"'))).length === 2,
        "complete validation feedback did not reach the repair attempts");
      return "missing_security_results_after_three_complete_responses";
    }
    assert(terminal[0].level === "INFO" && terminal[0].last_completed_step === "embedding", "explicit retest did not verify embeddings");
    const chat = body.filter(({ req }) => req.response_format?.json_schema?.name);
    assert.equal(chat.length, 2, "retest requires real partition/security and assessment exchanges");
    assert(chat.every(({ res }) => JSON.parse(res.choices[0].message.content).evidence_security_results.length === 1),
      "retest did not restore complete security results");
    const embedding = body.find(({ req }) => Array.isArray(req.input));
    const expected = scoped.find((item) => item.msg === "onboarding.probe.embedding")?.configured_dimensions;
    const observed = scoped.find((item) => item.msg === "onboarding.probe.embedding_validated")?.observed_dimensions;
    assert(expected > 0 && expected === observed && embedding?.req.input.length === 1 && embedding.res.data.length === 1 &&
      embedding.res.data[0].embedding.length === observed && embedding.res.data[0].embedding.every(Number.isFinite),
    "retest log does not prove the configured embedding contract");
    return "complete_security_and_assessment_with_valid_vector";
  });
  return { failed: shapes[0], repaired: shapes[1] };
}
