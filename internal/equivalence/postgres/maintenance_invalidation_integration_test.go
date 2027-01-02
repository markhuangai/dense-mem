//go:build integration

package postgres

import (
	"context"
	"testing"

	organization "github.com/markhuangai/dense-mem/internal/equivalence"
	"github.com/markhuangai/dense-mem/internal/equivalence/assessment"

	"github.com/google/uuid"
	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestEquivalenceMaintenancePrivateGenerationAndABCIsolation(t *testing.T) {
	f := newOrganizationFixture(t)
	other := maintenanceOtherTeam(t, f)
	ctx := context.Background()
	shared := f.organizationEvidence(t, 1, "Owner B shared fact.", nil)
	private := &domain.Credential{ID: uuid.New(), TeamID: uuid.MustParse(f.team), Name: "private", KeyHash: "synthetic-" + uuid.NewString(), KeyPrefix: uuid.NewString()[:24], KeySuffix: "test", Scopes: []string{"read", "write"}}
	require.NoError(t, access.NewCredentialRepository(f.app, f.rls, nil).CreateCredential(ctx, private))
	privateCtx := requestctx.WithAllowedSpaces(ctx, []domain.MemorySpaceAccess{{ID: private.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: private.MemorySpaceGeneration}})
	privateResult, err := f.knowledge.CreateIngestForTest(privateCtx, knowledge.CreateIngestInput{TeamID: f.team, OwnerProfileID: private.ID.String(), SpaceID: private.MemorySpaceID.String(), SpaceGeneration: private.MemorySpaceGeneration, Evidence: []knowledge.EvidenceInput{{Content: "Private source must remain excluded."}}})
	require.NoError(t, err)
	peer := other.organizationEvidence(t, 0, "Actor C other-team fact.", nil)
	seedOrganizationVectors(t, f, []contract.SourceHandle{shared})
	seedOrganizationVectors(t, other, []contract.SourceHandle{peer})
	config := maintenanceSettings(t, f)
	service := organization.NewMaintenanceService(organization.MaintenanceDependencies{
		Repository: f.store, Equivalence: f.store, Config: config, DefaultModel: "fixture-model",
		Organizer: func(model string, capacity int64, accounting assessment.AttemptAccounting) *organization.Service {
			svc, _ := organizationFixtureServiceWithAccounting(t, f, nil, nil, model, maintenanceFixtureLimits(), accounting, int(capacity))
			return svc
		},
	})
	drainMaintenance(t, service)
	var privateCount int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM equivalence_maintenance_sources WHERE source_id=?`, privateResult.Evidence[0].FragmentID).Row().Scan(&privateCount))
	require.Zero(t, privateCount)
	for _, owner := range []int{0, 1} {
		var count int
		require.NoError(t, f.rls.WithTeamTx(f.actor(owner, "member"), f.app, f.team, func(tx *gorm.DB) error {
			return tx.Raw(`SELECT count(*) FROM equivalence_maintenance_sources WHERE team_id=?::uuid AND source_id=?`, f.team, shared.ID).Row().Scan(&count)
		}))
		require.Equal(t, 1, count)
	}
	var leaked int
	require.NoError(t, f.rls.WithTeamTx(other.actor(0, "manager"), f.app, other.team, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM equivalence_maintenance_sources WHERE team_id=?::uuid`, f.team).Row().Scan(&leaked)
	}))
	require.Zero(t, leaked)
	_, err = service.Status(other.actor(0, "manager"))
	require.ErrorIs(t, err, contract.ErrUnauthorized)
	require.NoError(t, f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error {
		return tx.Exec(`UPDATE memory_spaces SET generation=generation+1 WHERE team_id=?::uuid AND id=?::uuid`, f.team, f.space).Error
	}))
	f.generation++
	currentShared := f.organizationEvidence(t, 1, "New generation shared fact.", nil)
	seedOrganizationVectors(t, f, []contract.SourceHandle{currentShared})
	drainMaintenance(t, service)
	var oldLive int
	require.NoError(t, f.rls.WithTeamTx(ctx, f.app, f.team, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM equivalence_maintenance_sources WHERE team_id=?::uuid AND space_generation<?`, f.team, f.generation).Row().Scan(&oldLive)
	}))
	require.Zero(t, oldLive)
	var current int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM equivalence_maintenance_batches WHERE team_id=?::uuid AND space_generation=? AND status='completed'`, f.team, f.generation).Row().Scan(&current))
	require.Greater(t, current, 0)
}

