import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js";

const client = new Client({ name: "onboarding-uat", version: "1" });
const transport = new StreamableHTTPClientTransport(new URL(process.env.DENSEMEM_ENDPOINT), {
  requestInit: { headers: { Authorization: "Bearer " + process.env.DENSEMEM_TOKEN } },
});

async function call(name, args) {
  const result = await client.callTool({ name, arguments: args }, undefined, { timeout: 200_000 });
  assert(!result.isError && result.structuredContent);
  return result.structuredContent;
}

try {
  await client.connect(transport);
  const { tools } = await client.listTools();
  const names = new Set(tools.map((tool) => tool.name));
  if (process.argv[2] === "check") {
    assert(names.has("list_evidence"));
    const page = await call("list_evidence", { space: "private", page_size: 1 });
    assert.equal(page.space, "private");
    assert.deepEqual(page.evidence, []);
    assert.equal(page.next_cursor, undefined);
  } else {
    // Only the explicit write test runs against the disposable owner's private space.
    assert.equal(process.argv[2], "write");
    for (const name of ["remember", "ingest_session", "recall_memory", "trace_memory"]) assert(names.has(name));
    const note = "Dense-Mem stores durable knowledge in PostgreSQL.";
    const saved = await call("remember", {
      idempotency_key: randomUUID(), target_space: "private", evidence: [{ content: note }],
    });
    assert.equal(saved.processing_state, "completed");
    assert.equal(saved.space_kind, "private");
    const sessionID = randomUUID();
    const session = await call("ingest_session", {
      idempotency_key: randomUUID(), framework: "generic", app_name: "notes", user_id: "external-user",
      session_id: sessionID, events: [{ event_id: "user-event-1", text: "Ari uses Go.", occurred_at: "2026-10-10T10:00:00Z" }],
    });
    assert.equal(session.processing_state, "completed");
    assert.equal(session.memory_outcome, "stored");
    const recall = await call("recall_memory", { query: note });
    const traceID = recall.results[0].evidence_id;
    const trace = await call("trace_memory", { evidence_id: traceID, include_evidence_content: true });
    assert.equal(trace.evidence.evidence_id, traceID);
    console.log(JSON.stringify({ rememberID: saved.evidence[0].evidence_id, traceID, sessionID,
      sessionEvidenceID: session.events[0].evidence_ids[0] }));
  }
} finally {
  await client.close();
}
