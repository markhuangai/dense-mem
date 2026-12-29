#!/usr/bin/env node

import { assertIdlePostHeartbeat, assertRecallHeartbeatTiming, httpJSON, rowCorrelationID, streamFrames } from "./mcp_heartbeat.mjs";
import { randomUUID } from "node:crypto";
import { request as httpRequest } from "node:http";
import assert from "node:assert/strict";
import { setTimeout as delay } from "node:timers/promises";
import { captureSemanticAssessmentWindow, structuredLogRecords } from "./topic_assessment_diagnostics.mjs";

const userURL = requiredEnv("DENSE_MEM_USER_URL").replace(/\/$/, "");
const controlURL = requiredEnv("DENSE_MEM_CONTROL_URL").replace(/\/$/, "");
const controlToken = requiredEnv("DENSE_MEM_CONTROL_TOKEN");
const teamID = requiredEnv("DENSE_MEM_E2E_TEAM_ID");
const apiKey = requiredEnv("DENSE_MEM_E2E_API_KEY");

const feedbackTool = "submit_recall_session_feedback";
const dreamTools = ["list_dreams", "get_dream", "resolve_dream_feedback"];
const activeEvalTools = ["eval_list_knowledge_refs", "eval_run_recall_case"];
const removedTools = [
  "correct_relationship",
  "eval_run_dream_cycle",
  "correct_entity_resolution",
  "eval_get_manifest",
  "eval_get_knowledge_item",
  "eval_list_recall_feedback_events",
  "eval_get_recall_feedback_event",
  "eval_score_retrieval_case",
  "export_memory_pack",
];
let rpcID = 0;

await updateRecallFeedback(false);

let names = await listedToolNames();
for (const required of ["remember", "retract_evidence", "recall_memory", "trace_memory"]) {
  assertHas(names, required, "production core tool");
}
for (const absent of [feedbackTool, ...dreamTools, ...activeEvalTools, ...removedTools]) {
  assertMissing(names, absent, "disabled or non-production tool");
}
for (const hidden of [feedbackTool, ...dreamTools, ...activeEvalTools, ...removedTools]) {
  await assertToolNotFound(hidden, {});
}

await assertNotificationIsNotCounted();
await assertSSELookupRejection();
if (process.env.DENSE_MEM_E2E_SCENARIO === "mcp_boundaries") await assertGETStreamLifecycle();
await assertConcurrentToolCalls();
await assertUsageMetricDeltas();
await assertTransportLogOutcomes();
if (process.env.DENSE_MEM_E2E_SCENARIO === "mcp_boundaries") await assertFixedWindowRetryAfter();

await updateRecallFeedback(true);
names = await listedToolNames();
assertHas(names, feedbackTool, "enabled recall feedback tool");
const recall = await mcpSuccess("recall_memory", { query: "MCP boundary e2e query with no required match", limit: 1 });
if ((recall.suggested_actions ?? []).some((item) => item?.tool === feedbackTool)) {
  throw new Error("recall prompted for optional session feedback");
}
const voluntary = await mcpSuccess(feedbackTool, { recalls: [{ recall_event_id: recall.recall_id, used: false, answer_supported: false, quality: "medium" }] });
if (!voluntary.recorded) throw new Error("voluntary recall feedback was not recorded");
if ((recall.suggested_actions ?? []).some((item) => item?.tool === "resolve_dream_feedback")) {
  throw new Error("recall suggested a retired Dream action");
}

if (Object.hasOwn(recall, "related_hypotheses")) throw new Error("Recall exposed retired hypotheses");
for (const path of ["/ui/api/dreams", "/ui/api/dreaming/status", "/ui/api/dreaming/runs"]) {
  const response = await fetch(`${userURL}${path}`, { headers: { Authorization: `Bearer ${apiKey}` } });
  if (response.status !== 404) throw new Error(`retired client route ${path} returned ${response.status}`);
}
for (const path of ["/config/dreaming", "/config/community-detection"]) {
  const response = await fetch(`${controlURL}/control/api${path}`, { headers: { Authorization: `Bearer ${controlToken}` } });
  if (response.status !== 404) throw new Error(`retired control ${path} returned ${response.status}`);
}

console.log(JSON.stringify({
  status: "ok",
  fixed_window_retry_after: process.env.DENSE_MEM_E2E_SCENARIO === "mcp_boundaries",
  production_eval_tools_absent: true,
  removed_tools_absent: true,
  recall_feedback_gate: true,
  recall_feedback_prompt_absent: true,
  dream_tools_retired: true,
  dream_routes_retired: true,
  legacy_controls_retired: true,
}, null, 2));

