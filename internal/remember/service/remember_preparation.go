package service

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	repository "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/markhuangai/dense-mem/internal/service/semanticwrite"
	session "github.com/markhuangai/dense-mem/internal/session/contract"
)

type preparedRemember struct {
	Commit        repository.SynchronousRememberCommitInput
	Embeddings    []repository.InlineEmbeddingResult
	AssessorTurns int
}

type rememberPreparationError struct {
	Phase                    string
	AssessorTurns            int
	AssessorSecurityRejected bool
	Cause                    error
}

func (e *rememberPreparationError) Error() string { return "remember preparation failed" }
func (e *rememberPreparationError) Unwrap() error { return e.Cause }

func (p *rememberSynchronousProcessor) rememberDecisionSnapshot(ctx context.Context) (*domain.DecisionRuntimeConfig, error) {
	if p.decisions == nil {
		return nil, nil
	}
	if p.decisionSettings == nil {
		return nil, fmt.Errorf("%w: decision settings are required", ErrRememberProviderUnavailable)
	}
	value, err := p.decisionSettings.DecisionRuntimeConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: decision settings unavailable: %w", ErrRememberProviderUnavailable, err)
	}
	return &value, nil
}

func (p *rememberSynchronousProcessor) prepareRemember(ctx context.Context, input RememberProcessRequest, snapshot RememberAssessmentSnapshot, scope RememberAssessmentScope, started time.Time, intakeSecurity *RememberIntakeSecurity) (*preparedRemember, error) {
	ingestID := scope.IngestID
	assessorTurns := 0
	var assessorDiagnostics map[string]any
	fail := func(err error, phase string) (*preparedRemember, error) {
		err = WithSynchronousAssessmentDiagnostics(err, assessorDiagnostics)
		return nil, &rememberPreparationError{Phase: phase, AssessorTurns: assessorTurns, AssessorSecurityRejected: input.AssessorSecurityRejected, Cause: err}
	}
	var decisionSnapshot *domain.DecisionRuntimeConfig
	if intakeSecurity != nil {
		decisionSnapshot = intakeSecurity.DecisionSnapshot
	} else {
		var err error
		decisionSnapshot, err = p.rememberDecisionSnapshot(ctx)
		if err != nil {
			return fail(err, "assessment")
		}
	}
	var handleErr error
	input, handleErr = p.resolveRememberEvidenceHandles(ctx, input)
	if handleErr != nil {
		return fail(handleErr, "assessment")
	}
	duplicateInput := repository.RememberDuplicateCandidateInput{
		MaxEvidenceItems: snapshot.MaxEvidenceItems,
		TeamID:           input.TeamID, OwnerProfileID: input.OwnerProfileID,
		SpaceID: input.SpaceID, SpaceGeneration: input.SpaceGeneration,
		Evidence: rememberEvidenceInputsForCommit(input, snapshot),
	}
	ReportProgress(ctx, ProgressDuplicateEmbeddings)
	embeddingStarted := time.Now()
	duplicateEmbeddingCtx, duplicateEmbeddingCancel := ContextForPhase(ctx, RememberPhaseEmbedding)
	duplicateEmbeddingCtx = requestctx.WithProgressOperation(duplicateEmbeddingCtx, "duplicate_embedding")
	duplicatePlan, err := p.ledger.PlanRememberDuplicateEmbeddings(duplicateEmbeddingCtx, duplicateInput)
	if err != nil {
		duplicateEmbeddingCancel()
		p.observeRememberPhase(ctx, input, ingestID, "duplicate_embedding", err, embeddingStarted, nil)
		return fail(&rememberEmbeddingPlanFailure{cause: err}, "embedding")
	}
	duplicateDocuments, err := p.embedSearchDocumentBatch(
		duplicateEmbeddingCtx, input.TeamID, input.OwnerProfileID,
		semanticwrite.Fence{Model: duplicatePlan.EmbeddingModel, Dimensions: duplicatePlan.EmbeddingDimensions, EmbeddingContractID: duplicatePlan.EmbeddingContractID, SearchGenerationID: duplicatePlan.SearchIndexGenerationID, SearchGenerationVersion: int64(duplicatePlan.IndexGeneration)}, duplicatePlan.Documents,
	)
	duplicateEmbeddingCancel()
	if err != nil {
		p.observeRememberPhase(ctx, input, ingestID, "duplicate_embedding", err, embeddingStarted, nil)
		return fail(err, "embedding")
	}
	duplicateEmbeddings := inlineEmbeddingResultsFromDuplicateDocuments(duplicateDocuments, duplicatePlan)
	ReportProgress(ctx, ProgressCheckingDuplicates)
	duplicateResolution, err := p.ledger.ResolveRememberDuplicateCandidates(ctx, duplicateInput, duplicateEmbeddings)
	p.observeRememberPhase(ctx, input, ingestID, "duplicate_embedding", err, embeddingStarted, nil)
	if err != nil {
		return fail(&rememberEmbeddingPlanFailure{cause: err}, "embedding")
	}
	snapshot.DuplicateCandidates = append([]repository.RememberDuplicateCandidateGroup(nil), duplicateResolution.Candidates...)
	snapshot.ExactDuplicateEvidence = make(map[int]repository.RememberDuplicateResolution, len(duplicateResolution.Exact))
	for index, resolution := range duplicateResolution.Exact {
		if resolution.Disposition == "reuse" {
			snapshot.ExactDuplicateEvidence[index] = resolution
		}
	}
	assessmentStarted := time.Now()
	ReportProgress(ctx, ProgressAssessingEvidence)
	limits := p.limits
	limits.ExplicitCache = modelprovider.StructuredCache(ctx, p.provider, limits.ProviderModel).Mode == "explicit"
	prepared, err := AssessSynchronousRemember(ctx, SynchronousAssessmentDependencies{
		Provider: p.provider, Limits: limits, Metrics: p.metrics, Logger: p.logger,
		Decisions: p.decisions, DecisionSnapshot: decisionSnapshot,
	}, SynchronousAssessmentInput{Scope: scope, Snapshot: snapshot, IntakeSecurity: intakeSecurity})
	assessorDiagnostics = SynchronousAssessmentDiagnostics(err)
	if prepared != nil {
		assessorDiagnostics = prepared.Diagnostics
	}
	p.observeRememberPhase(ctx, input, ingestID, "assessment", err, assessmentStarted, assessorDiagnostics)
	if err != nil {
		assessorTurns = SynchronousAssessmentProviderTurns(err)
		return fail(err, "assessment")
	}
	assessorDiagnostics = prepared.Diagnostics
	assessorTurns = prepared.Assessment.ProviderTurns
	commitInput, buildErr := BuildSynchronousRememberCommitInput(SynchronousRememberCommitRequest{
		TeamID: input.TeamID, OwnerProfileID: input.OwnerProfileID, IngestID: ingestID,
		SpaceID: input.SpaceID, SpaceGeneration: input.SpaceGeneration, IdempotencyKey: input.IdempotencyKey,
		RequestHash:   input.RequestHash,
		SourceSummary: input.SourceSummary, Metadata: input.Metadata, Evidence: rememberEvidenceInputsForCommit(input, snapshot), Assessment: prepared,
		Duration: time.Since(started),
	})
	commitInput.StartedAt = started
	commitInput.SubmittedItems = input.SubmittedItems
	if buildErr != nil {
		if p.isRememberStaleInput(buildErr) {
			return fail(newRememberStaleInputError(buildErr), "assessment")
		}
		return fail(buildErr, "assessment")
	}
	if input.SecurityRejected || rememberAssessmentSecurityRejected(prepared) {
		input.AssessorSecurityRejected = true
		return fail(AssessmentSecurityRejectionFailure(prepared), "assessment")
	}
	embeddingStarted = time.Now()
	embeddingCtx, embeddingCancel := ContextForPhase(ctx, RememberPhaseEmbedding)
	embeddingCtx = requestctx.WithProgressOperation(embeddingCtx, "embedding")
	defer embeddingCancel()
	ReportProgress(embeddingCtx, ProgressPreparingSearch)
	plan, err := p.ledger.PlanRememberEmbeddings(embeddingCtx, commitInput)
	if err != nil {
		p.observeRememberPhase(ctx, input, ingestID, "embedding", err, embeddingStarted, nil)
		return fail(&rememberEmbeddingPlanFailure{cause: err}, "embedding")
	}
	// The duplicate pass has already paid for these exact bytes within this
	// request. Keep both logical associations for Topic and commit processing.
	remaining := plan.Documents
	if len(duplicateDocuments) > 0 && duplicatePlan.EmbeddingContractID == plan.EmbeddingContractID &&
		duplicatePlan.EmbeddingDimensions == plan.EmbeddingDimensions && duplicatePlan.EmbeddingModel == plan.EmbeddingModel &&
		duplicatePlan.SearchIndexGenerationID == plan.SearchIndexGenerationID && duplicatePlan.IndexGeneration == plan.IndexGeneration {
		embedded := make(map[string]string, len(duplicateDocuments))
		for _, d := range duplicateDocuments {
			embedded[d.DocumentHash] = d.DocumentText
		}
		remaining = make([]repository.SearchDocumentForEmbedding, 0, len(plan.Documents))
		for _, d := range plan.Documents {
			if text, ok := embedded[d.DocumentHash]; ok && text == d.DocumentText {
				continue
			}
			remaining = append(remaining, d)
		}
	}
	plannedEmbeddings, err := p.embedSearchDocumentBatch(
		embeddingCtx,
		input.TeamID,
		input.OwnerProfileID,
		semanticwrite.Fence{Model: plan.EmbeddingModel, Dimensions: plan.EmbeddingDimensions, EmbeddingContractID: plan.EmbeddingContractID, SearchGenerationID: plan.SearchIndexGenerationID, SearchGenerationVersion: int64(plan.IndexGeneration)},
		remaining,
	)
	p.observeRememberPhase(ctx, input, ingestID, "embedding", err, embeddingStarted, nil)
	if err != nil {
		return fail(err, "embedding")
	}
	inlineEmbeddings := inlineEmbeddingResultsFromDocuments(plannedEmbeddings, plan)
	inlineEmbeddings = mergeInlineEmbeddingResults(duplicateEmbeddings, inlineEmbeddings)
	documents := append(append([]repository.SearchDocumentForEmbedding{}, duplicatePlan.Documents...), plan.Documents...)
	if err := p.prepareTopics(ctx, input.SpaceKind, &commitInput, snapshot.DuplicateCandidates, documents, inlineEmbeddings, plan, decisionSnapshot); err != nil {
		return fail(err, "assessment")
	}
	return &preparedRemember{Commit: commitInput, Embeddings: inlineEmbeddings, AssessorTurns: assessorTurns}, nil
}

