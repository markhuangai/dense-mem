package audit

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/markhuangai/dense-mem/internal/audit/contract"
)

// RunRetention starts immediately. A full page schedules another short
// transaction, including when every row in the page was protected.
func (s *Service) RunRetention(ctx context.Context, logger *slog.Logger) {
	var cursor contract.RetentionCursor
	for ctx.Err() == nil {
		started := time.Now()
		batchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		batch, err := s.store.PruneAuditBatch(batchCtx, cursor)
		cancel()
		if ctx.Err() != nil {
			return
		}
		delay := time.Hour
		level := slog.LevelInfo
		action := "next_hour"
		outcome := "completed"
		state := ""
		switch {
		case err != nil:
			level = slog.LevelError
			outcome = "failed"
			action = "retry"
			delay = time.Minute
			var pg interface{ SQLState() string }
			if errors.As(err, &pg) {
				state = pg.SQLState()
			}
			if batch.Stage == "policy" && state == "" {
				action = "check_audit_retention_setting"
			}
			// A timed-out DELETE rolled back the whole page. Retry from the
			// same position with less work, keeping the sweep finite.
			if batch.Stage == "delete" && state == "57014" && batch.Scanned > 1 {
				cursor.Limit = batch.Scanned / 2
				if cursor.Until.IsZero() || batch.Cutoff.Before(cursor.Until) {
					cursor.Until = batch.Cutoff
				}
				action = "retry_smaller_page"
				break
			}
			// A busy audit row must not pin later pages. Wrap and retry it on
			// the next sweep. Never advance for an incomplete scan.
			if batch.Stage == "delete" {
				cursor = batch.Next
			}
		case batch.Busy:
			delay = time.Minute
			action = "retry"
			outcome = "busy"
		default:
			cursor = batch.Next
			if cursor.ID != "" {
				delay = time.Second
				action = "continue"
			}
		}
		if logger != nil {
			logger.Log(ctx, level, "audit_retention", "run_id", uuid.NewString(), "scope", "system", "stage", batch.Stage, "outcome", outcome,
				"settings_revision", batch.Revision, "retention_days", batch.Days, "cutoff", batch.Cutoff, "scanned", batch.Scanned, "deleted", batch.Deleted,
				"duration_ms", time.Since(started).Milliseconds(), "db_sqlstate", state, "action", action, "next_run_seconds", int(delay.Seconds()))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}
