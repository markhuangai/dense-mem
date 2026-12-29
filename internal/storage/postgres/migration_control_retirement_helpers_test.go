//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/stretchr/testify/require"
)

func runMigrationControlRetirementOnly(t *testing.T, ctx context.Context, db *sql.DB) error {
	t.Helper()
	migrationDir := t.TempDir()
	releaseDir := filepath.Join(migrationDir, "v2_6")
	require.NoError(t, os.MkdirAll(releaseDir, 0o755))
	sourcePath := filepath.Join(LegacyMigrationsDir(), "v2_6", "20260917010001_retire_migration_control.sql")
	contents, err := os.ReadFile(sourcePath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(releaseDir, "20260917010001_retire_migration_control.sql"), contents, 0o644))
	provider, err := newMigrationProvider(migrationDir, db, false)
	require.NoError(t, err)
	_, err = provider.UpTo(ctx, migrationControlRetirementVersion)
	return err
}

func seedMigrationControlRetirementFixture(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	require.NoError(t, execPostgresTxMode(ctx, db, "migration", func(tx *sql.Tx) error {
		return testfixture.SeedRetirement(ctx, tx)
	}))
}

func migrationControlRetirementAllMarkerSnapshot(t *testing.T, ctx context.Context, db *sql.DB) string {
	t.Helper()
	var snapshot string
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT COALESCE(string_agg(
				format('%s|%s|%s|%s|%s|%s|%s|%s|%s',
				       marker_id::text, marker_kind, version, status,
				       COALESCE(run_id::text, ''), corpus_hash, gate_report_hash,
				       metadata::text, created_at::text),
				E'\n' ORDER BY created_at, marker_id), '')
			FROM v2_compatibility_markers
		`).Scan(&snapshot)
	}))
	return snapshot
}
