//go:build integration

package postgres

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
)

func TestPrivateHistoryMigrationRecovery(t *testing.T) {
	f := legacyPrivateMigrationFixture(t)
	f.seedDependentRelationship(t)
	ctx := t.Context()
	repo := func(d *gorm.DB) *PrivateMemoryRepositoryImpl { return NewPrivateMemoryRepository(d, f.rls) }
	report := testfixture.RetriedResult(t, f.db, func(d *gorm.DB) (*privacy.PrivateMemoryMigrationReport, error) {
		return repo(d).InspectPrivateMemoryMigration(ctx)
	})
	require.Empty(t, report.Blockers)
	migrator, err := storage.NewLegacyMigrator(f.db)
	require.NoError(t, err)
	require.NoError(t, migrator.PreparePrivateMemoryMigration(ctx))
	wrong := "sha256:" + strings.Repeat("0", 64)
	require.ErrorIs(t, f.repo.MigratePrivateMemory(ctx, wrong), privacy.ErrPrivateMemoryMigrationBlocked)
	// This operation deliberately commits batches. Each interrupted transaction
	// must roll back and a fresh repository must resume from the retained phase.
	testfixture.AfterInterruptions(t, f.db, func(d *gorm.DB) error { return repo(d).MigratePrivateMemory(ctx, report.SourceFingerprint) })
	require.ErrorIs(t, f.repo.MigratePrivateMemory(ctx, wrong), privacy.ErrPrivateMemoryMigrationBlocked)
	require.NoError(t, f.repo.MigratePrivateMemory(ctx, report.SourceFingerprint))
	require.NoError(t, f.rls.WithSystemTx(ctx, f.db, func(tx *gorm.DB) error {
		var hash, proposal, phase string
		var unfinished int
		if err := tx.Raw("SELECT request_hash,proposal::text FROM knowledge_ingests WHERE team_id=? AND ingest_id=?", f.team, f.ingestA).Row().Scan(&hash, &proposal); err != nil {
			return err
		}
		require.Equal(t, "unchanged-hash:"+f.ingestA.String(), hash)
		require.JSONEq(t, `{"historical_targetless":true}`, proposal)
		if err := tx.Raw("SELECT phase,(SELECT count(*) FROM private_memory_migration_records WHERE NOT completed) FROM private_memory_migration_state WHERE singleton").Row().Scan(&phase, &unfinished); err != nil {
			return err
		}
		require.Equal(t, "ready", phase)
		require.Zero(t, unfinished)
		return nil
	}))
	require.NoError(t, migrator.RunUp(ctx))
	// Retry the v3 transition against the original conversion fingerprint.
	// An old operator approval must fail both before entry and after restart.
	entry, err := storage.NewMigrator(f.db)
	require.NoError(t, err)
	require.ErrorIs(t, entry.WithPrivateFingerprint(wrong).RunUp(ctx), privacy.ErrPrivateMemoryMigrationBlocked)
	require.NoError(t, entry.WithPrivateFingerprint(report.SourceFingerprint).RunUp(ctx))
	require.ErrorIs(t, entry.WithPrivateFingerprint(wrong).RunUp(ctx), privacy.ErrPrivateMemoryMigrationBlocked)
}
