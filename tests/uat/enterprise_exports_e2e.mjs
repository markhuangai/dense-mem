#!/usr/bin/env node
import assert from "node:assert/strict";
import { execFile, spawnSync } from "node:child_process";
import { randomUUID, createHash } from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { promisify } from "node:util";
import { assertExportTelemetry } from "./enterprise_export_telemetry.mjs";
import { assertTerminalRememberResult } from "./synchronous_write/surface.mjs";


const required = (name) => { assert.ok(process.env[name], `${name} is required`); return process.env[name]; };
const userURL = required("DENSE_MEM_USER_URL").replace(/\/$/, "");
const controlURL = required("DENSE_MEM_CONTROL_URL").replace(/\/$/, "");
const controlToken = required("DENSE_MEM_CONTROL_TOKEN");
const apiKey = required("DENSE_MEM_E2E_API_KEY");
const teamID = required("DENSE_MEM_E2E_TEAM_ID");
const project = required("DENSE_MEM_E2E_COMPOSE_PROJECT");
assert.match(project, /^densemem-ci-[a-z0-9-]+$/);
const composeFiles = [required("DENSE_MEM_E2E_COMPOSE_FILE"), required("DENSE_MEM_E2E_COMPOSE_OVERLAY_FILE")];
const composeArgs = ["compose", ...composeFiles.flatMap((file) => ["-f", file]), "-p", project];
const docker = (args) => { const result = spawnSync("docker", args, { encoding: "utf8", timeout: 30000, maxBuffer: 8 << 20 }); assert.equal(result.status, 0, `Docker operation ${args[0]} failed`); return result.stdout.trim(); };
const serviceID = (service) => { const value = docker([...composeArgs, "ps", "-q", service]); assert.match(value, /^[a-f0-9]{12,64}$/); return value; };
const collectorID = serviceID("enterprise-collector");
const serverID = serviceID("server");
const postgresID = serviceID("postgres");
const inspected = JSON.parse(docker(["inspect", serverID]))[0];
const canary = "enterprise-export-evidence-content-canary";
const prohibited = [canary, apiKey, controlToken, "private-erasure-", "export-correlation-content-canary"];
let rpcID = 0;
const scan = (raw) => { for (const value of prohibited) assert.ok(!raw.includes(value), "prohibited content reached an external export"); };
async function controlRaw(endpoint, options = {}, token = controlToken) {
  return fetch(`${controlURL}/control/api${endpoint}`, { ...options, headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json", ...options.headers }, signal: options.signal || AbortSignal.timeout(10000) });
}
async function controlJSON(endpoint, options = {}) {
  const response = await controlRaw(endpoint, { ...options, body: options.body ? JSON.stringify(options.body) : undefined });
  assert.ok(response.ok, `control operation failed with HTTP ${response.status}`); return (await response.json()).data;
}
async function tool(name, args, { allowError = false, key = apiKey, signal } = {}) {
  const response = await fetch(`${userURL}/mcp`, { method: "POST", headers: { Authorization: `Bearer ${key}`, Accept: "application/json", "Content-Type": "application/json", "X-Correlation-ID": "export-correlation-content-canary" }, body: JSON.stringify({ jsonrpc: "2.0", id: ++rpcID, method: "tools/call", params: { name, arguments: args } }), signal: signal || AbortSignal.timeout(15000) });
  assert.equal(response.status, 200); const body = await response.json(); assert.ok(!body.error, "MCP returned an unexpected protocol error");
  if (!allowError) assert.ok(body.result && !body.result.isError, "MCP operation failed");
  return body.result.structuredContent;
}
function rememberArguments(label, fault = "") {
  return { target_space: "team_shared", idempotency_key: `exports-${label}`, evidence: [{ content: `Dense-Mem stores durable memory in PostgreSQL. ${canary} ${fault}`, source_type: "manual", source_key: `exports:${label}`, source_revision: "1" }] };
}

for (const endpoint of ["/audit/export", "/diagnostics/bundle"]) {
  for (const token of [apiKey, "revoked-session-canary"]) {
    const denied = await controlRaw(endpoint, {}, token); assert.equal(denied.status, 401); scan(await denied.text());
  }
}
const second = await controlJSON("/teams", { method: "POST", body: { name: "exports-second-team-content-canary" } });
prohibited.push("exports-second-team-content-canary");
const manager = await controlJSON(`/teams/${teamID}/credentials`, { method: "POST", body: { name: "exports-team-manager", role: "manager", scopes: ["read", "write"] } });
prohibited.push(manager.api_key);
for (const endpoint of ["/audit/export", "/diagnostics/bundle"]) assert.equal((await controlRaw(endpoint, {}, manager.api_key)).status, 401);
const seed = rememberArguments("seed");
const remembered = assertTerminalRememberResult(await tool("remember", seed));
assert.equal(remembered.processing_state, "completed");
const evidenceID = remembered.evidence[0].evidence_id;
const foreign = await controlJSON(`/teams/${second.id}/credentials`, { method: "POST", body: { name: "exports-foreign", scopes: ["read", "write"] } });
prohibited.push(foreign.api_key);
const deniedTrace = await tool("trace_memory", { evidence_id: evidenceID }, { key: foreign.api_key, allowError: true });
assert.ok(deniedTrace.code || deniedTrace.errors?.length);
assert.ok(!JSON.stringify(deniedTrace).includes(canary), "foreign-team denial exposed evidence content");

const historicalAudit = ["dream_cycle_completed", "dream_cycle_failed", "dream_cycle_missed"].map((operation) => ({ id: randomUUID(), entityID: randomUUID(), operation }));
assert.match(teamID, /^[0-9a-f-]{36}$/);
sql(`BEGIN; SELECT set_config('app.tx_mode','system',true);
 ${historicalAudit.map((event) => `INSERT INTO audit_log(id,team_id,timestamp,operation,entity_type,entity_id,actor_role,metadata)
 VALUES('${event.id}','${teamID}',now(),'${event.operation}','dream_cycle_run','${event.entityID}','system','{"content":"${canary}"}'::jsonb);`).join("\n")}
 INSERT INTO audit_log(id,team_id,timestamp,operation,entity_type,entity_id,actor_role,metadata)
 VALUES('${randomUUID()}','${teamID}',now(),'dream_cycle_failed-content-canary','dream_cycle_run-content-canary','credential-content-canary','system','{}'::jsonb); COMMIT;`);

let cursor = "";
const events = [];
for (let page = 0; page < 100; page++) {
  const response = await controlRaw(`/audit/export?limit=1${cursor ? `&cursor=${encodeURIComponent(cursor)}` : ""}`);
  assert.equal(response.status, 200); const raw = await response.text(); scan(raw); assert.ok(Buffer.byteLength(raw) <= (1 << 20));
  const lines = raw.trim().split("\n").map(JSON.parse); const checkpoint = lines.at(-1);
  assert.equal(checkpoint.type, "checkpoint"); assert.equal(checkpoint.version, 1); assert.ok(checkpoint.events <= 1);
  for (const event of lines.slice(0, -1)) { assert.equal(event.type, "event"); assert.ok(!Object.hasOwn(event, "metadata")); assert.ok(!Object.hasOwn(event, "after_payload")); events.push(event); }
  cursor = checkpoint.cursor; if (!checkpoint.more) break;
}
assert.equal(new Set(events.map((event) => event.id)).size, events.length);
for (const expected of historicalAudit) {
 const actual = events.find((event) => event.id === expected.id);
 assert(actual, "historical scheduled-Dream event must appear in paginated export");
 assert.equal(actual.operation, expected.operation);
 assert.equal(actual.entity_type, "dream_cycle_run");
 assert.equal(actual.entity_id, expected.entityID);
}
assert(events.some((event) => event.operation === "other" && event.entity_type === "other" && !event.entity_id), "unknown classifications and non-UUID identifiers must remain bounded");
assert.ok(events.some((event) => event.team_id === teamID)); assert.ok(events.some((event) => event.team_id === second.id));
const scoped = await controlRaw(`/audit/export?team_id=${teamID}`); const scopedRaw = await scoped.text(); scan(scopedRaw);
const scopedLines = scopedRaw.trim().split("\n").map(JSON.parse);
assert.ok(scopedLines.slice(0, -1).every((event) => event.team_id === teamID));
assert.equal((await controlRaw(`/audit/export?team_id=${second.id}&cursor=${encodeURIComponent(scopedLines.at(-1).cursor)}`)).status, 422);
assert.equal((await controlRaw("/audit/export?limit=1001")).status, 422);
const cancelled = new AbortController(); const download = controlRaw("/audit/export", { signal: cancelled.signal }); cancelled.abort(); await assert.rejects(download);
assert.equal((await controlRaw("/audit/export")).status, 200);

// The child restarts the server, so the parent must keep processing pooled socket closures.
const erasure = await promisify(execFile)(process.execPath, [new URL("./private_memory_erasure_e2e.mjs", import.meta.url).pathname], { env: process.env, encoding: "utf8", timeout: 300000, maxBuffer: 8 << 20 });
const { restart_to_stop_ms } = JSON.parse(erasure.stdout);
assert(Number.isSafeInteger(restart_to_stop_ms) && restart_to_stop_ms >= 0);
console.log(JSON.stringify({ restart_to_stop_ms }));

// Erasure can interrupt a metric export, so exercise every required dimension in the final server process.
const trace = await tool("trace_memory", { evidence_id: evidenceID }); assert.equal(trace.evidence.evidence_id, evidenceID);
await tool("recall_memory", { query: "Dense-Mem durable memory PostgreSQL" });
await tool("list_evidence", { space: "private", page_size: 1 });
const failed = assertTerminalRememberResult(await tool("remember", rememberArguments("provider-failure", "[fixture-fault:unavailable]"), { allowError: true }));
assert.equal(failed.processing_state, "failed"); assert.ok(failed.errors.length > 0);

function sql(statement) {
  const result = spawnSync("docker", ["exec", "-i", "-e", "PGOPTIONS=-c app.storage_layout=feature-storage-v1 -c app.topic_layout=topic-storage-v1", postgresID, "sh", "-ec", 'exec psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -v ON_ERROR_STOP=1 -At'], { input: statement, encoding: "utf8", timeout: 10000 });
  assert.equal(result.status, 0, "export authorization fixture SQL failed"); return result.stdout.trim();
}
const [providerID, identityID] = sql("BEGIN; SELECT set_config('app.tx_mode','system',true); SELECT provider_id,id FROM sso_identities WHERE active ORDER BY id LIMIT 1; COMMIT;").split("\n").find((line) => /^[0-9a-f-]{36}\|[0-9a-f-]{36}$/.test(line)).split("|");
const group = "enterprise-export-control-admins";
const adminGroup = await controlJSON(`/sso/providers/${providerID}/control-admin-groups`, { method: "POST", body: { group_id: group, group_name: group, enabled: true } });
const sessionToken = `enterprise-export-control-session-${randomUUID()}`;
const managerToken = `enterprise-export-manager-session-${randomUUID()}`;
prohibited.push(sessionToken, managerToken);
const hash = (value) => createHash("sha256").update(value).digest("hex");
sql(`BEGIN; SELECT set_config('app.tx_mode','system',true);
  UPDATE team_memberships SET team_admin=true WHERE actor_identity_id='${identityID}'::uuid;
  INSERT INTO sso_control_sessions(session_hash,identity_id,provider_id,group_ids,csrf_hash,expires_at)
  VALUES ('${hash(sessionToken)}','${identityID}','${providerID}',ARRAY['${group}'],'${hash("csrf")}',now()+interval '1 hour'),
         ('${hash(managerToken)}','${identityID}','${providerID}',ARRAY['ordinary-team-manager'],'${hash("csrf")}',now()+interval '1 hour'); COMMIT;`);
for (const endpoint of ["/audit/export", "/diagnostics/bundle"]) {
  const admin = await controlRaw(endpoint, { headers: { Cookie: `dense_mem_control_session=${sessionToken}` } }, "");
  assert.equal(admin.status, 200); scan(await admin.text());
  assert.equal((await controlRaw(endpoint, { headers: { Cookie: `dense_mem_control_session=${managerToken}` } }, "")).status, 401);
}
await controlJSON(`/sso/providers/${providerID}/control-admin-groups/${adminGroup.id}`, { method: "PATCH", body: { group_id: group, group_name: group, enabled: false } });
for (const endpoint of ["/audit/export", "/diagnostics/bundle"]) assert.equal((await controlRaw(endpoint, { headers: { Cookie: `dense_mem_control_session=${sessionToken}` } }, "")).status, 401);

const temporary = fs.mkdtempSync(path.join(os.tmpdir(), "enterprise-exports-"));
let disabledID = "";
try {
  // Use the second production process below as a startup sweep. The first
  // process remains available to a collector with a saved team checkpoint.
  const [bookmark, missed, survivor] = [randomUUID(), randomUUID(), randomUUID()];
  assert.match(second.id, /^[0-9a-f-]{36}$/);
  const retained = () => sql(`BEGIN; SELECT set_config('app.tx_mode','system',true); SELECT string_agg(id::text, ',' ORDER BY timestamp)
    FROM audit_log WHERE id IN ('${bookmark}','${missed}','${survivor}'); COMMIT;`).split("\n")[2];
  sql(`BEGIN; SELECT set_config('app.tx_mode','system',true);
    INSERT INTO audit_log(id,team_id,timestamp,operation,entity_type,entity_id,actor_role,correlation_id)
    VALUES ('${bookmark}','${second.id}',now()-interval '46 days','CREATE','team','${second.id}','system','retention'),
           ('${missed}','${second.id}',now()-interval '45 days','UPDATE','team','${second.id}','system','retention'),
           ('${survivor}','${second.id}',now()-interval '29 days','UPDATE','team','${second.id}','system','retention');
    COMMIT;`);
  assert.equal(retained(), [bookmark, missed, survivor].join(","));
  async function auditPage(position, limit) {
    const response = await controlRaw(`/audit/export?team_id=${second.id}&limit=${limit}&cursor=${encodeURIComponent(position)}`);
    assert.equal(response.status, 200);
    const raw = await response.text();
    scan(raw);
    const page = raw.trim().split("\n").map(JSON.parse);
    const checkpoint = page.pop();
    assert.equal(checkpoint.type, "checkpoint");
    return { page, checkpoint };
  }
  async function teamPage() {
    const response = await fetch(`${userURL}/ui/api/team/audit-log?limit=100`, {
      headers: { Authorization: `Bearer ${foreign.api_key}` }, signal: AbortSignal.timeout(10000),
    });
    assert.equal(response.status, 200);
    const result = await response.json();
    assert.equal(result.data.length, result.pagination.total);
    assert(result.data.every(event => event.team_id === second.id));
    return result.data.map(event => event.id);
  }
  const beforeIDs = await teamPage();
  assert([bookmark, missed, survivor].every(id => beforeIDs.includes(id)));
  let saved = "";
  let reached = false;
  for (let attempt = 0; attempt < 100 && !reached; attempt++) {
    const { page, checkpoint } = await auditPage(saved, 1);
    saved = checkpoint.cursor;
    reached = page[0]?.id === bookmark;
    if (!reached && !checkpoint.more) await delay(100);
  }
  assert(reached, "collector did not reach the expiring bookmark");

  const disabledName = `${project.slice(0, 46)}-exports-disabled`;
  const environment = inspected.Config.Env.filter((entry) => !/^(OTLP_ENABLED|AUDIT_EXPORT_ENABLED|DIAGNOSTIC_BUNDLE_ENABLED)=/.test(entry));
  environment.push("OTLP_ENABLED=false", "AUDIT_EXPORT_ENABLED=false", "DIAGNOSTIC_BUNDLE_ENABLED=false");
  const labels = Object.fromEntries(Object.entries(inspected.Config.Labels).filter(([name]) => name.startsWith("io.dense-mem.ci.")));
  labels["io.dense-mem.ci.compose-project"] = project;
  disabledID = docker(["create", "--name", disabledName, "--network", `${project}_ci`, ...Object.entries(labels).flatMap(([name, value]) => ["--label", `${name}=${value}`]), ...environment.flatMap((entry) => ["--env", entry]), inspected.Image]);
  docker(["start", disabledID]);
  let ready = false;
  for (let attempt = 0; attempt < 45; attempt++) { try { ready = (await fetch(`http://${disabledName}:8080/ready`, { signal: AbortSignal.timeout(2000) })).ok; } catch {} if (ready) break; await delay(1000); }
  assert.ok(ready, "disabled export instance did not become ready");
  for (const endpoint of ["audit/export", "diagnostics/bundle"]) assert.equal((await fetch(`http://${disabledName}:8090/control/api/${endpoint}`, { headers: { Authorization: `Bearer ${controlToken}` } })).status, 404);
  for (let attempt = 0; attempt < 60 && retained() !== survivor; attempt++) await delay(250);
  assert.equal(retained(), survivor, "startup must purge only the two expired rows with export disabled");
  const afterIDs = await teamPage();
  assert(afterIDs.includes(survivor) && !afterIDs.includes(bookmark) && !afterIDs.includes(missed));
  const resumed = await auditPage(saved, 1000);
  assert.deepEqual(resumed.page.map(event => event.id).filter(id => [bookmark, missed, survivor].includes(id)), [survivor]);
  const before = await controlRaw("/diagnostics/bundle"); const beforeRaw = await before.text(); scan(beforeRaw); const bundle = JSON.parse(beforeRaw);
  assert.equal(bundle.version, 1); assert.ok(bundle.config_presence.audit_export); assert.ok(bundle.exporters.traces.enabled); assert.ok(Buffer.byteLength(beforeRaw) <= (1 << 20));
  async function* collectorSnapshots() {
    const destination = path.join(temporary, "telemetry.json");
    for (let attempt = 0; attempt < 40; attempt++) {
      if (attempt) await delay(2000);
      const copied = spawnSync("docker", ["cp", `${collectorID}:/telemetry.json`, destination], { encoding: "utf8", timeout: 10000 });
      if (copied.status !== 0) continue;
      const payload = fs.readFileSync(destination, "utf8");
      scan(payload);
      yield payload;
    }
  }
  await assertExportTelemetry(collectorSnapshots());
  // Rootless CI lacks a cgroup freezer; stop the Collector process instead.
  docker(["kill", "--signal=SIGSTOP", collectorID]);
  try {
    const start = Date.now();
    await Promise.all(Array.from({ length: 8 }, () => tool("remember", seed)));
    await Promise.all(Array.from({ length: 8 }, () => tool("trace_memory", { evidence_id: evidenceID })));
    assert.ok(Date.now() - start < 10000, "slow Collector blocked memory operations");
    const healthDeadline = Date.now() + 12000;
    let degraded;
    do {
      await delay(500);
      degraded = JSON.parse(await (await controlRaw("/diagnostics/bundle")).text());
      if (degraded.exporters.traces.degraded) break;
    } while (Date.now() < healthDeadline);
    assert.ok(degraded.exporters.traces.degraded); assert.ok(degraded.exporters.traces.failures > 0); assert.ok(degraded.exporters.pending_spans <= 2048);
  } finally { docker(["kill", "--signal=SIGCONT", collectorID]); }
  await tool("trace_memory", { evidence_id: evidenceID });
  const recoveryDeadline = Date.now() + 15000;
  let recovered = false;
  while (Date.now() < recoveryDeadline) {
    const health = JSON.parse(await (await controlRaw("/diagnostics/bundle")).text()).exporters;
    if (!health.traces.degraded && health.pending_spans === 0) { recovered = true; break; }
    await delay(500);
  }
  assert.ok(recovered, "trace export failed to recover after the collector resumed");
} finally {
  if (disabledID) docker(["rm", "--force", disabledID]);
  for (const entry of fs.readdirSync(temporary)) fs.unlinkSync(path.join(temporary, entry));
  fs.rmdirSync(temporary);
}

// Delete only the disposable foreign team. The export must still carry
// the sanitized event and the deletion audit, without either payload.
const retiredEvent = randomUUID();
assert.match(second.id, /^[0-9a-f-]{36}$/);
sql(`BEGIN; SELECT set_config('app.tx_mode','system',true);
 INSERT INTO audit_log(id,team_id,operation,entity_type,entity_id,actor_role,metadata)
 VALUES('${retiredEvent}','${second.id}','DELETE','team','${second.id}','control','{"content":"${canary}"}'); COMMIT;`);
const conflicts = `/teams/${second.id}/evidence-conflicts`;
assert.equal((await controlRaw(conflicts)).status, 200);
assert.equal((await controlJSON(`/teams/${second.id}`, { method: "DELETE" })).status, "deleted");
assert.equal((await controlRaw(conflicts)).status, 404);
const retiredExport = await controlRaw(`/audit/export?team_id=${second.id}`);
assert.equal(retiredExport.status, 200);
const retiredRaw = await retiredExport.text();
scan(retiredRaw);
const retiredEvents = retiredRaw.trim().split("\n").map(JSON.parse).slice(0, -1);
assert.ok(retiredEvents.some((event) => event.id === retiredEvent));
assert.ok(retiredEvents.some((event) => event.id !== retiredEvent && event.entity_type === "team" && event.operation === "DELETE"));
assert.ok(retiredEvents.every((event) => event.team_id === second.id && !Object.hasOwn(event, "metadata")));
const afterDelete = await controlRaw("/diagnostics/bundle");
assert.equal(afterDelete.status, 200);
scan(await afterDelete.text());

console.log(JSON.stringify({ status: "ok", collector_digest: "sha256:39923a8e431bd1f57be82411999d389fcfe40857492e4365456d97a4c1f74be6", static_control_auth: true, ordinary_manager_denied: true, prohibited_content_absent: true, historical_dream_classifications: true, instance_and_team_export: true, cursor_scope_bound: true, bounded_pages: true, cancellation: true, disabled_endpoints: true, collector_outage_nonblocking: true, private_erasure_and_hold_retirement: true }));
