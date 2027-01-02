//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"
	"time"

	accesspostgres "github.com/markhuangai/dense-mem/internal/access/postgres"
	knowledgepostgres "github.com/markhuangai/dense-mem/internal/knowledge/postgres"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
)

func TestPrivateMemoryManifestMatchesCatalog(t *testing.T) {
	_, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	repo := NewPrivateMemoryRepository(appDB, rls)
	require.NoError(t, repo.Prepare(context.Background()))
	require.Len(t, repo.ordered, len(PrivateMemoryErasureManifest()))
	require.Contains(t, PrivateMemoryErasureManifest(), "evidence_conflict_cases")
	require.Contains(t, PrivateMemoryErasureManifest(), "evidence_conflict_positions")
	require.Contains(t, PrivateMemoryErasureManifest(), "evidence_conflict_events")
	require.NotContains(t, PrivateMemoryErasureManifest(), "dream_path_evaluation_run_links")
	for _, table := range []string{"evidence_equivalences", "equivalence_maintenance_teams", "equivalence_maintenance_sources"} {
		require.NotContains(t, PrivateMemoryErasureManifest(), table)
	}
}

func TestPrivateMemoryManifestMismatchBlocksPrepare(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx := context.Background()
	require.NoError(t, adminDB.WithContext(ctx).Exec(`
		CREATE TABLE private_memory_manifest_mismatch (
			id UUID PRIMARY KEY,
			space_id UUID NULL
		);
		GRANT SELECT ON private_memory_manifest_mismatch TO densemem_rls_test
	`).Error)
	defer func() {
		require.NoError(t, adminDB.WithContext(ctx).Exec(`DROP TABLE private_memory_manifest_mismatch`).Error)
	}()

	repo := NewPrivateMemoryRepository(appDB, rls)
	err := repo.Prepare(ctx)
	require.ErrorIs(t, err, ErrPrivateMemoryManifest)
	require.ErrorContains(t, err, "unknown=[private_memory_manifest_mismatch]")
}

func TestPrivateMemoryGenerationTriggerAllowsAuthenticatedSharedWrites(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "private-generation-shared-write")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "shared-writer")
	repo := knowledgepostgres.NewStore(appDB, rls)

	created, err := repo.CreateIngestForTest(ctx, CreateIngestInput{
		TeamID:         teamID,
		OwnerProfileID: ownerID,
		IdempotencyKey: "private-generation-shared-write",
		RequestHash:    "private-generation-shared-write-hash",
		Evidence: []EvidenceInput{{
			Content: "A normal authenticated write captures the active shared-space generation.",
		}},
	})
	require.NoError(t, err)

	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		var row struct {
			SpaceGeneration int64
			Generation      int64
			Kind            string
		}
		if err := tx.Raw(`
			SELECT ingest.space_generation, space.generation, space.kind
			FROM knowledge_ingests AS ingest
			JOIN memory_spaces AS space
			  ON space.team_id = ingest.team_id
			 AND space.id = ingest.space_id
			WHERE ingest.ingest_id = ?
		`, created.IngestID).Scan(&row).Error; err != nil {
			return err
		}
		require.Equal(t, "team_shared", row.Kind)
		require.Equal(t, row.Generation, row.SpaceGeneration)
		return nil
	}))
}

func TestPrivateMemoryRetentionSelectsExpiredSpacesAndExcludesLegalHolds(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx := context.Background()
	teamID := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "private-retention"))
	ownerID := createLedgerSSOIdentity(t, adminDB, rls, teamID)
	credentialRepo := accesspostgres.NewCredentialRepository(appDB, rls, nil)
	eligible := createOwnedCredential(t, appDB, rls, credentialRepo, teamID, ownerID, "eligible")
	held := createOwnedCredential(t, appDB, rls, credentialRepo, teamID, ownerID, "held")
	fresh := createOwnedCredential(t, appDB, rls, credentialRepo, teamID, ownerID, "fresh")
	now := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	seedPrivateMemoryIngestAt(t, adminDB, rls, teamID, eligible.ID, eligible.MemorySpaceID, "expired private content", now.AddDate(0, 0, -60))
	seedPrivateMemoryIngestAt(t, adminDB, rls, teamID, held.ID, held.MemorySpaceID, "held private content", now.AddDate(0, 0, -60))
	seedPrivateMemoryIngestAt(t, adminDB, rls, teamID, fresh.ID, fresh.MemorySpaceID, "fresh private content", now.AddDate(0, 0, -1))
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Exec(`
			UPDATE memory_spaces
			SET private_content_at = NULL
			WHERE id = ?
		`, eligible.MemorySpaceID).Error
	}))

	repo := NewPrivateMemoryRepository(appDB, rls)
	run, created, err := repo.RunRetention(ctx, PrivateMemoryRetentionRequest{
		ActorClass:           domain.PrivateMemoryActorControl,
		IdempotencyScopeHash: privacycontract.Hash("retention-run", now.String()),
		RequestHash:          privacycontract.Hash("retention-run", "30", now.String()),
		RetentionDays:        30,
		Now:                  now,
	})
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, 2, run.QueuedCount)

	operations, err := repo.ListOperations(ctx, 100, 0)
	require.NoError(t, err)
	require.Len(t, operations, 2)
	require.ElementsMatch(t, []uuid.UUID{eligible.MemorySpaceID, held.MemorySpaceID}, []uuid.UUID{*operations[0].SpaceID, *operations[1].SpaceID})
	if *operations[0].SpaceID != eligible.MemorySpaceID {
		operations[0], operations[1] = operations[1], operations[0]
	}
	require.NotNil(t, operations[0].SpaceID)
	require.Equal(t, eligible.MemorySpaceID, *operations[0].SpaceID)
	require.Equal(t, domain.PrivateMemoryRetentionPurge, operations[0].Action)
	require.Equal(t, domain.PrivateMemoryActorRetention, operations[0].ActorClass)

	scopeHash, requestHash := storedPrivateMemoryOperationHashes(t, adminDB, rls, operations[0].ID)
	require.Equal(t, privacycontract.Hash("retention-operation", run.ID.String(), eligible.MemorySpaceID.String()), scopeHash)
	require.Equal(t, privacycontract.Hash(string(domain.PrivateMemoryRetentionPurge), eligible.MemorySpaceID.String(), "1"), requestHash)

	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		states := map[uuid.UUID]string{}
		rows, err := tx.Raw(`
			SELECT id, lifecycle_state
			FROM memory_spaces
			WHERE id = ANY(?)
		`, pq.Array([]uuid.UUID{eligible.MemorySpaceID, held.MemorySpaceID, fresh.MemorySpaceID})).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			var state string
			if err := rows.Scan(&id, &state); err != nil {
				return err
			}
			states[id] = state
		}
		require.Equal(t, "sealed", states[eligible.MemorySpaceID])
		require.Equal(t, "sealed", states[held.MemorySpaceID])
		require.Equal(t, "active", states[fresh.MemorySpaceID])
		return rows.Err()
	}))
}

