package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/domain"
	embeddingprovider "github.com/markhuangai/dense-mem/internal/embedding"
	h "github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	decision "github.com/markhuangai/dense-mem/internal/provider/decision"
	"github.com/markhuangai/dense-mem/internal/recall"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	w "github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	sc "github.com/markhuangai/dense-mem/internal/search/contract"
	toolregistry "github.com/markhuangai/dense-mem/internal/tools/registry"
	"github.com/stretchr/testify/require"
)

const (
	replayFixtureQuestion = "Which office handled the Rowan project registration?"
	replayFixtureFollowup = "Which office registered Rowan after the earlier search?"
	replayFixtureClue     = "Celandine"
	replayFixtureAnswer   = "Seattle"
	replayFixtureKey      = "synthetic-replay-only-no-credential"
	replayFixtureSettings = "synthetic-owned-policy-r2"
)

// Neither a database nor a provider can be reached by this fixture. The real
// service reads a bounded synthetic repository and the real Decision adapter
// can send only to this injected, in-process RoundTripper.
type rerankFixtureStore struct {
	scope             h.Scope
	contract          sc.ActiveSearchContract
	rows              map[string]rc.RecallEvidenceHit
	initial           []string
	target, clueQuery string
	emptyInitial      bool
	emptyTarget       bool
}

func (f *rerankFixtureStore) GetActiveSearchContract(context.Context) (*sc.ActiveSearchContract, error) {
	return &f.contract, nil
}

func (f *rerankFixtureStore) inScope(in rc.RecallEvidenceInput) bool {
	return in.TeamID == f.scope.TeamID && in.SpaceID == f.scope.SpaceID && in.SpaceKind == "team_shared"
}

func (f *rerankFixtureStore) ReadEvidenceCandidates(ctx context.Context, in rc.RecallEvidenceInput, _ *sc.ActiveSearchContract, limit int) (*rc.RecallCandidateBatch, error) {
	start := time.Now()
	defer func() { observability.RecordSQLInterval(ctx, start, time.Now()) }()
	if !f.inScope(in) || limit != 60 || len(in.QueryEmbedding) != f.contract.EmbeddingDimensions {
		return nil, errors.New("fixture received incorrect candidate scope, depth or embedding")
	}
	ids := f.initial
	switch {
	case in.Query == replayFixtureQuestion:
		if f.emptyInitial {
			ids = nil
		}
	case f.target == "" && in.Query == replayFixtureFollowup:
	case f.target != "" && f.clueQuery != "" && in.Query == f.clueQuery:
		if !slices.Equal(in.KnownEvidenceIDs, f.initial[:min(10, len(f.initial))]) {
			return nil, errors.New("targeted read lost its grounded exclusion")
		}
		if f.emptyTarget {
			ids = nil
		} else {
			ids = []string{f.target}
		}
	default:
		return nil, errors.New("fixture did not admit this query")
	}
	hits := make([]sc.SearchHit, 0, len(ids))
	for _, id := range ids {
		if !slices.Contains(in.KnownEvidenceIDs, id) {
			hits = append(hits, sc.SearchHit{TeamID: f.scope.TeamID, SourceID: id, SourceKind: "evidence", SearchState: "current"})
		}
	}
	return &rc.RecallCandidateBatch{TextHits: hits, VectorHits: slices.Clone(hits), StrictTextCount: len(hits), SearchState: "current",
		ReadLimits: &rc.RecallChannelReads{LexicalLimit: limit, VectorLimit: limit}}, nil
}

func (f *rerankFixtureStore) HydrateEvidence(_ context.Context, in rc.RecallEvidenceInput, _ *sc.ActiveSearchContract, ids []string) (map[string]rc.RecallEvidenceHit, error) {
	if !f.inScope(in) {
		return nil, errors.New("fixture rejected hydration outside the admitted team and space")
	}
	out := make(map[string]rc.RecallEvidenceHit, len(ids))
	for _, id := range ids {
		if v, ok := f.rows[id]; ok && !slices.Contains(in.KnownEvidenceIDs, id) {
			out[id] = v
		}
	}
	return out, nil
}

func (f *rerankFixtureStore) LoadRecallConflicts(_ context.Context, in rc.RecallEvidenceInput, _ []rc.RecallEvidenceHit) (*rc.RecallConflicts, error) {
	if !f.inScope(in) {
		return nil, errors.New("fixture rejected conflicts outside the admitted space")
	}
	return &rc.RecallConflicts{}, nil
}

type replayFixturePolicy struct{ cfg domain.DecisionRuntimeConfig }

func (s replayFixturePolicy) DecisionRuntimeConfig(context.Context) (domain.DecisionRuntimeConfig, error) {
	return s.cfg, nil
}
func (replayFixturePolicy) TopicMaintenanceRuntimeConfig(context.Context) (domain.TopicMaintenanceConfig, error) {
	return domain.TopicMaintenanceConfig{Enabled: false}, nil
}

func fixtureOwnedRerankPolicy() replayFixturePolicy {
	flags := domain.DecisionTasks{RecallReranking: true}
	return replayFixturePolicy{cfg: domain.DecisionRuntimeConfig{
		Revision: replayFixtureSettings,
		Provider: domain.DecisionProviderStatus{Configured: true, Provider: w.DecisionProvider, Model: w.DecisionModel,
			MaxInputTokens: w.DecisionInputTokens, MaxQuestionInputTokens: w.DecisionQuestionTokens},
		Preferences: flags, Effective: flags,
		Overrides: domain.DecisionTasks{Deduplication: true, SecurityReview: true, ConflictReview: true, RecallReranking: true,
			TopicAssignment: true, CommunityPlacement: true},
	}}
}

type rerankReplayTransport struct {
	mu                         sync.Mutex
	store                      *rerankFixtureStore
	strategy, winner           string
	behavior                   string
	refreshes                  *atomic.Int64
	ranked, assessed, embedded int
}

func (f *rerankReplayTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if req.Body == nil {
		return nil, errors.New("synthetic Decision did not carry a request")
	}
	defer req.Body.Close()
	if req.Method != http.MethodPost || req.Header.Get("Authorization") != "Bearer "+replayFixtureKey {
		return nil, errors.New("unexpected synthetic provider method or header")
	}
	if req.URL.String() == w.DecisionEndpoint+"/embeddings" {
		return f.embeddingResponse(req)
	}
	task, ok := w.TaskFromContext(req.Context())
	if !ok || f.refreshes.Load() == 0 || req.URL.String() != w.DecisionEndpoint+"/decisions" ||
		task.TeamID != f.store.scope.TeamID || task.ProfileID != f.store.scope.OwnerID || task.CredentialID != f.store.scope.CredentialID ||
		task.Strategy != f.strategy || task.SettingsRevision != replayFixtureSettings {
		return nil, errors.New("synthetic Decision was not dispatched inside the owned admitted fixture")
	}
	var envelope struct {
		Model     string                           `json:"model"`
		Input     string                           `json:"input"`
		Questions []modelprovider.DecisionQuestion `json:"questions"`
	}
	if json.NewDecoder(io.LimitReader(req.Body, modelprovider.MaxProviderDiagnosticBodyBytes)).Decode(&envelope) != nil ||
		envelope.Model != w.DecisionModel || len(envelope.Questions) == 0 {
		return nil, errors.New("invalid controlled Decision request")
	}
	var input map[string]json.RawMessage
	if err := json.Unmarshal([]byte(envelope.Input), &input); err != nil {
		return nil, errors.New("invalid controlled Decision input")
	}
	answers := make([]map[string]any, 0, len(envelope.Questions))
	for _, q := range envelope.Questions {
		answer := map[string]any{"name": q.Name, "type": q.Type, "confidence": 1.0}
		switch q.Type {
		case modelprovider.DecisionScore:
			var item struct {
				Query    string               `json:"query"`
				Evidence rc.RecallEvidenceHit `json:"evidence"`
			}
			if task.Phase != w.PhaseRerank || task.SpaceID != f.store.scope.SpaceID || task.SpaceGeneration != f.store.scope.Generation ||
				json.Unmarshal(input[q.Name], &item) != nil || f.store.rows[item.Evidence.EvidenceID].Context != item.Evidence.Context || item.Evidence.TeamID != f.store.scope.TeamID {
				return nil, errors.New("scoring did not preserve its scoped candidate")
			}
			if task.Lookup == 1 && (f.store.target == "" || item.Query != f.store.clueQuery || item.Evidence.EvidenceID != f.store.target) {
				return nil, errors.New("target scoring did not use its admitted clue and target")
			}
			score := 0
			if item.Evidence.EvidenceID == f.winner || f.behavior == "wide_shortlist" && item.Evidence.EvidenceID == f.store.initial[0] {
				score = len(q.Levels) - 1
			}
			probs := make([]map[string]any, 0, len(q.Levels))
			for i, l := range q.Levels {
				prob := 0.0
				if i == score {
					prob = 1
				}
				probs = append(probs, map[string]any{"value": i, "label": l.Label, "probability": prob})
			}
			answer["score"], answer["probabilities"] = score, probs
		case modelprovider.DecisionChoice:
			if task.Phase != w.PhaseAssessment || f.strategy != w.StrategyDecisionHop || q.Name != "action" || len(envelope.Questions) != 1 {
				return nil, errors.New("assessment was not bound to the single-reader route")
			}
			var packet struct {
				Round   int `json:"round"`
				Options []struct {
					ID         string `json:"id"`
					EvidenceID string `json:"evidence_id"`
					Text       string `json:"text"`
				} `json:"options"`
			}
			if json.Unmarshal(input["packet"], &packet) != nil || packet.Round != task.Round || packet.Round < 1 || packet.Round > 2 {
				return nil, errors.New("missing admitted assessment packet")
			}
			choice := "sufficient"
			if packet.Round == 1 && f.behavior == "assessment_no_clue" {
				choice = "no_clue"
			} else if packet.Round == 1 {
				choice = ""
				for _, o := range packet.Options {
					if o.EvidenceID == f.store.initial[0] && strings.Contains(o.Text, replayFixtureClue) {
						choice = o.ID
						f.store.clueQuery = replayFixtureQuestion + " " + o.Text
						break
					}
				}
				if choice == "" {
					return nil, errors.New("actual packet omitted its grounded fixture clue")
				}
			}
			probs := make([]map[string]any, 0, len(q.Choices))
			for _, o := range q.Choices {
				prob := 0.0
				if o.Value == choice {
					prob = 1
				}
				probs = append(probs, map[string]any{"value": o.Value, "probability": prob})
			}
			answer["choice"], answer["probabilities"] = choice, probs
		default:
			return nil, errors.New("unapproved fixture workload")
		}
		answers = append(answers, answer)
	}
	if task.Phase == w.PhaseRerank {
		f.ranked++
	} else {
		f.assessed++
	}
	fails := task.Phase == w.PhaseRerank && (f.behavior == "initial_optional_fallback" && task.Lookup == 0 ||
		f.behavior == "target_optional_fallback" && task.Lookup > 0) ||
		task.Phase == w.PhaseAssessment && f.behavior == "assessment_unavailable"
	if fails {
		response, err := rerankFixtureResponse(req, map[string]any{"error": "synthetic service unavailable"})
		if err != nil {
			return nil, err
		}
		response.StatusCode, response.Status = http.StatusServiceUnavailable, "503 Service Unavailable"
		return response, nil
	}
	return rerankFixtureResponse(req, map[string]any{"model": w.DecisionModel, "answers": answers,
		"usage": map[string]int{"input_tokens": 71, "output_tokens": 13, "total_tokens": 84}})
}

