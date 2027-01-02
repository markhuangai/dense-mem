//go:build integration

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/audit/contract"
	auditpg "github.com/markhuangai/dense-mem/internal/audit/postgres"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
)

type retentionLog struct {
	bytes.Buffer
	stop context.CancelFunc
}

func (w *retentionLog) Write(data []byte) (int, error) {
	n, err := w.Buffer.Write(data)
	w.stop()
	return n, err
}

func TestAuditRetention(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	// This worker deletes globally. Never use an inherited DATABASE_URL.
	dsn, cleanup := testfixture.LedgerDSN(t, "")
	defer cleanup()
	db, err := postgres.Open(ctx, &testConfig{dsn: dsn})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	defer pool.Close()
	require.NoError(t, postgres.RunUp(ctx, db))
	require.NoError(t, db.Exec(`CREATE ROLE retention_app LOGIN PASSWORD 'retention-fixture' NOSUPERUSER NOBYPASSRLS;
 GRANT USAGE ON SCHEMA public TO retention_app;
 GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA public TO retention_app`).Error)
	app, err := postgres.Open(ctx, &testConfig{dsn: testfixture.LedgerAppDSN(t, dsn, "retention_app", "retention-fixture")})
	require.NoError(t, err)
	runtimePool, err := app.DB()
	require.NoError(t, err)
	defer runtimePool.Close()
	repo := auditpg.NewStore(app)
	team, other := uuid.New(), uuid.New()
	exec := func(query string, args ...any) {
		t.Helper()
		require.NoError(t, db.WithContext(ctx).Exec(query, args...).Error)
	}
	exec("INSERT INTO teams(id,name) VALUES (?, 'Retention A'), (?, 'Retention B')", team, other)
	// A locked prefix longer than a page cannot starve later rows. A global
	// event and a detached team event have no space to lock.
	exec(`INSERT INTO audit_log(team_id,timestamp,operation,entity_type,entity_id,actor_role,correlation_id)
 SELECT ?,now()-interval '100 days','CREATE','team',i::text,'system','retention' FROM generate_series(1,128) i`, team)
	exec(`INSERT INTO audit_log(team_id,timestamp,operation,entity_type,entity_id,actor_role,correlation_id) VALUES
 (NULL,now()-interval '45 days','EQUIVALENCE_MAINTENANCE_COMMAND','equivalence_maintenance','global','system','retention'),
 (?,now()-interval '45 days','DELETE','private_memory_erasure','detached','system','retention'),
 (?,now()-interval '29 days','CREATE','team','fresh','system','retention')`, uuid.New(), other)
	require.NoError(t, postgres.NewRLS().WithTeamTx(ctx, app, team.String(), func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.audit_retention','on',true)").Error; err != nil {
			return err
		}
		result := tx.Exec("DELETE FROM audit_log WHERE team_id=?", team)
		require.NoError(t, result.Error)
		require.Zero(t, result.RowsAffected)
		return nil
	}))
	require.NoError(t, postgres.NewRLS().WithSystemTx(ctx, app, func(tx *gorm.DB) error {
		result := tx.Exec("DELETE FROM audit_log")
		require.NoError(t, result.Error)
		require.Zero(t, result.RowsAffected)
		return nil
	}))
	tx := db.WithContext(ctx).Begin()
	defer tx.Rollback()
	require.NoError(t, tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?::text,573))", team.String()).Error)
	first, err := repo.PruneAuditBatch(ctx, contract.RetentionCursor{})
	require.NoError(t, err)
	require.Equal(t, 128, first.Scanned)
	require.Equal(t, 30, first.Days)
	require.Zero(t, first.Deleted)
	require.NotEmpty(t, first.Next.ID)
	require.NoError(t, tx.Exec("SELECT id FROM audit_log WHERE entity_id='detached' FOR UPDATE").Error)
	second, err := repo.PruneAuditBatch(ctx, first.Next)
	require.NoError(t, err)
	require.Equal(t, 1, second.Deleted, "skip the locked event without losing progress")
	require.NoError(t, tx.Rollback().Error)
	second, err = repo.PruneAuditBatch(ctx, first.Next)
	require.NoError(t, err)
	require.Equal(t, 1, second.Deleted)
	require.Empty(t, second.Next)
	// Simulate another instance admitted to a single batch.
	tx = db.WithContext(ctx).Begin()
	defer tx.Rollback()
	require.NoError(t, tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended('dense-mem.audit-retention',0))").Error)
	busy, err := repo.PruneAuditBatch(ctx, contract.RetentionCursor{})
	require.NoError(t, err)
	require.True(t, busy.Busy)
	require.NoError(t, tx.Rollback().Error)
	entries, total, err := newAuditService(app).List(ctx, team.String(), 1, 0)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, 128, total)

	// Exercise the real worker once per start, including the protected console
	// on a lock timeout and on recovery. The log writer cancels after one event.
	run := func() map[string]any {
		t.Helper()
		runCtx, stop := context.WithCancel(ctx)
		defer stop()
		out := &retentionLog{stop: stop}
		const probe = "retention-fixture"
		console := observability.NewConsoleWithProtector(slog.LevelInfo, observability.NewCredentialProtector(probe), out)
		newAuditService(app).RunRetention(runCtx, console.ContextSlog().With("test_probe", probe))
		var event map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &event))
		require.Equal(t, "audit_retention", event["msg"])
		require.NotEmpty(t, event["run_id"])
		require.Equal(t, "system", event["scope"])
		require.IsType(t, float64(0), event["duration_ms"])
		require.GreaterOrEqual(t, event["duration_ms"].(float64), 0.0)
		require.Equal(t, observability.CredentialProtectionRedacted, event["test_probe"])
		require.NotContains(t, out.String(), probe)
		require.NotContains(t, out.String(), "private-canary")
		require.NotContains(t, out.String(), "SELECT")
		return event
	}
	assertPolicyFailure := func(event map[string]any) {
		t.Helper()
		require.Equal(t, "failed", event["outcome"])
		require.Equal(t, "policy", event["stage"])
		require.EqualValues(t, 0, event["retention_days"])
		require.Equal(t, time.Time{}.Format(time.RFC3339Nano), event["cutoff"])
		require.EqualValues(t, 0, event["scanned"])
		require.EqualValues(t, 0, event["deleted"])
		require.EqualValues(t, 60, event["next_run_seconds"])
	}
	writer := db.WithContext(ctx).Begin()
	defer writer.Rollback()
	require.NoError(t, writer.Exec("SELECT value FROM app_config WHERE key='update_time' FOR UPDATE").Error)
	require.NoError(t, writer.Exec("INSERT INTO app_config(key,value) VALUES ('AUDIT_LOG_RETENTION_DAYS','90')").Error)
	failed := run()
	assertPolicyFailure(failed)
	require.Equal(t, "55P03", failed["db_sqlstate"])
	require.Equal(t, "retry", failed["action"])
	require.NoError(t, writer.Commit().Error)
	exec("INSERT INTO audit_log(team_id,timestamp,operation,entity_type,entity_id,actor_role,correlation_id) VALUES (?,now()-interval '45 days','UPDATE','team','private-canary','system','retention')", other)
	recovered := run()
	require.Equal(t, "completed", recovered["outcome"])
	require.Equal(t, "commit", recovered["stage"])
	require.Equal(t, "", recovered["db_sqlstate"])
	require.EqualValues(t, 90, recovered["retention_days"])
	require.IsType(t, "", recovered["cutoff"])
	cutoff, err := time.Parse(time.RFC3339Nano, recovered["cutoff"].(string))
	require.NoError(t, err)
	require.Equal(t, time.UTC, cutoff.Location())
	require.IsType(t, "", recovered["time"])
	logged, err := time.Parse(time.RFC3339Nano, recovered["time"].(string))
	require.NoError(t, err)
	require.WithinDuration(t, logged.Add(-90*24*time.Hour), cutoff, 5*time.Second)
	require.EqualValues(t, 128, recovered["scanned"])
	require.Equal(t, "continue", recovered["action"])
	require.EqualValues(t, 1, recovered["next_run_seconds"])
	require.EqualValues(t, 128, recovered["deleted"])
	require.NotEqual(t, failed["run_id"], recovered["run_id"])
	exec("UPDATE app_config SET value='private-canary' WHERE key='AUDIT_LOG_RETENTION_DAYS'")
	invalid := run()
	assertPolicyFailure(invalid)
	require.Equal(t, "", invalid["db_sqlstate"])
	require.Equal(t, "check_audit_retention_setting", invalid["action"])
	entries, total, err = newAuditService(app).List(ctx, other.String(), 10, 0)
	require.NoError(t, err)
	require.Len(t, entries, 2)
	require.Equal(t, 2, total)
	exec("UPDATE app_config SET value='30' WHERE key='AUDIT_LOG_RETENTION_DAYS'")
	// Pin a team read before a real concurrent sweep commits. Both page
	// and total must still refer to that snapshot, even on an empty offset.
	snapshot := auditpg.NewStore(app, retentionSnapshot{postgres.NewRLS(), func() {
		drained := run()
		require.Equal(t, "completed", drained["outcome"])
		require.EqualValues(t, 30, drained["retention_days"])
		require.EqualValues(t, 1, drained["scanned"])
		require.EqualValues(t, 1, drained["deleted"])
		require.Equal(t, "next_hour", drained["action"])
		require.EqualValues(t, 3600, drained["next_run_seconds"])
	}})
	page, n, err := snapshot.List(ctx, other.String(), 2, 0)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Len(t, page, n)
	page, n, err = repo.List(ctx, other.String(), 2, 9)
	require.NoError(t, err)
	require.Empty(t, page)
	require.Equal(t, 1, n)

	// Use transaction time to prove strict inequality at the exact cutoff
	// regardless of the session's civil-time rules. Roll back the eligible row.
	var id uuid.UUID
	exec("INSERT INTO audit_log(team_id,timestamp,operation,entity_type,entity_id,actor_role,correlation_id) VALUES (?,now()-interval '400 days','CREATE','team','rollback','system','retention')", other)
	sentinel := context.Canceled
	err = postgres.NewRLS().WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL TIME ZONE 'America/New_York'").Error; err != nil {
			return err
		}
		if err := tx.Exec("SELECT set_config('app.audit_retention','on',true)").Error; err != nil {
			return err
		}
		// Choose a window that really crosses an offset change on the test date.
		var days int
		if err := tx.Raw(`SELECT n FROM generate_series(1,365) n WHERE now()-make_interval(days=>n) <> now()-make_interval(hours=>n*24) LIMIT 1`).Row().Scan(&days); err != nil {
			return err
		}
		if err := tx.Exec("UPDATE app_config SET value=? WHERE key='AUDIT_LOG_RETENTION_DAYS'", fmt.Sprint(days)).Error; err != nil {
			return err
		}
		if err := tx.Raw(`INSERT INTO audit_log(timestamp,operation,entity_type,entity_id,actor_role,correlation_id) VALUES (now()-make_interval(hours=>?),'CREATE','team','edge','system','retention') RETURNING id`, days*24).Row().Scan(&id); err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO audit_log(timestamp,operation,entity_type,entity_id,actor_role,correlation_id)
 VALUES(now()-make_interval(hours=>?)-interval '1 microsecond','CREATE','team','expired-edge','system','retention')`, days*24).Error; err != nil {
			return err
		}
		result := tx.Exec("DELETE FROM audit_log WHERE id=? OR entity_id='expired-edge' OR entity_id='rollback'", id)
		require.NoError(t, result.Error)
		require.EqualValues(t, 2, result.RowsAffected)
		var exists bool
		require.NoError(t, tx.Raw("SELECT EXISTS(SELECT FROM audit_log WHERE id=?)", id).Row().Scan(&exists))
		require.True(t, exists)
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)
	require.EqualValues(t, 1, run()["deleted"])
	entries, total, err = newAuditService(app).List(ctx, other.String(), 10, 0)
	require.NoError(t, err)
	require.Equal(t, 1, total)
	require.Len(t, entries, 1)
	require.Equal(t, "fresh", entries[0].EntityID)

	t.Run("finite_sweep", func(t *testing.T) {
		// Skip a locked first page, then let another full page age into
		// eligibility between calls. Use the database cutoff without sleeps.
		exec(`INSERT INTO audit_log(team_id,timestamp,operation,entity_type,entity_id,actor_role,correlation_id)
			SELECT ?,now()-interval '100 days','CREATE','team',i::text,'system','retention' FROM generate_series(1,128) i`, team)
		lock := db.WithContext(ctx).Begin()
		defer lock.Rollback()
		require.NoError(t, lock.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?::text,573))", team.String()).Error)
		start, err := repo.PruneAuditBatch(ctx, contract.RetentionCursor{})
		require.NoError(t, err)
		require.Zero(t, start.Deleted)
		require.NotEmpty(t, start.Next.ID)
		require.Equal(t, start.Cutoff, start.Next.Until)
		require.NoError(t, lock.Rollback().Error)

		exec(`INSERT INTO audit_log(timestamp,operation,entity_type,entity_id,actor_role,correlation_id)
			SELECT ?, 'UPDATE','team',i::text,'system','retention' FROM generate_series(1,128) i`, start.Cutoff)
		end, err := repo.PruneAuditBatch(ctx, start.Next)
		require.NoError(t, err)
		require.True(t, end.Cutoff.After(start.Cutoff))
		require.Zero(t, end.Scanned)
		require.Empty(t, end.Next)

		revisit, err := repo.PruneAuditBatch(ctx, end.Next)
		require.NoError(t, err)
		require.Equal(t, 128, revisit.Deleted)
		require.Equal(t, revisit.Cutoff, revisit.Next.Until)
		_, remaining, err := repo.List(ctx, team.String(), 1, 0)
		require.NoError(t, err)
		require.Zero(t, remaining, "released rows must be revisited before the new page")

		// The saved bound may restrict a scan but cannot defeat a longer window.
		exec("UPDATE app_config SET value='90' WHERE key='AUDIT_LOG_RETENTION_DAYS'")
		extended, err := repo.PruneAuditBatch(ctx, revisit.Next)
		require.NoError(t, err)
		require.Equal(t, 90, extended.Days)
		require.Zero(t, extended.Scanned)
		require.Empty(t, extended.Next)
		exec("UPDATE app_config SET value='30' WHERE key='AUDIT_LOG_RETENTION_DAYS'")
		next, err := repo.PruneAuditBatch(ctx, extended.Next)
		require.NoError(t, err)
		require.Equal(t, 128, next.Deleted)
	})
	t.Run("reduced_pages", func(t *testing.T) {
		exec(`INSERT INTO audit_log(team_id,timestamp,operation,entity_type,entity_id,actor_role,correlation_id)
			SELECT ?,now()-interval '60 days','CREATE','team',i::text,'system','retention' FROM generate_series(1,5) i`, team)
		cursor := contract.RetentionCursor{Limit: 2}
		for _, count := range []int{2, 2, 1} {
			page, err := repo.PruneAuditBatch(ctx, cursor)
			require.NoError(t, err)
			require.Equal(t, count, page.Scanned)
			require.Equal(t, count, page.Deleted)
			cursor = page.Next
			if count == 2 {
				require.Equal(t, 2, cursor.Limit)
				require.NotEmpty(t, cursor.ID)
			}
		}
		require.Empty(t, cursor)
	})
}

type retentionSnapshot struct {
	postgres.RLSHelper
	sweep func()
}

func (r retentionSnapshot) WithTeamReadOnlyRepeatableTx(ctx context.Context, db *gorm.DB, team string, read func(*gorm.DB) error) error {
	return r.RLSHelper.WithTeamReadOnlyRepeatableTx(ctx, db, team, func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_current_snapshot()").Error; err != nil {
			return err
		}
		r.sweep()
		return read(tx)
	})
}
