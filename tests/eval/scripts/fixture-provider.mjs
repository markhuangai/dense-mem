import { createServer } from "node:http";
import { fixtureChatResponse } from "../../uat/synchronous_write/provider-fixture.mjs";

import fs from "node:fs";
import { createHash } from "node:crypto";

import { pathToFileURL } from "node:url";

export function readerAction(messages) {
  const history = [];
  for (const message of messages) {
    if (message.role !== "user" || message.content.startsWith("Return one complete replacement object. Validation error: ")) continue;
    const turn = JSON.parse(message.content);
    if (!["single", "multi_turn"].includes(turn.policy) || !turn.question ||
        !Array.isArray(turn.memory_calls) || turn.memory_calls.length !== 1 ||
        turn.remaining_memory_calls !== 7 - history.length || history.length >= 8 ||
        (history.length && (turn.policy !== "multi_turn" || turn.policy !== history[0].policy || turn.question !== history[0].question))) {
      throw new Error("invalid incremental history");
    }
    const call = turn.memory_calls[0];
    if (call.error || (call.tool === "recall_memory" ? !Array.isArray(call.result?.results) :
        call.tool !== "trace_memory" || !call.result?.evidence?.evidence_id || !history.length)) throw new Error("invalid memory result");
    history.push(turn);
  }
  const initial = history[0];
  if (!initial) throw new Error("missing initial Recall");
  const hits = initial.memory_calls[0].result.results;
  const coordination = initial.question.includes("coordination");
  const answer = coordination ? "Redis" : "PostgreSQL";
  const hit = hits.find(item => item.context?.includes(answer)) ?? hits.find(item => item.context);
  const action = { action: "answer", query: "", topic_id: "", evidence_id: "", answer, citations: hit ? [{ evidence_id: hit.evidence_id, quote: hit.context }] : [] };
  if (initial.policy === "multi_turn" && hit && history.length === 1) {
    return { ...action, action: coordination ? "recall" : "trace", query: coordination ? "Which store is durable?" : "", evidence_id: coordination ? "" : hit.evidence_id, answer: "", citations: [] };
  }
  if (history.length > 1) {
    const followup = history[1].memory_calls[0];
    const known = [...new Set(hits.filter(h => h.context).map(h => h.evidence_id))].sort();
    if (!hit || history.length !== 2 || (coordination ?
        followup.tool !== "recall_memory" || JSON.stringify(followup.arguments?.known_evidence_ids) !== JSON.stringify(known) || followup.result.results.some(h => known.includes(h.evidence_id)) :
        followup.tool !== "trace_memory" || followup.result.evidence.evidence_id !== hit.evidence_id)) throw new Error("invalid follow-up");
  }
  return action;
}

const direct = process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href;
const fixed = direct && process.env.FIXED_VECTORS ? JSON.parse(fs.readFileSync("/vectors.json", "utf8")) : null;
let partitionTimeoutsRemaining = 2;

const server = createServer(async (request, response) => {
  try {
    let text = "";
    for await (const chunk of request) { text += chunk; if (text.length > (16 << 20)) throw new Error("request limit"); }
    const input = text ? JSON.parse(text) : {};
    if (fixed && !request.url.endsWith("/embeddings")) throw new Error("fixed vector provider only");
    if (partitionTimeoutsRemaining && input.response_format?.json_schema?.name === "dense_mem_semantic_partition_response") {
      const partition = JSON.parse(input.messages.at(-1).content);
      const content = partition.items[0]?.boundary_text.replace(/⟦[^⟧]+⟧/g, "");
      if (content === "Atlas\nAtlas uses PostgreSQL for durable memory.") {
        partitionTimeoutsRemaining--;
        response.writeHead(524, { "content-type": "application/json" });
        response.end('{"error":"fixture gateway timeout"}');
        return;
      }
    }
    let body;
    if (request.url.endsWith("/embeddings")) {
      const rows = Array.isArray(input.input) ? input.input : [input.input];
      if (fixed) {
        const vector = fixed.vectors[createHash("sha256").update(rows[0]).digest("hex")];
        if (rows.length !== 1 || input.model !== fixed.model || input.dimensions !== fixed.dimensions ||
            !Array.isArray(vector) || vector.length !== fixed.dimensions || !vector.every(Number.isFinite)) throw new Error("unmatched frozen input");
        body = { data: [{ index: 0, embedding: vector }] };
      } else body = { data: rows.map((_, index) => ({ index, embedding: [1, ...Array(1535).fill(0)] })), usage: { prompt_tokens: rows.length, total_tokens: rows.length } };
    } else if (input.response_format?.json_schema?.name === "public_rag_answer_v1") {
      const action = readerAction(input.messages);
      body = { choices: [{ message: { content: JSON.stringify(action) }, finish_reason: "stop" }], usage: { prompt_tokens: 1, completion_tokens: 1, total_tokens: 2 } };
    } else {
      const result = fixtureChatResponse(input);
      const properties = input.response_format?.json_schema?.schema?.properties;
      if (properties && !Object.hasOwn(properties, "evidence_security_results")) delete result.evidence_security_results;
      if (properties && !Object.hasOwn(properties, "evidence_equivalence_results")) delete result.evidence_equivalence_results;
      body = { choices: [{ message: { content: JSON.stringify(result) }, finish_reason: "stop" }], usage: { prompt_tokens: 1, completion_tokens: 1, total_tokens: 2 } };
    }
    response.writeHead(200, { "content-type": "application/json" }); response.end(JSON.stringify(body));
  } catch {
    response.writeHead(400, { "content-type": "application/json" }); response.end('{"error":"fixture request failed"}');
  }
});
if (direct) server.listen(8787, "0.0.0.0");
