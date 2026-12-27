//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestOperationLogProjectionMigrationResumesWithForcedRLS(t *testing.T) {
	ctx := context.Background()
	admin, runtime := openOperationLogProjectionMigrationDBs(t, ctx)
	const blankID = "00000000-0000-4000-8000-000000000001"
	lastCommittedID := fmt.Sprintf("00000000-0000-4000-8000-%012d", operationLogProjectionBatchSize)
	interruptedID := fmt.Sprintf("00000000-0000-4000-8000-%012d", operationLogProjectionBatchSize+1)
	_, err := admin.ExecContext(ctx, `
		INSERT INTO operation_logs (id, severity, severity_rank, message, attrs)
		SELECT ('00000000-0000-4000-8000-' || lpad(number::text,12,'0'))::uuid,
			'INFO', 20, 'retained', CASE WHEN number = 1
				THEN '{"invocation_id":"","reference_type":null,"keep":true}'::jsonb
				ELSE jsonb_build_object('invocation_id', number, 'reference_type', 'test', 'reference_id', number)
			END
		FROM generate_series(1,$1::int) AS number
	`, operationLogProjectionBatchSize+1)
	require.NoError(t, err)
	var unchangedTuple string
	require.NoError(t, admin.QueryRowContext(ctx, "SELECT ctid::text FROM operation_logs WHERE id=$1", blankID).Scan(&unchangedTuple))
	_, err = admin.ExecContext(ctx, `
		CREATE FUNCTION interrupt_operation_log_backfill() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'test interrupted the operation log backfill';
		END;
		$$;
		CREATE TRIGGER interrupt_operation_log_backfill BEFORE UPDATE OF attrs ON operation_logs
			FOR EACH ROW WHEN (OLD.id = `+pq.QuoteLiteral(interruptedID)+`::uuid)
			EXECUTE FUNCTION interrupt_operation_log_backfill();
	`)
	require.NoError(t, err)

	provider, err := newRuntimeMigrationProvider(LegacyMigrationsDir(), runtime, true)
	require.NoError(t, err)
	_, err = provider.UpTo(ctx, operationLogProjectionVersion)
	require.ErrorContains(t, err, "test interrupted the operation log backfill")
	var lastID string
	var backfilled bool
	require.NoError(t, admin.QueryRowContext(ctx, `
		SELECT last_id::text, backfilled FROM operation_log_projection_progress
	`).Scan(&lastID, &backfilled))
	require.Equal(t, lastCommittedID, lastID)
	require.False(t, backfilled)
	var projected int
	require.NoError(t, admin.QueryRowContext(ctx, "SELECT count(*) FROM operation_logs WHERE invocation_id IS NOT NULL").Scan(&projected))
	require.Equal(t, operationLogProjectionBatchSize-1, projected)

	var visibleLogs, visibleProgress, forcedTables int
	require.NoError(t, runtime.QueryRowContext(ctx, `
		SELECT (SELECT count(*) FROM operation_logs), (SELECT count(*) FROM operation_log_projection_progress),
			(SELECT count(*) FROM pg_class WHERE oid IN ('operation_logs'::regclass,'operation_log_projection_progress'::regclass)
				AND relrowsecurity AND relforcerowsecurity)
	`).Scan(&visibleLogs, &visibleProgress, &forcedTables))
	require.Zero(t, visibleLogs)
	require.Zero(t, visibleProgress)
	require.Equal(t, 2, forcedTables)
	_, err = runtime.ExecContext(ctx, "INSERT INTO operation_log_projection_progress (singleton) VALUES (true)")
	require.ErrorContains(t, err, "row-level security")

	require.True(t, indexIsValid(t, ctx, admin, "operation_logs_team_invocation_timestamp_idx"))
	require.True(t, indexIsValid(t, ctx, admin, "operation_logs_reference_timestamp_idx"))
	_, err = admin.ExecContext(ctx, "DROP TRIGGER interrupt_operation_log_backfill ON operation_logs")
	require.NoError(t, err)
	const replacement = "operation_logs_team_invocation_id_timestamp_idx"
	createCanceledRelationshipTelemetryIndex(t, ctx, admin, replacement, "operation_logs", "team_id, invocation_id, timestamp DESC, id DESC")
	require.False(t, indexIsValid(t, ctx, admin, replacement))
	_, err = provider.UpTo(ctx, operationLogProjectionVersion)
	require.NoError(t, err)
	require.True(t, indexIsValid(t, ctx, admin, replacement))
	require.True(t, indexIsValid(t, ctx, admin, "operation_logs_reference_columns_timestamp_idx"))

	var parity, retired bool
	var resultingTuple string
	require.NoError(t, admin.QueryRowContext(ctx, `
		SELECT NOT EXISTS (SELECT FROM operation_logs
			WHERE (invocation_id,reference_type,reference_id) IS DISTINCT FROM
				(NULLIF(attrs->>'invocation_id',''),NULLIF(attrs->>'reference_type',''),NULLIF(attrs->>'reference_id',''))),
			to_regclass('operation_logs_team_invocation_timestamp_idx') IS NULL
				AND to_regclass('operation_logs_reference_timestamp_idx') IS NULL,
			(SELECT ctid::text FROM operation_logs WHERE id=$1)
	`, blankID).Scan(&parity, &retired, &resultingTuple))
	require.True(t, parity)
	require.True(t, retired)
	require.Equal(t, unchangedTuple, resultingTuple, "matching retained row should never be rewritten")

	var synchronized bool
	require.NoError(t, execPostgresTxMode(ctx, runtime, "system", func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			UPDATE operation_logs SET attrs='{"invocation_id":"after","reference_id":"","keep":true}'
			WHERE id=$1 RETURNING invocation_id='after' AND reference_type IS NULL AND reference_id IS NULL
				AND attrs->>'keep'='true'
		`, interruptedID).Scan(&synchronized)
	}))
	require.True(t, synchronized)
}

func TestOperationLogCorrelationIndexRecoversAndRetainsHistory(t *testing.T) {
	ctx := context.Background()
	admin, runtime := openOperationLogProjectionMigrationDBs(t, ctx)
	require.NoError(t, runtimeMigrationUpTo(ctx, admin, 20261129020003))
	_, err := admin.ExecContext(ctx, `INSERT INTO operation_logs
		(severity,severity_rank,message,correlation_id)
		VALUES ('INFO',20,'retained short','short')`)
	require.NoError(t, err)
	createCanceledRelationshipTelemetryIndex(t, ctx, admin, "operation_logs_correlation_timestamp_idx", "operation_logs", "correlation_id, timestamp DESC, id DESC")
	require.NoError(t, runtimeMigrationUpTo(ctx, admin, operationLogCorrelationIndexVersion))
	require.True(t, indexIsValid(t, ctx, admin, "operation_logs_correlation_timestamp_idx"))
	_, err = admin.ExecContext(ctx, `INSERT INTO operation_logs (severity,severity_rank,message,correlation_id)
		SELECT 'INFO',20,'retained oversized',string_agg(md5(number::text),'')
		FROM generate_series(1,200) AS number`)
	require.NoError(t, err)
	var preserved int
	require.NoError(t, admin.QueryRowContext(ctx, "SELECT count(*) FROM operation_logs WHERE message IN ('retained short','retained oversized')").Scan(&preserved))
	require.Equal(t, 2, preserved)
	var visible int
	require.NoError(t, runtime.QueryRowContext(ctx, "SELECT count(*) FROM operation_logs").Scan(&visible))
	require.Zero(t, visible)
}

func openOperationLogProjectionMigrationDBs(t *testing.T, ctx context.Context) (*sql.DB, *sql.DB) {
	t.Helper()
	dsn, cleanup := skipIfNoPostgres(t, ctx)
	t.Cleanup(cleanup)
	if os.Getenv("DATABASE_URL") != "" {
		isolatedDSN, cleanup := createMigrationTestDatabase(t, ctx, dsn)
		dsn = isolatedDSN
		t.Cleanup(cleanup)
	}
	adminDB, err := Open(ctx, &testConfig{dsn: dsn})
	require.NoError(t, err)
	admin, err := adminDB.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	require.NoError(t, runtimeMigrationUpTo(ctx, admin, topicMaintenanceIndexesVersion))

	role := "dense_mem_log_projection_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	password := uuid.NewString()
	quotedRole := pq.QuoteIdentifier(role)
	_, err = admin.ExecContext(ctx, "CREATE ROLE "+quotedRole+" LOGIN NOSUPERUSER NOBYPASSRLS PASSWORD "+pq.QuoteLiteral(password))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.ExecContext(context.Background(), "REASSIGN OWNED BY "+quotedRole+" TO CURRENT_USER; DROP OWNED BY "+quotedRole+"; DROP ROLE "+quotedRole)
		require.NoError(t, err)
	})
	for _, statement := range []string{
		"GRANT USAGE, CREATE ON SCHEMA public TO " + quotedRole,
		"ALTER TABLE operation_logs OWNER TO " + quotedRole,
		"ALTER TABLE goose_db_version OWNER TO " + quotedRole,
	} {
		_, err := admin.ExecContext(ctx, statement)
		require.NoError(t, err)
	}
	config, err := pgconn.ParseConfig(dsn)
	require.NoError(t, err)
	config.User, config.Password = role, password
	runtimeDB, err := Open(ctx, &testConfig{dsn: migrationConnInfo(config)})
	require.NoError(t, err)
	runtime, err := runtimeDB.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, runtime.Close()) })
	var bypassesRLS bool
	require.NoError(t, runtime.QueryRowContext(ctx, "SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname=current_user").Scan(&bypassesRLS))
	require.False(t, bypassesRLS)
	return admin, runtime
}
