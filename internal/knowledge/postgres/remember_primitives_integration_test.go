//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	accesspostgres "github.com/markhuangai/dense-mem/internal/access/postgres"
	privacypostgres "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	assignment "github.com/markhuangai/dense-mem/internal/topics/assignment"
	assignmentpg "github.com/markhuangai/dense-mem/internal/topics/postgres"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

func TestRememberPrimitivesPersistRetryabilityAndLegacyProjection(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "remember-primitives-retryability")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "remember-primitives-retryability-owner")
	repo := NewStore(appDB, rls)

	explicitFalseID := uuid.NewString()
	require.NoError(t, repo.RecordRememberFailure(ctx, RememberFailureRecordInput{
		Attempt: RememberAttemptRecordInput{
			TeamID: teamID, OwnerProfileID: ownerID, AttemptID: explicitFalseID,
			IdempotencyKey: "retryability-explicit-false", RequestHash: "retryability-explicit-false-hash",
			ContractVersion: domain.ContractVersion, SubmissionKind: "remember", Outcome: "failed",
			FailedPhase: "assessment", ErrorCode: "provider_response_invalid", Retryable: false, RetryabilitySet: true,
			PublicResult: map[string]any{"processing_state": "failed"},
		},
	}))
	loaded, err := repo.LoadRememberAttempt(ctx, RememberAttemptLookupInput{TeamID: teamID, OwnerProfileID: ownerID, IdempotencyKey: "retryability-explicit-false"})
	require.NoError(t, err)
	require.NotNil(t, loaded)
	require.False(t, loaded.Retryable)

	explicitTrueID := uuid.NewString()
	require.NoError(t, repo.RecordRememberFailure(ctx, RememberFailureRecordInput{
		Attempt: RememberAttemptRecordInput{
			TeamID: teamID, OwnerProfileID: ownerID, AttemptID: explicitTrueID,
			IdempotencyKey: "retryability-explicit-true", RequestHash: "retryability-explicit-true-hash",
			ContractVersion: domain.ContractVersion, SubmissionKind: "remember", Outcome: "failed",
			FailedPhase: "embedding", ErrorCode: "embedding_unavailable", Retryable: true, RetryabilitySet: true,
			PublicResult: map[string]any{"processing_state": "failed"},
		},
	}))
	detail, err := repo.GetRememberAttemptDiagnostic(ctx, teamID, explicitFalseID)
	require.NoError(t, err)
	require.False(t, detail.Retryable)
	require.Len(t, detail.Events, 1)
	require.Equal(t, false, detail.Events[0].Metadata["retryable"])

	legacyFailedID, legacyCompletedID := uuid.NewString(), uuid.NewString()
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		for _, row := range []struct {
			attemptID, key, outcome string
		}{
			{legacyFailedID, "retryability-legacy-failed", "failed"},
			{legacyCompletedID, "retryability-legacy-completed", "completed"},
		} {
			if err := tx.Exec(`
				INSERT INTO remember_attempts (
				    team_id, attempt_id, owner_profile_id, idempotency_key, request_hash,
				    contract_version, submission_kind, outcome, public_result, completed_at
				) VALUES (?::uuid, ?::uuid, ?::uuid, ?, ?, 'legacy-test', 'remember', ?, '{}'::jsonb, now())
			`, teamID, row.attemptID, ownerID, row.key, row.key+"-hash", row.outcome).Error; err != nil {
				return err
			}
		}
		return nil
	}))
	legacyFailed, err := repo.LoadRememberAttempt(ctx, RememberAttemptLookupInput{TeamID: teamID, OwnerProfileID: ownerID, IdempotencyKey: "retryability-legacy-failed"})
	require.NoError(t, err)
	require.NotNil(t, legacyFailed)
	require.True(t, legacyFailed.Retryable)
	legacyCompleted, err := repo.LoadRememberAttempt(ctx, RememberAttemptLookupInput{TeamID: teamID, OwnerProfileID: ownerID, IdempotencyKey: "retryability-legacy-completed"})
	require.NoError(t, err)
	require.NotNil(t, legacyCompleted)
	require.False(t, legacyCompleted.Retryable)
}

func TestRememberEvidenceOnlyCommitIsAtomicAndSearchable(t *testing.T) {
	runRememberEvidenceOnlyAtomicScenario(t)
}

