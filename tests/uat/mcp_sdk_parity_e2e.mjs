#!/usr/bin/env node

import { spawnSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import { fileURLToPath } from "node:url";

const root = fileURLToPath(new URL("../..", import.meta.url));
if (process.env.DENSE_MEM_E2E_SDK_PARITY_GO_TESTED !== "1") {
  const result = spawnSync("go", ["test", "./internal/mcp", "-run", "TestConformanceHarness", "-count=1"], { cwd: root, encoding: "utf8", timeout: 300_000 });
  if (result.status !== 0) throw new Error(`MCP SDK parity harness failed: ${result.stderr || "redacted"}`);
}

const userURL = requiredEnv("DENSE_MEM_USER_URL").replace(/\/$/, "");
const apiKey = requiredEnv("DENSE_MEM_E2E_API_KEY");
const serverContainer = dockerOutput(["compose", "-p", requiredEnv("DENSE_MEM_E2E_COMPOSE_PROJECT"),
  "-f", requiredEnv("DENSE_MEM_E2E_COMPOSE_FILE"), "ps", "-q", "server"]);
if (!/^[a-f0-9]{12,64}$/.test(serverContainer)) throw new Error("expected exactly one running Compose server");
const serverImage = dockerOutput(["inspect", "--format", "{{.Image}}", serverContainer]);
if (!/^sha256:[a-f0-9]{64}$/.test(serverImage)) throw new Error("running server image identity missing");
// Official E2E harnesses build this image's label and binary from the same IMAGE_VERSION before promotion.
const expectedBuildVersion = dockerOutput(["image", "inspect", "--format", '{{index .Config.Labels "org.opencontainers.image.version"}}', serverImage]);
if (!/^[a-zA-Z0-9][a-zA-Z0-9._+-]{0,127}$/.test(expectedBuildVersion)) {
  throw new Error("harness image build identity missing or invalid");
}
let rpcID = 0;
for (const version of ["2025-11-25", "2026-07-28"]) {
  const method = version === "2026-07-28" ? "server/discover" : "initialize";
  const headers = { "MCP-Protocol-Version": version };
  if (version === "2026-07-28") headers["Mcp-Method"] = method;
  const negotiated = await rpc(method, initializeParams(version), headers);
  if (negotiated.error || (version === "2026-07-28" ? !negotiated.result?.supportedVersions?.includes(version) : negotiated.result?.protocolVersion !== version)) {
    throw new Error(`live SDK protocol negotiation failed for ${version}`);
  }
  const identity = version === "2026-07-28"
    ? negotiated.result?._meta?.["io.modelcontextprotocol/serverInfo"]
    : negotiated.result?.serverInfo;
  if (identity?.version !== expectedBuildVersion) {
    throw new Error(`live SDK compiled build identity disagrees with harness image label for ${version}`);
  }
  const unauthenticated = await fetch(`${userURL}/mcp`, {
    method: "POST",
    headers: { Accept: "application/json", "Content-Type": "application/json", ...headers },
    body: JSON.stringify({ jsonrpc: "2.0", id: ++rpcID, method, params: initializeParams(version) }),
    signal: AbortSignal.timeout(15_000),
  });
  if (unauthenticated.status !== 401) throw new Error(`unauthenticated SDK discovery must be rejected for ${version}`);
  if (version === "2025-11-25") {
    const capabilities = negotiated.result?.capabilities ?? {};
    if (!capabilities.tools || Object.hasOwn(capabilities, "prompts")) {
      throw new Error("live SDK initialize must advertise tools and no prompts");
    }
  }
  const catalogParams = version === "2026-07-28"
    ? { _meta: { "io.modelcontextprotocol/protocolVersion": version, "io.modelcontextprotocol/clientCapabilities": {} } }
    : {};
  const catalog = await rpc("tools/list", catalogParams, {
    "MCP-Protocol-Version": version,
    ...(version === "2026-07-28" ? { "Mcp-Method": "tools/list" } : {}),
  });
  if (catalog.error || !Array.isArray(catalog.result?.tools)) {
    throw new Error(`live SDK catalog failed for ${version}`);
  }
  const tools = catalog.result.tools;
  if (tools.length !== (tools.some(tool => tool.name === "ingest_session") ? 6 : 5)) throw new Error("unexpected live SDK tool count");
  for (const name of ["remember", "ingest_session", "retract_evidence", "recall_memory", "trace_memory", "list_evidence"]) {
    const tool = tools.find((entry) => entry.name === name);
    if (!tool) {
      if (name === "ingest_session") continue;
      throw new Error(`live SDK catalog missing ${name}`);
    }
    if (name === "recall_memory") {
      const fields = tool.inputSchema.properties;
      if (!Object.hasOwn(fields, "known_at") || Object.hasOwn(fields, "valid_at")) {
        throw new Error("unexpected Recall dates for " + version);
      }
    }
    if (name === "trace_memory") {
      if (stableJSON(tool.annotations) !== stableJSON({ readOnlyHint: true, idempotentHint: false })) {
        throw new Error("live SDK Trace read-only discovery metadata differed");
      }
    } else if (Object.hasOwn(tool, "annotations")) {
      throw new Error(`live SDK must leave ${name} annotations absent`);
    }
  }
}
const retiredPrompt = await rpc("prompts/get", {
  name: "export_memory_as_agent_skill",
  arguments: { query: "review workflows" },
}, { "MCP-Protocol-Version": "2025-11-25" });
if (retiredPrompt.error?.code !== -32602 || retiredPrompt.result) {
  throw new Error("live SDK must reject the retired export_memory_as_agent_skill prompt");
}
const listed = await rpc("tools/list", {}, { "MCP-Protocol-Version": "2025-11-25" });
if (listed.error || !listed.result?.tools?.some((tool) => tool.name === "remember")) {
  throw new Error("live SDK tools/list did not expose the shared registry");
}
const failedTrace = await rpc("tools/call", {
  name: "trace_memory",
  arguments: { evidence_id: randomUUID() },
}, { "MCP-Protocol-Version": "2025-11-25" });
if (failedTrace.error || failedTrace.result?.isError !== true || !failedTrace.result?.structuredContent) {
  throw new Error("live SDK trace failure did not return structured actionable data");
}
const failedTraceText = failedTrace.result.content?.[0]?.text;
if (typeof failedTraceText !== "string" || stableJSON(JSON.parse(failedTraceText)) !== stableJSON(failedTrace.result.structuredContent) ||
    failedTrace.result.structuredContent.reason_code !== "reference_not_found") {
  throw new Error("live SDK trace failure text and structured guidance differed");
}
const bounded = await rpc("tools/call", {
  name: "remember",
  arguments: {},
}, { "MCP-Protocol-Version": "2025-11-25" });
if (!bounded.error || typeof bounded.error.message !== "string" || bounded.error.message.length > 512) {
  throw new Error("live SDK error mapping was not bounded");
}
console.log(JSON.stringify({
  status: "ok",
  scenario: "mcp_sdk_parity",
  tested_commit: requiredEnv("DENSE_MEM_E2E_COMMIT_SHA"),
  shared_registry: true,
  local_differential_harness: true,
  live_public_boundary: true,
  trace_failure_structured: true,
  trace_read_only_hint: true,
  mutating_tools_unmarked: true,
  protocol_2025: true,
  protocol_2026: true,
  compiled_build_identity_matches_harness_image_label: true,
  unauthenticated_discovery_rejected: true,
  bounded_errors: true,
  prompts_retired: true,
}, null, 2));

async function rpc(method, params, headers = {}) {
  const response = await fetch(`${userURL}/mcp`, {
    method: "POST",
    headers: { Authorization: `Bearer ${apiKey}`, Accept: "application/json", "Content-Type": "application/json", ...headers },
    body: JSON.stringify({ jsonrpc: "2.0", id: ++rpcID, method, params }),
  });
  const text = await response.text();
  if (!response.ok) throw new Error(`MCP HTTP ${response.status} response body redacted`);
  return text ? JSON.parse(text) : {};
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

function stableJSON(value) {
  if (Array.isArray(value)) return `[${value.map(stableJSON).join(",")}]`;
  if (value && typeof value === "object") return `{${Object.keys(value).sort().map((key) => `${JSON.stringify(key)}:${stableJSON(value[key])}`).join(",")}}`;
  return JSON.stringify(value);
}

function dockerOutput(args) {
  const result = spawnSync("docker", args, { encoding: "utf8", timeout: 10_000 });
  if (result.status !== 0) throw new Error("running server build identity lookup failed; output redacted");
  return result.stdout.trim();
}
