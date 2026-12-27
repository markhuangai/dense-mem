//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"gorm.io/gorm"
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

func openMigrationControlRetirementBackupContainer(t *testing.T, ctx context.Context) (testcontainers.Container, *sql.DB, string, func()) {
	t.Helper()
	container, err := testfixture.Run(ctx, "pgvector/pgvector:0.8.2-pg18-trixie", postgresTestContainerOptions()...)
	require.NoError(t, err)
	sourceDSN, err := postgresTestContainerDSN(ctx, container)
	require.NoError(t, err)
	db, err := Open(ctx, &testConfig{dsn: sourceDSN})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	cleanup := func() {
		_ = sqlDB.Close()
		_ = container.Terminate(ctx)
	}
	return container, sqlDB, sourceDSN, cleanup
}

func openRetirementBackupDatabase(t *testing.T, ctx context.Context, sourceDSN, databaseName string) *gorm.DB {
	t.Helper()
	parsed, err := url.Parse(sourceDSN)
	require.NoError(t, err)
	parsed.Path = "/" + databaseName
	db, err := Open(ctx, &testConfig{dsn: parsed.String()})
	require.NoError(t, err)
	return db
}

func containerExec(t *testing.T, ctx context.Context, container testcontainers.Container, command []string) {
	t.Helper()
	exitCode, output, err := container.Exec(ctx, command)
	require.NoError(t, err)
	outputBytes, readErr := io.ReadAll(output)
	require.NoError(t, readErr)
	require.Zero(t, exitCode, "container command failed: %s", strings.TrimSpace(string(outputBytes)))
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