func TestPrivateMemoryExpiredLeaseIsReclaimedWithNewFence(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx := context.Background()
	teamID := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "private-erasure-fence"))
	ownerID := createLedgerSSOIdentity(t, adminDB, rls, teamID)
	credentialRepo := accesspostgres.NewCredentialRepository(appDB, rls, nil)
	target := createOwnedCredential(t, appDB, rls, credentialRepo, teamID, ownerID, "fenced")
	seedPrivateMemoryIngest(t, adminDB, rls, teamID, target.ID, target.MemorySpaceID, "fenced private content")

	repo := NewPrivateMemoryRepository(appDB, rls)
	require.NoError(t, repo.Prepare(ctx))
	operation, created, err := repo.RequestCredentialErasure(ctx, PrivateMemoryErasureRequest{
		TeamID: teamID, OwnerID: target.ID, CredentialID: target.ID,
		IdempotencyScopeHash: privacycontract.Hash("fence", target.ID.String()),
		RequestHash:          privacycontract.Hash("fence-request", target.ID.String()),
		ReasonCode:           "owner_request",
	})
	require.NoError(t, err)
	require.True(t, created)

	claimTime := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	repo.now = func() time.Time { return claimTime }
	first, err := repo.ClaimNext(ctx, "worker-a", time.Minute)
	require.NoError(t, err)
	require.Equal(t, operation.ID, first.ID)

	// A renewal extends the owner's lease from the renewal time.
	repo.now = func() time.Time { return claimTime.Add(30 * time.Second) }
	require.NoError(t, repo.RenewClaim(ctx, first.ID, first.WorkerID, first.Fence, time.Minute))
	renewed, err := repo.GetOperation(ctx, operation.ID)
	require.NoError(t, err)
	require.NotNil(t, renewed.LeaseUntil)
	require.Equal(t, claimTime.Add(90*time.Second), *renewed.LeaseUntil)

	repo.now = func() time.Time { return claimTime.Add(2 * time.Minute) }
	second, err := repo.ClaimNext(ctx, "worker-b", time.Minute)
	require.NoError(t, err)
	require.Equal(t, operation.ID, second.ID)
	require.Greater(t, second.Fence, first.Fence)
	require.Equal(t, "worker-b", second.WorkerID)
	require.ErrorIs(t, repo.RenewClaim(ctx, first.ID, first.WorkerID, first.Fence, time.Minute), ErrPrivateMemoryClaimLost)
	reclaimed, err := repo.GetOperation(ctx, operation.ID)
	require.NoError(t, err)
	require.Equal(t, claimTime.Add(3*time.Minute), *reclaimed.LeaseUntil, "a stale renewal must not extend the new lease")

	_, err = repo.ExecuteClaim(ctx, first.ID, first.WorkerID, first.Fence, nil)
	require.ErrorIs(t, err, ErrPrivateMemoryClaimLost)
	completed, err := repo.ExecuteClaim(ctx, second.ID, second.WorkerID, second.Fence, nil)
	require.NoError(t, err)
	require.Equal(t, domain.PrivateMemoryErasureCompleted, completed.Status)

	// A run on its last attempt holds its claim row FOR KEY SHARE. Once its
	// lease expires, ClaimNext must neither fail it underneath the worker nor
	// wait for it, and the run still completes.
	last := createOwnedCredential(t, appDB, rls, credentialRepo, teamID, ownerID, "fenced-last-attempt")
	seedPrivateMemoryIngest(t, adminDB, rls, teamID, last.ID, last.MemorySpaceID, "last attempt private content")
	lastOperation, created, err := repo.RequestCredentialErasure(ctx, PrivateMemoryErasureRequest{
		TeamID: teamID, OwnerID: last.ID, CredentialID: last.ID,
		IdempotencyScopeHash: privacycontract.Hash("fence-last", last.ID.String()),
		RequestHash:          privacycontract.Hash("fence-last-request", last.ID.String()),
		ReasonCode:           "owner_request",
	})
	require.NoError(t, err)
	require.True(t, created)
	attemptAt := claimTime.Add(time.Hour)
	var lastClaim *domain.PrivateMemoryErasureOperation
	for attempt := 1; attempt <= privacycontract.MaximumAttempts; attempt++ {
		repo.SetNow(func() time.Time { return attemptAt })
		lastClaim, err = repo.ClaimNext(ctx, "last-attempt-worker", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, lastClaim)
		require.Equal(t, lastOperation.ID, lastClaim.ID)
		require.Equal(t, attempt, lastClaim.AttemptCount)
		if attempt == privacycontract.MaximumAttempts {
			break
		}
		require.NoError(t, repo.ReleaseClaim(ctx, lastClaim.ID, lastClaim.WorkerID, lastClaim.Fence, "manifest_mismatch"))
		stored, err := repo.GetOperation(ctx, lastOperation.ID)
		require.NoError(t, err)
		attemptAt = *stored.NextAttemptAt
	}
	recorder := pausingRecorder(privacycontract.ErasureStepTablePurged)
	defer recorder.release()
	executed := make(chan error, 1)
	go func() {
		_, err := repo.ExecuteClaim(ctx, lastClaim.ID, lastClaim.WorkerID, lastClaim.Fence, recorder.observe)
		executed <- err
	}()
	awaitSignal(t, recorder.paused, "the last-attempt erasure did not start purging")
	repo.SetNow(func() time.Time { return attemptAt.Add(2 * time.Minute) })
	claimCtx, cancelClaim := context.WithTimeout(ctx, 5*time.Second)
	idle, err := repo.ClaimNext(claimCtx, "takeover-worker", time.Minute)
	cancelClaim()
	require.NoError(t, err, "ClaimNext must skip the running claim instead of waiting for it")
	require.Nil(t, idle)
	running, err := repo.GetOperation(ctx, lastOperation.ID)
	require.NoError(t, err)
	require.Equal(t, domain.PrivateMemoryErasureProcessing, running.Status, "an expired lease on a running claim must not be failed")
	require.Equal(t, lastClaim.Fence, running.Fence)
	recorder.release()
	require.NoError(t, <-executed)
	finished, err := repo.GetOperation(ctx, lastOperation.ID)
	require.NoError(t, err)
	require.Equal(t, domain.PrivateMemoryErasureCompleted, finished.Status)
}