func (f *rerankReplayTransport) embeddingResponse(req *http.Request) (*http.Response, error) {
	var body struct {
		Model      string   `json:"model"`
		Input      []string `json:"input"`
		Dimensions int      `json:"dimensions"`
	}
	if json.NewDecoder(io.LimitReader(req.Body, 4096)).Decode(&body) != nil || body.Model != f.store.contract.EmbeddingModel ||
		body.Dimensions != f.store.contract.EmbeddingDimensions || len(body.Input) != 1 {
		return nil, errors.New("unexpected synthetic embedding request")
	}
	if q := body.Input[0]; q != replayFixtureQuestion && !(f.store.target == "" && q == replayFixtureFollowup) &&
		!(f.store.target != "" && f.store.clueQuery != "" && q == f.store.clueQuery) {
		return nil, errors.New("embedding exceeded fixture query authority")
	}
	vector := make([]float32, body.Dimensions)
	vector[0] = 1
	f.embedded++
	return rerankFixtureResponse(req, map[string]any{"data": []map[string]any{{"index": 0, "embedding": vector}},
		"usage": map[string]int{"prompt_tokens": 3, "total_tokens": 3}})
}

func rerankFixtureResponse(req *http.Request, value any) (*http.Response, error) {
	body, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{"Content-Type": []string{"application/json"}},
		ContentLength: int64(len(body)), Body: io.NopCloser(bytes.NewReader(body)), Request: req}, nil
}

func TestRerankReplayClosesOrdinaryMultiTurnScore(t *testing.T) {
	assertRerankReplayCell(t, w.StrategyOrdinary, "multi_turn")
}

func TestRerankReplayClosesDecisionHopSingleScore(t *testing.T) {
	assertRerankReplayCell(t, w.StrategyDecisionHop, "single")
}

func TestRerankReplayExcludesOnlyReturnedHitsOnFollowup(t *testing.T) {
	assertRerankReplayCell(t, w.StrategyDecisionHop, "single", "wide_shortlist")
}

func TestRerankReplayClosesTypedOptionalStopsWithoutInventingSearch(t *testing.T) {
	for _, mode := range []string{"empty_shortlist", "empty_target", "initial_optional_fallback", "target_optional_fallback", "assessment_unavailable", "assessment_no_clue"} {
		t.Run(mode, func(t *testing.T) { assertRerankReplayCell(t, w.StrategyDecisionHop, "single", mode) })
	}
}

func TestRerankMissingHopRankKeepsOnlyTheCertifiedLookupPrefix(t *testing.T) {
	for _, gap := range []string{"missing_final_hop_rank", "missing_target_hop_rank"} {
		t.Run(gap, func(t *testing.T) { assertRerankReplayCell(t, w.StrategyDecisionHop, "single", gap) })
	}
}

func TestRerankLaterEmbeddingCaptureLossPreservesCertifiedFirstCall(t *testing.T) {
	for _, fault := range []string{"missing_response", "truncated_response", "declared_loss", "orphan_exchange", "orphan_call", "foreign_response", "duplicate_response"} {
		t.Run(fault, func(t *testing.T) { assertRerankReplayCell(t, w.StrategyOrdinary, "multi_turn", fault) })
	}
}

func TestRerankTargetEmbeddingCaptureLossPreservesObservedDecisionTransport(t *testing.T) {
	assertRerankReplayCell(t, w.StrategyDecisionHop, "single", "missing_target_response")
}

func TestRerankEmbeddingCensusNeedsPhysicalEvidencePerExchange(t *testing.T) {
	for _, fault := range []string{"missing_embedding_clock", "duplicate_embedding_clock", "competing_embedding_clock",
		"contradictory_embedding_outcome", "missing_embedding_query_parent"} {
		t.Run(fault, func(t *testing.T) { assertRerankReplayCell(t, w.StrategyOrdinary, "multi_turn", fault) })
	}
	t.Run("same_call_target_clock", func(t *testing.T) {
		assertRerankReplayCell(t, w.StrategyDecisionHop, "single", "missing_target_embedding_clock")
	})
}

func TestRerankRetiredDecisionClockCanDisqualifyButNeverSupplyTransport(t *testing.T) {
	for _, kind := range []string{"clean", "http", "task", "cross"} {
		for _, order := range []string{"before", "after"} {
			t.Run(kind+"/"+order, func(t *testing.T) {
				assertRerankReplayCell(t, w.StrategyOrdinary, "multi_turn", "retired_clock/"+kind+"/"+order)
			})
		}
	}
}

func TestRerankPhysicalCensusNeedsUniqueCompletionsAndActualRecallOwnership(t *testing.T) {
	for _, fault := range []string{"duplicate_decision_completion", "conflicting_decision_completion", "damaged_first_decision_completion", "rival_outer_exchange",
		"rival_decision_slot", "rival_decision_task_scope", "wrong_initial_recall_id", "wrong_later_recall_id", "wrong_recall_id_after_lost_embedding", "lost_sdk_body"} {
		t.Run(fault, func(t *testing.T) { assertRerankReplayCell(t, w.StrategyOrdinary, "multi_turn", fault) })
	}
}

func assertRerankReplayCell(t *testing.T, strategy, policy string, faults ...string) {
	t.Helper()
	assertRerankReplayCellWithProbe(t, strategy, policy, nil, faults...)
}

type rerankReceiptProbe func(*retrievalReplay, h.Question, h.MemoryCall, h.CallTiming, []byte)

