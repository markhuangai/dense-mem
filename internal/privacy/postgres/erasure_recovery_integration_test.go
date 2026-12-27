//go:build integration

package postgres

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
)

func TestPrivateErasureRecovery(t *testing.T) {
	admin, db, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	team := uuid.MustParse(createLedgerTeam(t, admin, rls, "erasure-recovery"))
	owner := createLedgerSSOIdentity(t, admin, rls, team)
	var membership uuid.UUID
	require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
		return tx.Raw("SELECT id FROM team_memberships WHERE team_id=? AND actor_identity_id=?", team, owner).Row().Scan(&membership)
	}))
	target := createOwnedCredential(t, access.NewCredentialRepository(db, rls, nil), team, owner, "erase")
	other := createOwnedCredential(t, access.NewCredentialRepository(db, rls, nil), team, owner, "retain")
	ingest := seedPrivateMemoryIngest(t, admin, rls, team, target.ID, target.MemorySpaceID, "remove")
	survivor := seedPrivateMemoryIngest(t, admin, rls, team, other.ID, other.MemorySpaceID, "retain")
	catalog := NewMemorySpaceRepository(db, rls)
	_, err := catalog.EnsurePrivate(ctx, team, uuid.Nil)
	require.Error(t, err)
	profile := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*domain.MemorySpace, error) {
		return NewMemorySpaceRepository(d, rls).EnsurePrivate(ctx, team, membership)
	})
	shared, err := catalog.GetTeamShared(ctx, team)
	require.NoError(t, err)
	allowed := testfixture.RetriedResult(t, db, func(d *gorm.DB) ([]*domain.MemorySpace, error) {
		return NewMemorySpaceRepository(d, rls).ListAllowed(ctx, team, []domain.MemorySpaceAccess{{}, {ID: profile.ID}})
	})
	require.Len(t, allowed, 2)
	require.ElementsMatch(t, []uuid.UUID{profile.ID, shared.ID}, []uuid.UUID{allowed[0].ID, allowed[1].ID})
	hidden, err := catalog.GetByIDForTeam(ctx, uuid.New(), profile.ID)
	require.NoError(t, err)
	require.Nil(t, hidden)

	repo := NewPrivateMemoryRepository(db, rls)
	retry := func(call func(*PrivateMemoryRepositoryImpl) error) {
		t.Helper()
		testfixture.AfterInterruptions(t, db, func(d *gorm.DB) error {
			r := NewPrivateMemoryRepository(d, rls)
			r.ordered, r.lineage = repo.ordered, repo.lineage
			return call(r)
		})
	}
	retry(func(r *PrivateMemoryRepositoryImpl) error { return r.Prepare(ctx) })
	require.NoError(t, repo.Prepare(ctx))
	var hold *domain.PrivateMemoryLegalHold
	var changed bool
	retry(func(r *PrivateMemoryRepositoryImpl) error {
		hold, changed, err = r.PlaceLegalHold(ctx, target.MemorySpaceID, "investigation")
		return err
	})
	require.True(t, changed)
	_, _, err = repo.PlaceLegalHold(ctx, target.MemorySpaceID, "different")
	require.ErrorIs(t, err, ErrPrivateMemoryHoldConflict)
	var spaces []domain.PrivateMemorySpaceMetadata
	retry(func(r *PrivateMemoryRepositoryImpl) error {
		spaces, err = r.ListSpaces(ctx, maximumPrivateMemoryListLimit+1, -1)
		return err
	})
	var held []uuid.UUID
	for _, space := range spaces {
		if space.ActiveHold != nil {
			require.Equal(t, hold.ID, space.ActiveHold.ID)
			held = append(held, space.Space.ID)
		}
	}
	require.Equal(t, []uuid.UUID{target.MemorySpaceID}, held)
	request := PrivateMemoryErasureRequest{TeamID: team, OwnerID: target.ID, CredentialID: target.ID, IdempotencyScopeHash: privacy.Hash("credential", target.ID.String()), RequestHash: privacy.Hash("erase", target.ID.String()), ReasonCode: "owner_request"}
	_, _, err = repo.RequestCredentialErasure(ctx, request)
	require.ErrorIs(t, err, ErrPrivateMemoryLegalHold)
	retry(func(r *PrivateMemoryRepositoryImpl) error {
		_, changed, err = r.ReleaseLegalHold(ctx, target.MemorySpaceID)
		return err
	})
	require.True(t, changed)
	var operation, claim, finished *domain.PrivateMemoryErasureOperation
	retry(func(r *PrivateMemoryRepositoryImpl) error {
		operation, changed, err = r.RequestCredentialErasure(ctx, request)
		return err
	})
	require.True(t, changed)
	retry(func(r *PrivateMemoryRepositoryImpl) error {
		claim, err = r.ClaimNext(ctx, "purge", 5*time.Minute)
		return err
	})
	require.NotNil(t, claim)
	require.Equal(t, operation.ID, claim.ID)
	require.ErrorIs(t, repo.RenewClaim(ctx, claim.ID, "other", claim.Fence, time.Minute), ErrPrivateMemoryClaimLost)
	retry(func(r *PrivateMemoryRepositoryImpl) error {
		return r.RenewClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, 5*time.Minute)
	})
	retry(func(r *PrivateMemoryRepositoryImpl) error {
		finished, err = r.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, nil)
		return err
	})
	require.Equal(t, domain.PrivateMemoryErasureCompleted, finished.Status)
	require.Equal(t, int64(1), finished.DeletedCounts["knowledge_ingests"])
	_, err = repo.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, nil)
	require.ErrorIs(t, err, ErrPrivateMemoryClaimLost)
	require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
		var ids []uuid.UUID
		if err := tx.Raw("SELECT ingest_id FROM knowledge_ingests WHERE ingest_id IN (?,?)", ingest, survivor).Scan(&ids).Error; err != nil {
			return err
		}
		require.Equal(t, []uuid.UUID{survivor}, ids)
		return nil
	}))

	profileRequest := PrivateMemoryErasureRequest{TeamID: team, OwnerID: owner, IdempotencyScopeHash: privacy.Hash("profile", owner.String()), RequestHash: privacy.Hash("erase", owner.String()), ReasonCode: "owner_request"}
	wrong := requestctx.WithActor(ctx, requestctx.Actor{TeamID: team, IdentityID: uuid.New()})
	_, _, err = repo.RequestProfileErasure(wrong, profileRequest)
	require.ErrorIs(t, err, domain.ErrMemoryWriteDenied)
	retry(func(r *PrivateMemoryRepositoryImpl) error {
		operation, changed, err = r.RequestProfileErasure(ctx, profileRequest)
		return err
	})
	require.True(t, changed)
	require.Equal(t, profile.ID, *operation.SpaceID)
	replay, created, err := repo.RequestProfileErasure(ctx, profileRequest)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, operation.ID, replay.ID)
	retry(func(r *PrivateMemoryRepositoryImpl) error {
		claim, err = r.ClaimNext(ctx, "profile", time.Minute)
		return err
	})
	require.Equal(t, operation.ID, claim.ID)
	retry(func(r *PrivateMemoryRepositoryImpl) error {
		return r.ReleaseClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, "manifest_mismatch")
	})
	var pending *domain.PrivateMemoryErasureOperation
	retry(func(r *PrivateMemoryRepositoryImpl) error {
		pending, err = r.GetOwnerOperation(ctx, team, operation.ID, &owner, nil)
		return err
	})
	require.Equal(t, domain.PrivateMemoryErasureQueued, pending.Status)
	require.NotNil(t, pending.NextAttemptAt)
	retirement := PrivateMemoryErasureRequest{TeamID: team, OwnerID: owner, CredentialID: target.ID, IdempotencyScopeHash: privacy.Hash("retire", target.ID.String()), RequestHash: privacy.Hash("retire-request", target.ID.String()), ReasonCode: "owner_request"}
	retry(func(r *PrivateMemoryRepositoryImpl) error {
		operation, changed, err = r.DisableSSOCredential(ctx, retirement)
		return err
	})
	require.True(t, changed)
	require.True(t, operation.RetireSpace)
	var operations []domain.PrivateMemoryErasureOperation
	retry(func(r *PrivateMemoryRepositoryImpl) error {
		operations, err = r.ListOperations(ctx, 0, 0)
		return err
	})
	require.Len(t, operations, 3)
	retention := PrivateMemoryRetentionRequest{ActorClass: domain.PrivateMemoryActorControl, IdempotencyScopeHash: privacy.Hash("scope"), RequestHash: privacy.Hash("retention")}
	_, _, err = repo.RunRetention(ctx, retention)
	require.ErrorIs(t, err, ErrPrivateMemoryRetentionDisabled)
	retention.RetentionDays = 30
	var run *domain.PrivateMemoryRetentionRun
	retry(func(r *PrivateMemoryRepositoryImpl) error {
		run, changed, err = r.RunRetention(ctx, retention)
		return err
	})
	require.True(t, changed)
	require.Zero(t, run.QueuedCount)
	var runs []domain.PrivateMemoryRetentionRun
	retry(func(r *PrivateMemoryRepositoryImpl) error {
		runs, err = r.ListRetentionRuns(ctx, 0, 0)
		return err
	})
	require.Len(t, runs, 1)
	require.Equal(t, run.ID, runs[0].ID)
	retention.RequestHash = privacy.Hash("conflicting")
	_, _, err = repo.RunRetention(ctx, retention)
	require.ErrorIs(t, err, ErrPrivateMemoryIdempotency)
}
