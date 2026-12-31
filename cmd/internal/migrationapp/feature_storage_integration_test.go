//go:build integration

package migrationapp

import (
	"context"
	"testing"

	"github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/stretchr/testify/require"
)

func TestFeatureStoragePostgresRestrictedRuntimeReceipt(t *testing.T) {
	db, admin := openOntologyUpgradeRuntimeDB(t)
	require.NoError(t, postgres.RunV2Fixture(t.Context(), db, "startup"))
	pool, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, postgres.ValidateLegacyStartupMigrationState(context.Background(), pool, postgres.LegacyMigrationsDir()))
	var remaining int
	require.NoError(t, db.Raw(`SELECT count(*) FROM pg_policy WHERE polname IN ('feature_storage_marker_insert','feature_storage_inventory_read')`).Row().Scan(&remaining))
	require.Zero(t, remaining)

	// An operator racing a second rollback must never roll back the entry
	// or lose the earlier feature cutover receipt.
	ctx := t.Context()
	logs := newRecordingLogger()
	history := v3History(t, db, topicUpgradeTargetVersion)
	extraMigration(t)
	require.NoError(t, RunUp(ctx, db, 0, logs))
	assertNextMigration(t, db)
	m, err := postgres.NewMigrator(db)
	require.NoError(t, err)
	m.WithPreflight(func(pending, empty bool) error {
		require.False(t, pending)
		require.False(t, empty)
		return RunDown(ctx, db, 0, logs)
	})
	require.ErrorContains(t, m.RunDown(ctx), "rollback target changed")
	require.Equal(t, history, v3History(t, db, topicUpgradeTargetVersion))
	require.ErrorIs(t, postgres.RunDown(ctx, db), postgres.ErrInvalidMigrationState)
	require.NoError(t, RunUp(ctx, db, 0, logs))
	require.NoError(t, postgres.RunDown(ctx, db))

	// A subsequent statement can fail after admission. The protected log
	// must identify the failed step without exposing its SQL or values.
	before := v3History(t, db, postgres.V3LocalHistoryVersion+1)
	require.NoError(t, admin.Exec("INSERT INTO app_config(key,value) VALUES ('fixture_next','reserved')").Error)
	failure := newProgressLog(t)
	err = RunUp(ctx, db, 0, failure.logger)
	require.ErrorContains(t, err, "SQLSTATE 23505")
	require.NotContains(t, err.Error(), "fixture_next")
	assertV3Failure(t, failure, "apply_sql", "v3_migration", "v3_upgrade/20261231135819", "unknown")
	require.Equal(t, before, v3History(t, db, postgres.V3LocalHistoryVersion+1))
	require.NoError(t, admin.Exec("DELETE FROM app_config WHERE key='fixture_next' AND value='reserved'").Error)
	retry := newProgressLog(t)
	require.NoError(t, RunUp(ctx, db, 0, retry.logger))
	require.True(t, progressHas(t, retry, "postgres migrations completed", ""))
	var validated bool
	for _, event := range retry.records(t) {
		if event["msg"] == "postgres_v3_migration" && event["stage"] == "validated" {
			require.NotEmpty(t, event["migration_execution_id"])
			require.EqualValues(t, postgres.V3LocalHistoryVersion+1, event["migration_version"])
			require.Equal(t, "v3_upgrade/20261231135820", event["checkpoint"])
			require.Equal(t, "committed", event["transaction_outcome"])
			validated = true
		}
	}
	require.True(t, validated, "retry log must confirm the upgraded checkpoint")
	assertNextMigration(t, db)
	require.NoError(t, postgres.ValidateStartupMigrationState(ctx, pool, postgres.MigrationsDir()))
}
