package postgres

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/markhuangai/dense-mem/internal/domain"
)

const (
	OperationLogPartitionVersion int64 = 20261210001920
	operationLogPartitionFile          = "20261210001920_operation_logs_daily_partitioning.sql"
	operationLogStagingTable           = "public.operation_logs_partitioned_new"
	operationLogLegacyTable            = "public.operation_logs"
	operationLogPartitionState         = "public.operation_log_partition_migration_state"
	operationLogPartitionFence         = "operation_logs_partition_fence"
)

//go:embed operation_log_partitions.sql
var operationLogPartitionsSQL string

var (
	errOperationLogSetting  = errors.New("invalid operation log migration setting")
	errOperationLogMismatch = errors.New("retained operation logs differ from fenced source")
)

var operationLogIndexNames = []string{
	"idx_operation_logs_timestamp",
	"idx_operation_logs_severity_timestamp",
	"idx_operation_logs_severity_value_timestamp",
	"idx_operation_logs_team_timestamp",
	"operation_logs_event_timestamp_idx",
	"operation_logs_team_invocation_id_timestamp_idx",
	"operation_logs_reference_columns_timestamp_idx",
	"operation_logs_correlation_timestamp_idx",
}

type OperationLogPartitionMigrationSummary struct {
	Phase, State                                                     string
	Cutoff                                                           time.Time
	MaxBytes, LegacyBytes, RetainedBytes, ReclaimedBytes, CopiedRows int64
	PartitionsCreated                                                int
	RetentionOmitted, BudgetOmitted                                  bool
	Elapsed                                                          time.Duration
	Err                                                              error
}

type operationLogPartitionObserverKey struct{}

func WithOperationLogPartitionMigrationObserver(ctx context.Context, observe func(OperationLogPartitionMigrationSummary)) context.Context {
	return context.WithValue(ctx, operationLogPartitionObserverKey{}, observe)
}

type operationLogCutoverState struct {
	sourceOID             int64
	today, cutoff         time.Time
	lastTime, oldestTime  sql.NullTime
	lastID, oldestID      sql.NullString
	dayRows, copied       int64
	maxBytes, legacyBytes int64
	done, budgetOmitted   bool
	fragmentOffset        int
	fragmentFingerprint   string
}

func operationLogPartitionDown(context.Context, *sql.DB) error {
	return errors.New("operation log partition migration requires forward recovery")
}