// The probe receives the real stopped-server records after standalone
// transport, rank and timing capture; it must not alter the fixture state.
func assertRerankReplayCellWithProbe(t *testing.T, strategy, policy string, probe rerankReceiptProbe, faults ...string) {
	t.Helper()
	require.LessOrEqual(t, len(faults), 1)
	var fault string
	if len(faults) != 0 {
		fault = faults[0]
	}
	m := rerankReplayManifest(t, strategy, policy)
	a, space, seed, store, winner, q := newRerankReplayCorpus(strategy, fault == "wide_shortlist")
	store.emptyInitial = fault == "empty_shortlist"
	store.emptyTarget = fault == "empty_target"
	replay := newRetrievalReplay(m, []h.Question{q})
	owned := fixtureOwnedRerankPolicy()
	replay.rerank.ownedSettings = owned.cfg.Revision
	replay.seed = seed

	protector := h.NewRunnerCredentialProtector(replayFixtureKey)
	var server, runner, summary bytes.Buffer
	logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &server)
	capture := h.NewConsoleCapture(&runner, nil, protector, m.RunID)
	logs := &searchLogs{scope: seed.Scope, answers: true, split: true, rerank: true, replay: replay, capture: capture}
	replay.trialLogs = logs
	refreshes := &atomic.Int64{}
	transport := &rerankReplayTransport{store: store, strategy: strategy, winner: winner, behavior: fault, refreshes: refreshes}
	// The protected adapter itself requires the pinned URL. The test cannot
	// use a different endpoint to pass that check; this client's only
	// transport handles the request locally and has no dialer or fallback.
	client := &http.Client{Transport: transport}
	decisions, err := decision.New(config.DecisionProviderConfig{AuthMode: config.DecisionAPIKey, Provider: w.DecisionProvider, APIURL: w.DecisionEndpoint,
		APIKey: replayFixtureKey, Model: w.DecisionModel, MaxInputTokens: w.DecisionInputTokens, MaxQuestionInputTokens: w.DecisionQuestionTokens,
		TimeoutSeconds: w.DecisionTimeoutSeconds, MaxConcurrency: w.DecisionConcurrency}, "o200k_base", client, logger, protector, observability.NoopDiscoverabilityMetrics())
	require.NoError(t, err)
	hopping := strategy == w.StrategyDecisionHop
	embedClient := observability.DiagnosticHTTPClient(client, logger.ContextSlog(), protector)
	embed := embeddingprovider.NewOpenAIEmbeddingProvider(&config.Config{AIAPIURL: w.DecisionEndpoint, AIAPIKey: replayFixtureKey,
		AIEmbeddingModel: m.EmbeddingModel, AIEmbeddingDimensions: m.EmbeddingDimensions}, embedClient)
	svc := recall.NewRecallService(recall.RecallDependencies{Search: store, Provider: embeddingprovider.NewRetryEmbeddingProviderWithKey(embed, logger, replayFixtureKey), Decisions: decisions,
		DecisionSettings: owned, TopicMaintenanceConfig: owned, Logger: logger, DiagnosticProtector: protector,
		Hop: recall.HopConfig{EvaluationDecisionRerank: true, EvaluationExpected: &hopping, Decision: owned.cfg.Provider,
			EvaluationRerankScope: w.CallScope{WorkflowRunID: m.WorkflowRunID, RunAttempt: 1, JobID: m.RerankBinding.JobID, Dataset: m.Dataset, Strategy: strategy},
			ReadEnabled:           func(context.Context) (bool, error) { return hopping, nil }, ReadEvaluationRerankPolicy: owned.DecisionRuntimeConfig}})
	obs := observability.NewMCPObserver([]string{"recall_memory"}, nil, nil)
	registry, err := toolregistry.BuildActive(toolregistry.Dependencies{RecallBindings: toolregistry.RecallBindings{Service: svc}})
	require.NoError(t, err)
	tool, ok := registry.Get(toolregistry.ToolRecallMemory)
	require.True(t, ok)
	require.NotNil(t, tool.Invoke)
	down := func(query string, known []string) h.MemoryCall {
		t.Helper()
		corr := uuid.NewString()
		ctx := requestctx.WithAuthenticationVerified(requestctx.WithActor(t.Context(), a))
		ctx = requestctx.WithRecallReadAuthority(ctx, func(context.Context) (requestctx.Actor, error) {
			refreshes.Add(1)
			return a, nil
		})
		ctx = correlation.WithID(observability.WithAuthenticationSecrets(ctx, replayFixtureKey), corr)
		start := time.Now()
		ctx, span := obs.Start(ctx, "recall_memory", start, logger.ContextSlog())
		require.NotNil(t, span)
		topicLimit := 3
		params := map[string]any{"query": query, "limit": 10, "topic_limit": topicLimit}
		if known != nil {
			params["known_evidence_ids"] = known
		}
		decode := observability.StartMCPStage(ctx, "decode")
		// Invoke the production binding, not the internal RecallResult encoder.
		var request map[string]any
		require.NoError(t, json.Unmarshal(encodeRerankFixture(t, params), &request))
		decode.Finish(nil)
		validation := observability.StartMCPStage(ctx, "validation")
		e := toolregistry.ValidateContractInput(tool, request, a.Grants)
		validation.Finish(e)
		require.NoError(t, e)
		ctx = toolregistry.WithValidatedContractInput(ctx, tool)
		invoke := observability.StartMCPStage(ctx, "invoke")
		result, e := tool.Invoke(ctx, "", request)
		invoke.Finish(e)
		require.NoError(t, e)
		require.NotNil(t, result)
		encode := observability.StartMCPStage(ctx, "encode")
		var wire map[string]any
		sdk := json.NewDecoder(bytes.NewReader(encodeRerankFixture(t, result)))
		sdk.UseNumber()
		require.NoError(t, sdk.Decode(&wire))
		encode.Finish(nil)
		stop := time.Now()
		span.Finish(ctx, stop, "success")
		return h.MemoryCall{CorrelationID: corr, Tool: "recall_memory", Arguments: params, Result: wire, ElapsedMS: float64(stop.Sub(start).Microseconds()) / 1000}
	}
	initial := down(q.Query, nil)
	calls := []h.MemoryCall{initial}
	if hopping {
		switch fault {
		case "empty_shortlist":
			require.Empty(t, initial.Result["results"])
			require.Zero(t, transport.ranked+transport.assessed)
		case "initial_optional_fallback", "assessment_unavailable", "assessment_no_clue", "empty_target":
			require.True(t, rerankFixtureHas(initial, store.initial[0]), "the bounded initial shortlist must survive an optional stop")
			require.False(t, rerankFixtureHas(initial, store.target), "a stopped hop must not invent a target")
		default:
			require.Positive(t, transport.assessed, "the active Decision hop did not reach real admission")
			require.True(t, rerankFixtureHas(initial, store.initial[0]) && rerankFixtureHas(initial, store.target), "grounded target did not survive to returned Recall")
		}
	} else {
		require.True(t, rerankFixtureHas(initial, winner), "scored Evidence beyond the public cutoff never entered the response")
		later := down(replayFixtureFollowup, []string{winner})
		require.False(t, rerankFixtureHas(later, winner), "already delivered Evidence leaked into a later call")
		calls = append(calls, later)
	}
	// Initial captures keep the actual result for the question score. The
	// stopped-server collector binds it to the scoped per-call receipts.
	require.NoError(t, replay.Initial(encodeRerankFixture(t, map[string]any{"question_id": q.ID, "condition": "off",
		"correlation_id": initial.CorrelationID, "call": initial})))
	var quotes []h.Citation
	for id, e := range seed.Canonical {
		if rerankFixtureHas(initial, id) && slices.Contains(q.GoldSources, e.SourceID) {
			quotes = append(quotes, h.Citation{EvidenceID: id, Quote: e.Content})
		}
	}
	host := h.HostResult{Policy: policy, Answer: replayFixtureAnswer, Citations: quotes, Calls: calls, ElapsedMS: 10}
	other := h.HostResult{Policy: "single", Answer: replayFixtureAnswer, Calls: []h.MemoryCall{initial}, ElapsedMS: 10}
	if policy == "single" {
		other.Policy = "multi_turn"
	}
	scored, e := h.ScoreObservation(q, h.Observation{QuestionID: q.ID, Condition: "off", Initial: initial, Hosts: []h.HostResult{host, other}}, seed.Corpus, seed.Mapping, seed.Canonical)
	require.NoError(t, e)
	s := scored[0]
	s.FirstReaderDigest, s.ReaderDigest, e = h.TrialReaderDigests(q.Query, policy, initial)
	require.NoError(t, e)
	s.FirstReaderVersion, s.ReaderVersion = "first-reader-v1", "memory-calls-v1"
	s.TrialOutcome = &h.TrialOutcome{Version: 1, Hit1: s.Recall1 > 0, Hit5: s.Recall5 > 0, Hit10: s.Recall10 > 0, All1: s.Recall1 == 1,
		ExactMatchWithAllValidQuotes: s.EM == 1 && s.CitedGoldCoverage == 1}
	s.TrialObservation = digestReplayFixtureObservation(t, q, host)
	report := h.NewReport(m, len(seed.Corpus), 1)
	report.Identity.CanonicalHash, report.Identity.MappingHash = m.HopCanonicalHash, m.HopMappingHash
	report.ModelVerified, report.CaptureComplete, report.ImportedRows = true, true, len(seed.Corpus)
	report.Scores = []h.CaseScore{s}

	// Observe the retained runtime logs after both independently correlated
	// calls actually terminated. Never preload route/order/task state.
	require.NotContains(t, server.String(), replayFixtureKey)
	require.NotEmpty(t, server.Bytes())
	ctx := context.WithValue(t.Context(), searchLogKey{}, logs)
	usage := map[string]h.UsageTotals{}
	report.ServerUsage = usage
	source := server.Bytes()
	var collidingExchange string
	switch fault {
	case "", "wide_shortlist", "wrong_initial_recall_id", "wrong_later_recall_id", "lost_sdk_body", "missing_final_hop_rank", "missing_target_hop_rank",
		"empty_shortlist", "empty_target", "initial_optional_fallback", "target_optional_fallback", "assessment_unavailable", "assessment_no_clue":
		// Keep the stopped server receipts intact.
	case "missing_target_response":
		require.True(t, hopping)
		require.Len(t, calls, 1)
		source = alterFixtureEmbeddingResponse(t, source, calls[0].CorrelationID, fault)
	case "duplicate_decision_completion", "conflicting_decision_completion", "damaged_first_decision_completion", "rival_outer_exchange",
		"rival_decision_slot", "rival_decision_task_scope":
		require.Len(t, calls, 2)
		source, collidingExchange = collideFixtureDecisionCompletion(t, source, calls[1].CorrelationID, fault)
	case "missing_embedding_clock", "duplicate_embedding_clock", "competing_embedding_clock", "contradictory_embedding_outcome",
		"missing_embedding_query_parent":
		require.Len(t, calls, 2)
		source = alterFixtureEmbeddingClock(t, source, calls[1].CorrelationID, replayFixtureFollowup, fault)
	case "missing_target_embedding_clock":
		require.True(t, hopping)
		require.Len(t, calls, 1)
		source = alterFixtureEmbeddingClock(t, source, calls[0].CorrelationID, replayFixtureQuestion+" "+replayFixtureClue, "missing_embedding_clock")
	case "retired_clock/clean/before", "retired_clock/clean/after", "retired_clock/http/before", "retired_clock/http/after",
		"retired_clock/task/before", "retired_clock/task/after", "retired_clock/cross/before", "retired_clock/cross/after":
		require.Len(t, calls, 2)
		parts := strings.Split(fault, "/")
		source = retireFixtureDecisionClock(t, source, calls[0].CorrelationID, calls[1].CorrelationID, parts[1], parts[2] == "before")
	case "wrong_recall_id_after_lost_embedding":
		require.Len(t, calls, 2)
		source = alterFixtureEmbeddingResponse(t, source, calls[1].CorrelationID, "missing_response")
	default:
		require.Len(t, calls, 2)
		source = alterFixtureEmbeddingResponse(t, source, calls[1].CorrelationID, fault)
	}
	err = logReader(ctx, bytes.NewReader(source), capture, usage)
	if strings.HasPrefix(fault, "retired_clock/") && !strings.HasPrefix(fault, "retired_clock/clean/") {
		require.ErrorIs(t, err, errDecisionProof)
		require.ErrorIs(t, err, errDecisionExchangeCustody)
		failure := capture.FirstFailure()
		require.NotNil(t, failure)
		require.Equal(t, "ambiguous_decision_clock_custody", failure.Reason)
		require.Empty(t, failure.ExchangeID)
		require.True(t, replay.rerank.custodyFailed)
		require.Empty(t, usage)
		require.Empty(t, logs.preserved, "a fatal clock conflict cannot run the deferred timing join")
		for _, x := range replay.rerank.wire {
			require.False(t, x.timed, "neither physical Decision clock may become an observed attempt")
		}
		replay.PreserveTimings(ctx, report) // actual fallback when logReader fails
		require.Nil(t, report.Scores[0].Timing)
		require.ErrorIs(t, replay.Finish(ctx, seed.Scope, seed.Canonical, report, func(string, any) error {
			t.Fatal("an ambiguous clock cannot emit a closed or partial report")
			return nil
		}), errDecisionProof)
		replay.PreserveTimings(ctx, report)
		require.Nil(t, report.Scores[0].Timing)
		require.Empty(t, report.ServerUsage)
		return
	}
	if collidingExchange != "" {
		require.ErrorIs(t, err, errDecisionExchangeCustody)
		require.NotContains(t, err.Error(), collidingExchange)
		failure := capture.FirstFailure()
		require.NotNil(t, failure)
		require.Equal(t, "ambiguous_decision_exchange_custody", failure.Reason)
		require.Empty(t, failure.ExchangeID)
		require.Empty(t, usage)
		require.ErrorIs(t, replay.finishRerank(ctx, report, func(string, any) error {
			t.Fatal("ambiguous custody cannot emit a comparable or lower-bound summary")
			return nil
		}), errDecisionProof)
		replay.PreserveTimings(ctx, report)
		require.Nil(t, report.Scores[0].Timing)
		require.Empty(t, report.ServerUsage)
		return
	}
	switch fault {
	case "orphan_exchange":
		require.ErrorContains(t, err, "unattributed or ambiguous rerank embedding exchange loss")
		return
	case "foreign_response":
		require.ErrorContains(t, err, "unowned_or_ambiguous_rerank_wire")
		return
	case "duplicate_response":
		require.Error(t, err, "an ambiguous response is corruption, not an owned missing body")
		return
	}
	require.NoError(t, err)
	require.Empty(t, usage, "even matched transport must remain private until the SDK roster is reconciled")
	require.True(t, len(replay.rerank.wire) == transport.ranked+transport.assessed, "physical proof did not close for every admitted request")
	require.Empty(t, replay.rerank.pending)
	require.Zero(t, replay.rerank.bytes)
	if probe != nil {
		reduced := s.TrialObservation.Hosts[0].Calls[0]
		joined := logs.preserved[reduced.CorrelationID]
		require.NotNil(t, joined)
		require.NotNil(t, joined.measured)
		probe(replay, q, reduced, *joined.measured, server.Bytes())
	}
	emit := func(name string, data any) error {
		if name != w.SummaryEvent {
			return fmt.Errorf("unexpected test summary event: %s", name)
		}
		return json.NewEncoder(&summary).Encode(data)
	}
	switch fault {
	case "empty_shortlist", "empty_target", "initial_optional_fallback", "target_optional_fallback", "assessment_unavailable", "assessment_no_clue":
		want := map[string]struct {
			stop                     string
			lookups, ranks, attempts int
			optional, target         bool
		}{
			"empty_shortlist":           {"empty", 1, 0, 0, false, false},
			"empty_target":              {"no_progress", 2, 1, 1, false, false},
			"initial_optional_fallback": {"initial_degraded", 1, 1, 0, true, false},
			"target_optional_fallback":  {"search_degraded", 2, 2, 1, true, true},
			"assessment_unavailable":    {"assessment_unavailable", 1, 1, 1, true, false},
			"assessment_no_clue":        {"no_clue", 1, 1, 1, false, false},
		}[fault]
		require.NoError(t, replay.finishRerank(ctx, report, emit))
		require.NoError(t, h.FinalizeReport(&report))
		s := report.Scores[0]
		require.Empty(t, s.RerankUnavailable)
		require.Nil(t, s.RerankPartial)
		require.NotNil(t, s.Rerank)
		require.True(t, s.Rerank.Complete)
		require.Len(t, s.Rerank.Calls, 1)
		call := s.Rerank.Calls[0]
		require.Equal(t, want.stop, call.Stop)
		require.Equal(t, want.lookups-1, call.AttemptedLookups)
		require.Equal(t, want.target, call.TargetDecisionFallback)
		require.Equal(t, want.optional, s.Rerank.OptionalFallbackOnly)
		require.Len(t, call.Lookups, want.lookups)
		require.Equal(t, want.ranks, call.Reranking.Requests)
		require.Equal(t, want.attempts, call.Assessment.Requests)
		require.Equal(t, call.Reranking.Requests, usage["decision_rerank"].Attempts)
		require.Equal(t, call.Assessment.Requests, usage["decision_assessment"].Attempts)
		switch fault {
		case "empty_shortlist":
			require.Equal(t, 1, call.Lookups[0].Skipped)
			require.Zero(t, call.Reranking.Tasks+call.Assessment.Tasks)
		case "empty_target":
			require.Equal(t, 1, call.Lookups[1].Skipped)
			require.Zero(t, call.Lookups[1].Reranking.Requests)
		case "initial_optional_fallback", "target_optional_fallback":
			last := call.Lookups[len(call.Lookups)-1]
			require.Equal(t, 1, last.Degraded)
			require.Equal(t, last.Before, last.After, "a real optional failure must retain the fixed shortlist order")
			require.Equal(t, 1, last.Reranking.Failed)
		case "assessment_unavailable":
			require.Equal(t, 1, call.Assessment.Failed)
			require.Zero(t, call.Assessment.ValidatedTasks)
		case "assessment_no_clue":
			require.Equal(t, 1, call.Assessment.ValidatedTasks)
		}
		return
	case "missing_final_hop_rank", "missing_target_hop_rank":
		require.True(t, hopping)
		private := replay.requests[calls[0].CorrelationID]
		require.NotNil(t, private.Hop.final)
		require.NotNil(t, private.Hop.steps[1].rank)
		lookups := 2
		if fault == "missing_final_hop_rank" {
			private.Hop.final = nil
		} else {
			private.Hop.steps[1].rank = nil
			lookups = 1
		}
		require.ErrorContains(t, replay.finishRerank(ctx, report, emit), "unavailable_rerank_proof_for_committed_questions")
		s := report.Scores[0]
		require.Equal(t, "replay_conflict", s.RerankUnavailable)
		require.Nil(t, s.Rerank)
		require.Nil(t, s.Membership)
		require.NotNil(t, s.Timing)
		require.NotNil(t, s.RerankPartial)
		require.Equal(t, "certified_lower_bound", s.RerankPartial.Scope)
		require.Len(t, s.RerankPartial.Calls, 1)
		prefix := s.RerankPartial.Calls[0]
		require.Equal(t, "prefix_only", prefix.Stop)
		require.Len(t, prefix.Lookups, lookups)
		require.Equal(t, lookups, prefix.Reranking.ValidatedTasks)
		require.Equal(t, lookups-1, prefix.Assessment.ValidatedTasks)
		require.Zero(t, prefix.AbandonedReranking.Requests)
		require.Equal(t, 2, usage["decision_rerank"].Attempts, "the independent HTTP census includes proved work outside the rank prefix")
		require.Equal(t, 2, usage["decision_assessment"].Attempts)
		require.Contains(t, summary.String(), `"partial_proof_questions":1`)
		require.Contains(t, summary.String(), `"unavailable_questions":1`)
		report.CaptureComplete = false
		require.NoError(t, h.FinalizeReport(&report))
		require.False(t, report.Complete)
		proveRerankFixtureCheckpointRecovery(t, m, q, len(seed.Corpus), report)
		return
	case "retired_clock/clean/before", "retired_clock/clean/after":
		require.Nil(t, capture.FirstFailure(), "unrelated local SQL damage is not a transport custody conflict")
		require.ErrorContains(t, replay.finishRerank(ctx, report, emit), "unavailable_rerank_proof_for_committed_questions")
		require.Equal(t, 2, transport.ranked)
		require.Equal(t, 1, usage["decision_rerank"].Attempts, "count the intact first request, not the retired clock")
		require.EqualValues(t, 71, usage["decision_rerank"].Input)
		require.Equal(t, 2, transport.embedded)
		require.Equal(t, 1, usage["embedding"].Attempts)
		s := report.Scores[0]
		require.Equal(t, "timing_unavailable", s.RerankUnavailable)
		require.Nil(t, s.Rerank)
		require.NotNil(t, s.RerankPartial)
		require.Len(t, s.RerankPartial.Calls, 1)
		require.Equal(t, 0, s.RerankPartial.Calls[0].Call)
		return
	case "wrong_initial_recall_id", "wrong_later_recall_id", "wrong_recall_id_after_lost_embedding":
		o := report.Scores[0].TrialObservation
		j := 1
		if fault == "wrong_initial_recall_id" {
			j = 0 // both reduced SDK copies change, but the retained initial result does not
		}
		wrong := "rec_" + uuid.NewString()
		o.Hosts[0].Calls[j].Result["recall_id"] = wrong
		require.NotEmpty(t, logs.preserved, "a verified clock exists before custody reconciliation")
		require.ErrorIs(t, replay.Finish(ctx, seed.Scope, seed.Canonical, report, emit), errDecisionProof)
		require.Nil(t, replay.rerank, "exercise actual teardown before the fallback checkpoint")
		require.Empty(t, summary.Bytes())
		require.Empty(t, report.ServerUsage, "a conflicting result cannot publish any transport census")
		require.NotEmpty(t, logs.calls, "no timing records are consumed on failed custody")
		require.False(t, logs.rerankCensusPublished)
		replay.PreserveTimings(ctx, report)
		require.Nil(t, report.Scores[0].Timing)
		return
	case "lost_sdk_body":
		// The already echoed physical correlation can still bind a closed
		// server attempt when the caller could not read the result body.
		later := &report.Scores[0].TrialObservation.Hosts[0].Calls[1]
		later.Result = nil
		later.Error = "synthetic SDK could not read response"
		report.Scores[0].Completed, report.Scores[0].TrialOutcome.Failure = false, "reader_error"
		require.ErrorContains(t, replay.finishRerank(ctx, report, emit), "unavailable_rerank_proof_for_committed_questions")
		require.Equal(t, "call_failed", report.Scores[0].RerankUnavailable)
		require.Nil(t, report.Scores[0].Rerank)
		require.Equal(t, 2, report.ServerUsage["decision_rerank"].Attempts)
		require.Contains(t, summary.String(), `"unavailable_questions":1`)
		return
	case "missing_embedding_clock", "duplicate_embedding_clock", "competing_embedding_clock", "contradictory_embedding_outcome",
		"missing_embedding_query_parent", "missing_target_embedding_clock":
		require.Nil(t, capture.FirstFailure(), "a local unusable clock is not a global roster conflict")
		require.ErrorContains(t, replay.finishRerank(ctx, report, emit), "unavailable_rerank_proof_for_committed_questions")
		require.Equal(t, "timing_unavailable", report.Scores[0].RerankUnavailable)
		require.Nil(t, report.Scores[0].Rerank)
		e := report.ServerUsage["embedding"]
		require.Equal(t, 2, transport.embedded, "both synthetic HTTP bodies were really captured")
		require.Equal(t, 1, e.Attempts, "only the independent earlier HTTP clock attests an attempt")
		require.Zero(t, e.Unavailable, "the unbound body supplies neither an attempt nor usage")
		require.Equal(t, 1, e.InputAttempts)
		require.Equal(t, 1, e.TotalAttempts)
		require.EqualValues(t, 3, e.Input)
		require.EqualValues(t, 3, e.Total)
		return
	}
	if fault == "orphan_call" {
		// The independent server timing may locate the loss, but only an
		// actual committed reader observation is allowed to claim that call.
		s := &report.Scores[0]
		s.MemoryCalls = 1
		s.TrialObservation.Hosts[0].Calls = s.TrialObservation.Hosts[0].Calls[:1]
		require.ErrorIs(t, replay.finishRerank(ctx, report, emit), errDecisionProof)
		require.Empty(t, summary.Bytes())
		require.Empty(t, s.RerankUnavailable)
		require.Empty(t, report.ServerUsage, "the fatal unclaimed call must not project a public physical census")
		return
	}
	if fault != "" && fault != "wide_shortlist" {
		require.Nil(t, capture.FirstFailure(), "owned capture loss must allow the stopped replay")
		require.ErrorContains(t, replay.finishRerank(ctx, report, emit), "unavailable_rerank_proof_for_committed_questions")
		report.CaptureComplete = false
		require.NoError(t, h.FinalizeReport(&report))
		require.False(t, report.Complete)
		require.Equal(t, 1, report.CompletedAnswers)
		require.Equal(t, 1, report.ExpectedAnswers)
		e := usage["embedding"]
		require.Equal(t, 2, e.Attempts, "both independently matched actual embedding requests are counted")
		require.Equal(t, 1, e.Unavailable, "the lost reply names one observed attempt with unknown usage")
		require.Equal(t, 1, e.InputAttempts)
		require.Equal(t, 1, e.TotalAttempts)
		require.Zero(t, e.OutputAttempts)
		require.EqualValues(t, 3, e.Input, "do not infer usage from the unobserved reply")
		require.EqualValues(t, 3, e.Total)
		require.Equal(t, 2, report.ServerUsage["decision_rerank"].Attempts, "ranking proof loss cannot suppress independently verified Decision HTTP")
		require.Equal(t, transport.ranked, report.ServerUsage["decision_rerank"].Attempts)
		require.Equal(t, transport.assessed, report.ServerUsage["decision_assessment"].Attempts)
		public := string(encodeRerankFixture(t, report))
		require.Contains(t, public, "\"decision_rerank\":{\"attempts\":2")
		s := report.Scores[0]
		require.Equal(t, "timing_unavailable", s.RerankUnavailable)
		require.Nil(t, s.Rerank)
		require.Nil(t, s.Membership)
		require.Nil(t, s.Timing)
		require.Contains(t, summary.String(), "\"questions\":1")
		require.Contains(t, summary.String(), "\"unavailable_questions\":1")
		if fault == "missing_target_response" {
			require.Nil(t, s.RerankPartial, "an incomplete call clock proves no complete lookup partition")
			require.Equal(t, 2, report.ServerUsage["decision_assessment"].Attempts)
			require.Contains(t, summary.String(), "\"partial_proof_questions\":0")
		} else {
			require.NotNil(t, s.RerankPartial)
			require.Equal(t, "certified_lower_bound", s.RerankPartial.Scope)
			require.Len(t, s.RerankPartial.Calls, 1)
			first := s.RerankPartial.Calls[0]
			require.Equal(t, 0, first.Call)
			require.Equal(t, 1, first.Reranking.ValidatedTasks)
			require.Len(t, first.Lookups, 1)
			require.Contains(t, summary.String(), "\"partial_proof_questions\":1")
		}
		for _, raw := range []string{calls[0].CorrelationID, calls[len(calls)-1].CorrelationID, replayFixtureFollowup, replayFixtureKey} {
			require.NotContains(t, summary.String(), raw)
		}
		if fault == "missing_response" {
			proveRerankFixtureCheckpointRecovery(t, m, q, len(seed.Corpus), report)
		}
		return
	}
	require.NoError(t, replay.finishRerank(ctx, report, emit))
	require.NoError(t, h.FinalizeReport(&report))
	require.True(t, report.Complete)
	require.Equal(t, 1, report.CompletedAnswers)
	measured := report.Scores[0]
	require.Nil(t, measured.TrialObservation)
	require.Empty(t, measured.RerankUnavailable)
	require.Nil(t, measured.RerankPartial)
	require.NotNil(t, measured.Rerank)
	require.NotNil(t, measured.Membership)
	require.NotNil(t, measured.Timing)
	require.True(t, measured.Rerank.Complete)
	require.Equal(t, "verified", measured.Rerank.FinalUnion)
	require.Len(t, measured.Rerank.Calls, len(calls))
	require.Equal(t, 2, measured.Timing.Version)
	if hopping {
		c := measured.Rerank.Calls[0]
		require.Equal(t, "sufficient", c.Stop)
		require.Equal(t, 2, c.Rounds)
		require.Equal(t, 1, c.AttemptedLookups)
		require.Len(t, c.Lookups, 2)
		require.Equal(t, 2, c.Reranking.Requests)
		require.Equal(t, 2, c.Reranking.ValidatedTasks)
		require.Equal(t, 2, c.Assessment.Requests)
		require.Equal(t, 2, c.Assessment.ValidatedTasks)
		for _, lookup := range c.Lookups {
			require.Equal(t, 1, lookup.Reranking.ValidatedTasks)
			require.Equal(t, "disabled", lookup.Grouping)
		}
		require.Equal(t, 6, measured.Timing.Calls[0].ProviderAttempts)
		require.Equal(t, 0.5, c.Lookups[0].After.Recall[2])
		require.Equal(t, 0.5, c.Lookups[1].After.Recall[2])
		require.Equal(t, 1.0, measured.Recall10)
	} else {
		for i, c := range measured.Rerank.Calls {
			require.Equal(t, i, c.Call)
			require.Equal(t, "off", c.Stop)
			require.Len(t, c.Lookups, 1)
			require.Equal(t, 1, c.Reranking.Requests)
			require.Equal(t, 1, c.Reranking.ValidatedTasks)
			require.Equal(t, 1, c.Lookups[0].Reranking.ValidatedTasks)
			require.Equal(t, "disabled", c.Lookups[0].Grouping)
			require.Zero(t, c.Assessment.Requests)
			require.Equal(t, 2, measured.Timing.Calls[i].ProviderAttempts)
		}
		first := measured.Rerank.Calls[0].Lookups[0]
		require.Zero(t, first.Before.Recall[2])
		require.Equal(t, 1.0, first.After.Recall[0])
		require.Equal(t, 1.0, measured.Recall10)
		require.Zero(t, measured.Rerank.Calls[1].Lookups[0].After.Recall[2])
	}
	require.Equal(t, 2, transport.embedded)
	require.Equal(t, transport.ranked, usage["decision_rerank"].Attempts)
	require.Equal(t, transport.assessed, usage["decision_assessment"].Attempts)
	var counts struct {
		Questions    int            `json:"questions"`
		Unavailable  int            `json:"unavailable_questions"`
		Dispositions map[string]int `json:"dispositions"`
	}
	require.NoError(t, json.Unmarshal(summary.Bytes(), &counts))
	require.Equal(t, 1, counts.Questions)
	require.Zero(t, counts.Unavailable)
	require.Equal(t, 2, counts.Dispositions["scored"])
	closed := encodeRerankFixture(t, report)
	for _, body := range [][]byte{closed, summary.Bytes()} {
		require.False(t, bytes.Contains(body, []byte(space.ID.String())) || bytes.Contains(body, []byte(replayFixtureQuestion)) ||
			bytes.Contains(body, []byte(replayFixtureClue)) || bytes.Contains(body, []byte(winner)) ||
			bytes.Contains(body, []byte(initial.CorrelationID)) || bytes.Contains(body, []byte(replayFixtureKey)),
			"closed result retained a protected fixture value")
	}
	require.NotContains(t, runner.String(), replayFixtureKey)
	proveRerankFixtureCheckpointRecovery(t, m, q, len(seed.Corpus), report)
}

