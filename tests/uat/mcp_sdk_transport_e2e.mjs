#!/usr/bin/env node

const userURL = requiredEnv("DENSE_MEM_USER_URL").replace(/\/$/, "");
const apiKey = requiredEnv("DENSE_MEM_E2E_API_KEY");
let rpcID = 0;

for (const version of ["2025-11-25", "2026-07-28"]) {
  const method = version === "2026-07-28" ? "server/discover" : "initialize";
  const headers = { "MCP-Protocol-Version": version };
  if (version === "2026-07-28") headers["Mcp-Method"] = method;
  const negotiated = await rpc(method, initializeParams(version), headers);
  if (negotiated.error || (version === "2026-07-28" ? !negotiated.result?.supportedVersions?.includes(version) : negotiated.result?.protocolVersion !== version)) {
    throw new Error(`${version} protocol negotiation failed`);
  }
}
const list = await rpc("tools/list", {}, { "MCP-Protocol-Version": "2025-11-25" });
if (list.error || !list.result?.tools?.some((tool) => tool.name === "remember")) {
  throw new Error("SDK tools/list did not expose the shared registry");
}
const unknownVersion = await rawRPC("initialize", { protocolVersion: "2099-01-01" }, { "MCP-Protocol-Version": "2099-01-01" });
if (unknownVersion.status !== 400) throw new Error("unknown protocol version was not rejected");
const future = "2099-01-01";
for (const method of ["server/discover", "tools/list", "tools/call"]) {
  const params = { _meta: { "io.modelcontextprotocol/protocolVersion": future, "io.modelcontextprotocol/clientCapabilities": {} } };
  const headers = { Accept: "application/json, text/event-stream", "MCP-Protocol-Version": future, "Mcp-Method": method };
  if (method === "tools/call") {
    params.name = "missing_tool";
    params.arguments = {};
    headers["Mcp-Name"] = params.name;
  }
  const rejected = await rawRPC(method, params, headers);
  if (rejected.status !== 400 || rejected.contentType !== "application/json") throw new Error(`${method} did not return a JSON negotiation error`);
  const reply = JSON.parse(rejected.body);
  const supported = reply.error?.data?.supported;
  if (reply.id !== rpcID || reply.error?.code !== -32022 || reply.error?.data?.requested !== future ||
      !Array.isArray(supported) || !supported.includes("2026-07-28") || !supported.includes("2025-11-25")) {
    throw new Error(`${method} did not advertise a compatible version for retry`);
  }
  if (method === "server/discover") {
    const version = supported.find((item) => item === "2026-07-28");
    const retry = await rpc(method, initializeParams(version), { "MCP-Protocol-Version": version, "Mcp-Method": method });
    if (!retry.result?.supportedVersions?.includes(version)) throw new Error("modern discovery retry failed");
  }
}
const invalidContent = await rawRPC("tools/list", {}, { "MCP-Protocol-Version": "2025-11-25", "Content-Type": "text/plain" });
if (![400, 415].includes(invalidContent.status)) throw new Error("invalid content type was not rejected");
const invalidNotificationContent = await rawNotification("tools/list", {}, { "MCP-Protocol-Version": "2025-11-25", "Content-Type": "text/plain" });
if (![400, 415].includes(invalidNotificationContent.status)) throw new Error("invalid notification content type was not rejected");
const initializedNotification = await rawNotification("notifications/initialized", {}, { "MCP-Protocol-Version": "2025-11-25", Accept: "text/event-stream" });
if (initializedNotification.status !== 202 || initializedNotification.body !== "") throw new Error("initialized notification returned a response");

for (const path of ["/mcp", "/mcp/c/stream-check"]) {
  const stream = await fetch(`${userURL}${path}`, {
    method: "POST",
    signal: AbortSignal.timeout(10000),
    headers: { Authorization: `Bearer ${apiKey}`, Accept: "text/event-stream", "Content-Type": "application/json", "MCP-Protocol-Version": "2025-11-25" },
    body: JSON.stringify({ jsonrpc: "2.0", id: ++rpcID, method: "tools/list", params: {} }),
  });
  requireStreamHeaders(stream);
  if (!(await stream.text()).includes("event: message\n")) throw new Error("POST stream did not return an MCP frame");

  const abort = new AbortController();
  const timeout = setTimeout(() => abort.abort(), 10000);
  let reader;
  try {
    const stream = await fetch(`${userURL}${path}`, {
      signal: abort.signal,
      headers: { Authorization: `Bearer ${apiKey}`, Accept: "text/event-stream" },
    });
    requireStreamHeaders(stream);
    reader = stream.body.getReader();
    const decoder = new TextDecoder();
    let ready = "";
    while (!ready.includes("\n\n")) {
      const chunk = await reader.read();
      if (chunk.done) throw new Error("GET stream ended before the ready frame");
      ready += decoder.decode(chunk.value, { stream: true });
      if (ready.length > 4096) throw new Error("GET ready frame exceeded its bound");
    }
    if (!ready.includes(": dense-mem MCP stream ready")) throw new Error("GET ready frame missing");
  } finally {
    try {
      if (reader) await reader.cancel();
    } finally {
      abort.abort();
      clearTimeout(timeout);
    }
  }
}

