//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/operations"
)

type testLogStorageThreshold struct {
	cfg domain.OperationLogRuntimeConfig
}

func (c *testLogStorageThreshold) OperationLogRuntimeConfig(context.Context) (domain.OperationLogRuntimeConfig, error) {
	return c.cfg, nil
}

func TestOperationLogPartitionsPruneAndProbeRealStorage(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	t.Cleanup(cleanup)
	ctx := t.Context()
	repo := NewOperationLogRepository(app, rls)
	cfg := &testLogStorageThreshold{domain.OperationLogRuntimeConfig{RetentionDays: 2, MaxMiB: 1024}}
	service := operations.NewOperationLogService(repo, cfg)
	var output bytes.Buffer
	root := observability.NewConsoleWithProtector(slog.LevelInfo, observability.NewCredentialProtector(), &output)
	service.SetPruneLogger(root.ContextSlog())
	now := time.Now().UTC()
	today := now.Truncate(24 * time.Hour)
	ageDay, boundaryDay, budgetDay := today.AddDate(0, 0, -3), today.AddDate(0, 0, -2), today.AddDate(0, 0, -1)
	sqlDB, err := admin.DB()
	require.NoError(t, err)
	for _, day := range []time.Time{ageDay, boundaryDay, budgetDay} {
		part := "public.operation_logs_p" + day.Format("20060102")
		created, err := sqlDB.ExecContext(ctx, "SELECT public.dense_mem_create_operation_log_partition('public.operation_logs', $1::date) WHERE to_regclass($2) IS NULL", day, part)
		require.NoError(t, err)
		rows, err := created.RowsAffected()
		require.NoError(t, err)
		if rows != 0 {
			t.Cleanup(func() {
				_, err := sqlDB.Exec("DROP TABLE IF EXISTS " + part)
				require.NoError(t, err)
			})
		}
	}
	for offset := range 7 {
		day := today.AddDate(0, 0, offset)
		part := "public.operation_logs_p" + day.Format("20060102")
		_, err := sqlDB.ExecContext(ctx, "SELECT public.dense_mem_create_operation_log_partition('public.operation_logs', $1::date) WHERE to_regclass($2) IS NULL", day, part)
		require.NoError(t, err)
	}
	rehomeDay := today.AddDate(0, 0, 7)
	_, err = sqlDB.ExecContext(ctx, "DROP TABLE IF EXISTS public.operation_logs_p"+rehomeDay.Format("20060102"))
	require.NoError(t, err)
	require.NoError(t, repo.AppendBatch(ctx, []domain.OperationLog{
		{Timestamp: ageDay, Severity: "INFO", Message: "expired whole day"},
		{Timestamp: ageDay.AddDate(0, 0, -1), Severity: "INFO", Message: "expired default"},
		{Timestamp: boundaryDay, Severity: "INFO", Message: "expired boundary"},
		{Timestamp: rehomeDay, Severity: "INFO", Message: "future day to rehome"},
		{Timestamp: rehomeDay.AddDate(0, 0, 5), Severity: "INFO", Message: "future default"},
		{Timestamp: now, Severity: "INFO", Message: "recent kept"},
	}))
	_, err = sqlDB.ExecContext(ctx, `INSERT INTO operation_logs(timestamp,severity,severity_rank,message,attrs)
	    SELECT $1,'INFO',20,'budget fixture',jsonb_build_object('fixture_payload',string_agg(md5(n::text),''))
	    FROM generate_series(1,750000)n`, budgetDay)
	require.NoError(t, err)

	require.NoError(t, service.Prune(ctx))
	require.Contains(t, output.String(), `"partitions_dropped_age":1`)
	require.Contains(t, output.String(), `"partitions_created":1`)
	require.Contains(t, output.String(), `"pruned_default_rows":1`)
	require.Contains(t, output.String(), `"pruned_boundary_rows":1`)
	require.Contains(t, output.String(), `"msg":"operation_log_default_partition_nonempty"`)
	var moved int
	require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT count(*) FROM public.operation_logs_p"+rehomeDay.Format("20060102")+" WHERE message='future day to rehome'").Scan(&moved))
	require.Equal(t, 1, moved)
	cfg.cfg.MaxMiB = 16
	output.Reset()
	require.NoError(t, service.Prune(ctx))
	var success map[string]any
	for line := range bytes.SplitSeq(bytes.TrimSpace(output.Bytes()), []byte{'\n'}) {
		var record map[string]any
		require.NoError(t, json.Unmarshal(line, &record))
		if record["msg"] == "operation_log_prune_completed" {
			success = record
		}
	}
	require.Positive(t, success["partitions_dropped_budget"].(float64))
	require.Positive(t, success["reclaimed_bytes"].(float64))
	require.Less(t, success["total_bytes"].(float64), float64(cfg.cfg.MaxBytes()))
	page, err := repo.List(ctx, domain.OperationLogFilter{})
	require.NoError(t, err)
	require.Len(t, page.Items, 3)
	for _, level := range []slog.Level{observability.LevelTrace, slog.LevelInfo, slog.LevelError} {
		service.SetMinimumLevel(level)
		require.NoError(t, service.CheckReadiness(ctx))
		require.NoError(t, service.CheckReadiness(ctx))
	}
	page, err = repo.List(ctx, domain.OperationLogFilter{})
	require.NoError(t, err)
	require.Len(t, page.Items, 3, "successful readiness probes rolled back")

	missing := "public.operation_logs_p" + today.AddDate(0, 0, 6).Format("20060102")
	_, err = sqlDB.ExecContext(ctx, "DROP TABLE IF EXISTS "+missing)
	require.NoError(t, err)
	lock, err := sqlDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer lock.Rollback()
	_, err = lock.ExecContext(ctx, "LOCK TABLE ONLY operation_logs IN ACCESS SHARE MODE")
	require.NoError(t, err)
	err = service.Prune(ctx)
	var state interface{ SQLState() string }
	require.ErrorAs(t, err, &state)
	require.Equal(t, "55P03", state.SQLState())
	require.Contains(t, output.String(), `"msg":"operation_log_prune_failed"`)
	require.Contains(t, output.String(), `"db_sqlstate":"55P03"`)
	require.NoError(t, lock.Rollback())
	require.NoError(t, service.Prune(ctx))

	// Expiring a toasted backlog must recover its allocated bytes and preserve the live default row.
	_, err = sqlDB.ExecContext(ctx, `UPDATE public.operation_logs_pdefault SET attrs=
		(SELECT jsonb_build_object('fixture_payload',string_agg(md5(n::text),'')) FROM generate_series(1,512)n)
		WHERE message='future default'`)
	require.NoError(t, err)
	var originalHash string
	require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT md5(attrs::text) FROM public.operation_logs_pdefault WHERE message='future default'").Scan(&originalHash))
	_, err = sqlDB.ExecContext(ctx, `INSERT INTO operation_logs(timestamp,severity,severity_rank,message,attrs)
	    SELECT $1,'INFO',20,'expired default allocation',jsonb_build_object('fixture_payload',string_agg(md5(n::text),''))
	    FROM generate_series(1,750000)n`, today.AddDate(0, 0, -21))
	require.NoError(t, err)
	require.NoError(t, service.Prune(ctx))
	reclaimed, err := repo.MeasureOperationLogStorage(ctx)
	require.NoError(t, err)
	require.True(t, reclaimed.DefaultNonempty)
	require.Less(t, reclaimed.TotalBytes, cfg.cfg.MaxBytes()*95/100)
	var compactedHash string
	require.NoError(t, sqlDB.QueryRowContext(ctx, "SELECT md5(attrs::text) FROM public.operation_logs_pdefault WHERE message='future default'").Scan(&compactedHash))
	require.Equal(t, originalHash, compactedHash)
}

