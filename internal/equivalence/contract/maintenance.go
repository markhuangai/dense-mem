package contract

import (
	"context"
	"errors"
	"time"

	audit "github.com/markhuangai/dense-mem/internal/audit/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
)

const MaintenancePageSize = 100
const MaxManualBatches = 100

var (
	ErrMaintenancePaused            = errors.New("equivalence maintenance paused")
	ErrMaintenanceDisabled          = errors.New("equivalence maintenance disabled")
	ErrWindowClosed                 = errors.New("equivalence maintenance window closed")
	ErrConfiguration                = errors.New("equivalence maintenance configuration invalid")
	ErrLeaseLost                    = errors.New("equivalence maintenance lease lost")
	ErrAccounting                   = errors.New("equivalence maintenance accounting unavailable")
	ErrAuditUnavailable             = errors.New("equivalence maintenance audit unavailable")
	ErrEvidenceEmbeddingUnavailable = errors.New("current evidence embedding unavailable")
)

type MaintenanceWindow struct {
	Stages   []StageUsage                        `json:"stages,omitempty"`
	ID       string                              `json:"id"`
	StartsAt time.Time                           `json:"starts_at"`
	EndsAt   time.Time                           `json:"ends_at"`
	Policy   domain.EquivalenceMaintenanceConfig `json:"policy"`
	Usage    MaintenanceUsage                    `json:"usage"`
}

type MaintenanceUsage struct {
	Attempts                 int64 `json:"attempts"`
	UnreconciledAttempts     int64 `json:"unreconciled_attempts"`
	UnavailableUsageAttempts int64 `json:"unavailable_usage_attempts"`
	PartialUsageAttempts     int64 `json:"partial_usage_attempts"`
	ReportedInputTokens      int64 `json:"reported_input_tokens"`
	ReportedOutputTokens     int64 `json:"reported_output_tokens"`
	ReportedTotalTokens      int64 `json:"reported_total_tokens"`
}

type StageUsage struct {
	Logical *int64 `json:"logical"`
	Skipped *int64 `json:"skipped"`
	Held    *int64 `json:"held"`
	Failed  *int64 `json:"failed"`
	Stage   string `json:"stage"`
	Calls   int64  `json:"calls"`
	Input   int64  `json:"input"`
	Output  int64  `json:"output"`
	Missing int64  `json:"missing"`
}
type MaintenanceRun struct {
	Stages           []StageUsage   `json:"stages,omitempty"`
	ID               string         `json:"id"`
	WindowID         string         `json:"window_id"`
	Kind             string         `json:"kind"`
	Status           string         `json:"status"`
	RetryScope       map[string]int `json:"retry_scope,omitempty"`
	Retryable        bool           `json:"retryable"`
	OperationKey     string         `json:"operation_key,omitempty"`
	MaxBatches       int            `json:"max_batches"`
	CompletedBatches int            `json:"completed_batches"`
	FailureCode      string         `json:"failure_code,omitempty"`
	CreatedAt        time.Time      `json:"created_at"`
	UpdatedAt        time.Time      `json:"updated_at"`
	InputTokens      int64          `json:"input_tokens,omitempty"`
	OutputTokens     int64          `json:"output_tokens,omitempty"`
}

// MaintenanceAudit prepares an entry without storage or provider I/O.
type MaintenanceAudit func(MaintenanceRun) (audit.Entry, error)

type MaintenanceClaim struct {
	RetryRunID             string
	Participants           []string
	CallKind               string
	RequestIdentity        *modelprovider.RequestIdentity
	LimitFailures          []DecisionLimit
	ID                     string
	Kind                   string
	RunID                  string
	WindowID               string
	TeamID                 string
	SpaceID                string
	Generation             int64
	LeaseToken             string
	LeaseUntil             time.Time
	AttemptLease           time.Duration
	DecisionMaxInputTokens int64
	Sources                []SourceHandle
	Revisions              map[string]int64
	Fingerprints           map[string]string
}

type MaintenanceTurn struct {
	RunID      string
	RetryRunID string
	TeamID     string
	SpaceID    string
	Generation int64
	LeaseToken string
	LeaseUntil time.Time
}

type EquivalenceMaintenanceRepository interface {
	ClaimMaintenanceEquivalence(context.Context, MaintenanceTurn, string, time.Time) (*MaintenanceClaim, error)
}

// Admission outcomes the equivalence maintenance preparation event reports.
const (
	MaintenanceAdmitted       = "admitted"
	MaintenanceRunUnavailable = "run_unavailable"
	MaintenanceTeamLocked     = "team_locked"
	MaintenanceNoWork         = "no_work"
	MaintenanceStale          = "stale"
)

// MaintenanceAdmission records why the latest claim of a maintenance turn
// was refused and which stage refused it. One goroutine uses it at a time.
type MaintenanceAdmission struct {
	Reason string
	Stage  string
}

type maintenanceAdmissionKey struct{}

// LockWaitReportThreshold is the shortest Evidence grouping lock wait the
// store reports to its LockWaitObserver.
const LockWaitReportThreshold = time.Second

// LockWait is one Evidence grouping lock wait. Lock is state, run, team,
// catalog or batch_fence; Phase names the waiting code path.
type LockWait struct {
	Lock, Phase, Stage     string
	TeamID, RunID, BatchID string
	Wait                   time.Duration
}

// LockWaitObserver receives lock waits of at least LockWaitReportThreshold.
type LockWaitObserver func(context.Context, LockWait)

type lockWaitObserverKey struct{}

func WithLockWaitObserver(ctx context.Context, observer LockWaitObserver) context.Context {
	return context.WithValue(ctx, lockWaitObserverKey{}, observer)
}

