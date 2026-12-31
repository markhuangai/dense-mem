package postgres

import (
	"context"
	"database/sql"
	"time"
)

// Fresh V3 installations create the default partition and daily partitions
// for today through day seven in the same transaction as the baseline schema.
const operationLogTable = "public.operation_logs"

func ensureOperationLogPartition(ctx context.Context, tx *sql.Tx, day *time.Time) error {
	name := "operation_logs_pdefault"
	if day != nil {
		name = "operation_logs_p" + day.Format("20060102")
	}
	var attached bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM pg_inherits WHERE inhparent=$1::regclass AND inhrelid=to_regclass($2))", operationLogTable, "public."+name).Scan(&attached)
	if err != nil || attached {
		return err
	}
	_, err = tx.ExecContext(ctx, "SELECT public.dense_mem_create_operation_log_partition($1::regclass, $2::date)", operationLogTable, day)
	return err
}

func ensureOperationLogPartitionHorizon(ctx context.Context, tx *sql.Tx, today time.Time) error {
	if err := ensureOperationLogPartition(ctx, tx, nil); err != nil {
		return err
	}
	for i := 0; i <= 7; i++ {
		day := today.AddDate(0, 0, i)
		if err := ensureOperationLogPartition(ctx, tx, &day); err != nil {
			return err
		}
	}
	return nil
}
