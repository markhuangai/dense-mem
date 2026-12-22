// Package onboarding owns the explicit, non-writing Control compatibility test.
package onboarding

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/assessor"
	embedding "github.com/markhuangai/dense-mem/internal/embedding/contract"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
	"github.com/markhuangai/dense-mem/internal/service/generation"
	"github.com/markhuangai/dense-mem/internal/service/semanticwrite"
)

const syntheticText = "Dense-Mem diagnostic sample. The sample notebook is green."

type Probe struct {
	CacheSettings     modelprovider.PromptCacheSource
	Structured        modelprovider.StructuredTransport
	Embedding         *semanticwrite.Executor
	ActiveSearch      func(context.Context) (*search.ActiveSearchContract, error)
	Limits            assessor.SemanticAssessmentLimits
	StructuredTimeout time.Duration
	EmbeddingTimeout  time.Duration
	Logger            *slog.Logger
}

type ProbeResult struct {
	RunID       string      `json:"run_id"`
	CompletedAt time.Time   `json:"completed_at"`
	Steps       []ProbeStep `json:"steps"`
}

type ProbeStep struct {
	ID         string `json:"id"`
	State      string `json:"state"`
	Reason     string `json:"reason"`
	NextAction string `json:"next_action"`
	Attempts   int    `json:"attempts"`
}

func (p *Probe) Run(ctx context.Context) (result ProbeResult) {
	ctx = modelprovider.FreezePromptCache(ctx, p.CacheSettings)
	start := time.Now()
	runID := uuid.NewString()
	ctx, cancel := context.WithTimeout(ctx, 2*p.StructuredTimeout+p.EmbeddingTimeout)
	defer cancel()
	scope := observability.ExchangeScope{RunID: runID, OperationID: runID}
	ctx = observability.WithExchangeScope(ctx, scope)
	result = ProbeResult{RunID: runID, Steps: []ProbeStep{
		{ID: "structured_chat_and_security", State: "untested", Reason: "stage_not_reached", NextAction: "Resolve the earlier failure and run a new test."},
		{ID: "semantic_assessment", State: "untested", Reason: "stage_not_reached", NextAction: "Resolve the earlier failure and run a new test."},
		{ID: "embedding", State: "untested", Reason: "stage_not_reached", NextAction: "Resolve the earlier failure and run a new test."},
	}}
	p.log(ctx, slog.LevelInfo, "onboarding.probe.started", "model", p.Limits.ProviderModel, "policy", generation.RepairPolicyRevision, "partition_policy", knowledge.RememberPartitionPolicyVersion, "structured_timeout_ms", p.StructuredTimeout.Milliseconds(), "embedding_timeout_ms", p.EmbeddingTimeout.Milliseconds())
	var failed *ProbeStep
	last := "none"
	defer func() {
		result.CompletedAt = time.Now().UTC()
		if failed != nil {
			p.log(ctx, slog.LevelError, "onboarding.probe.failed", "step", failed.ID, "reason", failed.Reason, "next_action", failed.NextAction, "last_completed_step", last, "attempts", failed.Attempts, "elapsed_ms", time.Since(start).Milliseconds())
		} else {
			p.log(ctx, slog.LevelInfo, "onboarding.probe.completed", "last_completed_step", last, "outcome", "verified", "elapsed_ms", time.Since(start).Milliseconds())
		}
	}()
	run := func(i int, fn func(context.Context) (int, error)) bool {
		stageTimeout := p.StructuredTimeout
		if i == 2 {
			stageTimeout = p.EmbeddingTimeout
		}
		sctx, stop := context.WithTimeout(ctx, stageTimeout)
		defer stop()
		step := &result.Steps[i]
		stageStarted := time.Now()
		var err error
		if sctx.Err() != nil {
			err = sctx.Err()
		} else {
			step.Attempts, err = fn(sctx)
			if sctx.Err() != nil {
				err = sctx.Err()
			}
		}
		if err != nil {
			step.State, step.Reason, step.NextAction = "failed", probeFailure(err), "Check the indicated provider settings and private operator logs, then retest explicitly."
			failed = step
		} else {
			step.State, step.Reason, step.NextAction = "verified", "validated", "Continue to the next checklist step."
			last = step.ID
		}
		p.log(sctx, slog.LevelDebug, "onboarding.probe.stage", "step", step.ID, "reason", step.Reason, "attempts", step.Attempts, "elapsed_ms", time.Since(stageStarted).Milliseconds())
		return err == nil
	}
	if run(0, p.partition) && run(1, p.assessment) {
		run(2, p.embed)
	}
	return result
}