func operationLogPartitionUp(ctx context.Context, db *sql.DB) (resultErr error) {
	started := time.Now()
	summary := OperationLogPartitionMigrationSummary{}
	report := func(phase string, err error) {
		if observe, ok := ctx.Value(operationLogPartitionObserverKey{}).(func(OperationLogPartitionMigrationSummary)); ok && observe != nil {
			summary.Phase, summary.Elapsed, summary.Err = phase, time.Since(started), err
			observe(summary)
		}
	}
	defer func() {
		if resultErr != nil {
			report("failed", resultErr)
		}
	}()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, conn.Close()) }()
	var state operationLogCutoverState
	if err := operationLogPartitionTx(ctx, conn, "system", func(ctx context.Context, tx *sql.Tx) error {
		var kind string
		if err := tx.QueryRowContext(ctx, "SELECT oid, relkind FROM pg_class WHERE oid='public.operation_logs'::regclass").Scan(&state.sourceOID, &kind); err != nil {
			return err
		}
		partitionSQL, _, _ := strings.Cut(operationLogPartitionsSQL, "CREATE OR REPLACE FUNCTION public.dense_mem_measure_operation_log_storage()")
		if _, err := tx.ExecContext(ctx, partitionSQL); err != nil {
			return err
		}
		cfg, err := seedOperationLogSettings(ctx, tx)
		if err != nil {
			return err
		}
		state.maxBytes = cfg.MaxBytes()
		now := time.Now().UTC()
		state.today, state.cutoff = now.Truncate(24*time.Hour), now.AddDate(0, 0, -cfg.RetentionDays)
		summary.MaxBytes, summary.Cutoff = state.maxBytes, state.cutoff
		if kind == "p" {
			summary.State = "already_partitioned"
			report("started", nil)
			return recoverOperationLogPartitions(ctx, tx, state.today, &summary)
		}
		if kind != "r" {
			return fmt.Errorf("unexpected operation_logs relation kind %q", kind)
		}
		if _, err := tx.ExecContext(ctx, "LOCK TABLE public.operation_logs IN SHARE ROW EXCLUSIVE MODE NOWAIT"); err != nil {
			return fmt.Errorf("quiesce operation log writers: %w", err)
		}
		if err := tx.QueryRowContext(ctx, "SELECT pg_total_relation_size('public.operation_logs')").
			Scan(&state.legacyBytes); err != nil {
			return err
		}
		if err := prepareOperationLogPartitionCopy(ctx, tx, &state, &summary); err != nil {
			return err
		}
		summary.MaxBytes, summary.Cutoff, summary.LegacyBytes = state.maxBytes, state.cutoff, state.legacyBytes
		summary.BudgetOmitted = state.budgetOmitted
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM public.operation_logs WHERE timestamp < $1)", state.cutoff).Scan(&summary.RetentionOmitted); err != nil {
			return err
		}
		if !state.lastTime.Valid && !state.done {
			var populated bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM public.operation_logs)").Scan(&populated); err != nil {
				return err
			}
			if !populated {
				summary.State = "fresh"
				report("started", nil)
				state.done = true
				if err := saveOperationLogCutoverState(ctx, tx, state); err != nil {
					return err
				}
				return swapOperationLogPartitions(ctx, tx, state, &summary)
			}
		}
		summary.State = "populated"
		report("started", nil)
		return nil
	}); err != nil {
		return fmt.Errorf("prepare operation log partition migration: %w", err)
	}
	if summary.State != "populated" {
		report("completed", nil)
		return nil
	}

	if state.copied > 0 && !state.done {
		if err := verifyOperationLogCopy(ctx, conn, state); err != nil {
			return err
		}
	}
	var lastReport time.Time
	for !state.done {
		err := operationLogPartitionTx(ctx, conn, "system", func(ctx context.Context, tx *sql.Tx) error {
			return copyOperationLogPartitionBatch(ctx, tx, &state, &summary)
		})
		if err != nil {
			return fmt.Errorf("copy retained operation logs: %w", err)
		}
		summary.CopiedRows = state.copied
		if time.Since(lastReport) >= 10*time.Second || state.done {
			report("progress", nil)
			lastReport = time.Now()
		}
	}
	if err := verifyOperationLogCopy(ctx, conn, state); err != nil {
		return err
	}
	if err := operationLogPartitionTx(ctx, conn, "migration", func(ctx context.Context, tx *sql.Tx) error {
		return swapOperationLogPartitions(ctx, tx, state, &summary)
	}); err != nil {
		return fmt.Errorf("swap operation log partitions: %w", err)
	}
	report("completed", nil)
	return nil
}

func operationLogPartitionTx(parent context.Context, conn *sql.Conn, mode string, run func(context.Context, *sql.Tx) error) (resultErr error) {
	ctx, cancel := context.WithTimeout(parent, featureStorageBatchTimeout)
	defer cancel()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	if _, err := tx.ExecContext(ctx, "SET LOCAL lock_timeout = '5s'; SET LOCAL TIME ZONE 'UTC'"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "SELECT set_config('app.tx_mode', $1, true)", mode); err != nil {
		return err
	}
	if err := run(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit operation log migration transaction: %w", err)
	}
	return nil
}

func seedOperationLogSettings(ctx context.Context, tx *sql.Tx) (domain.OperationLogRuntimeConfig, error) {
	var cfg domain.OperationLogRuntimeConfig
	for _, item := range []struct {
		key      string
		fallback int
		target   *int
	}{
		{domain.AppConfigOperationLogRetentionDays, domain.DefaultOperationLogRetentionDays, &cfg.RetentionDays},
		{domain.AppConfigOperationLogMaxMiB, domain.DefaultOperationLogMaxMiB, &cfg.MaxMiB},
	} {
		if _, err := tx.ExecContext(ctx, "INSERT INTO public.app_config(key,value) VALUES ($1,$2) ON CONFLICT (key) DO NOTHING", item.key, strconv.Itoa(item.fallback)); err != nil {
			return cfg, err
		}
		var raw string
		if err := tx.QueryRowContext(ctx, "SELECT value FROM public.app_config WHERE key=$1", item.key).Scan(&raw); err != nil {
			return cfg, err
		}
		number, err := domain.ParseOperationLogSetting(item.key, raw)
		if err != nil {
			return cfg, fmt.Errorf("%w: %w", errOperationLogSetting, err)
		}
		*item.target = number
	}
	return cfg, nil
}

