//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	migrationControlRetirementVersion int64 = 20260917010001
)

var migrationControlRetirementTables = []string{
	"v2_migration_runs",
	"v2_migration_corpus_items",
	"v2_migration_source_maps",
	"v2_migration_checkpoints",
	"v2_migration_errors",
	"v2_migration_exclusions",
	"v2_migration_gate_results",
	"v2_migration_operator_actions",
}

func migrationControlRetirementApplied(t *testing.T, ctx context.Context, db *sql.DB) bool {
	t.Helper()
	var applied bool
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM goose_db_version
			WHERE version_id = $1 AND is_applied
		)
	`, migrationControlRetirementVersion).Scan(&applied))
	return applied
}
