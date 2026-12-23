package topics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	audit "github.com/markhuangai/dense-mem/internal/audit/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	access "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/service/semanticwrite"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	contract "github.com/markhuangai/dense-mem/internal/topics/contract"
)

type MaintenanceConfigSource interface {
	TopicMaintenanceRuntimeConfig(context.Context) (domain.TopicMaintenanceConfig, error)
}

type MaintenanceAuditPreparer interface {
	Prepare(context.Context, access.AuditLogEntry) (audit.Entry, error)
}

type MaintenanceDependencies struct {
	Repository        contract.MaintenanceRepository
	Config            MaintenanceConfigSource
	Organizer         func(string, int64, assessment.AttemptAccounting) *Service
	Assign            func(context.Context, contract.MaintenanceClaim, domain.TopicMaintenanceConfig, assessment.AttemptAccounting) (contract.OrganizationResult, error)
	Communities       contract.CommunityRepository
	Placement         CommunityAssessor
	DefaultModel      string
	ProviderTimeout   time.Duration
	DecisionTimeout   time.Duration
	Audit             MaintenanceAuditPreparer
	Now               func() time.Time
	Logger            *slog.Logger
	Diagnostics       MaintenanceDiagnosticCapture
	TopicEmbeddings   contract.TopicEmbeddingRepository
	EmbeddingExecutor *semanticwrite.Executor
	EmbeddingTimeout  time.Duration
	Equivalence       contract.EquivalenceMaintenanceRepository
	Consolidation     contract.TopicConsolidationRepository
	Decisions         modelprovider.DecisionProvider
	DecisionSettings  modelprovider.DecisionSettings
	Metrics           observability.DiscoverabilityMetrics
}

type MaintenanceDiagnosticCapture struct {
	Observe       assessment.Observer
	NewRecorder   func() modelprovider.SnapshotRecorder
	RecordFailure func(context.Context, contract.MaintenanceClaim, contract.OrganizationResult, []modelprovider.ProviderExchange) error
	protector     *observability.CredentialProtector
}

type MaintenanceService struct{ deps MaintenanceDependencies }

func NewMaintenanceService(deps MaintenanceDependencies) *MaintenanceService {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	if deps.ProviderTimeout <= 0 {
		deps.ProviderTimeout = time.Minute
	}
	return &MaintenanceService{deps: deps}
}

func (s *MaintenanceService) policy(ctx context.Context) (domain.TopicMaintenanceConfig, error) {
	if _, ok := requestctx.ActorFromContext(ctx); ok {
		return domain.TopicMaintenanceConfig{}, contract.ErrUnauthorized
	}
	if s == nil || s.deps.Repository == nil || s.deps.Config == nil {
		return domain.TopicMaintenanceConfig{}, &OrganizationError{Code: "configuration_invalid"}
	}
	policy, err := s.deps.Config.TopicMaintenanceRuntimeConfig(ctx)
	if err != nil {
		return policy, err
	}
	if policy.Model == "" {
		policy.Model = s.deps.DefaultModel
	}
	return policy, nil
}

func (s *MaintenanceService) Status(ctx context.Context) (contract.MaintenanceStatus, error) {
	policy, err := s.policy(ctx)
	if err != nil {
		return contract.MaintenanceStatus{}, err
	}
	status, err := s.deps.Repository.MaintenanceStatus(ctx, s.deps.Now())
	status.PendingPolicy = policy
	active := policy
	if status.Window != nil && status.ObservedAt.Before(status.Window.EndsAt) {
		active = status.Window.Policy
	}
	if s.validatePolicy(active) != nil {
		status.ConfigurationError = "configuration_invalid"
		status.CoverageComplete = false
	}
	return status, err
}

func (s *MaintenanceService) Runs(ctx context.Context, cursor string, limit int) (contract.MaintenanceRunPage, error) {
	if _, err := s.policy(ctx); err != nil {
		return contract.MaintenanceRunPage{}, err
	}
	return s.deps.Repository.ListMaintenanceRuns(ctx, cursor, limit)
}

func MaintenanceErrorCode(err error) string {
	switch {
	case errors.Is(err, contract.ErrInvalid):
		return "invalid_input"
	case errors.Is(err, contract.ErrUnauthorized):
		return "unauthorized"
	case errors.Is(err, contract.ErrNotFound):
		return "not_found"
	case errors.Is(err, contract.ErrConflict):
		return "conflict"
	default:
		return contract.MaintenanceFailureCode(err)
	}
}

