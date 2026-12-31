package recall

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	embeddingcontract "github.com/markhuangai/dense-mem/internal/embedding/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	searchcontract "github.com/markhuangai/dense-mem/internal/search/contract"
)

const (
	defaultRecallResultLimit = 10
	maxRecallResultLimit     = 50
)

var ErrRecallAuthContext = errors.New("recall: authenticated actor context is required")
var ErrInvalidInput = recallcontract.ErrInvalidInput
var ErrTopicUnavailable = recallcontract.ErrTopicUnavailable

type RecallService = recallcontract.Service
type RecallSearchRepository = recallcontract.SearchRepository
type TopicMaintenanceConfigProvider interface {
	TopicMaintenanceRuntimeConfig(context.Context) (domain.TopicMaintenanceConfig, error)
}
type RecallDependencies struct {
	Hop                    HopConfig
	EvaluationProfile      recallcontract.EvaluationProfile
	ExpansionEnabled       bool
	DisableQueryEmbedding  bool
	Decisions              modelprovider.DecisionProvider
	DecisionSettings       modelprovider.DecisionSettings
	Logger                 observability.LogProvider
	DiagnosticProtector    observability.DiagnosticProtector
	Search                 RecallSearchRepository
	Provider               embeddingcontract.EmbeddingProviderInterface
	TopicMaintenanceConfig TopicMaintenanceConfigProvider
	Metrics                observability.DiscoverabilityMetrics
}
type recallService struct {
	hop                    HopConfig
	profile                recallcontract.EvaluationProfile
	expansionEnabled       bool
	disableQueryEmbedding  bool
	decisions              modelprovider.DecisionProvider
	decisionSettings       modelprovider.DecisionSettings
	logger                 observability.LogProvider
	diagnosticProtector    observability.DiagnosticProtector
	search                 RecallSearchRepository
	retrieval              *Retrieval
	provider               embeddingcontract.EmbeddingProviderInterface
	topicMaintenanceConfig TopicMaintenanceConfigProvider
	metrics                observability.DiscoverabilityMetrics
}

func NewRecallService(deps RecallDependencies) RecallService {
	if deps.Hop.EvaluationExpected != nil {
		expected := *deps.Hop.EvaluationExpected
		deps.Hop.EvaluationExpected = &expected
	}
	metrics := deps.Metrics
	if metrics == nil {
		metrics = observability.NoopDiscoverabilityMetrics()
	}
	return &recallService{hop: deps.Hop, profile: deps.EvaluationProfile, expansionEnabled: deps.ExpansionEnabled, disableQueryEmbedding: deps.DisableQueryEmbedding, decisions: deps.Decisions, decisionSettings: deps.DecisionSettings, logger: deps.Logger, diagnosticProtector: deps.DiagnosticProtector, search: deps.Search,
		retrieval: &Retrieval{repository: deps.Search, decisions: deps.Decisions, logger: deps.Logger, protector: deps.DiagnosticProtector}, provider: deps.Provider, topicMaintenanceConfig: deps.TopicMaintenanceConfig, metrics: metrics}
}

type RecallRequest = recallcontract.Request
type recallExecutionRequest struct {
	RecallRequest
	recallContract             *searchcontract.ActiveSearchContract
	recallEmbedding            []float32
	recallEmbeddingDegradation *RecallDegradationResult
	recallEmbeddingReady       bool
	prepared                   map[string]preparedBranch
	textPlan                   recallcontract.TextPlan
	organizationReady          bool
	organizationEnabled        bool
	organizationConfigDegraded bool
}

type RecallResult = recallcontract.RecallResult
type RecallResultItem = recallcontract.RecallResultItem
type RelatedTopic = recallcontract.RelatedTopic
type RecallConflictSummary = recallcontract.RecallConflictSummary
type RecallDegradationResult = recallcontract.RecallDegradationResult
type RecallSearchStates = recallcontract.RecallSearchStates