async function assertFixedWindowRetryAfter() {
  const team = (await controlJSON("/teams", {
    method: "POST", body: JSON.stringify({ name: `retry-after-${randomUUID()}` }),
  })).data;
  assert(team?.id, "retry hint probe needs its own team");
  try {
    for (let attempt = 0; attempt < 3; attempt += 1) {
      const credential = (await controlJSON(`/teams/${team.id}/credentials`, {
        method: "POST", body: JSON.stringify({ name: `Retry hint ${attempt}`, scopes: ["read"], rate_limit: 1 }),
      })).data;
      assert(credential?.api_key, "limited credential was not issued");
      const request = (correlationID) => fetch(`${userURL}/mcp`, {
        method: "POST",
        headers: { Authorization: `Bearer ${credential.api_key}`, Accept: "application/json", "Content-Type": "application/json", "X-Correlation-ID": correlationID },
        body: JSON.stringify({ jsonrpc: "2.0", id: ++rpcID, method: "tools/list", params: {} }),
        signal: AbortSignal.timeout(5_000),
      });
      // Observe within one second so the previous floor cannot pass via a clock crossing.
      await delay((1200 - Date.now() % 1000) % 1000);
      const markerFrom = new Date().toISOString();
      const started = Date.now();
      const allowed = await request(randomUUID());
      const allowedBody = await allowed.json();
      assert.equal(allowed.status, 200);
      assert(allowedBody.result?.tools, "allowed discovery must return tools");
      assert.equal(allowed.headers.get("retry-after"), null);
      const correlationID = randomUUID();
      const denied = await request(correlationID);
      const deniedBody = await denied.json();
      const finished = Date.now();
      if (Math.floor(started / 1000) !== Math.floor(finished / 1000)) continue;
      assert.equal(denied.status, 429);
      assert.equal(deniedBody.code, "RATE_LIMITED");
      const date = Date.parse(denied.headers.get("date"));
      const reset = Number(denied.headers.get("x-ratelimit-reset"));
      const retry = denied.headers.get("retry-after");
      assert.match(retry ?? "", /^\d+$/);
      assert.equal(denied.headers.get("x-ratelimit-limit"), "1");
      assert.equal(denied.headers.get("x-ratelimit-remaining"), "0");
      if (date !== Math.floor(started / 1000) * 1000) continue;
      assert.equal(Number(retry), reset - date / 1000, "retry hint must round up to the reset second");
      assert(Number(retry) > 0 && Number(retry) <= 60);
      const window = captureSemanticAssessmentWindow({
        project: requiredEnv("DENSE_MEM_E2E_COMPOSE_PROJECT"),
        composeFile: requiredEnv("DENSE_MEM_E2E_COMPOSE_FILE"),
        since: markerFrom,
        directory: `${requiredEnv("DENSE_MEM_E2E_REMEMBER_FAILURE_DIR")}/retry-after-${attempt}`,
      });
      const record = structuredLogRecords(window).find((row) => row.msg === "http_request" && row.correlation_id === correlationID);
      assert.equal(record?.route, "/mcp", "operator console must identify the rejected route");
      assert.equal(record.status, 429);
      assert(!window.includes(credential.api_key), "operator console exposed the limited credential");
      return;
    }
    throw new Error("retry hint probe could not obtain a same-second observation in three attempts");
  } finally {
    const deleted = await controlJSON(`/teams/${team.id}`, { method: "DELETE" });
    assert.equal(deleted.data?.status, "deleted", "owned retry-hint team must be removed");
  }
}

async function listedToolNames() {
  const response = await rpc("tools/list", {});
  if (response.error || !response.result) {
    throw new Error("tools/list returned an error");
  }
  return new Set((response.result.tools ?? []).map((tool) => tool.name));
}

async function mcpSuccess(name, args) {
  const response = await rpc("tools/call", { name, arguments: args });
  if (response.error || response.result === undefined) {
    throw new Error(`MCP ${name} returned an error`);
  }
  const text = response.result?.content?.[0]?.text;
  if (typeof text !== "string") {
    throw new Error(`MCP ${name} did not return JSON content`);
  }
  return JSON.parse(text);
}

async function assertToolNotFound(name, args, headers) {
  const response = await rpc("tools/call", { name, arguments: args }, headers);
  if (response.error?.code !== -32601 || response.result !== undefined) {
    throw new Error(`hidden tool ${name} was callable: ${JSON.stringify(response)}`);
  }
}

