package contract

import (
	"context"
	"errors"
	"time"

	audit "github.com/markhuangai/dense-mem/internal/audit/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	semantic "github.com/markhuangai/dense-mem/internal/semanticwrite/contract"
)

const MaintenancePageSize = 100
const MaintenanceDefinitionGroupSize = 20
const MaxManualBatches = 100

var (
	ErrMaintenancePaused            = errors.New("topic maintenance paused")
	ErrMaintenanceDisabled          = errors.New("topic maintenance disabled")
	ErrWindowClosed                 = errors.New("topic maintenance window closed")
	ErrConfiguration                = errors.New("topic maintenance configuration invalid")
	ErrLeaseLost                    = errors.New("topic maintenance lease lost")
	ErrAccounting                   = errors.New("topic maintenance accounting unavailable")
	ErrAuditUnavailable             = errors.New("topic maintenance audit unavailable")
	ErrEvidenceEmbeddingUnavailable = errors.New("current evidence embedding unavailable")
)

type MaintenanceWindow struct {
	Stages   []StageUsage                  `json:"stages,omitempty"`
	ID       string                        `json:"id"`
	StartsAt time.Time                     `json:"starts_at"`
	EndsAt   time.Time                     `json:"ends_at"`
	Policy   domain.TopicMaintenanceConfig `json:"policy"`
	Usage    MaintenanceUsage              `json:"usage"`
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
	Logical     *int64 `json:"logical"`
	Skipped     *int64 `json:"skipped"`
	Held        *int64 `json:"held"`
	Failed      *int64 `json:"failed"`
	VectorCalls int64  `json:"vector_calls"`
	Stage       string `json:"stage"`
	Calls       int64  `json:"calls"`
	Input       int64  `json:"input"`
	Output      int64  `json:"output"`
	Missing     int64  `json:"missing"`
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
	ReleaseUnstarted         bool
	SettleConsolidationSeeds bool
	VectorGenerationID       string
	RetryRunID               string
	Dispositions             *[]WorkDisposition
	Participants             []string
	CallKind                 string
	RequestIdentity          *modelprovider.RequestIdentity
	LimitFailures            []DecisionLimit
	Subjects                 []MaintenanceSubject
	Failures                 map[string]WorkFailure
	ID                       string
	Kind                     string
	RunID                    string
	WindowID                 string
	TeamID                   string
	SpaceID                  string
	Generation               int64
	LeaseToken               string
	LeaseUntil               time.Time
	AttemptLease             time.Duration
	DecisionMaxInputTokens   int64
	Sources                  []SourceHandle
	Revisions                map[string]int64
	Fingerprints             map[string]string
	PriorAssignmentHashes    map[string]string
}

type MaintenanceTurn struct {
	RunID               string
	RetryRunID          string
	ReassessTeamID      string
	ReassessEvidenceIDs []string
	Stage               int
	TeamID              string
	SpaceID             string
	Generation          int64
	LeaseToken          string
	LeaseUntil          time.Time
}

type TopicEmbeddingCandidate struct {
	ID      string
	Version int64
	Text    string
}

type TopicEmbeddingBatch struct {
	Claim  *MaintenanceClaim
	Fence  semantic.Fence
	Topics []TopicEmbeddingCandidate
}

type TopicEmbeddingRepository interface {
	ReadTopicEmbeddingBatch(context.Context, MaintenanceTurn) (*TopicEmbeddingBatch, error)
	// Successful admission sets the batch claim and releases the selection turn.
	ClaimTopicEmbeddings(context.Context, MaintenanceTurn, string, time.Time, *TopicEmbeddingBatch) (bool, error)
	AdmitVectorExchange(context.Context, MaintenanceClaim) error
	RecordVectorUsage(context.Context, MaintenanceClaim, int64) error
	CompleteTopicEmbeddingBatch(context.Context, MaintenanceTurn, TopicEmbeddingBatch, semantic.Result) (int, error)
}

