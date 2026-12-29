package serverapp

import (
	"context"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/observability"
)

// The root logger and direct Topic diagnostics share this database sink.
// Only attributed details can be collected by team-scoped erasure. Keep
// the configured console level and protection independent of this policy.
type trialLogSink struct{ next observability.LogSink }

func (s trialLogSink) WriteLog(ctx context.Context, r observability.LogRecord) error {
	if team, err := uuid.Parse(r.TeamID); err != nil || team == uuid.Nil {
		r.Error = ""
		r.TeamID = ""
		r.ProfileID = ""
		r.CorrelationID = ""
		r.Attrs = map[string]any{"detail_omitted": "disposable_trial"}
		// Unattributed text includes upstream errors and caller-supplied IDs.
		switch r.Message {
		case "demo_cleanup_sweep_failed", "security.auto_ban", "security.auth_failure.persistence_failed":
		default:
			r.Message = "demo_operation"
		}
	}
	return s.next.WriteLog(ctx, r)
}
