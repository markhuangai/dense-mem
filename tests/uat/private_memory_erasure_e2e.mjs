#!/usr/bin/env node

import { createHash, randomUUID } from "node:crypto";
import { spawn, spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";

const userURL = requiredEnv("DENSE_MEM_USER_URL").replace(/\/$/, "");
const controlURL = requiredEnv("DENSE_MEM_CONTROL_URL").replace(/\/$/, "");
const controlToken = requiredEnv("DENSE_MEM_CONTROL_TOKEN");
const teamAID = requiredEnv("DENSE_MEM_E2E_TEAM_ID");
const sharedCredentialID = requiredEnv("DENSE_MEM_E2E_CREDENTIAL_ID");
const sharedAPIKey = requiredEnv("DENSE_MEM_E2E_API_KEY");
const composeProject = requiredEnv("DENSE_MEM_E2E_COMPOSE_PROJECT");
const composeFile = requiredEnv("DENSE_MEM_E2E_COMPOSE_FILE");
const runID = `private-erasure-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
const irreversibleBody = { acknowledge_irreversible: true };
const privateSentinels = new Set();
const recalledQueries = new Set();
const sensitiveValues = new Set([controlToken, sharedAPIKey]);
let rpcID = 0;
let tableLock = null;
let serverStopped = false;
let manifestTables;

try {
  await runScenario();
} finally {
  await releaseKnowledgeIngestLock();
  if (serverStopped) {
    startServer();
    await waitForServerReady();
  }
}

async function runScenario() {
  const teamC = await createTeam(`${runID} Team C`);
  const sso = await createSSOActors(teamC.id);
  await assertSSOSession(sso.a);
  await assertSSOSession(sso.b);
  await assertSSOSession(sso.c);

  const ownerA = await createControlCredential(teamAID, `${runID} owner A`);
  const ownerB = await createControlCredential(teamAID, `${runID} owner B`);
  const ownerC = await createControlCredential(teamC.id, `${runID} owner C`);
  const controlTarget = await createControlCredential(teamAID, `${runID} control`);
  const idempotencyTarget = await createControlCredential(teamAID, `${runID} idempotency target`);
  const recoveryTarget = await createControlCredential(teamAID, `${runID} recovery`);
  const retentionEligible = await createControlCredential(teamAID, `${runID} retention eligible`);
  const retentionHeld = await createControlCredential(teamAID, `${runID} retention held`);
  const ssoCredentialTarget = await createSSOCredential(sso.a, `${runID} SSO isolated`);
  const ssoProfileCredential = await createSSOCredential(sso.a, `${runID} SSO profile`);
  const ssoSharedCredential = await createSSOCredential(sso.a, `${runID} SSO shared`);

  for (const credential of [ownerA, ownerB, ownerC, controlTarget, idempotencyTarget, recoveryTarget, retentionEligible, retentionHeld, ssoCredentialTarget, ssoProfileCredential, ssoSharedCredential]) {
    sensitiveValues.add(credential.apiKey);
  }
  for (const actor of Object.values(sso)) {
    sensitiveValues.add(actor.sessionToken);
    sensitiveValues.add(actor.csrfToken);
  }

  const spaces = await loadSpaces();
  const sharedSpace = loadTeamSharedSpace(teamAID);
  const ownerASpace = credentialSpace(spaces, ownerA.credential.id);
  const ownerBSpace = credentialSpace(spaces, ownerB.credential.id);
  const ownerCSpace = credentialSpace(spaces, ownerC.credential.id);
  const controlSpace = credentialSpace(spaces, controlTarget.credential.id);
  const idempotencySpace = credentialSpace(spaces, idempotencyTarget.credential.id);
  const recoverySpace = credentialSpace(spaces, recoveryTarget.credential.id);
  const retentionEligibleSpace = credentialSpace(spaces, retentionEligible.credential.id);
  const retentionHeldSpace = credentialSpace(spaces, retentionHeld.credential.id);
  const ssoCredentialSpace = credentialSpace(spaces, ssoCredentialTarget.credential.id);
  const ssoProfileSpace = requiredSpace(spaces, (space) => space.team_id === teamAID && space.kind === "private" && space.owner_membership_id === sso.a.membershipID, "SSO profile-private");

  const sharedFixture = seedSpaceContent({ teamID: teamAID, ownerID: sharedCredentialID, keyID: sharedCredentialID, spaceID: sharedSpace.id, label: "team-shared", rich: true });
  const ownerAFixture = seedSpaceContent({ teamID: teamAID, ownerID: ownerA.credential.id, keyID: ownerA.credential.id, spaceID: ownerASpace.id, label: "owner-a", rich: true });
  const ownerBFixture = seedSpaceContent({ teamID: teamAID, ownerID: ownerB.credential.id, keyID: ownerB.credential.id, spaceID: ownerBSpace.id, label: "owner-b" });
  const ownerCFixture = seedSpaceContent({ teamID: teamC.id, ownerID: ownerC.credential.id, keyID: ownerC.credential.id, spaceID: ownerCSpace.id, label: "owner-c" });
  const controlFixture = seedSpaceContent({ teamID: teamAID, ownerID: controlTarget.credential.id, keyID: controlTarget.credential.id, spaceID: controlSpace.id, label: "control" });
  const recoveryFixture = seedSpaceContent({ teamID: teamAID, ownerID: recoveryTarget.credential.id, keyID: recoveryTarget.credential.id, spaceID: recoverySpace.id, label: "recovery" });
  const profileFixture = seedSpaceContent({ teamID: teamAID, ownerID: sso.a.ownerID, keyID: ssoProfileCredential.credential.id, spaceID: ssoProfileSpace.id, label: "sso-profile", rich: true });
  const ssoCredentialFixture = seedSpaceContent({ teamID: teamAID, ownerID: ssoCredentialTarget.credential.id, keyID: ssoCredentialTarget.credential.id, spaceID: ssoCredentialSpace.id, label: "sso-credential", rich: true });
  const retentionEligibleFixture = seedSpaceContent({ teamID: teamAID, ownerID: retentionEligible.credential.id, keyID: retentionEligible.credential.id, spaceID: retentionEligibleSpace.id, label: "retention-eligible" });
  const retentionHeldFixture = seedSpaceContent({ teamID: teamAID, ownerID: retentionHeld.credential.id, keyID: retentionHeld.credential.id, spaceID: retentionHeldSpace.id, label: "retention-held" });

  await assertPersonalReading(sso.a, ssoCredentialTarget, ssoProfileCredential, ssoCredentialFixture, profileFixture);
  await assertRichPrivateVisibility(ownerA, ownerB, ownerC, ownerAFixture, sharedFixture);

  const historical = {
    query: ownerAFixture.sentinel,
    known_at: postgresScalar(`SELECT to_char(clock_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')`),
  };
  const historicalContainsOwner = async key => (await mcpToolSuccess(key, "recall_memory", historical))
    .results.some(item => item.evidence_id === ownerAFixture.fragmentID);
  assert(await historicalContainsOwner(ownerA.apiKey), "historical positive control missing");
  for (const other of [ownerB, ownerC]) assert(!await historicalContainsOwner(other.apiKey), "historical private leak");
  await assertStrictErasureContract(ownerA.apiKey);
  for (const method of ["POST", "DELETE"]) {
    const removed = await controlRaw(`/private-memory/spaces/${ownerASpace.id}/legal-hold`, { method });
    assert(removed.status === 404, "retired legal hold endpoint still exists");
  }
  assertDiagnosticExpiry(ownerAFixture);
  const ownerQueued = await ownerRequest(ownerA.apiKey, "owner-erase-1");
  assert(ownerQueued.status === 202, "credential owner erasure did not return 202");
  assertOwnerOperationShape(ownerQueued.payload.data);
  const ownerOperationID = requiredString(ownerQueued.payload.data?.operation_id, "owner operation ID");
  const ownerCompleted = await waitControlOperation(ownerOperationID, "completed");
  const ownerReplay = await ownerRequest(ownerA.apiKey, "owner-erase-1");
  assert(ownerReplay.status === 202 && ownerReplay.payload.data?.operation_id === ownerOperationID, "credential owner idempotency replay changed operation");
  await assertOwnerOperationVisibility(ownerOperationID, ownerA.apiKey, ownerB.apiKey, ownerC.apiKey);
  assertErasedSpace(ownerASpace.id, ownerCompleted, ownerAFixture, "active");
  await assertPrivateRecallAbsent(ownerA.apiKey, ownerAFixture.sentinel);
  assert(!await historicalContainsOwner(ownerA.apiKey), "past cutoff restored erased Evidence");
  await assertTraceAbsent(ownerA.apiKey, ownerAFixture.fragmentID);
  assertPreserved(ownerBSpace.id, ownerBFixture);
  assertPreserved(ownerCSpace.id, ownerCFixture);
  assertPreserved(sharedSpace.id, sharedFixture);

  assertWriteRejected(ownerASpace.id, teamAID, ownerA.credential.id, 1, "stale generation was accepted after erasure");
  const postEraseIngest = seedSingleIngest(teamAID, ownerA.credential.id, ownerASpace.id, `${runID}-post-erasure-current-generation`);
  privateSentinels.add(`${runID}-post-erasure-current-generation`);
  const ownerCleanup = await ownerRequest(ownerA.apiKey, "owner-erase-2");
  assert(ownerCleanup.status === 202, "credential owner cleanup erasure did not return 202");
  const ownerCleanupCompleted = await waitControlOperation(ownerCleanup.payload.data.operation_id, "completed");
  assertErasedSpace(ownerASpace.id, ownerCleanupCompleted, { ...ownerAFixture, ingestID: postEraseIngest }, "active");

  const profileQueued = await ssoRequest(sso.a, "/ui/api/sso/private-memory", { method: "DELETE", idempotencyKey: "profile-erase", body: irreversibleBody });
  assert(profileQueued.status === 202, "SSO profile erasure did not return 202");
  assertOwnerOperationShape(profileQueued.payload.data);
  const profileOperationID = profileQueued.payload.data.operation_id;
  const profileCompleted = await waitControlOperation(profileOperationID, "completed");
  const profileReplay = await ssoRequest(sso.a, "/ui/api/sso/private-memory", { method: "DELETE", idempotencyKey: "profile-erase", body: irreversibleBody });
  assert(profileReplay.status === 202 && profileReplay.payload.data?.operation_id === profileOperationID, "SSO profile idempotency replay changed operation");
  await assertSSOOperationVisibility(profileOperationID, sso.a, sso.b, sso.c);
  assertErasedSpace(ssoProfileSpace.id, profileCompleted, profileFixture, "active");
  assertCredentialStatus(ssoProfileCredential.credential.id, "active");
  assertCredentialStatus(ssoCredentialTarget.credential.id, "active");
  assertPreserved(ssoCredentialSpace.id, ssoCredentialFixture);
  assertPreserved(sharedSpace.id, sharedFixture);
  const profilePreservedAfterErase = seedSpaceContent({ teamID: teamAID, ownerID: sso.a.ownerID, keyID: ssoProfileCredential.credential.id, spaceID: ssoProfileSpace.id, label: "profile-preserved-after-credential-delete" });

  const controlQueued = await controlErasure(controlSpace.id, "control-erase");
  assert(controlQueued.status === 202, "control erasure did not return 202");
  const controlOperationID = controlQueued.payload.data?.operation_id;
  const controlCompleted = await waitControlOperation(controlOperationID, "completed");
  const controlReplay = await controlErasure(controlSpace.id, "control-erase");
  assert(controlReplay.status === 202 && controlReplay.payload.data?.operation_id === controlOperationID, "control idempotency replay changed operation");
  const controlDifferentTarget = await controlErasure(idempotencySpace.id, "control-erase");
  assert(controlDifferentTarget.status === 202, "control idempotency key was not scoped to its target");
  const differentTargetOperationID = requiredString(controlDifferentTarget.payload.data?.operation_id, "different-target control operation ID");
  assert(differentTargetOperationID !== controlOperationID, "control idempotency key reused the original target operation");
  const differentTargetCompleted = await waitControlOperation(differentTargetOperationID, "completed");
  assert(differentTargetCompleted.space_id === idempotencySpace.id, "different-target control operation resolved to the wrong space");
  assertErasedSpace(controlSpace.id, controlCompleted, controlFixture, "active");
  assertCredentialStatus(controlTarget.credential.id, "active");
  assertPreserved(ownerBSpace.id, ownerBFixture);

  await acquireKnowledgeIngestLock();
  const recoveryInitial = await ownerRequest(recoveryTarget.apiKey, "owner-recovery-initial");
  assert(recoveryInitial.status === 202, "recovery fixture erasure did not return 202");
  const recoveryInitialID = recoveryInitial.payload.data?.operation_id;
  await waitControlOperation(recoveryInitialID, "processing");
  stopServer();
  await releaseKnowledgeIngestLock();
  postgresExec(`
    UPDATE private_memory_erasure_operations
    SET status = 'failed', attempt_count = 5, worker_id = '', lease_until = NULL,
        next_attempt_at = NULL, last_error_code = 'database_error', completed_at = now(), updated_at = now()
    WHERE id = ${sqlLiteral(recoveryInitialID)}::uuid AND status = 'processing'
  `);
  const restartStarted = performance.now();
  startServer();
  await waitForServerReady();
  const terminalFailure = await waitControlOperation(recoveryInitialID, "failed");
  assert(terminalFailure.attempt_count === 5 && terminalFailure.last_error_code === "database_error", "terminal recovery fixture was not inspectable");
  assertSpaceState(recoverySpace.id, "sealed", Number(terminalFailure.target_generation) + 1);

  const recoveryQueued = await ownerRequest(recoveryTarget.apiKey, "owner-recovery-reviewed");
  assert(recoveryQueued.status === 202, "reviewed recovery intent did not return 202");
  const recoveryOperationID = recoveryQueued.payload.data?.operation_id;
  assert(recoveryOperationID !== recoveryInitialID, "reviewed recovery intent reused the failed operation");
  const recoveryContract = postgresRow(`
    SELECT current.action, current.target_generation, current.retire_space,
           failed.action, failed.target_generation, failed.retire_space
    FROM private_memory_erasure_operations AS current
    JOIN private_memory_erasure_operations AS failed ON failed.id = ${sqlLiteral(recoveryInitialID)}::uuid
    WHERE current.id = ${sqlLiteral(recoveryOperationID)}::uuid
  `);
  assert(recoveryContract[0] === recoveryContract[3]
    && recoveryContract[1] === recoveryContract[4]
    && recoveryContract[2] === recoveryContract[5], "reviewed recovery changed the sealed erasure target contract");
  const recoveryCompleted = await waitControlOperation(recoveryOperationID, "completed");
  const originalFailure = await waitControlOperation(recoveryInitialID, "failed");
  assert(originalFailure.operation_id === recoveryInitialID, "recovery rewrote the failed operation history");
  assertErasedSpace(recoverySpace.id, recoveryCompleted, recoveryFixture, "active");
  assertCredentialStatus(recoveryTarget.credential.id, "active");

  await assertForeignSSOCredentialDeletionHidden(sso.b, sso.c, ssoCredentialTarget.credential.id);
  await acquireKnowledgeIngestLock();
  const ssoDeleteQueued = await deleteSSOCredential(sso.a, ssoCredentialTarget.credential.id, "sso-delete-held");
	assert(ssoDeleteQueued.status === 202, "SSO credential deletion did not return 202");
	const ssoDeleteOperationID = ssoDeleteQueued.payload.data?.operation_id;
	assertCredentialStatus(ssoCredentialTarget.credential.id, "disabled");
	const credentialDisableAudit = postgresRow(`
	  SELECT operation, entity_type, before_payload->>'owner_identity_id', before_payload->>'status', actor_role
	  FROM audit_log
	  WHERE team_id = ${sqlLiteral(teamAID)}::uuid
	    AND entity_type = 'api_key'
	    AND entity_id = ${sqlLiteral(ssoCredentialTarget.credential.id)}
	    AND operation = 'REVOKE'
	  ORDER BY timestamp DESC
	  LIMIT 1
	`);
	assert(credentialDisableAudit[0] === "REVOKE"
	  && credentialDisableAudit[1] === "api_key"
	  && credentialDisableAudit[2] === sso.a.identityID
	  && credentialDisableAudit[3] === "active"
	  && credentialDisableAudit[4] === "member", "SSO credential disable did not append its owner audit event");
	await assertCredentialDenied(ssoCredentialTarget.apiKey);
  const ssoDeleteReplay = await deleteSSOCredential(sso.a, ssoCredentialTarget.credential.id, "sso-delete-held");
  assert(ssoDeleteReplay.status === 202 && ssoDeleteReplay.payload.data?.operation_id === ssoDeleteOperationID, "disabled SSO credential did not replay its erasure operation");
  await waitControlOperation(ssoDeleteOperationID, "processing");
  const firstClaim = postgresRow(`SELECT fence, attempt_count FROM private_memory_erasure_operations WHERE id = ${sqlLiteral(ssoDeleteOperationID)}::uuid`);
  assert(Number(firstClaim[0]) >= 1 && Number(firstClaim[1]) === 1, "first erasure claim did not establish its fence");

  stopServer();
  const restartToStopMS = Math.ceil(performance.now() - restartStarted);
  await releaseKnowledgeIngestLock();
  assertWriteRejected(ssoCredentialSpace.id, teamAID, ssoCredentialTarget.credential.id, null, "sealed SSO credential space accepted a write");
  postgresExec(`UPDATE private_memory_erasure_operations SET lease_until = now() - interval '1 second' WHERE id = ${sqlLiteral(ssoDeleteOperationID)}::uuid AND status = 'processing'`);
  startServer();
  await waitForServerReady();
  const ssoDeleteCompleted = await waitControlOperation(ssoDeleteOperationID, "completed");
  assert(ssoDeleteCompleted.attempt_count >= 2, "expired erasure lease was not reclaimed");
  const reclaimedFence = Number(postgresScalar(`SELECT fence FROM private_memory_erasure_operations WHERE id = ${sqlLiteral(ssoDeleteOperationID)}::uuid`));
  assert(reclaimedFence > Number(firstClaim[0]), "reclaimed erasure did not advance its fence");
  assertErasedSpace(ssoCredentialSpace.id, ssoDeleteCompleted, ssoCredentialFixture, "retired");
  assertCredentialStatus(ssoCredentialTarget.credential.id, "disabled");
  assertCredentialStatus(ssoProfileCredential.credential.id, "active");
  assertCredentialStatus(ssoSharedCredential.credential.id, "active");
  assertPreserved(ssoProfileSpace.id, profilePreservedAfterErase);
  assertPreserved(sharedSpace.id, sharedFixture);
  await assertSSOOperationVisibility(ssoDeleteOperationID, sso.a, sso.b, sso.c);
  await assertLostDeletionRecovery(sso);
  assertPreserved(ssoProfileSpace.id, profilePreservedAfterErase);
  assertPreserved(sharedSpace.id, sharedFixture);
  assertCredentialStatus(ssoProfileCredential.credential.id, "active");

  setPrivateContentAge(retentionEligibleSpace.id, 60);
  setPrivateContentAge(retentionHeldSpace.id, 15);
  await updateRetentionDays(30);
  const retentionRun = await runRetention("retention-run-1");
  assert(retentionRun.status === 202 && retentionRun.payload.data?.queued_count === 1, "retention did not queue only the eligible space");
  const retentionReplay = await runRetention("retention-run-1");
  assert(retentionReplay.status === 202 && retentionReplay.payload.data?.id === retentionRun.payload.data?.id, "retention idempotency replay changed run");
  const eligibleOperationID = waitForSpaceOperationID(retentionEligibleSpace.id, "retention");
  const eligibleCompleted = await waitControlOperation(eligibleOperationID, "completed");
  assertErasedSpace(retentionEligibleSpace.id, eligibleCompleted, retentionEligibleFixture, "active");
  assertPreserved(retentionHeldSpace.id, retentionHeldFixture);
  assertSpaceState(retentionHeldSpace.id, "active", 1);

  setPrivateContentAge(retentionHeldSpace.id, 60);
  assertDiagnosticExpiry(retentionHeldFixture);
  const heldRetentionRun = await runRetention("retention-run-2");
  assert(heldRetentionRun.status === 202 && heldRetentionRun.payload.data?.queued_count === 1, "retention retry did not queue the expired space");
  const heldOperationID = waitForSpaceOperationID(retentionHeldSpace.id, "retention");
  const heldCompleted = await waitControlOperation(heldOperationID, "completed");
  assertErasedSpace(retentionHeldSpace.id, heldCompleted, retentionHeldFixture, "active");
  await assertSessionOnlyRetention();

  assertPreserved(sharedSpace.id, sharedFixture);
  await assertSharedRecallPreserved(sharedAPIKey, sharedFixture.sentinel);
  await assertCredentialUsable(sharedAPIKey);
  // Use the disposable third team, preserving the host scenario's primary team.
  const human = requiredSpace(spaces, (space) => space.team_id === teamC.id && space.owner_membership_id === sso.c.membershipID, "third SSO member");
  const issued = await createSSOCredential(sso.c, `${runID} issued by C`);
  sensitiveValues.add(issued.apiKey);
  const expired = await createControlCredential(teamC.id, `${runID} expired C`, new Date(Date.now() - 3600000).toISOString());
  sensitiveValues.add(expired.apiKey);
  const beforeDeletion = await loadSpaces();
  const issuedSpace = credentialSpace(beforeDeletion, issued.credential.id);
  const expiredSpace = credentialSpace(beforeDeletion, expired.credential.id);
  const expiredNote = seedSpaceContent({ teamID: teamC.id, ownerID: expired.credential.id, keyID: expired.credential.id, spaceID: expiredSpace.id, label: "expired-C" });
  assert(postgresScalar(`SELECT expires_at < now() FROM credentials WHERE id=${sqlLiteral(expired.credential.id)}`) === "t", "fixture key must already be expired");
  assertPreserved(expiredSpace.id, expiredNote);
  const kept = seedSpaceContent({ teamID: teamC.id, ownerID: sso.c.ownerID, keyID: issued.credential.id, spaceID: human.id, label: "human-C" });
  seedSpaceContent({ teamID: teamC.id, ownerID: issued.credential.id, keyID: issued.credential.id, spaceID: issuedSpace.id, label: "issued-secret" });
  const sharedC = loadTeamSharedSpace(teamC.id);
  seedSpaceContent({ teamID: teamC.id, ownerID: ownerC.credential.id, keyID: ownerC.credential.id, spaceID: sharedC.id, label: "shared-C" });
  const attempts = `/remember-attempts?team_id=${teamC.id}&limit=100`;
  const detail = `/teams/${teamC.id}/remember-attempts/${kept.ingestID}`;
  const visible = await controlJSON(attempts);
  assert(visible.pagination.total > 0 && visible.data.some((row) => row.attempt_id === kept.ingestID), "human attempt missing before deletion");
  assert((await controlJSON(detail)).data.attempt_id === kept.ingestID, "human attempt detail missing before deletion");
  await expectStatus(controlRaw(`/teams/${teamC.id}`, { method: "DELETE" }), 200, "local deletion failed");
  const retired = postgresRow(`SELECT
    (SELECT count(*) FROM credentials WHERE team_id=${sqlLiteral(teamC.id)}),
    (SELECT count(*) FROM memory_spaces WHERE team_id=${sqlLiteral(teamC.id)}),
    (SELECT count(*) FROM evidence_fragments WHERE team_id=${sqlLiteral(teamC.id)}),
    (SELECT count(*) FROM teams WHERE id=${sqlLiteral(teamC.id)}),
    (SELECT count(*) FROM team_deletions d JOIN audit_log a ON a.id=d.deletion_id AND a.team_id=d.team_id WHERE d.team_id=${sqlLiteral(teamC.id)})`);
  assert(retired.join(",") === "0,0,0,0,1", "local deletion left memory or lost proof");
  assert(postgresScalar(`SELECT count(*) FROM evidence_fragments WHERE fragment_id=${sqlLiteral(kept.fragmentID)}`) === "0", "deleted SSO note survived");
  const hidden = await controlJSON(attempts);
  assert(hidden.pagination.total === 0 && hidden.data.length === 0, "deleted team diagnostics still listed");
  await expectStatus(controlRaw(detail), 404, "deleted team diagnostic still readable");
  await assertCredentialDenied(issued.apiKey);
  await assertCredentialDenied(ownerC.apiKey);
  await expectStatus(controlRaw(`/teams/${teamC.id}`, { method: "DELETE" }), 404, "repeat deletion must be absent");
  assertPreserved(ssoProfileSpace.id, profilePreservedAfterErase);
  assertPreserved(sharedSpace.id, sharedFixture);
  await assertSSOSession(sso.a);
  assertNoPrivateContentInTombstones();
  assertNoSensitiveLogs();

  console.log(JSON.stringify({
    status: "ok",
    scenario: "private_memory_erasure",
    tested_commit: requiredEnv("DENSE_MEM_E2E_COMMIT_SHA"),
    restart_to_stop_ms: restartToStopMS,
    owner_control_retention_paths: true,
    session_only_retention: true,
    sso_profile_and_credential_paths: true,
    retired_hold_routes_and_idempotency: true,
    abc_non_enumeration: true,
    complete_manifest_zero_counts: true,
    audit_tombstones_redacted: true,
    generation_and_worker_fencing: true,
    expired_lease_reclaimed: true,
    terminal_failure_reauthorized: true,
    team_shared_preserved: true,
  }, null, 2));
}