func ensureOperationLogPartition(ctx context.Context, tx *sql.Tx, parent string, day *time.Time) (bool, error) {
	name := "operation_logs_pdefault"
	if day != nil {
		name = "operation_logs_p" + day.Format("20060102")
	}
	var attached bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM pg_inherits WHERE inhparent=$1::regclass AND inhrelid=to_regclass($2))", parent, "public."+name).Scan(&attached)
	if err != nil || attached {
		return false, err
	}
	_, err = tx.ExecContext(ctx, "SELECT public.dense_mem_create_operation_log_partition($1::regclass, $2::date)", parent, day)
	return err == nil, err
}

func ensureOperationLogPartitionHorizon(ctx context.Context, tx *sql.Tx, parent string, today time.Time, summary *OperationLogPartitionMigrationSummary) error {
	if _, err := ensureOperationLogPartition(ctx, tx, parent, nil); err != nil {
		return err
	}
	for i := 0; i <= 7; i++ {
		day := today.AddDate(0, 0, i)
		created, err := ensureOperationLogPartition(ctx, tx, parent, &day)
		if err != nil {
			return err
		}
		if created {
			summary.PartitionsCreated++
		}
	}
	return nil
}

func installOperationLogMaintenance(ctx context.Context, tx *sql.Tx) error {
	const firstFunction = "CREATE OR REPLACE FUNCTION public.dense_mem_measure_operation_log_storage()"
	_, runtimeSQL, _ := strings.Cut(operationLogPartitionsSQL, firstFunction)
	_, err := tx.ExecContext(ctx, firstFunction+runtimeSQL)
	return err
}

func recoverOperationLogPartitions(ctx context.Context, tx *sql.Tx, today time.Time, summary *OperationLogPartitionMigrationSummary) error {
	if err := ensureOperationLogPartitionHorizon(ctx, tx, operationLogLegacyTable, today, summary); err != nil {
		return err
	}
	if err := installOperationLogMaintenance(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS public.operation_logs_partitioned_new, public.operation_log_partition_migration_state,
		public.operation_log_projection_progress; DROP TRIGGER IF EXISTS operation_logs_partition_fence ON public.operation_logs;
		DROP FUNCTION IF EXISTS public.dense_mem_fence_operation_log_copy()`); err != nil {
		return err
	}
	var err error
	summary.RetainedBytes, err = attachedOperationLogBytes(ctx, tx, operationLogLegacyTable)
	return err
}

func prepareOperationLogPartitionCopy(ctx context.Context, tx *sql.Tx, state *operationLogCutoverState, summary *OperationLogPartitionMigrationSummary) error {
	var resumed bool
	if err := tx.QueryRowContext(ctx, "SELECT to_regclass($1) IS NOT NULL", operationLogPartitionState).Scan(&resumed); err != nil {
		return err
	}
	if resumed {
		priorOID := state.sourceOID
		if err := readOperationLogCutoverState(ctx, tx, state); err != nil {
			return err
		}
		if state.sourceOID != priorOID {
			return errOperationLogMismatch
		}
		return verifyOperationLogFence(ctx, tx, state.sourceOID)
	}
	if _, err := tx.ExecContext(ctx, operationLogPrepareCopySQL); err != nil {
		return err
	}
	for _, name := range operationLogIndexNames {
		var definition string
		if err := tx.QueryRowContext(ctx, "SELECT pg_get_indexdef(indexrelid) FROM pg_index WHERE indexrelid=to_regclass($1) AND indrelid='public.operation_logs'::regclass AND indisvalid", "public."+name).Scan(&definition); err != nil {
			return fmt.Errorf("read operation log index %s: %w", name, err)
		}
		_, columns, ok := strings.Cut(definition, " USING ")
		if !ok {
			return fmt.Errorf("operation log index %s has unexpected definition", name)
		}
		if _, err := tx.ExecContext(ctx, "CREATE INDEX "+pq.QuoteIdentifier(name+"_stage")+" ON "+operationLogStagingTable+" USING "+columns); err != nil {
			return err
		}
	}
	if err := ensureOperationLogPartitionHorizon(ctx, tx, operationLogStagingTable, state.today, summary); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO public.operation_log_partition_migration_state
	    (source_oid, today, cutoff, max_bytes, legacy_bytes) VALUES ($1,$2,$3,$4,$5)`,
		state.sourceOID, state.today, state.cutoff, state.maxBytes, state.legacyBytes)
	return err
}

