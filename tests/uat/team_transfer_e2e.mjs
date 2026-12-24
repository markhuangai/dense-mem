import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import { execFileSync, spawnSync } from "node:child_process";
import { readFile, writeFile, unlink } from "node:fs/promises";

const aURL = required("DENSE_MEM_USER_URL");
const aControl = required("DENSE_MEM_CONTROL_URL");
const bURL = required("DENSE_MEM_E2E_TRANSFER_B_USER_URL");
const bControl = required("DENSE_MEM_E2E_TRANSFER_B_CONTROL_URL");
const aToken = required("DENSE_MEM_CONTROL_TOKEN");
const bToken = required("DENSE_MEM_E2E_TRANSFER_B_CONTROL_TOKEN");
const project = required("DENSE_MEM_E2E_COMPOSE_PROJECT");
const privatePath = "/results/team-transfer-private.json";
const traceOptions = { include_evidence_content: true, max_fragment_content_runes: 16384 };
const publicBase = (base) => base === aURL ? "https://transfer-a.example.test" : "https://transfer-b.example.test";
assert.match(project, /^[a-z0-9][a-z0-9_-]+$/);

if (process.argv[2] === "verify") await verify();
else if (process.argv[2] === "diagnose") await diagnose();
else await prepare();

async function prepare() {
  verifyIsolation();
  const fixtures = {};
  const hidden = await control(aControl, aToken, "/teams", { name: `Transfer unauthorized ${randomUUID()}` });
  const previewExtra = await control(aControl, aToken, "/teams", { name: `Transfer preview choice ${randomUUID()}` });
  for (const mode of ["chromium", "mobile"]) {
    const name = `Transfer research ${mode} ${randomUUID()}`;
    const team = await control(aControl, aToken, "/teams", { name, description: "Complete production-entry transfer fixture" });
    const existing = await control(bControl, bToken, "/teams", { name, description: "Existing team must remain separate" });
    const ownerA = await credential(aControl, aToken, team.id, "Owner A", ["read", "write"]);
    const ownerB = await credential(aControl, aToken, team.id, "Owner B", ["read"], "member");
    const expired = await control(aControl, aToken, `/teams/${team.id}/credentials`, { name: "Expired credential",
      role: "member", scopes: ["read"], rate_limit: 123, expires_at: new Date(Date.now() - 3600000).toISOString() });
    const unrelated = await credential(aControl, aToken, hidden.id, `Unrelated ${mode}`, ["read", "write"]);
    const existingKey = await credential(bControl, bToken, existing.id, `Existing ${mode}`, ["read", "write"]);
    const retired = await credential(aControl, aToken, team.id, "Revoked credential", ["read", "write"]);
    await control(aControl, aToken, `/teams/${team.id}/credentials/${retired.credential.id}`, undefined, "DELETE");
    const records = [];
    for (let index = 0; index < 28; index += 1) {
      const actor = index % 2 ? ownerA : ownerB;
      const sentinel = `Transfer journal ${mode} ${index} ${randomUUID()}`;
      const content = `${sentinel}\n${"fixture ".repeat(1800)}${"é文🧭 ".repeat(40)}`;
      const input = { target_space: "private", idempotency_key: `transfer-${randomUUID()}`, evidence: [{ content, source_type: "manual" }] };
      const result = await tool(aURL, actor.api_key, "remember", input);
      assert.equal(result.processing_state, "completed", "fixture Remember did not publish synchronously");
      const evidenceID = result.evidence?.[0]?.evidence_id;
      assert(evidenceID, "fixture Remember omitted its Evidence ID");
      const trace = await tool(aURL, actor.api_key, "trace_memory", { evidence_id: evidenceID, ...traceOptions });
      assert(trace.evidence?.content === content, "fixture trace did not preserve exact Unicode content");
      records.push({ evidence_id: evidenceID, owner: index % 2 ? "a" : "b", input, trace, sentinel });
    }
    const sharedInput = { target_space: "team_shared", idempotency_key: `transfer-shared-${randomUUID()}`, evidence: [{ content: `Shared transfer history ${randomUUID()}.`, source_type: "manual" }] };
    const policy = await control(aControl, aToken, "/config/topic-maintenance");
    await control(aControl, aToken, "/topic-maintenance/pause", { operation_key: randomUUID() });
    let shared;
    try {
      await enableTopics(aControl, aToken);
      shared = await tool(aURL, ownerA.api_key, "remember", sharedInput);
    } finally {
      await control(aControl, aToken, "/config/topic-maintenance", { items: policy.items.map(({ key, value }) => ({ key, value })) }, "PATCH");
      await control(aControl, aToken, "/topic-maintenance/resume", { operation_key: randomUUID() });
    }
    const assignment = assignmentState("postgres", team.id, shared.evidence[0].evidence_id);
    assert(assignment.fingerprint && assignment.count === 1, "foreground assignment must be present before transfer");
    const sessionInput = { idempotency_key: randomUUID(), framework: "generic", app_name: "transfer-e2e", user_id: `transfer-${mode}`, session_id: randomUUID(), events: [{ event_id: "original", text: "Ari uses Go. café 🧭", occurred_at: "2026-10-10T12:00:00Z" }] };
    const session = await tool(aURL, ownerA.api_key, "ingest_session", sessionInput);
    assert.equal(session.processing_state, "completed");
    const data = { team, existing, ownerA, ownerB, unrelated, existingKey, retired, expired, records, sharedInput, shared, assignment, sessionInput, session, destinationName: `${name} imported` };
    if (mode === "chromium") {
      data.sso = await seedSSO(team.id, existing.id);
      data.erasure = await privateRecord(team, "Post-transfer erasure");
      const disposable = await control(aControl, aToken, "/teams", { name: `Cancelled move ${randomUUID()}` });
      data.cancel = await privateRecord(disposable, "Aborted staging");
      markVectorsMissing(disposable.id, data.cancel.evidenceID);
    } else {
      markVectorsMissing(team.id, records[0].evidence_id, shared.evidence[0].evidence_id);
    }
    fixtures[mode] = data;
  }
  const settings = await control(bControl, bToken, "/config/general");
  const fixture = { fixtures, hidden, previewExtra, settings, source_base: required("DENSE_MEM_E2E_TRANSFER_SOURCE_BASE") };
  await writeFile(privatePath, JSON.stringify(fixture), { mode: 0o600 });
  process.stdout.write(JSON.stringify({ event: "team_transfer_fixture_prepared", projects: Object.keys(fixtures), isolated_transport: true }) + "\n");
}