type EquivalenceMaintenanceRepository interface {
	ClaimMaintenanceEquivalence(context.Context, MaintenanceTurn, string, time.Time) (*MaintenanceClaim, error)
}

type TopicConsolidationPair struct {
	Resume              bool
	Left, Right         CommunityCandidate
	EmbeddingContractID string
	Similarity          float64
}

type TopicConsolidationResult struct {
	Dependencies                                             []string
	SurvivorID, RetiredID                                    string
	MovedMemberships, RetiredMemberships, ReparentedChildren int
	ReassessmentRequired                                     bool
}

type TopicConsolidationRepository interface {
	ClaimTopicConsolidation(context.Context, MaintenanceTurn, string, time.Time) ([]TopicConsolidationPair, *MaintenanceClaim, error)
	CompleteTopicConsolidationPair(context.Context, MaintenanceClaim, TopicConsolidationPair, bool) (TopicConsolidationResult, error)
}

type maintenanceStagesKey struct{}
type maintenanceEquivalenceStageKey struct{}
type maintenanceConsolidationStageKey struct{}

// Admission outcomes the topic maintenance preparation event reports.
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

// LockWaitReportThreshold is the shortest Topic maintenance lock wait the
// store reports to its LockWaitObserver.
const LockWaitReportThreshold = time.Second

// LockWait is one Topic maintenance lock wait. Lock is state, run, team,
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

func WithTopicEmbeddingStage(ctx context.Context) context.Context {
	return context.WithValue(ctx, maintenanceStagesKey{}, true)
}

func TopicEmbeddingStageEnabled(ctx context.Context) bool {
	enabled, _ := ctx.Value(maintenanceStagesKey{}).(bool)
	return enabled
}

func WithEquivalenceStage(ctx context.Context) context.Context {
	return context.WithValue(ctx, maintenanceEquivalenceStageKey{}, true)
}

func EquivalenceStageEnabled(ctx context.Context) bool {
	enabled, _ := ctx.Value(maintenanceEquivalenceStageKey{}).(bool)
	return enabled
}

func WithConsolidationStage(ctx context.Context) context.Context {
	return context.WithValue(ctx, maintenanceConsolidationStageKey{}, true)
}

func ConsolidationStageEnabled(ctx context.Context) bool {
	enabled, _ := ctx.Value(maintenanceConsolidationStageKey{}).(bool)
	return enabled
}

type MaintenanceCounts struct {
	Eligible      int64 `json:"eligible"`
	Organized     int64 `json:"organized"`
	Pending       int64 `json:"pending"`
	Ambiguous     int64 `json:"ambiguous"`
	Uncategorized int64 `json:"uncategorized"`
	Failed        int64 `json:"failed"`
}

type CommunityPlacementCounts struct {
	Placed     int64 `json:"placed"`
	Standalone int64 `json:"standalone"`
	Pending    int64 `json:"pending"`
	Failed     int64 `json:"failed"`
}

type EquivalenceCounts struct {
	Pending   int64 `json:"pending"`
	Completed int64 `json:"completed"`
	Failed    int64 `json:"failed"`
}

type MaintenanceStatus struct {
	Runnable               bool                          `json:"runnable"`
	Work                   WorkCounts                    `json:"work"`
	ObservedAt             time.Time                     `json:"observed_at"`
	Paused                 bool                          `json:"paused"`
	Enabled                bool                          `json:"enabled"`
	DiscoveryComplete      bool                          `json:"discovery_complete"`
	CoverageComplete       bool                          `json:"coverage_complete"`
	Communities            CommunityPlacementCounts      `json:"communities"`
	Equivalence            EquivalenceCounts             `json:"equivalence"`
	Counts                 MaintenanceCounts             `json:"counts"`
	OldestPendingAt        *time.Time                    `json:"oldest_pending_at,omitempty"`
	LastSuccessfulProgress *time.Time                    `json:"last_successful_progress,omitempty"`
	Window                 *MaintenanceWindow            `json:"window,omitempty"`
	LatestRun              *MaintenanceRun               `json:"latest_run,omitempty"`
	PendingPolicy          domain.TopicMaintenanceConfig `json:"pending_policy"`
	ConfigurationError     string                        `json:"configuration_error,omitempty"`
	ActiveWork             int                           `json:"active_work"`
	Usage                  MaintenanceUsage              `json:"usage"`
	HistoricalUsage        MaintenanceUsage              `json:"historical_usage"`
}