func readOperationLogCutoverState(ctx context.Context, tx *sql.Tx, state *operationLogCutoverState) error {
	return tx.QueryRowContext(ctx, `SELECT source_oid, today, cutoff, max_bytes, legacy_bytes,
		last_time, last_id, oldest_time, oldest_id, day_rows, copied, done, budget_omitted, fragment_offset, fragment_fingerprint
		FROM public.operation_log_partition_migration_state`).Scan(
		&state.sourceOID, &state.today, &state.cutoff, &state.maxBytes, &state.legacyBytes, &state.lastTime, &state.lastID,
		&state.oldestTime, &state.oldestID, &state.dayRows, &state.copied, &state.done, &state.budgetOmitted,
		&state.fragmentOffset, &state.fragmentFingerprint)
}

func saveOperationLogCutoverState(ctx context.Context, tx *sql.Tx, state operationLogCutoverState) error {
	_, err := tx.ExecContext(ctx, `UPDATE public.operation_log_partition_migration_state
	    SET last_time=$1,last_id=$2,oldest_time=$3,oldest_id=$4,day_rows=$5,copied=$6,done=$7,budget_omitted=$8,
	        fragment_offset=$9,fragment_fingerprint=$10`,
		state.lastTime, state.lastID, state.oldestTime, state.oldestID, state.dayRows, state.copied, state.done,
		state.budgetOmitted, state.fragmentOffset, state.fragmentFingerprint)
	return err
}

type operationLogCopyKey struct {
	stamp time.Time
	id    string
	size  int
}

func operationLogCopyIDs(keys []operationLogCopyKey) pq.StringArray {
	ids := make(pq.StringArray, len(keys))
	for i, key := range keys {
		ids[i] = key.id
	}
	return ids
}

