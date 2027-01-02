//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/pressly/goose/v3"

	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/stretchr/testify/require"
)

func runMigrationControlRetirementOnly(t *testing.T, ctx context.Context, db *sql.DB) error {
	t.Helper()
	// The released retirement command would first advance the runtime. Apply
	// only the approved archived SQL to preserve the pre-snapshot stop.
	const file = "20260917010001_retire_migration_control.sql"
	data, err := os.ReadFile(filepath.Join(LegacyMigrationsDir(), "v2_6", file))
	require.NoError(t, err)
	provider, err := goose.NewProvider(goose.DialectPostgres, db, fstest.MapFS{file: &fstest.MapFile{Data: data}}, goose.WithDisableGlobalRegistry(true))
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