// Append a second authenticated physical completion without adding another
// actual HTTP exchange, including damage in the first occurrence before it
// can supply closed usage.
func collideFixtureDecisionCompletion(t *testing.T, recorded []byte, corr, fault string) ([]byte, string) {
	t.Helper()
	rows := bytes.Split(recorded, []byte("\n"))
	var rival []byte
	var collision string
	for i, raw := range rows {
		if len(raw) == 0 {
			continue
		}
		var h decisionLogHeader
		var event struct {
			Message string `json:"msg"`
		}
		require.NoError(t, json.Unmarshal(raw, &event))
		if event.Message != w.DecisionExchangeEvent {
			continue
		}
		require.NoError(t, json.Unmarshal(raw, &h))
		if h.Correlation != corr || timingCorrelation(h.Exchange) == "" {
			continue
		}
		var f map[string]json.RawMessage
		var e w.ExchangeReceipt
		require.NoError(t, json.Unmarshal(raw, &f))
		require.NoError(t, json.Unmarshal(h.Decision, &e))
		require.True(t, e.Dispatched)
		require.Equal(t, h.Exchange, e.ExchangeID)
		collision = e.ExchangeID
		switch fault {
		case "duplicate_decision_completion":
			rival = raw
		case "conflicting_decision_completion":
			e.ElapsedUS++
			f["decision_receipt"] = encodeRerankFixture(t, e)
			rival = encodeRerankFixture(t, f)
		case "damaged_first_decision_completion":
			e.ElapsedUS = -1
			f["decision_receipt"] = encodeRerankFixture(t, e)
			rows[i], rival = encodeRerankFixture(t, f), raw
		case "rival_outer_exchange":
			f["exchange_id"] = encodeRerankFixture(t, uuid.NewString())
			rival = encodeRerankFixture(t, f)
		case "rival_decision_slot", "rival_decision_task_scope":
			e.ExchangeID = uuid.NewString()
			f["exchange_id"] = encodeRerankFixture(t, e.ExchangeID)
			if fault == "rival_decision_task_scope" {
				e.Attempt++ // don't exercise the repeated-slot check
				e.SpaceID = uuid.NewString()
			}
			f["decision_receipt"] = encodeRerankFixture(t, e)
			// Place this before even the valid task terminal has arrived.
			return bytes.Join(slices.Insert(rows, i+1, encodeRerankFixture(t, f)), []byte("\n")), collision
		default:
			t.Fatal("unexpected synthetic collision variant")
		}
		break
	}
	require.NotEmpty(t, rival)
	require.NotEmpty(t, collision)
	return bytes.Join(append(rows, rival, nil), []byte("\n")), collision
}