async function assertSessionOnlyRetention() {
  const fixtures = {};
  for (const [label, days] of [["expired", 45], ["held", 20], ["fresh", 1]]) {
    const credential = await createControlCredential(teamAID, `${runID} session-only ${label}`);
    sensitiveValues.add(credential.apiKey);
    const space = credentialSpace(await loadSpaces(), credential.credential.id);
    const submissionID = randomUUID();
    const sentinel = `${runID}-session-only-${label}`;
    privateSentinels.add(sentinel);
    postgresExec(`
      BEGIN;
      SELECT set_config('app.tx_mode', 'system', true);
      INSERT INTO session_submissions (
        team_id, owner_profile_id, space_id, space_generation, submission_id, idempotency_key,
        request_hash, intake, prior_context, new_event_indices, accepted_event_count,
        duplicate_event_count, result, created_at
      ) VALUES (
        ${sqlLiteral(teamAID)}::uuid, ${sqlLiteral(credential.credential.id)}::uuid,
        ${sqlLiteral(space.id)}::uuid, 1, ${sqlLiteral(submissionID)}::uuid, ${sqlLiteral(submissionID)},
        'sha256:' || repeat('a',64), '{}', '[]', '[0]', 1, 0, '{}', now() - interval '${days} days'
      );
      INSERT INTO session_events (
        team_id, owner_profile_id, space_id, space_generation, identity_hash, submission_id,
        event_index, framework, app_name, user_id, session_id, event_id, body, result, created_at
      ) VALUES (
        ${sqlLiteral(teamAID)}::uuid, ${sqlLiteral(credential.credential.id)}::uuid,
        ${sqlLiteral(space.id)}::uuid, 1, 'sha256:' || repeat('b',64), ${sqlLiteral(submissionID)}::uuid,
        0, 'generic', 'automation', 'session-only', ${sqlLiteral(submissionID)}, 'one',
        jsonb_build_object('text', ${sqlLiteral(sentinel)}), '{}', now() - interval '${days} days'
      );
      UPDATE memory_spaces SET private_content_at = NULL WHERE id = ${sqlLiteral(space.id)}::uuid;
      COMMIT;
    `);
    assert(postgresScalar(`SELECT count(*) FROM knowledge_ingests WHERE space_id = ${sqlLiteral(space.id)}::uuid`) === "0", "session-only retention fixture unexpectedly produced knowledge");
    fixtures[label] = space;
  }
  const first = await runRetention("session-only-retention-1");
  assert(first.status === 202 && first.payload.data?.queued_count === 1, "retention did not queue only the expired session-only space");
  await waitControlOperation(waitForSpaceOperationID(fixtures.expired.id, "retention"), "completed");
  assert(postgresScalar(`SELECT count(*) FROM session_events WHERE space_id = ${sqlLiteral(fixtures.expired.id)}::uuid`) === "0", "retention preserved expired raw session history");
  for (const label of ["held", "fresh"]) {
    assert(postgresScalar(`SELECT count(*) FROM session_events WHERE space_id = ${sqlLiteral(fixtures[label].id)}::uuid`) === "1", `retention erased ${label} session-only history`);
  }
  assert(postgresScalar(`SELECT private_content_at IS NOT NULL AND private_content_at > now() - interval '30 days' FROM memory_spaces WHERE id = ${sqlLiteral(fixtures.held.id)}::uuid`) === "t", "session-only age backfill lost the original timestamp");
  assert(postgresScalar(`SELECT private_content_at > now() - interval '30 days' FROM memory_spaces WHERE id = ${sqlLiteral(fixtures.fresh.id)}::uuid`) === "t", "session-only age backfill made fresh content expire");
  await updateRetentionDays(10);
  const released = await runRetention("session-only-retention-2");
  assert(released.status === 202 && released.payload.data?.queued_count === 1, "older session-only space did not become retention eligible");
  await waitControlOperation(waitForSpaceOperationID(fixtures.held.id, "retention"), "completed");
  assert(postgresScalar(`SELECT count(*) FROM session_events WHERE space_id = ${sqlLiteral(fixtures.held.id)}::uuid`) === "0", "released session-only history escaped retention");
  assert(postgresScalar(`SELECT count(*) FROM session_events WHERE space_id = ${sqlLiteral(fixtures.fresh.id)}::uuid`) === "1", "fresh session-only history was not preserved");
}

