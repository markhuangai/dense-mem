//go:build integration

package postgres

import (
	"context"
	accesspostgres "github.com/markhuangai/dense-mem/internal/access/postgres"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
)

func TestPrivateMemoryCredentialRetirementUpgradesActiveErasure(t *testing.T) {
	t.Run("departure after claim does not starve another team", checkDepartureDuringErase)
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx := context.Background()
	teamID := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "private-erasure-active-retirement"))
	ownerID := createLedgerSSOIdentity(t, adminDB, rls, teamID)
	employee := testfixture.EmployeeSession(t, ctx, appDB, rls, teamID, ownerID)
	credentialRepo := accesspostgres.NewCredentialRepository(appDB, rls, nil)
	repo := NewPrivateMemoryRepository(appDB, rls)
	require.NoError(t, repo.Prepare(ctx))

	queuedTarget := createOwnedCredential(t, appDB, rls, credentialRepo, teamID, ownerID, "active-queued")
	seedPrivateMemoryIngest(t, adminDB, rls, teamID, queuedTarget.ID, queuedTarget.MemorySpaceID, "active queued private content")
	queuedErase, created, err := repo.RequestCredentialErasure(ctx, PrivateMemoryErasureRequest{
		TeamID: teamID, OwnerID: queuedTarget.ID, CredentialID: queuedTarget.ID,
		IdempotencyScopeHash: privacycontract.Hash("active-queued-erase", queuedTarget.ID.String()),
		RequestHash:          privacycontract.Hash("active-queued-erase-request", queuedTarget.ID.String()),
		ReasonCode:           "owner_request",
	})
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, domain.PrivateMemoryErasureQueued, queuedErase.Status)

	queuedRetirement, created, err := repo.DisableSSOCredential(employee, PrivateMemoryErasureRequest{
		TeamID: teamID, OwnerID: ownerID, CredentialID: queuedTarget.ID,
		IdempotencyScopeHash: privacycontract.Hash("active-queued-retirement", queuedTarget.ID.String()),
		RequestHash:          privacycontract.Hash("active-queued-retirement-request", queuedTarget.ID.String()),
		ReasonCode:           "credential_deleted",
	})
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, queuedErase.ID, queuedRetirement.ID)
	require.Equal(t, domain.PrivateMemoryRetireCredential, queuedRetirement.Action)
	require.Equal(t, queuedTarget.ID, *queuedRetirement.TargetCredentialID)
	require.Equal(t, queuedErase.TargetGeneration, queuedRetirement.TargetGeneration)
	require.Equal(t, queuedErase.Fence, queuedRetirement.Fence)
	require.Equal(t, queuedErase.WorkerID, queuedRetirement.WorkerID)
	require.Equal(t, queuedErase.LeaseUntil, queuedRetirement.LeaseUntil)
	require.True(t, queuedRetirement.RetireSpace)
	queuedRetirementReplay, replayCreated, err := repo.DisableSSOCredential(employee, PrivateMemoryErasureRequest{
		TeamID: teamID, OwnerID: ownerID, CredentialID: queuedTarget.ID,
		IdempotencyScopeHash: privacycontract.Hash("active-queued-retirement", queuedTarget.ID.String()),
		RequestHash:          privacycontract.Hash("active-queued-retirement-request", queuedTarget.ID.String()),
		ReasonCode:           "credential_deleted",
	})
	require.NoError(t, err)
	require.False(t, replayCreated)
	require.Equal(t, queuedRetirement.ID, queuedRetirementReplay.ID)
	originalEraseReplay, replayCreated, err := repo.RequestCredentialErasure(ctx, PrivateMemoryErasureRequest{
		TeamID: teamID, OwnerID: queuedTarget.ID, CredentialID: queuedTarget.ID,
		IdempotencyScopeHash: privacycontract.Hash("active-queued-erase", queuedTarget.ID.String()),
		RequestHash:          privacycontract.Hash("active-queued-erase-request", queuedTarget.ID.String()),
		ReasonCode:           "owner_request",
	})
	require.NoError(t, err)
	require.False(t, replayCreated)
	require.Equal(t, queuedErase.ID, originalEraseReplay.ID)

	queuedClaim, err := repo.ClaimNext(ctx, "active-queued-retirement-worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, queuedClaim)
	require.Equal(t, queuedRetirement.ID, queuedClaim.ID)
	queuedCompleted, err := repo.ExecuteClaim(ctx, queuedClaim.ID, queuedClaim.WorkerID, queuedClaim.Fence, nil)
	require.NoError(t, err)
	require.Equal(t, domain.PrivateMemoryRetireCredential, queuedCompleted.Action)
	require.Equal(t, domain.PrivateMemoryErasureCompleted, queuedCompleted.Status)

	var lifecycle domain.MemorySpaceLifecycleState
	require.NoError(t, adminDB.Raw(`SELECT lifecycle_state FROM memory_spaces WHERE id = ?`, queuedTarget.MemorySpaceID).Row().Scan(&lifecycle))
	require.Equal(t, domain.MemorySpaceRetired, lifecycle)

	processingTarget := createOwnedCredential(t, appDB, rls, credentialRepo, teamID, ownerID, "active-processing")
	seedPrivateMemoryIngest(t, adminDB, rls, teamID, processingTarget.ID, processingTarget.MemorySpaceID, "active processing private content")
	processingErase, created, err := repo.RequestCredentialErasure(ctx, PrivateMemoryErasureRequest{
		TeamID: teamID, OwnerID: processingTarget.ID, CredentialID: processingTarget.ID,
		IdempotencyScopeHash: privacycontract.Hash("active-processing-erase", processingTarget.ID.String()),
		RequestHash:          privacycontract.Hash("active-processing-erase-request", processingTarget.ID.String()),
		ReasonCode:           "owner_request",
	})
	require.NoError(t, err)
	require.True(t, created)
	processingClaim, err := repo.ClaimNext(ctx, "active-processing-worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, processingClaim)
	require.Equal(t, processingErase.ID, processingClaim.ID)

	processingRetirement, created, err := repo.DisableSSOCredential(employee, PrivateMemoryErasureRequest{
		TeamID: teamID, OwnerID: ownerID, CredentialID: processingTarget.ID,
		IdempotencyScopeHash: privacycontract.Hash("active-processing-retirement", processingTarget.ID.String()),
		RequestHash:          privacycontract.Hash("active-processing-retirement-request", processingTarget.ID.String()),
		ReasonCode:           "credential_deleted",
	})
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, processingErase.ID, processingRetirement.ID)
	require.Equal(t, domain.PrivateMemoryRetireCredential, processingRetirement.Action)
	require.Equal(t, processingTarget.ID, *processingRetirement.TargetCredentialID)
	require.Equal(t, processingErase.TargetGeneration, processingRetirement.TargetGeneration)
	require.Equal(t, processingClaim.Fence, processingRetirement.Fence)
	require.Equal(t, processingClaim.WorkerID, processingRetirement.WorkerID)
	require.Equal(t, processingClaim.LeaseUntil, processingRetirement.LeaseUntil)
	require.Equal(t, processingClaim.AttemptCount, processingRetirement.AttemptCount)
	require.True(t, processingRetirement.RetireSpace)
	processingRetirementReplay, replayCreated, err := repo.DisableSSOCredential(employee, PrivateMemoryErasureRequest{
		TeamID: teamID, OwnerID: ownerID, CredentialID: processingTarget.ID,
		IdempotencyScopeHash: privacycontract.Hash("active-processing-retirement", processingTarget.ID.String()),
		RequestHash:          privacycontract.Hash("active-processing-retirement-request", processingTarget.ID.String()),
		ReasonCode:           "credential_deleted",
	})
	require.NoError(t, err)
	require.False(t, replayCreated)
	require.Equal(t, processingRetirement.ID, processingRetirementReplay.ID)

	processingCompleted, err := repo.ExecuteClaim(ctx, processingClaim.ID, processingClaim.WorkerID, processingClaim.Fence, nil)
	require.NoError(t, err)
	require.Equal(t, domain.PrivateMemoryRetireCredential, processingCompleted.Action)
	require.Equal(t, domain.PrivateMemoryErasureCompleted, processingCompleted.Status)
	require.NoError(t, adminDB.Raw(`SELECT lifecycle_state FROM memory_spaces WHERE id = ?`, processingTarget.MemorySpaceID).Row().Scan(&lifecycle))
	require.Equal(t, domain.MemorySpaceRetired, lifecycle)
}

