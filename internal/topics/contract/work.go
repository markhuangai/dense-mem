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

// MaintenanceSubject identifies a single versioned input within a scoped batch.
type MaintenanceSubject struct {
	ID, Peer, Contract   string
	Version, PeerVersion int64
	Resume               bool
	Previous             string
}

type WorkDisposition struct {
	Limits                                []DecisionLimit
	ID, State, Reason, Dispatch, Previous string
	Calls                                 int
	UsageAvailable                        bool
	Revision                              int64
	Attempts                              int
	NextAt                                *time.Time
}

// CommunityConflict identifies the hierarchy inspected while the catalog was locked.
// Recording the failed outcome may happen after a manager has repaired that path.
type CommunityConflict struct {
	ParentID        string
	MaterialVersion int64
	Path            []string
}

func (*CommunityConflict) Error() string { return ErrConflict.Error() }
func (*CommunityConflict) Unwrap() error { return ErrConflict }

type WorkFailure struct {
	Conflict   *CommunityConflict
	Reason     string
	Transient  bool
	RetryAfter time.Duration
}

func (f WorkFailure) Next(stage string, attempts int, now time.Time) *time.Time {
	if !f.Transient || attempts < 1 || attempts >= 3 {
		return nil
	}
	var delay time.Duration
	switch stage {
	case "community":
		delay = 24 * time.Hour
	case "topic_embedding", "consolidation":
		delay = time.Minute
		if attempts == 2 {
			delay = 4 * time.Minute
		}
	default:
		return nil
	}
	due := now.Add(max(delay, f.RetryAfter))
	return &due
}

type WorkCounts struct {
	MissingVectors int64 `json:"missing_vectors"`
	PendingSeeds   int64 `json:"pending_seeds"`
	FailedVectors  int64 `json:"failed_vectors"`
	FailedPairs    int64 `json:"failed_pairs"`
	ActivePairs    int64 `json:"active_pairs"`
	ReadyPairs     int64 `json:"ready_pairs"`
	WaitingPairs   int64 `json:"waiting_pairs"`
	Delayed        int64 `json:"delayed,omitempty"`
}

func (c WorkCounts) Complete() bool {
	return c.MissingVectors+c.PendingSeeds+c.FailedVectors+c.FailedPairs+c.ActivePairs+c.WaitingPairs+c.ReadyPairs == 0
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
type WorkEmbedding struct {
	ID         string `json:"id"`
	Model      string `json:"model"`
	Dimensions int    `json:"dimensions"`
}
type WorkItem struct {
	Provider       string          `json:"provider,omitempty"`
	Model          string          `json:"model,omitempty"`
	Embedding      *WorkEmbedding  `json:"embedding,omitempty"`
	ConflictParent string          `json:"conflict_parent,omitempty"`
	BatchFailure   string          `json:"batch_failure,omitempty"`
	Blocker        string          `json:"blocker,omitempty"`
	LimitFailures  []DecisionLimit `json:"limit_failures,omitempty"`
	RetryScope     map[string]int  `json:"retry_scope,omitempty"`
	Stage          string          `json:"stage"`
	State          string          `json:"state"`
	StoredState    string          `json:"stored_state,omitempty"`
	TeamID         string          `json:"team_id"`
	ID             string          `json:"id"`
	Peer           string          `json:"peer,omitempty"`
	RunID          string          `json:"run_id,omitempty"`
	BatchID        string          `json:"batch_id,omitempty"`
	UpdatedAt      *time.Time      `json:"updated_at"`
	Reason         string          `json:"reason"`
	Remedy         string          `json:"remedy"`
	Dispatch       string          `json:"dispatch"`
	Attempts       *int            `json:"attempts,omitempty"`
	NextAt         *time.Time      `json:"next_at,omitempty"`
	Dependency     string          `json:"dependency,omitempty"`
	DependencyRun  string          `json:"dependency_run,omitempty"`
	BatchAttempts  *int            `json:"batch_attempts,omitempty"`
}
type WorkPage struct {
	Items []WorkItem `json:"items"`
	More  bool       `json:"more"`
}