func (s *MaintenanceService) Command(ctx context.Context, input domain.TopicMaintenanceCommand, clientIP, correlationID string) (contract.MaintenanceRun, error) {
	policy, err := s.policy(ctx)
	if err != nil {
		return contract.MaintenanceRun{}, err
	}
	input, err = contract.PrepareMaintenanceCommand(input)
	if err != nil {
		return contract.MaintenanceRun{}, err
	}
	if s.deps.Audit == nil {
		return contract.MaintenanceRun{}, &OrganizationError{Code: "audit_unavailable"}
	}
	if input.Action == "run" || input.Action == "retry" || input.Action == "reassess" {
		if _, err := s.ensureWindow(ctx, policy, s.deps.Now()); err != nil {
			return contract.MaintenanceRun{}, err
		}
	}
	result, err := s.deps.Repository.MaintenanceCommand(ctx, input, s.deps.Now(), func(result contract.MaintenanceRun) (audit.Entry, error) {
		return s.deps.Audit.Prepare(ctx, access.AuditLogEntry{Operation: "TOPIC_MAINTENANCE_COMMAND", EntityType: "topic_maintenance", EntityID: result.ID, ActorRole: "control", ClientIP: clientIP, CorrelationID: correlationID, Metadata: map[string]any{"action": input.Action, "operation_key": input.OperationKey, "window_id": result.WindowID, "max_batches": result.MaxBatches, "team_id": input.TeamID, "evidence_ids": input.EvidenceIDs}})
	})
	if errors.Is(err, contract.ErrAuditUnavailable) {
		return result, &OrganizationError{Code: "audit_unavailable", Cause: err}
	}
	return result, err
}

func (s *MaintenanceService) validatePolicy(policy domain.TopicMaintenanceConfig) error {
	if s.deps.Organizer == nil || policy.Model == "" {
		return contract.ErrConfiguration
	}
	organizer := s.deps.Organizer(policy.Model, policy.ContextWindowTokens, nil)
	if organizer == nil {
		return contract.ErrConfiguration
	}
	return organizer.provider.ConfigurationError()
}

func (s *MaintenanceService) ensureWindow(ctx context.Context, policy domain.TopicMaintenanceConfig, now time.Time) (*contract.MaintenanceWindow, error) {
	current, err := s.deps.Repository.CurrentMaintenanceWindow(ctx, now)
	if err != nil {
		return nil, err
	}
	if current != nil {
		if err := s.validatePolicy(current.Policy); err != nil {
			return nil, err
		}
	} else if err := s.validatePolicy(policy); err != nil {
		return nil, err
	}
	return s.deps.Repository.EnsureMaintenanceWindow(ctx, policy, now)
}

type maintenanceWork struct {
	claim       contract.MaintenanceClaim
	policy      domain.TopicMaintenanceConfig
	community   *contract.CommunityInput
	communities []contract.CommunityInput
	turn        *contract.MaintenanceTurn
	embedding   *contract.TopicEmbeddingBatch
	pairs       []contract.TopicConsolidationPair
}

func (s *MaintenanceService) RunTurn(ctx context.Context) (bool, error) {
	work, progress, err := s.prepareTurn(ctx)
	if err != nil || work == nil {
		return progress, err
	}
	return true, s.executeBatch(ctx, *work)
}