async function diagnose() {
  const fixture = JSON.parse(await readFile(privatePath, "utf8"));
  const forbidden = [aToken, bToken, "entra-mock-access-token", "entra-claims-fixture-secret"];
  for (const data of Object.values(fixture.fixtures)) {
    forbidden.push(data.ownerA.api_key, data.ownerB.api_key, data.retired.api_key, data.expired.api_key, data.unrelated.api_key, data.existingKey.api_key,
      data.sharedInput.evidence[0].content, ...data.records.flatMap((record) => [record.sentinel, record.input.evidence[0].content]),
      ...data.sessionInput.events.map((event) => event.text));
    if (data.sso) forbidden.push(data.sso.sourceSession.split("=")[1]);
    for (const record of [data.erasure, data.cancel]) if (record) forbidden.push(record.api_key, record.content);
  }
  for (const host of ["server", "server-b"]) {
    const failures = parseEvents(dockerLogs(host)).filter((event) =>
      (["ERROR", "WARN"].includes(event.level) && String(event.event).startsWith("transfer_")) ||
      (event.level === "ERROR" && event.event === "postgres query" && ["42501", "P0001"].includes(event.db_sqlstate)));
    for (const event of failures.slice(-32)) {
      const diagnostic = { event: "team_transfer_failure_diagnosis", host, time: event.time, job_id: event.job_id,
        stage: event.event, phase: event.phase, reason: event.reason, cause_class: event.cause_class, operation: event.operation,
        expected_phase: event.expected_phase, observed_phase: event.observed_phase, peer_http_status: event.peer_http_status, next_action: event.next_action,
        sqlstate: event.db_sqlstate, table: event.table, error: String(event.error ?? "") };
      const encoded = JSON.stringify(diagnostic);
      assert(!forbidden.filter(Boolean).some((value) => encoded.includes(value)), "private transfer diagnosis contains protected fixture content");
      assert(!/(?:prepared_receipt|envelope|ciphertext|key_hash|key_prefix|signing_key|encryption_key)/i.test(encoded), "private transfer diagnosis contains protected transfer material");
      diagnostic.error = diagnostic.error.slice(0, 512);
      process.stdout.write(JSON.stringify(diagnostic) + "\n");
    }
    process.stdout.write(JSON.stringify({ event: "team_transfer_failure_capture", host, failures: failures.length, emitted: Math.min(failures.length, 32) }) + "\n");
  }
}