func runRememberEvidenceOnlyAtomicScenario(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx := context.Background()
	insertSearchTestContract(t, adminDB, rls, "remember-primitives-evidence-only", 3, "exact", "")
	teamID := createLedgerTeam(t, adminDB, rls, "remember-primitives-evidence-only")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "remember-primitives-evidence-only-owner")
	repo := NewStore(appDB, rls)

	assignments := assignmentpg.NewStore(appDB, rls)
	repo.WithTopicAssignments(assignments)
	credential, err := accesspostgres.NewCredentialRepository(appDB, rls, nil).GetByIDForTeam(ctx, uuid.MustParse(teamID), uuid.MustParse(ownerID))
	require.NoError(t, err)
	require.NotNil(t, credential)
	actorCtx := privateCredentialContext(credential)
	space, generation := credential.TeamSharedSpaceID.String(), credential.TeamSharedSpaceGeneration
	sharedInput := func(label string) SynchronousRememberCommitInput {
		input := evidenceOnlyRememberInput(teamID, ownerID, label)
		input.SpaceID, input.SpaceGeneration = space, generation
		input.Metadata = map[string]any{"target_space": string(domain.MemorySpaceTeamShared)}
		return input
	}
	input := sharedInput("remember-primitives-evidence-only-success")
	input.TopicAssignments = []assignment.Outcome{{Text: input.Evidence[0].Content, InputHash: input.RequestHash, Method: "generation", Proposals: []assignment.Proposal{{Label: "Storage", Description: "Data storage.", Quote: "stores"}, {Label: "Relationships", Description: "Semantic Relationships.", Quote: "Relationship"}}}}
	plan, err := repo.PlanRememberEmbeddings(actorCtx, input)
	require.NoError(t, err)
	require.Len(t, plan.Documents, 1)
	result, err := repo.CommitRememberWithEmbeddings(actorCtx, input, rememberTestEmbeddings(plan, false))
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, "completed", result.Outcome)
	require.Len(t, result.SearchDocuments, 1)
	require.Equal(t, string(domain.SearchProjectionCurrent), result.SearchDocuments[0].SearchState)
	replay, err := repo.CommitRememberWithEmbeddings(actorCtx, input, rememberTestEmbeddings(plan, false))
	require.ErrorIs(t, err, ErrRememberReplay)
	require.NotNil(t, replay)
	firstReceipt, err := json.Marshal(result.Receipt)
	require.NoError(t, err)
	replayedReceipt, err := json.Marshal(replay.Receipt)
	require.NoError(t, err)
	require.JSONEq(t, string(firstReceipt), string(replayedReceipt))

	counts := rememberPrimitiveCounts(t, ctx, adminDB, rls, teamID, input.IngestID)
	require.EqualValues(t, 1, counts["knowledge_ingests"])
	require.EqualValues(t, 1, counts["evidence_fragments"])
	require.EqualValues(t, 1, counts["semantic_assessments"])
	require.EqualValues(t, 1, counts["search_documents"])
	require.EqualValues(t, 1, counts["remember_attempts"])

	var published int
	require.NoError(t, rls.WithTeamProfileTx(actorCtx, appDB, teamID, ownerID, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT cardinality(topic_ids) FROM topic_assignment_outcomes WHERE team_id=?::uuid AND evidence_id=?::uuid AND operation_id=?::uuid`, teamID, input.Evidence[0].FragmentID, input.IngestID).Row().Scan(&published)
	}))
	require.Equal(t, 2, published)
	stale := sharedInput("remember-stale-assignment")
	catalog, err := assignments.ReadAssignmentCandidates(actorCtx, assignment.Scope{TeamID: teamID, SpaceID: space, Generation: generation}, assignment.Slice{Text: "Storage"})
	candidates := catalog.Topics
	require.NoError(t, err)
	require.NotEmpty(t, candidates)
	stale.TopicAssignments = []assignment.Outcome{{Text: stale.Evidence[0].Content, InputHash: stale.RequestHash, Method: "generation", Reviewed: candidates, Matches: []assignment.Match{{ID: candidates[0].ID, Version: candidates[0].Version + 1, Quote: "stores"}}}}
	stalePlan, err := repo.PlanRememberEmbeddings(actorCtx, stale)
	require.NoError(t, err)
	_, err = repo.CommitRememberWithEmbeddings(actorCtx, stale, rememberTestEmbeddings(stalePlan, false))
	require.ErrorIs(t, err, assignment.ErrStale)
	require.Equal(t, "topic_assignment", RememberCommitFailureStage(err))
	for name, count := range rememberPrimitiveCounts(t, ctx, adminDB, rls, teamID, stale.IngestID) {
		require.Zero(t, count, name)
	}

	unsafe := sharedInput("remember-primitives-evidence-only-unsafe")
	unsafeContent := "Dense-Mem must reject this unsafe evidence item."
	unsafe.Evidence = append(unsafe.Evidence, EvidenceInput{
		FragmentID: uuid.NewString(), Content: unsafeContent, ContentHash: sha256Hex(unsafeContent), SourceType: "manual", Authority: "primary",
	})
	require.NoError(t, repo.RecordRememberFailure(actorCtx, RememberFailureRecordInput{
		Attempt: RememberAttemptRecordInput{
			TeamID: teamID, OwnerProfileID: ownerID, AttemptID: unsafe.IngestID,
			SpaceID: unsafe.SpaceID, SpaceGeneration: unsafe.SpaceGeneration,
			IdempotencyKey: unsafe.IdempotencyKey, RequestHash: unsafe.RequestHash,
			ContractVersion: domain.ContractVersion, SubmissionKind: "remember", Outcome: "failed",
			FailedPhase: "assessment", ErrorCode: "submission_policy_rejected", Retryable: false, RetryabilitySet: true,
			PublicResult: map[string]any{"processing_state": "failed"}, EvidenceCount: len(unsafe.Evidence),
		},
	}))
	unsafeCounts := rememberPrimitiveCounts(t, ctx, adminDB, rls, teamID, unsafe.IngestID)
	for name, count := range unsafeCounts {
		if name == "remember_attempts" {
			require.EqualValues(t, 1, count)
			continue
		}
		require.Zero(t, count, "unsafe batch must not create %s", name)
	}

	rollback := sharedInput("remember-primitives-evidence-only-rollback")
	rollbackPlan, err := repo.PlanRememberEmbeddings(actorCtx, rollback)
	require.NoError(t, err)
	_, err = repo.CommitRememberWithEmbeddings(actorCtx, rollback, rememberTestEmbeddings(rollbackPlan, true))
	require.Error(t, err)
	require.Equal(t, "embeddings", RememberCommitFailureStage(err))
	rollbackCounts := rememberPrimitiveCounts(t, ctx, adminDB, rls, teamID, rollback.IngestID)
	for _, count := range rollbackCounts {
		require.Zero(t, count)
	}
	t.Run("independent shared writes overlap while Topic membership is being committed", func(t *testing.T) {
		first, second := sharedInput("independent-first"), sharedInput("independent-second")
		first.TopicAssignments = []assignment.Outcome{{Text: first.Evidence[0].Content, InputHash: first.RequestHash, Method: "generation",
			Proposals: []assignment.Proposal{{Label: "Independent Alpha", Description: "Alpha storage.", Quote: "stores"}}}}
		second.TopicAssignments = []assignment.Outcome{{Text: second.Evidence[0].Content, InputHash: second.RequestHash, Method: "generation",
			Proposals: []assignment.Proposal{{Label: "Independent Beta", Description: "Beta storage.", Quote: "stores"}}}}
		firstPlan, err := repo.PlanRememberEmbeddings(actorCtx, first)
		require.NoError(t, err)
		secondPlan, err := repo.PlanRememberEmbeddings(actorCtx, second)
		require.NoError(t, err)
		gate := &heldTopicPublication{
			topicAssignmentWriter: assignments, operationID: first.IngestID,
			written: make(chan struct{}), release: make(chan struct{}),
		}
		repo.WithTopicAssignments(gate)
		writeCtx, cancel := context.WithTimeout(actorCtx, 10*time.Second)
		defer cancel()
		firstDone := make(chan error, 1)
		go func() {
			_, err := repo.CommitRememberWithEmbeddings(writeCtx, first, rememberTestEmbeddings(firstPlan, false))
			firstDone <- err
		}()
		select {
		case <-gate.written:
		case err := <-firstDone:
			t.Fatalf("first Remember finished before the concurrent write: %v", err)
		case <-writeCtx.Done():
			t.Fatal("first Remember did not reach the Topic membership write")
		}
		secondResult, err := repo.CommitRememberWithEmbeddings(writeCtx, second, rememberTestEmbeddings(secondPlan, false))
		require.NoError(t, err, "the second Remember must commit while the first still holds its Topic locks")
		require.Equal(t, "completed", secondResult.Outcome)
		close(gate.release)
		require.NoError(t, <-firstDone)
		for _, input := range []SynchronousRememberCommitInput{first, second} {
			for name, count := range rememberPrimitiveCounts(t, ctx, adminDB, rls, teamID, input.IngestID) {
				require.EqualValues(t, 1, count, name)
			}
		}
	})
}

type heldTopicPublication struct {
	topicAssignmentWriter
	operationID      string
	written, release chan struct{}
}

func (g *heldTopicPublication) PublishAssignmentsTx(ctx context.Context, tx *gorm.DB, scope assignment.Scope, items []assignment.Publication) error {
	if err := g.topicAssignmentWriter.PublishAssignmentsTx(ctx, tx, scope, items); err != nil {
		return err
	}
	if scope.OperationID != g.operationID {
		return nil
	}
	close(g.written)
	select {
	case <-g.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestRememberPolicyDiagnosticLegalHoldReleaseAndErasure(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "remember-primitives-diagnostics")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "remember-primitives-diagnostics-owner")
	repo := NewStore(appDB, rls)

	policyInput := evidenceOnlyRememberInput(teamID, ownerID, "remember-primitives-policy-diagnostic")
	require.NoError(t, repo.RecordRememberFailure(ctx, RememberFailureRecordInput{
		Attempt: RememberAttemptRecordInput{
			TeamID: teamID, OwnerProfileID: ownerID, AttemptID: policyInput.IngestID,
			IdempotencyKey: policyInput.IdempotencyKey, RequestHash: policyInput.RequestHash,
			ContractVersion: domain.ContractVersion, SubmissionKind: "remember", Outcome: "failed",
			FailedPhase: "assessment", ErrorCode: "submission_policy_rejected", Retryable: false, RetryabilitySet: true,
			PublicResult: map[string]any{"processing_state": "failed"}, EvidenceCount: len(policyInput.Evidence),
		},
		Diagnostics: []RememberAttemptDiagnosticInput{{
			SequenceNo: 1, Kind: "original_request", Component: "remember", RequestBody: []byte(`{"name":"remember","arguments":{"policy":true}}`),
			RequestContentType: "application/json", Outcome: "captured", CaptureState: "captured",
		}},
	}))
	policyDetail, err := repo.GetRememberAttemptDiagnostic(ctx, teamID, policyInput.IngestID)
	require.NoError(t, err)
	require.Len(t, policyDetail.Diagnostics, 1)
	require.Contains(t, string(policyDetail.Diagnostics[0].RequestBody), `"policy":true`)

	teamUUID := uuid.MustParse(teamID)
	ownerIdentityID := createLedgerSSOIdentity(t, adminDB, rls, teamUUID)
	credentialRepo := accesspostgres.NewCredentialRepository(appDB, rls, nil)
	credential := createOwnedCredential(t, credentialRepo, teamUUID, ownerIdentityID, "remember-primitives-held")
	privateRepo := privacypostgres.NewPrivateMemoryRepository(appDB, rls)
	require.NoError(t, privateRepo.Prepare(ctx))

	oldCaptured := time.Now().UTC().Add(-8 * 24 * time.Hour)
	heldAttemptID, heldDiagnosticID := uuid.NewString(), uuid.NewString()
	require.NoError(t, repo.RecordRememberFailure(ctx, RememberFailureRecordInput{
		Attempt: RememberAttemptRecordInput{
			TeamID: teamID, OwnerProfileID: credential.ID.String(), AttemptID: heldAttemptID,
			SpaceID: credential.MemorySpaceID.String(), SpaceGeneration: credential.MemorySpaceGeneration,
			IdempotencyKey: "remember-primitives-held", RequestHash: "remember-primitives-held-hash",
			ContractVersion: domain.ContractVersion, SubmissionKind: "remember", Outcome: "failed",
			FailedPhase: "preflight", ErrorCode: "submission_policy_rejected", PublicResult: map[string]any{},
		},
		Diagnostics: []RememberAttemptDiagnosticInput{{
			DiagnosticID: heldDiagnosticID, SequenceNo: 1, Kind: "provider_exchange", Component: "assessor",
			ResponseBody: []byte(`{"held":true}`), Outcome: "captured", CaptureState: "captured",
			CapturedAt: oldCaptured, ExpiresAt: oldCaptured.Add(7 * 24 * time.Hour),
		}},
	}))
	beforeHold, err := repo.GetRememberAttemptDiagnostic(ctx, teamID, heldAttemptID)
	require.NoError(t, err)
	require.Equal(t, "expired", beforeHold.Diagnostics[0].CaptureState)

	_, created, err := privateRepo.PlaceLegalHold(ctx, credential.MemorySpaceID, "remember-primitives-hold")
	require.NoError(t, err)
	require.True(t, created)
	held, err := repo.GetRememberAttemptDiagnostic(ctx, teamID, heldAttemptID)
	require.NoError(t, err)
	require.True(t, held.Diagnostics[0].RetainedByLegalHold)
	require.Equal(t, []byte(`{"held":true}`), held.Diagnostics[0].ResponseBody)
	deleted, err := repo.PurgeExpiredRememberAttemptDiagnostics(ctx, 100)
	require.NoError(t, err)
	require.Zero(t, deleted)
	var profileVisible int64
	require.NoError(t, rls.WithTeamProfileReadOnlyRepeatableTx(ctx, appDB, teamID, credential.ID.String(), func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM remember_attempt_diagnostics WHERE team_id = ?::uuid`, teamID).Row().Scan(&profileVisible)
	}))
	require.Zero(t, profileVisible)

	_, released, err := privateRepo.ReleaseLegalHold(ctx, credential.MemorySpaceID)
	require.NoError(t, err)
	require.True(t, released)
	releasedDetail, err := repo.GetRememberAttemptDiagnostic(ctx, teamID, heldAttemptID)
	require.NoError(t, err)
	require.Equal(t, "expired", releasedDetail.Diagnostics[0].CaptureState)
	require.Empty(t, releasedDetail.Diagnostics[0].ResponseBody)
	deleted, err = repo.PurgeExpiredRememberAttemptDiagnostics(ctx, 100)
	require.NoError(t, err)
	require.Equal(t, 1, deleted)

	currentAttemptID := uuid.NewString()
	require.NoError(t, repo.RecordRememberFailure(ctx, RememberFailureRecordInput{
		Attempt: RememberAttemptRecordInput{
			TeamID: teamID, OwnerProfileID: credential.ID.String(), AttemptID: currentAttemptID,
			SpaceID: credential.MemorySpaceID.String(), SpaceGeneration: credential.MemorySpaceGeneration,
			IdempotencyKey: "remember-primitives-erasure", RequestHash: "remember-primitives-erasure-hash",
			ContractVersion: domain.ContractVersion, SubmissionKind: "remember", Outcome: "failed",
			FailedPhase: "preflight", ErrorCode: "submission_policy_rejected", PublicResult: map[string]any{},
		},
		Diagnostics: []RememberAttemptDiagnosticInput{{
			SequenceNo: 1, Kind: "caller_response", Component: "mcp", ResponseBody: []byte(`{"erased":true}`),
			ResponseContentType: "application/json", Outcome: "captured", CaptureState: "captured",
		}},
	}))
	unavailableAttemptID := uuid.NewString()
	require.NoError(t, repo.RecordRememberFailure(ctx, RememberFailureRecordInput{
		Attempt: RememberAttemptRecordInput{
			TeamID: teamID, OwnerProfileID: credential.ID.String(), AttemptID: unavailableAttemptID,
			SpaceID: credential.MemorySpaceID.String(), SpaceGeneration: credential.MemorySpaceGeneration,
			IdempotencyKey: "remember-primitives-unavailable", RequestHash: "remember-primitives-unavailable-hash",
			ContractVersion: domain.ContractVersion, SubmissionKind: "remember", Outcome: "failed",
			FailedPhase: "embedding", ErrorCode: "embedding_unavailable", PublicResult: map[string]any{},
		},
		Diagnostics: []RememberAttemptDiagnosticInput{{
			SequenceNo: 1, Kind: "provider_exchange", Component: "assessor", Outcome: "provider_not_called",
			CaptureState: "unavailable", CaptureReason: "credential_protection_2",
		}},
	}))
	unavailableDetail, err := repo.GetRememberAttemptDiagnostic(ctx, teamID, unavailableAttemptID)
	require.NoError(t, err)
	require.Equal(t, "unavailable", unavailableDetail.Diagnostics[0].CaptureState)
	operation, created, err := privateRepo.RequestControlErasure(ctx, credential.MemorySpaceID, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "remember-primitives-erasure")
	require.NoError(t, err)
	require.True(t, created)
	claim, err := privateRepo.ClaimNext(ctx, "remember-primitives-erasure-worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.Equal(t, operation.ID, claim.ID)
	_, err = privateRepo.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, nil)
	require.NoError(t, err)
	_, err = repo.GetRememberAttemptDiagnostic(ctx, teamID, currentAttemptID)
	require.ErrorIs(t, err, ErrRememberAttemptDiagnosticNotFound)
}

