//go:build integration

package postgres

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMigrationStartupClassifierCoversFreshLegacyBridgeAndCleanStates(t *testing.T) {
	ctx := context.Background()
	sqlDB, dsn, cleanup := openMigrationTarget(t, ctx)
	defer cleanup()
	state, err := ClassifyMigrationState(ctx, sqlDB, LegacyMigrationsDir())
	require.NoError(t, err)
	require.Equal(t, MigrationStateFresh, state.Kind)

	require.NoError(t, RunV2SQLFixture(ctx, sqlDB, dsn, "before-bridge"))
	state, err = ClassifyMigrationState(ctx, sqlDB, LegacyMigrationsDir())
	require.NoError(t, err)
	require.Equal(t, MigrationStateLegacy, state.Kind)

	require.NoError(t, RunV2SQLFixture(ctx, sqlDB, dsn, "bridge"))
	state, err = ClassifyMigrationState(ctx, sqlDB, LegacyMigrationsDir())
	require.NoError(t, err)
	require.Equal(t, MigrationStateBridge, state.Kind)
	require.ErrorIs(t, NewMigratorWithDB(sqlDB).RunUp(ctx), ErrInvalidMigrationState)

	require.NoError(t, RunV2SQLFixture(ctx, sqlDB, dsn, "checkpoint"))
	state, err = ClassifyMigrationState(ctx, sqlDB, LegacyMigrationsDir())
	require.NoError(t, err)
	require.Equal(t, MigrationStateClean, state.Kind)
	require.False(t, migrationControlRetirementApplied(t, ctx, sqlDB))
	require.NoError(t, ValidateLegacyStartupMigrationState(ctx, sqlDB, LegacyMigrationsDir()))
	require.NoError(t, NewMigratorWithDB(sqlDB).RunUp(ctx))
	require.NoError(t, ValidateStartupMigrationState(ctx, sqlDB, MigrationsDir()))
}
