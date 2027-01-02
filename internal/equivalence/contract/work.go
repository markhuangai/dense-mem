package contract

import (
	"context"
	"log/slog"
	"time"
)

type recoveryLoggerKey struct{}

func WithRecoveryLogger(ctx context.Context, logger *slog.Logger) context.Context {
	if logger == nil {
		return ctx
	}
	return context.WithValue(ctx, recoveryLoggerKey{}, logger)
}

func RecoveryLogger(ctx context.Context) *slog.Logger {
	logger, _ := ctx.Value(recoveryLoggerKey{}).(*slog.Logger)
	return logger
}

type WorkFailure struct {
	Reason    string
	Transient bool
}

type DecisionLimit struct {
	Scope      string   `json:"scope,omitempty"`
	References []string `json:"references,omitempty"`
	Affected   bool     `json:"affected"`
	Exchange   int      `json:"exchange"`
	Estimated  int      `json:"estimated"`
	Reported   int      `json:"reported"`
	Limit      int      `json:"limit"`
}
type WorkItem struct {
	Blocker       string          `json:"blocker,omitempty"`
	Provider      string          `json:"provider,omitempty"`
	Model         string          `json:"model,omitempty"`
	BatchFailure  string          `json:"batch_failure,omitempty"`
	LimitFailures []DecisionLimit `json:"limit_failures,omitempty"`
	RetryScope    map[string]int  `json:"retry_scope,omitempty"`
	Stage         string          `json:"stage"`
	State         string          `json:"state"`
	StoredState   string          `json:"stored_state,omitempty"`
	TeamID        string          `json:"team_id"`
	ID            string          `json:"id"`
	RunID         string          `json:"run_id,omitempty"`
	BatchID       string          `json:"batch_id,omitempty"`
	UpdatedAt     *time.Time      `json:"updated_at"`
	Reason        string          `json:"reason"`
	Remedy        string          `json:"remedy"`
	Dispatch      string          `json:"dispatch"`
	Attempts      *int            `json:"attempts,omitempty"`
	BatchAttempts *int            `json:"batch_attempts,omitempty"`
}
type WorkPage struct {
	Items []WorkItem `json:"items"`
	More  bool       `json:"more"`
}
