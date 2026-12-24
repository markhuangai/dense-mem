import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";
import { setTimeout as delay } from "node:timers/promises";
import { assessmentRecords, captureSemanticAssessmentWindow } from "./topic_assessment_diagnostics.mjs";

const controlURL = required("DENSE_MEM_CONTROL_URL");
const userURL = required("DENSE_MEM_USER_URL");
const providerURL = required("DENSE_MEM_E2E_PROVIDER_URL");
const headers = { Authorization: `Bearer ${required("DENSE_MEM_CONTROL_TOKEN")}`, "Content-Type": "application/json" };
const original = await control("/config/topic-maintenance");
const originalGeneral = await control("/config/general");
const teams = [];
const since = new Date().toISOString();
let failure;
try {
  assert.equal((await control("/topic-maintenance/status")).window, undefined, "concurrency acceptance configures the fresh stack before its first window");
  assert.equal(original.effective.context_window_tokens, 0, "a fresh deployment must not invent a model context capacity");
  await control("/config/topic-maintenance", { items: [{ key: "TOPIC_MAINTENANCE_ENABLED", value: "true" }] }, "PATCH");
  const missing = await control("/topic-maintenance/status");
  assert.equal(missing.configuration_error, "configuration_invalid");
  const rejected = await request("/topic-maintenance/runs", { operation_key: randomUUID() });
  assert.equal(rejected.status, 409);
  assert.equal((await control("/topic-maintenance/status")).window, undefined);
  assert.equal((await providerHealth()).active_ontology_requests, 0);
  await control("/topic-maintenance/pause", { operation_key: randomUUID() });
  for (const name of ["parallel", "serial"]) {
    const team = await control("/teams", { name: `ontology-${name}-${randomUUID()}` });
    teams.push(team);
    team.credential = await control(`/teams/${team.id}/credentials`, { name: "concurrency acceptance", scopes: ["read", "write"], rate_limit: 300 });
  }
  const overrides = [{ team_id: teams[0].id, max_concurrency: 2 }];
  // Keep the first frozen window away from a schedule boundary during the shared browser checks.
  await control("/config/general", { items: [{ key: "APP_TIMEZONE", value: "UTC" }] }, "PATCH");
  const fixtureStartTime = new Date().toISOString().slice(11, 16);
  await control("/config/topic-maintenance", { items: [
    { key: "TOPIC_MAINTENANCE_ENABLED", value: "true" }, { key: "TOPIC_MAINTENANCE_CONTEXT_WINDOW_TOKENS", value: "300000" },
    { key: "TOPIC_MAINTENANCE_START_TIME_LOCAL", value: fixtureStartTime },
    { key: "TOPIC_MAINTENANCE_MAX_CONCURRENCY", value: "3" },
    { key: "TOPIC_MAINTENANCE_TEAM_MAX_CONCURRENCY", value: "1" },
    { key: "TOPIC_MAINTENANCE_TEAM_OVERRIDES_JSON", value: JSON.stringify(overrides) },
  ] }, "PATCH");
  await control("/config/topic-maintenance", { items: [{ key: "TOPIC_MAINTENANCE_ENABLED", value: "false" }] }, "PATCH");
  for (const [teamIndex, team] of teams.entries()) {
    for (let index = 0; index < (teamIndex === 0 ? 25 : 3); index++) await remember(team.credential.api_key, `Atlas uses PostgreSQL. Concurrency sample ${teamIndex}-${index}.`);
  }
  await control("/config/topic-maintenance", { items: [{ key: "TOPIC_MAINTENANCE_ENABLED", value: "true" }] }, "PATCH");
  const canonicalBefore = canonical();
  await fixture("hold");
  await control("/topic-maintenance/resume", { operation_key: randomUUID() });
  const { health, running } = await until(async () => {
    const health = await providerHealth();
    const running = JSON.parse(query(`SELECT COALESCE(jsonb_agg(jsonb_build_object('team',batch.team_id,'sources',batch.sources,
      'admitted',EXISTS(SELECT 1 FROM topic_maintenance_attempts AS attempt WHERE attempt.batch_id=batch.batch_id AND attempt.reconciled_at IS NULL))),'[]')
      FROM topic_maintenance_batches AS batch WHERE batch.status='running' AND batch.lease_until>clock_timestamp()`));
    const parallel = running.filter((batch) => batch.team === teams[0].id && batch.admitted).length;
    const serial = running.filter((batch) => batch.team === teams[1].id && batch.admitted).length;
    return health.active_ontology_requests >= 3 && running.length === 3 && parallel === 2 && serial === 1 ? { health, running } : null;
  }, 90000, "three admitted batches did not overlap under the configured caps");
  assert(health.max_active_ontology_requests >= 3);
  const fixtureWindow = (await control("/topic-maintenance/status")).window;
  assert.equal(fixtureWindow.policy.timezone, "UTC");
  assert.equal(fixtureWindow.policy.start_time_local, fixtureStartTime);
  assert(Date.parse(fixtureWindow.ends_at) - Date.now() > 60 * 60 * 1000, "fixture window must outlast the shared browser checks");
  assert.equal(running.filter((batch) => batch.team === teams[0].id).length, 2, "one team must have two simultaneous provider batches");
  assert.equal(running.filter((batch) => batch.team === teams[1].id).length, 1, "the inherited serial cap must retain another team's slot");
  const owned = running.flatMap((batch) => batch.sources.map((source) => `${batch.team}:${source.kind}:${source.id}`));
  assert.equal(new Set(owned).size, owned.length, "live batches must have disjoint stable source identities");
  const before = await control("/topic-maintenance/status");
  await control("/config/topic-maintenance", { items: [{ key: "TOPIC_MAINTENANCE_TEAM_OVERRIDES_JSON", value: JSON.stringify([{ team_id: teams[0].id, max_concurrency: 1 }]) }] }, "PATCH");
  const pending = await control("/topic-maintenance/status");
  assert.deepEqual(pending.window.policy, before.window.policy, "saving a limit must not rewrite active window policy");
  assert.equal(pending.pending_policy.team_concurrency_overrides[0].max_concurrency, 1);
  for (const raw of ["null", JSON.stringify([{ team_id: teams[0].id, max_concurrency: 9 }]), JSON.stringify([...overrides, ...overrides])]) {
    const rejected = await request("/config/topic-maintenance", { items: [{ key: "TOPIC_MAINTENANCE_TEAM_OVERRIDES_JSON", value: raw }] }, "PATCH");
    assert.equal(rejected.status, 422);
  }
  const denied = await fetch(`${controlURL}/control/api/config/topic-maintenance`, { method: "PATCH", headers: { ...headers, Authorization: `Bearer ${teams[0].credential.api_key}` }, body: JSON.stringify({ items: [{ key: "TOPIC_MAINTENANCE_TEAM_MAX_CONCURRENCY", value: "8" }] }) });
  assert.equal(denied.status, 401);
  await control("/topic-maintenance/pause", { operation_key: randomUUID() });
  await fixture("normal");
  await until(async () => Number(query(`SELECT count(*) FROM topic_maintenance_batches WHERE status='running' AND lease_until>clock_timestamp()`)) === 0, 90000, "pause failed to drain admitted batches");
  assert.deepEqual(canonical(), canonicalBefore, "parallel ontology must preserve canonical Knowledge");
  const stopped = await providerHealth();
  const pendingWork = await control("/topic-maintenance/work?state=pending&limit=1");
  assert(pendingWork.items.length <= 1);
  for (const item of pendingWork.items) assert.equal(item.blocker, "maintenance_paused");
  await delay(1000);
  assert.equal((await providerHealth()).assessment_calls, stopped.assessment_calls, "pause admitted another provider request");
  await control("/config/topic-maintenance", { items: [{ key: "TOPIC_MAINTENANCE_ENABLED", value: "false" }] }, "PATCH");
  await control("/topic-maintenance/resume", { operation_key: randomUUID() });
  assert.equal((await request("/topic-maintenance/runs", { operation_key: randomUUID() })).status, 409);
  console.log(JSON.stringify({ scenario: "ontology_concurrency", status: "ok", same_team_parallel_batches: 2, inherited_team_limit: 1, global_limit: 3, exclusive_sources: true, pending_policy_preserved: true, canonical_preserved: true, pause_drained: true }));
} catch (error) {
  failure = error;
  try {
    const window = captureSemanticAssessmentWindow({ project: required("DENSE_MEM_E2E_COMPOSE_PROJECT"), composeFile: required("DENSE_MEM_E2E_COMPOSE_FILE"), since,
      directory: `${process.env.DENSE_MEM_E2E_REMEMBER_FAILURE_DIR || "/tmp/dense-mem-remember-failures"}/ontology-concurrency` });
    for (const record of assessmentRecords(window).filter((record) => teams.some((team) => record.team_id === team.id))) {
      console.log(`topic_semantic_diagnostic_record ${JSON.stringify(record)}`);
    }
  } catch (captureError) { failure = new AggregateError([error, captureError], "ontology concurrency failure capture is incomplete"); }
}
finally {
  const failures = failure ? [failure] : [];
  for (const action of [
    () => control("/topic-maintenance/pause", { operation_key: randomUUID() }),
    () => fixture("normal"),
    ...teams.map((team) => () => control(`/teams/${team.id}`, undefined, "DELETE")),
    () => control("/config/topic-maintenance", { items: original.items.map(({ key, value }) => ({ key, value })) }, "PATCH"),
    async () => {
      const restored = await control("/config/general", { items: originalGeneral.items.map(({ key, value }) => ({ key, value })) }, "PATCH");
      assert.equal(restored.effective.timezone, originalGeneral.effective.timezone);
    },
    () => control("/topic-maintenance/resume", { operation_key: randomUUID() }),
  ]) { try { await action(); } catch (error) { failures.push(error); } }
  if (failures.length) throw new AggregateError(failures, "ontology concurrency acceptance or cleanup failed");
}

