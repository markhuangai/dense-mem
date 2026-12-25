package search

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/assessor"
	embeddingcontract "github.com/markhuangai/dense-mem/internal/embedding/contract"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/markhuangai/dense-mem/internal/service/generation"
	"github.com/markhuangai/dense-mem/internal/service/semanticwrite"
)

type HeadingMaintenance struct {
	CacheSettings modelprovider.PromptCacheSource
	Protector     observability.DiagnosticProtector
	Repository    knowledge.HeadingRepository
	Transport     modelprovider.StructuredTransport
	Limits        assessor.SemanticAssessmentLimits
	Executor      *semanticwrite.Executor
	Logger        *slog.Logger
}

func (s HeadingMaintenance) Start(ctx context.Context) {
	for ctx.Err() == nil {
		runID := uuid.NewString()
		pass, cancel := context.WithTimeout(observability.WithExchangeScope(ctx, observability.ExchangeScope{RunID: runID}), 5*time.Minute)
		s.Logger.InfoContext(pass, "heading_pass_started", "run_id", runID, "limit", 20)
		n, more, err := s.Repository.WithHeadingPass(pass, s.Limits.ProviderModel, s.prepare)
		cancel()
		wait := time.Minute
		if err != nil {
			s.Logger.WarnContext(ctx, "heading_pass_failed", "run_id", runID, "selected", n, "reason", "reservation_or_storage")
		} else {
			s.Logger.InfoContext(ctx, "heading_pass_completed", "run_id", runID, "selected", n)
			if more {
				wait = time.Second
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
func (s HeadingMaintenance) prepare(ctx context.Context, w knowledge.HeadingWork, item knowledge.HeadingItem) (err error) {
	ctx = modelprovider.FreezePromptCache(ctx, s.CacheSettings)
	ctx = observability.WithMetricIdentity(ctx, item.TeamID, item.OwnerID)
	ctx = modelprovider.WithAdmissionPayloadProtection(ctx)
	deadline, _ := ctx.Deadline()
	logger := s.Logger.With("lease", item.RunID, "owner_id", item.OwnerID, "attempt", item.Attempts, "deadline", deadline, "lag_ms", time.Since(item.CreatedAt).Milliseconds(), "original_hash", item.Hash, "team_id", item.TeamID, "space_id", item.SpaceID, "generation", item.Generation, "item_id", item.ID, "decision_id", item.DecisionID, "policy", knowledge.HeadingPolicy)
	defer func() {
		if err != nil {
			var httpErr *embeddingcontract.ProviderHTTPError
			if errors.Is(err, modelprovider.ErrCreditBalanceExhausted) || (errors.As(err, &httpErr) && httpErr.Status == 429 && httpErr.Code == "credit_balance_exhausted") {
				err = errors.Join(knowledge.ErrHeadingCreditsExhausted, err)
				logger.ErrorContext(ctx, "heading_credit_balance_exhausted", "reason", knowledge.HeadingFailureReason(err), "remedy", "restore credits and arrange administrative recovery")
			} else if item.Attempts >= 5 {
				logger.ErrorContext(ctx, "heading_retry_exhausted", "reason", knowledge.HeadingFailureReason(err), "remedy", "check provider and source availability")
			}
			logger.WarnContext(ctx, "heading_preparation_failed", "reason", knowledge.HeadingFailureReason(err))
		}
	}()
	if s.Logger.Enabled(ctx, slog.LevelDebug) {
		data, e := json.Marshal(item)
		if e != nil {
			return e
		}
		observability.LogDiagnosticBody(ctx, logger, s.Protector, "heading_source", data, modelprovider.MaxProviderDiagnosticBodyBytes)
	}
	if item.Decision.Kind == "" {
		decision, err := s.decide(ctx, w, item)
		if err != nil {
			return errors.Join(knowledge.ErrHeadingAssessment, err)
		}
		if err := w.Checkpoint(ctx, item, decision); err != nil {
			return err
		}
		item.Decision = decision
	}
	c := item.Contract
	plan := semanticwrite.Plan{Timeout: 10 * time.Second, Fence: semanticwrite.Fence{Model: c.EmbeddingModel, Dimensions: c.EmbeddingDimensions, EmbeddingContractID: c.EmbeddingContractID, SearchGenerationID: c.SearchIndexGenerationID, SearchGenerationVersion: int64(c.IndexGeneration)}}
	seen := map[string]bool{}
	for _, part := range item.Parts {
		text, ok := item.Decision.Render(part.Index, part.Body)
		if !ok || part.Reused {
			logger.DebugContext(ctx, "heading_link_excluded", "partition", part.Index, "reused", part.Reused, "remove", part.CurrentInputHash != "", "kind", item.Decision.Kind, "reason", "ineligible_or_ambiguous")

			continue
		}
		hash := knowledge.HeadingInputHash(text)
		logger.DebugContext(ctx, "heading_link_planned", "partition", part.Index, "occurrence", part.OccurrenceID, "fragment", part.FragmentID, "version", part.Version, "document_hash", part.DocumentHash, "observed_hash", part.CurrentInputHash, "intended_hash", hash, "reused", seen[hash] || hash == part.CurrentInputHash)
		if hash == part.CurrentInputHash || seen[hash] {
			continue
		}
		seen[hash] = true
		plan.Documents = append(plan.Documents, semanticwrite.Document{Hash: hash, Text: text})
	}
	vectors := map[string][]float32{}
	if len(plan.Documents) > 0 {
		if err := w.Check(ctx, item); err != nil {
			return err
		}
		// The OpenAI transport calls admission once per HTTP dispatch after
		// capacity and request construction, including split batches and retries.
		scope := observability.ExchangeScopeFromContext(ctx)
		scope.OperationID = "heading_embedding"
		ctx = observability.WithExchangeScope(ctx, scope)
		ctx = modelprovider.WithEmbeddingUsage(ctx, func(attempt context.Context, tokens int64) error {
			bounded, cancel := context.WithTimeout(context.WithoutCancel(attempt), 5*time.Second)
			defer cancel()
			return w.Record(bounded, knowledge.HeadingUsage{Input: int(tokens), Unknown: -1})
		})
		retry := false
		ctx = requestctx.WithProgressObserver(ctx, func(_ context.Context, update requestctx.ProgressUpdate) {
			if update.Stage == "provider_retry" {
				retry = true
			}
		})
		ctx = modelprovider.WithAdmissionCallback(ctx, func(attempt context.Context) error {
			if err := w.Check(attempt, item); err != nil {
				return err
			}
			u := knowledge.HeadingUsage{Embeddings: 1, Unknown: 1}
			if retry {
				u.Retries = 1
				retry = false
			}
			return w.Record(attempt, u)
		})
		if logger.Enabled(ctx, slog.LevelDebug) {
			raw, e := json.Marshal(plan.Documents)
			if e != nil {
				return e
			}
			observability.LogDiagnosticBody(ctx, logger, s.Protector, "heading_embedding_inputs", raw, modelprovider.MaxProviderDiagnosticBodyBytes)
		}
		result, err := s.Executor.Execute(ctx, plan)
		if err != nil {
			return errors.Join(knowledge.ErrHeadingEmbedding, err)
		}
		for _, embedding := range result.Embeddings {
			vectors[embedding.DocumentHash] = embedding.Vector
		}
	}
	logger.DebugContext(ctx, "heading_publication", "kind", item.Decision.Kind, "model", item.Decision.Model, "new_vectors", len(vectors), "contract", c.EmbeddingContractID)
	err = w.Publish(ctx, item, vectors)
	if err != nil {
		logger.WarnContext(ctx, "heading_publication_discarded", "reason", knowledge.HeadingFailureReason(err))
		return err
	}
	logger.DebugContext(ctx, "heading_publication_committed", "vectors", len(vectors))
	return nil
}
func (s HeadingMaintenance) decide(ctx context.Context, w knowledge.HeadingWork, item knowledge.HeadingItem) (knowledge.Heading, error) {
	parts := make([]string, len(item.Parts))
	for i, p := range item.Parts {
		parts[i] = p.Body
	}
	// One exchange is bound to one checked, leased item. Only the server
	// knows its identity, including during complete-response regeneration.
	body, err := json.Marshal(map[string][]string{"passages": parts})
	if err != nil {
		return knowledge.Heading{}, err
	}
	limits := s.Limits
	req := modelprovider.StructuredRequest{Model: limits.ProviderModel, SchemaName: "remember_heading_v2", Schema: assessor.HistoricalHeadingSchema(), Temperature: modelprovider.StructuredTemperature(limits.ProviderTemperatureDisabled), MaxInputTokens: limits.MaxInputTokens, MaxOutputTokens: min(1024, limits.MaxOutputTokens),
		Messages: []modelprovider.Message{{Role: "system", Content: assessor.HeadingPrompt + " The ordered passages are final. Return only the heading object inside the required response."}, {Role: "user", Content: string(body)}}}
	if raw, e := json.Marshal(req); e == nil {
		observability.LogDiagnosticBody(ctx, s.Logger, s.Protector, "heading_request", raw, modelprovider.MaxProviderDiagnosticBodyBytes, slog.String("item_id", item.ID))
	}
	dispatches := 0
	ctx = modelprovider.WithAdmissionCallback(ctx, func(attempt context.Context) error {
		if err := w.Check(attempt, item); err != nil {
			return err
		}
		u := knowledge.HeadingUsage{Assessments: 1, Unknown: 1}
		if dispatches > 0 {
			u.Retries = 1
		}
		if err := w.Record(attempt, u); err != nil {
			return err
		}
		dispatches++
		return nil
	})
	result, err := (generation.Service[knowledge.Heading]{Transport: s.Transport, Logger: s.Logger}).Run(ctx, generation.Task[knowledge.Heading]{
		ID: item.DecisionID, Capability: "remember_heading", Tokenizer: limits.Tokenizer, Request: req, RepairTokenReserve: req.MaxOutputTokens + 4096,
		Correction:    "Return a complete replacement for this item.",
		BeforeAttempt: func(ctx context.Context, _, _ int) (context.Context, error) { return ctx, w.Check(ctx, item) },
		Observe: func(c context.Context, a generation.Attempt) {
			s.Logger.DebugContext(c, "heading_attempt", "item_id", item.ID, "decision_id", item.DecisionID, "lease", item.RunID, "schema", req.SchemaName, "model", req.Model, "invalid_response", a.Validation != nil, "exchange_id", a.ExchangeID, "attempt", a.Number, "input_tokens", a.EffectiveInputTokens(), "output_tokens", a.OutputTokens, "usage_reported", a.Provider.PromptTokens > 0)

		},
		Validate: func(c context.Context, raw []byte) (knowledge.Heading, error) {
			observability.LogDiagnosticBody(c, s.Logger, s.Protector, "heading_response", raw, modelprovider.MaxProviderDiagnosticBodyBytes, slog.String("exchange_id", observability.ExchangeScopeFromContext(c).ExchangeID), slog.String("item_id", item.ID))
			fields, issues := jsonstrict.ValidateResponseObject(raw, "", []string{"heading"}, nil, nil)
			if len(issues) == 0 {
				_, issues = jsonstrict.ValidateResponseObject(fields["heading"], "heading", []string{"kind", "text"}, nil, nil)
			}
			var choice assessor.HeadingChoice
			if len(issues) == 0 && json.Unmarshal(fields["heading"], &choice) == nil {
				h, err := choice.Resolve(item.Original, item.Parts[0].End, len(item.Parts) > 1)
				if err == nil {
					h.Model = req.Model
					return h, nil
				}
			}
			return knowledge.Heading{}, &jsonstrict.ValidationError{Stage: "remember_heading", Errors: []jsonstrict.Issue{{Field: "heading", Code: "invalid", Message: "Return only a supported heading or explicit skip, with kind and text."}}}
		},
	})
	usage := knowledge.HeadingUsage{}
	for _, a := range result.Attempts {
		usage.Input += a.Provider.PromptTokens
		usage.Output += a.Provider.CompletionTokens
		if a.Provider.PromptTokens > 0 && a.Provider.CompletionTokens > 0 && -usage.Unknown < dispatches {
			usage.Unknown--
		}
	}
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return result.Value, errors.Join(err, w.Record(recordCtx, usage))
}

func (s HeadingMaintenance) Run(ctx context.Context) (int, error) {
	n, _, err := s.Repository.WithHeadingPass(ctx, s.Limits.ProviderModel, s.prepare)
	return n, err
}