async function verify() {
  const fixture = JSON.parse(await readFile(privatePath, "utf8"));
  try {
    for (const [mode, data] of Object.entries(fixture.fixtures)) {
      const imported = assignmentState("postgres-b", data.team.id, data.shared.evidence[0].evidence_id);
      assert.equal(imported.count, data.assignment.count, "assignment history changed before destination maintenance");
      assert.equal(imported.fingerprint, data.assignment.fingerprint, "import changed the foreground assignment fingerprint");
      const localFailures = await control(bControl, bToken, "/topic-maintenance/work?state=failed");
      assert(!localFailures.items.some(item => item.team_id === data.team.id && item.run_id), "imported history must not expose a source maintenance run");
      const bTeams = await control(bControl, bToken, "/teams?limit=100&offset=0");
      assert(bTeams.some((team) => team.id === data.team.id && team.name === data.destinationName), "imported team is missing or was merged by display name");
      assert(bTeams.some((team) => team.id === data.existing.id && team.name === data.existing.name), "existing destination team was altered");
      const credentials = await control(bControl, bToken, `/teams/${data.team.id}/credentials?limit=100&offset=0`);
      for (const { credential: before } of [data.ownerA, data.ownerB, data.expired]) {
        const after = credentials.find((item) => item.id === before.id);
        assert(after && ["team_id", "role", "scopes", "rate_limit", "expires_at", "memory_access"].every((field) =>
          JSON.stringify(after[field]) === JSON.stringify(before[field])), "credential identity, grants, limits, private capabilities or expiry changed");
      }
      assert(await deniedTool(bURL, data.ownerB.api_key, "remember", { ...privateInput("Read-only grants must not expand"), target_space: "team_shared" }),
        "read-only member gained shared write access");
      for (const record of data.records) {
        const owner = record.owner === "a" ? data.ownerA : data.ownerB;
        const other = record.owner === "a" ? data.ownerB : data.ownerA;
        const traced = await tool(bURL, owner.api_key, "trace_memory", { evidence_id: record.evidence_id, ...traceOptions });
        assert(traced.evidence?.content === record.trace.evidence.content, "transfer changed exact Evidence content");
        assert(JSON.stringify(traced.occurrences) === JSON.stringify(record.trace.occurrences), "transfer changed original occurrence spans or provenance");
        assert(await deniedTool(bURL, other.api_key, "trace_memory", { evidence_id: record.evidence_id }), "foreign private owner gained trace access");
        assert(await deniedTool(bURL, data.existingKey.api_key, "trace_memory", { evidence_id: record.evidence_id }), "foreign team gained trace access");
      }
      const query = data.records[0].sentinel;
      const recall = async (key, text) => JSON.stringify(await tool(bURL, key, "recall_memory", { query: text, limit: 20 }));
      assert((await recall(data.ownerB.api_key, query)).includes(data.records[0].evidence_id), "owner could not recall imported private Evidence");
      assert(!(await recall(data.ownerA.api_key, query)).includes(data.records[0].evidence_id), "another owner recalled private Evidence");
      assert(!(await recall(data.existingKey.api_key, query)).includes(data.records[0].evidence_id), "another team recalled private Evidence");
      assert((await recall(data.ownerB.api_key, data.sharedInput.evidence[0].content)).includes(data.shared.evidence[0].evidence_id), "another team member could not recall shared Evidence");
      if (data.sso) {
        await verifySSO(data);
        const { erasure, cancel } = data;
        assert(await deniedTool(bURL, erasure.api_key, "trace_memory", { evidence_id: erasure.evidenceID }), "erased Evidence remained traceable");
        assert(!(await recall(erasure.api_key, erasure.content)).includes(erasure.evidenceID), "erased Evidence remained recallable");
        const fresh = await tool(bURL, erasure.api_key, "remember", privateInput(`New generation ${randomUUID()}`));
        assert(fresh.evidence?.[0]?.evidence_id, "private writes did not reopen after verification on both hosts");
        const retained = await tool(aURL, cancel.api_key, "trace_memory", { evidence_id: cancel.evidenceID });
        assert(retained.evidence?.content === cancel.content, "aborted staging disposal erased canonical source data");
        await assertCredentialDenied(bURL, cancel.api_key);
        assert(!bTeams.some((team) => team.id === cancel.team.id), "cancelled staging became visible on B");
      }
      const replay = await tool(bURL, data.ownerA.api_key, "remember", data.records.find((record) => record.owner === "a").input);
      assert.equal(replay.processing_state, "completed", "import lost same-key replay");
      const session = await tool(bURL, data.ownerA.api_key, "ingest_session", data.sessionInput);
      assert(JSON.stringify(session) === JSON.stringify(data.session), "private session replay history changed");
      await assertCredentialDenied(aURL, data.ownerA.api_key);
      await assertCredentialDenied(bURL, data.retired.api_key);
      await assertCredentialDenied(bURL, data.expired.api_key);
      assert((await raw(aURL, data.unrelated.api_key, "tools/list", {})).ok, "unselected source team was disrupted");
      assert((await raw(bURL, data.existingKey.api_key, "tools/list", {})).ok, "existing destination team was disrupted");
      process.stdout.write(JSON.stringify({ event: "team_transfer_content_verified", project: mode, evidence_count: data.records.length, private_isolation: true, credential_handoff: true }) + "\n");
    }
    const settings = await control(bControl, bToken, "/config/general");
    assert(JSON.stringify(settings) === JSON.stringify(fixture.settings), "import changed B's host settings");
    // The maintenance exercise below advances the host settings revision.
    await verifyAssignmentReuse(Object.values(fixture.fixtures));
    const logs = [dockerLogs("server"), dockerLogs("server-b")];
    for (const log of [...logs, dockerLogs("postgres"), dockerLogs("postgres-b")]) {
      assert(!/deadlock detected|40P01|checkpoint_release_failed/i.test(log), "transfer encountered a deadlock or failed checkpoint release");
    }
    const desktop = fixture.fixtures.chromium;
    const secrets = [aToken, bToken, "entra-mock-access-token", "entra-claims-fixture-secret", desktop.erasure.api_key, desktop.cancel.api_key, desktop.sso.sourceSession.split("=")[1],
      ...Object.values(fixture.fixtures).flatMap((data) => [data.ownerA.api_key, data.ownerB.api_key, data.retired.api_key, data.expired.api_key, data.unrelated.api_key, data.existingKey.api_key])];
    for (const log of logs) for (const secret of secrets) assert(!log.includes(secret), "transfer logs exposed operational authentication material");
    const eventsA = parseEvents(logs[0]); const eventsB = parseEvents(logs[1]);
    diagnoseReviewAndHandoff(eventsB, desktop);
    for (const reason of ["peer_http_rejection", "incomplete_response"]) {
      assert(eventsB.some((event) => event.event === "transfer_privacy_pending" && event.privacy_operation_id === desktop.privacyID &&
        event.job_id === desktop.jobID && event.reason === reason), "private diagnostics cannot distinguish lost privacy replies from source unavailability");
    }
    assert(eventsB.some((event) => event.transfer_id === fixture.fixtures.mobile.jobID && event.reason === "provider_outcome_unknown"),
      "private diagnostics omitted the uncertain embedding outcome");
    for (const data of Object.values(fixture.fixtures)) {
      const committed = eventsB.filter((event) => event.event === "transfer_part_committed" && event.job_id === data.jobID);
      const served = eventsA.filter((event) => event.event === "transfer_part_served" && event.job_id === data.jobID);
      assert(committed.length > 4, "fixture did not exercise a multi-part copy over 1 MiB");
      assert(new Set(committed.map((event) => event.ordinal)).size === committed.length, "a part was committed twice");
      const repeated = served.filter((event, index) => served.findIndex((other) => other.ordinal === event.ordinal) !== index);
      assert(repeated.length >= 1, "network interruption did not retry a served ordinal");
      assert(repeated.every((event) => event.ordinal === repeated[0].ordinal || (data.crashVerifiedParts && event.ordinal >= data.crashVerifiedParts)), "download retried parts verified before the network interruption or crash");
      assert(committed.some((event) => event.ordinal === repeated[0].ordinal), "interrupted ordinal was never committed");
      assert(eventsB.some((event) => event.event === "transfer_worker_step" && event.transfer_id === data.jobID &&
        event.phase === "downloading" && event.reason === "incomplete_response"), "collected logs cannot diagnose the interrupted part");
      for (const event of [...eventsA, ...eventsB].filter((event) => String(event.event).startsWith("transfer_"))) {
        const encoded = JSON.stringify(event);
        assert(!/"(?:prepared_receipt|envelope|ciphertext|key_hash|key_prefix|signing_key|encryption_key)"\s*:/.test(encoded), "transfer events expose proof or credential material");
        assert(!data.records.some((record) => encoded.includes(record.sentinel)) && !encoded.includes(desktop.erasure.content) && !encoded.includes(desktop.cancel.content), "transfer events include private memory text");
      }
    }
    process.stdout.write(JSON.stringify({ event: "team_transfer_log_diagnosis", cause: "incomplete_response", correction: "automatic retry from first missing verified part", protection: "passed" }) + "\n");
  } finally { await unlink(privatePath); }
}