async function createTeam(name) {
  const response = await controlJSON("/teams", { method: "POST", body: { name, description: "private-memory erasure e2e" } });
  return { id: requiredString(response.data?.id, "created team ID") };
}

async function createControlCredential(teamID, name, expiresAt) {
  const response = await controlJSON(`/teams/${teamID}/credentials`, {
    method: "POST",
    body: { name, scopes: ["read", "write"], rate_limit: 300, expires_at: expiresAt },
  });
  return {
    apiKey: requiredString(response.data?.api_key, "created API key"),
    credential: requiredObject(response.data?.credential, "created credential"),
  };
}

async function createSSOActors(teamCID) {
  const provider = (await controlJSON("/sso/providers", {
    method: "POST",
    body: {
      name: `${runID} IdP`, kind: "generic_oidc", issuer_url: "https://private-erasure-idp.example.test",
      tenant_id: "", identity_claim: "sub", client_id: `${runID}-client`, client_secret_env: "",
      scopes: ["openid", "profile", "email"], group_claims: ["groups"], groups_endpoint: "", groups_scopes: [],
      enabled: true,
    },
  })).data;
  const providerID = requiredString(provider?.id, "SSO provider ID");
  await createSSOMapping(providerID, teamAID, `${runID}-team-a`);
  await createSSOMapping(providerID, teamCID, `${runID}-team-c`);

  const actors = {
    a: ssoActor(providerID, teamAID, `${runID}-actor-a`, `${runID}-team-a`),
    b: ssoActor(providerID, teamAID, `${runID}-actor-b`, `${runID}-team-a`),
    c: ssoActor(providerID, teamCID, `${runID}-actor-c`, `${runID}-team-c`),
  };
  const statements = ["BEGIN", "SELECT set_config('app.tx_mode', 'system', true)"];
  for (const actor of Object.values(actors)) {
    statements.push(`
      INSERT INTO actor_identities (id, kind, team_id, provider, subject, display_name, active)
      VALUES (${sqlLiteral(actor.identityID)}::uuid, 'human', NULL, ${sqlLiteral(providerID)}, ${sqlLiteral(actor.subject)}, ${sqlLiteral(actor.subject)}, true);
      INSERT INTO sso_identities (id, provider_id, subject, external_id, email, display_name, active, last_login_at, last_entitlement_check_at)
      VALUES (${sqlLiteral(actor.identityID)}::uuid, ${sqlLiteral(providerID)}::uuid, ${sqlLiteral(actor.subject)}, ${sqlLiteral(actor.subject)}, ${sqlLiteral(`${actor.subject}@example.test`)}, ${sqlLiteral(actor.subject)}, true, now(), now());
      INSERT INTO team_memberships (
        id, actor_identity_id, team_id, status, team_admin, maximum_grants,
        sso_provider_id, sso_group_id, sso_profile_name, sso_entitlement_status,
        sso_last_entitlement_checked_at, sso_last_login_at
      ) VALUES (
        ${sqlLiteral(actor.membershipID)}::uuid, ${sqlLiteral(actor.identityID)}::uuid, ${sqlLiteral(actor.teamID)}::uuid,
        'active', false, ARRAY['read','write']::text[], ${sqlLiteral(providerID)}::uuid,
        ${sqlLiteral(actor.groupID)}, ${sqlLiteral(actor.subject)}, 'active', now(), now()
      );
      INSERT INTO ownership_aliases (team_id, legacy_owner_id, canonical_identity_id, credential_id, reason)
      VALUES (${sqlLiteral(actor.teamID)}::uuid, ${sqlLiteral(actor.ownerID)}::uuid, ${sqlLiteral(actor.identityID)}::uuid, NULL, 'private_erasure_e2e');
      INSERT INTO membership_grants (membership_id, grant_name, source)
      VALUES (${sqlLiteral(actor.membershipID)}::uuid, 'read', 'explicit'), (${sqlLiteral(actor.membershipID)}::uuid, 'write', 'explicit');
      INSERT INTO sso_entitlement_cache (provider_id, subject, groups, status, checked_at, expires_at, error)
      VALUES (${sqlLiteral(providerID)}::uuid, ${sqlLiteral(actor.subject)}, ARRAY[${sqlLiteral(actor.groupID)}]::text[], 'active', now(), now() + interval '8 hours', '');
      INSERT INTO sso_sessions (
        session_hash, identity_id, provider_id, membership_id, team_id, csrf_hash,
        expires_at, created_at, last_seen_at
      ) VALUES (
        ${sqlLiteral(sha256(actor.sessionToken))}, ${sqlLiteral(actor.identityID)}::uuid, ${sqlLiteral(providerID)}::uuid,
        ${sqlLiteral(actor.membershipID)}::uuid, ${sqlLiteral(actor.teamID)}::uuid, ${sqlLiteral(sha256(actor.csrfToken))},
        now() + interval '8 hours', now(), now()
      )
    `);
  }
  statements.push("COMMIT");
  postgresExec(statements.join(";\n"));
  return actors;
}

