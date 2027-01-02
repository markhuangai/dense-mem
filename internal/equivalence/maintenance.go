package equivalence

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	audit "github.com/markhuangai/dense-mem/internal/audit/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/equivalence/assessment"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	access "github.com/markhuangai/dense-mem/internal/service/access"
)

type MaintenanceConfigSource interface {
	EquivalenceMaintenanceRuntimeConfig(context.Context) (domain.EquivalenceMaintenanceConfig, error)
}

type MaintenanceAuditPreparer interface {
	Prepare(context.Context, access.AuditLogEntry) (audit.Entry, error)
}

type MaintenanceDependencies struct {
	Repository       contract.MaintenanceRepository
	Config           MaintenanceConfigSource
	Organizer        func(string, int64, assessment.AttemptAccounting) *Service
	DefaultModel     string
	ProviderTimeout  time.Duration
	DecisionTimeout  time.Duration
	Audit            MaintenanceAuditPreparer
	Now              func() time.Time
	Logger           *slog.Logger
	Diagnostics      MaintenanceDiagnosticCapture
	Equivalence      contract.EquivalenceMaintenanceRepository
	Decisions        modelprovider.DecisionProvider
	DecisionSettings modelprovider.DecisionSettings
	Metrics          observability.DiscoverabilityMetrics
}

type MaintenanceDiagnosticCapture struct {
	Observe       assessment.Observer
	NewRecorder   func() modelprovider.SnapshotRecorder
	RecordFailure func(context.Context, contract.MaintenanceClaim, contract.OrganizationResult, []modelprovider.ProviderExchange) error
	protector     *observability.CredentialProtector
}

type MaintenanceService struct {
	deps MaintenanceDependencies
}

func NewMaintenanceService(deps MaintenanceDependencies) *MaintenanceService {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	if deps.ProviderTimeout <= 0 {
		deps.ProviderTimeout = time.Minute
	}
	return &MaintenanceService{deps: deps}
}