func (p *Probe) partition(ctx context.Context) (int, error) {
	if p.Structured == nil || p.Limits.ProviderModel == "" {
		return 0, errProbeConfiguration
	}
	id := "onboarding-partition:" + uuid.NewString()
	request := assessor.PreparePartitionRequest(id, []string{syntheticText}, true)
	payload, err := json.Marshal(request)
	if err != nil {
		return 0, errProbeConfiguration
	}
	limits := p.Limits
	limits.ExplicitCache = modelprovider.StructuredCache(ctx, p.Structured, limits.ProviderModel).Mode == "explicit"
	output := min(limits.MaxOutputTokens, 8192)
	service := generation.Service[[][][2]int]{Transport: p.Structured, Logger: p.Logger}
	ctx, attempts := countAdmissions(ctx)
	_, err = service.Run(ctx, generation.Task[[][][2]int]{
		ID: id, Capability: "onboarding_partition", Tokenizer: limits.Tokenizer, RepairTokenReserve: output + 4096,
		Correction: "Return one complete replacement for the unchanged request.",
		Request: modelprovider.StructuredRequest{
			Model: limits.ProviderModel, SchemaName: assessor.PartitionSchemaName, Schema: assessor.PartitionResponseSchema(true),
			Messages:       []modelprovider.Message{{Role: "system", Content: assessor.PartitionSecurityPrompt + assessor.PartitionPrompt}, {Role: "user", Content: string(payload)}},
			Temperature:    modelprovider.StructuredTemperature(limits.ProviderTemperatureDisabled),
			MaxInputTokens: limits.MaxInputTokens, MaxOutputTokens: output, RequireCompleteChoice: true,
		},
		Validate: func(_ context.Context, raw []byte) ([][][2]int, error) {
			spans, err := assessor.ValidatePartitionResponse(request, raw)
			var denied *assessor.PartitionSecurityRejection
			if errors.As(err, &denied) {
				return nil, err
			}
			if err != nil {
				return nil, &jsonstrict.ValidationError{Stage: "partition_response", Errors: []jsonstrict.Issue{{Field: "partition", Code: "invalid", Message: err.Error()}}}
			}
			return spans, nil
		},
	})
	return *attempts, err
}

func (p *Probe) assessment(ctx context.Context) (int, error) {
	limits := p.Limits
	limits.ExplicitCache = modelprovider.StructuredCache(ctx, p.Structured, limits.ProviderModel).Mode == "explicit"
	id := "onboarding-assessment:" + uuid.NewString()
	// Contract-only IDs are never authenticated actors or durable identifiers.
	request, issues := assessor.PrepareSemanticAssessmentRequest(assessor.SemanticAssessmentRequest{
		RequestID: id, TeamID: "synthetic-onboarding", Evidence: []assessor.SemanticReviewEvidence{{EvidenceID: "synthetic-sample", Content: syntheticText}},
	}, limits)
	if len(issues) > 0 {
		return 0, errProbeConfiguration
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return 0, errProbeConfiguration
	}
	service := generation.Service[assessor.SemanticAssessmentResponse]{Transport: p.Structured, Logger: p.Logger}
	ctx, attempts := countAdmissions(ctx)
	result, err := service.Run(ctx, generation.Task[assessor.SemanticAssessmentResponse]{
		ID: id, Capability: "onboarding_assessment", Tokenizer: limits.Tokenizer,
		Correction: "Return one complete replacement for the unchanged request. " + assessor.SemanticAssessmentGenerationInstruction(request),
		Request: modelprovider.StructuredRequest{
			Model: limits.ProviderModel, SchemaName: assessor.SemanticAssessmentSchemaName, Schema: assessor.SemanticAssessmentGenerationSchema(request, limits),
			Messages:       []modelprovider.Message{{Role: "system", Content: assessor.SemanticAssessmentPromptForGeneration(request)}, {Role: "user", Content: string(payload)}},
			Temperature:    modelprovider.StructuredTemperature(limits.ProviderTemperatureDisabled),
			MaxInputTokens: limits.MaxInputTokens, MaxOutputTokens: limits.MaxOutputTokens, RequireCompleteChoice: true,
		},
		Validate: func(_ context.Context, raw []byte) (assessor.SemanticAssessmentResponse, error) {
			reply, err := assessor.DecodeSemanticAssessmentGeneration(raw, request, limits)
			if err != nil {
				return reply, &jsonstrict.ValidationError{Stage: "response_json", Errors: []jsonstrict.Issue{jsonstrict.ResponseJSONValidationError(err, "")}}
			}
			validated, issues := assessor.PrepareSemanticAssessmentResponse(request, reply, limits)
			if len(issues) > 0 {
				return validated, &jsonstrict.ValidationError{Stage: "response_contract", Errors: issues}
			}
			return validated, nil
		},
	})
	// Validation guarantees one decision for the fixed sample. A valid rejection is not a repairable reply.
	if err == nil && result.Value.EvidenceSecurityResults[0].Decision == "reject" {
		return *attempts, errProbeSemanticRejection
	}
	return *attempts, err
}

