import { randomUUID } from "node:crypto";
import { captureSemanticAssessmentWindow } from "../../topic_assessment_diagnostics.mjs";

export const name = "gateway_headers";

export async function run({ rpc, expect, runStep }) {
  if (process.env.DENSE_MEM_E2E_SCENARIO !== "synchronous_write") return { configured: false };
  const since = new Date().toISOString();
  const before = await health(expect);
  expect(before.gateway?.enabled === true, "scenario must enable the protected gateway fixture");
  const results = {};
  for (const [label, marker, state] of [["accepted", "", "completed"], ["refused", "[fixture-fault:gateway-refused]", "failed"]]) {
    results[label] = await runStep(label, async () => {
      const suffix = randomUUID();
      const response = await rpc("tools/call", { name: "remember", arguments: {
        target_space: "team_shared",
        evidence: [{ content: `Atlas uses PostgreSQL. [fixture:gateway-${label}] ${suffix} ${marker}`, source_type: "manual" }],
        idempotency_key: `gateway-${label}-${suffix}`,
      } });
      const result = response?.content?.[0]?.text ? JSON.parse(response.content[0].text) : response;
      expect(result?.processing_state === state, `gateway ${label} must produce ${state}`);
      if (state === "completed") expect(result.evidence?.length > 0 && result.evidence.every((item) => item.disposition === "stored" && item.search_state === "current") && result.submission_id, "gateway acceptance must return committed Evidence");
      else expect(result.errors?.[0]?.code === "provider_unavailable" && result.errors[0].reason_code === "provider_request_rejected", "gateway refusal must preserve the typed provider failure and rejection reason");
      assertProtected(JSON.stringify(response), expect);
      return result;
    });
  }
  const after = await health(expect);
  expect(after.gateway.accepted_chat > before.gateway.accepted_chat, "configured chat credential must be accepted on actual provider requests");
  expect(after.gateway.refused_chat > before.gateway.refused_chat, "adverse Remember must reach the refusing gateway");
  expect(after.gateway.clean_embedding > before.gateway.clean_embedding, "successful Remember must run embeddings without the gateway credential");
  expect(after.gateway.rejected_embedding === 0, "gateway credential must never reach embeddings");

  const control = async (path) => {
    const response = await fetch(`${required("DENSE_MEM_CONTROL_URL").replace(/\/$/, "")}/control/api${path}`, {
      headers: { Authorization: `Bearer ${required("DENSE_MEM_CONTROL_TOKEN")}` }, signal: AbortSignal.timeout(10_000),
    });
    expect(response.ok, "authenticated gateway diagnostic request must succeed");
    const text = await response.text();
    assertProtected(text, expect);
    return JSON.parse(text);
  };
  const team = encodeURIComponent(required("DENSE_MEM_E2E_TEAM_ID"));
  const attempts = await control(`/remember-attempts?team_id=${team}&outcome=failed&limit=100`);
  const attempt = attempts.data?.find((item) => item.correlation_id === results.refused.correlation_id);
  expect(attempt?.attempt_id, "gateway refusal must have an authoritative failed attempt");
  const detail = await control(`/teams/${team}/remember-attempts/${attempt.attempt_id}`);
  const exchanges = detail.data?.diagnostics?.provider_exchanges || [];
  expect(exchanges.some((item) => item.status_code === 403 && item.response_body?.includes("fixture_gateway_refused")), "protected diagnostics must retain the gateway status and recognizable refusal");
  const logs = captureSemanticAssessmentWindow({
    project: required("DENSE_MEM_E2E_COMPOSE_PROJECT"), composeFile: required("DENSE_MEM_E2E_COMPOSE_FILE"), since,
    directory: `${process.env.DENSE_MEM_E2E_REMEMBER_FAILURE_DIR || "/tmp/dense-mem-remember-failures"}/gateway-headers`,
  });
  assertProtected(logs, expect);
  const records = logs.split(/\r?\n/).filter(Boolean).map((line) => JSON.parse(line));
  expect(records.some((row) => row.msg === "ai_exchange_payload" && row.status_code === 403 && row.payload_chunk?.body?.includes("fixture_gateway_refused")), "DEBUG provider capture must retain the non-secret refusal reason and HTTP status");
  expect(records.some((row) => row.msg === "remember_invocation_completed" && row.correlation_id === results.refused.correlation_id && row.error_code === "provider_unavailable"), "refusal must retain correlated terminal failure diagnostics");
  return { configured: true, accepted: "completed", refused: "provider_unavailable", embedding_headers: "absent", diagnostics: "protected" };
}

async function health(expect) {
  const response = await fetch("http://synchronous-write-provider:8787/health", { signal: AbortSignal.timeout(5_000) });
  expect(response.ok, "gateway fixture health must be observable");
  const text = await response.text();
  assertProtected(text, expect);
  return JSON.parse(text);
}

function assertProtected(text, expect) {
  expect(!text.includes("synthetic-gateway-acceptance-credential"), "synthetic gateway credential must not appear in caller responses, diagnostics, fixture health or logs");
}

function required(name) {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is required`);
  return value;
}
