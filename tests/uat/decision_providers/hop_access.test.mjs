import assert from "node:assert/strict";
import test from "node:test";
import { assertWithdrawnRecall } from "./hop_access.mjs";

const denial = {
  code: "unauthorized_scope", reason_code: "authorization_required", retryable: false,
  next_action: "obtain_authorization", details: { tool: "recall_memory" },
  message: "The requested memory space is unavailable.", remediation: "Authenticate with read access.",
  correlation_id: "11111111-2222-4333-8444-555555555555",
};
const frame = (structuredContent = denial, text = JSON.stringify(structuredContent)) => ({
  jsonrpc: "2.0", id: 1, result: { isError: true, structuredContent, content: [{ type: "text", text }] },
});

test("a withdrawn read accepts only matching public SDK tool-error copies", () => {
  // Wire property order is not part of the contract.
  assertWithdrawnRecall(frame(denial, JSON.stringify(Object.fromEntries(Object.entries(denial).reverse()))));
});

test("a transport failure, successful degradation, or denial carrying Recall data cannot satisfy the gate", () => {
  const rpcError = { code: -32000, data: denial };
  const cases = [
    { error: rpcError },
    { ...frame(), error: rpcError },
    { result: { ...frame().result, isError: false } },
    frame({ ...denial, reason_code: "scope_conflict" }),
    frame({ ...denial, code: "provider_unavailable" }),
    frame({ ...denial, retryable: true }),
    frame({ results: [], degradations: ["dependency_unavailable"] }),
    frame({ ...denial, results: [] }),
    frame({ ...denial, details: { ...denial.details, evidence_id: "synthetic" } }),
    frame(denial, JSON.stringify({ ...denial, recall_id: "synthetic" })),
    frame(denial, "not JSON"),
    { result: { ...frame().result, content: [...frame().result.content, { type: "text", text: "synthetic" }] } },
  ];
  for (const candidate of cases) assert.throws(() => assertWithdrawnRecall(candidate), { code: "ERR_ASSERTION" });
});
