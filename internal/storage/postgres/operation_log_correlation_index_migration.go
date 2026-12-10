package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"time"
)

const operationLogCorrelationIndexVersion int64 = 20261201010000
const operationLogCorrelationIndexFile = "20261201010000_operation_log_correlation_index.sql"

func operationLogCorrelationIndexUp(ctx context.Context, db *sql.DB) (resultErr error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, conn.Close()) }()
	var previous string
	if err := conn.QueryRowContext(ctx, "SHOW lock_timeout").Scan(&previous); err != nil {
		return err
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, cleanupErr := conn.ExecContext(cleanupCtx, "SELECT set_config('lock_timeout', $1, false)", previous); cleanupErr != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			resultErr = errors.Join(resultErr, cleanupErr)
		}
	}()
	if _, err := conn.ExecContext(ctx, "SET lock_timeout = '30s'"); err != nil {
		return err
	}
	return ensureOperationLogProjectionIndex(ctx, conn, "operation_logs_correlation_timestamp_idx",
		`(correlation_id, "timestamp" DESC, id DESC) WHERE ((octet_length(correlation_id) >= 1) AND (octet_length(correlation_id) <= 128))`)
}

func operationLogCorrelationIndexDown(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS public.operation_logs_correlation_timestamp_idx")
	return err
}