func TestOperationLogActiveDayBudgetSheddingAndRecovery(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	t.Cleanup(cleanup)
	ctx := t.Context()
	repo := NewOperationLogRepository(app, rls)
	cfg := &testLogStorageThreshold{domain.OperationLogRuntimeConfig{RetentionDays: 30, MaxMiB: 1024}}
	service := operations.NewOperationLogService(repo, cfg)
	var output bytes.Buffer
	root := observability.NewConsoleWithProtector(slog.LevelInfo, observability.NewCredentialProtector(), &output)
	service.SetPruneLogger(root.ContextSlog())
	require.NoError(t, root.AttachSink(service))
	require.NoError(t, admin.Exec(`INSERT INTO operation_logs(timestamp,severity,severity_rank,message,attrs)
	    SELECT statement_timestamp(),'INFO',20,'budget fixture',jsonb_build_object('fixture_payload',string_agg(md5(n::text),''))
	    FROM generate_series(1,750000)n`).Error)
	require.NoError(t, service.Prune(ctx))
	cfg.cfg.MaxMiB = 16
	require.NoError(t, service.Prune(ctx))
	root.Info("still visible during budget shedding")
	for i := 0; i < 5; i++ {
		require.ErrorIs(t, service.WriteLog(ctx, observability.LogRecord{Message: "shed diagnostic"}), operations.ErrOperationLogStorageBudget)
	}
	page, err := service.ListOperationLogs(ctx, domain.OperationLogFilter{Event: "operation_log_storage_budget_exceeded"})
	require.NoError(t, err)
	require.True(t, page.RecentEventsMayBeMissing)
	require.NoError(t, service.CheckReadiness(ctx))
	require.Contains(t, output.String(), "still visible during budget shedding")
	require.Equal(t, 1, strings.Count(output.String(), `"msg":"operation_log_storage_budget_exceeded"`))

	cfg.cfg.MaxMiB = 64
	require.NoError(t, service.Prune(ctx))
	var callers sync.WaitGroup
	for i := 0; i < 8; i++ {
		callers.Go(func() {
			if err := service.Flush(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	callers.Wait()
	page, err = service.ListOperationLogs(ctx, domain.OperationLogFilter{Event: "operation_log_gap_recovered"})
	require.NoError(t, err)
	require.False(t, page.RecentEventsMayBeMissing)
	require.Len(t, page.Items, 1)
	require.Equal(t, "storage_budget_exceeded", page.Items[0].Attrs["reason"])
	require.EqualValues(t, 6, page.Items[0].Attrs["dropped_events"])
	require.Equal(t, 1, strings.Count(output.String(), `"msg":"operation_log_gap_recovered"`))

	fault := `CREATE FUNCTION operation_log_budget_test_fault() RETURNS trigger LANGUAGE plpgsql AS $$
	    BEGIN RAISE EXCEPTION 'budget fixture sink outage'; END $$;
	    CREATE TRIGGER operation_log_budget_test_fault BEFORE INSERT ON operation_logs
	    FOR EACH ROW EXECUTE FUNCTION operation_log_budget_test_fault()`
	require.NoError(t, admin.Exec(fault).Error)
	t.Cleanup(func() {
		require.NoError(t, admin.Exec(`DROP TRIGGER IF EXISTS operation_log_budget_test_fault ON operation_logs;
		    DROP FUNCTION IF EXISTS operation_log_budget_test_fault()`).Error)
	})
	require.ErrorIs(t, service.CheckReadiness(ctx), operations.ErrOperationLogSinkUnavailable)
	require.Contains(t, output.String(), `"db_sqlstate":"P0001"`)
}