func TestPrivateMemoryFailureRetriesAreBackedOffAndBounded(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx := context.Background()
	teamID := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "private-erasure-retries"))
	ownerID := createLedgerSSOIdentity(t, adminDB, rls, teamID)
	credentialRepo := accesspostgres.NewCredentialRepository(appDB, rls, nil)
	target := createOwnedCredential(t, appDB, rls, credentialRepo, teamID, ownerID, "retry-target")
	seedPrivateMemoryIngest(t, adminDB, rls, teamID, target.ID, target.MemorySpaceID, "retry private content")

	repo := NewPrivateMemoryRepository(appDB, rls)
	operation, created, err := repo.RequestCredentialErasure(ctx, PrivateMemoryErasureRequest{
		TeamID: teamID, OwnerID: target.ID, CredentialID: target.ID,
		IdempotencyScopeHash: privacycontract.Hash("retry", target.ID.String()),
		RequestHash:          privacycontract.Hash("retry-request", target.ID.String()),
		ReasonCode:           "owner_request",
	})
	require.NoError(t, err)
	require.True(t, created)

	now := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	wantRetryDelay := []time.Duration{0, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
	for attempt := 1; attempt <= privacycontract.MaximumAttempts; attempt++ {
		repo.now = func() time.Time { return now }
		claim, err := repo.ClaimNext(ctx, "retry-worker", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, claim)
		require.Equal(t, operation.ID, claim.ID)
		require.Equal(t, attempt, claim.AttemptCount)
		require.NoError(t, repo.ReleaseClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, "manifest_mismatch"))

		stored, err := repo.GetOperation(ctx, operation.ID)
		require.NoError(t, err)
		if attempt == privacycontract.MaximumAttempts {
			require.Equal(t, domain.PrivateMemoryErasureFailed, stored.Status)
			require.Nil(t, stored.NextAttemptAt)
			require.NotNil(t, stored.CompletedAt)
			break
		}
		require.Equal(t, domain.PrivateMemoryErasureQueued, stored.Status)
		require.NotNil(t, stored.NextAttemptAt)
		require.Equal(t, now.Add(wantRetryDelay[attempt]), *stored.NextAttemptAt)
		immediate, err := repo.ClaimNext(ctx, "early-worker", time.Minute)
		require.NoError(t, err)
		require.Nil(t, immediate)
		now = *stored.NextAttemptAt
	}

	repo.now = func() time.Time { return now.Add(24 * time.Hour) }
	claim, err := repo.ClaimNext(ctx, "late-worker", time.Minute)
	require.NoError(t, err)
	require.Nil(t, claim)

	superseding, created, err := repo.DisableSSOCredential(testfixture.EmployeeSession(t, ctx, appDB, rls, teamID, ownerID), PrivateMemoryErasureRequest{
		TeamID: teamID, OwnerID: ownerID, CredentialID: target.ID,
		IdempotencyScopeHash: privacycontract.Hash("retry-incompatible-retire", target.ID.String()),
		RequestHash:          privacycontract.Hash("retry-incompatible-retire-request", target.ID.String()),
		ReasonCode:           "owner_request",
	})
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, domain.PrivateMemoryRetireCredential, superseding.Action)
	require.Equal(t, target.ID, *superseding.TargetCredentialID)
	require.Equal(t, operation.TargetGeneration, superseding.TargetGeneration)
	require.True(t, superseding.RetireSpace)
	var credentialStatus string
	require.NoError(t, adminDB.Raw(`SELECT status FROM credentials WHERE id = ?`, target.ID).Row().Scan(&credentialStatus))
	require.Equal(t, "disabled", credentialStatus)

	original, err := repo.GetOperation(ctx, operation.ID)
	require.NoError(t, err)
	require.Equal(t, domain.PrivateMemoryErasureFailed, original.Status)

	claim, err = repo.ClaimNext(ctx, "retirement-recovery-worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.Equal(t, superseding.ID, claim.ID)
	completed, err := repo.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, nil)
	require.NoError(t, err)
	require.Equal(t, domain.PrivateMemoryErasureCompleted, completed.Status)

	var lifecycle domain.MemorySpaceLifecycleState
	var generation int64
	require.NoError(t, adminDB.Raw(`
		SELECT lifecycle_state, generation
		FROM memory_spaces
		WHERE id = ?
	`, target.MemorySpaceID).Row().Scan(&lifecycle, &generation))
	require.Equal(t, domain.MemorySpaceRetired, lifecycle)
	require.Equal(t, *operation.TargetGeneration+1, generation)

	retireOwnerID := createLedgerSSOIdentity(t, adminDB, rls, teamID)
	retireTarget := createOwnedCredential(t, appDB, rls, credentialRepo, teamID, retireOwnerID, "retry-retire-target")
	seedPrivateMemoryIngest(t, adminDB, rls, teamID, retireTarget.ID, retireTarget.MemorySpaceID, "retry retire private content")
	retirement, created, err := repo.DisableSSOCredential(testfixture.EmployeeSession(t, ctx, appDB, rls, teamID, retireOwnerID), PrivateMemoryErasureRequest{
		TeamID: teamID, OwnerID: retireOwnerID, CredentialID: retireTarget.ID,
		IdempotencyScopeHash: privacycontract.Hash("retry-retire", retireTarget.ID.String()),
		RequestHash:          privacycontract.Hash("retry-retire-request", retireTarget.ID.String()),
		ReasonCode:           "owner_request",
	})
	require.NoError(t, err)
	require.True(t, created)
	require.True(t, retirement.RetireSpace)

	for attempt := 1; attempt <= privacycontract.MaximumAttempts; attempt++ {
		claim, err = repo.ClaimNext(ctx, "retirement-worker", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, claim)
		require.Equal(t, retirement.ID, claim.ID)
		require.NoError(t, repo.ReleaseClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, "database_error"))
		if attempt < privacycontract.MaximumAttempts {
			stored, getErr := repo.GetOperation(ctx, retirement.ID)
			require.NoError(t, getErr)
			require.NotNil(t, stored.NextAttemptAt)
			repo.now = func() time.Time { return *stored.NextAttemptAt }
		}
	}

	employee := testfixture.EmployeeSession(t, ctx, appDB, rls, teamID, retireOwnerID)
	stranger := testfixture.EmployeeSession(t, ctx, appDB, rls, teamID, ownerID)
	reloaded := NewPrivateMemoryRepository(appDB, rls)
	require.NoError(t, reloaded.Prepare(ctx))
	pending, err := reloaded.ListPersonalCleanup(employee, teamID, retireOwnerID, 20, 0)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.True(t, pending[0].CanRetry)
	require.Equal(t, &retirement.ID, pending[0].OperationID)
	scope, request := privacycontract.Hash("recover", retirement.ID.String()), privacycontract.Hash("retry", retirement.ID.String())
	_, err = reloaded.RetryPersonalCleanup(stranger, teamID, ownerID, retirement.ID, scope, request)
	require.ErrorIs(t, err, ErrPrivateMemoryNotFound)
	type retryResult struct {
		op  *domain.PrivateMemoryErasureOperation
		err error
	}
	results := make(chan retryResult, 2)
	for range 2 {
		go func() {
			op, err := reloaded.RetryPersonalCleanup(employee, teamID, retireOwnerID, retirement.ID, scope, request)
			results <- retryResult{op, err}
		}()
	}
	a, b := <-results, <-results
	require.NoError(t, a.err)
	require.NoError(t, b.err)
	require.Equal(t, a.op.ID, b.op.ID)
	require.Equal(t, retirement.TargetGeneration, a.op.TargetGeneration)
	// Exhaust the replacement to exercise independent Control recovery too.
	recovered, err := repo.ClaimNext(ctx, "owner-retry", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, recovered)
	require.Equal(t, a.op.ID, recovered.ID)
	for attempt := 1; attempt <= privacycontract.MaximumAttempts; attempt++ {
		if attempt > 1 {
			stored, getErr := repo.GetOperation(ctx, recovered.ID)
			require.NoError(t, getErr)
			repo.now = func() time.Time { return *stored.NextAttemptAt }
			recovered, err = repo.ClaimNext(ctx, "owner-retry", time.Minute)
			require.NoError(t, err)
			require.NotNil(t, recovered)
		}
		require.NoError(t, repo.ReleaseClaim(ctx, recovered.ID, recovered.WorkerID, recovered.Fence, "database_error"))
	}
	retirementRecovery, created, err := repo.RequestControlErasure(
		ctx,
		retireTarget.MemorySpaceID,
		privacycontract.Hash("retry-retire-control", retireTarget.ID.String()),
		privacycontract.Hash("retry-retire-control-request", retireTarget.ID.String()),
		"operator_retry",
	)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, domain.PrivateMemoryRetireCredential, retirementRecovery.Action)
	require.Equal(t, retirement.TargetCredentialID, retirementRecovery.TargetCredentialID)
	require.Equal(t, retirement.TargetGeneration, retirementRecovery.TargetGeneration)
	require.True(t, retirementRecovery.RetireSpace)

	claim, err = repo.ClaimNext(ctx, "retirement-recovery-worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	retired, err := repo.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, nil)
	require.NoError(t, err)
	require.Equal(t, domain.PrivateMemoryErasureCompleted, retired.Status)
	require.NoError(t, adminDB.Raw(`
		SELECT lifecycle_state, generation
		FROM memory_spaces
		WHERE id = ?
	`, retireTarget.MemorySpaceID).Row().Scan(&lifecycle, &generation))
	require.Equal(t, domain.MemorySpaceRetired, lifecycle)
	require.Equal(t, *retirement.TargetGeneration+1, generation)
}