// Keep the second call's MCP envelope exact but make its SQL offsets
// unavailable. Optionally give that retired envelope a positive rival of
// the first call's physical or logical Decision clock.
func retireFixtureDecisionClock(t *testing.T, recorded []byte, first, later, kind string, sqlBefore bool) []byte {
	t.Helper()
	rows := bytes.Split(recorded, []byte("\n"))
	sqlAt, mcpAt := -1, -1
	var badSQL []byte
	var rival stageInterval
	var laterFields map[string]json.RawMessage
	for i, raw := range rows {
		if len(raw) == 0 {
			continue
		}
		var f map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &f))
		var msg, corr string
		_ = json.Unmarshal(f["msg"], &msg)
		_ = json.Unmarshal(f["correlation_id"], &corr)
		switch {
		case corr == first && msg == "mcp_tool_timing" && kind != "clean":
			var clock timingRecord
			require.NoError(t, json.Unmarshal(raw, &clock))
			stage := "rerank_http"
			if kind == "task" {
				stage = "decision_task"
			}
			j := slices.IndexFunc(clock.Intervals, func(p stageInterval) bool { return p.Stage == stage })
			require.NotEqual(t, -1, j)
			rival = clock.Intervals[j]
		case corr == later && msg == "eval_sql_intervals":
			require.Equal(t, -1, sqlAt)
			sqlAt = i
			f["sql_offsets_us"] = []byte("[]")
			badSQL = encodeRerankFixture(t, f)
		case corr == later && msg == "mcp_tool_timing":
			require.Equal(t, -1, mcpAt)
			mcpAt, laterFields = i, f
		}
	}
	require.NotEqual(t, -1, sqlAt)
	require.NotEqual(t, -1, mcpAt)
	if kind != "clean" {
		require.NotEmpty(t, rival.Stage)
		rival.Offset = 0
		if kind == "cross" {
			rival.Stage, rival.DecisionHTTP = "lexical", nil
		}
		var laterClock timingRecord
		require.NoError(t, json.Unmarshal(rows[mcpAt], &laterClock))
		laterClock.Intervals = append(laterClock.Intervals, rival)
		laterFields["intervals"] = encodeRerankFixture(t, laterClock.Intervals)
		laterFields["interval_count"] = encodeRerankFixture(t, len(laterClock.Intervals))
		laterFields["elapsed_us"] = encodeRerankFixture(t, max(laterClock.Elapsed, rival.Duration))
	}
	imcp := encodeRerankFixture(t, laterFields)
	if sqlBefore {
		rows[min(sqlAt, mcpAt)], rows[max(sqlAt, mcpAt)] = badSQL, imcp
	} else {
		rows[min(sqlAt, mcpAt)], rows[max(sqlAt, mcpAt)] = imcp, badSQL
	}
	return bytes.Join(rows, []byte("\n"))
}

