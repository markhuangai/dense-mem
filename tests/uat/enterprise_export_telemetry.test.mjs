import assert from "node:assert/strict";
import test from "node:test";
import { assertExportTelemetry } from "./enterprise_export_telemetry.mjs";

const traceBatch = (...spans) => JSON.stringify({ resourceSpans: [{ scopeSpans: [{ spans }] }] }) + "\n";
const stageSpans = [
  ["list_evidence", "page_read"], ["recall_memory", "candidate_fetch"], ["remember", "assessment"],
].flatMap(([tool, stage]) => [
  { name: "mcp." + tool, spanId: tool, traceId: tool, startTimeUnixNano: "1", endTimeUnixNano: "9" },
  { name: "mcp.stage." + stage, parentSpanId: tool, traceId: tool, startTimeUnixNano: "2", endTimeUnixNano: "8" },
]);
const traceRoot = { name: "mcp.trace_memory", spanId: "trace", traceId: "trace" };
const metricBatch = (...metrics) => JSON.stringify({ resourceMetrics: [{ scopeMetrics: [{ metrics }] }] }) + "\n";
const histogram = (name, key, stringValue, count = "1") => ({
  name: `densemem_${name}_duration_seconds`,
  histogram: { dataPoints: [{ count, attributes: [{ key, value: { stringValue } }] }] },
});
const otherMetrics = metricBatch(
  { name: "densemem_mcp_tool_results_total" },
  histogram("mcp_stage", "stage", "candidate_fetch"),
  histogram("read_stage", "stage", "fusion"),
  histogram("remember_phase", "phase", "assessment"),
);
const beforeInventory = traceBatch(...stageSpans, traceRoot) + otherMetrics;
const inventory = metricBatch(histogram("mcp_tool", "tool", "list_evidence"));

test("the collector must receive a trace_memory root even when every metric is present", async () => {
  const missing = traceBatch(...stageSpans) + otherMetrics + inventory;
  const nested = missing + traceBatch({ ...traceRoot, parentSpanId: "other" });
  await assert.rejects(assertExportTelemetry([missing]), /missing mcp\.trace_memory root span/);
  await assert.rejects(assertExportTelemetry([nested]), /missing mcp\.trace_memory root span/);
  await assertExportTelemetry([missing, missing + traceBatch(traceRoot)]);
});

test("a page span and generic metrics cannot stand in for a positive inventory sample", async () => {
  const incomplete = beforeInventory + metricBatch(
    histogram("mcp_tool", "tool", "list_evidence", "0"),
    histogram("mcp_tool", "tool", "recall_memory"),
    histogram("mcp_tool", "stage", "list_evidence"),
    histogram("mcp_stage", "tool", "list_evidence"),
  );
  await assert.rejects(assertExportTelemetry([beforeInventory, incomplete]), /missing mcp_tool tool=list_evidence/);
  await assert.rejects(assertExportTelemetry([beforeInventory + inventory.trimEnd()]), /complete collector snapshot/);
  await assertExportTelemetry([beforeInventory, incomplete, beforeInventory + inventory.trimEnd(), beforeInventory + inventory]);
});

test("a collector snapshot must contain every dimension and its related spans", async () => {
  const complete = beforeInventory + inventory;
  for (const value of ["candidate_fetch", "fusion", "assessment"]) {
    const wrongLabel = complete.replace(`"stringValue":"${value}"`, '"stringValue":"other"');
    await assert.rejects(assertExportTelemetry([wrongLabel]), new RegExp(`=${value}`));
  }
  await assert.rejects(assertExportTelemetry([complete.replace('"parentSpanId":"list_evidence"', '"parentSpanId":"other"')]), /parent for page_read/);
  await assert.rejects(assertExportTelemetry([complete.replace('"endTimeUnixNano":"8"', '"endTimeUnixNano":"10"')]), /outside parent span/);
  await assert.rejects(assertExportTelemetry([beforeInventory + metricBatch(histogram("mcp_tool", "team_id", "bad")), complete]),
    /unapproved external attribute/);
});