for (const method of ["GET", "POST"]) {
  for (const headers of [{}, { Authorization: `Bearer ${apiKey}` }]) {
    const response = await fetch(`${userURL}/teams/${requiredEnv("DENSE_MEM_E2E_TEAM_ID")}/mcp`, { method, headers, redirect: "manual" });
    if (response.status !== 404 || response.headers.has("location") || response.headers.has("www-authenticate")) {
      throw new Error("Retired MCP team route still responds");
    }
  }
}

const controller = new AbortController();
const pending = fetch(`${userURL}/mcp`, {
  method: "POST",
  signal: controller.signal,
  headers: { Authorization: `Bearer ${apiKey}`, "Content-Type": "application/json", Accept: "application/json", "MCP-Protocol-Version": "2025-11-25" },
  body: JSON.stringify({ jsonrpc: "2.0", id: ++rpcID, method: "tools/list", params: {} }),
});
controller.abort();
let cancellationObserved = false;
try {
  await pending;
} catch (error) {
  if (error.name !== "AbortError") throw error;
  cancellationObserved = true;
}
if (!cancellationObserved) throw new Error("client cancellation was not observed");
console.log(JSON.stringify({
  status: "ok",
  scenario: "mcp_sdk_transport",
  tested_commit: requiredEnv("DENSE_MEM_E2E_COMMIT_SHA"),
  protocol_2025: true,
  protocol_2026: true,
  unknown_version_rejected: true,
  modern_negotiation_retry: true,
  malformed_content_rejected: true,
  notification_response_suppressed: true,
  cancellation_observed: cancellationObserved,
  event_stream_proxy_buffering_disabled: true,
  get_ready_before_completion: true,
  non_stream_proxy_buffering_unchanged: true,
}, null, 2));

async function rpc(method, params, headers) {
  const response = await rawRPC(method, params, headers);
  if (!response.body) return {};
  return JSON.parse(response.body);
}

async function rawRPC(method, params, headers = {}) {
  const response = await fetch(`${userURL}/mcp`, {
    method: "POST",
    headers: { Authorization: `Bearer ${apiKey}`, Accept: "application/json", "Content-Type": "application/json", ...headers },
    body: JSON.stringify({ jsonrpc: "2.0", id: ++rpcID, method, params }),
  });
  if (response.headers.has("X-Accel-Buffering")) throw new Error("non-stream RPC changed proxy buffering");
  return { status: response.status, contentType: response.headers.get("Content-Type")?.split(";")[0], body: await response.text() };
}

async function rawNotification(method, params, headers = {}) {
  const response = await fetch(`${userURL}/mcp`, {
    method: "POST",
    headers: { Authorization: `Bearer ${apiKey}`, Accept: "application/json", "Content-Type": "application/json", ...headers },
    body: JSON.stringify({ jsonrpc: "2.0", method, params }),
  });
  if (response.headers.has("X-Accel-Buffering")) throw new Error("notification changed proxy buffering");
  return { status: response.status, body: await response.text() };
}

function requireStreamHeaders(response) {
  if (response.status !== 200 || response.headers.get("Content-Type")?.split(";")[0] !== "text/event-stream") throw new Error("expected successful MCP event stream");
  if (response.headers.get("X-Accel-Buffering") !== "no") throw new Error("MCP event stream did not disable proxy buffering");
}

function requiredEnv(name) {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is required`);
  return value;
}

function initializeParams(version) {
  if (version === "2026-07-28") return { protocolVersion: version, _meta: { "io.modelcontextprotocol/protocolVersion": version, "io.modelcontextprotocol/clientCapabilities": {} } };
  return { protocolVersion: version };
}
