//go:build integration

package postgres

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOperationLogPartitionMaintenanceLeastPrivilegeAndSafety(t *testing.T) {
	ctx := t.Context()
	db, dsn, cleanup := openMigrationTarget(t, ctx)
	t.Cleanup(cleanup)
	require.NoError(t, RunV2SQLFixture(ctx, db, dsn, "seed"))
	_, err := db.ExecContext(ctx, `CREATE ROLE operation_log_partition_reader NOSUPERUSER NOBYPASSRLS;
	    GRANT USAGE ON SCHEMA public TO operation_log_partition_reader;
	    GRANT SELECT,INSERT ON operation_logs TO operation_log_partition_reader WITH GRANT OPTION;
	    INSERT INTO operation_logs(timestamp,severity,severity_rank,message) VALUES (now(),'INFO',20,'protected');`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := db.Exec("DROP OWNED BY operation_log_partition_reader; DROP ROLE operation_log_partition_reader")
		require.NoError(t, err)
	})
	require.NoError(t, RunV2SQLFixture(ctx, db, dsn, "checkpoint"))
	// The released partition swap kept both grant options. V3 admits only
	// a plain INSERT grant for this restricted log writer.
	var grantable bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT
		has_table_privilege('operation_log_partition_reader','operation_logs','SELECT WITH GRANT OPTION') AND
		has_table_privilege('operation_log_partition_reader','operation_logs','INSERT WITH GRANT OPTION')`).Scan(&grantable))
	require.True(t, grantable)
	history := gooseHistory(t, db)
	m := NewMigratorWithDB(db)
	err = m.RunUp(ctx)
	require.ErrorIs(t, err, ErrInvalidMigrationState)
	require.ErrorContains(t, err, "v3 operation_logs: catalog differs from checkpoint")
	require.Equal(t, history, gooseHistory(t, db))
	_, err = db.ExecContext(ctx, `REVOKE SELECT ON operation_logs FROM operation_log_partition_reader;
		REVOKE GRANT OPTION FOR INSERT ON operation_logs FROM operation_log_partition_reader`)
	require.NoError(t, err)
	require.NoError(t, m.RunUp(ctx))
	var partition string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT tableoid::regclass::text FROM public.operation_logs WHERE message='protected'").Scan(&partition))
	_, err = db.ExecContext(ctx, "GRANT SELECT ON public.operation_logs,"+partition+" TO operation_log_partition_reader")
	require.NoError(t, err)
	require.NoError(t, execPostgresTxMode(ctx, db, "request", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "SET LOCAL ROLE operation_log_partition_reader"); err != nil {
			return err
		}
		var allowed bool
		require.NoError(t, tx.QueryRowContext(ctx, "SELECT has_table_privilege(current_user,'operation_logs','INSERT') AND NOT has_table_privilege(current_user,'operation_logs','INSERT WITH GRANT OPTION')").Scan(&allowed))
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