async function createSSOMapping(providerID, teamID, groupID) {
  await controlJSON(`/sso/providers/${providerID}/mappings`, {
    method: "POST",
    body: { team_id: teamID, group_id: groupID, group_name: groupID, scopes: ["read", "write"], role: "member", enabled: true },
  });
}

function ssoActor(providerID, teamID, subject, groupID) {
  return {
    providerID, teamID, subject, groupID, identityID: randomUUID(), membershipID: randomUUID(), ownerID: randomUUID(),
    sessionToken: `sso-session-${randomUUID()}`, csrfToken: `sso-csrf-${randomUUID()}`,
  };
}

async function assertSSOSession(actor) {
  const response = await ssoRequest(actor, "/ui/api/session");
  assert(response.status === 200 && response.payload.data?.team?.id === actor.teamID, "SSO fixture did not authenticate to its selected team");
}

async function createSSOCredential(actor, name) {
  const response = await ssoRequest(actor, "/ui/api/sso/credentials", {
    method: "POST",
    body: { name, scopes: ["read"], read_owner_notes: false, rate_limit: 300 },
  });
  assert(response.status === 201, "SSO credential creation failed");
  return {
    apiKey: requiredString(response.payload.data?.api_key, "SSO API key"),
    credential: requiredObject(response.payload.data?.credential, "SSO credential"),
  };
}

async function loadSpaces() {
  const response = await controlJSON("/private-memory/spaces?limit=500&offset=0");
  assert(Array.isArray(response.data), "private-memory space collection missing");
  return response.data;
}

function loadTeamSharedSpace(teamID) {
  const id = postgresScalar(`
    SELECT id FROM memory_spaces
    WHERE team_id = ${sqlLiteral(teamID)}::uuid AND kind = 'team_shared'
  `);
  return { id: requiredString(id, "team-shared space ID") };
}

function credentialSpace(spaces, credentialID) {
  const membership = postgresScalar(`SELECT member.id FROM team_memberships member JOIN credentials credential ON credential.actor_identity_id=member.actor_identity_id AND credential.team_id=member.team_id WHERE credential.id=${sqlLiteral(credentialID)}::uuid`);
  return requiredSpace(spaces, (space) => space.kind === "private" && space.owner_membership_id === membership, `credential ${credentialID}`);
}

function requiredSpace(spaces, predicate, label) {
  const space = spaces.find(predicate);
  if (!space) throw new Error(`${label} memory space missing`);
  return space;
}

async function assertStrictErasureContract(apiKey) {
  const path = "/ui/api/credential/private-memory";
  for (const [label, options] of [
    ["missing body", { method: "DELETE", idempotencyKey: "strict-missing" }],
    ["missing acknowledgement", { method: "DELETE", idempotencyKey: "strict-empty", body: {} }],
    ["false acknowledgement", { method: "DELETE", idempotencyKey: "strict-false", body: { acknowledge_irreversible: false } }],
    ["unknown field", { method: "DELETE", idempotencyKey: "strict-extra", body: { ...irreversibleBody, extra: true } }],
    ["missing idempotency key", { method: "DELETE", body: irreversibleBody }],
  ]) {
    const response = await apiRequest(apiKey, path, options);
    assert(response.status === 422 && response.payload.code === "VALIDATION_ERROR", `${label} did not fail strict irreversible validation`);
  }
}

async function ownerRequest(apiKey, key) {
  return apiRequest(apiKey, "/ui/api/credential/private-memory", { method: "DELETE", idempotencyKey: key, body: irreversibleBody });
}

