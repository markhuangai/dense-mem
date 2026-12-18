import assert from "node:assert/strict";
import test from "node:test";
import { assertWithdrawnRecall, withFeedbackCollection } from "./hop_access.mjs";

const denial = {
  code: "unauthorized_scope", reason_code: "authorization_required", retryable: false,
  next_action: "obtain_authorization", details: { tool: "recall_memory" },
  message: "The requested memory space is unavailable.", remediation: "Authenticate with read access.",
  correlation_id: "11111111-2222-4333-8444-555555555555",
};
const teamName = "hop-55555555-2222-4333-8444-111111111111";
const imageVersion = "test-42";
const serverInfoKey = "io.modelcontextprotocol/serverInfo";
const serverInfo = {
  name: `dense-mem-${teamName}`, title: teamName, description: `Dense-Mem MCP server for team "${teamName}".`, version: imageVersion,
};
const frame = (structuredContent = denial, text = JSON.stringify(structuredContent)) => ({
  jsonrpc: "2.0", id: 1, result: {
    isError: true, structuredContent, content: [{ type: "text", text }], resultType: "complete",
    _meta: { [serverInfoKey]: serverInfo },
  },
});
const check = (candidate) => assertWithdrawnRecall(candidate, { teamName, imageVersion });

test("a withdrawn read accepts matching denial copies and bound 2026-07-28 SDK metadata", () => {
  // Wire property order is not part of the contract.
  check(frame(denial, JSON.stringify(Object.fromEntries(Object.entries(denial).reverse()))));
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
  for (const candidate of cases) assert.throws(() => check(candidate), { code: "ERR_ASSERTION" });
});

test("only the final result marker and exact public server identity are allowed in the SDK wrapper", () => {
  const response = frame();
  const { _meta, isError, structuredContent, content } = response.result;
  const withIdentity = (override) => ({ _meta: { [serverInfoKey]: { ...serverInfo, ...override } } });
  for (const result of [
    { isError, structuredContent, content },
    { ...response.result, resultType: "input_required" },
    { ...response.result, _meta: { ..._meta, recall_id: "synthetic" } },
    { ...response.result, ...withIdentity({ evidence_id: "synthetic" }) },
    { ...response.result, ...withIdentity({ title: "another team" }) },
    { ...response.result, ...withIdentity({ description: "synthetic" }) },
    { ...response.result, ...withIdentity({ version: "test-41" }) },
  ]) {
    assert.throws(() => check({ ...response, result }), { message: "withdrawn access returned unexpected MCP completion metadata" });
  }
  for (const result of [
    { ...response.result, requestState: "synthetic" },
    { ...response.result, content: [{ ...content[0], _meta: { evidence_id: "synthetic" } }] },
  ]) {
    assert.throws(() => check({ ...response, result }), { message: "withdrawn access returned unexpected tool content" });
  }
});

function feedbackFixture(raw, { ignoreEnable = false } = {}) {
  const writes = [];
  const settings = async value => {
    if (value !== undefined) {
      writes.push(value);
      if (!(ignoreEnable && value === "true")) raw = value;
    }
    return { items: [{ key: "RECALL_FEEDBACK_ENABLED", value: raw }], effective: { enabled: raw === "true" } };
  };
  return { settings, writes, raw: () => raw };
}

test("feedback collection is active during the exercise and restores only the prior switch", async () => {
  for (const prior of ["", "false", "true"]) {
    const fixture = feedbackFixture(prior);
    const result = await withFeedbackCollection(fixture.settings, () => {
      assert.equal(fixture.raw(), "true");
      return "exercised";
    });
    assert.equal(result, "exercised");
    assert.deepEqual(fixture.writes, prior === "true" ? [] : ["true", prior]);
    assert.equal(fixture.raw(), prior);
  }
});

test("failed readback prevents a vacuous check; failed exercise still restores collection", async () => {
  const ignored = feedbackFixture("false", { ignoreEnable: true });
  await assert.rejects(withFeedbackCollection(ignored.settings, () => assert.fail("exercise entered with collection off")),
    { message: "fixture feedback collection did not become effective" });
  assert.deepEqual(ignored.writes, ["true", "false"]);
  const failed = feedbackFixture("");
  await assert.rejects(withFeedbackCollection(failed.settings, async () => { throw new Error("synthetic failed check"); }),
    { message: "synthetic failed check" });
  assert.deepEqual(failed.writes, ["true", ""]);
  assert.equal(failed.raw(), "");
});