func operationLogCopyKeys(ctx context.Context, tx *sql.Tx, table string, cutoff time.Time, afterTime sql.NullTime, afterID sql.NullString) ([]operationLogCopyKey, error) {
	query := `SELECT timestamp,id FROM ` + table + ` WHERE timestamp >= $1`
	args := []any{cutoff, featureStorageBatchRows, featureStorageBatchBytes}
	if afterTime.Valid {
		query += " AND (timestamp,id) < ($4,$5)"
		args = append(args, afterTime, afterID)
	}
	// Only serialize the contiguous page through its first over-limit row.
	rows, err := tx.QueryContext(ctx, `WITH RECURSIVE keys AS MATERIALIZED (
	    SELECT timestamp,id,row_number() OVER (ORDER BY timestamp DESC,id DESC) AS seq
	    FROM (`+query+` ORDER BY timestamp DESC,id DESC LIMIT $2) page
	), sized AS (
	    SELECT k.seq,k.timestamp,k.id,octet_length(convert_to(to_jsonb(log)::text,'UTF8')) AS size,0::bigint AS prior_bytes
	    FROM keys k JOIN `+table+` log USING(timestamp,id) WHERE k.seq=1
	    UNION ALL
	    SELECT k.seq,k.timestamp,k.id,octet_length(convert_to(to_jsonb(log)::text,'UTF8')),s.prior_bytes+s.size
	    FROM sized s JOIN keys k ON k.seq=s.seq+1
	    JOIN `+table+` log ON (log.timestamp,log.id)=(k.timestamp,k.id)
	    WHERE s.prior_bytes+s.size < $3 AND k.timestamp >= date_trunc('day',s.timestamp,'UTC')
	)
	SELECT timestamp,id,size FROM sized ORDER BY seq`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []operationLogCopyKey
	for rows.Next() {
		var key operationLogCopyKey
		if err := rows.Scan(&key.stamp, &key.id, &key.size); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

func copyOperationLogPartitionBatch(ctx context.Context, tx *sql.Tx, state *operationLogCutoverState, summary *OperationLogPartitionMigrationSummary) error {
	keys, err := operationLogCopyKeys(ctx, tx, operationLogLegacyTable, state.cutoff, state.lastTime, state.lastID)
	if err != nil {
		return fmt.Errorf("select and size retained log keys: %w", err)
	}
	if len(keys) == 0 {
		state.done = true
		return saveOperationLogCutoverState(ctx, tx, *state)
	}
	day := keys[0].stamp.UTC().Truncate(24 * time.Hour)
	if state.lastTime.Valid && !state.lastTime.Time.UTC().Truncate(24*time.Hour).Equal(day) {
		state.dayRows = 0
	}
	selected := keys[:0]
	remaining := featureStorageBatchBytes
	for _, key := range keys {
		if !key.stamp.UTC().Truncate(24 * time.Hour).Equal(day) {
			break
		}
		if key.size > remaining {
			if len(selected) > 0 {
				break
			}
			fragment, err := readOperationLogFragment(ctx, tx, operationLogLegacyTable, key, state.fragmentOffset)
			if err != nil {
				return fmt.Errorf("read oversized operation log fragment: %w", err)
			}
			state.fragmentOffset += len(fragment)
			state.fragmentFingerprint = advanceFeatureFingerprint(state.fragmentFingerprint, fragment)
			if state.fragmentOffset < key.size {
				return saveOperationLogCutoverState(ctx, tx, *state)
			}
		}
		selected = append(selected, key)
		remaining -= key.size
		if remaining <= 0 {
			break
		}
	}

	created, err := ensureOperationLogPartition(ctx, tx, operationLogStagingTable, &day)
	if err != nil {
		return fmt.Errorf("prepare destination day partition: %w", err)
	}
	if created {
		summary.PartitionsCreated++
	}
	// The legacy primary key lets PostgreSQL fetch each selected row without
	// estimating the selectivity of a timestamp range on a restored heap.
	result, err := tx.ExecContext(ctx, `INSERT INTO public.operation_logs_partitioned_new
		SELECT * FROM public.operation_logs WHERE id = ANY($1::uuid[])`, operationLogCopyIDs(selected))
	if err != nil {
		return fmt.Errorf("insert selected operation log rows: %w", err)
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if inserted != int64(len(selected)) {
		return errOperationLogMismatch
	}
	last := selected[len(selected)-1]
	state.fragmentOffset, state.fragmentFingerprint = 0, ""
	state.lastTime, state.lastID = sql.NullTime{Time: last.stamp, Valid: true}, sql.NullString{String: last.id, Valid: true}
	state.oldestTime, state.oldestID = state.lastTime, state.lastID
	state.copied += inserted
	state.dayRows += inserted
	bytes, err := attachedOperationLogBytes(ctx, tx, operationLogStagingTable)
	if err != nil {
		return fmt.Errorf("measure destination operation log storage: %w", err)
	}
	if bytes >= state.maxBytes {
		state.done = true
		if day.Before(state.today) {
			state.budgetOmitted = true
			part := "public." + pq.QuoteIdentifier("operation_logs_p"+day.Format("20060102"))
			if _, err := tx.ExecContext(ctx, "DROP TABLE "+part); err != nil {
				return err
			}
			state.copied -= state.dayRows
			state.oldestTime, state.oldestID = sql.NullTime{}, sql.NullString{}
			if state.copied > 0 {
				if err := tx.QueryRowContext(ctx, "SELECT timestamp,id FROM public.operation_logs_partitioned_new ORDER BY timestamp,id LIMIT 1").Scan(&state.oldestTime, &state.oldestID); err != nil {
					return err
				}
			}
			bytes, err = attachedOperationLogBytes(ctx, tx, operationLogStagingTable)
		} else {
			err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM public.operation_logs
				WHERE timestamp >= $1 AND (timestamp,id) < ($2,$3))`, state.cutoff, last.stamp, last.id).Scan(&state.budgetOmitted)
		}
		if err != nil {
			return err
		}
	}
	summary.RetainedBytes, summary.BudgetOmitted = bytes, state.budgetOmitted
	return saveOperationLogCutoverState(ctx, tx, *state)
}

func readOperationLogFragment(ctx context.Context, tx *sql.Tx, table string, key operationLogCopyKey, offset int) ([]byte, error) {
	var fragment []byte
	err := tx.QueryRowContext(ctx, `SELECT substring(convert_to(to_jsonb(log)::text,'UTF8') FROM $3+1 FOR $4)
	    FROM `+table+` log WHERE timestamp=$1 AND id=$2`, key.stamp, key.id, offset, featureStorageBatchBytes).Scan(&fragment)
	return fragment, err
}

func attachedOperationLogBytes(ctx context.Context, tx *sql.Tx, parent string) (int64, error) {
	var size int64
	err := tx.QueryRowContext(ctx, "SELECT coalesce(sum(pg_total_relation_size(inhrelid)),0)::bigint FROM pg_inherits WHERE inhparent=$1::regclass", parent).Scan(&size)
	return size, err
}

func verifyOperationLogCopy(ctx context.Context, conn *sql.Conn, state operationLogCutoverState) error {
	var cursorTime sql.NullTime
	var cursorID sql.NullString
	var verified int64
	for {
		var page []operationLogCopyKey
		err := operationLogPartitionTx(ctx, conn, "system", func(ctx context.Context, tx *sql.Tx) error {
			var err error
			page, err = operationLogCopyKeys(ctx, tx, operationLogStagingTable, time.Time{}, cursorTime, cursorID)
			if err != nil || len(page) == 0 {
				return err
			}
			if !state.oldestTime.Valid || page[len(page)-1].stamp.Before(state.cutoff) {
				return errOperationLogMismatch
			}
			last := page[len(page)-1]
			source, err := operationLogCopyKeys(ctx, tx, operationLogLegacyTable, state.cutoff, cursorTime, cursorID)
			if err != nil {
				return err
			}
			if len(source) < len(page) {
				return errOperationLogMismatch
			}
			for i, key := range page {
				if key.id != source[i].id || !key.stamp.Equal(source[i].stamp) || key.size != source[i].size {
					return errOperationLogMismatch
				}
			}
			cursorTime, cursorID = sql.NullTime{Time: last.stamp, Valid: true}, sql.NullString{String: last.id, Valid: true}
			return nil
		})
		if err != nil {
			return fmt.Errorf("verify retained operation log keys: %w", err)
		}
		if len(page) == 0 {
			break
		}
		for len(page) != 0 {
			if page[0].size > featureStorageBatchBytes {
				if err := verifyOperationLogFragments(ctx, conn, page[0]); err != nil {
					return err
				}
				page = page[1:]
				verified++
				continue
			}
			bytes, count := 0, 0
			for _, key := range page {
				if bytes+key.size > featureStorageBatchBytes {
					break
				}
				bytes += key.size
				count++
			}
			if err := verifyOperationLogBatch(ctx, conn, page[:count]); err != nil {
				return err
			}
			verified += int64(count)
			page = page[count:]
		}
	}
	if verified != state.copied || cursorTime.Valid != state.oldestTime.Valid || !cursorTime.Time.Equal(state.oldestTime.Time) || cursorID != state.oldestID {
		return errOperationLogMismatch
	}
	return nil
}

func verifyOperationLogBatch(ctx context.Context, conn *sql.Conn, keys []operationLogCopyKey) error {
	day := keys[0].stamp.UTC().Truncate(24 * time.Hour)
	return operationLogPartitionTx(ctx, conn, "system", func(ctx context.Context, tx *sql.Tx) error {
		var matches bool
		err := tx.QueryRowContext(ctx, `SELECT count(*) = cardinality($1::uuid[]) AND coalesce(bool_and(
		    sha256(convert_to(to_jsonb(d)::text,'UTF8')) = sha256(convert_to(to_jsonb(s)::text,'UTF8'))), false)
		  FROM public.operation_logs_partitioned_new d JOIN public.operation_logs s USING(timestamp,id)
		  WHERE d.timestamp >= $2 AND d.timestamp < $3 AND d.id = ANY($1::uuid[]) AND s.id = ANY($1::uuid[])`,
			operationLogCopyIDs(keys), day, day.AddDate(0, 0, 1)).Scan(&matches)
		if err == nil && !matches {
			return errOperationLogMismatch
		}
		return err
	})
}

func verifyOperationLogFragments(ctx context.Context, conn *sql.Conn, key operationLogCopyKey) error {
	sourceHash, destHash := "", ""
	for offset := 0; offset < key.size; offset += featureStorageBatchBytes {
		if err := operationLogPartitionTx(ctx, conn, "system", func(ctx context.Context, tx *sql.Tx) error {
			source, err := readOperationLogFragment(ctx, tx, operationLogLegacyTable, key, offset)
			if err != nil {
				return err
			}
			sourceHash = advanceFeatureFingerprint(sourceHash, source)
			dest, err := readOperationLogFragment(ctx, tx, operationLogStagingTable, key, offset)
			if err != nil {
				return err
			}
			destHash = advanceFeatureFingerprint(destHash, dest)
			if len(source) != len(dest) || sourceHash != destHash {
				return fmt.Errorf("%w: row %s fragment at %d differs", errOperationLogMismatch, key.id, offset)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func verifyOperationLogFence(ctx context.Context, tx *sql.Tx, oid int64) error {
	var fenced bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM pg_trigger
		WHERE tgrelid='public.operation_logs'::regclass AND tgrelid=$1 AND tgname=$2 AND tgenabled='A'
		  AND tgfoid='public.dense_mem_fence_operation_log_copy()'::regprocedure)`, oid, operationLogPartitionFence).Scan(&fenced)
	if err == nil && !fenced {
		return errors.New("legacy operation log write fence is missing")
	}
	return err
}

func swapOperationLogPartitions(ctx context.Context, tx *sql.Tx, state operationLogCutoverState, summary *OperationLogPartitionMigrationSummary) error {
	if !state.done {
		return errors.New("operation log copy is incomplete")
	}
	if _, err := tx.ExecContext(ctx, "SET LOCAL app.tx_mode = 'migration'; SET LOCAL lock_timeout = '30s'; LOCK TABLE public.operation_logs, public.operation_logs_partitioned_new IN ACCESS EXCLUSIVE MODE"); err != nil {
		return err
	}
	if err := verifyOperationLogFence(ctx, tx, state.sourceOID); err != nil {
		return err
	}
	if err := transferOperationLogGrants(ctx, tx); err != nil {
		return err
	}
	bytes, err := attachedOperationLogBytes(ctx, tx, operationLogStagingTable)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE public.operation_logs;
	    ALTER TABLE public.operation_logs_partitioned_new RENAME TO operation_logs;
	    ALTER TABLE public.operation_logs RENAME CONSTRAINT operation_logs_partitioned_new_pkey TO operation_logs_pkey`); err != nil {
		return err
	}
	for _, index := range operationLogIndexNames {
		if _, err := tx.ExecContext(ctx, "ALTER INDEX public."+pq.QuoteIdentifier(index+"_stage")+" RENAME TO "+pq.QuoteIdentifier(index)); err != nil {
			return err
		}
	}
	if err := installOperationLogMaintenance(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS public.operation_log_partition_migration_state, public.operation_log_projection_progress;
	    DROP FUNCTION public.dense_mem_fence_operation_log_copy();
	    ANALYZE public.operation_logs`); err != nil {
		return err
	}
	summary.RetainedBytes, summary.ReclaimedBytes, summary.CopiedRows = bytes, state.legacyBytes, state.copied
	return nil
}

func transferOperationLogGrants(ctx context.Context, tx *sql.Tx) error {
	// ACL entries and privileges come from PostgreSQL's own catalog. Quote role
	// names and preserve grant options when replacing the underlying relation.
	_, err := tx.ExecContext(ctx, `
	DO $grants$
	DECLARE acl record;
	BEGIN
	  FOR acl IN SELECT DISTINCT g.grantee FROM pg_class c, LATERAL aclexplode(c.relacl) g
	      WHERE c.oid='public.operation_logs_partitioned_new'::regclass AND g.grantee <> c.relowner
	  LOOP
	    EXECUTE format('REVOKE ALL PRIVILEGES ON public.operation_logs_partitioned_new FROM %s',
	      CASE WHEN acl.grantee=0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(acl.grantee)) END);
	  END LOOP;
	  FOR acl IN SELECT g.* FROM pg_class c, LATERAL aclexplode(c.relacl) g
	      WHERE c.oid='public.operation_logs'::regclass AND g.grantee <> c.relowner
	  LOOP
	    EXECUTE format('GRANT %s ON public.operation_logs_partitioned_new TO %s%s',
	      acl.privilege_type, CASE WHEN acl.grantee=0 THEN 'PUBLIC' ELSE quote_ident(pg_get_userbyid(acl.grantee)) END,
	      CASE WHEN acl.is_grantable THEN ' WITH GRANT OPTION' ELSE '' END);
	  END LOOP;
	END $grants$`)
	return err
}

const operationLogPrepareCopySQL = `
CREATE TABLE public.operation_logs_partitioned_new (
	LIKE public.operation_logs INCLUDING DEFAULTS INCLUDING CONSTRAINTS INCLUDING STORAGE INCLUDING COMPRESSION,
	PRIMARY KEY (id,timestamp)
) PARTITION BY RANGE (timestamp);
ALTER TABLE public.operation_logs_partitioned_new ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.operation_logs_partitioned_new FORCE ROW LEVEL SECURITY;
CREATE POLICY operation_logs_system_access ON public.operation_logs_partitioned_new
	USING (current_setting('app.tx_mode',true)='system') WITH CHECK (current_setting('app.tx_mode',true)='system');
CREATE TRIGGER operation_log_project_attrs
	BEFORE INSERT OR UPDATE OF attrs ON public.operation_logs_partitioned_new FOR EACH ROW
	EXECUTE FUNCTION public.dense_mem_project_operation_log_attrs();
CREATE FUNCTION public.dense_mem_fence_operation_log_copy()
RETURNS trigger LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $body$
BEGIN
	IF current_setting('app.tx_mode',true) IS DISTINCT FROM 'migration' THEN
		RAISE EXCEPTION 'operation logs are fenced for offline migration' USING ERRCODE='55000';
	END IF;
	RETURN NULL;
END $body$;
CREATE TRIGGER operation_logs_partition_fence
	BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON public.operation_logs
	FOR EACH STATEMENT EXECUTE FUNCTION public.dense_mem_fence_operation_log_copy();
ALTER TABLE public.operation_logs ENABLE ALWAYS TRIGGER operation_logs_partition_fence;
CREATE TABLE public.operation_log_partition_migration_state (
	singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
	source_oid oid NOT NULL, today date NOT NULL, cutoff timestamptz NOT NULL, max_bytes bigint NOT NULL, legacy_bytes bigint NOT NULL,
	last_time timestamptz, last_id uuid, oldest_time timestamptz, oldest_id uuid, day_rows bigint NOT NULL DEFAULT 0,
	copied bigint NOT NULL DEFAULT 0, done boolean NOT NULL DEFAULT false, budget_omitted boolean NOT NULL DEFAULT false,
	fragment_offset integer NOT NULL DEFAULT 0, fragment_fingerprint text NOT NULL DEFAULT ''
);
ALTER TABLE public.operation_log_partition_migration_state ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.operation_log_partition_migration_state FORCE ROW LEVEL SECURITY;
CREATE POLICY operation_log_partition_state_access ON public.operation_log_partition_migration_state
	USING (current_setting('app.tx_mode',true) IN ('system','migration'))
	WITH CHECK (current_setting('app.tx_mode',true) IN ('system','migration'));
`