// Change only the one independently captured clock or its enclosing query
// interval. All authenticated generic embedding bodies remain intact.
func alterFixtureEmbeddingClock(t *testing.T, recorded []byte, corr, query, fault string) []byte {
	t.Helper()
	rows := bytes.Split(recorded, []byte("\n"))
	exchange := fixtureEmbeddingExchange(t, rows, corr, query)
	changed := 0
	for i, raw := range rows {
		if len(raw) == 0 {
			continue
		}
		var f map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &f))
		var msg, actor string
		_ = json.Unmarshal(f["msg"], &msg)
		_ = json.Unmarshal(f["correlation_id"], &actor)
		if msg != "mcp_tool_timing" || actor != corr {
			continue
		}
		var spans []stageInterval
		require.NoError(t, json.Unmarshal(f["intervals"], &spans))
		j := slices.IndexFunc(spans, func(p stageInterval) bool { return p.Stage == "embedding_http" && p.Exchange == exchange })
		require.NotEqual(t, -1, j, "must alter an actual synthetic embedding interval")
		switch fault {
		case "missing_embedding_clock":
			spans = slices.Delete(spans, j, j+1)
		case "duplicate_embedding_clock":
			spans = append(spans, spans[j])
		case "competing_embedding_clock":
			spans[j].Stage = "lexical"
		case "contradictory_embedding_outcome":
			require.Equal(t, "success", spans[j].Outcome)
			spans[j].Outcome = "error"
		case "missing_embedding_query_parent":
			http := spans[j]
			k := slices.IndexFunc(spans, func(p stageInterval) bool {
				return p.Stage == "query_embedding" && p.Offset <= http.Offset && p.Offset+p.Duration+1 >= http.Offset+http.Duration
			})
			require.NotEqual(t, -1, k)
			spans = slices.Delete(spans, k, k+1)
		default:
			t.Fatal("unexpected embedding timing variant")
		}
		f["intervals"] = encodeRerankFixture(t, spans)
		f["interval_count"] = encodeRerankFixture(t, len(spans))
		rows[i] = encodeRerankFixture(t, f)
		changed++
	}
	require.Equal(t, 1, changed)
	return bytes.Join(rows, []byte("\n"))
}

func fixtureEmbeddingExchange(t *testing.T, rows [][]byte, corr, query string) string {
	t.Helper()
	var exchange string
	for _, raw := range rows {
		if len(raw) == 0 {
			continue
		}
		var f map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &f))
		var msg, direction, owner, id string
		_ = json.Unmarshal(f["msg"], &msg)
		_ = json.Unmarshal(f["direction"], &direction)
		_ = json.Unmarshal(f["correlation_id"], &owner)
		_ = json.Unmarshal(f["exchange_id"], &id)
		if msg != "ai_exchange_payload" || direction != "request" || owner != corr {
			continue
		}
		var chunk observability.DiagnosticBodyChunk
		require.NoError(t, json.Unmarshal(f["payload_chunk"], &chunk))
		var req struct{ Input []string }
		if json.Unmarshal([]byte(chunk.Body), &req) == nil && slices.Equal(req.Input, []string{query}) {
			require.Empty(t, exchange)
			exchange = id
		}
	}
	require.NotEmpty(t, exchange, "bind source mutation to the independently observed embedding")
	return exchange
}

