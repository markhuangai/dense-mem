#!/usr/bin/env node

import { randomUUID } from "node:crypto";
import { spawnSync } from "node:child_process";
import { request as httpRequest } from "node:http";
import { request as httpsRequest } from "node:https";
import { fileURLToPath } from "node:url";

const userURL = requiredEnv("DENSE_MEM_USER_URL").replace(/\/$/, "");
const mockURL = requiredEnv("DENSE_MEM_E2E_OAUTH_MOCK_URL").replace(/\/$/, "");
const fixtureToken = requiredEnv("DENSE_MEM_E2E_OAUTH_FIXTURE_TOKEN");
const apiKey = requiredEnv("DENSE_MEM_E2E_API_KEY");
const composeProject = requiredEnv("DENSE_MEM_E2E_COMPOSE_PROJECT");
const composeFile = requiredEnv("DENSE_MEM_E2E_COMPOSE_FILE");
const oauthComposeFile = requiredEnv("DENSE_MEM_E2E_COMPOSE_OVERLAY_FILE");
const logSentinel = `oauth-compat-claim-${randomUUID()}`;
const issuedTokens = [];
const requestTimeoutMs = 30_000;
let rpcID = 0;

const metadataPath = "/.well-known/oauth-protected-resource/mcp";
const productionAPIKeyResponse = await productionMCP(apiKey);
assert(productionAPIKeyResponse.status === 200 && productionAPIKeyResponse.payload.result, "production /mcp stopped accepting API keys");
const correlations = [];
for (const profile of ["entra", "pingone", "generic"]) {
  const token = await issueToken(profile, { claims: { log_sentinel: logSentinel } });
  const response = await productionMCP(token);
  assert(response.status === 401 && response.payload.code === "AUTH_INVALID", "production /mcp accepted a company token");
  assert(!response.body.includes(token) && !response.body.includes(logSentinel), "production /mcp reflected bearer material");
  correlations.push(response.headers["x-correlation-id"]);
  assertNoOAuthMaterialPersisted(token, logSentinel);
}
for (const path of ["/.well-known/oauth-protected-resource", metadataPath]) {
  const response = await requestRaw(`${userURL}${path}`, { method: "GET" });
  assert(response.status === 404, `production exposed dormant OAuth metadata at ${path}`);
}

assertNoOAuthMaterialInLogs(issuedTokens, logSentinel);

console.log(JSON.stringify({
  status: "ok",
  scenario: "oauth_provider_compatibility",
  tested_commit: requiredEnv("DENSE_MEM_E2E_COMMIT_SHA"),
  provider_profiles: 3,
  company_tokens_rejected: true,
  dormant_metadata: true,
  token_and_claim_leak_checks: true,
}, null, 2));

async function productionMCP(token) {
  const response = await requestRaw(`${userURL}/mcp`, {
    method: "POST",
    headers: { Authorization: `Bearer ${token}`, Accept: "application/json", "Content-Type": "application/json" },
    body: JSON.stringify({ jsonrpc: "2.0", id: ++rpcID, method: "tools/list", params: {} }),
  });
  return { ...response, payload: parseJSON(response.body, "production MCP") };
}

async function issueToken(profile, options = {}) {
  const response = await mockJSON("/fixture/token", { profile, ...options });
  if (typeof response.token !== "string" || response.token.split(".").length !== 3) {
    throw new Error("OAuth fixture did not return a JWT");
  }
  issuedTokens.push(response.token);
  return response.token;
}

async function mockJSON(path, body) {
  return expectJSON(`${mockURL}${path}`, {
    method: "POST",
    headers: { Authorization: `Bearer ${fixtureToken}`, Accept: "application/json", "Content-Type": "application/json" },
    body: JSON.stringify(body),
  }, 200);
}

async function expectJSON(url, options, expectedStatus) {
  const response = await requestRaw(url, options);
  if (response.status !== expectedStatus) {
    throw new Error(`OAuth fixture boundary returned HTTP ${response.status}; response body redacted`);
  }
  return parseJSON(response.body, "OAuth fixture boundary");
}

