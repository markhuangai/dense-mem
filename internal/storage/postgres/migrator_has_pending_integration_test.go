//go:build integration

package postgres

import (
	"context"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMigratorHasPending(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	dsn, cleanup := skipIfNoPostgres(t, ctx)
	defer cleanup()
	if os.Getenv("DATABASE_URL") != "" {
		isolatedDSN, isolatedCleanup := createMigrationTestDatabase(t, ctx, dsn)
		dsn = isolatedDSN
		defer isolatedCleanup()
	}

	db, err := Open(ctx, &testConfig{dsn: dsn})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer sqlDB.Close()

	migrator := NewLegacyMigratorWithDB(sqlDB)

	t.Run("fresh database reports pending without creating goose_db_version", func(t *testing.T) {
		hasPending, err := migrator.HasPending(ctx)
		require.NoError(t, err)
		require.True(t, hasPending)

		var versionTableExists bool
		require.NoError(t, sqlDB.QueryRowContext(ctx, `SELECT to_regclass('public.goose_db_version') IS NOT NULL`).Scan(&versionTableExists))
		require.False(t, versionTableExists, "HasPending must not create goose_db_version on a fresh database")
	})

	t.Run("partially migrated database reports pending", func(t *testing.T) {
		require.NoError(t, migrator.PreparePrivateMemoryMigration(ctx))

		hasPending, err := migrator.HasPending(ctx)
		require.NoError(t, err)
		require.True(t, hasPending)
	})

	t.Run("fully migrated runtime database reports no pending while excluding retirement migration", func(t *testing.T) {
		require.NoError(t, migrator.RunUp(ctx))

		var retirementApplied bool
		require.NoError(t, sqlDB.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM goose_db_version WHERE version_id = $1 AND is_applied)`,
			migrationControlRetirementMaintenanceVersion,
		).Scan(&retirementApplied))
		require.False(t, retirementApplied)

		hasPending, err := migrator.HasPending(ctx)
		require.NoError(t, err)
		require.False(t, hasPending)
	})

	t.Run("custom search_path stays read-only when current schema lacks goose_db_version", func(t *testing.T) {
		const otherSchema = "goose_has_pending_isolated"
		_, err := sqlDB.ExecContext(ctx, `CREATE SCHEMA `+otherSchema)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = sqlDB.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS `+otherSchema+` CASCADE`)
		})

		parsed, err := url.Parse(dsn)
		require.NoError(t, err)
		query := parsed.Query()
		query.Set("search_path", otherSchema+",public")
		parsed.RawQuery = query.Encode()

		scopedDB, err := Open(ctx, &testConfig{dsn: parsed.String()})
		require.NoError(t, err)
		scopedSQLDB, err := scopedDB.DB()
		require.NoError(t, err)
		defer scopedSQLDB.Close()

		hasPending, err := NewLegacyMigratorWithDB(scopedSQLDB).HasPending(ctx)
		require.NoError(t, err)
		require.True(t, hasPending)

		var createdInOther bool
		require.NoError(t, sqlDB.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_tables WHERE schemaname = $1 AND tablename = 'goose_db_version')`,
			otherSchema,
		).Scan(&createdInOther))
		require.False(t, createdInOther, "HasPending must not create goose_db_version in a custom current_schema")
	})

	t.Run("unapplied out-of-order migration fails closed", func(t *testing.T) {
		var earliestNonZeroVersion int64
		require.NoError(t, sqlDB.QueryRowContext(ctx,
			`SELECT min(version_id) FROM goose_db_version WHERE is_applied AND version_id > 0`,
		).Scan(&earliestNonZeroVersion))
		require.Positive(t, earliestNonZeroVersion)

		_, err := sqlDB.ExecContext(ctx, `DELETE FROM goose_db_version WHERE version_id = $1`, earliestNonZeroVersion)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = sqlDB.ExecContext(context.Background(),
				`INSERT INTO goose_db_version(version_id, is_applied) VALUES($1, true)`,
				earliestNonZeroVersion,
			)
		})

		hasPending, err := migrator.HasPending(ctx)
		require.Error(t, err)
		require.False(t, hasPending)
	})

	t.Run("database newer than runtime sources reports false from HasPending and fails startup validation", func(t *testing.T) {
		var maxVersion int64
		require.NoError(t, sqlDB.QueryRowContext(ctx,
			`SELECT max(version_id) FROM goose_db_version WHERE is_applied`,
		).Scan(&maxVersion))
		futureVersion := maxVersion + 100

		_, err := sqlDB.ExecContext(ctx,
			`INSERT INTO goose_db_version(version_id, is_applied) VALUES($1, true)`,
			futureVersion,
		)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = sqlDB.ExecContext(context.Background(), `DELETE FROM goose_db_version WHERE version_id = $1`, futureVersion)
		})

		hasPending, err := migrator.HasPending(ctx)
		require.NoError(t, err)
		require.False(t, hasPending)
		require.Error(t, ValidateLegacyStartupMigrationState(ctx, sqlDB, LegacyMigrationsDir()))
	})
}