async function controlErasure(spaceID, key) {
  return controlRaw(`/private-memory/spaces/${spaceID}/erasures`, { method: "POST", idempotencyKey: key, body: irreversibleBody });
}

async function runRetention(key) {
  return controlRaw("/private-memory/retention-runs", { method: "POST", idempotencyKey: key, body: irreversibleBody });
}

async function deleteSSOCredential(actor, credentialID, key) {
  return ssoRequest(actor, `/ui/api/sso/credentials/${credentialID}`, { method: "DELETE", idempotencyKey: key, body: irreversibleBody });
}

async function updateRetentionDays(days) {
  const response = await controlRaw("/config/private-memory", {
    method: "PATCH",
    body: { items: [{ key: "PRIVATE_MEMORY_RETENTION_DAYS", value: String(days) }] },
  });
  assert(response.status === 200 && response.payload.data?.effective?.retention_days === days, "private retention setting was not applied");
}

async function assertOwnerOperationVisibility(operationID, ownerKey, sameTeamKey, otherTeamKey) {
  const owner = await apiRequest(ownerKey, `/ui/api/private-memory/erasures/${operationID}`);
  assert(owner.status === 200 && owner.payload.data?.operation_id === operationID, "credential owner could not read its erasure operation");
  assertOwnerOperationShape(owner.payload.data);
  for (const key of [sameTeamKey, otherTeamKey]) {
    const hidden = await apiRequest(key, `/ui/api/private-memory/erasures/${operationID}`);
    assert(hidden.status === 404 && hidden.payload.code === "NOT_FOUND", "foreign credential enumerated an owner erasure operation");
    assert(!hidden.text.includes(operationID), "foreign credential error reflected an operation ID");
  }
}

async function assertLostDeletionRecovery({ a, b, c }) {
  const target = await createSSOCredential(a, `${runID} lost reply`);
  sensitiveValues.add(target.apiKey);
  const id = target.credential.id;
  const space = credentialSpace(await loadSpaces(), id);
  const fixture = seedSpaceContent({ teamID: a.teamID, ownerID: id, keyID: id, spaceID: space.id, label: "lost-reply" });
  await acquireKnowledgeIngestLock();
  // Drop the committed response body. The owner has neither an operation ID nor a working key.
  const response = await fetch(`${userURL}/ui/api/sso/credentials/${id}`, {
    method: "DELETE", body: JSON.stringify(irreversibleBody),
    headers: { "Content-Type": "application/json", "Idempotency-Key": "lost-delete-reply",
      Cookie: `dense_mem_sso_session=${a.sessionToken}; dense_mem_sso_csrf=${a.csrfToken}`,
      "X-Dense-Mem-CSRF": a.csrfToken },
  });
  assert(response.status === 202, "lost-response deletion did not commit");
  await response.body.cancel();
  const list = "/ui/api/private-memory/erasures?limit=20&offset=0";
  const lookup = async actor => {
    const page = await expectStatus(ssoRequest(actor, list), 200, "owner cleanup list unavailable");
    return page.payload.data.find(item => item.credential_id === id);
  };
  await assertSSOSession(a);
  const pending = await lookup(a);
  assert(pending?.operation_id, "reload did not discover the deletion");
  await waitControlOperation(pending.operation_id, "processing");
  stopServer();
  await releaseKnowledgeIngestLock();
  postgresExec(`UPDATE private_memory_erasure_operations
    SET status='failed', attempt_count=5, worker_id='', lease_until=NULL, next_attempt_at=NULL,
        last_error_code='database_error', completed_at=now(), updated_at=now()
    WHERE id=${sqlLiteral(pending.operation_id)}::uuid AND status='processing'`);
  startServer();
  await waitForServerReady();
  const failed = await lookup(a);
  assert(failed?.can_retry && failed.status === "failed" && failed.operation_id === pending.operation_id, "failed cleanup not discoverable");
  const retry = (actor, headers = {}) => ssoRequest(actor, `/ui/api/private-memory/erasures/${failed.operation_id}/retry`, {
    method: "POST", headers, body: irreversibleBody, idempotencyKey: "retry-lost-delete",
  });
  await expectStatus(retry(a, { "X-Dense-Mem-CSRF": "" }), 403, "retry accepted missing CSRF");
  for (const stranger of [b, c]) {
    assert(!await lookup(stranger), "foreign owner listed the failed key");
    await expectStatus(retry(stranger), 404, "foreign owner retried the failed key");
  }
  const successor = (await expectStatus(retry(a), 202, "owner retry failed")).payload.data.operation_id;
  assert(successor && successor !== failed.operation_id, "retry did not queue a new operation");
  const replay = await expectStatus(retry(a), 202, "retry replay failed");
  assert(replay.payload.data.operation_id === successor, "retry replay created another operation");
  const completed = await waitControlOperation(successor, "completed");
  assertErasedSpace(space.id, completed, fixture, "retired");
  assert(postgresScalar(`SELECT count(*) FROM private_memory_erasure_operations WHERE space_id=${sqlLiteral(space.id)}::uuid`) === "2", "expected one failed operation and one successor");
}

async function assertSSOOperationVisibility(operationID, owner, sameTeam, otherTeam) {
  const visible = await ssoRequest(owner, `/ui/api/private-memory/erasures/${operationID}`);
  assert(visible.status === 200 && visible.payload.data?.operation_id === operationID, "SSO owner could not read its erasure operation");
  assertOwnerOperationShape(visible.payload.data);
  for (const actor of [sameTeam, otherTeam]) {
    const hidden = await ssoRequest(actor, `/ui/api/private-memory/erasures/${operationID}`);
    assert(hidden.status === 404 && hidden.payload.code === "NOT_FOUND", "foreign SSO actor enumerated an owner erasure operation");
    assert(!hidden.text.includes(operationID), "foreign SSO error reflected an operation ID");
  }
}

function assertOwnerOperationShape(operation) {
  for (const field of ["team_id", "space_id", "target_credential_id", "attempt_count", "last_error_code"]) {
    assert(!Object.hasOwn(operation ?? {}, field), `owner operation exposed control-only field ${field}`);
  }
}

async function assertForeignSSOCredentialDeletionHidden(sameTeam, otherTeam, credentialID) {
  for (const [actor, key] of [[sameTeam, "foreign-same-team"], [otherTeam, "foreign-other-team"]]) {
    const response = await deleteSSOCredential(actor, credentialID, key);
    assert(response.status === 404 && response.payload.code === "NOT_FOUND", "foreign SSO actor could delete or enumerate a credential");
    assert(!response.text.includes(credentialID), "foreign SSO deletion error reflected the credential ID");
  }
}

async function waitControlOperation(operationID, expectedStatus) {
  const deadline = Date.now() + 90_000;
  while (Date.now() < deadline) {
    const response = await controlRaw(`/private-memory/erasures/${operationID}`);
    if (response.status === 200 && response.payload.data?.status === expectedStatus) return response.payload.data;
    await delay(250);
  }
  throw new Error(`private-memory operation did not reach ${expectedStatus}`);
}

function waitForSpaceOperationID(spaceID, actorClass) {
  const deadline = Date.now() + 30_000;
  while (Date.now() < deadline) {
    const id = postgresScalar(`
      SELECT COALESCE((
        SELECT id::text FROM private_memory_erasure_operations
        WHERE space_id = ${sqlLiteral(spaceID)}::uuid AND actor_class = ${sqlLiteral(actorClass)}
        ORDER BY requested_at DESC LIMIT 1
      ), '')
    `);
    if (id) return id;
    sleepSync(100);
  }
  throw new Error("retention operation was not persisted");
}

function setPrivateContentAge(spaceID, days) {
  postgresExec(`UPDATE memory_spaces SET private_content_at = now() - interval '${Number(days)} days' WHERE id = ${sqlLiteral(spaceID)}::uuid`);
}

function assertCredentialStatus(credentialID, expected) {
  const status = postgresScalar(`SELECT status FROM credentials WHERE id = ${sqlLiteral(credentialID)}::uuid`);
  assert(status === expected, `credential status was ${status}; expected ${expected}`);
}

async function assertCredentialUsable(apiKey) {
  const response = await mcpRaw(apiKey, "tools/list", {});
  assert(response.status === 200 && response.payload.result && !response.payload.error, "active credential was unusable");
}

async function assertCredentialDenied(apiKey) {
  const response = await mcpRaw(apiKey, "tools/list", {});
  assert(response.status === 401 || response.status === 403, "disabled credential remained usable");
}

async function assertPersonalReading(actor, key, sibling, own, employee) {
  const path = `/ui/api/sso/credentials/${key.credential.id}/private-memory`;
  let revision = key.credential.read_revision;
  const toggle = async (enabled) => {
    const result = await ssoRequest(actor, path, {
      method: "PATCH",
      body: { expected_team_id: actor.teamID, read_revision: revision, read_owner_notes: enabled },
    });
    assert(result.status === 200 && result.payload.data.read_revision === revision + 1, "owner consent change failed");
    revision++;
  };
  await assertTraceAbsent(key.apiKey, employee.fragmentID);
  await toggle(true);
  const visible = await recall(key.apiKey, employee.sentinel);
  assert(visible.results.some(item => item.evidence_id === employee.fragmentID), "owner note missing from delegated recall");
  const trace = await mcpToolSuccess(key.apiKey, "trace_memory", { evidence_id: employee.fragmentID });
  assert(JSON.stringify(trace).includes(employee.fragmentID), "owner note missing from delegated trace");
  const ids = [];
  let cursor;
  do {
    const page = await mcpToolSuccess(key.apiKey, "list_evidence", { space: "private", page_size: 1, cursor });
    ids.push(...page.evidence.map(item => item.evidence_id));
    assert(ids.length <= 2, "private list repeated or returned foreign evidence");
    cursor = page.next_cursor;
  } while (cursor);
  assert(ids.join() === [own.fragmentID, employee.fragmentID].sort().join(), "combined private cursor lost a writer");
  await assertPrivateRecallAbsent(sibling.apiKey, employee.sentinel);
  await assertTraceAbsent(sibling.apiKey, own.fragmentID);
  await toggle(false);
  await assertPrivateRecallAbsent(key.apiKey, employee.sentinel);
  await assertTraceAbsent(key.apiKey, employee.fragmentID);
  const isolated = await mcpToolSuccess(key.apiKey, "list_evidence", { space: "private" });
  assert(isolated.evidence.length === 1 && isolated.evidence[0].evidence_id === own.fragmentID, "withdrawal changed the key’s own space");
}