func TestPrivateMemorySSOCredentialDeleteRetiresOnlyCredentialPrivateSpace(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx := context.Background()
	teamID := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "sso-credential-private-erasure"))
	ownerID := createLedgerSSOIdentity(t, adminDB, rls, teamID)
	employee := testfixture.EmployeeSession(t, ctx, appDB, rls, teamID, ownerID)
	credentialRepo := accesspostgres.NewCredentialRepository(appDB, rls, nil)
	target := createOwnedCredential(t, appDB, rls, credentialRepo, teamID, ownerID, "isolated")
	profile := createOwnedCredential(t, appDB, rls, credentialRepo, teamID, ownerID, "profile")
	shared := createOwnedCredential(t, appDB, rls, credentialRepo, teamID, ownerID, "shared")
	sharedSpaceID, err := credentialRepo.GetTeamSharedSpaceID(ctx, teamID)
	require.NoError(t, err)

	targetIngest := seedPrivateMemoryIngest(t, adminDB, rls, teamID, target.ID, target.MemorySpaceID, "isolated content")
	profileIngest := seedPrivateMemoryIngest(t, adminDB, rls, teamID, profile.ID, profile.MemorySpaceID, "profile content")
	sharedIngest := seedPrivateMemoryIngest(t, adminDB, rls, teamID, target.ID, sharedSpaceID, "shared content")

	repo := NewPrivateMemoryRepository(appDB, rls)
	require.NoError(t, repo.Prepare(ctx))
	request := PrivateMemoryErasureRequest{
		TeamID: teamID, OwnerID: ownerID, CredentialID: target.ID,
		IdempotencyScopeHash: privacycontract.Hash("sso-delete", ownerID.String(), "isolated-key"),
		RequestHash:          privacycontract.Hash("delete", target.ID.String()),
		ReasonCode:           "credential_deleted",
	}
	operation, created, err := repo.DisableSSOCredential(employee, request)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, domain.PrivateMemoryErasureQueued, operation.Status)
	var disabledStatus string
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT status FROM credentials WHERE id = ?`, target.ID).Row().Scan(&disabledStatus)
	}))
	require.Equal(t, "disabled", disabledStatus)

	lockAcquired := make(chan error, 1)
	releaseLock := make(chan struct{})
	lockDone := make(chan error, 1)
	go func() {
		lockErr := rls.WithSystemTx(context.Background(), appDB, func(tx *gorm.DB) error {
			var lockedID uuid.UUID
			if err := tx.Raw(`
				SELECT id
				FROM private_memory_erasure_operations
				WHERE id = ?
				FOR UPDATE
			`, operation.ID).Row().Scan(&lockedID); err != nil {
				return err
			}
			lockAcquired <- nil
			<-releaseLock
			return nil
		})
		if lockErr != nil {
			select {
			case lockAcquired <- lockErr:
			default:
			}
		}
		lockDone <- lockErr
	}()
	require.NoError(t, <-lockAcquired)
	lockReleased := false
	defer func() {
		if !lockReleased {
			close(releaseLock)
			<-lockDone
		}
	}()

	replayCtx, cancelReplay := context.WithTimeout(employee, 2*time.Second)
	defer cancelReplay()
	replay, created, err := repo.DisableSSOCredential(replayCtx, request)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, operation.ID, replay.ID)
	close(releaseLock)
	lockReleased = true
	require.NoError(t, <-lockDone)
	claim, err := repo.ClaimNext(ctx, "sso-delete-worker", time.Minute)
	require.NoError(t, err)
	completed, err := repo.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, nil)
	require.NoError(t, err)
	require.Equal(t, domain.PrivateMemoryErasureCompleted, completed.Status)
	var membershipStatus string
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`
			SELECT status
			FROM team_memberships
			WHERE actor_identity_id = ? AND team_id = ?
		`, target.ID, teamID).Row().Scan(&membershipStatus)
	}))
	require.Equal(t, "revoked", membershipStatus)

	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		for _, fixture := range []struct {
			id     uuid.UUID
			exists bool
		}{
			{targetIngest, false},
			{profileIngest, true},
			{sharedIngest, true},
		} {
			var exists bool
			if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM knowledge_ingests WHERE ingest_id = ?)`, fixture.id).Row().Scan(&exists); err != nil {
				return err
			}
			require.Equal(t, fixture.exists, exists)
		}
		var lifecycle string
		if err := tx.Raw(`SELECT lifecycle_state FROM memory_spaces WHERE id = ?`, target.MemorySpaceID).Row().Scan(&lifecycle); err != nil {
			return err
		}
		require.Equal(t, "retired", lifecycle)
		var profileLifecycle string
		if err := tx.Raw(`SELECT lifecycle_state FROM memory_spaces WHERE id = ?`, profile.MemorySpaceID).Row().Scan(&profileLifecycle); err != nil {
			return err
		}
		require.Equal(t, "active", profileLifecycle)
		var activeCredentials int
		if err := tx.Raw(`SELECT count(*) FROM credentials WHERE id = ANY(?) AND status='active'`, pq.Array([]uuid.UUID{profile.ID, shared.ID})).Row().Scan(&activeCredentials); err != nil {
			return err
		}
		require.Equal(t, 2, activeCredentials)

		if err := tx.Raw(`
			SELECT status
			FROM team_memberships
			WHERE actor_identity_id = ? AND team_id = ?
		`, target.ID, teamID).Row().Scan(&membershipStatus); err != nil {
			return err
		}
		require.Equal(t, "revoked", membershipStatus)
		return nil
	}))

	for _, credentialID := range []uuid.UUID{profile.ID, shared.ID} {
		deleteRequest := PrivateMemoryErasureRequest{
			TeamID: teamID, OwnerID: ownerID, CredentialID: credentialID,
			IdempotencyScopeHash: privacycontract.Hash("sso-delete", ownerID.String(), credentialID.String()),
			RequestHash:          privacycontract.Hash("delete", credentialID.String()),
			ReasonCode:           "credential_deleted",
		}
		deletedOperation, wasCreated, err := repo.DisableSSOCredential(employee, deleteRequest)
		require.NoError(t, err)
		require.True(t, wasCreated)
		require.Equal(t, domain.PrivateMemoryErasureQueued, deletedOperation.Status)
		require.NotNil(t, deletedOperation.SpaceID)
		claim, err := repo.ClaimNext(ctx, "sso-delete-other-worker", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, claim)
		require.Equal(t, deletedOperation.ID, claim.ID)
		completed, err := repo.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, nil)
		require.NoError(t, err)
		require.Equal(t, domain.PrivateMemoryErasureCompleted, completed.Status)
	}

	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		var privateExists, sharedExists bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM knowledge_ingests WHERE ingest_id=?), EXISTS(SELECT 1 FROM knowledge_ingests WHERE ingest_id=?)`, profileIngest, sharedIngest).Row().Scan(&privateExists, &sharedExists); err != nil {
			return err
		}
		require.False(t, privateExists)
		require.True(t, sharedExists)
		return nil
	}))
}

func checkDepartureDuringErase(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	team := uuid.MustParse(createLedgerTeam(t, admin, rls, "departing"))
	human := createLedgerSSOIdentity(t, admin, rls, team)
	var space, mapping, provider uuid.UUID
	require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT s.id,g.id,g.provider_id FROM memory_spaces s JOIN team_memberships m ON m.id=s.owner_membership_id
 JOIN sso_group_mappings g ON g.provider_id=m.sso_provider_id AND g.team_id=m.team_id
 WHERE m.team_id=? AND m.actor_identity_id=? AND NOT s.migration_archive`, team, human).Row().Scan(&space, &mapping, &provider)
	}))
	access := accesspostgres.NewSSORepository(app, rls)
	identity, err := access.GetIdentity(ctx, human)
	require.NoError(t, err)
	grant := domain.SSOGroupMapping{ProviderID: provider, TeamID: team, GroupID: "test-group", Role: "member", Scopes: []string{"read", "write"}, Enabled: true}
	original, err := access.UpsertTeamMembershipForMapping(ctx, *identity, grant, "employee")
	require.NoError(t, err)
	oldNote := seedPrivateMemoryIngest(t, admin, rls, team, original.OwnerID, space, "prior tenure")
	shared, err := accesspostgres.NewCredentialRepository(app, rls, nil).GetTeamSharedSpaceID(ctx, team)
	require.NoError(t, err)
	sharedNote := seedPrivateMemoryIngest(t, admin, rls, team, original.OwnerID, shared, "shared history")
	other := uuid.MustParse(createLedgerTeam(t, admin, rls, "surviving"))
	sibling := createLedgerSSOIdentity(t, admin, rls, other)
	key := createOwnedCredential(t, app, rls, accesspostgres.NewCredentialRepository(app, rls, nil), other, sibling, "active")
	store := NewPrivateMemoryRepository(app, rls)
	require.NoError(t, store.Prepare(ctx))
	enqueue := func(space uuid.UUID) uuid.UUID {
		op, created, err := store.RequestControlErasure(ctx, space, privacycontract.Hash("scope", space.String()), privacycontract.Hash("erase", space.String()), "owner_request")
		require.NoError(t, err)
		require.True(t, created)
		return op.ID
	}
	first := enqueue(space)
	op, err := store.ClaimNext(ctx, "worker", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, op)
	require.Equal(t, first, op.ID)
	unaffected := enqueue(key.MemorySpaceID)
	require.NoError(t, accesspostgres.NewSSORepository(app, rls).DeleteMapping(ctx, provider, mapping))
	// Return before the old worker finishes. The new writer must never inherit
	// the pending target, even when startup checks run with both memberships.
	require.NoError(t, access.CreateMapping(ctx, &grant))
	fresh, err := access.UpsertTeamMembershipForMapping(ctx, *identity, grant, "returning employee")
	require.NoError(t, err)
	require.NotEqual(t, original.ID, fresh.ID)
	require.NotEqual(t, original.OwnerID, fresh.OwnerID)
	returned, err := access.GetTeamMembershipByOwnerID(ctx, fresh.OwnerID)
	require.NoError(t, err)
	require.NotNil(t, returned)
	freshSpace := returned.Membership.MemorySpaceID
	require.NotEqual(t, space, freshSpace)
	freshNote := seedPrivateMemoryIngest(t, admin, rls, team, fresh.OwnerID, freshSpace, "new tenure")
	pool, err := admin.DB()
	require.NoError(t, err)
	startup := func() {
		require.NoError(t, storage.ValidateStartupMigrationState(ctx, pool, storage.MigrationsDir()))
	}
	startup()
	store = NewPrivateMemoryRepository(app, rls)
	require.NoError(t, store.Prepare(ctx))
	_, err = store.ExecuteClaim(ctx, op.ID, op.WorkerID, op.Fence, nil)
	require.NoError(t, err)
	require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
		var state string
		require.NoError(t, tx.Raw("SELECT lifecycle_state FROM memory_spaces WHERE id=?", space).Row().Scan(&state))
		var survived bool
		require.NoError(t, tx.Raw(`SELECT NOT EXISTS(SELECT FROM knowledge_ingests WHERE ingest_id=?)
 AND EXISTS(SELECT FROM knowledge_ingests WHERE ingest_id=? AND owner_profile_id=? AND space_id=?)
 AND EXISTS(SELECT FROM knowledge_ingests WHERE ingest_id=? AND owner_profile_id=? AND space_id=?)
 AND NOT EXISTS(SELECT FROM private_retirement_intents WHERE team_id=?)`, oldNote, freshNote, fresh.OwnerID, freshSpace, sharedNote, original.OwnerID, shared, team).Row().Scan(&survived))
		require.True(t, survived)
		require.Equal(t, "retired", state)
		return nil
	}))
	startup()
	restarted := NewPrivateMemoryRepository(app, rls)
	require.NoError(t, restarted.Prepare(ctx))
	next, err := restarted.ClaimNext(ctx, "replacement", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, next)
	require.Equal(t, unaffected, next.ID)
	_, err = restarted.ExecuteClaim(ctx, next.ID, next.WorkerID, next.Fence, nil)
	require.NoError(t, err)

}