func (s *recallService) Recall(ctx context.Context, req RecallRequest) (returned *RecallResult, failure error) {
	var hop *hopRun
	requestctx.ReportProgress(ctx, requestctx.ProgressUpdate{Stage: "validating_input"})
	if err := validateRecallRequest(req); err != nil {
		return nil, fmt.Errorf("%w: %v", recallcontract.ErrInvalidInput, err)
	}
	req = normalizeRecallRequest(req)
	ctx = observability.WithReadPerformance(ctx, s.metrics)
	if s.logger != nil {
		var timings *observability.ReadTimings
		ctx, timings = observability.WithReadTimings(ctx)
		start := time.Now()
		defer func() {
			s.logTopics(ctx, slog.LevelDebug, "recall_timing", []observability.LogAttr{{Key: "stages_us", Value: timings.Durations()},
				observability.Int("statements", timings.Statements()), observability.Int("elapsed_us", int(time.Since(start).Microseconds()))})
		}()
	}
	actor, ok := requestctx.ActorFromContext(ctx)
	if !ok || actor.TeamID == uuid.Nil || actor.OwnerID == uuid.Nil {
		return nil, ErrRecallAuthContext
	}
	_, delegated := actor.DelegatedSpace()
	var admissionFailure atomic.Pointer[error]
	if delegated {
		if err := requestctx.RecheckDelegatedRead(ctx); err != nil {
			return nil, err
		}
		prior := modelprovider.AdmissionCallbackFromContext(ctx)
		ctx = modelprovider.WithAdmissionCallback(modelprovider.WithAdmissionPayloadProtection(ctx), func(attempt context.Context) error {
			if failed := admissionFailure.Load(); failed != nil {
				return *failed
			}
			var err error
			if prior != nil {
				err = prior(attempt)
			}
			if err == nil {
				err = requestctx.RecheckDelegatedRead(attempt)
			}
			// Provider wrappers may translate errors into optional degradation. Keep
			// the original authorization error, including a transient lookup failure.
			if errors.Is(err, requestctx.ErrRecallReadRecheck) {
				admissionFailure.CompareAndSwap(nil, &err)
			}
			return err
		})
	}
	// Freeze the operator setting once, after request and actor validation and
	// before decision configuration, retrieval, or provider work.
	cache := modelprovider.CachePolicy(ctx)
	enabled, policyDegradation, err := s.hopPolicy(ctx, &cache)
	ctx = modelprovider.WithPromptCache(ctx, cache)
	if err != nil {
		return nil, err
	}
	if enabled {
		started := time.Now()
		defer func() {
			// Requests rejected before starting Recall retain their existing telemetry.
			if hop == nil {
				return
			}
			outcome, resultCount := "error", 0
			if failure == nil && returned != nil {
				outcome, resultCount = "ok", len(returned.Results)
			}
			observability.RecordRecall(ctx, s.metrics, float64(time.Since(started).Microseconds())/1000, resultCount, outcome)
		}()
	}
	requestctx.ReportProgress(ctx, requestctx.ProgressUpdate{Stage: "recall_policy"})
	decisionTiming := observability.StartMCPStage(ctx, "decision_policy")
	ctx, degradation, err := s.decisionContext(ctx)
	if degradation != nil && err == nil {
		decisionTiming.End("degraded")
	} else {
		decisionTiming.Finish(err)
	}
	if err != nil {
		return nil, err
	}
	if enabled {
		ctx, hop = beginHop(ctx, actor, req)
		defer func() {
			if failure != nil || returned == nil {
				reason, disposition := hopRequiredFailure(ctx, failure)
				s.logTopics(ctx, slog.LevelError, "recall_hop_failed", append(hop.summary(reason), observability.String("disposition", disposition)))
				return
			}
			spaces := hop.existingSpaces()
			if hop.fresh != nil {
				spaces = hop.fresh.spaces
				s.logHopDiscards(ctx, hop, hop.fresh)
			}
			s.logHopRanking(ctx, hop, "final", hop.stop, returned, spaces, hop.fresh)
			if hop.degradation != "" {
				s.logTopics(ctx, slog.LevelWarn, "recall_hop_degraded", hop.summary(hop.degradation))
			}
			s.logTopics(ctx, slog.LevelInfo, "recall_hop_finished", hop.summary(hop.stop))
		}()
	}
	if delegated {
		// Run before the hop and metric defers so an admission failure cannot
		// be reported as a successful Recall.
		defer func() {
			if failed := admissionFailure.Load(); failed != nil {
				returned, failure = nil, *failed
			}
		}()
	}
	originalCtx := ctx
	if verifier, ok := s.search.(headingVerifier); ok {
		ctx = context.WithValue(ctx, headingKey{}, &headingReads{verifier: verifier})
	}
	initialCtx := ctx
	var initialGuard *hopAdmission
	if hop != nil {
		if e := hop.recheckRequest(ctx); e != nil {
			return nil, e
		}
		initialGuard = &hopAdmission{}
		initialCtx = initialGuard.in(ctx, hop.recheckRequest)
	}
	result, err := s.recallWithExecution(initialCtx, recallExecutionRequest{RecallRequest: req})
	if initialGuard != nil {
		if e := initialGuard.failure(); e != nil {
			if !errors.Is(e, errHeadingChanged) {
				return nil, e
			}
			err = e
		}
	}
	if hop != nil {
		hop.initialTime = time.Since(hop.start)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err == nil && result != nil && degradation != nil {
		result.Degradations = append(result.Degradations, *degradation)
		result.Degradation = &result.Degradations[0]
	}
	if err == nil && result != nil {
		if policyDegradation != nil {
			result.Degradations = append(result.Degradations, *policyDegradation)
			result.Degradation = &result.Degradations[0]
		}
		if hop != nil {
			result, err = s.finishHop(ctx, hop, result)
		}
	}
	if err != nil && !errors.Is(err, errHeadingChanged) {
		return nil, err
	}
	if err == nil && result == nil {
		return nil, nil
	}
	e := checkHeadingReads(ctx)
	if e == nil && errors.Is(err, errHeadingChanged) {
		e = errHeadingChanged
	}
	if e != nil {
		if !errors.Is(e, errHeadingChanged) {
			return nil, e
		}
		// Rebuild the complete initial ranking without a second provider decision
		// or any of the targeted lookups informed by the old subject.
		s.logTopics(ctx, slog.LevelWarn, "recall_heading_recompute", []observability.LogAttr{observability.String("reason", "dependency_changed")})
		reads := ctx.Value(headingKey{}).(*headingReads)
		first := reads.initial
		if first == nil {
			return nil, errHeadingChanged
		}
		retry := context.WithValue(originalCtx, hopTraceKey{}, nil)
		retry = context.WithValue(retry, recallDecisionContextKey{}, nil)
		retry = context.WithValue(retry, headingKey{}, &headingReads{verifier: reads.verifier})
		result, err = s.recallWithExecution(retry, recallExecutionRequest{RecallRequest: req, recallEmbedding: first.input.QueryEmbedding, recallEmbeddingReady: true, recallContract: &first.contract})
		if err != nil {
			return nil, err
		}
		if err = checkHeadingReads(retry); err != nil {
			return nil, err
		}
		result.Degradations = append(result.Degradations, rerankDegradation("evidence", "decision_reranking_stale"))
		result.Degradation = &result.Degradations[0]
	}
	if result != nil {
		if err = s.relatedTopics(ctx, req, result); err != nil {
			return nil, err
		}
		if hop != nil {
			if e := hop.recheckRequest(ctx); e != nil {
				return nil, e
			}
		}
		if delegated {
			if failed := admissionFailure.Load(); failed != nil {
				return nil, *failed
			}
			if err := requestctx.RecheckDelegatedRead(ctx); err != nil {
				return nil, err
			}
		}
		if req.MetadataFilter != nil {
			s.logTopics(ctx, slog.LevelDebug, "recall_metadata_selected", []observability.LogAttr{
				observability.String("recall_id", result.RecallID),
				{Key: "metadata_filter_count", Value: len(req.MetadataFilter)},
				{Key: "evidence_ids", Value: recallResultEvidenceIDs(result.Results)},
			})
		}
		reconcileDecisionSelections(ctx, s.logger, result)
		s.logTopics(ctx, slog.LevelDebug, "recall_selected", []observability.LogAttr{observability.String("recall_id", result.RecallID), observability.String("method", result.RankingMethod), {Key: "evidence_ids", Value: recallResultEvidenceIDs(result.Results)}, observability.Int("degradations", len(result.Degradations))})
		if s.expansionEnabled && req.Query != "" {
			s.logTopics(ctx, slog.LevelDebug, "recall_expansion_selected", []observability.LogAttr{
				observability.String("recall_id", result.RecallID), observability.String("method", result.RankingMethod),
				{Key: "evidence_ids", Value: recallResultEvidenceIDs(result.Results)},
			})
		}
		if hop == nil {
			offReason := "off"
			if policyDegradation != nil {
				offReason = policyDegradation.Code
			}
			s.logTopics(ctx, slog.LevelInfo, "recall_hop_finished", []observability.LogAttr{observability.String("reason", offReason), observability.String("recall_id", result.RecallID), observability.Int("rounds", 0), observability.Int("lookups", 0), observability.Int("attempted_lookups", 0)})
		}
		requestctx.ReportProgress(ctx, requestctx.ProgressUpdate{Stage: "preparing_result"})
	}
	return result, err
}

func (s *recallService) recallWithExecution(ctx context.Context, req recallExecutionRequest) (result *RecallResult, err error) {
	if s.search == nil {
		return nil, errors.New("recall: search repository is required")
	}
	actor, ok := requestctx.ActorFromContext(ctx)
	if !ok || actor.TeamID == uuid.Nil || actor.OwnerID == uuid.Nil {
		return nil, ErrRecallAuthContext
	}
	// The public Recall owns request metrics for the whole hop run.
	if _, hopping := ctx.Value(hopTraceKey{}).(hopTrace); !hopping && !recallBranchMetricsSuppressed(ctx) {
		started := time.Now()
		defer func() {
			outcome := "ok"
			resultCount := 0
			if err != nil {
				outcome = "error"
			}
			if result != nil {
				resultCount = len(result.Results)
			}
			observability.RecordRecall(ctx, s.metrics, float64(time.Since(started).Microseconds())/1000, resultCount, outcome)
		}()
	}
	if !req.organizationReady {
		req.organizationReady = true
		if s.topicMaintenanceConfig != nil {
			config, configErr := s.topicMaintenanceConfig.TopicMaintenanceRuntimeConfig(ctx)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			req.organizationEnabled = configErr == nil && config.Enabled
			req.organizationConfigDegraded = configErr != nil
		}
	}
	if _, selected := recallBranchFromContext(ctx); !selected {
		if s.profile.Relax() {
			req.textPlan = planText(req.Query)
		}
		if reader, ok := s.search.(recallcontract.LexicalRepository); ok && s.canOverlap(req) {
			ctx = requestctx.WithSynchronizedProgress(ctx)
			if err := s.prepareRecall(ctx, actor, &req, reader); err != nil {
				return nil, err
			}
		}
	}
	if _, branchSelected := recallBranchFromContext(ctx); !branchSelected && len(actor.ReadableSpaces()) > 1 {
		return s.recallAcrossSpaces(ctx, req, actor)
	}
	if _, selected := recallBranchFromContext(ctx); !selected && len(actor.ReadableSpaces()) == 1 {
		ctx = context.WithValue(ctx, recallBranchContextKey{}, actor.ReadableSpaces()[0])
	}
	branch, _ := recallBranchFromContext(ctx)
	spaceKind := branchKind(branch)
	teamSharedBranch := spaceKind == string(domain.MemorySpaceTeamShared)
	req.RecallRequest = normalizeRecallRequest(req.RecallRequest)
	contract := req.recallContract
	if contract == nil {
		requestctx.ReportProgress(ctx, requestctx.ProgressUpdate{Stage: "recall_contract"})
		contract, err = s.search.GetActiveSearchContract(ctx)
		if err != nil {
			return nil, err
		}
	}
	degradations := []RecallDegradationResult{}
	if teamSharedBranch && req.organizationConfigDegraded {
		degradations = append(degradations, organizationDegradation("evidence", "ontology_unavailable")...)
	}
	queryEmbedding := append([]float32(nil), req.recallEmbedding...)
	if req.recallEmbeddingReady {
		if req.recallEmbeddingDegradation != nil {
			degradations = append(degradations, *req.recallEmbeddingDegradation)
		}
	} else if req.Query != "" && !s.disableQueryEmbedding {
		embedCtx := observability.WithAIOperation(ctx, observability.AIOperationRecallEmbedding, 1)
		vector, vectorDegradation, readErr := s.queryEmbeddingResult(embedCtx, contract, req.Query)
		if readErr != nil {
			return nil, readErr
		}
		queryEmbedding = vector
		if vectorDegradation != nil {
			degradations = append(degradations, *vectorDegradation)
		}
	}
	// A targeted query contains potentially private Evidence. An admission
	// before the embedding wait is not permission to read or capture results
	// afterward, even when the backend failed and lexical fallback is possible.
	if t, on := ctx.Value(hopTraceKey{}).(hopTrace); on && t.lookup > 0 {
		if e := ctx.Err(); e != nil {
			return nil, e
		}
		if e := modelprovider.NotifyAdmission(ctx); e != nil {
			return nil, e
		}
	}
	early := req.prepared[branchID(branch)]
	if early.err != nil {
		return nil, early.err
	}
	// A fresh lexical read has no prepared data tied to the earlier index generation.
	if len(queryEmbedding) == 0 {
		early.text = nil
		req.recallContract = nil
	}
	recalled, err := s.retrieval.RecallEvidence(ctx, recallcontract.RecallEvidenceInput{
		TextPlan: req.textPlan, PreparedText: early.text, PreparedContract: req.recallContract,
		FullRelaxedVote: s.profile != "", SkipRefinement: !s.profile.Refine(), LengthFirst: s.profile == "legacy",
		OrganizationEnabled: req.organizationEnabled && teamSharedBranch,
		ExpansionEnabled:    s.expansionEnabled && req.Query != "",
		TopicIDs:            req.TopicIDs,
		TeamID:              actor.TeamID.String(),
		Query:               req.Query,
		QueryEmbedding:      queryEmbedding,
		Limit:               req.Limit,
		KnownAt:             req.KnownAt,
		KnownEvidenceIDs:    req.KnownEvidenceIDs,
		MetadataFilter:      req.MetadataFilter,
		SpaceID:             branchID(branch),
		SpaceKind:           spaceKind,
	})
	if err != nil {
		return nil, err
	}
	if err := validateRecallConflictTeams(recalled, actor.TeamID.String()); err != nil {
		return nil, err
	}
	result = recallResultFromRepository(recalled, degradations)
	if !recallBranchMetricsSuppressed(ctx) {
		selectRecallConflicts(result, []*RecallResult{result}, nil)
	}
	result.RankingMethod = recallRankingMethod(req.Query, len(queryEmbedding) != 0, s.expansionEnabled)
	appendEvidenceVectorFailureDegradation(result, recalled.SearchState)
	if len(result.Degradations) > 0 {
		result.Degradation = &result.Degradations[0]
	}
	applyRecallSpaceKind(result, spaceKind)
	if trace, ok := ctx.Value(hopTraceKey{}).(hopTrace); ok && trace.lookup == 0 {
		trace.run.rememberInitial(branch, req, result)
	}
	return result, nil
}

func (s *recallService) queryEmbeddingResult(
	ctx context.Context,
	contract *searchcontract.ActiveSearchContract,
	query string,
) (embedding []float32, degradation *RecallDegradationResult, requiredErr error) {
	timing := observability.StartMCPStage(ctx, "query_embedding")
	defer func() {
		if requiredErr != nil {
			timing.Finish(requiredErr)
		} else if degradation != nil && ctx.Err() == nil {
			timing.End("degraded")
		} else {
			timing.Finish(ctx.Err())
		}
	}()
	started := time.Now()
	var queued time.Time
	var wait time.Duration
	if s.logger != nil {
		parent := ctx
		ctx = requestctx.WithProgressObserver(ctx, func(_ context.Context, u requestctx.ProgressUpdate) {
			if u.Stage == "provider_wait" && queued.IsZero() {
				queued = time.Now()
			}
			if u.Stage == "provider_request" && !queued.IsZero() {
				wait += time.Since(queued)
				queued = time.Time{}
			}
			requestctx.ReportProgress(parent, u)
		})
		defer func() {
			if !queued.IsZero() {
				wait += time.Since(queued)
			}
			s.logTopics(ctx, slog.LevelDebug, "recall_embedding_time", []observability.LogAttr{observability.Int("elapsed_us", int(time.Since(started).Microseconds())), observability.Int("queue_us", int(wait.Microseconds())), {Key: "cancelled", Value: ctx.Err() != nil}})
		}()
	}
	ctx = requestctx.WithProgressOperation(ctx, "recall_embedding")
	requestctx.ReportProgress(ctx, requestctx.ProgressUpdate{Stage: "recall_embedding"})
	if s.provider == nil || !s.provider.IsAvailable() {
		return nil, &RecallDegradationResult{
			Frontier: "evidence",
			Optional: true,
			Code:     string(domain.ErrorProviderUnavailable),
			Message:  "vector recall is unavailable; full-text evidence recall was used",
		}, nil
	}
	if got := s.provider.Dimensions(); got != 0 && got != contract.EmbeddingDimensions {
		return nil, &RecallDegradationResult{
			Frontier: "evidence",
			Optional: true,
			Code:     string(domain.ErrorProviderMalformed),
			Message:  "vector recall provider dimensions do not match the active search contract",
		}, nil
	}
	if got := strings.TrimSpace(s.provider.ModelName()); got != "" && got != contract.EmbeddingModel {
		return nil, &RecallDegradationResult{
			Frontier: "evidence",
			Optional: true,
			Code:     string(domain.ErrorProviderMalformed),
			Message:  "vector recall provider model does not match the active search contract",
		}, nil
	}
	vector, model, err := s.provider.Embed(ctx, query)
	if errors.Is(err, requestctx.ErrRecallReadRecheck) {
		return nil, nil, err
	}
	if t, hop := ctx.Value(hopTraceKey{}).(hopTrace); hop && t.lookup > 0 {
		if errors.Is(err, errStaleHopEvidence) || errors.Is(err, errHopSearch) || errors.Is(err, errMissingHopScope) || errors.Is(err, context.Canceled) {
			return nil, nil, err
		}
		if e := ctx.Err(); e != nil {
			return nil, nil, e
		}
	}
	if err != nil {
		return nil, &RecallDegradationResult{
			Frontier: "evidence",
			Optional: true,
			Code:     string(domain.ErrorProviderUnavailable),
			Message:  "vector recall provider failed; full-text evidence recall was used",
		}, nil
	}
	if model != "" && model != contract.EmbeddingModel {
		return nil, &RecallDegradationResult{
			Frontier: "evidence",
			Optional: true,
			Code:     string(domain.ErrorProviderMalformed),
			Message:  "vector recall provider returned the wrong model",
		}, nil
	}
	if err := validateRecallEmbedding(vector, contract.EmbeddingDimensions); err != nil {
		return nil, &RecallDegradationResult{
			Frontier: "evidence",
			Optional: true,
			Code:     string(domain.ErrorProviderMalformed),
			Message:  "vector recall provider returned an invalid embedding",
		}, nil
	}
	return vector, nil, nil
}

func normalizeRecallRequest(req RecallRequest) RecallRequest {
	req.MetadataFilter = maps.Clone(req.MetadataFilter)
	req.Query = strings.TrimSpace(req.Query)
	if req.Limit <= 0 {
		req.Limit = defaultRecallResultLimit
	}
	if req.Limit > maxRecallResultLimit {
		req.Limit = maxRecallResultLimit
	}
	req.KnownEvidenceIDs = normalizeRecallRequestIDs(req.KnownEvidenceIDs)
	if req.TopicIDs != nil {
		req.TopicIDs = normalizeRecallRequestIDs(req.TopicIDs)
	}
	req.TopicLimit = normalizeRecallOptionalLimit(req.TopicLimit, 3, 10)
	return req
}

func normalizeRecallOptionalLimit(value *int, defaultValue int, maxValue int) *int {
	if value == nil {
		normalized := defaultValue
		return &normalized
	}
	normalized := *value
	if normalized < 0 {
		normalized = 0
	}
	if normalized > maxValue {
		normalized = maxValue
	}
	return &normalized
}

func recallOptionalLimitValue(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

func normalizeRecallRequestIDs(values []string) []string {
	ids := domain.NormalizeReadIDList(values)
	for index, value := range ids {
		if id, err := uuid.Parse(value); err == nil {
			ids[index] = id.String()
		}
	}
	return domain.NormalizeReadIDList(ids)
}

func validateRecallEmbedding(vector []float32, dims int) error {
	if len(vector) != dims {
		return fmt.Errorf("embedding dimensions %d, expected %d", len(vector), dims)
	}
	for i, value := range vector {
		f := float64(value)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return fmt.Errorf("embedding contains non-finite value at index %d", i)
		}
	}
	return nil
}

func recallResultFromRepository(
	recalled *recallcontract.RecallEvidenceResult,
	degradations []RecallDegradationResult,
) *RecallResult {
	searchState := string(domain.SearchProjectionCurrent)
	results := []RecallResultItem{}
	conflicts := []RecallConflictSummary{}
	if recalled != nil {
		searchState = recalled.SearchState
		degradations = append(degradations, recalled.Degradations...)
		results = make([]RecallResultItem, 0, len(recalled.Results))
		for _, item := range recalled.Results {
			results = append(results, recallResultItem(item))
		}
		conflicts = append(conflicts, recallEvidenceConflictSummaries(recalled.EvidenceConflicts)...)
	}
	result := &RecallResult{
		RecallID:      "rec_" + uuid.NewString(),
		RelatedTopics: []recallcontract.RelatedTopic{},
		Results:       results,
		Conflicts:     conflicts,
		SearchStates: RecallSearchStates{
			Evidence: searchState,
		},
		Degradations: append([]RecallDegradationResult(nil), degradations...),
		SearchState:  searchState,
	}
	if recalled != nil {
		result.DecisionStages = append([]modelprovider.DecisionStage(nil), recalled.DecisionStages...)
	}
	if len(result.Degradations) > 0 {
		result.Degradation = &result.Degradations[0]
	}
	return result
}

func recallResultItem(item recallcontract.RecallEvidenceHit) RecallResultItem {
	return RecallResultItem{
		ContextTruncated: item.ContextTruncated, EvidenceID: item.EvidenceID,
		EquivalentEvidenceIDs: append([]string{}, item.EquivalentEvidenceIDs...),
		EquivalentsTruncated:  item.EquivalentsTruncated, Rank: item.Rank, Context: item.Context,
		Source: item.Source, SourceType: item.SourceType, CreatedAt: recallCreatedAt(item.CreatedAt),
	}
}

func recallCreatedAt(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	createdAt := value.UTC()
	return &createdAt
}

func recallResultEvidenceIDs(results []RecallResultItem) []string {
	ids := []string{}
	seen := map[string]bool{}
	for _, result := range results {
		for _, id := range append([]string{result.EvidenceID}, result.EquivalentEvidenceIDs...) {
			if id != "" && !seen[id] {
				ids = append(ids, id)
				seen[id] = true
			}
		}
	}
	return ids
}

func validateRecallRequest(req RecallRequest) error {
	if err := recallcontract.ValidateMetadataFilter(req.MetadataFilter); err != nil {
		return err
	}
	if req.TopicIDs != nil {
		if len(req.TopicIDs) < 1 || len(req.TopicIDs) > 10 {
			return errors.New("topic_ids must contain between 1 and 10 unique UUIDs")
		}
		seen := map[uuid.UUID]bool{}
		for _, value := range req.TopicIDs {
			id, err := uuid.Parse(value)
			if err != nil || id == uuid.Nil || seen[id] {
				return errors.New("topic_ids must contain between 1 and 10 unique UUIDs")
			}
			seen[id] = true
		}
	}
	if req.TopicLimit != nil && (*req.TopicLimit < 0 || *req.TopicLimit > 10) {
		return errors.New("topic_limit must be between 0 and 10")
	}
	if strings.TrimSpace(req.Query) == "" && len(req.TopicIDs) == 0 {
		return errors.New("query or topic_ids is required")
	}
	return nil
}