async function assertRichPrivateVisibility(owner, sameTeam, otherTeam, ownerFixture, sharedFixture) {
  const trace = await mcpToolSuccess(owner.apiKey, "trace_memory", { evidence_id: ownerFixture.fragmentID, include_evidence_content: false });
  assert(JSON.stringify(trace).includes(ownerFixture.fragmentID), "private trace positive control did not return its Evidence");
  for (const credential of [sameTeam, otherTeam]) {
    const hidden = await mcpToolRaw(credential.apiKey, "trace_memory", { evidence_id: ownerFixture.fragmentID, include_evidence_content: false });
    assert(hidden.payload.result?.isError === true || hidden.payload.error, "foreign credential traced another private Evidence");
  }
  const privateRecall = await recall(owner.apiKey, ownerFixture.sentinel);
  const privateRecallDiagnostic = {
    results: privateRecall.results?.length ?? 0,
    search_states: privateRecall.search_states ?? {},
    degradations: (privateRecall.degradations ?? []).map(({ frontier, code }) => ({ frontier, code })),
  };
  assert(JSON.stringify(privateRecall).includes(ownerFixture.sentinel), `private recall positive control did not return its fixture: ${JSON.stringify(privateRecallDiagnostic)}`);
  const sameTeamRecall = await recall(sameTeam.apiKey, ownerFixture.sentinel);
  assert(!JSON.stringify(sameTeamRecall).includes(ownerFixture.sentinel), "same-team credential recalled another private fixture");
  const otherTeamRecall = await recall(otherTeam.apiKey, ownerFixture.sentinel);
  assert(!JSON.stringify(otherTeamRecall).includes(ownerFixture.sentinel), "cross-team credential recalled another private fixture");
  const sharedRecall = await recall(owner.apiKey, sharedFixture.sentinel);
  assert(JSON.stringify(sharedRecall).includes(sharedFixture.sentinel), "private-bound credential could not recall team-shared fixture");
}

async function assertPrivateRecallAbsent(apiKey, sentinel) {
  const result = await recall(apiKey, sentinel);
  assert(!JSON.stringify(result).includes(sentinel), "erased private content remained recallable");
}

async function assertSharedRecallPreserved(apiKey, sentinel) {
  const result = await recall(apiKey, sentinel);
  assert(JSON.stringify(result).includes(sentinel), "team-shared recall changed after private erasure");
}

async function assertTraceAbsent(apiKey, evidenceID) {
  const response = await mcpToolRaw(apiKey, "trace_memory", { evidence_id: evidenceID, include_evidence_content: false });
  if (response.payload.result?.isError === true || response.payload.error) return;
  const text = response.payload.result?.content?.[0]?.text ?? "";
  assert(!text.includes(evidenceID), "erased private Evidence remained traceable");
}

async function recall(apiKey, query) {
  recalledQueries.add(query);
  return mcpToolSuccess(apiKey, "recall_memory", { query, limit: 20 });
}

async function mcpToolSuccess(apiKey, name, args) {
  const response = await mcpToolRaw(apiKey, name, args);
  assert(response.status === 200 && !response.payload.error && response.payload.result?.isError !== true, `MCP ${name} returned a bounded error`);
  const content = response.payload.result?.content?.[0]?.text;
  assert(typeof content === "string", `MCP ${name} omitted JSON content`);
  return JSON.parse(content);
}

async function mcpToolRaw(apiKey, name, args) {
  return mcpRaw(apiKey, "tools/call", { name, arguments: args });
}

async function mcpRaw(apiKey, method, params) {
  return requestJSON(`${userURL}/mcp`, {
    method: "POST",
    headers: { Authorization: `Bearer ${apiKey}` },
    body: { jsonrpc: "2.0", id: ++rpcID, method, params },
  });
}

function assertErasedSpace(spaceID, operation, fixture, lifecycle) {
  const catalog = privateMemoryManifestTables();
  const counted = Object.keys(operation.deleted_counts ?? {}).filter((table) => table !== "audit_log").sort();
  assert(JSON.stringify(counted) === JSON.stringify(catalog), "erasure deleted-count manifest did not match the live space catalog");
  postgresExec(`
    DO $private_erasure_zero$
    DECLARE
      target_table text;
      remaining bigint;
      target_space uuid := ${sqlLiteral(spaceID)}::uuid;
    BEGIN
      FOR target_table IN
        SELECT DISTINCT columns.table_name
        FROM information_schema.columns AS columns
        JOIN information_schema.tables AS tables
          ON tables.table_schema = columns.table_schema AND tables.table_name = columns.table_name
        WHERE columns.table_schema = 'public' AND columns.column_name = 'space_id'
          AND tables.table_type = 'BASE TABLE'
          AND columns.table_name NOT IN ('private_memory_erasure_operations', 'private_memory_legal_holds', 'retired_memory_spaces', 'remember_attempts')
      LOOP
        EXECUTE format('SELECT count(*) FROM %I WHERE space_id = $1', target_table) INTO remaining USING target_space;
        IF remaining <> 0 THEN
          RAISE EXCEPTION 'space-owned rows remain in %', target_table;
        END IF;
      END LOOP;
    END
    $private_erasure_zero$
  `);
  const audit = postgresRow(`
    SELECT count(*), count(*) FILTER (
      WHERE before_payload IS NULL AND after_payload IS NULL
        AND metadata = '{"private_content_erased":true}'::jsonb
    ) FROM audit_log WHERE memory_space_id = ${sqlLiteral(spaceID)}::uuid
  `);
  assert(Number(audit[0]) >= 1 && audit[0] === audit[1], "private audit payload was not reduced to a content-free tombstone");
  assertSpaceState(spaceID, lifecycle, Number(operation.target_generation) + 1);
  const tombstone = postgresScalar(`SELECT to_jsonb(operation)::text FROM private_memory_erasure_operations AS operation WHERE id = ${sqlLiteral(operation.operation_id)}::uuid`);
  for (const value of [fixture.sentinel, ...privateSentinels]) {
    assert(!tombstone.includes(value), "private content survived in an erasure tombstone");
  }
}

function assertSpaceState(spaceID, lifecycle, generation) {
  const state = postgresRow(`SELECT lifecycle_state, generation FROM memory_spaces WHERE id = ${sqlLiteral(spaceID)}::uuid`);
  assert(state[0] === lifecycle && Number(state[1]) === generation, `memory space state was ${state.join("/")}; expected ${lifecycle}/${generation}`);
}

function assertDiagnosticExpiry(fixture) {
  const row = postgresRow(`
    SELECT expires_at <= clock_timestamp()
    FROM remember_attempt_diagnostics
    WHERE team_id = ${sqlLiteral(fixture.teamID)}::uuid
      AND diagnostic_id = ${sqlLiteral(fixture.diagnosticID)}::uuid
  `);
  assert(row[0] === "t", "diagnostic expiry changed");
}

function assertPreserved(spaceID, fixture) {
  const row = postgresRow(`
    SELECT ingest.source_summary, fragment.content
    FROM knowledge_ingests AS ingest
    JOIN evidence_fragments AS fragment ON fragment.team_id = ingest.team_id AND fragment.ingest_id = ingest.ingest_id
    WHERE ingest.ingest_id = ${sqlLiteral(fixture.ingestID)}::uuid AND ingest.space_id = ${sqlLiteral(spaceID)}::uuid
  `);
  assert(row[0] === fixture.sentinel && row[1] === fixture.sentinel, "non-target memory fixture was modified or deleted");
}

function assertWriteRejected(spaceID, teamID, ownerID, generation, message) {
  const ingestID = randomUUID();
  const generationColumn = generation === null ? "" : ", space_generation";
  const generationValue = generation === null ? "" : `, ${Number(generation)}`;
  const result = postgresCommand(`
    BEGIN;
    SELECT set_config('app.tx_mode', 'system', true);
    INSERT INTO knowledge_ingests (
      team_id, ingest_id, owner_profile_id, request_hash, source_summary, status, metadata, space_id${generationColumn}
    ) VALUES (
      ${sqlLiteral(teamID)}::uuid, ${sqlLiteral(ingestID)}::uuid, ${sqlLiteral(ownerID)}::uuid,
      ${sqlLiteral(`hash-${ingestID}`)}, 'write-fence-probe', 'completed', '{}'::jsonb,
      ${sqlLiteral(spaceID)}::uuid${generationValue}
    );
    COMMIT
  `);
  assert(result.status !== 0, message);
  const errorSummary = postgresErrorSummary(result);
  assert(
    errorSummary.includes("memory space is not writable") || errorSummary.includes("memory space generation is stale"),
    `write rejection did not report the expected private-memory fence error: ${errorSummary}`,
  );
}

