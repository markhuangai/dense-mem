package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"

	"github.com/pressly/goose/v3"
)

const (
	operationLogProjectionVersion   int64 = 20261128010001
	operationLogProjectionFile            = "20261128010001_operation_log_filter_projections.sql"
	operationLogProjectionGoName          = "v2_8/20261128010001_operation_log_filter_projections.go"
	operationLogProjectionBatchSize       = 1000
)

func init() {
	goose.AddNamedMigrationNoTxContext(operationLogProjectionGoName, operationLogProjectionUp, operationLogProjectionDown)
}

func operationLogProjectionDown(context.Context, *sql.DB) error {
	return errors.New("operation log filter projection migration requires forward recovery")
}

func operationLogProjectionUp(ctx context.Context, db *sql.DB) (resultErr error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, conn.Close()) }()

	if err := withOperationLogProjectionTx(ctx, conn, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, operationLogProjectionPrepareSQL)
		return err
	}); err != nil {
		return fmt.Errorf("prepare operation log filter projections: %w", err)
	}
	for {
		complete, err := backfillOperationLogProjectionBatch(ctx, conn)
		if err != nil {
			return fmt.Errorf("backfill operation log filter projections: %w", err)
		}
		if complete {
			break
		}
	}

	var previousLockTimeout string
	if err := conn.QueryRowContext(ctx, "SHOW lock_timeout").Scan(&previousLockTimeout); err != nil {
		return err
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, cleanupErr := conn.ExecContext(cleanupCtx, `SELECT set_config('lock_timeout', $1, false)`, previousLockTimeout)
		if cleanupErr != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		resultErr = errors.Join(resultErr, cleanupErr)
	}()
	if _, err := conn.ExecContext(ctx, "SET lock_timeout='30s'"); err != nil {
		return err
	}
	for _, index := range []struct{ name, definition string }{
		{
			"operation_logs_team_invocation_id_timestamp_idx",
			`(team_id, invocation_id, "timestamp" DESC, id DESC) WHERE (invocation_id IS NOT NULL)`,
		},
		{
			"operation_logs_reference_columns_timestamp_idx",
			`(reference_type, reference_id, "timestamp" DESC, id DESC) WHERE ((reference_type IS NOT NULL) AND (reference_id IS NOT NULL))`,
		},
	} {
		if err := ensureOperationLogProjectionIndex(ctx, conn, index.name, index.definition); err != nil {
			return fmt.Errorf("operation log filter projection index %s: %w", index.name, err)
		}
	}
	for _, name := range []string{"operation_logs_team_invocation_timestamp_idx", "operation_logs_reference_timestamp_idx"} {
		if _, err := conn.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS public."+name); err != nil {
			return fmt.Errorf("retire operation log expression index %s: %w", name, err)
		}
	}
	return nil
}