func TestPrivateMemoryMissingRetiredCredentialLosesClaim(t *testing.T) {
	t.Run("owner discovers a missing credential without its secret", func(t *testing.T) {
		admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
		defer cleanup()
		team := uuid.MustParse(createLedgerTeam(t, admin, rls, "lost-key"))
		owner := createLedgerSSOIdentity(t, admin, rls, team)
		foreign := createLedgerSSOIdentity(t, admin, rls, team)
		key := createOwnedCredential(t, app, rls, accesspostgres.NewCredentialRepository(app, rls, nil), team, owner, "lost")
		repo := NewPrivateMemoryRepository(app, rls)
		require.NoError(t, repo.Prepare(t.Context()))
		require.NoError(t, rls.WithSystemTx(t.Context(), admin, func(tx *gorm.DB) error {
			return tx.Exec("DELETE FROM credentials WHERE id=?", key.ID).Error
		}))
		ctx := testfixture.EmployeeSession(t, t.Context(), app, rls, team, owner)
		stranger := testfixture.EmployeeSession(t, t.Context(), app, rls, team, foreign)
		absent, err := repo.ListPersonalCleanup(stranger, team, foreign, 20, 0)
		require.NoError(t, err)
		require.Empty(t, absent)
		pending, err := repo.ListPersonalCleanup(ctx, team, owner, 20, 0)
		require.NoError(t, err)
		require.Len(t, pending, 1)
		require.Equal(t, key.ID, pending[0].CredentialID)
		request := PrivateMemoryErasureRequest{TeamID: team, OwnerID: owner, CredentialID: key.ID, ReasonCode: "credential_deleted",
			IdempotencyScopeHash: privacycontract.Hash("missing-key", key.ID.String()), RequestHash: privacycontract.Hash("missing-request", key.ID.String())}
		_, _, err = repo.DisableSSOCredential(stranger, request)
		require.ErrorIs(t, err, ErrPrivateMemoryNotFound)
		first, created, err := repo.DisableSSOCredential(ctx, request)
		require.NoError(t, err)
		require.True(t, created)
		require.Equal(t, &key.MemorySpaceID, first.SpaceID)
		again, created, err := repo.DisableSSOCredential(ctx, request)
		require.NoError(t, err)
		require.False(t, created)
		require.Equal(t, first.ID, again.ID)
	})
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx := context.Background()
	teamID := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "private-erasure-missing-credential"))
	ownerID := createLedgerSSOIdentity(t, adminDB, rls, teamID)
	credentialRepo := accesspostgres.NewCredentialRepository(appDB, rls, nil)
	target := createOwnedCredential(t, appDB, rls, credentialRepo, teamID, ownerID, "missing-target")
	seedPrivateMemoryIngest(t, adminDB, rls, teamID, target.ID, target.MemorySpaceID, "missing target content")

	repo := NewPrivateMemoryRepository(appDB, rls)
	require.NoError(t, repo.Prepare(ctx))
	operation, created, err := repo.DisableSSOCredential(testfixture.EmployeeSession(t, ctx, appDB, rls, teamID, ownerID), PrivateMemoryErasureRequest{
		TeamID: teamID, OwnerID: ownerID, CredentialID: target.ID,
		IdempotencyScopeHash: privacycontract.Hash("missing-credential", target.ID.String()),
		RequestHash:          privacycontract.Hash("missing-credential-request", target.ID.String()),
		ReasonCode:           "credential_deleted",
	})
	require.NoError(t, err)
	require.True(t, created)
	claim, err := repo.ClaimNext(ctx, "missing-credential-worker", time.Minute)
	require.NoError(t, err)
	require.Equal(t, operation.ID, claim.ID)
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Exec(`
			UPDATE private_memory_erasure_operations
			SET target_credential_id = ?
			WHERE id = ?
		`, uuid.New(), operation.ID).Error
	}))
	_, err = repo.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, nil)
	require.ErrorIs(t, err, ErrPrivateMemoryClaimLost)
}