function seedSingleIngest(teamID, ownerID, spaceID, sentinel) {
  const ingestID = randomUUID();
  postgresExec(`
    BEGIN;
    SELECT set_config('app.tx_mode', 'system', true);
    INSERT INTO knowledge_ingests (
      team_id, ingest_id, owner_profile_id, request_hash, source_summary, status, metadata, space_id
    ) VALUES (
      ${sqlLiteral(teamID)}::uuid, ${sqlLiteral(ingestID)}::uuid, ${sqlLiteral(ownerID)}::uuid,
      ${sqlLiteral(`hash-${ingestID}`)}, ${sqlLiteral(sentinel)}, 'completed', '{}'::jsonb, ${sqlLiteral(spaceID)}::uuid
    );
    COMMIT
  `);
  return ingestID;
}

function seedSpaceContent({ teamID, ownerID, keyID, spaceID, label, rich = false }) {
  const ids = {
    ingestID: randomUUID(), fragmentID: randomUUID(), securityEventID: randomUUID(),
    evidenceSearchDocumentID: randomUUID(), diagnosticID: randomUUID(),
  };
  const sentinel = `${runID}-${label}-private-content`;
  if (label !== "team-shared") privateSentinels.add(sentinel);
  const sql = [
    "BEGIN",
    "SELECT set_config('app.tx_mode', 'system', true)",
    `INSERT INTO knowledge_ingests (
       team_id, ingest_id, owner_profile_id, idempotency_key, request_hash, source_summary,
       status, metadata, completed_at, space_id
     ) VALUES (
       ${sqlLiteral(teamID)}::uuid, ${sqlLiteral(ids.ingestID)}::uuid, ${sqlLiteral(ownerID)}::uuid,
       ${sqlLiteral(`${runID}-${label}`)}, ${sqlLiteral(`sha256:${ids.ingestID}`)}, ${sqlLiteral(sentinel)},
       'completed', '{}'::jsonb, now(), ${sqlLiteral(spaceID)}::uuid
     )`,
    ...(label === "team-shared" ? [] : [
      `INSERT INTO remember_attempts (
         team_id, attempt_id, owner_profile_id, space_id, space_generation,
         idempotency_key, request_hash, contract_version, submission_kind, outcome,
         failed_phase, error_code, public_result, evidence_count,
         document_count, assessor_turns, duration_ms, created_at, completed_at
       ) VALUES (
         ${sqlLiteral(teamID)}::uuid, ${sqlLiteral(ids.ingestID)}::uuid, ${sqlLiteral(ownerID)}::uuid,
         ${sqlLiteral(spaceID)}::uuid, (SELECT generation FROM memory_spaces WHERE id = ${sqlLiteral(spaceID)}::uuid),
         ${sqlLiteral(`${runID}-${label}-policy`)}, ${sqlLiteral(`sha256:${ids.ingestID}`)},
         'dense-mem.v2.8.0', 'remember', 'failed', 'preflight', 'submission_policy_rejected',
         '{}'::jsonb, 0, 0, 0, 0, now() - interval '8 days', now() - interval '8 days'
       )`,
      `INSERT INTO remember_attempt_diagnostics (
         team_id, diagnostic_id, attempt_id, owner_profile_id, sequence_no, kind, component,
         request_bytes, request_content_type, outcome, captured_at, expires_at
       ) VALUES (
         ${sqlLiteral(teamID)}::uuid, ${sqlLiteral(ids.diagnosticID)}::uuid, ${sqlLiteral(ids.ingestID)}::uuid,
         ${sqlLiteral(ownerID)}::uuid, 1, 'original_request', 'fixture',
         convert_to(${sqlLiteral(JSON.stringify({ name: 'remember', arguments: {} }))}, 'UTF8'), 'application/json', 'captured',
         now() - interval '8 days', now() - interval '1 day'
       )`,
    ]),
    `INSERT INTO evidence_fragments (
       team_id, fragment_id, ingest_id, owner_profile_id, evidence_index, content,
       content_hash, source_type, authority, source_ref, space_id
     ) VALUES (
       ${sqlLiteral(teamID)}::uuid, ${sqlLiteral(ids.fragmentID)}::uuid, ${sqlLiteral(ids.ingestID)}::uuid,
       ${sqlLiteral(ownerID)}::uuid, 0, ${sqlLiteral(sentinel)}, ${sqlLiteral(`sha256:${sha256(sentinel)}`)},
       'manual', 'primary', ${sqlLiteral(`${runID}:${label}`)}, ${sqlLiteral(spaceID)}::uuid
     )`,
    `INSERT INTO audit_log (
       team_id, operation, entity_type, entity_id, before_payload, after_payload, metadata, memory_space_id
     ) VALUES (
       ${sqlLiteral(teamID)}::uuid, 'PRIVATE_FIXTURE', 'memory', ${sqlLiteral(ids.ingestID)},
       jsonb_build_object('content', ${sqlLiteral(sentinel)}), jsonb_build_object('content', ${sqlLiteral(sentinel)}),
       jsonb_build_object('content', ${sqlLiteral(sentinel)}), ${sqlLiteral(spaceID)}::uuid
     )`,
  ];
  if (rich) sql.push(...richSpaceStatements({ ...ids, teamID, ownerID, keyID, spaceID, sentinel, label }));
  sql.push("COMMIT");
  postgresExec(sql.join(";\n"));
  return { ...ids, teamID, spaceID, sentinel };
}

function richSpaceStatements(ids) {
  const q = Object.fromEntries(Object.entries(ids).map(([key, value]) => [key, typeof value === "string" ? sqlLiteral(value) : value]));
  return [
    `INSERT INTO evidence_security_events (
       team_id, security_event_id, fragment_id, ingest_id, owner_profile_id, event_kind, decision, reason, metadata, space_id
     ) VALUES (${q.teamID}::uuid, ${q.securityEventID}::uuid, ${q.fragmentID}::uuid, ${q.ingestID}::uuid,
       ${q.ownerID}::uuid, 'deterministic_scan', 'pass', ${q.sentinel}, '{}'::jsonb, ${q.spaceID}::uuid)`,
    `INSERT INTO evidence_security_signals (
       team_id, security_event_id, signal_index, owner_profile_id, kind, severity, span_start, span_end, quote, metadata, space_id
     ) VALUES (${q.teamID}::uuid, ${q.securityEventID}::uuid, 0, ${q.ownerID}::uuid,
       'instruction_override', 'low', 0, char_length(${q.sentinel}), ${q.sentinel}, '{}'::jsonb, ${q.spaceID}::uuid)`,
    `INSERT INTO search_documents (
       team_id, search_document_id, owner_profile_id, source_kind, source_id, source_version,
       document_version, embedding_contract_id, embedding_dimensions, search_state,
       document_text, document_hash, metadata, space_id
     ) SELECT ${q.teamID}::uuid, ${q.evidenceSearchDocumentID}::uuid, ${q.ownerID}::uuid, 'evidence',
       ${q.fragmentID}::uuid, 1, 1, embedding_contract_id, dimensions, 'current', ${q.sentinel},
       ${sqlLiteral(`sha256:${sha256(ids.sentinel)}`)}, jsonb_build_object('content', ${q.sentinel}), ${q.spaceID}::uuid
       FROM embedding_contracts ORDER BY created_at DESC LIMIT 1`,
  ];
}

function privateMemoryManifestTables() {
  if (manifestTables) return manifestTables;
  const value = postgresScalar(`
    SELECT COALESCE(string_agg(table_name, ',' ORDER BY table_name), '')
    FROM (
      SELECT DISTINCT columns.table_name
      FROM information_schema.columns AS columns
      JOIN information_schema.tables AS tables
        ON tables.table_schema = columns.table_schema AND tables.table_name = columns.table_name
      WHERE columns.table_schema = 'public' AND columns.column_name = 'space_id'
        AND tables.table_type = 'BASE TABLE'
          AND columns.table_name NOT IN (
            'private_memory_erasure_operations', 'private_memory_legal_holds', 'retired_memory_spaces',
            'private_retirement_intents',
            'team_transfer_copies', 'team_transfer_privacy_operations',
            'team_transfer_privacy_targets', 'team_transfer_privacy_hold_spaces',
            'team_transfer_fragments', 'team_transfer_record_copies',
            'team_transfer_rebuild_documents', 'team_transfer_rebuild_history'
          )
        UNION
        SELECT table_name
        FROM information_schema.tables
        WHERE table_schema = 'public'
          AND table_type = 'BASE TABLE'
          AND table_name IN ('remember_attempt_events', 'remember_attempt_diagnostics', 'semantic_assessments')
      ) AS catalog
  `);
  manifestTables = value ? value.split(",") : [];
  assert(!manifestTables.includes("recall_feedback_events"), "retired Recall feedback remains in the erasure catalog");
  assert(manifestTables.length === 30, "live Evidence-only private-memory manifest differs from its closed final catalog");
  for (const table of ["remember_submitted_items", "remember_item_partitions", "remember_headings", "recall_heading_vectors"]) {
    assert(manifestTables.includes(table), `Remember table ${table} is absent from private-memory erasure`);
  }
  return manifestTables;
}

function assertNoPrivateContentInTombstones() {
  const persisted = postgresScalar(`
    SELECT concat_ws(E'\n',
      COALESCE(string_agg(to_jsonb(operation)::text, E'\n'), ''),
      COALESCE((SELECT string_agg(to_jsonb(hold)::text, E'\n') FROM private_memory_legal_holds AS hold), ''),
      COALESCE((SELECT string_agg(to_jsonb(run)::text, E'\n') FROM private_memory_retention_runs AS run), ''),
      COALESCE((SELECT string_agg(to_jsonb(audit)::text, E'\n')
        FROM audit_log AS audit
        WHERE metadata = '{"private_content_erased":true}'::jsonb), '')
    ) FROM private_memory_erasure_operations AS operation
  `);
  for (const sentinel of privateSentinels) assert(!persisted.includes(sentinel), "private content survived in a retained tombstone");
}

