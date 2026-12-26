//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

func operationLogMigrationDB(t *testing.T) *sql.DB {
	t.Helper()
	db, cleanup := openMigrationSQLDB(t, context.Background())
	t.Cleanup(cleanup)
	return db
}

func TestOperationLogPartitionMigrationFreshInstall(t *testing.T) {
	db := operationLogMigrationDB(t)
	ctx := t.Context()
	require.NoError(t, NewLegacyMigratorWithDB(db).RunUpTo(ctx, OperationLogPartitionVersion))
	var layout string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT pg_get_partkeydef('public.operation_logs'::regclass)").Scan(&layout))
	require.Equal(t, `RANGE ("timestamp")`, layout)
	var count int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM pg_inherits JOIN pg_class ON oid=inhrelid
		WHERE inhparent='public.operation_logs'::regclass AND relrowsecurity AND relforcerowsecurity`).Scan(&count))
	require.Equal(t, 9, count, "future days and default partition all enforce RLS")
	for _, name := range operationLogIndexNames {
		require.True(t, indexIsValid(t, ctx, db, name), name)
	}
	require.NoError(t, operationLogPartitionUp(ctx, db))
	require.ErrorContains(t, NewLegacyMigratorWithDB(db).RunDown(ctx), "requires forward recovery")
}

func TestOperationLogPartitionMigrationPopulatedRetentionBudgetResumeAndDiskReclaim(t *testing.T) {
	db := operationLogMigrationDB(t)
	ctx := t.Context()
	migrator := NewLegacyMigratorWithDB(db)
	require.NoError(t, migrator.RunUpTo(ctx, OperationLogPartitionVersion-1))
	_, err := db.ExecContext(ctx, `
		INSERT INTO operation_logs(timestamp, severity, severity_rank, message)
		SELECT statement_timestamp(), 'INFO',20, 'retained-'||n::text FROM generate_series(1,240) n;
		INSERT INTO operation_logs(timestamp,severity,severity_rank,message) VALUES (now()-interval '45 days','INFO',20,'expired');
		INSERT INTO operation_logs(timestamp,severity,severity_rank,message,attrs)
		SELECT statement_timestamp()-interval '2 hours', 'INFO',20,'newer large row',jsonb_build_object('fixture_payload',string_agg(md5(n::text),''))
		FROM generate_series(1,385000) n;
		INSERT INTO operation_logs(timestamp,severity,severity_rank,message,attrs)
		SELECT statement_timestamp()-interval '2 days', 'INFO',20,'older large row',jsonb_build_object('fixture_payload',string_agg(md5((n+1000000)::text),''))
		FROM generate_series(1,365000) n;
		INSERT INTO app_config(key,value) VALUES ('OPERATION_LOG_MAX_MIB','bad');`)
	require.NoError(t, err)
	require.ErrorContains(t, migrator.RunUp(ctx), "invalid operation log migration setting")
	_, err = db.ExecContext(ctx, "UPDATE app_config SET value='16' WHERE key='OPERATION_LOG_MAX_MIB'")
	require.NoError(t, err)
	var sourceOID int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 'public.operation_logs'::regclass::oid").Scan(&sourceOID))
	interrupted, cancel := context.WithCancel(ctx)
	defer cancel()
	interrupted = WithOperationLogPartitionMigrationObserver(interrupted, func(summary OperationLogPartitionMigrationSummary) {
		if summary.Phase == "progress" && summary.CopiedRows > 0 {
			cancel()
		}
	})
	require.Error(t, migrator.RunUp(interrupted))
	_, err = db.ExecContext(ctx, "INSERT INTO operation_logs(severity,severity_rank,message) VALUES ('INFO',20,'late writer')")
	require.ErrorContains(t, err, "fenced for offline migration")
	_, err = db.ExecContext(ctx, "TRUNCATE operation_logs")
	require.ErrorContains(t, err, "fenced for offline migration")
	var staged int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM public.operation_logs_partitioned_new").Scan(&staged))
	require.Positive(t, staged, "interrupted migration committed a retained prefix")
	_, err = db.ExecContext(ctx, "UPDATE public.operation_logs_partitioned_new SET message=overlay(message placing 'X' from 1 for 1) WHERE id=(SELECT id FROM public.operation_logs_partitioned_new LIMIT 1)")
	require.NoError(t, err)
	require.ErrorContains(t, migrator.RunUp(ctx), errOperationLogMismatch.Error())
	var stillFenced int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 'public.operation_logs'::regclass::oid").Scan(&stillFenced))
	require.Equal(t, sourceOID, stillFenced)
	_, err = db.ExecContext(ctx, "UPDATE public.operation_logs_partitioned_new dst SET message=src.message FROM public.operation_logs src WHERE dst.id=src.id")
	require.NoError(t, err)
	var completed OperationLogPartitionMigrationSummary
	observed := WithOperationLogPartitionMigrationObserver(ctx, func(summary OperationLogPartitionMigrationSummary) {
		if summary.Phase == "completed" {
			completed = summary
		}
	})
	require.NoError(t, migrator.RunUp(observed))
	require.True(t, completed.RetentionOmitted)
	require.True(t, completed.BudgetOmitted)
	require.Positive(t, completed.ReclaimedBytes)
	require.Less(t, completed.RetainedBytes, completed.LegacyBytes)
	var removed bool
	require.NoError(t, db.QueryRowContext(ctx, "SELECT NOT EXISTS (SELECT FROM pg_class WHERE oid=$1)", sourceOID).Scan(&removed))
	require.True(t, removed)
	var retained, expired, oversized int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE message='expired'),
	    count(*) FILTER (WHERE octet_length(attrs->>'fixture_payload')>8388608) FROM public.operation_logs`).Scan(&retained, &expired, &oversized))
	require.Equal(t, completed.CopiedRows, retained)
	require.Zero(t, expired)
	require.EqualValues(t, 1, oversized)
}