func TestPrivateMemoryCredentialErasureIsHeldIdempotentAndExact(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx := context.Background()
	teamID := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "private-erasure"))
	ownerID := createLedgerSSOIdentity(t, adminDB, rls, teamID)
	credentialRepo := accesspostgres.NewCredentialRepository(appDB, rls, nil)
	target := createOwnedCredential(t, appDB, rls, credentialRepo, teamID, ownerID, "target")
	other := createOwnedCredential(t, appDB, rls, credentialRepo, teamID, ownerID, "other")
	sharedSpaceID, err := credentialRepo.GetTeamSharedSpaceID(ctx, teamID)
	require.NoError(t, err)

	targetIngest := seedPrivateMemoryIngest(t, adminDB, rls, teamID, target.ID, target.MemorySpaceID, "target private content")
	otherIngest := seedPrivateMemoryIngest(t, adminDB, rls, teamID, other.ID, other.MemorySpaceID, "other private content")
	seedSessionErasureFixture(t, ctx, adminDB, rls, teamID, target.ID, target.MemorySpaceID)
	sharedIngest := seedPrivateMemoryIngest(t, adminDB, rls, teamID, target.ID, sharedSpaceID, "shared content")
	seedPrivateMemoryEvidenceConflict(t, adminDB, rls, teamID, target, targetIngest)
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Exec(`
			INSERT INTO audit_log (
				team_id, operation, entity_type, entity_id, before_payload, after_payload,
				metadata, memory_space_id
			) VALUES (?, 'PRIVATE_WRITE', 'memory', ?, '{"content":"before"}'::jsonb,
			          '{"content":"after"}'::jsonb, '{"source":"test"}'::jsonb, ?)
		`, teamID, targetIngest.String(), target.MemorySpaceID).Error
	}))

	repo := NewPrivateMemoryRepository(appDB, rls)
	require.NoError(t, repo.Prepare(ctx))

	request := PrivateMemoryErasureRequest{
		TeamID: teamID, OwnerID: target.ID, CredentialID: target.ID,
		IdempotencyScopeHash: privacycontract.Hash("owner", target.ID.String(), "key-1"),
		RequestHash:          privacycontract.Hash("erase", target.ID.String()),
		ReasonCode:           "owner_request",
	}
	operation, created, err := repo.RequestCredentialErasure(ctx, request)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, domain.PrivateMemoryErasureQueued, operation.Status)
	require.NotNil(t, operation.TargetGeneration)
	ownerIdentityOperation, err := repo.GetOwnerOperation(ctx, teamID, operation.ID, &ownerID, nil)
	require.NoError(t, err)
	require.NotNil(t, ownerIdentityOperation)
	require.Equal(t, operation.ID, ownerIdentityOperation.ID)
	ownerCredentialOperation, err := repo.GetOwnerOperation(ctx, teamID, operation.ID, nil, &target.ID)
	require.NoError(t, err)
	require.NotNil(t, ownerCredentialOperation)
	require.Equal(t, operation.ID, ownerCredentialOperation.ID)
	nonOwnerIdentityID := createLedgerSSOIdentity(t, adminDB, rls, teamID)
	nonOwnerIdentityOperation, err := repo.GetOwnerOperation(ctx, teamID, operation.ID, &nonOwnerIdentityID, nil)
	require.NoError(t, err)
	require.Nil(t, nonOwnerIdentityOperation)
	nonOwnerCredentialOperation, err := repo.GetOwnerOperation(ctx, teamID, operation.ID, nil, &other.ID)
	require.NoError(t, err)
	require.Nil(t, nonOwnerCredentialOperation)
	foreignTeamID := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "private-erasure-foreign"))
	foreignOperation, err := repo.GetOwnerOperation(ctx, foreignTeamID, operation.ID, &ownerID, nil)
	require.NoError(t, err)
	require.Nil(t, foreignOperation)

	replay, created, err := repo.RequestCredentialErasure(ctx, request)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, operation.ID, replay.ID)
	conflicting := request
	conflicting.RequestHash = privacycontract.Hash("different")
	_, _, err = repo.RequestCredentialErasure(ctx, conflicting)
	require.ErrorIs(t, err, ErrPrivateMemoryIdempotency)

	claim, err := repo.ClaimNext(ctx, "private-test-worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.Equal(t, operation.ID, claim.ID)
	_, err = repo.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence+1, nil)
	require.ErrorIs(t, err, ErrPrivateMemoryClaimLost)
	require.NoError(t, repo.ReleaseClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, "lock_timeout"))

	retrying, err := repo.GetOperation(ctx, operation.ID)
	require.NoError(t, err)
	require.NotNil(t, retrying)
	require.NotNil(t, retrying.NextAttemptAt)
	repo.now = func() time.Time { return *retrying.NextAttemptAt }
	claim, err = repo.ClaimNext(ctx, "private-test-worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	completed, err := repo.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, nil)
	require.NoError(t, err)
	require.Equal(t, domain.PrivateMemoryErasureCompleted, completed.Status)
	require.Contains(t, completed.DeletedCounts, "knowledge_ingests")
	require.Contains(t, completed.DeletedCounts, "evidence_conflict_cases")
	require.Contains(t, completed.DeletedCounts, "evidence_conflict_positions")
	require.Contains(t, completed.DeletedCounts, "evidence_conflict_events")
	for _, table := range []string{"session_submissions", "session_events", "session_extraction_checkpoints", "session_submission_receipts", "session_submission_diagnostics"} {
		require.Equal(t, int64(1), completed.DeletedCounts[table], table)
	}
	require.Equal(t, int64(1), completed.DeletedCounts["knowledge_ingests"])
	require.Equal(t, int64(1), completed.DeletedCounts["evidence_conflict_cases"])
	require.Equal(t, int64(2), completed.DeletedCounts["evidence_conflict_positions"])
	require.Equal(t, int64(1), completed.DeletedCounts["evidence_conflict_events"])

	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		for _, fixture := range []struct {
			id      uuid.UUID
			exists  bool
			message string
		}{
			{targetIngest, false, "target private ingest survived"},
			{otherIngest, true, "other private ingest was deleted"},
			{sharedIngest, true, "team-shared ingest was deleted"},
		} {
			var exists bool
			if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM knowledge_ingests WHERE ingest_id = ?)`, fixture.id).Scan(&exists).Error; err != nil {
				return err
			}
			require.Equal(t, fixture.exists, exists, fixture.message)
		}
		var state string
		var generation int64
		if err := tx.Raw(`SELECT lifecycle_state, generation FROM memory_spaces WHERE id = ?`, target.MemorySpaceID).Row().Scan(&state, &generation); err != nil {
			return err
		}
		require.Equal(t, "active", state)
		require.Equal(t, int64(2), generation)
		var credentialStatus string
		if err := tx.Raw(`SELECT status FROM credentials WHERE id = ?`, target.ID).Row().Scan(&credentialStatus); err != nil {
			return err
		}
		require.Equal(t, "active", credentialStatus)
		var beforePayload, afterPayload any
		var metadata string
		if err := tx.Raw(`
			SELECT before_payload, after_payload, metadata::text
			FROM audit_log WHERE memory_space_id = ?
		`, target.MemorySpaceID).Row().Scan(&beforePayload, &afterPayload, &metadata); err != nil {
			return err
		}
		require.Nil(t, beforePayload)
		require.Nil(t, afterPayload)
		require.JSONEq(t, privateMemoryAuditMetadataJSON, metadata)
		return nil
	}))
}

func TestPrivateMemoryIdempotencyConcurrentReplay(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	teamID := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "private-erasure-concurrent-idempotency"))
	ownerID := createLedgerSSOIdentity(t, adminDB, rls, teamID)
	credentialRepo := accesspostgres.NewCredentialRepository(appDB, rls, nil)
	target := createOwnedCredential(t, appDB, rls, credentialRepo, teamID, ownerID, "concurrent")
	repo := NewPrivateMemoryRepository(appDB, rls)
	require.NoError(t, repo.Prepare(ctx))
	request := PrivateMemoryErasureRequest{
		TeamID: teamID, OwnerID: ownerID, CredentialID: target.ID,
		IdempotencyScopeHash: privacycontract.Hash("concurrent", teamID.String(), target.ID.String()),
		RequestHash:          privacycontract.Hash("erase", target.ID.String()),
		ReasonCode:           "owner_request",
	}

	start := make(chan struct{})
	results := make(chan struct {
		operation *domain.PrivateMemoryErasureOperation
		created   bool
		err       error
	}, 2)
	var group sync.WaitGroup
	for range 2 {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			operation, created, err := repo.RequestCredentialErasure(ctx, request)
			results <- struct {
				operation *domain.PrivateMemoryErasureOperation
				created   bool
				err       error
			}{operation: operation, created: created, err: err}
		}()
	}
	close(start)
	group.Wait()
	close(results)

	var operationID uuid.UUID
	createdCount := 0
	for result := range results {
		require.NoError(t, result.err)
		require.NotNil(t, result.operation)
		if result.created {
			createdCount++
		}
		if operationID == uuid.Nil {
			operationID = result.operation.ID
		}
		require.Equal(t, operationID, result.operation.ID)
	}
	require.Equal(t, 1, createdCount)
}

func TestPrivateMemorySSOCredentialDeletePreservesSharedActorMembership(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx := context.Background()
	teamID := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "sso-delete-shared-actor"))
	ownerID := createLedgerSSOIdentity(t, adminDB, rls, teamID)
	credentialRepo := accesspostgres.NewCredentialRepository(appDB, rls, nil)
	target := createOwnedCredential(t, appDB, rls, credentialRepo, teamID, ownerID, "shared-actor-target")
	sibling := createOwnedCredential(t, appDB, rls, credentialRepo, teamID, ownerID, "sibling")
	siblingID := sibling.ID
	require.NotEqual(t, target.MembershipID, sibling.MembershipID)

	repo := NewPrivateMemoryRepository(appDB, rls)
	_, created, err := repo.DisableSSOCredential(testfixture.EmployeeSession(t, ctx, appDB, rls, teamID, ownerID), PrivateMemoryErasureRequest{
		TeamID: teamID, OwnerID: ownerID, CredentialID: target.ID,
		IdempotencyScopeHash: privacycontract.Hash("shared-actor-target", target.ID.String()),
		RequestHash:          privacycontract.Hash("shared-actor-target-request", target.ID.String()),
		ReasonCode:           "credential_deleted",
	})
	require.NoError(t, err)
	require.True(t, created)
	var membershipStatus string
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`
			SELECT status
			FROM team_memberships
			WHERE actor_identity_id = ? AND team_id = ?
		`, sibling.ActorIdentityID, teamID).Row().Scan(&membershipStatus)
	}))
	require.Equal(t, "active", membershipStatus)

	_, created, err = repo.DisableSSOCredential(testfixture.EmployeeSession(t, ctx, appDB, rls, teamID, ownerID), PrivateMemoryErasureRequest{
		TeamID: teamID, OwnerID: ownerID, CredentialID: siblingID,
		IdempotencyScopeHash: privacycontract.Hash("shared-actor-sibling", siblingID.String()),
		RequestHash:          privacycontract.Hash("shared-actor-sibling-request", siblingID.String()),
		ReasonCode:           "credential_deleted",
	})
	require.NoError(t, err)
	require.True(t, created)
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`
			SELECT status
			FROM team_memberships
			WHERE actor_identity_id = ? AND team_id = ?
		`, sibling.ActorIdentityID, teamID).Row().Scan(&membershipStatus)
	}))
	require.Equal(t, "revoked", membershipStatus)
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT status FROM team_memberships WHERE actor_identity_id=? AND team_id=?`, ownerID, teamID).Row().Scan(&membershipStatus)
	}))
	require.Equal(t, "active", membershipStatus, "deleting both issued keys preserves their SSO user's membership")
}