func (s *MaintenanceService) prepareTurn(ctx context.Context) (work *maintenanceWork, progress bool, runErr error) {
	started := time.Now()
	policy, err := s.policy(ctx)
	if err != nil {
		return nil, false, err
	}
	if !policy.Enabled {
		return nil, false, nil
	}
	if s.deps.Organizer == nil || policy.Model == "" {
		return nil, false, &OrganizationError{Code: "configuration_invalid"}
	}
	window, err := s.ensureWindow(ctx, policy, s.deps.Now())
	if err != nil {
		return nil, false, err
	}
	if window == nil {
		return nil, false, nil
	}
	lease := 3*s.deps.ProviderTimeout + 15*time.Second
	if s.deps.TopicEmbeddings != nil && s.deps.EmbeddingExecutor != nil {
		lease = max(lease, s.deps.EmbeddingTimeout+15*time.Second)
	}
	claimCtx := ctx
	if s.deps.TopicEmbeddings != nil && s.deps.EmbeddingExecutor != nil {
		claimCtx = contract.WithTopicEmbeddingStage(claimCtx)
	}
	if s.deps.Equivalence != nil {
		claimCtx = contract.WithEquivalenceStage(claimCtx)
	}
	if s.deps.Consolidation != nil {
		claimCtx = contract.WithConsolidationStage(claimCtx)
	}
	turn, claimErr := s.deps.Repository.ClaimMaintenanceTurn(claimCtx, window.ID, s.deps.Now(), lease)
	if turn == nil {
		return nil, false, claimErr
	}
	admission := &contract.MaintenanceAdmission{}
	stageName := ""
	defer func() {
		s.logMaintenancePreparation(ctx, *turn, work, preparationAdmission(work, admission, stageName, runErr), time.Since(started), runErr)
	}()
	defer func() {
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if work == nil {
			runErr = errors.Join(runErr, s.deps.Repository.ReleaseMaintenanceTurn(finishCtx, *turn))
		}
		if runErr != nil {
			batchID := ""
			if work != nil {
				batchID = work.claim.ID
			}
			code := maintenanceDiagnosticError(runErr)
			if !errors.Is(runErr, contract.ErrMaintenancePaused) && !errors.Is(runErr, contract.ErrMaintenanceDisabled) &&
				!errors.Is(runErr, contract.ErrWindowClosed) && !errors.Is(runErr, context.Canceled) {
				if claimErr == nil {
					runErr = errors.Join(runErr, s.deps.Repository.RecordMaintenanceFailure(finishCtx, turn.RunID, code, s.deps.Now()))
				}
				s.recordFailureDiagnostics(ctx, contract.MaintenanceClaim{
					ID: batchID, Kind: "preparation", RunID: turn.RunID, TeamID: turn.TeamID, SpaceID: turn.SpaceID, Generation: turn.Generation,
				}, "preparation", contract.OrganizationResult{FailureCode: code}, code, runErr, nil)
			}
			runErr = wrapMaintenanceTurnError(turn.RunID, batchID, turn.TeamID, "preparation", runErr)
		}
	}()
	if claimErr != nil {
		return nil, false, claimErr
	}
	turnCtx, cancel := context.WithTimeout(ctx, lease-5*time.Second)
	defer cancel()
	turnCtx = contract.WithMaintenanceAdmission(turnCtx, admission)
	discovery, err := s.deps.Repository.DiscoverMaintenance(turnCtx, *turn, contract.MaintenancePageSize)
	s.logMaintenanceDiscovery(ctx, *turn, discovery, err)
	if err != nil {
		return nil, true, err
	}
	for offset := 0; offset < 5; offset++ {
		stage := (turn.Stage + offset) % 5
		if turn.ReassessTeamID != "" && stage != 0 || turn.RetryRunID != "" && stage != 0 && stage != 4 {
			continue
		}
		stageName = maintenanceStageNames[stage]
		switch stage {
		case 0:
			claim, err := s.deps.Repository.ClaimMaintenanceBatch(turnCtx, *turn, window.ID, s.deps.Now())
			if err != nil {
				return nil, true, err
			}
			if claim != nil {
				return &maintenanceWork{claim: *claim, policy: window.Policy}, true, nil
			}
		case 1:
			if s.deps.TopicEmbeddings == nil || s.deps.EmbeddingExecutor == nil {
				continue
			}
			batch, err := s.deps.TopicEmbeddings.ReadTopicEmbeddingBatch(turnCtx, *turn)
			if err != nil {
				return nil, true, err
			}
			if batch != nil {
				return &maintenanceWork{turn: turn, embedding: batch, policy: window.Policy}, true, nil
			}
		case 2:
			if s.deps.Consolidation == nil {
				continue
			}
			pairs, claim, err := s.deps.Consolidation.ClaimTopicConsolidation(turnCtx, *turn, window.ID, s.deps.Now())
			if err != nil {
				return nil, true, err
			}
			if len(pairs) > 0 {
				return &maintenanceWork{claim: *claim, policy: window.Policy, pairs: pairs}, true, nil
			}
		case 3:
			if s.deps.Communities == nil {
				continue
			}
			if batchRepository, ok := s.deps.Communities.(contract.CommunityBatchRepository); ok {
				communities, claim, err := batchRepository.ClaimCommunities(turnCtx, *turn, window.ID, s.deps.Now())
				if err != nil {
					return nil, true, err
				}
				if len(communities) > 0 {
					return &maintenanceWork{claim: *claim, policy: window.Policy, communities: communities}, true, nil
				}
				continue
			}
			community, claim, err := s.deps.Communities.ClaimCommunity(turnCtx, *turn, window.ID, s.deps.Now())
			if err != nil {
				return nil, true, err
			}
			if community != nil {
				return &maintenanceWork{claim: *claim, policy: window.Policy, community: community}, true, nil
			}
		case 4:
			if s.deps.Equivalence == nil {
				continue
			}
			claim, err := s.deps.Equivalence.ClaimMaintenanceEquivalence(turnCtx, *turn, window.ID, s.deps.Now())
			if err != nil {
				return nil, true, err
			}
			if claim != nil {
				return &maintenanceWork{claim: *claim, policy: window.Policy}, true, nil
			}
		}
	}
	return nil, true, nil
}