func LockWaitObserverFromContext(ctx context.Context) LockWaitObserver {
	observer, _ := ctx.Value(lockWaitObserverKey{}).(LockWaitObserver)
	return observer
}

func WithMaintenanceAdmission(ctx context.Context, admission *MaintenanceAdmission) context.Context {
	return context.WithValue(ctx, maintenanceAdmissionKey{}, admission)
}

// RecordMaintenanceRefusal stores a refused admission in the context's
// MaintenanceAdmission, if any.
func RecordMaintenanceRefusal(ctx context.Context, stage, reason string) {
	if admission, _ := ctx.Value(maintenanceAdmissionKey{}).(*MaintenanceAdmission); admission != nil {
		admission.Reason, admission.Stage = reason, stage
	}
}

type EquivalenceCounts struct {
	Pending   int64 `json:"pending"`
	Completed int64 `json:"completed"`
	Failed    int64 `json:"failed"`
}

type MaintenanceStatus struct {
	Runnable               bool                                `json:"runnable"`
	ObservedAt             time.Time                           `json:"observed_at"`
	Paused                 bool                                `json:"paused"`
	Enabled                bool                                `json:"enabled"`
	DiscoveryComplete      bool                                `json:"discovery_complete"`
	CoverageComplete       bool                                `json:"coverage_complete"`
	Equivalence            EquivalenceCounts                   `json:"equivalence"`
	OldestPendingAt        *time.Time                          `json:"oldest_pending_at,omitempty"`
	LastSuccessfulProgress *time.Time                          `json:"last_successful_progress,omitempty"`
	Window                 *MaintenanceWindow                  `json:"window,omitempty"`
	LatestRun              *MaintenanceRun                     `json:"latest_run,omitempty"`
	PendingPolicy          domain.EquivalenceMaintenanceConfig `json:"pending_policy"`
	ConfigurationError     string                              `json:"configuration_error,omitempty"`
	ActiveWork             int                                 `json:"active_work"`
	Usage                  MaintenanceUsage                    `json:"usage"`
	HistoricalUsage        MaintenanceUsage                    `json:"historical_usage"`
}

type MaintenanceRunPage struct {
	Runs       []MaintenanceRun `json:"runs"`
	NextCursor string           `json:"next_cursor,omitempty"`
}

type MaintenanceDiscoveryCounts struct {
	InitialSources    int `json:"initial_sources"`
	EnumeratedMatches int `json:"enumerated_matches"`
	RefreshedSources  int `json:"refreshed_sources"`
	Requeues          int `json:"requeues"`
	CompletedMarkers  int `json:"completed_markers"`
}

type MaintenanceDiscoveryResult struct {
	Committed bool
	Counts    MaintenanceDiscoveryCounts
	Attempted MaintenanceDiscoveryCounts
	Duration  time.Duration
}

type MaintenanceRepository interface {
	EnsureMaintenanceWindow(context.Context, domain.EquivalenceMaintenanceConfig, time.Time) (*MaintenanceWindow, error)
	CurrentMaintenanceWindow(context.Context, time.Time) (*MaintenanceWindow, error)
	ClaimMaintenanceTurn(context.Context, string, time.Time, time.Duration) (*MaintenanceTurn, error)
	DiscoverMaintenance(context.Context, MaintenanceTurn, int) (MaintenanceDiscoveryResult, error)
	ReleaseMaintenanceTurn(context.Context, MaintenanceTurn) error
	RecordMaintenanceFailure(context.Context, string, string, time.Time) error
	AdmitMaintenanceAttempt(context.Context, MaintenanceClaim, string, int, int, int, time.Time) error
	CancelMaintenanceAdmission(context.Context, MaintenanceClaim, string, int, time.Time) error
	ReconcileMaintenanceAttempt(context.Context, MaintenanceClaim, string, AssessmentAttempt) error
	CompleteMaintenanceBatch(context.Context, MaintenanceClaim, OrganizationResult, string, time.Time) error
	MaintenanceCommand(context.Context, domain.EquivalenceMaintenanceCommand, time.Time, MaintenanceAudit) (MaintenanceRun, error)
	MaintenanceStatus(context.Context, time.Time) (MaintenanceStatus, error)
	ListMaintenanceRuns(context.Context, string, int) (MaintenanceRunPage, error)
	ListEquivalenceWork(context.Context, string, string, string, int, int) (WorkPage, error)
}

type maintenanceClaimKey struct{}

func WithMaintenanceClaim(ctx context.Context, claim MaintenanceClaim) context.Context {
	return context.WithValue(ctx, maintenanceClaimKey{}, claim)
}

func MaintenanceClaimFromContext(ctx context.Context) (MaintenanceClaim, bool) {
	claim, ok := ctx.Value(maintenanceClaimKey{}).(MaintenanceClaim)
	return claim, ok
}

func MaintenanceFailureCode(err error) string {
	switch {
	case errors.Is(err, ErrMaintenancePaused):
		return "maintenance_paused"
	case errors.Is(err, ErrMaintenanceDisabled):
		return "maintenance_disabled"
	case errors.Is(err, ErrWindowClosed):
		return "window_closed"
	case errors.Is(err, ErrConfiguration):
		return "configuration_invalid"
	case errors.Is(err, ErrLeaseLost):
		return "lease_lost"
	case errors.Is(err, ErrAccounting):
		return "accounting_unavailable"
	case errors.Is(err, ErrAuditUnavailable):
		return "audit_unavailable"
	case errors.Is(err, ErrEvidenceEmbeddingUnavailable):
		return "evidence_embedding_unavailable"
	}
	return ""
}