func (p *Probe) embed(ctx context.Context) (int, error) {
	if p.ActiveSearch == nil || p.Embedding == nil {
		return 0, errProbeConfiguration
	}
	active, err := p.ActiveSearch(ctx)
	if err != nil {
		return 0, errProbeSearchUnavailable
	}
	if active == nil {
		return 0, errProbeConfiguration
	}
	fence := semanticwrite.Fence{Model: active.EmbeddingModel, Dimensions: active.EmbeddingDimensions, EmbeddingContractID: active.EmbeddingContractID, SearchGenerationID: active.SearchIndexGenerationID, SearchGenerationVersion: int64(active.IndexGeneration)}
	scope := observability.ExchangeScopeFromContext(ctx)
	scope.AssessmentID, scope.ExchangeID, scope.Attempt = "onboarding-embedding:"+uuid.NewString(), uuid.NewString(), 1
	ctx = observability.WithExchangeScope(ctx, scope)
	p.log(ctx, slog.LevelDebug, "onboarding.probe.embedding", "configured_dimensions", fence.Dimensions, "embedding_model", fence.Model, "exchange_id", scope.ExchangeID, "attempt", scope.Attempt)
	ctx, attempts := countAdmissions(ctx)
	res, err := p.Embedding.Execute(ctx, semanticwrite.Plan{
		Fence: fence, Timeout: p.EmbeddingTimeout, Documents: []semanticwrite.Document{{Hash: knowledge.EvidenceContentHash(syntheticText), Text: syntheticText}},
	})
	if err == nil && len(res.Embeddings) != 1 {
		err = semanticwrite.ErrProviderResponseInvalid
	}
	if err == nil {
		p.log(ctx, slog.LevelDebug, "onboarding.probe.embedding_validated", "observed_dimensions", len(res.Embeddings[0].Vector), "exchange_id", scope.ExchangeID, "attempt", scope.Attempt)
	}
	return *attempts, err
}

// Count dispatched transport attempts, not requests that timed out waiting
// for the shared provider gate.
func countAdmissions(ctx context.Context) (context.Context, *int) {
	attempts := 0
	return modelprovider.WithAdmissionCallback(ctx, func(context.Context) error {
		attempts++
		return nil
	}), &attempts
}

var (
	errProbeConfiguration     = errors.New("onboarding probe configuration mismatch")
	errProbeSemanticRejection = errors.New("onboarding semantic assessment rejected the sample")
	errProbeSearchUnavailable = errors.New("onboarding probe search contract unavailable")
)

func probeFailure(err error) string {
	var verification *modelprovider.ProviderError
	var invalid *modelprovider.MalformedResponseError
	var rejected *assessor.PartitionSecurityRejection
	var embedErr *semanticwrite.ExecutionError
	if errors.As(err, &embedErr) && embedErr.Reason == semanticwrite.ReasonContractMismatch {
		return "configuration_mismatch"
	}
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, modelprovider.ErrVerifierTimeout), errors.Is(err, semanticwrite.ErrProviderTimeout):
		return "timeout"
	case errors.Is(err, modelprovider.ErrVerifierRateLimit), errors.Is(err, embedding.ErrEmbeddingRateLimit):
		return "rate_limited"
	case errors.Is(err, errProbeConfiguration), errors.Is(err, semanticwrite.ErrInvalidPlan):
		return "configuration_mismatch"
	case errors.Is(err, errProbeSearchUnavailable):
		return "search_contract_unavailable"
	case errors.Is(err, semanticwrite.ErrProviderResponseInvalid):
		return "embedding_response_invalid"
	case errors.As(err, &rejected), errors.Is(err, errProbeSemanticRejection):
		return "synthetic_security_rejected"
	case errors.As(err, &invalid):
		switch invalid.FailureClass {
		case "input_budget":
			return "configuration_mismatch"
		case "malformed_exhausted":
			return "invalid_after_repair"
		default:
			return "malformed_or_incomplete"
		}
	case errors.As(err, &verification):
		if verification.StatusCode == 401 || verification.StatusCode == 403 {
			return "authentication_or_permission"
		}
		switch verification.FailureClass {
		case modelprovider.ProviderFailureClassProtocol, "refusal", "output_budget":
			// The structured transport has already rejected the choice. A
			// reachable provider that did not complete the task is not an outage.
			return "malformed_or_incomplete"
		case modelprovider.ProviderFailureClassRequestInvalid:
			return "configuration_mismatch"
		}
	}
	switch embedding.ClassifyFailure(err).StatusCode {
	case 401, 403:
		return "authentication_or_permission"
	case 429:
		return "rate_limited"
	}
	return "provider_unavailable"
}

func (p *Probe) log(ctx context.Context, level slog.Level, event string, fields ...any) {
	if p.Logger == nil || !p.Logger.Enabled(ctx, level) {
		return
	}
	scope := observability.ExchangeScopeFromContext(ctx)
	attrs := []any{"event", event, "run_id", scope.RunID, "operation_id", scope.OperationID}
	p.Logger.Log(ctx, level, event, append(attrs, fields...)...)
}