// maintenanceStageNames names prepareTurn's claim stages in log events.
var maintenanceStageNames = [5]string{"assignment", "topic_embedding", "consolidation", "community", "equivalence"}

type maintenancePreparationAdmission struct {
	outcome, stage string
}

// preparationAdmission reports whether a turn admitted work and, if not,
// whether a claim was refused, went stale, or found nothing to do.
func preparationAdmission(work *maintenanceWork, admission *contract.MaintenanceAdmission, stage string, err error) maintenancePreparationAdmission {
	switch {
	case work != nil && work.embedding != nil:
		return maintenancePreparationAdmission{contract.MaintenanceAdmitted, "topic_embedding"}
	case work != nil:
		return maintenancePreparationAdmission{contract.MaintenanceAdmitted, maintenanceClaimStage(work.claim.Kind)}
	case errors.Is(err, contract.ErrSourceStale):
		return maintenancePreparationAdmission{contract.MaintenanceStale, stage}
	case admission.Reason != "":
		return maintenancePreparationAdmission{admission.Reason, admission.Stage}
	default:
		return maintenancePreparationAdmission{contract.MaintenanceNoWork, ""}
	}
}

// maintenanceWorkStage names the stage of an admitted batch with the same
// vocabulary as maintenanceStageNames.
func maintenanceWorkStage(work maintenanceWork) string {
	switch {
	case work.embedding != nil:
		return "topic_embedding"
	case work.community != nil || len(work.communities) > 0:
		return "community"
	default:
		return maintenanceClaimStage(work.claim.Kind)
	}
}

// maintenanceTurnInterrupted reports whether a turn stopped for an operator
// pause, disablement, a closed window, or shutdown rather than failing. A
// finalization error is always a failure.
func maintenanceTurnInterrupted(err error) bool {
	var finalization *contract.MaintenanceFinalizationError
	if err == nil || errors.As(err, &finalization) {
		return false
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, contract.ErrMaintenanceDisabled) ||
		errors.Is(err, contract.ErrMaintenancePaused) || errors.Is(err, contract.ErrWindowClosed)
}

func maintenanceBatchOutcome(err error) string {
	switch {
	case err == nil:
		return observability.TopicMaintenanceBatchOK
	case maintenanceTurnInterrupted(err):
		return observability.TopicMaintenanceBatchInterrupted
	default:
		return observability.TopicMaintenanceBatchFailed
	}
}

func maintenanceClaimStage(kind string) string {
	if kind == "" {
		return "assignment"
	}
	return kind
}

// WithMetrics sets the recorder for Topic maintenance batch outcomes.
func (s *MaintenanceService) WithMetrics(metrics observability.DiscoverabilityMetrics) *MaintenanceService {
	s.deps.Metrics = metrics
	return s
}