function diagnoseReviewAndHandoff(events, data) {
  const stale = events.find((event) => event.event === "transfer_confirmation_rejected" && event.operation_id === data.staleOperationID &&
    event.review_id === data.staleReviewID && event.pairing_id === data.pairingID);
  assert(stale && stale.level === "WARN" && stale.stage === "confirmation" && stale.outcome === "rejected" &&
    stale.reason === "source_changed" && stale.next_action === "refresh_review" && stale.elapsed_ms >= 0,
    "collected logs do not identify the stale source review or the corrective action");
  assert(/^[a-f0-9]{64}$/.test(stale.expected_fingerprint) && /^[a-f0-9]{64}$/.test(stale.observed_fingerprint) &&
    stale.expected_fingerprint !== stale.observed_fingerprint && stale.expected_version && stale.expected_version === stale.observed_version &&
    stale.compatibility_accepted && stale.scope_accepted && stale.unknown_acknowledgements === 0 && stale.duplicate_acknowledgements === 0 &&
    stale.required_acknowledgements > 0 && stale.required_acknowledgements === stale.provided_acknowledgements,
    "collected logs cannot distinguish changed source data from a version or acknowledgement error");
  const job = events.filter((event) => event.transfer_id === data.jobID || event.job_id === data.jobID);
  const accepted = job.find((event) => event.event === "transfer_import_confirmed" && event.pairing_id === stale.pairing_id);
  assert(accepted, "collected logs cannot associate the fresh confirmation with the reviewed pairing");
  const failure = job.findIndex((event) => event.event === "transfer_worker_step" && event.phase === "awaiting_handoff" &&
    event.level === "WARN" && event.reason === "incomplete_response" && event.peer_cause === "incomplete_response" &&
    event.outcome === "retrying" && event.next_action === "retry_automatically" && event.attempt > 0 && event.lease_generation > 0 &&
    event.elapsed_ms >= 0 && event.verified_parts > 0 && event.verified_bytes > 0 && Number.isFinite(Date.parse(event.next_retry_at)));
  assert(failure >= 0, "collected logs cannot diagnose the truncated handoff response, checkpoint and scheduled retry");
  const recovery = job.findIndex((event, index) => index > failure && event.event === "transfer_release_recovered" &&
    event.level === "INFO" && event.stage === "handoff" && event.reason === "durable_release" && event.outcome === "verified" &&
    event.observed_phase === "released" && event.next_action === "activate_destination");
  assert(recovery > failure, "collected logs omit signed release recovery for the interrupted handoff");
  const activations = job.filter((event) => event.event === "transfer_activation_committed");
  assert(activations.length === 1 && job.indexOf(activations[0]) > recovery && activations[0].stage === "activation" &&
    activations[0].reason === "new_activation" && activations[0].outcome === "committed" && activations[0].next_action === "acknowledge_source",
    "collected logs do not show exactly one activation after recovering the original release");
  assert(job.some((event, index) => index > job.indexOf(activations[0]) && event.event === "transfer_worker_step" &&
    event.phase === "released" && event.reason === "step_finished" && event.verified_parts === job[failure].verified_parts &&
    event.verified_bytes === job[failure].verified_bytes), "collected logs omit acknowledgement from the verified checkpoint");
  process.stdout.write(JSON.stringify({ event: "team_transfer_log_diagnosis", stale_review: stale.reason,
    correction: stale.next_action, interrupted_phase: job[failure].phase, recovery: job[recovery].event }) + "\n");
}

