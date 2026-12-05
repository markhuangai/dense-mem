import assert from "node:assert/strict";
import { createHash, randomUUID } from "node:crypto";
import { rememberCanonicalCounts, postgresQuery } from "./remember.mjs";

export const name = "embedding_native_dimensions";

export async function run({ rpc, runStep }) {
  if (process.env.DENSE_MEM_E2E_SCENARIO !== "synchronous_write_telemetry_disabled") {
    return { covered_by: "synchronous_write_telemetry_disabled" };
  }
  const teamID = required("DENSE_MEM_E2E_TEAM_ID");
  const dimensions = Number(required("AI_API_EMBEDDING_DIMENSIONS"));
  const fixture = required("DENSE_MEM_E2E_PROVIDER_URL").replace(/\/$/, "");
  await runStep("reject-explicit-field", async () => {
    for (const value of [dimensions, 0, null]) {
      const response = await fetch(`${fixture}/v1/embeddings`, {
        method: "POST", headers: { "content-type": "application/json" },
        body: JSON.stringify({ model: required("AI_API_EMBEDDING_MODEL"), input: ["native width probe"], dimensions: value }),
      });
      assert.equal(response.status, 400, "fixed-width endpoint must reject any dimensions member");
    }
  });
  let evidenceID;
  await runStep("remember-and-recall", async () => {
    const content = `Native embedding compatibility ${randomUUID()} stores its approved deployment recipe in PostgreSQL.`;
    const result = payload(await rpc("tools/call", { name: "remember", arguments: args(content) }));
    assert.equal(result.processing_state, "completed");
    assert.equal(result.search_state, "current");
    assert(result.evidence.every((item) => item.disposition === "stored"));
    evidenceID = result.evidence[0].evidence_id;
    assert(evidenceID);
    const beforeRecall = await fetch(`${fixture}/health`);
    assert(beforeRecall.ok, "embedding fixture observation must be available");
    const embeddingOffset = (await beforeRecall.json()).embedding_calls;
    const recall = payload(await rpc("tools/call", { name: "recall_memory", arguments: { query: content } }));
    assert(Array.isArray(recall.degradations), "Recall must report its degradation state");
    assert(!recall.degradations.some((item) => item.frontier === "evidence" &&
      ["provider_unavailable", "provider_malformed"].includes(item.code)), "Recall query embedding must succeed");
    const health = await fetch(`${fixture}/health`);
    assert(health.ok, "embedding fixture observation must be available");
    const inputHash = createHash("sha256").update(JSON.stringify([content])).digest("hex");
    const events = (await health.json()).embedding_timing.events;
    assert(events.some((event) => event.event === "upstream_completed" && event.sequence > embeddingOffset && event.input_sha256 === inputHash &&
      event.status === 200 && event.dimensions_present === false), "Recall query must reach the real upstream without dimensions");
    assert(recall.results?.some((item) => item.evidence_id === evidenceID && item.context?.includes(content)), "Recall must return usable accepted Evidence");
  });
  await runStep("wrong-width-no-publication", async () => {
    const request = args(`Native embedding mismatch ${randomUUID()}. [fixture-fault:embedding-dimension]`);
    const result = payload(await rpc("tools/call", { name: "remember", arguments: request }, { retryEmbedding: false }));
    assert.equal(result.processing_state, "failed");
    assert.equal(result.search_state, "not_required");
    assert.equal(result.errors[0]?.code, "embedding_response_invalid");
    assert(result.evidence.every((item) => item.disposition === "not_stored"));
    const counts = rememberCanonicalCounts(teamID, result.submission_id);
    assert.equal(counts.length, 4);
    assert(counts.every((count) => count === 0), "wrong width must publish no canonical state");
    const attemptID = postgresQuery(`SELECT attempt_id::text FROM remember_attempts WHERE team_id='${teamID}'::uuid AND idempotency_key='${request.idempotency_key}' ORDER BY created_at DESC, attempt_id DESC LIMIT 1`);
    assert(attemptID, "wrong width must retain an operator attempt");
    const response = await fetch(`${required("DENSE_MEM_CONTROL_URL").replace(/\/$/, "")}/control/api/teams/${teamID}/remember-attempts/${attemptID}`, {
      headers: { Authorization: `Bearer ${required("DENSE_MEM_CONTROL_TOKEN")}` },
    });
    assert(response.ok, "operator attempt detail must be available");
    const text = await response.text();
    for (const setting of ["DENSE_MEM_CONTROL_TOKEN", "DENSE_MEM_E2E_API_KEY", "AI_API_KEY"]) {
      assert(!text.includes(required(setting)), "operator attempt must exclude operational credentials");
    }
    const detail = JSON.parse(text).data;
    assert.equal(detail.error_code, "embedding_response_invalid");
    const exchanges = detail.diagnostics?.provider_exchanges?.filter((exchange) => exchange.component === "embedding");
    assert.equal(exchanges?.length, 1, "wrong width must retain exactly one non-retried exchange");
    const exchange = exchanges[0];
    assert.equal(exchange.status_code, 200);
    const capturedRequest = JSON.parse(exchange.request_body);
    assert(!Object.hasOwn(capturedRequest, "dimensions"), "protected request must omit dimensions");
    assert.equal(capturedRequest.model, required("AI_API_EMBEDDING_MODEL"));
    assert(Array.isArray(capturedRequest.input) && capturedRequest.input.length > 0);
    const capturedResponse = JSON.parse(exchange.response_body);
    assert(capturedResponse.data?.some((item) => Array.isArray(item.embedding) && item.embedding.length === dimensions - 1), "protected operator response must retain the actual rejected width");
  });
  return { evidence_id: evidenceID, dimensions, omitted_field: true, width_mismatch_rejected: true };
}

function args(content) { return { target_space: "team_shared", idempotency_key: randomUUID(), evidence: [{ content, source_type: "manual", force_insert: true }] }; }
function payload(result) { return result?.structuredContent || (result?.content?.[0]?.text ? JSON.parse(result.content[0].text) : result); }
function required(name) { assert(process.env[name], `${name} is required`); return process.env[name]; }
