//go:build integration

package postgres

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMigrationStartupClassifierCoversFreshLegacyBridgeAndCleanStates(t *testing.T) {
	ctx := context.Background()
	sqlDB, cleanup := openMigrationSQLDB(t, ctx)
	defer cleanup()
	state, err := ClassifyMigrationState(ctx, sqlDB, LegacyMigrationsDir())
	require.NoError(t, err)
	require.Equal(t, MigrationStateFresh, state.Kind)

	runGooseUpTo(t, ctx, sqlDB, 2026080905)
	state, err = ClassifyMigrationState(ctx, sqlDB, LegacyMigrationsDir())
	require.NoError(t, err)
	require.Equal(t, MigrationStateLegacy, state.Kind)

	runGooseUpTo(t, ctx, sqlDB, 2026081001)
	state, err = ClassifyMigrationState(ctx, sqlDB, LegacyMigrationsDir())
	require.NoError(t, err)
	require.Equal(t, MigrationStateBridge, state.Kind)

	require.NoError(t, NewLegacyMigratorWithDB(sqlDB).RunUp(ctx))
	state, err = ClassifyMigrationState(ctx, sqlDB, LegacyMigrationsDir())
	require.NoError(t, err)
	require.Equal(t, MigrationStateClean, state.Kind)
	require.False(t, migrationControlRetirementApplied(t, ctx, sqlDB))
	require.NoError(t, ValidateLegacyStartupMigrationState(ctx, sqlDB, LegacyMigrationsDir()))
}