func TestEquivalenceMaintenanceMarkerFrameRLS(t *testing.T) {
	f := newOrganizationFixture(t)
	other := maintenanceOtherTeam(t, f)
	old := maintenanceEvidence(t, f, "Historical marker")
	peer := maintenanceEvidence(t, other, "Other-team marker")
	require.NoError(t, f.rls.WithSystemTx(context.Background(), f.app, func(tx *gorm.DB) error {
		return tx.Exec(`UPDATE memory_spaces SET generation=generation+1 WHERE team_id=?::uuid AND id=?::uuid`, f.team, f.space).Error
	}))
	f.generation++
	current := maintenanceEvidence(t, f, "Current marker")
	inspect := func(tx *gorm.DB) error {
		var visible, historical, crossTeam int
		err := tx.Raw(`SELECT count(DISTINCT anchor_id) FILTER (WHERE anchor_id=?),count(*) FILTER (WHERE anchor_id=?),count(*) FILTER (WHERE anchor_id=?) FROM equivalence_maintenance_markers`, current.ID, old.ID, peer.ID).Row().Scan(&visible, &historical, &crossTeam)
		if err != nil {
			return err
		}
		require.Equal(t, 1, visible)
		require.Zero(t, historical)
		require.Zero(t, crossTeam)
		return nil
	}
	for _, owner := range []int{0, 1} {
		ctx := f.actor(owner, "member")
		require.NoError(t, f.rls.WithTeamTx(ctx, f.app, f.team, inspect))
		require.NoError(t, f.rls.WithTeamProfileTx(ctx, f.app, f.team, f.owners[owner], func(tx *gorm.DB) error {
			if err := inspect(tx); err != nil {
				return err
			}
			if err := tx.Exec(`UPDATE equivalence_maintenance_markers SET cursor='expanded' WHERE anchor_kind='evidence_fragments' AND anchor_id=?`, current.ID).Error; err != nil {
				return err
			}
			if err := tx.Exec(`SELECT dense_mem_enqueue_equivalence_marker(?::uuid,?::uuid,?,'evidence_fragments',?,'evidence',?)`, f.team, f.space, f.generation, current.ID, current.ID).Error; err != nil {
				return err
			}
			var cursor string
			if err := tx.Raw(`SELECT cursor FROM equivalence_maintenance_markers WHERE anchor_kind='evidence_fragments' AND anchor_id=?`, current.ID).Row().Scan(&cursor); err != nil {
				return err
			}
			require.Empty(t, cursor)
			return nil
		}))
		err := f.rls.WithTeamProfileTx(ctx, f.app, f.team, f.owners[owner], func(tx *gorm.DB) error {
			return tx.Exec(`INSERT INTO equivalence_maintenance_markers(team_id,shared_space_id,space_generation,anchor_kind,anchor_id,target_kind,target_id) VALUES (?::uuid,?::uuid,?,'evidence_fragments',?,'evidence',?)`, f.team, f.space, f.generation-1, uuid.NewString(), old.ID).Error
		})
		require.ErrorContains(t, err, "row-level security")
	}
	require.NoError(t, f.rls.WithTeamProfileTx(other.actor(0, "member"), f.app, other.team, other.owners[0], func(tx *gorm.DB) error {
		var leaked int
		if err := tx.Raw(`SELECT count(*) FROM equivalence_maintenance_markers WHERE team_id=?::uuid`, f.team).Row().Scan(&leaked); err != nil {
			return err
		}
		require.Zero(t, leaked)
		return nil
	}))
	for _, mode := range []string{"system", "migration"} {
		require.NoError(t, f.rls.WithSystemTx(context.Background(), f.app, func(tx *gorm.DB) error {
			if err := tx.Exec(`SELECT set_config('app.tx_mode',?,true)`, mode).Error; err != nil {
				return err
			}
			var visible int
			if err := tx.Raw(`SELECT count(DISTINCT anchor_id) FROM equivalence_maintenance_markers WHERE anchor_id IN (?,?,?)`, current.ID, old.ID, peer.ID).Row().Scan(&visible); err != nil {
				return err
			}
			require.Equal(t, 3, visible)
			return nil
		}))
	}
}
