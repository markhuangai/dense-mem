//go:build integration

package postgres

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMigrationControlRetirementRejectsPendingRuntimePredecessor(t *testing.T) {
	ctx := context.Background()
	sqlDB, dsn, cleanup := openMigrationTarget(t, ctx)
	defer cleanup()

	require.NoError(t, RunV2SQLFixture(ctx, sqlDB, dsn, "detached"))
	seedMigrationControlRetirementFixture(t, ctx, sqlDB)

	err := runMigrationControlRetirementOnly(t, ctx, sqlDB)
	require.Error(t, err)
	require.Contains(t, err.Error(), "required runtime migration 20260913020001 is not applied")
	require.False(t, migrationControlRetirementApplied(t, ctx, sqlDB))
	for _, table := range migrationControlRetirementTables {
		require.True(t, tableExists(t, ctx, sqlDB, table), "%s must remain after predecessor rejection", table)
	}

	// A v2 operator could retire the controls before the feature snapshot.
	// The later upgrade must not require checkpoints for those eight tables.
	require.NoError(t, RunV2SQLFixture(ctx, sqlDB, dsn, "retirement-ready"))
	require.NoError(t, runMigrationControlRetirementOnly(t, ctx, sqlDB))
	require.NoError(t, RunV2SQLFixture(ctx, sqlDB, dsn, "checkpoint"))
	require.NoError(t, NewMigratorWithDB(sqlDB).RunUp(ctx))
	require.NoError(t, ValidateStartupMigrationState(ctx, sqlDB, MigrationsDir()))
	for _, table := range migrationControlRetirementTables {
		require.False(t, tableExists(t, ctx, sqlDB, table))
	}
}