function privateInput(content) {
  return { target_space: "private", idempotency_key: randomUUID(), evidence: [{ content, source_type: "manual" }] };
}

async function privateRecord(team, name) {
  const { api_key } = await credential(aControl, aToken, team.id, name, ["read", "write"]);
  const content = `${name} ${randomUUID()}`;
  const result = await tool(aURL, api_key, "remember", privateInput(content));
  const evidenceID = result.evidence?.[0]?.evidence_id;
  assert(evidenceID, "missing privacy fixture Evidence");
  return { team, api_key, content, evidenceID };
}

async function enableTopics(base, token) {
  await control(base, token, "/config/topic-maintenance", { items: [
    { key: "TOPIC_MAINTENANCE_ENABLED", value: "true" },
    { key: "TOPIC_MAINTENANCE_CONTEXT_WINDOW_TOKENS", value: "300000" },
  ] }, "PATCH");
}

function assignmentState(host, team, evidence) {
  const result = spawnSync("docker", ["exec", "-i", container(host), "sh", "-ec",
    'psql -X -qAt -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -v team="$1" -v evidence="$2"',
    "transfer-topic-fixture", team, evidence], {
    encoding: "utf8", input: `BEGIN READ ONLY;
      SET LOCAL app.tx_mode='system';
      SET LOCAL app.storage_layout='feature-storage-v1';
      SET LOCAL app.topic_layout='topic-storage-v1';
      SELECT json_build_object('count', count(*), 'fingerprint', max(o.source_fingerprint),
        'fingerprints', count(DISTINCT o.source_fingerprint), 'statuses', json_agg(o.status ORDER BY o.created_at),
        'current', bool_or(s.fingerprint=o.source_fingerprint AND s.status IN ('organized','uncategorized')),
        'calls', (SELECT count(*) FROM topic_maintenance_attempts a JOIN topic_maintenance_batches b USING(batch_id)
          WHERE b.team_id=:'team'::uuid AND b.batch_kind='assignment' AND :'evidence'=ANY(a.participants)))
      FROM topic_assignment_outcomes o LEFT JOIN topic_maintenance_sources s
        ON (o.team_id,o.shared_space_id,o.space_generation,o.evidence_id::text)=(s.team_id,s.shared_space_id,s.space_generation,s.source_id)
      WHERE o.team_id=:'team'::uuid AND o.evidence_id=:'evidence'::uuid;
      COMMIT;`,
  });
  assert.equal(result.status, 0, "could not inspect mapped assignment state");
  return JSON.parse(result.stdout.trim());
}