// Alter exactly the later embedding response captured by a real in-process
// production adapter. The first call, independent timing, signed actor scope,
// typed Decision records, and committed observation are otherwise intact.
func alterFixtureEmbeddingResponse(t *testing.T, recorded []byte, corr, fault string) []byte {
	t.Helper()
	var out bytes.Buffer
	request, response := 0, 0
	otherExchange, otherTeam := uuid.NewString(), uuid.NewString()
	targetExchange := ""
	if fault == "missing_target_response" {
		targetExchange = fixtureEmbeddingExchange(t, bytes.Split(recorded, []byte("\n")), corr, replayFixtureQuestion+" "+replayFixtureClue)
	}
	for _, raw := range bytes.Split(recorded, []byte("\n")) {
		if len(raw) == 0 {
			continue
		}
		var f map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &f))
		var msg, owner, direction, id string
		_ = json.Unmarshal(f["exchange_id"], &id)
		_ = json.Unmarshal(f["msg"], &msg)
		_ = json.Unmarshal(f["correlation_id"], &owner)
		_ = json.Unmarshal(f["direction"], &direction)
		if msg == "ai_exchange_payload" && owner == corr && (targetExchange == "" || targetExchange == id) {
			switch direction {
			case "request":
				request++
				if fault == "orphan_exchange" {
					f["exchange_id"] = encodeRerankFixture(t, otherExchange)
					raw = encodeRerankFixture(t, f)
				}
			case "response":
				response++
				switch fault {
				case "missing_response", "missing_target_response", "orphan_exchange", "orphan_call":
					continue
				case "truncated_response":
					if response > 1 {
						continue
					}
				case "declared_loss":
					f["capture_state"] = encodeRerankFixture(t, "unavailable")
					raw = encodeRerankFixture(t, f)
				case "foreign_response":
					f["team_id"] = encodeRerankFixture(t, otherTeam)
					raw = encodeRerankFixture(t, f)
				case "duplicate_response":
					out.Write(raw)
					out.WriteByte('\n')
				}
			}
		}
		out.Write(raw)
		out.WriteByte('\n')
	}
	require.Positive(t, request)
	require.Greater(t, response, 1, "the loss fixture must include multiple protected body chunks")
	return out.Bytes()
}

// Mirror only the closed reader-observation boundary in the test package.
// The raw result, candidate/task proof, HTTP timing, ranks and cost are not
// invented: all came from the real call above and remain independently replayed.
func digestReplayFixtureObservation(t *testing.T, q h.Question, host h.HostResult) *h.Observation {
	t.Helper()
	rows := make([]h.MemoryCall, len(host.Calls))
	for i, c := range host.Calls {
		results, ok := c.Result["results"].([]any)
		require.True(t, ok)
		hashes := make([]map[string]any, 0, len(results))
		for j, raw := range results {
			row, ok := raw.(map[string]any)
			require.True(t, ok)
			passage, exists := row["context"].(string)
			require.NotContains(t, row, "rank", "the production MCP Evidence projection is ordered and does not expose internal ranks")
			require.True(t, exists && row["equivalents_truncated"] == false && row["context_truncated"] != true,
				"incorrect exact public Recall result")
			eq, eqOK := row["equivalent_evidence_ids"].([]any)
			require.True(t, eqOK)
			require.Empty(t, eq)
			hashes = append(hashes, map[string]any{"id": row["evidence_id"], "sha256": hashBytes([]byte(passage)), "space_kind": row["space_kind"], "rank": j + 1, "exact": true})
		}
		c.Result = map[string]any{"recall_id": c.Result["recall_id"], "results": hashes, "degradations": c.Result["degradations"], "search_states": c.Result["search_states"]}
		rows[i] = c
	}
	host.Calls, host.Answer, host.Citations = rows, "", nil
	return &h.Observation{QuestionID: q.ID, Condition: "off", Initial: rows[0], Hosts: []h.HostResult{host}}
}

func newRerankReplayCorpus(strategy string, wide bool) (requestctx.Actor, domain.MemorySpaceAccess, *h.RetrievalSeed, *rerankFixtureStore, string, h.Question) {
	credential := uuid.New()
	space := domain.MemorySpaceAccess{ID: uuid.New(), Kind: domain.MemorySpaceTeamShared, Generation: 1}
	a := requestctx.Actor{TeamID: uuid.New(), OwnerID: uuid.New(), IdentityID: uuid.New(), MembershipID: uuid.New(), CredentialID: &credential,
		AuthMethod: "api_key", Grants: []string{"read"}, AllowedSpaces: []domain.MemorySpaceAccess{space}}
	scope := h.Scope{TeamID: a.TeamID.String(), OwnerID: a.OwnerID.String(), CredentialID: credential.String(), SpaceID: space.ID.String(), Generation: space.Generation}
	f := &rerankFixtureStore{scope: scope, rows: map[string]rc.RecallEvidenceHit{},
		contract: sc.ActiveSearchContract{SearchIndexGenerationID: uuid.NewString(), IndexGeneration: 3, EmbeddingContractID: uuid.NewString(),
			EmbeddingDimensions: 1536, EmbeddingModel: "text-embedding-3-small", IndexStrategy: string(domain.VectorIndexExact)}}
	seed := &h.RetrievalSeed{Scope: scope, RerankMetadata: map[string]h.RerankEvidenceMetadata{},
		Canonical: map[string]h.CanonicalEvidence{}, Corpus: map[string]h.CorpusItem{},
		Mapping: h.KnowledgeMapping{Partitions: map[string][]h.ImportedPartition{}}}
	add := func(source, text string) string {
		id := uuid.NewString()
		created := time.Unix(1700000000, 0).UTC()
		f.rows[id] = rc.RecallEvidenceHit{TeamID: scope.TeamID, SpaceKind: "team_shared", EvidenceID: id, Context: text, Source: "synthetic fixture",
			SourceType: "manual", CreatedAt: created, SearchState: "current", EquivalentEvidenceIDs: []string{}}
		seed.Canonical[id] = h.CanonicalEvidence{SourceID: source, Content: text}
		seed.RerankMetadata[id] = h.RerankEvidenceMetadata{Source: "synthetic fixture", SourceType: "manual", CreatedAt: created}
		seed.Corpus[source] = h.CorpusItem{SourceDocID: source, Content: text}
		seed.Mapping.Partitions[source] = []h.ImportedPartition{{EvidenceID: id, SpanStart: 0, SpanEnd: len([]rune(text)), ContentHash: hashBytes([]byte(text))}}
		return id
	}
	q := h.Question{ID: "hotpotqa:0", Query: replayFixtureQuestion, Answers: []string{replayFixtureAnswer}, GoldSources: []string{"fixture-support"}}
	winner := ""
	if strategy == w.StrategyDecisionHop {
		f.initial = []string{add("fixture-parent", replayFixtureClue+".")}
		if wide {
			for i := range 10 {
				f.initial = append(f.initial, add("fixture-filler-"+strconv.Itoa(i), fmt.Sprintf("Rowan project reference record %d", i)))
			}
		}
		f.target = add("fixture-support", "The registry lists Seattle.")
		winner = f.target
		q.GoldSources = append(q.GoldSources, "fixture-parent")
	} else {
		for i := range 10 {
			f.initial = append(f.initial, add("fixture-filler-"+strconv.Itoa(i), fmt.Sprintf("Rowan project reference record %d", i)))
		}
		winner = add("fixture-support", "The registry lists Seattle.")
		f.initial = append(f.initial, winner)
	}
	return a, space, seed, f, winner, q
}

func rerankReplayManifest(t *testing.T, strategy, policy string) h.Manifest {
	t.Helper()
	sha := strings.Repeat("a", 40)
	b := w.JobBinding{Version: w.JobBindingVersion, WorkflowRunID: "777", RunAttempt: 1, JobID: "91", HeadRef: "refs/heads/replay-fixture",
		WorkflowSHA: sha}
	m := h.Manifest{Version: w.RuntimeManifestVersion, WorkflowRunID: b.WorkflowRunID, RerankBinding: b, Dataset: "hotpotqa",
		Mode: "live", Operation: "run", Phase: "answers", Condition: "off", Strategy: strategy, PR: "1081",
		SourceRevision: sha, RegistryHash: strings.Repeat("b", 64), EmbeddingModel: "text-embedding-3-small", EmbeddingDimensions: 1536,
		AnswerWorkers: 6, Model: "dense-mem-testing", ContextWindowTokens: 500000,
		Image:          "ghcr.io/markhuangai/dense-mem-preview:test-1081@sha256:" + strings.Repeat("c", 64),
		SeedImage:      "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + strings.Repeat("d", 64),
		HopMappingHash: strings.Repeat("e", 64), HopCanonicalHash: strings.Repeat("f", 64),
		ModelDeadline: time.Unix(1800000000, 0).UTC(), OutputDir: filepath.Join(t.TempDir(), "public"),
		TrialIdentity: h.TrialIdentity{RecallTrial: w.Trial, ReaderPolicy: policy, BaseRevision: strings.Repeat("b", 40), SourceRepository: "markhuangai/dense-mem",
			RunAttempt: 1, SeedVersion: "20260102T000000000Z-v1.2.3", ManifestHash: strings.Repeat("a", 64)},
	}
	m.RunID = m.DatasetRunID()
	return m
}