function requestRaw(rawURL, options = {}) {
  const target = new URL(rawURL);
  return new Promise((resolve, reject) => {
    const transport = target.protocol === "https:" ? httpsRequest : httpRequest;
    let deadline;
    const request = transport({
      protocol: target.protocol,
      hostname: target.hostname,
      port: target.port,
      path: `${target.pathname}${target.search}`,
      method: options.method ?? "GET",
      headers: options.headers ?? {},
      timeout: requestTimeoutMs,
      ...(target.protocol === "https:" ? { servername: target.hostname } : {}),
    }, (response) => {
      let body = "";
      response.setEncoding("utf8");
      response.on("data", (chunk) => {
        body += chunk;
        if (body.length > 1024 * 1024) {
          request.destroy(new Error("response exceeded compatibility E2E limit"));
        }
      });
      response.on("end", () => {
        clearTimeout(deadline);
        resolve({ status: response.statusCode ?? 0, headers: response.headers, body });
      });
    });
    request.on("error", (error) => {
      clearTimeout(deadline);
      reject(error);
    });
    request.on("timeout", () => request.destroy(new Error("OAuth compatibility request timed out")));
    deadline = setTimeout(
      () => request.destroy(new Error("OAuth compatibility request deadline exceeded")),
      requestTimeoutMs,
    );
    if (options.body !== undefined) request.write(options.body);
    request.end();
  });
}

function assertNoOAuthMaterialPersisted(token, sentinel) {
  const result = postgresCommand(`
    SELECT count(*)
    FROM (
      SELECT metadata::text AS value FROM audit_log
      UNION ALL SELECT COALESCE(before_payload::text, '') FROM audit_log
      UNION ALL SELECT COALESCE(after_payload::text, '') FROM audit_log
    ) persisted
    WHERE value LIKE '%' || ${sqlLiteral(token)} || '%'
       OR value LIKE '%' || ${sqlLiteral(sentinel)} || '%';
  `);
  if (result.status !== 0 || Number(result.stdout.trim()) !== 0) {
    throw new Error("OAuth bearer or claim material crossed a persistence boundary");
  }
}

function assertNoOAuthMaterialInLogs(tokens, sentinel) {
  const result = spawnSync("docker", [
    "compose", "-p", composeProject, "-f", composeFile, "-f", oauthComposeFile,
    "logs", "--no-color", "server", "oauth-provider-mock",
  ], { cwd: repositoryRoot(), encoding: "utf8", maxBuffer: 20 * 1024 * 1024 });
  if (result.status !== 0) throw new Error("could not inspect OAuth compatibility logs");
  const logs = `${result.stdout}\n${result.stderr}`;
  if (logs.includes(sentinel) || tokens.some((token) => logs.includes(token))) {
    throw new Error("OAuth bearer or claim material crossed a log boundary");
  }
  for (const correlation of correlations) {
    assert(correlation && logs.split("\n").some((line) => line.includes(correlation) && line.includes("unsupported_bearer_format")),
      "missing correlated rejection in production logs");
  }
}

function postgresCommand(sql) {
  return spawnSync("docker", [
    "compose", "-p", composeProject, "-f", composeFile, "exec", "-T", "postgres", "sh", "-ec",
    'psql -X -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -At -c "$1"',
    "oauth-compat-e2e", sql,
  ], { cwd: repositoryRoot(), encoding: "utf8", maxBuffer: 20 * 1024 * 1024 });
}

function parseJSON(raw, label) {
  try {
    return raw ? JSON.parse(raw) : {};
  } catch {
    throw new Error(`${label} returned non-JSON content`);
  }
}

function sqlLiteral(value) {
  return `'${String(value).replaceAll("'", "''")}'`;
}

function repositoryRoot() {
  return fileURLToPath(new URL("../..", import.meta.url));
}

function assert(condition, message) {
  if (!condition) throw new Error(message);
}

function requiredEnv(name) {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is required`);
  return value;
}