func (s *MaintenanceService) executeBatch(ctx context.Context, work maintenanceWork) (runErr error) {
	// Registered first so it runs last and sees the error every branch returns.
	defer func() {
		observability.RecordTopicMaintenanceBatch(s.deps.Metrics, maintenanceWorkStage(work), maintenanceBatchOutcome(runErr))
	}()
	if work.embedding != nil {
		return s.backfillTopicEmbeddings(ctx, *work.turn, *work.embedding)
	}
	ctx = modelprovider.FreezePromptCache(ctx, s.deps.Config)
	if work.community != nil {
		return s.placeCommunity(ctx, work)
	}
	if len(work.communities) > 0 {
		return s.placeCommunityBatch(ctx, work)
	}
	if work.claim.Kind == "equivalence" {
		return s.executeEquivalence(ctx, work)
	}
	if work.claim.Kind == "consolidation" {
		return s.executeTopicConsolidation(ctx, work)
	}
	claim := work.claim
	started := time.Now()
	turnCtx, cancel, accounting := s.maintenanceAdmission(ctx, claim, s.deps.Assign != nil)
	defer cancel()
	claimCtx := contract.WithMaintenanceClaim(turnCtx, claim)
	var result contract.OrganizationResult
	claimCtx, recorder := s.attachDiagnosticRecorder(claimCtx)
	claimCtx = observability.WithExchangeScope(claimCtx, observability.ExchangeScope{TeamID: claim.TeamID, RunID: claim.RunID, BatchID: claim.ID})
	defer func() {
		if runErr != nil && errors.Is(context.Cause(turnCtx), contract.ErrLeaseLost) {
			runErr = errors.Join(contract.ErrLeaseLost, runErr)
		}
		failure := contract.MaintenanceFailureCode(runErr)
		if failure == "" {
			failure = result.FailureCode
		}
		if runErr != nil && failure == "" {
			failure = "organization_failed"
		}
		finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer finishCancel()
		finalizationErr := s.deps.Repository.CompleteMaintenanceBatch(finishCtx, claim, result, failure, s.deps.Now())
		runErr = errors.Join(runErr, finalizationErr)
		if runErr != nil {
			if failure == "" {
				failure = "maintenance_failure"
			}
			runErr = errors.Join(runErr, s.deps.Repository.RecordMaintenanceFailure(finishCtx, claim.RunID, failure, s.deps.Now()))
		}
		if s.deps.Logger != nil && result.IsolatedOutcomes {
			committed, stale, failed := 0, 0, 0
			outcomes := make(map[string]contract.OrganizationOutcome, len(result.Outcomes))
			for _, outcome := range result.Outcomes {
				outcomes[contract.SourceKey(outcome.Source)] = outcome
			}
			for _, source := range claim.Sources {
				outcome, exists := outcomes[contract.SourceKey(source)]
				if !exists {
					outcome.Status = contract.MaintenanceOutcomeState(outcome, result, failure)
				}
				switch outcome.Status {
				case "organized", "uncategorized", "ambiguous":
					committed++
				case "pending":
					if outcome.Reason == "stale_input" {
						stale++
					}
				case "failed":
					failed++
				}
			}
			var retryable any
			retryableState := "unavailable"
			if reader, ok := s.deps.Repository.(interface {
				MaintenanceRunRetryable(context.Context, string) (bool, error)
			}); ok && finalizationErr == nil {
				if value, err := reader.MaintenanceRunRetryable(finishCtx, claim.RunID); err == nil {
					retryable, retryableState = value, "available"
				}
			}
			level := slog.LevelInfo
			if runErr != nil {
				level = slog.LevelWarn
			}
			s.deps.Logger.Log(finishCtx, level, "topic_maintenance.batch_finalized", "team_id", claim.TeamID,
				"space_id", claim.SpaceID, "space_generation", claim.Generation, "run_id", claim.RunID,
				"batch_id", claim.ID, "stage", "assignment", "claimed_count", len(claim.Sources),
				"committed_count", committed, "stale_count", stale, "failed_count", failed,
				"failure_code", failure, "run_retryable", retryable, "retryable_state", retryableState,
				"elapsed_ms", time.Since(started).Milliseconds(), "finalization_error", finalizationErr)
		}
		if runErr != nil || result.FailureCode != "" {
			s.recordFailureDiagnostics(ctx, claim, "assignment", result, failure, runErr, recorder)
		}
		if runErr != nil {
			runErr = wrapMaintenanceTurnError(claim.RunID, claim.ID, claim.TeamID, "assignment", runErr)
		}
	}()
	if s.deps.Assign == nil {
		return contract.ErrConfiguration
	}
	assessmentCtx := observability.WithAIOperation(claimCtx, observability.AIOperationTopicAssignment, len(claim.Sources))
	result, runErr = s.deps.Assign(assessmentCtx, claim, work.policy, accounting)
	s.logFreshnessRejection(ctx, claim, result)
	if s.deps.Logger != nil {
		for _, attempt := range result.Attempts {
			fields := []slog.Attr{slog.String("team_id", claim.TeamID), slog.String("batch_id", claim.ID), slog.String("run_id", claim.RunID),
				slog.String("assessment_id", result.AssessmentID), slog.Int("attempt", attempt.Number),
				slog.String("failure_code", attempt.FailureCode), slog.Bool("reported_usage_available", attempt.ReportedUsageAvailable)}
			if attempt.Diagnostics.Valid() {
				fields = append(fields, slog.Any("diagnostics", attempt.Diagnostics.LogFields()))
			} else {
				fields = append(fields, slog.Bool("diagnostics_invalid", true))
			}
			if attempt.Validation != nil {
				if attempt.Validation.Valid() && attempt.FailureCode == "response_invalid" {
					validation := map[string]any{"stage": attempt.Validation.Stage, "code": attempt.Validation.Code, "field_family": attempt.Validation.FieldFamily}
					if attempt.Validation.ExpectedCount != nil {
						validation["expected_count"] = *attempt.Validation.ExpectedCount
						validation["actual_count"] = *attempt.Validation.ActualCount
					}
					fields = append(fields, slog.Any("validation", validation))
				} else {
					fields = append(fields, slog.Bool("validation_invalid", true))
				}
			}
			s.deps.Logger.LogAttrs(ctx, slog.LevelInfo, "topic maintenance assessment attempt", fields...)
		}
	}
	return runErr
}

