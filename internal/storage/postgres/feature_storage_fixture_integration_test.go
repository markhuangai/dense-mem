//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

func featureStorageFixture(t *testing.T) (*sql.DB, string, evidenceOnlyMigrationFixture) {
	t.Helper()
	ctx := context.Background()
	db, dsn, cleanup := openMigrationTarget(t, ctx)
	t.Cleanup(cleanup)
	require.NoError(t, RunV2SQLFixture(ctx, db, dsn, "raw-before-evidence"))
	fixture := insertEvidenceOnlyMigrationFixture(t, ctx, db, false)
	require.NoError(t, RunV2SQLFixture(ctx, db, dsn, "raw-evidence"))
	return db, dsn, fixture
}

func featureStorageSnapshot(t *testing.T, db *sql.DB, table string) string {
	t.Helper()
	var body string
	require.NoError(t, execPostgresTxMode(context.Background(), db, "system", func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT COALESCE(jsonb_agg(to_jsonb(source) ORDER BY to_jsonb(source)::text)::text,'[]') FROM ` + quoteMigrationIdentifier(table) + ` source`).Scan(&body)
	}))
	return body
}