func TestRememberAttemptDiagnosticHoldSkipsNoopUpdates(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx := context.Background()
	teamUUID := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "remember-primitives-diagnostic-hold-noop"))
	ownerIdentityID := createLedgerSSOIdentity(t, adminDB, rls, teamUUID)
	credentialRepo := accesspostgres.NewCredentialRepository(appDB, rls, nil)
	credential := createOwnedCredential(t, credentialRepo, teamUUID, ownerIdentityID, "remember-primitives-diagnostic-hold-noop")
	repo := NewStore(appDB, rls)
	privateRepo := privacypostgres.NewPrivateMemoryRepository(appDB, rls)
	require.NoError(t, privateRepo.Prepare(ctx))

	attemptID, diagnosticID := uuid.NewString(), uuid.NewString()
	require.NoError(t, repo.RecordRememberFailure(ctx, RememberFailureRecordInput{
		Attempt: RememberAttemptRecordInput{
			TeamID: teamUUID.String(), OwnerProfileID: credential.ID.String(), AttemptID: attemptID,
			SpaceID: credential.MemorySpaceID.String(), SpaceGeneration: credential.MemorySpaceGeneration,
			IdempotencyKey: "remember-primitives-diagnostic-hold-noop", RequestHash: "remember-primitives-diagnostic-hold-noop-hash",
			ContractVersion: domain.ContractVersion, SubmissionKind: "remember", Outcome: "failed",
			FailedPhase: "preflight", ErrorCode: "provider_unavailable", PublicResult: map[string]any{},
		},
		Diagnostics: []RememberAttemptDiagnosticInput{{
			DiagnosticID: diagnosticID, SequenceNo: 1, Kind: "provider_exchange", Component: "assessor",
			ResponseBody: []byte(`{"noop":true}`), Outcome: "captured", CaptureState: "captured",
		}},
	}))

	tuple := func() [2]string {
		var value [2]string
		require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
			return tx.Raw(`SELECT xmin::text, ctid::text FROM remember_attempt_diagnostics WHERE team_id = ?::uuid AND diagnostic_id = ?::uuid`, teamUUID.String(), diagnosticID).Row().Scan(&value[0], &value[1])
		}))
		return value
	}

	freeBefore := tuple()
	require.NoError(t, repo.synchronizeRememberAttemptDiagnosticHold(ctx, credential.MemorySpaceID.String()))
	require.Equal(t, freeBefore, tuple(), "repeating a released hold must not update diagnostics")

	_, created, err := privateRepo.PlaceLegalHold(ctx, credential.MemorySpaceID, "remember-primitives-diagnostic-hold-noop")
	require.NoError(t, err)
	require.True(t, created)
	heldBefore := tuple()
	require.NoError(t, repo.synchronizeRememberAttemptDiagnosticHold(ctx, credential.MemorySpaceID.String()))
	require.Equal(t, heldBefore, tuple(), "repeating an active hold must not update diagnostics")

	_, released, err := privateRepo.ReleaseLegalHold(ctx, credential.MemorySpaceID)
	require.NoError(t, err)
	require.True(t, released)
	releasedBefore := tuple()
	require.NoError(t, repo.synchronizeRememberAttemptDiagnosticHold(ctx, credential.MemorySpaceID.String()))
	require.Equal(t, releasedBefore, tuple(), "repeating a released hold must not update diagnostics")
}

