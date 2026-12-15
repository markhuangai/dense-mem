import assert from "node:assert/strict";

const dimensions = [
  ["mcp_tool", "tool", "list_evidence"],
  ["mcp_stage", "stage", "candidate_fetch"],
  ["read_stage", "stage", "fusion"],
  ["remember_phase", "phase", "assessment"],
];

export async function assertExportTelemetry(snapshots) {
  let missing = ["collector snapshot"];
  for await (const payload of snapshots) {
    assert(!/"key"\s*:\s*"(?:team_id|profile_id|credential_id|exception\.message|baggage)"/.test(payload), "unapproved external attribute");
    if (!payload.endsWith("\n")) {
      missing = ["complete collector snapshot"];
      continue;
    }
    const batches = payload.trim().split(/\r?\n/).map((line, index) => {
      try { return JSON.parse(line); } catch { assert.fail(`invalid collector batch ${index + 1}`); }
    });
    const spans = batches.flatMap(batch => batch.resourceSpans ?? []).flatMap(resource => resource.scopeSpans).flatMap(scope => scope.spans);
    const metrics = batches.flatMap(batch => batch.resourceMetrics ?? []).flatMap(resource => resource.scopeMetrics).flatMap(scope => scope.metrics);
    missing = [];
    if (!spans.some(span => span.name === "mcp.trace_memory" && !span.parentSpanId)) missing.push("mcp.trace_memory root span");
    for (const [tool, stage] of [["list_evidence", "page_read"], ["recall_memory", "candidate_fetch"], ["remember", "assessment"]]) {
      const child = spans.find(span => span.name === "mcp.stage." + stage);
      const root = child && spans.find(span => span.name === "mcp." + tool && span.spanId === child.parentSpanId && span.traceId === child.traceId);
      if (!root) {
        missing.push(`local parent for ${stage}`);
        continue;
      }
      assert(!root.parentSpanId, `unexpected parent for ${tool}`);
      assert(BigInt(root.startTimeUnixNano) <= BigInt(child.startTimeUnixNano) && BigInt(child.endTimeUnixNano) <= BigInt(root.endTimeUnixNano),
        `${stage} outside parent span`);
    }
    if (!metrics.some(metric => metric.name === "densemem_mcp_tool_results_total")) missing.push("mcp_tool_results_total");
    for (const [name, key, value] of dimensions) {
      const points = metrics.filter(metric => metric.name === `densemem_${name}_duration_seconds`).flatMap(metric => metric.histogram?.dataPoints ?? []);
      if (!points.some(point => Number(point.count) > 0 && point.attributes?.some(attr => attr.key === key && attr.value.stringValue === value))) {
        missing.push(`${name} ${key}=${value}`);
      }
    }
    if (missing.length === 0) return;
  }
  assert.fail(`Collector missing ${missing.join(", ")}`);
}