func (s *MaintenanceService) attachDiagnosticRecorder(ctx context.Context) (context.Context, modelprovider.SnapshotRecorder) {
	if s.deps.Diagnostics.NewRecorder == nil {
		return ctx, nil
	}
	recorder := s.deps.Diagnostics.NewRecorder()
	return modelprovider.WithExchangeRecorder(ctx, recorder), recorder
}

func (s *MaintenanceService) recordFailureDiagnostics(ctx context.Context, claim contract.MaintenanceClaim, stage string, result contract.OrganizationResult, failure string, runErr error, recorder modelprovider.SnapshotRecorder) {
	if s.deps.Diagnostics.RecordFailure == nil {
		return
	}
	var exchanges []modelprovider.ProviderExchange
	if recorder != nil {
		exchanges = recorder.Snapshot()
	}
	diagnosticCtx, diagnosticCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer diagnosticCancel()
	diagnosticCtx = withFailureDiagnosticDetail(diagnosticCtx, stage, s.protectedDiagnosticErrorText(diagnosticCtx, runErr))
	captureStarted := time.Now()
	if result.FailureCode == "" {
		result.FailureCode = failure
	}
	if err := s.deps.Diagnostics.RecordFailure(diagnosticCtx, claim, result, exchanges); err != nil && s.deps.Logger != nil {
		reason := "capture_failed"
		if errors.Is(diagnosticCtx.Err(), context.DeadlineExceeded) {
			reason = "deadline_exceeded"
		} else if diagnosticCtx.Err() != nil {
			reason = "canceled"
		}
		s.deps.Logger.LogAttrs(diagnosticCtx, slog.LevelWarn, "topic_failure_diagnostics_unavailable",
			slog.String("team_id", claim.TeamID), slog.String("run_id", claim.RunID), slog.String("batch_id", claim.ID),
			slog.String("assessment_id", result.AssessmentID), slog.String("stage", stage), slog.String("reason", reason),
			slog.Int64("duration_ms", time.Since(captureStarted).Milliseconds()))
	}
}

type maintenanceAttemptKey struct {
	id     string
	number int
}

type maintenanceAttemptAccounting struct {
	repository    contract.MaintenanceRepository
	claim         contract.MaintenanceClaim
	logger        *slog.Logger
	now           func() time.Time
	attemptLease  time.Duration
	decisionLease time.Duration
	extend        func(time.Time)
	mu            sync.Mutex
	admitted      map[maintenanceAttemptKey]bool
}