async function assertNotificationIsNotCounted() {
  const response = await fetch(`${userURL}/mcp`, {
    method: "POST",
    headers: { Authorization: `Bearer ${apiKey}`, Accept: "application/json", "Content-Type": "application/json" },
    body: JSON.stringify({ jsonrpc: "2.0", method: "notifications/initialized", params: {} }),
  });
  const body = await response.text();
  if (![200, 202].includes(response.status) || body.length > 0) {
    throw new Error(`tools/call notification returned an unexpected response: ${response.status}`);
  }
}

async function assertSSELookupRejection() {
  const response = await fetch(`${userURL}/mcp`, {
    method: "POST",
    headers: { Authorization: `Bearer ${apiKey}`, Accept: "text/event-stream", "Content-Type": "application/json" },
    body: JSON.stringify({ jsonrpc: "2.0", id: ++rpcID, method: "tools/call", params: { name: "missing-observability-tool", arguments: {} } }),
  });
  const body = await response.text();
  if (response.status !== 200 || !body.includes("event: message") || !body.includes('"code":-32601')) {
    throw new Error(`SSE lookup rejection was not a bounded JSON-RPC error: ${response.status}`);
  }
}

async function assertGETStreamLifecycle() {
  const open = () => fetch(`${userURL}/mcp`, {
    headers: { Authorization: `Bearer ${apiKey}`, Accept: "text/event-stream" },
    signal: AbortSignal.timeout(10_000),
  });
  const ready = ": dense-mem MCP stream ready";
  const heartbeat = ": keepalive";
  const terminal = 'event: done\ndata: {"reason":"max_duration_exceeded"}';
  const first = await open();
  assert.equal(first.status, 200, "authenticated GET must open a stream");
  assert.match(first.headers.get("content-type"), /^text\/event-stream/);
  const firstReader = first.body.getReader();
  try {
    const readFrame = streamFrames(firstReader);
    assert.equal(await readFrame(), ready);
    const saturated = await open();
    await saturated.body?.cancel();
    assert.equal(saturated.status, 429, "the open stream must occupy the sole slot");
  } finally {
    await firstReader.cancel();
  }

  const releasedBy = Date.now() + 2_000;
  let replacement = await open();
  while (replacement.status === 429 && Date.now() < releasedBy) {
    await replacement.body?.cancel();
    await delay(50);
    replacement = await open();
  }
  assert.equal(replacement.status, 200, "disconnect must release the slot before stream timeout");
  const replacementReader = replacement.body.getReader();
  try {
    const readFrame = streamFrames(replacementReader);
    assert.equal(await readFrame(), ready);
    assert.equal(await readFrame(), heartbeat);
    let frame;
    do {
      frame = await readFrame();
    } while (frame === heartbeat);
    assert.equal(frame, terminal);
    assert.equal(await readFrame(), undefined, "the single timeout frame must be followed by EOF");
  } finally {
    await replacementReader.cancel();
  }
}

async function assertConcurrentToolCalls() {
  const results = await Promise.all(Array.from({ length: 4 }, () => rpc("tools/call", {
    name: "recall_memory",
    arguments: { query: "concurrent MCP boundary probe", limit: 1 },
  })));
  if (results.some((result) => result.error || result.result === undefined)) {
    throw new Error("concurrent MCP tool calls returned an error");
  }
}

async function assertUsageMetricDeltas() {
  const before = await usageSnapshot();
  await mcpSuccess("recall_memory", { query: "exact MCP metrics success probe", limit: 1 });
  await assertToolNotFound("missing-exact-metrics-tool", {});
  await assertNotificationIsNotCounted();
  await assertSSELookupRejection();
  await assertConcurrentToolCalls();
  const after = await usageSnapshot();

  assertUsageDelta(before.data?.system, after.data?.system, "system", 8, 7, 2);
  const beforeTeam = (before.data?.teams ?? []).find((item) => item.team_id === teamID);
  const afterTeam = (after.data?.teams ?? []).find((item) => item.team_id === teamID);
  assertUsageDelta(beforeTeam, afterTeam, "team", 8, 7, 2);

  const keyDeltas = (after.data?.keys ?? []).map((item) => {
    const previous = (before.data?.keys ?? []).find((candidate) => candidate.key_id === item.key_id);
    return { item, calls: (item.mcp_tool_calls ?? 0) - (previous?.mcp_tool_calls ?? 0), failures: (item.mcp_tool_failures ?? 0) - (previous?.mcp_tool_failures ?? 0) };
  }).filter((delta) => delta.calls !== 0 || delta.failures !== 0);
  if (keyDeltas.length !== 1 || keyDeltas[0].calls !== 7 || keyDeltas[0].failures !== 2) {
    throw new Error(`MCP key metrics were not isolated to one credential: ${JSON.stringify(keyDeltas)}`);
  }

  const route = (after.data?.routes ?? []).find((item) => item.route === "/mcp" && item.method === "POST" && item.status_class === "2xx");
  const previousRoute = (before.data?.routes ?? []).find((item) => item.route === "/mcp" && item.method === "POST" && item.status_class === "2xx");
  assertUsageDelta(previousRoute, route, "route", 8, 7, 2);
}