async function verifyAssignmentReuse(fixtures) {
  const policy = await control(bControl, bToken, "/config/topic-maintenance");
  try {
    await enableTopics(bControl, bToken);
    await control(bControl, bToken, "/topic-maintenance/runs", { operation_key: randomUUID(), max_batches: 20 });
    for (const data of fixtures) {
      let state;
      for (let i = 0; i < 90; i++) {
        state = assignmentState("postgres-b", data.team.id, data.shared.evidence[0].evidence_id);
        if (state.current) break;
        await new Promise(resolve => setTimeout(resolve, 1000));
      }
      assert.equal(state.current, true, "imported assignment did not settle against its mapped source");
      assert.equal(state.count, data.assignment.count,
        `destination rewrote accepted assignment history (statuses=${state.statuses}, fingerprints=${state.fingerprints}, calls=${state.calls})`);
      assert.equal(state.fingerprint, data.assignment.fingerprint, "assignment source identity changed on transfer");
      assert.equal(state.calls, 0, "destination reassessed a settled imported assignment");
    }
  } finally {
    const values = ({ items }) => items.map(({ key, value }) => ({ key, value }));
    await control(bControl, bToken, "/config/topic-maintenance", { items: values(policy) }, "PATCH");
    const restored = await control(bControl, bToken, "/config/topic-maintenance");
    // Saving materializes defaults for empty fields and advances the revision.
    const effectivePolicy = ({ effective: { settings_version, ...settings } }) => settings;
    assert.deepEqual(effectivePolicy(restored), effectivePolicy(policy), "destination maintenance settings were not restored");
  }
}

function markVectorsMissing(team, ...ids) {
  for (const value of [team, ...ids]) assert.match(value, /^[a-f0-9-]{36}$/);
  // Leave canonical Evidence intact and simulate missing derived embeddings on the test source.
  const result = spawnSync("docker", ["exec", "-i", container("postgres"), "sh", "-ec",
    'psql -X -qAt -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -v team="$1" -v ids="$2"',
    "transfer-embedding-fixture", team, ids.join(",")], {
    encoding: "utf8", input: `BEGIN;
      SET LOCAL app.tx_mode='system';
      SET LOCAL app.storage_layout='feature-storage-v1';
      SET LOCAL app.topic_layout='topic-storage-v1';
      WITH changed AS (
        UPDATE search_documents SET embedding=NULL, search_state='pending'
        WHERE team_id=:'team'::uuid AND source_kind='evidence' AND source_id=ANY(string_to_array(:'ids', ',')::uuid[]) AND search_state='current'
        RETURNING source_id
      ) SELECT count(DISTINCT source_id) FROM changed;
      COMMIT;`,
  });
  assert(result.status === 0 && Number(result.stdout.trim()) === ids.length, "fixture did not mark every selected vector missing");
}

async function seedSSO(teamID, existingID) {
  const issuer = required("DENSE_MEM_ENTRA_MOCK_URL");
  const group = "11111111-2222-4333-8444-555555555555";
  const settings = { kind: "azure_ad", issuer_url: issuer, tenant_id: "entra-tenant-1", identity_claim: "oid",
    client_id: "dense-mem-transfer", client_secret_env: "DENSE_MEM_E2E_ENTRA_CLIENT_SECRET", scopes: ["openid", "profile", "email"],
    group_claims: ["groups"], groups_endpoint: "", groups_scopes: [], enabled: true };
  const mapping = (base, token, provider, team, groupID) => control(base, token, `/sso/providers/${provider.id}/mappings`,
    { group_id: groupID, group_name: "Transfer members", team_id: team, role: "member", scopes: ["read", "write"], enabled: true });
  for (const [base, token, userURL] of [[aControl, aToken, aURL], [bControl, bToken, bURL]]) {
    await control(base, token, "/config/sso", { items: [{ key: "PUBLIC_BASE_URL", value: publicBase(userURL) },
      { key: "CONTROL_PUBLIC_BASE_URL", value: "https://control.example.test" }] }, "PATCH");
  }
  const source = await control(aControl, aToken, "/sso/providers", { ...settings, name: "Research SSO on A" });
  const existing = await control(bControl, bToken, "/sso/providers", { ...settings, name: "Existing SSO on B" });
  const added = await control(aControl, aToken, "/sso/providers", { ...settings, name: "Additional SSO on A",
    kind: "generic_oidc", issuer_url: "https://transfer-only.example.test", tenant_id: "", identity_claim: "sub", client_id: "transfer-only" });
  const incoming = await mapping(aControl, aToken, source, teamID, group);
  const preserved = await mapping(bControl, bToken, existing, existingID, group);
  const disabled = await mapping(aControl, aToken, added, teamID, "source-only-group");
  await control(aControl, aToken, `/sso/providers/${source.id}/control-admin-groups`,
    { group_id: "source-administrators", group_name: "Source administrators", enabled: true });
  const sourceSession = await login(aURL, source.id);
  const sourceInfo = await userSession(aURL, sourceSession);
  const destinationInfo = await userSession(bURL, await login(bURL, existing.id));
  assert(sourceInfo.team.id === teamID && destinationInfo.team.id === existingID, "OIDC precondition failed");
  return { source, existing, added, incoming, preserved, disabled, sourceSession,
    sourceMembership: sourceInfo.membership, destinationMembership: destinationInfo.membership };
}