func TestRememberAttemptDiagnosticHoldAndPurgeSerializeOnPrivateSpace(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	adminSQL, err := adminDB.DB()
	require.NoError(t, err)
	appSQL, err := appDB.DB()
	require.NoError(t, err)
	appSQL.SetMaxOpenConns(8)
	appSQL.SetMaxIdleConns(8)

	teamUUID := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "remember-primitives-diagnostic-hold-purge-race"))
	ownerIdentityID := createLedgerSSOIdentity(t, adminDB, rls, teamUUID)
	credentialRepo := accesspostgres.NewCredentialRepository(appDB, rls, nil)
	credential := createOwnedCredential(t, credentialRepo, teamUUID, ownerIdentityID, "remember-primitives-diagnostic-hold-purge-race")
	privateRepo := privacypostgres.NewPrivateMemoryRepository(appDB, rls)
	require.NoError(t, privateRepo.Prepare(ctx))

	input := evidenceOnlyRememberInput(teamUUID.String(), credential.ID.String(), "remember-primitives-diagnostic-hold-purge-race")
	input.SpaceID = credential.MemorySpaceID.String()
	input.SpaceGeneration = credential.MemorySpaceGeneration
	old := time.Now().UTC().Add(-8 * 24 * time.Hour)
	diagnosticID := uuid.NewString()
	legacyArtifactID := uuid.NewString()
	require.NoError(t, NewStore(appDB, rls).RecordRememberFailure(ctx, RememberFailureRecordInput{
		Attempt: RememberAttemptRecordInput{
			TeamID: teamUUID.String(), OwnerProfileID: credential.ID.String(), AttemptID: input.IngestID,
			SpaceID: input.SpaceID, SpaceGeneration: input.SpaceGeneration, IdempotencyKey: input.IdempotencyKey,
			RequestHash: input.RequestHash, ContractVersion: domain.ContractVersion, SubmissionKind: "remember", Outcome: "failed",
			FailedPhase: "preflight", ErrorCode: "provider_unavailable", PublicResult: map[string]any{},
		},
		Diagnostics: []RememberAttemptDiagnosticInput{{
			DiagnosticID: diagnosticID, SequenceNo: 1, Kind: "provider_exchange", Component: "assessor",
			ResponseBody: []byte(`{"expired":true}`), Outcome: "captured", CaptureState: "captured", CapturedAt: old, ExpiresAt: old.Add(7 * 24 * time.Hour),
		}},
	}))
	legacyBody := []byte(`{"legacy":true}`)
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.WithContext(ctx).Exec(`
			INSERT INTO remember_failure_artifacts (
				team_id, artifact_id, attempt_id, owner_profile_id, artifact_kind, content_type,
				content_bytes, byte_count, content_sha256, captured_at, expires_at
			) VALUES (?::uuid, ?::uuid, ?::uuid, ?::uuid, 'failure', 'application/json',
				?, ?, ?, ?, ?)
		`, teamUUID.String(), legacyArtifactID, input.IngestID, credential.ID.String(), legacyBody, len(legacyBody), sha256Hex(string(legacyBody)), old, old.Add(7*24*time.Hour)).Error
	}))

	const barrierKey int64 = 8070317317001
	const barrierFunction = "dense_mem_test_remember_hold_purge_barrier"
	const barrierTrigger = "dense_mem_test_remember_hold_purge_barrier_trigger"
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Exec(`
			CREATE OR REPLACE FUNCTION ` + barrierFunction + `()
			RETURNS trigger LANGUAGE plpgsql AS $function$
			BEGIN
				PERFORM pg_advisory_xact_lock(8070317317001::bigint);
				RETURN NEW;
			END
			$function$;
			DROP TRIGGER IF EXISTS ` + barrierTrigger + ` ON private_memory_legal_holds;
			CREATE TRIGGER ` + barrierTrigger + ` BEFORE INSERT ON private_memory_legal_holds
			FOR EACH ROW EXECUTE FUNCTION ` + barrierFunction + `();
		`).Error
	}))
	defer func() {
		_ = rls.WithSystemTx(context.Background(), adminDB, func(tx *gorm.DB) error {
			return tx.Exec(`DROP TRIGGER IF EXISTS ` + barrierTrigger + ` ON private_memory_legal_holds; DROP FUNCTION IF EXISTS ` + barrierFunction + `();`).Error
		})
	}()

	barrierConn, err := adminSQL.Conn(ctx)
	require.NoError(t, err)
	defer barrierConn.Close()
	_, err = barrierConn.ExecContext(ctx, "SELECT pg_advisory_lock($1::bigint)", barrierKey)
	require.NoError(t, err)

	type holdOutcome struct {
		hold    *domain.PrivateMemoryLegalHold
		created bool
		err     error
	}
	holdDone := make(chan holdOutcome, 1)
	go func() {
		hold, created, err := privateRepo.PlaceLegalHold(ctx, credential.MemorySpaceID, "race_hold")
		holdDone <- holdOutcome{hold: hold, created: created, err: err}
	}()

	waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
	defer waitCancel()
	for {
		var waiting bool
		err := adminSQL.QueryRowContext(waitCtx, `
			SELECT EXISTS (
				SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
				  AND objsubid = 1 AND classid::bigint = (($1::bigint >> 32) & 4294967295)
				  AND objid::bigint = ($1::bigint & 4294967295)
			)
		`, barrierKey).Scan(&waiting)
		require.NoError(t, err)
		if waiting {
			break
		}
		select {
		case outcome := <-holdDone:
			require.NoError(t, outcome.err, "hold returned before reaching the insert barrier")
			t.Fatalf("hold returned before reaching the insert barrier: created=%v hold=%v", outcome.created, outcome.hold)
		case <-waitCtx.Done():
			t.Fatal("legal-hold insert did not reach the PostgreSQL advisory barrier")
		case <-time.After(10 * time.Millisecond):
		}
	}

	purgeDone := make(chan struct {
		deleted int
		err     error
	}, 1)
	go func() {
		deleted, err := NewStore(appDB, rls).PurgeExpiredRememberAttemptDiagnostics(ctx, 100)
		purgeDone <- struct {
			deleted int
			err     error
		}{deleted: deleted, err: err}
	}()
	select {
	case purge := <-purgeDone:
		require.NoError(t, purge.err)
		require.Zero(t, purge.deleted, "purge must skip an expired diagnostic while its private space is locked by hold placement")
	case <-time.After(2 * time.Second):
		t.Fatal("purge remained blocked behind the legal-hold space lock")
	}

	_, err = barrierConn.ExecContext(ctx, "SELECT pg_advisory_unlock($1::bigint)", barrierKey)
	require.NoError(t, err)
	outcome := <-holdDone
	require.NoError(t, outcome.err)
	require.True(t, outcome.created)
	require.NotNil(t, outcome.hold)

	repo := NewStore(appDB, rls)
	detail, err := repo.GetRememberAttemptDiagnostic(ctx, teamUUID.String(), input.IngestID)
	require.NoError(t, err)
	require.Len(t, detail.Diagnostics, 1)
	require.True(t, detail.Diagnostics[0].RetainedByLegalHold)
	var profileVisible int64
	require.NoError(t, rls.WithTeamProfileReadOnlyRepeatableTx(ctx, appDB, teamUUID.String(), credential.ID.String(), func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM remember_attempt_diagnostics WHERE team_id = ?::uuid`, teamUUID.String()).Row().Scan(&profileVisible)
	}))
	require.Zero(t, profileVisible, "held diagnostics must remain system/control-only")

	_, released, err := privateRepo.ReleaseLegalHold(ctx, credential.MemorySpaceID)
	require.NoError(t, err)
	require.True(t, released)
	deleted, err := repo.PurgeExpiredRememberAttemptDiagnostics(ctx, 100)
	require.NoError(t, err)
	require.Equal(t, 2, deleted)
	detail, err = repo.GetRememberAttemptDiagnostic(ctx, teamUUID.String(), input.IngestID)
	require.NoError(t, err)
	require.Empty(t, detail.Diagnostics)
}

func evidenceOnlyRememberInput(teamID, ownerID, label string) SynchronousRememberCommitInput {
	fragmentID, ingestID, assessmentID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	content := "Dense-Mem stores this evidence without a semantic Relationship. [" + label + "]"
	return SynchronousRememberCommitInput{
		TeamID: teamID, OwnerProfileID: ownerID, IngestID: ingestID,
		IdempotencyKey: label, RequestHash: sha256Hex(label), SourceSummary: label,
		Evidence:     []EvidenceInput{{FragmentID: fragmentID, Content: content, ContentHash: sha256Hex(content), SourceType: "manual", Authority: "primary"}},
		AssessmentID: assessmentID, AssessmentJSON: json.RawMessage(`{"request_id":"` + label + `"}`), ProviderTurns: 1,
		EvidenceSecurityResults: []EvidenceSecurityResult{{FragmentID: fragmentID, EvidenceID: "evidence:0", EvidenceIndex: 0, Decision: "pass", Safe: true}},
		Commit: CommitSubmissionAssessmentInput{
			AssessmentID: assessmentID, Items: []SubmissionAssessmentItemInput{{FragmentID: fragmentID}},
			Payload: map[string]any{"response_hash": sha256Hex(label), "model": "test-model", "tokenizer": "o200k_base", "candidate_context_tokens": 0, "candidate_context_truncated": false},
		},
	}
}

func rememberTestEmbeddings(plan *InlineEmbeddingPlan, invalid bool) []InlineEmbeddingResult {
	results := make([]InlineEmbeddingResult, 0, len(plan.Documents))
	for _, document := range plan.Documents {
		vector := make([]float32, plan.EmbeddingDimensions)
		vector[0] = 1
		if invalid {
			vector = vector[:1]
		}
		results = append(results, InlineEmbeddingResult{
			DocumentHash: document.DocumentHash, Embedding: vector,
			EmbeddingContractID: plan.EmbeddingContractID, EmbeddingDimensions: plan.EmbeddingDimensions,
			EmbeddingModel: plan.EmbeddingModel, SearchIndexGenerationID: plan.SearchIndexGenerationID, IndexGeneration: plan.IndexGeneration,
		})
	}
	return results
}

func rememberPrimitiveCounts(t *testing.T, ctx context.Context, db *gorm.DB, rls storagepostgres.RLSHelper, teamID, ingestID string) map[string]int64 {
	t.Helper()
	counts := make(map[string]int64)
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		queries := map[string]string{
			"knowledge_ingests":    `SELECT count(*) FROM knowledge_ingests WHERE team_id = ?::uuid AND ingest_id = ?::uuid`,
			"evidence_fragments":   `SELECT count(*) FROM evidence_fragments WHERE team_id = ?::uuid AND ingest_id = ?::uuid`,
			"semantic_assessments": `SELECT count(*) FROM semantic_assessments WHERE team_id = ?::uuid AND attempt_id = ?::uuid`,
			"search_documents":     `SELECT count(*) FROM search_documents WHERE team_id = ?::uuid AND source_kind = 'evidence' AND source_id IN (SELECT fragment_id FROM evidence_fragments WHERE team_id = ?::uuid AND ingest_id = ?::uuid)`,
			"remember_attempts":    `SELECT count(*) FROM remember_attempts WHERE team_id = ?::uuid AND attempt_id = ?::uuid`,
		}
		for name, query := range queries {
			var count int64
			var err error
			if name == "search_documents" {
				err = tx.Raw(query, teamID, teamID, ingestID).Row().Scan(&count)
			} else {
				err = tx.Raw(query, teamID, ingestID).Row().Scan(&count)
			}
			if err != nil {
				return err
			}
			counts[name] = count
		}
		var absent bool
		if err := tx.Raw("SELECT to_regclass('public.relationship_records') IS NULL AND to_regclass('public.relationship_observations') IS NULL").Row().Scan(&absent); err != nil {
			return err
		}
		require.True(t, absent)
		return nil
	}))
	return counts
}

type rememberSearchWriteFixture struct {
	adminDB, appDB *gorm.DB
	rls            *storagepostgres.RLS
	repo           *Store
	teamID         string
	ownerID        string
	actorCtx       context.Context
	space          string
	generation     int64
}

func newRememberSearchWriteFixture(t *testing.T, label string) rememberSearchWriteFixture {
	t.Helper()
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	t.Cleanup(cleanup)
	insertSearchTestContract(t, adminDB, rls, label, 3, "exact", "")
	teamID := createLedgerTeam(t, adminDB, rls, label)
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, label+"-owner")
	credential, err := accesspostgres.NewCredentialRepository(appDB, rls, nil).GetByIDForTeam(context.Background(), uuid.MustParse(teamID), uuid.MustParse(ownerID))
	require.NoError(t, err)
	return rememberSearchWriteFixture{adminDB: adminDB, appDB: appDB, rls: rls, repo: NewStore(appDB, rls), teamID: teamID, ownerID: ownerID,
		actorCtx: privateCredentialContext(credential), space: credential.TeamSharedSpaceID.String(), generation: credential.TeamSharedSpaceGeneration}
}

func (f rememberSearchWriteFixture) input(label string) SynchronousRememberCommitInput {
	input := evidenceOnlyRememberInput(f.teamID, f.ownerID, label)
	input.SpaceID, input.SpaceGeneration = f.space, f.generation
	input.Metadata = map[string]any{"target_space": string(domain.MemorySpaceTeamShared)}
	return input
}

// TestRememberCommitWritesSearchDocumentOnceAsCurrent verifies that a Remember
// commit writes its search document once, already current with its vector,
// instead of inserting it pending and updating it afterwards.
func TestRememberCommitWritesSearchDocumentOnceAsCurrent(t *testing.T) {
	f := newRememberSearchWriteFixture(t, "remember-search-write-once")
	input := f.input("remember-search-write-once")
	plan, err := f.repo.PlanRememberEmbeddings(f.actorCtx, input)
	require.NoError(t, err)
	require.NoError(t, f.rls.WithTeamProfileTx(f.actorCtx, f.appDB, f.teamID, f.ownerID, func(tx *gorm.DB) error {
		result, err := f.repo.CommitEvidenceTx(f.actorCtx, tx, input, rememberTestEmbeddings(plan, false))
		if err != nil {
			return err
		}
		require.Len(t, result.SearchDocuments, 1)
		require.Equal(t, string(domain.SearchProjectionCurrent), result.SearchDocuments[0].SearchState)
		var inserted, updated int64
		if err := tx.Raw(`SELECT n_tup_ins, n_tup_upd FROM pg_stat_xact_user_tables WHERE relname = 'search_documents'`).Row().Scan(&inserted, &updated); err != nil {
			return err
		}
		require.EqualValues(t, 1, inserted)
		require.Zero(t, updated, "the search document must not be rewritten after its insert")
		var state string
		var hasVector, hasTimestamp bool
		var nearest string
		if err := tx.Raw(`SELECT search_state, embedding IS NOT NULL, embedding_updated_at IS NOT NULL FROM search_documents
			WHERE team_id = ?::uuid AND search_document_id = ?::uuid`, f.teamID, result.SearchDocuments[0].SearchDocumentID).
			Row().Scan(&state, &hasVector, &hasTimestamp); err != nil {
			return err
		}
		require.Equal(t, "current", state)
		require.True(t, hasVector)
		require.True(t, hasTimestamp)
		if err := tx.Raw(`SELECT search_document_id::text FROM search_documents WHERE team_id = ?::uuid AND search_state = 'current'
			ORDER BY embedding <=> '[1,0,0]'::vector LIMIT 1`, f.teamID).Row().Scan(&nearest); err != nil {
			return err
		}
		require.Equal(t, result.SearchDocuments[0].SearchDocumentID, nearest)
		return nil
	}))
}

// TestRememberCommitMissingEmbeddingRollsBackAtomically verifies that a
// rendered document without a matching provider vector fails the commit at the
// embeddings stage and leaves no partial Remember state.
func TestRememberCommitMissingEmbeddingRollsBackAtomically(t *testing.T) {
	f := newRememberSearchWriteFixture(t, "remember-search-missing-vector")
	input := f.input("remember-search-missing-vector")
	plan, err := f.repo.PlanRememberEmbeddings(f.actorCtx, input)
	require.NoError(t, err)
	embeddings := rememberTestEmbeddings(plan, false)
	require.NotEmpty(t, embeddings)
	embeddings[0].DocumentHash = "sha256:not-the-rendered-document"
	_, err = f.repo.CommitRememberWithEmbeddings(f.actorCtx, input, embeddings)
	require.ErrorIs(t, err, ErrInlineEmbeddingPlanMismatch)
	require.Equal(t, "embeddings", RememberCommitFailureStage(err))
	for name, count := range rememberPrimitiveCounts(t, context.Background(), f.adminDB, f.rls, f.teamID, input.IngestID) {
		require.Zero(t, count, name)
	}

	duplicate := rememberTestEmbeddings(plan, false)
	duplicate = append(duplicate, duplicate[0])
	_, err = f.repo.CommitRememberWithEmbeddings(f.actorCtx, f.input("remember-search-duplicate-vector"), duplicate)
	require.ErrorIs(t, err, ErrInlineEmbeddingPlanMismatch)
	require.Equal(t, "embeddings", RememberCommitFailureStage(err))
}

// TestRememberExactAliasStaysNotRequired verifies that a supplied vector never
// makes an exact-alias Evidence document searchable.
func TestRememberExactAliasStaysNotRequired(t *testing.T) {
	f := newRememberSearchWriteFixture(t, "remember-search-exact-alias")
	canonical, err := createTestIngest(f.actorCtx, f.repo, CreateIngestInput{
		TeamID: f.teamID, OwnerProfileID: f.ownerID, IdempotencyKey: "alias-canonical", RequestHash: sha256Hex("alias-canonical"),
		Evidence: []EvidenceInput{{Content: "Canonical exact alias evidence."}},
	})
	require.NoError(t, err)
	alias, err := createTestIngest(f.actorCtx, f.repo, CreateIngestInput{
		TeamID: f.teamID, OwnerProfileID: f.ownerID, IdempotencyKey: "alias-duplicate", RequestHash: sha256Hex("alias-duplicate"),
		Evidence: []EvidenceInput{{Content: "Alias copy of the canonical evidence.", ForceInsert: true}},
	})
	require.NoError(t, err)
	require.NoError(t, f.rls.WithSystemTx(f.actorCtx, f.adminDB, func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO evidence_exact_aliases (team_id, alias_fragment_id, alias_owner_profile_id, canonical_fragment_id, canonical_owner_profile_id)
			VALUES (?::uuid, ?::uuid, ?::uuid, ?::uuid, ?::uuid)`, f.teamID, alias.Evidence[0].FragmentID, f.ownerID, canonical.Evidence[0].FragmentID, f.ownerID).Error
	}))
	document := normalizeUpsertSearchDocumentInput(UpsertSearchDocumentInput{
		TeamID: f.teamID, OwnerProfileID: f.ownerID, SourceKind: "evidence", SourceID: alias.Evidence[0].FragmentID,
		SourceVersion: 1, DocumentText: alias.Evidence[0].Content,
	})
	vector, err := storagepostgres.VectorLiteral([]float32{1, 0, 0})
	require.NoError(t, err)
	ctx := withInlineEmbeddingVectors(WithInlineEmbeddingResults(f.actorCtx, []InlineEmbeddingResult{}), map[string]string{document.DocumentHash: vector})
	require.NoError(t, f.rls.WithTeamProfileTx(ctx, f.appDB, f.teamID, f.ownerID, func(tx *gorm.DB) error {
		contract, err := loadActiveSearchContractInTx(ctx, tx)
		if err != nil {
			return err
		}
		loaded, err := upsertSearchDocumentInTx(ctx, tx, document, contract)
		if err != nil {
			return err
		}
		require.Equal(t, string(domain.SearchProjectionNotRequired), loaded.SearchState)
		var hasVector bool
		if err := tx.Raw(`SELECT embedding IS NOT NULL FROM search_documents WHERE team_id = ?::uuid AND search_document_id = ?::uuid`,
			f.teamID, loaded.SearchDocumentID).Row().Scan(&hasVector); err != nil {
			return err
		}
		require.False(t, hasVector, "an exact alias must never store a vector")
		return nil
	}))
}