async function assertTransportLogOutcomes() {
  const marker = `transport-pre-admission-${randomUUID()}`;
  const unmatchedMarker = `transport-unmatched-${randomUUID()}`;
  const lookupCorrelationID = randomUUID();
  const rejectionCorrelationID = randomUUID();
  const markerFrom = new Date().toISOString();
  await mcpSuccess("recall_memory", { query: `transport-success-${randomUUID()}`, limit: 1 });
  await fetch(`${userURL}/unmatched/${unmatchedMarker}`, { method: "GET" });
  const rejected = await rpc("tools/call", { name: "remember", arguments: { unexpected: marker } }, {
    "X-Correlation-ID": rejectionCorrelationID,
  });
  assert.equal(rejected.error?.code, -32602);
  await assertToolNotFound("missing-transport-failure-tool", {}, {
    Accept: "application/json, text/event-stream",
    "X-Correlation-ID": lookupCorrelationID,
  });
  if (process.env.DENSE_MEM_E2E_SCENARIO === "mcp_transport_cancellation") {
    const fixture = { providerURL: requiredEnv("DENSE_MEM_E2E_PROVIDER_URL").replace(/\/$/, ""), userURL, apiKey, controlJSON, markerFrom };
    await assertIdlePostHeartbeat(fixture, false);
    await assertIdlePostHeartbeat(fixture, true);
    for (const disconnect of [true, false]) {
      const correlationID = await assertIdlePostHeartbeat(fixture, disconnect, { tool: "recall_memory" });
      const window = captureSemanticAssessmentWindow({
        project: requiredEnv("DENSE_MEM_E2E_COMPOSE_PROJECT"), composeFile: requiredEnv("DENSE_MEM_E2E_COMPOSE_FILE"),
        since: markerFrom, directory: `${requiredEnv("DENSE_MEM_E2E_REMEMBER_FAILURE_DIR")}/recall-${correlationID}`,
      });
      const timeline = structuredLogRecords(window).filter(row => row.correlation_id === correlationID && row.msg === "mcp_tool_timing");
      assert.equal(timeline.length, 1);
      assertRecallHeartbeatTiming(timeline[0], disconnect);
      if (disconnect) {
        assert(structuredLogRecords(window).some(row => row.correlation_id === correlationID && row.msg === "http_request" && row.delivery_stage === "disconnect_observed"),
          "correlate the cancelled provider request with its client disconnect");
      }
      const overlap = structuredLogRecords(window).find(row => row.correlation_id === correlationID && row.msg === "recall_overlap");
      assert(overlap && overlap.cancelled === disconnect && Number.isSafeInteger(overlap.join_us) && overlap.join_us >= 0, "missing lexical and embedding join");
    }
    await assertCancelledTransportOutcome(markerFrom);
  }
  if (process.env.DENSE_MEM_E2E_SCENARIO === "mcp_boundaries") {
    const retiredID = randomUUID();
    const retired = await rpc("tools/call", { name: "recall_memory", arguments: { query: marker, valid_at: marker } }, {
      "X-Correlation-ID": retiredID,
    });
    assert.equal(retired.error?.code, -32602);
    assert.equal(retired.error.data.issues[0].code, "valid_at_retired");
    const window = captureSemanticAssessmentWindow({
      project: requiredEnv("DENSE_MEM_E2E_COMPOSE_PROJECT"),
      composeFile: requiredEnv("DENSE_MEM_E2E_COMPOSE_FILE"),
      since: markerFrom,
      directory: `${requiredEnv("DENSE_MEM_E2E_REMEMBER_FAILURE_DIR")}/mcp-validation`,
    });
    const record = structuredLogRecords(window).find((row) => row.msg === "mcp_tool_input_rejected"
      && row.correlation_id === rejectionCorrelationID);
    assert.equal(record?.level, "WARN", "the console log must identify the rejected MCP input");
    assert.equal(record.team_id, teamID);
    assert(record.profile_id, "the console log must identify the authenticated profile");
    assert.equal(record.tool, "remember");
    assert.equal(record.reason_code, "contract_validation_failed");
    const summaries = structuredLogRecords(window).filter(row => row.msg === "mcp_tool_timing");
    assert(!summaries.some(row => row.correlation_id === lookupCorrelationID));
    const rejection = summaries.find(row => row.correlation_id === rejectionCorrelationID);
    assert.equal(rejection.application_outcome, "rpc_error");
    assert(rejection.intervals.some(item => item.stage === "validation" && item.outcome === "error"));
    assert(!rejection.intervals.some(item => item.stage === "invoke"));
    const warning = structuredLogRecords(window).find(row => row.msg === "mcp_tool_input_rejected" && row.correlation_id === retiredID);
    assert.equal(warning?.level, "WARN");
    assert.equal(warning.team_id, teamID);
    assert.equal(warning.profile_id, record.profile_id);
    assert.equal(warning.tool, "recall_memory");
    assert.equal(warning.reason_code, "valid_at_retired");
    assert.equal(warning.remediation, "Remove valid_at. Use known_at only to limit results by when Evidence was recorded.");
    const timing = summaries.find(row => row.correlation_id === retiredID);
    assert.equal(timing.application_outcome, "rpc_error");
    assert(timing.intervals.some(item => item.stage === "validation" && item.outcome === "error"));
    assert(!timing.intervals.some(item => item.stage === "invoke"));
    assert(!window.includes(marker), "console retained rejected input");
    assert(!window.includes(apiKey), "console exposed the authenticated credential");
  }
  let rows = [];
  for (let attempt = 0; attempt < 20; attempt += 1) {
    const page = await controlJSON(`/logs?limit=500&sort=timestamp&direction=desc&from=${encodeURIComponent(markerFrom)}`, { method: "GET" });
    rows = Array.isArray(page.data) ? page.data : [];
    const hasLookupError = rows.some((row) => row?.message === "mcp_tool_outcome"
      && rowCorrelationID(row) === lookupCorrelationID
      && row?.team_id === teamID
      && row?.attrs?.application_outcome === "rpc_error"
      && row?.attrs?.lookup_reason === "tool_not_available");
    const hasSuccess = rows.some((row) => row?.message === "mcp_tool_outcome" && row?.attrs?.application_outcome === "success");
    if (hasLookupError && hasSuccess) break;
    await new Promise((resolve) => setTimeout(resolve, 250));
  }
  const serialized = JSON.stringify(rows);
  if (serialized.includes(marker) || serialized.includes(unmatchedMarker) || serialized.includes("missing-transport-failure-tool")) {
    throw new Error("transport logs retained rejected request content");
  }
  if (!rows.some((row) => row?.message === "mcp_tool_outcome"
    && rowCorrelationID(row) === lookupCorrelationID
    && row?.team_id === teamID
    && row?.attrs?.application_outcome === "rpc_error"
    && row?.attrs?.lookup_reason === "tool_not_available")) {
    throw new Error("persisted missing-tool lookup outcome was missing");
  }
  if (!rows.some((row) => row?.message === "mcp_tool_outcome" && row?.attrs?.application_outcome === "success")) {
    throw new Error("persisted MCP tool success outcome was missing");
  }
}

