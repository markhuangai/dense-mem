//go:build integration

package migrationapp

import (
	"context"
	"testing"

	"github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestFeatureStoragePostgresLogOnlyFailureAndRecovery(t *testing.T) {
	db, _ := openMigrationProgressDB(t)
	migrator, err := postgres.NewLegacyMigrator(db)
	require.NoError(t, err)
	require.NoError(t, migrator.PrepareEvidenceOnlyMigration(context.Background()))
	seedProgressMigration(t, db, 210, 0)
	require.NoError(t, migrator.RunUpThroughEvidenceOnly(context.Background()))
	seedFeatureStorageProgress(t, db, 210)
	require.NoError(t, migrator.PrepareFeatureStorageMigration(context.Background()))
	installFeatureStorageFailure(t, db)
	logs := newProgressLog(t)
	err = runLegacyUp(context.Background(), db, 0, logs.logger)
	require.ErrorContains(t, err, "feature_storage_destination_payload_mismatch")
	committed, failed := false, false
	for _, event := range logs.records(t) {
		if event["msg"] == "feature_storage_migration_progress" && event["phase"] == "copy" && event["work_unit"] == "ontology_record_revisions" && event["state"] == "batch_committed" {
			require.Equal(t, float64(100), event["committed_rows"])
			require.Equal(t, "committed", event["transaction_outcome"])
			committed = true
		}
		if event["msg"] == "feature_storage_migration_failed" {
			require.Equal(t, "feature_storage_destination_payload_mismatch", event["failure_reason"])
			require.Equal(t, "rolled_back", event["transaction_outcome"])
			require.Equal(t, "incomplete", event["capture_state"])
			require.NotEmpty(t, event["migration_execution_id"])
			require.NotEmpty(t, event["inventory_identity"])
			require.NotEmpty(t, event["source_fingerprint"])
			require.Equal(t, "resume_matching_application_after_resolving_reported_cause", event["recovery_action"])
			failed = true
		}
	}
	require.True(t, committed)
	require.True(t, failed)
	require.NoError(t, db.Exec(`DROP TRIGGER feature_storage_fixture_failure ON ontology_topic_revision_payloads;DROP FUNCTION feature_storage_fixture_failure()`).Error)
	require.NoError(t, runLegacyUp(context.Background(), db, 0, logs.logger))
	var cutoverExecutionID, partitionExecutionID any
	events := logs.records(t)
	for _, event := range events {
		if event["msg"] == "operation_log_partition_migration_completed" {
			partitionExecutionID = event["migration_execution_id"]
		}
		if event["msg"] == "feature_storage_migration_progress" && event["phase"] == "cutover" && event["state"] == "completed" {
			require.Equal(t, "committed", event["transaction_outcome"])
			if event["capture_state"] == "incomplete" {
				require.Equal(t, "wait_observation_unavailable", event["capture_reason"], "%v", event)
				warned := false
				for _, observation := range events {
					if observation["msg"] == "feature_storage_migration_capture_incomplete" && observation["migration_execution_id"] == event["migration_execution_id"] {
						require.Equal(t, "WARN", observation["level"])
						require.Equal(t, "wait_observation_unavailable", observation["capture_reason"])
						warned = true
					}
				}
				require.True(t, warned, "incomplete capture requires its warning: %v", event)
			} else {
				require.Equal(t, "complete", event["capture_state"], "%v", event)
				require.Empty(t, event["capture_reason"])
			}
			cutoverExecutionID = event["migration_execution_id"]
		}
	}
	require.NotEmpty(t, cutoverExecutionID)
	require.Equal(t, cutoverExecutionID, partitionExecutionID)
	var count int
	require.NoError(t, postgres.NewRLS().WithSystemTx(context.Background(), db, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM topic_revision_payloads`).Row().Scan(&count)
	}))
	require.Equal(t, 210, count)
}

func TestFeatureStoragePostgresRestrictedRuntimeReceipt(t *testing.T) {
	db, admin := openOntologyUpgradeRuntimeDB(t)
	require.NoError(t, runLegacyUp(context.Background(), db, 0, newProgressLog(t).logger))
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
	require.NoError(t, postgres.RunDown(ctx, db))
	require.ErrorIs(t, postgres.RunDown(ctx, db), postgres.ErrInvalidMigrationState)
	require.NoError(t, RunUp(ctx, db, 0, logs))
	require.NoError(t, postgres.RunDown(ctx, db))

	// A subsequent statement can fail after admission. The protected log
	// must identify the failed step without exposing its SQL or values.
	before := v3History(t, db, postgres.V3AuditRetentionVersion+1)
	require.NoError(t, admin.Exec("INSERT INTO app_config(key,value) VALUES ('fixture_next','reserved')").Error)
	failure := newProgressLog(t)
	err = RunUp(ctx, db, 0, failure.logger)
	require.ErrorContains(t, err, "SQLSTATE 23505")
	require.NotContains(t, err.Error(), "fixture_next")
	assertV3Failure(t, failure, "apply_sql", "v3_migration", "v3_upgrade/20261229180059", "unknown")
	require.Equal(t, before, v3History(t, db, postgres.V3AuditRetentionVersion+1))
	require.NoError(t, admin.Exec("DELETE FROM app_config WHERE key='fixture_next' AND value='reserved'").Error)
	require.NoError(t, RunUp(ctx, db, 0, logs))
	assertNextMigration(t, db)
	require.NoError(t, postgres.ValidateStartupMigrationState(ctx, pool, postgres.MigrationsDir()))
}