func seedPrivateMemoryIngest(t *testing.T, db *gorm.DB, rls interface {
	WithSystemTx(context.Context, *gorm.DB, func(*gorm.DB) error) error
}, teamID, ownerID, spaceID uuid.UUID, content string) uuid.UUID {
	t.Helper()
	return seedPrivateMemoryIngestAt(t, db, rls, teamID, ownerID, spaceID, content, time.Now().UTC())
}

func seedPrivateMemoryIngestAt(t *testing.T, db *gorm.DB, rls interface {
	WithSystemTx(context.Context, *gorm.DB, func(*gorm.DB) error) error
}, teamID, ownerID, spaceID uuid.UUID, content string, createdAt time.Time) uuid.UUID {
	t.Helper()
	ingestID := uuid.New()
	err := rls.WithSystemTx(context.Background(), db, func(tx *gorm.DB) error {
		return tx.Exec(`
			INSERT INTO knowledge_ingests (
				team_id, ingest_id, owner_profile_id, request_hash, source_summary,
					status, metadata, space_id, created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, 'queued', '{}'::jsonb, ?, ?, ?)
		`, teamID, ingestID, ownerID, "hash-"+ingestID.String(), content, spaceID, createdAt, createdAt).Error
	})
	require.NoError(t, err)
	return ingestID
}