async function login(base, provider) {
  const start = await fetch(`${base}/ui/api/sso/start/${provider}`, { redirect: "manual" });
  assert(start.status === 302, "SSO start did not redirect");
  const auth = new URL(start.headers.get("location"));
  assert(auth.origin === required("DENSE_MEM_ENTRA_MOCK_URL") && auth.pathname === "/authorize", "unexpected authorization endpoint");
  const consent = await fetch(auth, { redirect: "manual", headers: { Cookie: "entra_fixture_account=mapped" } });
  assert(consent.status === 302, "OIDC fixture did not redirect");
  const callback = new URL(consent.headers.get("location"));
  assert(callback.origin === publicBase(base) && callback.pathname === "/ui/api/sso/callback", "unexpected callback endpoint");
  const completed = await fetch(`${base}${callback.pathname}${callback.search}`, { redirect: "manual" });
  const cookie = completed.headers.getSetCookie().find((value) => value.startsWith("dense_mem_sso_session="))?.split(";")[0];
  assert(completed.status === 302 && cookie?.split("=")[1], "OIDC fixture did not authenticate");
  return cookie;
}

async function userSession(base, cookie) {
  const response = await fetch(`${base}/ui/api/session`, { headers: { Cookie: cookie } });
  assert(response.ok, "SSO session unavailable");
  return (await response.json()).data;
}

async function verifySSO(data) {
  const { existing, source, added, incoming, preserved, disabled, sourceSession, sourceMembership, destinationMembership } = data.sso;
  const providers = await control(bControl, bToken, "/sso/providers");
  assert(!providers.some((provider) => provider.id === source.id), "compatible source provider was duplicated");
  const reused = providers.find((provider) => provider.id === existing.id);
  assert(reused?.enabled && reused.name === existing.name && reused.client_secret_env === existing.client_secret_env, "existing provider changed");
  const inert = providers.find((provider) => provider.id === added.id);
  assert(inert?.enabled === false && inert.client_secret_env === "" && !inert.protected_resource?.enabled, "new provider imported local authority or secret binding");
  const sharedMappings = await control(bControl, bToken, `/sso/providers/${existing.id}/mappings`);
  for (const expected of [incoming, preserved]) {
    assert(sharedMappings.some((item) => item.id === expected.id && item.team_id === expected.team_id && item.enabled &&
      item.role === expected.role && item.group_id === expected.group_id && item.provider_id === existing.id), "compatible provider lost an existing or incoming team mapping");
  }
  const mappings = await control(bControl, bToken, `/sso/providers/${added.id}/mappings`);
  assert(mappings.some((item) => item.id === disabled.id && item.team_id === data.team.id && !item.enabled), "new provider's group mapping was not disabled");
  for (const id of [existing.id, added.id]) {
    assert.equal((await control(bControl, bToken, `/sso/providers/${id}/control-admin-groups`)).length, 0, "control administrator grants crossed hosts");
  }
  const stale = await fetch(`${bURL}/ui/api/session`, { headers: { Cookie: sourceSession } });
  assert.equal(stale.status, 401, "B accepted an A sign-in session");
  const fresh = await userSession(bURL, await login(bURL, existing.id));
  assert.equal(fresh.teams.length, 2, "fresh OIDC login did not preserve both team memberships");
  for (const expected of [sourceMembership, destinationMembership]) {
    const actual = fresh.teams.find((item) => item.team.id === expected.team_id)?.membership;
    assert(actual?.role === expected.role && [...actual.grants].sort().join() === [...expected.grants].sort().join(), "SSO team permissions changed");
  }
}

