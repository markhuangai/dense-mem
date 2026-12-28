//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func createCanceledRelationshipTelemetryIndex(t *testing.T, ctx context.Context, db *sql.DB, indexName, tableName, columns string) {
	t.Helper()
	blocker, err := db.Conn(ctx)
	require.NoError(t, err)
	defer blocker.Close()
	_, err = blocker.ExecContext(ctx, "BEGIN TRANSACTION ISOLATION LEVEL REPEATABLE READ")
	require.NoError(t, err)
	defer func() { _, _ = blocker.ExecContext(context.Background(), "ROLLBACK") }()
	_, err = blocker.ExecContext(ctx, "SELECT 1 FROM "+tableName+" LIMIT 1")
	require.NoError(t, err)

	buildConn, err := db.Conn(ctx)
	require.NoError(t, err)
	defer buildConn.Close()
	var backendPID int
	require.NoError(t, buildConn.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&backendPID))
	buildCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	buildDone := make(chan error, 1)
	go func() {
		_, buildErr := buildConn.ExecContext(buildCtx, fmt.Sprintf("CREATE INDEX CONCURRENTLY %s ON %s(%s)", indexName, tableName, columns))
		buildDone <- buildErr
	}()

	var invalid bool
	assert.Eventually(t, func() bool {
		return db.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM pg_index
				WHERE indexrelid = $1::regclass
				  AND NOT indisvalid
			)`, indexName).Scan(&invalid) == nil && invalid
	}, 10*time.Second, 50*time.Millisecond, "canceled index build did not create an invalid index")

	var canceled bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT pg_cancel_backend($1)", backendPID).Scan(&canceled))
	require.True(t, canceled)
	_, err = blocker.ExecContext(ctx, "COMMIT")
	require.NoError(t, err)
	require.Error(t, <-buildDone)
}

func indexIsValid(t *testing.T, ctx context.Context, db *sql.DB, indexName string) bool {
	t.Helper()
	var valid bool
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT indisvalid
		FROM pg_index
		WHERE indexrelid = $1::regclass
	`, indexName).Scan(&valid))
	return valid
}