func (s *MaintenanceService) policy(ctx context.Context) (domain.EquivalenceMaintenanceConfig, error) {
	if _, ok := requestctx.ActorFromContext(ctx); ok {
		return domain.EquivalenceMaintenanceConfig{}, contract.ErrUnauthorized
	}
	if s == nil || s.deps.Repository == nil || s.deps.Config == nil {
		return domain.EquivalenceMaintenanceConfig{}, &OrganizationError{Code: "configuration_invalid"}
	}
	policy, err := s.deps.Config.EquivalenceMaintenanceRuntimeConfig(ctx)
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
		status.Runnable = false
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

func (s *MaintenanceService) Command(ctx context.Context, input domain.EquivalenceMaintenanceCommand, clientIP, correlationID string) (contract.MaintenanceRun, error) {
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
	if input.Action == "run" || input.Action == "retry" {
		if _, err := s.ensureWindow(ctx, policy, s.deps.Now()); err != nil {
			return contract.MaintenanceRun{}, err
		}
	}
	result, err := s.deps.Repository.MaintenanceCommand(ctx, input, s.deps.Now(), func(result contract.MaintenanceRun) (audit.Entry, error) {
		return s.deps.Audit.Prepare(ctx, access.AuditLogEntry{Operation: "EQUIVALENCE_MAINTENANCE_COMMAND", EntityType: "equivalence_maintenance", EntityID: result.ID, ActorRole: "control", ClientIP: clientIP, CorrelationID: correlationID, Metadata: map[string]any{"action": input.Action, "operation_key": input.OperationKey, "window_id": result.WindowID, "max_batches": result.MaxBatches}})
	})
	if errors.Is(err, contract.ErrAuditUnavailable) {
		return result, &OrganizationError{Code: "audit_unavailable", Cause: err}
	}
	return result, err
}

func (s *MaintenanceService) validatePolicy(policy domain.EquivalenceMaintenanceConfig) error {
	if s.deps.Organizer == nil || policy.Model == "" {
		return contract.ErrConfiguration
	}
	organizer := s.deps.Organizer(policy.Model, policy.ContextWindowTokens, nil)
	if organizer == nil {
		return contract.ErrConfiguration
	}
	return organizer.provider.ConfigurationError()
}

func (s *MaintenanceService) ensureWindow(ctx context.Context, policy domain.EquivalenceMaintenanceConfig, now time.Time) (*contract.MaintenanceWindow, error) {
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
	claim  contract.MaintenanceClaim
	policy domain.EquivalenceMaintenanceConfig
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
	claimCtx := contract.WithRecoveryLogger(ctx, s.deps.Logger)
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
	stageName = "equivalence"
	if s.deps.Equivalence == nil {
		return nil, true, contract.ErrConfiguration
	}
	claim, err := s.deps.Equivalence.ClaimMaintenanceEquivalence(turnCtx, *turn, window.ID, s.deps.Now())
	if err != nil {
		return nil, true, err
	}
	if claim != nil {
		return &maintenanceWork{claim: *claim, policy: window.Policy}, true, nil
	}
	return nil, true, nil
}

type maintenancePreparationAdmission struct {
	outcome, stage string
}

// preparationAdmission reports whether a turn admitted work and, if not,
// whether a claim was refused, went stale, or found nothing to do.
func preparationAdmission(work *maintenanceWork, admission *contract.MaintenanceAdmission, stage string, err error) maintenancePreparationAdmission {
	switch {
	case work != nil:
		return maintenancePreparationAdmission{contract.MaintenanceAdmitted, "equivalence"}
	case errors.Is(err, contract.ErrSourceStale):
		return maintenancePreparationAdmission{contract.MaintenanceStale, stage}
	case admission.Reason != "":
		return maintenancePreparationAdmission{admission.Reason, admission.Stage}
	default:
		return maintenancePreparationAdmission{contract.MaintenanceNoWork, ""}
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
		return observability.EquivalenceMaintenanceBatchOK
	case maintenanceTurnInterrupted(err):
		return observability.EquivalenceMaintenanceBatchInterrupted
	default:
		return observability.EquivalenceMaintenanceBatchFailed
	}
}

// WithMetrics sets the recorder for Equivalence maintenance batch outcomes.
func (s *MaintenanceService) WithMetrics(metrics observability.DiscoverabilityMetrics) *MaintenanceService {
	s.deps.Metrics = metrics
	return s
}

func (s *MaintenanceService) executeBatch(ctx context.Context, work maintenanceWork) error {
	ctx = modelprovider.FreezePromptCache(ctx, s.deps.Config)
	err := s.executeEquivalence(ctx, work)
	observability.RecordEquivalenceMaintenanceBatch(s.deps.Metrics, "equivalence", maintenanceBatchOutcome(err))
	return err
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
		s.deps.Logger.LogAttrs(diagnosticCtx, slog.LevelWarn, "equivalence_failure_diagnostics_unavailable",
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

func (s *MaintenanceService) maintenanceAdmission(ctx context.Context, claim contract.MaintenanceClaim) (context.Context, context.CancelFunc, *maintenanceAttemptAccounting) {
	accounting := &maintenanceAttemptAccounting{repository: s.deps.Repository, claim: claim, logger: s.deps.Logger, now: s.deps.Now, admitted: map[maintenanceAttemptKey]bool{}}
	deadline := claim.LeaseUntil.Add(-5 * time.Second)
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
	claim.CallKind, claim.Participants = assessment.Participants(ctx)
	if decision := modelprovider.DecisionAccountingFromContext(ctx); decision != nil && number > 1 {
		claim.CallKind += ":retry"
	} else if number > 1 {
		claim.CallKind += ":regeneration"
	}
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
		claim := claim
		claim.RequestIdentity = modelprovider.AdmissionIdentity(dispatchCtx)
		now := a.now()
		err := maintenanceStorageError(contract.ErrAccounting, a.repository.AdmitMaintenanceAttempt(dispatchCtx, claim, id, number, input, output, now))
		if a.logger != nil {
			level, outcome := slog.LevelInfo, "admitted"
			if err != nil {
				level, outcome = slog.LevelError, "admission_failed"
			}
			a.logger.Log(dispatchCtx, level, "equivalence maintenance assessment attempt", "stage", claim.Kind, "call_kind", claim.CallKind, "participants", claim.Participants, "space_id", claim.SpaceID, "space_generation", claim.Generation, "team_id", claim.TeamID, "run_id", claim.RunID, "batch_id", claim.ID, "assessment_id", id, "attempt", number, "estimated_input_tokens", input, "effective_max_input_tokens", claim.DecisionMaxInputTokens, "outcome", outcome, "failure_code", maintenanceDiagnosticError(err), "error", err)
		}
		if err != nil {
			return err
		}
		canceled := dispatchCtx.Err()
		if canceled != nil {
			// The callback has not handed this exchange to the transport.
			refund := a.repository.CancelMaintenanceAdmission(dispatchCtx, claim, id, number, now)
			if refund == nil {
				return canceled
			}
			return errors.Join(canceled, contract.ErrAccounting, refund)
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
	err := maintenanceStorageError(contract.ErrAccounting, a.repository.ReconcileMaintenanceAttempt(ctx, a.claim, id, attempt))
	if modelprovider.DecisionAccountingFromContext(ctx) != nil && a.logger != nil {
		level, outcome := slog.LevelInfo, "reconciled"
		if err != nil {
			level, outcome = slog.LevelError, "reconciliation_failed"
		}
		a.logger.Log(ctx, level, "equivalence maintenance assessment attempt", "team_id", a.claim.TeamID, "run_id", a.claim.RunID, "batch_id", a.claim.ID, "assessment_id", id, "attempt", attempt.Number, "outcome", outcome, "failure_code", maintenanceDiagnosticError(err), "error", err)
	}
	return err
}
