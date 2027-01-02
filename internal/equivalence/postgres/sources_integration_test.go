//go:build integration

package postgres

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestEquivalenceSharedSourceIsolationAndFreshness(t *testing.T) {
	f := newEquivalenceFixture(t)
	evidence := f.evidence(t, 1, "Atlas uses PostgreSQL for durable data.")
	handle := contract.SourceHandle{Kind: contract.EvidenceSource, ID: evidence.Evidence[0].FragmentID, Version: 1}
	f.source(t, handle)
	read, err := f.store.ReadSources(f.actor(0, "manager"), f.team, []contract.SourceHandle{handle})
	require.NoError(t, err)
	require.Equal(t, f.owners[1], read[0].OwnerID)
	private := &domain.Credential{ID: uuid.New(), TeamID: uuid.MustParse(f.team), Name: "private", KeyHash: "synthetic-private", KeyPrefix: strings.ReplaceAll(uuid.NewString(), "-", "")[:24], KeySuffix: "privat", Scopes: []string{"read", "write"}}
	require.NoError(t, access.NewCredentialRepository(f.admin, f.rls, nil).CreateCredential(context.Background(), private))
	privateContext := requestctx.WithAllowedSpaces(context.Background(), []domain.MemorySpaceAccess{{ID: private.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: private.MemorySpaceGeneration}})
	privateEvidence, err := f.knowledge.CreateIngestForTest(privateContext, knowledge.CreateIngestInput{TeamID: f.team, OwnerProfileID: private.ID.String(), SpaceID: private.MemorySpaceID.String(), SpaceGeneration: private.MemorySpaceGeneration, Evidence: []knowledge.EvidenceInput{{Content: "Private material must remain excluded."}}})
	require.NoError(t, err)
	_, err = f.store.ReadSources(context.Background(), f.team, []contract.SourceHandle{{Kind: contract.EvidenceSource, ID: privateEvidence.Evidence[0].FragmentID, Version: 1}})
	require.ErrorIs(t, err, contract.ErrSourceStale)
	other := &domain.Team{Name: "other-" + uuid.NewString()}
	require.NoError(t, access.NewTeamRepository(f.admin, f.rls).Create(context.Background(), other))
	thirdCredential := &domain.Credential{ID: uuid.New(), TeamID: other.ID, Name: "actor-c", KeyHash: "synthetic-c", KeyPrefix: strings.ReplaceAll(uuid.NewString(), "-", "")[:24], KeySuffix: "test", Scopes: []string{"read", "write"}}
	require.NoError(t, access.NewCredentialRepository(f.admin, f.rls, nil).CreateCredential(context.Background(), thirdCredential))
	third := requestctx.WithActor(context.Background(), requestctx.Actor{TeamID: other.ID, OwnerID: thirdCredential.ID, Role: "manager", Grants: []string{"read", "write"}})
	_, err = f.store.ReadSources(third, f.team, []contract.SourceHandle{handle})
	require.ErrorIs(t, err, contract.ErrUnauthorized)
	var count int
	require.NoError(t, f.rls.WithTeamTx(context.Background(), f.app, other.ID.String(), func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM evidence_fragments WHERE team_id=?::uuid`, f.team).Row().Scan(&count)
	}))
	require.Zero(t, count)
}

func TestEquivalenceUnavailableSnapshotRetainsScopedHandleForMaintenance(t *testing.T) {
	f := newEquivalenceFixture(t)
	handle := contract.SourceHandle{Kind: contract.EvidenceSource, ID: uuid.NewString(), Version: 1}
	require.NoError(t, f.rls.WithTeamTx(context.Background(), f.app, f.team, func(tx *gorm.DB) error {
		fence := scope{TeamID: f.team, SpaceID: f.space, Generation: f.generation}
		snapshot, err := readSource(tx, fence, handle)
		require.ErrorIs(t, err, contract.ErrSourceStale)
		require.False(t, snapshot.Eligible)
		require.Equal(t, handle, snapshot.SourceHandle)
		require.Equal(t, f.team, snapshot.TeamID)
		require.Equal(t, f.space, snapshot.SpaceID)
		require.Equal(t, f.generation, snapshot.Generation)
		return refreshSourceSnapshot(tx, fence, handle)
	}))
	var status string
	var eligible bool
	require.NoError(t, f.rls.WithTeamTx(context.Background(), f.app, f.team, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT equivalence_status,eligible FROM equivalence_maintenance_sources WHERE team_id=?::uuid AND source_kind=? AND source_id=?`, f.team, handle.Kind, handle.ID).Row().Scan(&status, &eligible)
	}))
	require.Equal(t, "unavailable", status)
	require.False(t, eligible)
}