type MaintenanceRunPage struct {
	Runs       []MaintenanceRun `json:"runs"`
	NextCursor string           `json:"next_cursor,omitempty"`
}

type MaintenanceDiscoveryCounts struct {
	InitialSources       int `json:"initial_sources"`
	EnumeratedMatches    int `json:"enumerated_matches"`
	RefreshedSources     int `json:"refreshed_sources"`
	FreshnessInvocations int `json:"freshness_invocations"`
	DistinctReceipts     int `json:"distinct_receipts"`
	Requeues             int `json:"requeues"`
	CompletedMarkers     int `json:"completed_markers"`
}

type MaintenanceDiscoveryResult struct {
	Committed bool
	Counts    MaintenanceDiscoveryCounts
	Attempted MaintenanceDiscoveryCounts
	Duration  time.Duration
}

type MaintenanceRepository interface {
	ListRecords(context.Context, string, Kind, string, int) (Page, error)
	EnsureMaintenanceWindow(context.Context, domain.TopicMaintenanceConfig, time.Time) (*MaintenanceWindow, error)
	CurrentMaintenanceWindow(context.Context, time.Time) (*MaintenanceWindow, error)
	ClaimMaintenanceTurn(context.Context, string, time.Time, time.Duration) (*MaintenanceTurn, error)
	DiscoverMaintenance(context.Context, MaintenanceTurn, int) (MaintenanceDiscoveryResult, error)
	ClaimMaintenanceBatch(context.Context, MaintenanceTurn, string, time.Time) (*MaintenanceClaim, error)
	ReleaseMaintenanceTurn(context.Context, MaintenanceTurn) error
	RecordMaintenanceFailure(context.Context, string, string, time.Time) error
	AdmitMaintenanceAttempt(context.Context, MaintenanceClaim, string, int, int, int, time.Time) error
	CancelMaintenanceAdmission(context.Context, MaintenanceClaim, string, int, time.Time) error
	ReconcileMaintenanceAttempt(context.Context, MaintenanceClaim, string, AssessmentAttempt) error
	CompleteMaintenanceBatch(context.Context, MaintenanceClaim, OrganizationResult, string, time.Time) error
	MaintenanceCommand(context.Context, domain.TopicMaintenanceCommand, time.Time, MaintenanceAudit) (MaintenanceRun, error)
	MaintenanceStatus(context.Context, time.Time) (MaintenanceStatus, error)
	ListMaintenanceRuns(context.Context, string, int) (MaintenanceRunPage, error)
	ListTopicWork(context.Context, string, string, string, int, int) (WorkPage, error)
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

func MaintenanceOutcomeState(outcome OrganizationOutcome, result OrganizationResult, failure string) string {
	if failure == "maintenance_paused" || failure == "maintenance_disabled" || failure == "lease_lost" || failure == "window_closed" || failure == "configuration_invalid" {
		return "pending"
	}
	if failure != "" || result.FailureCode != "" {
		return "failed"
	}
	for _, pair := range result.AmbiguousComparisons {
		if SourceKey(pair.Left) == SourceKey(outcome.Source) || SourceKey(pair.Right) == SourceKey(outcome.Source) {
			return "ambiguous"
		}
	}
	switch outcome.Status {
	case "organized", "unchanged":
		return "organized"
	case "uncategorized":
		return "uncategorized"
	case "ambiguous", "oversized":
		return "ambiguous"
	case "unavailable":
		return "unavailable"
	default:
		return "failed"
	}
}