func (p *rememberSynchronousProcessor) PrepareSession(ctx context.Context, req session.PrepareInput) (*session.Prepared, error) {
	if p == nil || p.ledger == nil {
		return nil, errors.New("session: preparation dependencies are required")
	}
	started := time.Now()
	invocationID := uuid.NewString()
	ctx = requestctx.WithRememberInvocationIDSink(ctx)
	requestctx.SetRememberInvocationID(ctx, invocationID)
	input := RememberProcessRequest{
		SpaceKind:           domain.MemorySpacePrivate,
		InvocationStartedAt: started, TeamID: req.Scope.TeamID, OwnerProfileID: req.Scope.OwnerProfileID,
		SpaceID: req.Scope.SpaceID, SpaceGeneration: req.Scope.SpaceGeneration,
		IdempotencyKey: "session:" + req.SubmissionID, RequestHash: req.RequestHash,
		SourceSummary: "private session user events", Metadata: req.Metadata, Evidence: req.Evidence,
	}
	snapshot, scope := rememberAssessmentSnapshot(input, req.SubmissionID)
	snapshot.MaxEvidenceItems = session.MaxExcerpts
	prepared, err := p.prepareRemember(ctx, input, snapshot, scope, started, nil)
	if err != nil {
		var failure *rememberPreparationError
		phase := "assessment"
		if errors.As(err, &failure) {
			phase = failure.Phase
		}
		code := rememberFailureCode(phase, err)
		p.logRememberFailure(ctx, input, req.SubmissionID, started, phase, string(code), rememberProcessCorrelationID(input.Metadata), SynchronousAssessmentProviderTurns(err), err)
		p.logRememberInvocation(ctx, input, repository.RememberInvocationDiagnosticInput{
			InvocationID: invocationID, CanonicalAttemptID: req.SubmissionID, ErrorCode: string(code), Retryable: StatusError(code).Retryable,
			Outcome: rememberInvocationMetricOutcome("execution", err, nil), Duration: time.Since(started),
		}, "execution", phase, err, nil)
		return nil, &session.ProcessingError{Code: string(code), Cause: err}
	}
	return &session.Prepared{Commit: prepared.Commit, Embeddings: prepared.Embeddings}, nil
}

var _ session.Preparer = (*rememberSynchronousProcessor)(nil)