func encodeRerankFixture(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

func rerankFixtureHas(call h.MemoryCall, id string) bool {
	rows, _ := call.Result["results"].([]any)
	return slices.ContainsFunc(rows, func(entry any) bool {
		row, _ := entry.(map[string]any)
		return row["evidence_id"] == id
	})
}

// A test only runs one question per path. Exercise the real hosted recovery
// validator with the entire synthetic 1,000-question roster, but exactly one
// committed score and its measured, hash-linked sidecar. Recovery must not
// invent success for the other 999 or omit the already closed measurement.
func proveRerankFixtureCheckpointRecovery(t *testing.T, m h.Manifest, q h.Question, corpusCount int, closed h.Report) {
	t.Helper()
	b := m.RerankBinding
	pins := map[string]map[string]string{}
	for _, dataset := range []string{"hotpotqa", "musique", "2wikimultihopqa", "nq_rear", "popqa"} {
		pins[dataset] = map[string]string{"image": m.SeedImage, "canonical_sha256": m.HopCanonicalHash, "mapping_sha256": m.HopMappingHash}
	}
	for k, v := range map[string]string{
		"GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted", "GITHUB_RUN_ID": b.WorkflowRunID, "GITHUB_RUN_ATTEMPT": "1",
		"GITHUB_REPOSITORY": m.SourceRepository, "GITHUB_REF": b.HeadRef, "GITHUB_SHA": m.SourceRevision, "GITHUB_WORKFLOW_SHA": m.SourceRevision,
		"EVAL_RERANK_JOB_BINDING": string(encodeRerankFixture(t, b)), "EVAL_PINNED_SEEDS": string(encodeRerankFixture(t, pins)),
		"EVAL_MODEL_DEADLINE_EPOCH": strconv.FormatInt(m.ModelDeadline.Unix(), 10), "EVAL_BASE_REVISION": m.BaseRevision, "EVAL_SOURCE_REVISION": m.SourceRevision,
		"EVAL_IMAGE": m.Image, "EVAL_SOURCE_REPOSITORY": m.SourceRepository, "EVAL_PR_NUMBER": m.PR, "EVAL_RECALL_TRIAL": m.RecallTrial,
		"EVAL_TRIAL_STRATEGY": m.Strategy, "EVAL_READER_POLICY": m.ReaderPolicy, "EVAL_DATASET": m.Dataset,
		"EVAL_MODE": m.Mode, "EVAL_PHASE": m.Phase, "EVAL_RETRIEVAL_PASS": "", "EVAL_MANIFEST_SHA256": m.ManifestHash,
		"EVAL_SEED_VERSION": m.SeedVersion, "EVAL_SEED_IMAGE": m.SeedImage, "EVAL_ANSWER_WORKERS": "6",
	} {
		t.Setenv(k, v)
	}
	roster := make([]h.Question, 1000)
	for i := range roster {
		roster[i] = q
		roster[i].ID = m.Dataset + ":" + strconv.Itoa(i)
	}
	temp, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("RUNNER_TEMP", temp)
	base := filepath.Join(temp, "dense-mem-eval-"+m.RunID)
	m.OutputDir = filepath.Join(base, "public")
	directory := filepath.Join(base, "score-checkpoint")
	require.NoError(t, os.MkdirAll(directory, 0o700))
	require.NoError(t, os.MkdirAll(m.OutputDir, 0o700))
	checkpoint := func(name string, body []byte) {
		require.NoError(t, os.WriteFile(filepath.Join(directory, name), body, 0o600))
	}
	header := h.NewReport(m, corpusCount, len(roster))
	header.ImportedRows = corpusCount
	header.Identity.CanonicalHash, header.Identity.MappingHash = m.HopCanonicalHash, m.HopMappingHash
	headerBody := encodeRerankFixture(t, header)
	headerHash := hashBytes(headerBody)
	checkpoint("verified-seed.json", headerBody)

	measured := closed.Scores[0]
	frozen := measured
	frozen.Rerank, frozen.RerankPartial, frozen.Membership, frozen.Timing = nil, nil, nil, nil
	frozen.RerankUnavailable = ""
	frozenHash := hashBytes(encodeRerankFixture(t, frozen))
	checkpoint("0000-"+m.ReaderPolicy+".json", encodeRerankFixture(t, map[string]any{"verified_seed_sha256": headerHash,
		"question_ordinal": 0, "score": frozen, "score_sha256": frozenHash}))
	// The hash is of the closed measurement schema plus the immutable seed
	// header, not of the surrounding map order or an independently built score.
	type measuredRow struct {
		Rerank      *h.RerankMeasurement        `json:"rerank,omitempty"`
		Partial     *h.RerankPartialMeasurement `json:"rerank_partial,omitempty"`
		Unavailable string                      `json:"rerank_unavailable,omitempty"`
		ScoreHash   string                      `json:"score_sha256"`
		Membership  *h.SourceMembership         `json:"membership"`
		Timing      *h.TrialTiming              `json:"timing"`
	}
	// The completed measurement sidecar covers the entire roster. An
	// interrupted hosted cell writes this exact per-row timing sidecar.
	rows := map[string]measuredRow{q.ID: {Rerank: measured.Rerank, Partial: measured.RerankPartial,
		Unavailable: measured.RerankUnavailable, ScoreHash: frozenHash, Membership: measured.Membership, Timing: measured.Timing}}
	saveRows := func() {
		sum := hashBytes(encodeRerankFixture(t, []any{"hop-authenticated-timing-v1", headerHash, rows}))
		checkpoint("trial-measurements.json", encodeRerankFixture(t, map[string]any{"rows": rows, "sha256": sum, "partial": true}))
	}
	saveRows()
	legacyID := uuid.NewString()
	legacyFailure := h.CaptureFailure{Kind: "ai_exchange_payload", Reason: "foreign_fixture_wire", Source: "server_log", Sequence: 12, ExchangeID: legacyID}
	checkpoint("capture-failure.json", encodeRerankFixture(t, map[string]any{"verified_seed_sha256": headerHash, "failure": legacyFailure}))
	publicCopy := filepath.Join(base, "verified-public", "scores.json")
	// The hosted publication entry point rejects an unrelated destination
	// and incomplete private input without ever emitting an uploadable copy.
	outside := m
	outside.OutputDir = filepath.Join(temp, "public")
	_, _, err = h.RecoverRerankForPublication(outside, corpusCount, roster)
	require.Error(t, err)
	terminalInput := filepath.Join(m.OutputDir, "scores.json")
	require.NoError(t, os.WriteFile(terminalInput, []byte("{}"), 0o600))
	_, _, err = h.RecoverRerankForPublication(m, corpusCount, roster)
	require.ErrorContains(t, err, "different identity")
	require.NoFileExists(t, publicCopy)
	require.NoError(t, os.Remove(terminalInput))

	recovered, wrote, err := h.RecoverRerankForPublication(m, corpusCount, roster)
	require.NoError(t, err)
	require.True(t, wrote)
	publishedBytes, err := os.ReadFile(publicCopy)
	require.NoError(t, err)
	var published h.Report
	require.NoError(t, json.Unmarshal(publishedBytes, &published))
	require.False(t, published.CaptureComplete || published.Complete)
	require.Equal(t, 1000, published.ExpectedAnswers)
	require.Equal(t, 1, published.CompletedAnswers)
	require.Equal(t, "protected_capture", published.CaptureFailure.Kind)
	require.Equal(t, "capture_incomplete", published.CaptureFailure.Reason)
	require.NotContains(t, string(publishedBytes), legacyID)
	_, _, err = h.RecoverRerankForPublication(m, corpusCount, roster)
	require.Error(t, err, "a prior projection must never be overwritten")
	after, err := os.ReadFile(publicCopy)
	require.NoError(t, err)
	require.Equal(t, publishedBytes, after)
	require.False(t, recovered.Complete || recovered.CaptureComplete)
	require.NotNil(t, recovered.CaptureFailure)
	require.Empty(t, recovered.CaptureFailure.ExchangeID)
	require.Equal(t, legacyFailure.Reason, recovered.CaptureFailure.Reason)
	require.Equal(t, legacyFailure.Sequence, recovered.CaptureFailure.Sequence)
	for _, artifact := range []string{filepath.Join(m.OutputDir, "scores.json"), filepath.Join(directory, "capture-failure.json")} {
		b, readErr := os.ReadFile(artifact)
		require.NoError(t, readErr)
		require.NotContains(t, string(b), legacyID)
		require.NotContains(t, string(b), "\"exchange_id\"")
	}
	require.Equal(t, 1000, recovered.ExpectedAnswers)
	require.Equal(t, 1, recovered.CompletedAnswers)
	require.Len(t, recovered.Scores, 1)
	require.Equal(t, measured.Rerank, recovered.Scores[0].Rerank)
	require.Equal(t, measured.RerankPartial, recovered.Scores[0].RerankPartial)
	require.Equal(t, measured.RerankUnavailable, recovered.Scores[0].RerankUnavailable)
	require.Equal(t, measured.Timing, recovered.Scores[0].Timing)
	require.Equal(t, measured.Membership, recovered.Scores[0].Membership)
	terminal := filepath.Join(m.OutputDir, "scores.json")
	var olderTerminal map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(encodeRerankFixture(t, recovered), &olderTerminal))
	olderTerminal["capture_failure"] = encodeRerankFixture(t, legacyFailure)
	require.NoError(t, os.WriteFile(terminal, encodeRerankFixture(t, olderTerminal), 0o600))
	again, wrote, err := h.RecoverScores(m, corpusCount, roster)
	require.NoError(t, err)
	require.False(t, wrote)
	require.Equal(t, recovered.Scores, again.Scores)
	require.NotNil(t, again.CaptureFailure)
	require.Empty(t, again.CaptureFailure.ExchangeID)
	clean, readErr := os.ReadFile(terminal)
	require.NoError(t, readErr)
	require.NotContains(t, string(clean), legacyID)
	require.NotContains(t, string(clean), "\"exchange_id\"")
	if measured.RerankPartial == nil {
		return
	}
	// Replace all ordinal pins coherently: it still decodes and the
	// sidecar may be rehashed, but it does not belong to this question.
	var foreign h.RerankPartialMeasurement
	require.NoError(t, json.Unmarshal(encodeRerankFixture(t, measured.RerankPartial), &foreign))
	for _, c := range foreign.Calls {
		for _, l := range c.Lookups {
			l.Before.Membership.OrdinalHash = strings.Repeat("a", 64)
			l.After.Membership.OrdinalHash = strings.Repeat("a", 64)
		}
	}
	again.Scores[0].RerankPartial = &foreign
	require.NoError(t, os.WriteFile(terminal, encodeRerankFixture(t, again), 0o600))
	_, _, err = h.RecoverScores(m, corpusCount, roster)
	require.ErrorContains(t, err, "terminal split measurements differ from locked questions")
	require.NoError(t, os.Remove(terminal))
	row := rows[q.ID]
	row.Partial = &foreign
	rows[q.ID] = row
	saveRows()
	_, _, err = h.RecoverScores(m, corpusCount, roster)
	require.ErrorContains(t, err, "invalid partial rerank proof")
}
