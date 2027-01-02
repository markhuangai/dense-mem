//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"errors"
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

	current := NewMigratorWithDB(sqlDB)

	t.Run("fresh database reports pending without creating goose_db_version", func(t *testing.T) {
		hasPending, err := current.HasPending(ctx)
		require.NoError(t, err)
		require.True(t, hasPending)

		stop := errors.New("operator rejected empty target")
		err = NewMigratorWithDB(sqlDB).WithPreflight(func(pending, empty bool) error {
			require.True(t, pending)
			require.True(t, empty)
			return stop
		}).RunUp(ctx)
		require.ErrorIs(t, err, stop)
		var versionTableExists bool
		require.NoError(t, sqlDB.QueryRowContext(ctx, `SELECT to_regclass('public.goose_db_version') IS NOT NULL`).Scan(&versionTableExists))
		require.False(t, versionTableExists, "HasPending must not create goose_db_version on a fresh database")
	})

	t.Run("incomplete checkpoint is refused", func(t *testing.T) {
		require.NoError(t, RunV2Fixture(ctx, db, "prepare-private"))

		pending, err := current.HasPending(ctx)
		require.False(t, pending)
		require.ErrorIs(t, err, ErrInvalidMigrationState)
	})

	t.Run("verified checkpoint reports pending while excluding retirement migration", func(t *testing.T) {
		require.NoError(t, RunV2Checkpoint(ctx, db))

		var retirementApplied bool
		require.NoError(t, sqlDB.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM goose_db_version WHERE version_id = $1 AND is_applied)`,
			migrationControlRetirementMaintenanceVersion,
		).Scan(&retirementApplied))
		require.False(t, retirementApplied)

		// A complete v2 source has entry and integrity migrations pending.
		// Rehearse incomplete restores without committing any catalog damage.
		checkIncompleteCheckpoint(t, sqlDB)
		hasPending, err := current.HasPending(ctx)
		require.NoError(t, err)
		require.True(t, hasPending)
		require.ErrorContains(t, ValidateStartupMigrationState(ctx, sqlDB, MigrationsDir()), "pending v3 migrations")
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

		hasPending, err := NewMigratorWithDB(scopedSQLDB).HasPending(ctx)
		require.ErrorIs(t, err, ErrInvalidMigrationState)
		require.False(t, hasPending)
		require.ErrorContains(t, NewMigratorWithDB(scopedSQLDB).Status(ctx), "unshadowed public schema")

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

		// Restore the same journal row in place. Appending it with a new ID
		// would leave the next history probe testing a reordered checkpoint.
		var id int64
		var stamp time.Time
		require.NoError(t, sqlDB.QueryRowContext(ctx, `DELETE FROM goose_db_version WHERE version_id=$1 RETURNING id,tstamp`, earliestNonZeroVersion).Scan(&id, &stamp))
		t.Cleanup(func() {
			_, err := sqlDB.ExecContext(context.Background(),
				`INSERT INTO goose_db_version(id,version_id,is_applied,tstamp) VALUES($1,$2,true,$3)`, id, earliestNonZeroVersion, stamp)
			require.NoError(t, err)
		})

		hasPending, err := current.HasPending(ctx)
		require.ErrorIs(t, err, ErrInvalidMigrationState)
		require.ErrorContains(t, err, "complete the pinned v2.9.9 route")
		require.False(t, hasPending)
	})

	t.Run("unknown history blocks both pending checks and startup", func(t *testing.T) {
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

		hasPending, err := current.HasPending(ctx)
		require.ErrorIs(t, err, ErrInvalidMigrationState)
		require.ErrorContains(t, err, "unknown, unordered or newer v3 version")
		require.False(t, hasPending)
		require.ErrorIs(t, ValidateStartupMigrationState(ctx, sqlDB, MigrationsDir()), ErrInvalidMigrationState)
	})
}

func checkIncompleteCheckpoint(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	b, err := loadV3(MigrationsDir())
	require.NoError(t, err)
	for _, tc := range []struct{ damage, reason string }{
		{"CREATE TEMP TABLE goose_db_version(id int)", "unshadowed public schema"},
		{"CREATE TABLE public.unexpected_restore_table(id int)", "unexpected object (identifier omitted)"},
		// The journal also identifies the migration owner for every table.
		{"DROP TABLE goose_db_version", "catalog differs from checkpoint"},
		{"TRUNCATE goose_db_version", "missing zero row"},
		{"DELETE FROM goose_db_version WHERE version_id>0", "schema without migration history"},
		{"UPDATE goose_db_version SET is_applied=false WHERE id=1", "invalid initial row"},
		{"UPDATE goose_db_version SET id=id+10000 WHERE id=(SELECT max(id) FROM goose_db_version)", "inconsistent Goose sequence"},
		{"UPDATE goose_db_version SET version_id=20260917010001 WHERE id=2", "misordered or duplicate receipt"},
		{"UPDATE goose_db_version SET version_id=20261226010000 WHERE id=3", "unexpected origin"},
		{"INSERT INTO goose_db_version(version_id,is_applied) VALUES (20260917010001,true)", "detached tables and receipt disagree"},
		{"INSERT INTO goose_db_version(version_id,is_applied) VALUES (20261228010001,true)", "unknown, unordered or newer v3 version"},
		{"DELETE FROM heading_maintenance", "incomplete defaults"},
		{"UPDATE private_memory_migration_state SET phase='ready'", "incompatible cutover or data migration receipts"},
		{"INSERT INTO v2_compatibility_markers(marker_kind,version,status) VALUES('v3_upgrade','premature','compatible')", "origin or entry receipt mismatch"},
	} {
		func() {
			tx, err := db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer tx.Rollback()
			_, err = tx.ExecContext(ctx, tc.damage)
			require.NoError(t, err, tc.damage)
			_, err = b.classify(ctx, tx)
			require.ErrorIs(t, err, ErrInvalidMigrationState, tc.damage)
			require.ErrorContains(t, err, tc.reason, tc.damage)
		}()
	}
}
