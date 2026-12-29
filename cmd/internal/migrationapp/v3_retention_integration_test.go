//go:build integration

package migrationapp

import (
	"log/slog"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/operations"
	operationspg "github.com/markhuangai/dense-mem/internal/operations/postgres"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestV3RetentionMeasurement(t *testing.T) {
	s := newSchemaCluster(t)
	t.Run("fresh", func(t *testing.T) {
		db := s.open(t, "fresh", "")
		empty := RetentionSnapshot(t, t.Context(), db)
		require.Nil(t, empty.Tables["goose_db_version"])
		v3Startup(t, db, domain.V3Fresh)
		fresh := RetentionSnapshot(t, t.Context(), db)
		require.Zero(t, fresh.Tables["private_memory_migration_records"].Rows)
		require.Zero(t, fresh.Writers)
		trace := s.addImportedMapping(t, "fresh", db)
		inventory := RetentionSnapshot(t, t.Context(), db)
		require.Len(t, inventory.Mappings, 2)
		for i, g := range inventory.Mappings {
			require.True(t, g.Imported && g.Supporting && !g.Sealed)
			require.Equal(t, i == 1, g.Purged)
			require.EqualValues(t, 1, g.Rows)
			require.Positive(t, g.EstimatedRowBytes)
		}
		measureRestarts(t, db, domain.V3Fresh)
		trace()
	})
	t.Run("upgrade", func(t *testing.T) {
		ctx := t.Context()
		db := s.open(t, "upgrade", "")
		legacy, err := storage.NewLegacyMigrator(db)
		require.NoError(t, err)
		require.NoError(t, legacy.RunUpTo(ctx, 20261013010000))
		rls := storage.NewRLS()
		team, _, ingests := testfixture.SeedLegacyPrivateHistory(t, db, rls, 2)
		require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			return testfixture.InsertLegacyAssessment(tx, team, ingests[0])
		}))
		require.NoError(t, legacy.PreparePrivateMemoryMigration(ctx))
		require.NoError(t, migratePrivateMemory(ctx, db, ""))
		require.NoError(t, legacy.PrepareEvidenceOnlyMigration(ctx))
		require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			return tx.Exec(`INSERT INTO private_memory_legal_holds(team_id,space_id,reason_code,actor_class,released_at)
 SELECT team_id,id,'retention','control',now() FROM memory_spaces CROSS JOIN generate_series(1,2)
 WHERE team_id=? AND kind='private' AND lifecycle_state='active' AND NOT migration_archive
 ORDER BY id LIMIT 2`, team).Error
		}))
		require.NoError(t, legacy.RunUpThroughEvidenceOnly(ctx))
		checkStartup(t, db)
		before := RetentionSnapshot(t, ctx, db)
		require.EqualValues(t, 2, before.Writers)
		require.Equal(t, before.Writers, before.Shown)
		require.False(t, before.Truncated)
		require.Positive(t, before.Tables["private_memory_migration_constraints"].Rows)
		require.Positive(t, before.Tables["private_memory_migration_records"].IndexBytes)
		require.EqualValues(t, 2, before.Tables["private_memory_legal_holds"].Rows)
		require.Zero(t, before.ActiveHolds)
		require.True(t, slices.ContainsFunc(before.Mappings, func(g mappingGroup) bool { return g.Sealed && !g.Purged }))
		require.True(t, slices.ContainsFunc(before.Mappings, func(g mappingGroup) bool { return !g.Sealed && !g.Purged }))
		for _, g := range before.Mappings {
			require.False(t, g.Imported)
			require.Positive(t, g.Rows)
		}
		v3Startup(t, db, domain.V3Upgrade)
		after := RetentionSnapshot(t, ctx, db)
		require.Equal(t, before.Mappings, after.Mappings)
		require.Greater(t, after.Tables["goose_db_version"].Rows, before.Tables["goose_db_version"].Rows)
		measureRestarts(t, db, domain.V3Upgrade)

		// Model an incomplete restore in this disposable database. The existing
		// checkpoint notices a short count but accepts growth with the final key intact.
		s.setup(t, "upgrade", `DELETE FROM private_memory_legal_holds WHERE id=(
 SELECT id FROM private_memory_legal_holds ORDER BY id LIMIT 1)`)
		verify := func() error {
			return rls.WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
				return storage.VerifyV3Lineage(ctx, tx.Statement.ConnPool, domain.V3Upgrade)
			})
		}
		require.Error(t, verify())
		s.setup(t, "upgrade", `INSERT INTO private_memory_legal_holds(team_id,space_id,reason_code,actor_class)
 SELECT team_id,space_id,'later','control' FROM private_memory_legal_holds`)
		require.NoError(t, verify())
		grown := RetentionSnapshot(t, ctx, db)
		require.EqualValues(t, 1, grown.ActiveHolds)
		require.EqualValues(t, 2, grown.Tables["private_memory_legal_holds"].Rows)
		// The historical check above deliberately accepts this same-count loss.
		// Both current entry points must instead block it before serving.
		s.refuseLineage(t, "upgrade", db, true, "private_memory_legal_holds")
	})
}

// Keep fixture setup, validation and inventory queries outside both samples.
// Local and coverage runs exercise correctness without collecting timings.
func measureRestarts(t *testing.T, db *gorm.DB, origin string) {
	t.Helper()
	ctx := t.Context()
	history := v3History(t, db, storage.V3RecallRetirementVersion)
	repo := operationspg.NewAuthorityRepository(db, storage.NewRLS())
	logger := slog.New(slog.DiscardHandler)
	hosted := os.Getenv("DENSE_MEM_CI_PRECHECK_RUN_ID") != "" && os.Getenv("DENSE_MEM_CI_PRECHECK_NETWORK") != "" && testing.CoverMode() == ""
	var migration, classification []int64
	var started time.Time
	for {
		if hosted {
			started = time.Now()
		}
		err := RunUp(ctx, db, time.Minute, logger)
		if hosted {
			migration = append(migration, time.Since(started).Microseconds())
		}
		require.NoError(t, err)
		if hosted {
			started = time.Now()
		}
		authority, err := operations.ClassifyAuthority(ctx, repo)
		if hosted {
			classification = append(classification, time.Since(started).Microseconds())
		}
		require.NoError(t, err)
		require.NoError(t, operations.CheckActiveAuthority(authority))
		require.Equal(t, origin, authority.Marker.MarkerKind)
		require.Equal(t, history, v3History(t, db, storage.V3RecallRetirementVersion))
		if !hosted {
			return
		}
		if len(migration) == 5 {
			break
		}
	}
	for name, samples := range map[string][]int64{"RunUp": migration, "ClassifyAuthority": classification} {
		ordered := slices.Clone(samples)
		slices.Sort(ordered)
		t.Logf("v3_retention_restart origin=%s operation=%s samples_us=%v median_us=%d", origin, name, samples, ordered[2])
	}
}