async function assertCancelledTransportOutcome(markerFrom) {
  const providerURL = requiredEnv("DENSE_MEM_E2E_PROVIDER_URL").replace(/\/$/, "");
  const baseline = await httpJSON(`${providerURL}/health`);
  const baselineEmbeddingCalls = Number(baseline.embedding_calls || 0);
  const correlationID = randomUUID();
  const suffix = `${Date.now()}-${randomUUID()}`;
  const request = cancellableJSONPost(`${userURL}/mcp`, {
    Authorization: `Bearer ${apiKey}`,
    Accept: "application/json",
    "Content-Type": "application/json",
    "MCP-Protocol-Version": "2026-07-28",
    "Mcp-Method": "tools/call",
    "Mcp-Name": "remember",
    "X-Correlation-ID": correlationID,
  }, {
    jsonrpc: "2.0",
    id: ++rpcID,
    method: "tools/call",
    params: {
      name: "remember",
      arguments: {
        target_space: "team_shared",
        evidence: [{
          content: `Dense-Mem stores durable memory in PostgreSQL. [fixture:transport-cancel] [fixture-fault:embedding-cancel] ${suffix}`,
          source_type: "manual",
        }],

        idempotency_key: `mcp-boundaries-transport-cancel-${suffix}`,
      },
      _meta: { "io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientCapabilities": {} },
    },
  });

  let providerObserved = false;
  for (let attempt = 0; attempt < 40; attempt += 1) {
    const health = await httpJSON(`${providerURL}/health`);
    if (Number(health.embedding_calls || 0) > baselineEmbeddingCalls) {
      providerObserved = true;
      break;
    }
    await new Promise((resolve) => setTimeout(resolve, 250));
  }
  if (!providerObserved) throw new Error("cancellation provider fixture did not observe the embedding request");

  request.abort();
  let aborted = true;
  try {
    await request.promise;
  } catch {}
  for (let attempt = 0; attempt < 40; attempt += 1) {
    const page = await controlJSON(`/logs?limit=500&sort=timestamp&direction=desc&from=${encodeURIComponent(markerFrom)}`, { method: "GET" });
    const rows = Array.isArray(page.data) ? page.data : [];
    const correlated = rows.filter((row) => rowCorrelationID(row) === correlationID);
    const applicationOutcome = correlated.some((row) => row?.message === "mcp_tool_outcome" && row?.attrs?.application_outcome === "cancelled");
    const deliveryStage = correlated.some((row) => row?.message === "http_request" && row?.attrs?.delivery_stage === "disconnect_observed");
    if (applicationOutcome && deliveryStage) return;
    await new Promise((resolve) => setTimeout(resolve, 250));
  }
  throw new Error(`canceled MCP transport outcome was missing (client_aborted=${aborted}, provider_observed=${providerObserved})`);
}