func TestPrivateMigrationSessionOnlyRetentionPreservesAge(t *testing.T) {
	f := legacyPrivateMigrationFixture(t)
	ctx := context.Background()
	owner, member, submission := uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC().Truncate(time.Microsecond)
	latest := now.AddDate(0, 0, -45)
	require.NoError(t, f.rls.WithSystemTx(ctx, f.db, func(tx *gorm.DB) error {
		for _, statement := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO actor_identities(id,kind,team_id,active) VALUES(?,'api_client',?,true)`, []any{owner, f.team}},
			{`INSERT INTO team_memberships(id,team_id,actor_identity_id,status,maximum_grants,sso_entitlement_status) VALUES(?,?,?,'active',ARRAY['read','write'],'active')`, []any{member, f.team, owner}},
			{`INSERT INTO membership_grants(membership_id,grant_name,source) VALUES(?,'read','explicit'),(?,'write','explicit')`, []any{member, member}},
			{`INSERT INTO credentials(id,team_id,actor_identity_id,owner_identity_id,key_hash,key_prefix,key_suffix,name,scopes,memory_binding,memory_space_id) VALUES(?,?,?,?,'synthetic-test-hash',?,'test01','session-only writer',ARRAY['read','write'],'profile_private',?)`, []any{owner, f.team, owner, f.user, owner.String()[:24], f.legacy}},
			{`INSERT INTO ownership_aliases(team_id,legacy_owner_id,canonical_identity_id,credential_id) VALUES(?,?,?,?)`, []any{f.team, owner, owner, owner}},
			{`INSERT INTO session_submissions(team_id,owner_profile_id,space_id,space_generation,submission_id,idempotency_key,request_hash,intake,prior_context,new_event_indices,accepted_event_count,duplicate_event_count,result,created_at) VALUES(?,?,?,1,?,'session-only-retention',?,'{}','[]','[0,1]',2,0,'{"processing_state":"completed"}',?)`, []any{f.team, owner, f.legacy, submission, "sha256:" + strings.Repeat("a", 64), latest}},
		} {
			if err := tx.Exec(statement.query, statement.args...).Error; err != nil {
				return err
			}
		}
		for index, age := range []time.Time{now.AddDate(0, 0, -60), latest} {
			if err := tx.Exec(`INSERT INTO session_events(team_id,owner_profile_id,space_id,space_generation,identity_hash,submission_id,event_index,framework,app_name,user_id,session_id,event_id,body,result,created_at) VALUES(?,?,?,1,?,?,?,'generic','automation','session-only','retention',?,'{"text":"private automation history"}','{}',?)`, f.team, owner, f.legacy, "sha256:"+strings.Repeat(string(rune('b'+index)), 64), submission, index, uuid.NewString(), age).Error; err != nil {
				return err
			}
		}
		return nil
	}))
	report, err := f.repo.InspectPrivateMemoryMigration(ctx)
	require.NoError(t, err)
	require.NoError(t, storage.RunV2Fixture(ctx, f.db, "prepare-private"))
	require.NoError(t, storage.RunV2PrivateMove(ctx, f.db, report.SourceFingerprint))
	require.NoError(t, storage.RunV2Checkpoint(ctx, f.db))
	require.NoError(t, storage.RunUp(ctx, f.db))
	repo := NewPrivateMemoryRepository(f.applicationDB(t), f.rls)
	var destination uuid.UUID
	require.NoError(t, f.rls.WithSystemTx(ctx, f.db, func(tx *gorm.DB) error {
		if err := tx.Raw(`SELECT id FROM memory_spaces WHERE team_id=? AND owner_membership_id=? AND NOT migration_archive`, f.team, member).Row().Scan(&destination); err != nil {
			return err
		}
		var ingests, events int
		if err := tx.Raw(`SELECT count(*) FROM knowledge_ingests WHERE team_id=? AND space_id=?`, f.team, destination).Row().Scan(&ingests); err != nil {
			return err
		}
		require.Zero(t, ingests)
		if err := tx.Raw(`SELECT count(*) FROM session_events WHERE team_id=? AND space_id=?`, f.team, destination).Row().Scan(&events); err != nil {
			return err
		}
		require.Equal(t, 2, events)
		return nil
	}))
	run, created, err := repo.RunRetention(ctx, PrivateMemoryRetentionRequest{ActorClass: domain.PrivateMemoryActorControl, IdempotencyScopeHash: privacycontract.Hash("session-only", "before"), RequestHash: privacycontract.Hash("session-only-request", "before"), RetentionDays: 3650, Now: now})
	require.NoError(t, err)
	require.True(t, created)
	assert.Zero(t, run.QueuedCount)
	require.NoError(t, f.rls.WithSystemTx(ctx, f.db, func(tx *gorm.DB) error {
		var age sql.NullTime
		if err := tx.Raw(`SELECT private_content_at FROM memory_spaces WHERE id=?`, destination).Row().Scan(&age); err != nil {
			return err
		}
		assert.True(t, age.Valid, "session-only migration must participate in retention age backfill")
		if age.Valid {
			assert.WithinDuration(t, latest, age.Time, time.Microsecond, "retention uses the newest original session event, not migration time or other writers")
		}
		return nil
	}))
	run, created, err = repo.RunRetention(ctx, PrivateMemoryRetentionRequest{ActorClass: domain.PrivateMemoryActorControl, IdempotencyScopeHash: privacycontract.Hash("session-only", "released"), RequestHash: privacycontract.Hash("session-only-request", "released"), RetentionDays: 30, Now: now})
	require.NoError(t, err)
	require.True(t, created)
	assert.Equal(t, 1, run.QueuedCount, "expired session-only private history must be queued without another write")
	operations, err := repo.ListOperations(ctx, 100, 0)
	require.NoError(t, err)
	if assert.Len(t, operations, 1) {
		require.NotNil(t, operations[0].SpaceID)
		assert.Equal(t, destination, *operations[0].SpaceID)
	}
}