function verifyIsolation() {
  const a = inspect(container("server")); const b = inspect(container("server-b")); const ingress = inspect(container("transfer-ingress"));
  assert.equal(a.Image, b.Image, "both hosts must run the identical candidate image");
  const publicNetwork = JSON.parse(docker(["network", "inspect", `${project}_transfer-public`]))[0];
  assert.equal(publicNetwork.Internal, true); assert.equal(publicNetwork.IPAM.Config[0].Subnet, "93.184.216.32/29");
  assert.deepEqual(Object.keys(publicNetwork.Containers).sort(), [b.Id, ingress.Id].sort(), "simulated public network contains unexpected endpoints");
  assert.equal(b.NetworkSettings.Networks[`${project}_transfer-public`].IPAddress, "93.184.216.35");
  assert.equal(ingress.NetworkSettings.Networks[`${project}_transfer-public`].IPAddress, "93.184.216.34");
  assert.deepEqual(Object.keys(b.NetworkSettings.Networks).sort(), [`${project}_transfer-b`, `${project}_transfer-public`].sort());
  for (const name of ["ci", "transfer-b"]) {
    const network = JSON.parse(docker(["network", "inspect", `${project}_${name}`]))[0]; assert.equal(network.Internal, true);
  }
  assert.deepEqual(Object.keys(inspect(container("postgres")).NetworkSettings.Networks), [`${project}_ci`]);
  assert.deepEqual(Object.keys(inspect(container("postgres-b")).NetworkSettings.Networks), [`${project}_transfer-b`]);
  for (const instance of [a, b, ingress]) assert(Object.values(instance.NetworkSettings.Ports).every((bindings) => bindings === null), "test service publishes a host port");
  assert.doesNotMatch(docker(["exec", b.Id, "ip", "route", "show"]), /^default(?:\s|$)/m, "B has an external default route");
  const resolution = docker(["exec", b.Id, "nslookup", "source.transfer.test"]);
  const answer = resolution.slice(resolution.indexOf("Name:"));
  const addresses = [...answer.matchAll(/Address(?: \d+)?:\s+([\d.:a-f]+)/g)].map((match) => match[1]);
  assert.deepEqual(addresses, ["93.184.216.34"], "source hostname does not resolve exclusively to the isolated ingress");
  assert(!b.Mounts.some((mount) => mount.Name === `${project}_transfer-ingress-files`), "B can read the ingress private key");
}

async function control(base, token, path, body, method = body === undefined ? "GET" : "POST") {
  const response = await fetch(`${base}/control/api${path}`, { method, headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" }, ...(body === undefined ? {} : { body: JSON.stringify(body) }) });
  assert(response.ok, `fixture control request failed with HTTP ${response.status}`);
  const result = await response.json(); return result.data;
}
async function credential(base, token, teamID, name, scopes, role = "manager") { return control(base, token, `/teams/${teamID}/credentials`, { name, scopes, role, rate_limit: 1000 }); }
async function raw(base, key, method, params) {
  const response = await fetch(`${base}/mcp`, { method: "POST", headers: { Authorization: `Bearer ${key}`, "Content-Type": "application/json", Accept: "application/json" }, body: JSON.stringify({ jsonrpc: "2.0", id: randomUUID(), method, params }) });
  return { ok: response.ok, status: response.status, payload: response.ok ? await response.json() : null };
}
async function tool(base, key, name, args) {
  const response = await raw(base, key, "tools/call", { name, arguments: args });
  assert(response.ok && !response.payload?.error && !response.payload?.result?.isError, `fixture MCP ${name} failed`);
  const result = response.payload.result; return result.structuredContent ?? JSON.parse(result.content[0].text);
}
async function assertCredentialDenied(base, key) {
  const response = await raw(base, key, "tools/list", {});
  assert(response.status === 401 || response.status === 403, "inactive credential did not receive an authentication denial");
}
async function deniedTool(base, key, name, args) {
  const response = await raw(base, key, "tools/call", { name, arguments: args });
  assert(response.ok, `credential did not authenticate while checking ${name} isolation`);
  return Boolean(response.payload?.error || response.payload?.result?.isError);
}
function container(service) { const id = docker(["ps", "-aq", "--filter", `label=com.docker.compose.project=${project}`, "--filter", `label=com.docker.compose.service=${service}`]).trim(); assert.match(id, /^[0-9a-f]{12,64}$/); return id; }
function inspect(id) { return JSON.parse(docker(["inspect", id]))[0]; }
function docker(args) { return execFileSync("docker", args, { encoding: "utf8", maxBuffer: 64 << 20, stdio: ["ignore", "pipe", "pipe"] }); }
function dockerLogs(service) {
  const result = spawnSync("docker", ["logs", container(service)], { encoding: "utf8", maxBuffer: 256 << 20, stdio: ["ignore", "pipe", "pipe"] });
  assert(result.status === 0 && !result.error, "complete private log capture failed");
  return result.stdout + result.stderr;
}
function required(name) { const value = process.env[name]; assert(value, `missing ${name}`); return value.replace(/\/$/, ""); }
function parseEvents(log) {
  return log.split("\n").flatMap((line) => { try { const event = JSON.parse(line); return [{ ...event, event: event.event ?? event.msg ?? event.message }]; } catch { return []; } });
}