function cancellableJSONPost(url, headers, payload) {
  const target = new URL(url);
  const body = JSON.stringify(payload);
  let abort;
  const promise = new Promise((resolve, reject) => {
    const request = httpRequest({
      hostname: target.hostname,
      port: target.port,
      path: `${target.pathname}${target.search}`,
      method: "POST",
      headers,
    }, (response) => {
      response.resume();
      response.on("end", () => resolve(response.statusCode));
    });
    request.on("error", reject);
    abort = () => request.destroy();
    request.end(body);
  });
  return { promise, abort: () => abort?.() };
}

async function usageSnapshot() {
  return controlJSON("/metrics?window_minutes=60", { method: "GET" });
}

function assertUsageDelta(before, after, label, requestDelta, callDelta, failureDelta) {
  if (!before || !after) throw new Error(`${label} usage metrics row is missing`);
  const requests = (after.requests ?? 0) - (before.requests ?? 0);
  const errors = (after.errors ?? 0) - (before.errors ?? 0);
  const calls = (after.mcp_tool_calls ?? 0) - (before.mcp_tool_calls ?? 0);
  const failures = (after.mcp_tool_failures ?? 0) - (before.mcp_tool_failures ?? 0);
  if (requests !== requestDelta || errors !== 0 || calls !== callDelta || failures !== failureDelta) {
    throw new Error(`${label} usage delta mismatch: ${JSON.stringify({ requests, errors, calls, failures })}`);
  }
}

async function rpc(method, params, headers = {}) {
  return httpJSON(`${userURL}/mcp`, {
    method: "POST",
    headers: { Authorization: `Bearer ${apiKey}`, Accept: "application/json", "Content-Type": "application/json", ...headers },
    body: JSON.stringify({ jsonrpc: "2.0", id: ++rpcID, method, params }),
  });
}

async function updateRecallFeedback(enabled) {
  await controlJSON("/config/recall-feedback", {
    method: "PATCH",
    body: JSON.stringify({ items: [
      { key: "RECALL_FEEDBACK_ENABLED", value: String(enabled) },
      { key: "RECALL_FEEDBACK_RETENTION_DAYS", value: "30" },
    ] }),
  });
}

async function controlJSON(path, options) {
  return httpJSON(`${controlURL}/control/api${path}`, {
    ...options,
    headers: { Authorization: `Bearer ${controlToken}`, "Content-Type": "application/json" },
  });
}

function assertHas(names, name, label) {
  if (!names.has(name)) throw new Error(`${label} ${name} is missing`);
}

function assertMissing(names, name, label) {
  if (names.has(name)) throw new Error(`${label} ${name} is exposed`);
}

function requiredEnv(name) {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is required`);
  return value;
}