function assertNoSensitiveLogs() {
  const result = composeCommand(["logs", "--no-color", "server"], 20 * 1024 * 1024);
  if (result.status !== 0) throw new Error("could not inspect server logs for private-memory leakage");
  const logs = `${result.stdout}\n${result.stderr}`;
  // Only fixed labels may escape this check. Never print a line, matched value or parsed object.
  const events = new Set(["http_request", "control_http_request", "mcp_request", "mcp_response",
    "provider_exchange", "embedding_request", "recall_query", "recall_memory", "list_evidence",
    "trace_evidence_selection", "team_deletion", "private_memory_erasure", "sql_query",
    "sso_lookup_exchange", "provider_request", "provider_response", "mcp_tool_call",
    "ai_exchange_payload", "decision.exchange.payload", "recall_conflict_selection", "recall_ranked_candidates",
    "recall_expansion_candidates", "recall_topic_selection_payload", "recall_topic_filter_payload", "recall_hop_assessment"]);
  const matches = new Set();
  for (const value of [...privateSentinels, ...sensitiveValues]) {
    if (!logs.includes(value)) continue;
    const category = sensitiveValues.has(value) ? "credential" : recalledQueries.has(value) ? "recall-input" : "stored-content";
    const matching = logs.split("\n").filter(line => line.includes(value));
    if (!matching.length) matches.add(`${category}/multiline`);
    for (const line of matching) {
      let event = "unstructured";
      try {
        const record = JSON.parse(line.slice(line.indexOf("{")));
        event = events.has(record.msg) ? record.msg : "other-event";
        if (["request", "response"].includes(record.direction)) event += "/" + record.direction;
      } catch { /* Keep the fixed fallback. */ }
      matches.add(`${category}/${event}`);
    }
  }
  assert(matches.size === 0, `private content or credential material crossed the server log boundary (${[...matches].join(", ")})`);
}

async function acquireKnowledgeIngestLock() {
  if (tableLock) throw new Error("knowledge-ingest lock already held");
  const applicationName = `private-erasure-lock-${randomUUID()}`;
  const args = [
    "compose", "-p", composeProject, "-f", composeFile, "exec", "-T", "-e", `PGAPPNAME=${applicationName}`,
    "postgres", "sh", "-ec",
    'psql -X -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -c "BEGIN; LOCK TABLE knowledge_ingests IN ACCESS EXCLUSIVE MODE; SELECT pg_sleep(3600); COMMIT"',
  ];
  const child = spawn("docker", args, { cwd: repositoryRoot(), stdio: ["ignore", "pipe", "pipe"] });
  tableLock = { applicationName, child };
  const deadline = Date.now() + 30_000;
  while (Date.now() < deadline) {
    const held = postgresScalar(`
      SELECT EXISTS (
        SELECT 1 FROM pg_locks AS lock
        JOIN pg_stat_activity AS activity ON activity.pid = lock.pid
        WHERE activity.application_name = ${sqlLiteral(applicationName)}
          AND lock.relation = 'knowledge_ingests'::regclass
          AND lock.mode = 'AccessExclusiveLock' AND lock.granted
      )
    `);
    if (held === "t" || held === "true") return;
    if (child.exitCode !== null) throw new Error("knowledge-ingest lock process exited early");
    await delay(100);
  }
  throw new Error("timed out acquiring knowledge-ingest erasure fixture lock");
}

async function releaseKnowledgeIngestLock() {
  if (!tableLock) return;
  const { applicationName, child } = tableLock;
  tableLock = null;
  postgresCommand(`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = ${sqlLiteral(applicationName)} AND pid <> pg_backend_pid()`);
  child.kill("SIGTERM");
  await Promise.race([
    new Promise((resolve) => child.once("exit", resolve)),
    delay(5_000),
  ]);
}

function stopServer() {
  const result = composeCommand(["stop", "-t", "3", "server"]);
  if (result.status !== 0) throw new Error("could not stop server for erasure worker recovery");
  serverStopped = true;
}

function startServer() {
  const result = composeCommand(["start", "server"]);
  if (result.status !== 0) throw new Error("could not restart server for erasure worker recovery");
  serverStopped = false;
}

async function waitForServerReady() {
  const deadline = Date.now() + 90_000;
  let lastState = "no response";
  while (Date.now() < deadline) {
    try {
      const health = await fetch(`${userURL}/health`);
      const control = await fetch(`${controlURL}/control/api/session`, { headers: { Authorization: `Bearer ${controlToken}` } });
      if (health.ok && control.ok) return;
      lastState = `health=${health.status},control=${control.status}`;
    } catch (error) {
      lastState = error instanceof Error ? error.name : "request failed";
    }
    await delay(250);
  }
  throw new Error(`server did not become ready after erasure worker restart (${lastState})`);
}

async function expectStatus(responsePromise, expected, message) {
  const response = await responsePromise;
  assert(response.status === expected, message);
  return response;
}

async function apiRequest(apiKey, path, options = {}) {
  return requestJSON(`${userURL}${path}`, {
    ...options,
    headers: { Authorization: `Bearer ${apiKey}`, ...(options.headers ?? {}) },
  });
}

async function ssoRequest(actor, path, options = {}) {
  return requestJSON(`${userURL}${path}`, {
    ...options,
    headers: {
      Cookie: `dense_mem_sso_session=${actor.sessionToken}; dense_mem_sso_csrf=${actor.csrfToken}`,
      "X-Dense-Mem-CSRF": actor.csrfToken,
      ...(options.headers ?? {}),
    },
  });
}

async function controlJSON(path, options = {}) {
  const response = await controlRaw(path, options);
  if (response.status < 200 || response.status > 299) throw new Error(`control ${path} returned HTTP ${response.status}; response body redacted`);
  return response.payload;
}

async function controlRaw(path, options = {}) {
  return requestJSON(`${controlURL}/control/api${path}`, {
    ...options,
    headers: { Authorization: `Bearer ${controlToken}`, ...(options.headers ?? {}) },
  });
}

async function requestJSON(url, options = {}) {
  const headers = { Accept: "application/json", ...(options.headers ?? {}) };
  let body;
  if (options.body !== undefined) {
    headers["Content-Type"] = "application/json";
    body = typeof options.body === "string" ? options.body : JSON.stringify(options.body);
  }
  if (options.idempotencyKey !== undefined) headers["Idempotency-Key"] = options.idempotencyKey;
  const response = await fetch(url, { method: options.method ?? "GET", headers, body });
  const text = await response.text();
  let payload = {};
  try {
    payload = text ? JSON.parse(text) : {};
  } catch {
    throw new Error(`HTTP ${response.status} returned non-JSON content`);
  }
  return { status: response.status, payload, text };
}

function postgresRow(sql) {
  const output = postgresScalar(sql);
  return output.split("|");
}

function postgresScalar(sql) {
  const result = postgresCommand(sql);
  if (result.status !== 0) throw new Error("PostgreSQL private-memory fixture query failed; output redacted");
  return result.stdout.trim();
}

function postgresExec(sql) {
  const result = postgresCommand(sql);
  if (result.status !== 0) throw new Error(`PostgreSQL private-memory fixture mutation failed: ${postgresErrorSummary(result)}`);
}

function postgresErrorSummary(result) {
  const line = String(result.stderr ?? "").split(/\r?\n/).find((item) => item.includes("ERROR:"));
  if (!line) return "error output redacted";
  let summary = line.trim();
  for (const value of [runID, ...privateSentinels, ...sensitiveValues]) {
    summary = summary.replaceAll(value, "[redacted]");
  }
  return summary.slice(0, 500);
}

function postgresCommand(sql) {
  return spawnSync("docker", [
    "compose", "-p", composeProject, "-f", composeFile, "exec", "-T", "-e", "PGOPTIONS=-c app.storage_layout=feature-storage-v1 -c app.topic_layout=topic-storage-v1", "postgres", "sh", "-ec",
    'psql -X -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -At -F "|" -c "$1"',
    "private-memory-erasure-e2e", sql,
  ], { cwd: repositoryRoot(), encoding: "utf8", maxBuffer: 20 * 1024 * 1024 });
}

function composeCommand(args, maxBuffer = 2 * 1024 * 1024) {
  return spawnSync("docker", ["compose", "-p", composeProject, "-f", composeFile, ...args], {
    cwd: repositoryRoot(), encoding: "utf8", maxBuffer,
  });
}

function repositoryRoot() {
  return fileURLToPath(new URL("../..", import.meta.url));
}

function sha256(value) {
  return createHash("sha256").update(value).digest("hex");
}

function sqlLiteral(value) {
  return `'${String(value).replaceAll("'", "''")}'`;
}

function requiredEnv(name) {
  const value = process.env[name];
  if (!value) throw new Error(`${name} is required`);
  return value;
}

function requiredString(value, label) {
  if (typeof value !== "string" || !value) throw new Error(`${label} missing`);
  return value;
}

function requiredObject(value, label) {
  if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error(`${label} missing`);
  return value;
}

function assert(condition, message) {
  if (!condition) throw new Error(message);
}

function delay(milliseconds) {
  return new Promise((resolve) => setTimeout(resolve, milliseconds));
}

function sleepSync(milliseconds) {
  Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, milliseconds);
}