func TestOperationLogPartitionMigrationRecentDayCanCrossBudget(t *testing.T) {
	db := operationLogMigrationDB(t)
	ctx := t.Context()
	migrator := NewLegacyMigratorWithDB(db)
	require.NoError(t, migrator.RunUpTo(ctx, OperationLogPartitionVersion-1))
	_, err := db.ExecContext(ctx, `INSERT INTO app_config(key,value) VALUES ('OPERATION_LOG_MAX_MIB','16');
	    INSERT INTO operation_logs(timestamp,severity,severity_rank,message,attrs)
	    SELECT now(),'INFO',20,'budget fixture',jsonb_build_object('fixture_payload',string_agg(md5(n::text),''))
	    FROM generate_series(1,750000)n`)
	require.NoError(t, err)
	var completed OperationLogPartitionMigrationSummary
	ctx = WithOperationLogPartitionMigrationObserver(ctx, func(summary OperationLogPartitionMigrationSummary) {
		if summary.Phase == "completed" {
			completed = summary
		}
	})
	require.NoError(t, migrator.RunUp(ctx))
	require.EqualValues(t, 1, completed.CopiedRows)
	require.Greater(t, completed.RetainedBytes, completed.MaxBytes)
	require.False(t, completed.BudgetOmitted, "a threshold crossing alone omits no rows")
	retainedBytes := completed.RetainedBytes
	require.NoError(t, operationLogPartitionUp(ctx, db))
	require.Equal(t, "already_partitioned", completed.State)
	require.Equal(t, retainedBytes, completed.RetainedBytes)
	require.Greater(t, completed.RetainedBytes, completed.MaxBytes)
}

func TestOperationLogPartitionMaintenanceLeastPrivilegeAndSafety(t *testing.T) {
	db := operationLogMigrationDB(t)
	ctx := t.Context()
	migrator := NewLegacyMigratorWithDB(db)
	require.NoError(t, migrator.RunUpTo(ctx, OperationLogPartitionVersion-1))
	_, err := db.ExecContext(ctx, `CREATE ROLE operation_log_partition_reader NOSUPERUSER NOBYPASSRLS;
	    GRANT USAGE ON SCHEMA public TO operation_log_partition_reader;
	    GRANT SELECT,INSERT ON operation_logs TO operation_log_partition_reader WITH GRANT OPTION;
	    INSERT INTO operation_logs(timestamp,severity,severity_rank,message) VALUES (now(),'INFO',20,'protected');`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := db.Exec("DROP OWNED BY operation_log_partition_reader; DROP ROLE operation_log_partition_reader")
		require.NoError(t, err)
	})
	require.NoError(t, migrator.RunUp(ctx))
	var partition string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT tableoid::regclass::text FROM public.operation_logs WHERE message='protected'").Scan(&partition))
	_, err = db.ExecContext(ctx, "GRANT SELECT ON "+partition+" TO operation_log_partition_reader")
	require.NoError(t, err)
	require.NoError(t, execPostgresTxMode(ctx, db, "request", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET LOCAL ROLE operation_log_partition_reader"); err != nil {
			return err
		}
		var allowed bool
		require.NoError(t, tx.QueryRowContext(ctx, "SELECT has_table_privilege(current_user,'operation_logs','INSERT WITH GRANT OPTION')").Scan(&allowed))
		require.True(t, allowed)
		for _, table := range []string{"public.operation_logs", partition} {
			var rows int
			require.NoError(t, tx.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&rows))
			require.Zero(t, rows, table)
		}
		return nil
	}))
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET LOCAL ROLE operation_log_partition_reader"); err != nil {
			return err
		}
		var measure, maintain bool
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT
			has_function_privilege(current_user,'public.dense_mem_measure_operation_log_storage()','EXECUTE'),
			has_function_privilege(current_user,'public.dense_mem_maintain_operation_log_partitions(integer,bigint,integer,integer)','EXECUTE')`).Scan(&measure, &maintain))
		require.False(t, measure)
		require.False(t, maintain)
		return nil
	}))
	_, err = db.ExecContext(ctx, `GRANT EXECUTE ON FUNCTION public.dense_mem_maintain_operation_log_partitions(integer,bigint,integer,integer),
		public.dense_mem_measure_operation_log_storage() TO operation_log_partition_reader`)
	require.NoError(t, err)
	require.ErrorContains(t, execPostgresTxMode(ctx, db, "request", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET LOCAL ROLE operation_log_partition_reader"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "SELECT * FROM dense_mem_maintain_operation_log_partitions(30,1073741824)")
		return err
	}), "requires system transaction mode")
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET LOCAL ROLE operation_log_partition_reader"); err != nil {
			return err
		}
		var acquired bool
		err := tx.QueryRowContext(ctx, "SELECT lock_acquired FROM dense_mem_maintain_operation_log_partitions(30,1073741824)").Scan(&acquired)
		require.True(t, acquired)
		return err
	}))
}