function required(name) { assert(process.env[name], `${name} is required`); return process.env[name].replace(/\/$/, ""); }
function request(path, body, method = body ? "POST" : "GET") { return fetch(`${controlURL}/control/api${path}`, { method, headers, ...(body ? { body: JSON.stringify(body) } : {}) }); }
async function control(path, body, method) { const response = await request(path, body, method); assert(response.ok, `${path}: ${response.status}`); return response.status === 204 ? {} : (await response.json()).data; }
async function fixture(mode) { const response = await fetch(`${providerURL}/ontology-fixture`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ mode }) }); assert.equal(response.status, 200); }
async function providerHealth() { const response = await fetch(`${providerURL}/health`); assert.equal(response.status, 200); return response.json(); }
async function until(probe, milliseconds, message) { const deadline = Date.now() + milliseconds; while (Date.now() < deadline) { const result = await probe(); if (result) return result; await delay(100); } assert.fail(message); }
async function remember(key, content) {
  const body = JSON.stringify({ jsonrpc: "2.0", id: randomUUID(), method: "tools/call", params: { name: "remember", arguments: { target_space: "team_shared", idempotency_key: randomUUID(), evidence: [{ content, force_insert: true, source: "ontology-concurrency", source_type: "document", source_group: randomUUID() }] } } });
  for (let attempt = 0; attempt < 2; attempt++) {
    const response = await fetch(`${userURL}/mcp`, { method: "POST", headers: { Authorization: `Bearer ${key}`, Accept: "application/json", "Content-Type": "application/json" }, body });
    assert.equal(response.status, 200);
    const rpc = await response.json();
    assert(!rpc.error && rpc.result?.content?.[0]?.text, `Remember returned an invalid fixture result: ${JSON.stringify(rpc.error ?? rpc.result)}`);
    const terminal = JSON.parse(rpc.result.content[0].text);
    if (attempt === 0 && terminal.processing_state === "failed" && terminal.errors?.length > 0 && terminal.errors.every((error) => error.code === "request_timeout" && error.retryable && error.next_action === "retry_same_request")) {
      console.warn("ontology concurrency fixture: retrying the same Remember request once after a retryable timeout");
      await delay(1000);
      continue;
    }
    assert.notEqual(rpc.result.isError, true, `Remember rejected the concurrency fixture: ${JSON.stringify(terminal)}`);
    assert.equal(terminal.processing_state, "completed");
    return;
  }
}
function query(sql) {
  const scoped = ["BEGIN", "SET LOCAL app.tx_mode='system'", sql, "COMMIT"].join(";\n");
  const result = spawnSync("docker", ["compose", "-p", required("DENSE_MEM_E2E_COMPOSE_PROJECT"), "-f", required("DENSE_MEM_E2E_COMPOSE_FILE"), "exec", "-T", "-e", "PGOPTIONS=-c app.storage_layout=feature-storage-v1 -c app.topic_layout=topic-storage-v1", "postgres", "sh", "-ec", 'psql -q -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -At -c "$1"', "ontology-concurrency-e2e", scoped], { cwd: fileURLToPath(new URL("../..", import.meta.url)), encoding: "utf8" });
  assert.equal(result.status, 0, result.stderr);
  return result.stdout.trim();
}
function canonical() {
  return Object.fromEntries(["evidence_fragments", "evidence_occurrences", "evidence_sources", "evidence_source_revisions", "evidence_lifecycle_events", "evidence_quarantines"].map((table) => [table, query(`SELECT md5(COALESCE(jsonb_agg(to_jsonb(row) ORDER BY to_jsonb(row)::text)::text,'[]')) FROM ${table} AS row WHERE team_id IN (${teams.map((team) => `'${team.id}'::uuid`).join(",")})`)]));
}