func (s *MaintenanceService) maintenanceAdmission(ctx context.Context, claim contract.MaintenanceClaim, renewable bool) (context.Context, context.CancelFunc, *maintenanceAttemptAccounting) {
	accounting := &maintenanceAttemptAccounting{repository: s.deps.Repository, claim: claim, logger: s.deps.Logger, now: s.deps.Now, admitted: map[maintenanceAttemptKey]bool{}}
	deadline := claim.LeaseUntil.Add(-5 * time.Second)
	if !renewable {
		turnCtx, cancel := context.WithDeadline(ctx, deadline)
		return turnCtx, cancel, accounting
	}
	turnCtx, cancel := context.WithCancelCause(ctx)
	timer := time.AfterFunc(time.Until(deadline), func() { cancel(contract.ErrLeaseLost) })
	accounting.attemptLease = 3*s.deps.ProviderTimeout + 15*time.Second
	accounting.decisionLease = s.deps.DecisionTimeout + 15*time.Second
	accounting.extend = func(leaseUntil time.Time) {
		next := leaseUntil.Add(-5 * time.Second)
		// Once the local lease has expired, let cancellation finish the turn.
		if next.After(deadline) && timer.Stop() {
			deadline = next
			timer.Reset(time.Until(deadline))
		}
	}
	return turnCtx, func() {
		accounting.mu.Lock()
		timer.Stop()
		accounting.mu.Unlock()
		cancel(nil)
	}, accounting
}

func (a *maintenanceAttemptAccounting) BeforeAttempt(ctx context.Context, id string, number, input, output int) (context.Context, error) {
	claim := a.claim
	decisionAccounting := modelprovider.DecisionAccountingFromContext(ctx)
	if decision, ok := decisionAccounting.(interface{ DecisionInputLimit() int }); ok {
		claim.DecisionMaxInputTokens = int64(decision.DecisionInputLimit())
	}
	if a.extend != nil {
		claim.AttemptLease = a.attemptLease
		if decisionAccounting != nil {
			claim.AttemptLease = max(claim.AttemptLease, a.decisionLease)
		}
	}
	return modelprovider.WithAdmissionCallback(ctx, func(dispatchCtx context.Context) error {
		now := a.now()
		err := a.repository.AdmitMaintenanceAttempt(dispatchCtx, claim, id, number, input, output, now)
		if decisionAccounting != nil && a.logger != nil {
			level, outcome := slog.LevelInfo, "admitted"
			if err != nil {
				level, outcome = slog.LevelError, "admission_failed"
			}
			a.logger.Log(dispatchCtx, level, "topic maintenance assessment attempt", "team_id", claim.TeamID, "run_id", claim.RunID, "batch_id", claim.ID, "assessment_id", id, "attempt", number, "estimated_input_tokens", input, "effective_max_input_tokens", claim.DecisionMaxInputTokens, "outcome", outcome, "failure_code", maintenanceDiagnosticError(err), "error", err)
		}
		if err != nil {
			return err
		}
		a.mu.Lock()
		a.admitted[maintenanceAttemptKey{id, number}] = true
		if a.extend != nil {
			a.extend(now.Add(claim.AttemptLease))
		}
		a.mu.Unlock()
		return nil
	}), nil
}

func (a *maintenanceAttemptAccounting) AfterAttempt(ctx context.Context, id string, attempt contract.AssessmentAttempt, success bool) error {
	a.mu.Lock()
	admitted := a.admitted[maintenanceAttemptKey{id, attempt.Number}]
	a.mu.Unlock()
	if !admitted {
		if success {
			return fmt.Errorf("%w: transport omitted durable admission", contract.ErrAccounting)
		}
		return nil
	}
	err := a.repository.ReconcileMaintenanceAttempt(ctx, a.claim, id, attempt)
	if modelprovider.DecisionAccountingFromContext(ctx) != nil && a.logger != nil {
		level, outcome := slog.LevelInfo, "reconciled"
		if err != nil {
			level, outcome = slog.LevelError, "reconciliation_failed"
		}
		a.logger.Log(ctx, level, "topic maintenance assessment attempt", "team_id", a.claim.TeamID, "run_id", a.claim.RunID, "batch_id", a.claim.ID, "assessment_id", id, "attempt", attempt.Number, "outcome", outcome, "failure_code", maintenanceDiagnosticError(err), "error", err)
	}
	return err
}