func withOperationLogProjectionTx(ctx context.Context, conn *sql.Conn, run func(*sql.Tx) error) (resultErr error) {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	if _, err := tx.ExecContext(ctx, "SET LOCAL lock_timeout='5s'; SET LOCAL app.tx_mode='system'"); err != nil {
		return err
	}
	if err := run(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func backfillOperationLogProjectionBatch(ctx context.Context, conn *sql.Conn) (complete bool, err error) {
	err = withOperationLogProjectionTx(ctx, conn, func(tx *sql.Tx) error {
		var lastID sql.NullString
		if err := tx.QueryRowContext(ctx, `
			SELECT last_id::text, backfilled FROM public.operation_log_projection_progress
			WHERE singleton FOR UPDATE
		`).Scan(&lastID, &complete); err != nil || complete {
			return err
		}

		page := "SELECT id FROM public.operation_logs"
		args := []any{operationLogProjectionBatchSize}
		if lastID.Valid {
			page += " WHERE id > $2::uuid"
			args = append(args, lastID.String)
		}
		var nextID string
		err := tx.QueryRowContext(ctx, `
			WITH batch AS MATERIALIZED (`+page+` ORDER BY id LIMIT $1),
			backfilled AS (
				UPDATE public.operation_logs AS log SET attrs = log.attrs
				WHERE log.id = ANY(ARRAY(SELECT id FROM batch)) AND `+operationLogProjectionMismatchSQL+`
			)
			SELECT id::text FROM batch ORDER BY id DESC LIMIT 1
		`, args...).Scan(&nextID)
		if errors.Is(err, sql.ErrNoRows) {
			var mismatch bool
			if err := tx.QueryRowContext(ctx, `
				SELECT EXISTS (SELECT FROM public.operation_logs AS log WHERE `+operationLogProjectionMismatchSQL+`)
			`).Scan(&mismatch); err != nil {
				return err
			}
			if mismatch {
				return errors.New("operation log filter projections differ from attrs after backfill")
			}
			_, err := tx.ExecContext(ctx, "UPDATE public.operation_log_projection_progress SET last_id=NULL, backfilled=true WHERE singleton")
			complete = err == nil
			return err
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE public.operation_log_projection_progress SET last_id=$1::uuid WHERE singleton", nextID)
		return err
	})
	return complete, err
}

func ensureOperationLogProjectionIndex(ctx context.Context, conn *sql.Conn, name, definition string) error {
	const lookup = `
		SELECT state.indisvalid AND state.indisready, state.indrelid = 'public.operation_logs'::regclass,
			pg_get_indexdef(state.indexrelid)
		FROM pg_index AS state WHERE state.indexrelid = to_regclass('public.' || $1)
	`
	expected := "CREATE INDEX " + name + " ON public.operation_logs USING btree " + definition
	var valid, onOperationLogs bool
	var actual string
	err := conn.QueryRowContext(ctx, lookup, name).Scan(&valid, &onOperationLogs, &actual)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return err
	case !onOperationLogs:
		return errors.New("index name already belongs to another table")
	case !valid:
		if _, err := conn.ExecContext(ctx, "DROP INDEX CONCURRENTLY public."+name); err != nil {
			return err
		}
	}
	if !valid {
		if _, err := conn.ExecContext(ctx, "CREATE INDEX CONCURRENTLY "+name+" ON public.operation_logs USING btree "+definition); err != nil {
			return err
		}
		if err := conn.QueryRowContext(ctx, lookup, name).Scan(&valid, &onOperationLogs, &actual); err != nil {
			return err
		}
	}
	if !valid || !onOperationLogs || actual != expected {
		return fmt.Errorf("unexpected or invalid index definition: %s", actual)
	}
	return nil
}

const operationLogProjectionPrepareSQL = `
ALTER TABLE public.operation_logs
	ADD COLUMN IF NOT EXISTS invocation_id TEXT,
	ADD COLUMN IF NOT EXISTS reference_type TEXT,
	ADD COLUMN IF NOT EXISTS reference_id TEXT;

CREATE OR REPLACE FUNCTION public.dense_mem_project_operation_log_attrs()
RETURNS trigger LANGUAGE plpgsql AS $project$
BEGIN
	NEW.invocation_id := NULLIF(NEW.attrs ->> 'invocation_id', '');
	NEW.reference_type := NULLIF(NEW.attrs ->> 'reference_type', '');
	NEW.reference_id := NULLIF(NEW.attrs ->> 'reference_id', '');
	RETURN NEW;
END;
$project$;

CREATE OR REPLACE TRIGGER operation_log_project_attrs
BEFORE INSERT OR UPDATE OF attrs ON public.operation_logs
FOR EACH ROW EXECUTE FUNCTION public.dense_mem_project_operation_log_attrs();

CREATE TABLE IF NOT EXISTS public.operation_log_projection_progress (
	singleton BOOLEAN PRIMARY KEY CHECK (singleton),
	last_id UUID,
	backfilled BOOLEAN NOT NULL DEFAULT false
);
ALTER TABLE public.operation_log_projection_progress ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.operation_log_projection_progress FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS operation_log_projection_system_access ON public.operation_log_projection_progress;
CREATE POLICY operation_log_projection_system_access ON public.operation_log_projection_progress
	USING (current_setting('app.tx_mode', true) = 'system')
	WITH CHECK (current_setting('app.tx_mode', true) = 'system');
INSERT INTO public.operation_log_projection_progress (singleton) VALUES (true)
	ON CONFLICT (singleton) DO NOTHING;
`

const operationLogProjectionMismatchSQL = `
	(log.invocation_id, log.reference_type, log.reference_id) IS DISTINCT FROM
	(NULLIF(log.attrs ->> 'invocation_id', ''), NULLIF(log.attrs ->> 'reference_type', ''), NULLIF(log.attrs ->> 'reference_id', ''))
`
