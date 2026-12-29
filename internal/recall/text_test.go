package recall

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRecallLocalProbes(t *testing.T) {
	for _, q := range []string{"the and who", "Ada not Lovelace", "Ada without Lovelace", "Ada Ada", "1 2 3", "calibration -12 Celsius", "calibration +12 Celsius", "calibration −12 Celsius", "12.5", "calibration 12.5 Celsius", "calibration 12．5 Celsius", "calibration １２．５ Celsius", "calibration .5 Celsius", "calibration 12,5 Celsius", "calibration ١٢٫٥ Celsius"} {
		require.Empty(t, planText(q), q)
	}
	require.Equal(t, []string{"12"}, planText("calibration 12 Celsius").Required)
	p := planText("Was Ada Lovelace born in London England 1815? Ada Lovelace science mathematics algorithm")
	require.Len(t, p.Terms, 6)
	require.Contains(t, p.Phrases, "ada lovelace")
	require.LessOrEqual(t, len(p.Phrases), 2)
	require.Len(t, p.Pairs, 2)
	require.Equal(t, []string{"1815"}, p.Required)
	require.Contains(t, planText(`"alpha beta" ? | !`).Phrases, "alpha beta")
}
func TestRecallLocalNumericPromotion(t *testing.T) {
	input := rc.RecallEvidenceInput{TextPlan: planText("calibration 12 Celsius")}
	batch := &rc.RecallCandidateBatch{VectorHits: []search.SearchHit{{SourceID: "a"}, {SourceID: "b"}, {SourceID: "c"}}}
	for _, tc := range []struct {
		value   string
		promote bool
	}{
		{"12.", true}, {"12.5 and 12", true}, {"12.5", false}, {"12．5", false}, {"12,5", false},
		{"0.12", false}, {"-12", false}, {"−12", false}, {"+12", false}, {"A12", false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			candidates := []recallCandidate{{ID: "a"}, {ID: "b"}, {ID: "c"}}
			h := &rc.EvidenceHydration{Hits: map[string]rc.RecallEvidenceHit{
				"a": {Context: "unrelated"}, "b": {Context: "other"}, "c": {Context: "calibration " + tc.value},
			}}
			ordered, _ := localOrder(candidates, batch, h, input)
			want := []string{"a", "b", "c"}
			if tc.promote {
				want = []string{"a", "c", "b"}
			}
			require.Equal(t, want, recallCandidateIDs(ordered))
		})
	}
}

func TestRecallLocalOrder(t *testing.T) {
	h := &rc.EvidenceHydration{Hits: map[string]rc.RecallEvidenceHit{}}
	var candidates []recallCandidate
	for i := range 22 {
		id := fmt.Sprint(i)
		candidates = append(candidates, recallCandidate{ID: id})
		hit := rc.RecallEvidenceHit{Context: "unrelated"}
		if i == 4 {
			hit.Bridge = &rc.EvidenceBridge{}
		}
		if i >= 10 {
			hit.Context = "Ada Lovelace"
		}
		h.Hits[id] = hit
	}
	b := &rc.RecallCandidateBatch{TextHits: []search.SearchHit{{SourceID: "1"}}, StrictTextCount: 1}
	input := rc.RecallEvidenceInput{TextPlan: planText("Ada Lovelace")}
	original := recallCandidateIDs(candidates)
	b.VectorHits = b.TextHits
	_, n := localOrder(candidates, b, h, input)
	require.Zero(t, n)
	require.Equal(t, original, recallCandidateIDs(candidates))
	b.VectorHits = nil
	ordered, n := localOrder(candidates, b, h, input)
	require.Equal(t, 2, n)
	require.Equal(t, []string{"0", "1", "10", "11", "4", "2", "3"}, recallCandidateIDs(ordered[:7]))
	require.Equal(t, original[20:], recallCandidateIDs(ordered[20:]))
}
func TestRecallOverlapEmbeddingCompatibility(t *testing.T) {
	original := search.ActiveSearchContract{EmbeddingContractID: uuid.NewString(), EmbeddingDimensions: 3}
	replacement := original
	replacement.SearchIndexGenerationID = uuid.NewString()
	replacement.IndexGeneration++
	replacement.PhysicalIndexName = "replacement"
	require.True(t, sameRecallEmbeddingContract(&original, &replacement))
	for _, change := range []func(*search.ActiveSearchContract){
		func(c *search.ActiveSearchContract) { c.EmbeddingContractID = uuid.NewString() },
		func(c *search.ActiveSearchContract) { c.EmbeddingProvider = "other" },
		func(c *search.ActiveSearchContract) { c.EmbeddingModel = "other" },
		func(c *search.ActiveSearchContract) { c.EmbeddingDimensions++ },
		func(c *search.ActiveSearchContract) { c.DistanceMetric = "other" },
		func(c *search.ActiveSearchContract) { c.VectorNormalization = "other" },
		func(c *search.ActiveSearchContract) { c.DocumentFormatVersion++ },
		func(c *search.ActiveSearchContract) { c.QueryFormatVersion++ },
	} {
		incompatible := replacement
		change(&incompatible)
		require.False(t, sameRecallEmbeddingContract(&original, &incompatible))
	}
}

func TestRecallOverlapEligibility(t *testing.T) {
	s := recallService{provider: &recallEmbeddingProviderStub{}}
	r := recallExecutionRequest{RecallRequest: RecallRequest{Query: "Ada Lovelace"}}
	require.True(t, s.canOverlap(r))
	for _, change := range []func(*recallExecutionRequest){
		func(v *recallExecutionRequest) { v.KnownAt = new(time.Time) },
		func(v *recallExecutionRequest) { v.organizationEnabled = true }, func(v *recallExecutionRequest) { v.KnownEvidenceIDs = []string{"known"} },
		func(v *recallExecutionRequest) { v.TopicIDs = []string{} }, func(v *recallExecutionRequest) { v.MetadataFilter = map[string]string{"a": "b"} },
		func(v *recallExecutionRequest) { v.Query = "" }, func(v *recallExecutionRequest) { v.organizationConfigDegraded = true },
	} {
		v := r
		change(&v)
		require.False(t, s.canOverlap(v))
	}
	s.profile = "l"
	require.False(t, s.canOverlap(r))
	s.profile = "overlap"
	require.True(t, s.canOverlap(r))
	s.expansionEnabled = true
	require.False(t, s.canOverlap(r))
}

type overlapReader struct {
	*spaceRecallStub
	mode                 string
	started, lexicalDone chan struct{}
}

func (r *overlapReader) ReadLexicalCandidates(ctx context.Context, input rc.RecallEvidenceInput, _ *search.ActiveSearchContract, _ int) (*rc.LexicalCandidates, error) {
	select {
	case <-r.started:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	requestctx.ReportProgress(ctx, requestctx.ProgressUpdate{Stage: "recall_search"})
	if input.SpaceKind == "team_shared" {
		close(r.lexicalDone)
	}
	if r.mode == input.SpaceKind {
		return nil, errors.New("lexical read failed")
	}
	if r.mode == "embedding" && input.SpaceKind == "team_shared" {
		return &rc.LexicalCandidates{Hits: []search.SearchHit{{SourceID: "early"}}}, nil
	}
	return &rc.LexicalCandidates{}, nil
}

type overlapEmbedding struct {
	recallEmbeddingProviderStub
	started, released, joined chan struct{}
	fail                      bool
}

func (p *overlapEmbedding) Embed(ctx context.Context, q string) ([]float32, string, error) {
	close(p.started)
	defer close(p.joined)
	requestctx.ReportProgress(ctx, requestctx.ProgressUpdate{Stage: "provider_wait"})
	select {
	case <-ctx.Done():
		return nil, "", ctx.Err()
	case <-p.released:
	}
	if p.fail {
		return nil, "", errors.New("embedding unavailable")
	}
	return p.recallEmbeddingProviderStub.Embed(ctx, q)
}
func TestRecallOverlapJoinsAllBranches(t *testing.T) {
	for _, mode := range []string{"success", "private", "team_shared", "cancel", "embedding"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			actor := requestctx.Actor{TeamID: uuid.New(), OwnerID: uuid.New(), AllowedSpaces: []domain.MemorySpaceAccess{{ID: uuid.New(), Kind: domain.MemorySpacePrivate}, {ID: uuid.New(), Kind: domain.MemorySpaceTeamShared}}}
			ctx = requestctx.WithActor(ctx, actor)
			var progress []string
			ctx = requestctx.WithProgressObserver(ctx, func(_ context.Context, u requestctx.ProgressUpdate) { progress = append(progress, u.Stage) })
			p := &overlapEmbedding{started: make(chan struct{}), released: make(chan struct{}), joined: make(chan struct{}), fail: mode == "embedding"}
			r := &overlapReader{spaceRecallStub: &spaceRecallStub{contract: &search.ActiveSearchContract{EmbeddingModel: "recall-model", EmbeddingDimensions: 3}}, mode: mode, started: p.started, lexicalDone: make(chan struct{})}
			metrics := observability.NewInMemoryDiscoverabilityMetrics()
			service := NewRecallService(RecallDependencies{Search: r, Provider: p, Metrics: metrics})
			var console bytes.Buffer
			logger := observability.NewConsoleWithProtector(slog.LevelDebug, observability.NewCredentialProtector(), &console)
			observer := observability.NewMCPObserver([]string{"recall_memory"}, nil, nil)
			ctx, call := observer.Start(ctx, "recall_memory", time.Now(), logger.ContextSlog())
			var result *RecallResult
			var err error
			done := make(chan struct{})
			go func() {
				defer close(done)
				result, err = service.Recall(ctx, RecallRequest{Query: "Ada Lovelace", TopicLimit: intPtr(0)})
			}()
			select {
			case <-r.lexicalDone:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			switch mode {
			case "cancel":
				cancel()
			case "team_shared":
			default:
				close(p.released)
			}
			select {
			case <-done:
			case <-time.After(6 * time.Second):
				t.Fatal("overlap not joined")
			}
			select {
			case <-p.joined:
			default:
				t.Fatal("embedding still running")
			}
			outcome := "success"
			if err != nil {
				outcome = "tool_error"
			}
			call.Finish(ctx, time.Now(), outcome)
			var timeline struct {
				Intervals []struct {
					Stage   string
					Outcome string
				}
			}
			require.NoError(t, json.Unmarshal(console.Bytes(), &timeline))
			counts := map[string]int{}
			for _, interval := range timeline.Intervals {
				counts[interval.Stage]++
				if interval.Stage == "query_embedding" && mode == "embedding" {
					require.Equal(t, "degraded", interval.Outcome)
				}
				if interval.Stage == "join" && mode == "cancel" {
					require.Equal(t, "cancellation", interval.Outcome)
				}
			}
			require.Equal(t, 2, counts["lexical"])
			require.Equal(t, 1, counts["query_embedding"])
			require.Equal(t, 1, counts["join"])
			if mode == "success" {
				require.Equal(t, 2, counts["candidate_fetch"])
				require.Equal(t, 1, counts["space_merge"])
			}
			if mode == "cancel" || mode == "team_shared" {
				require.Zero(t, counts["candidate_fetch"])
			}
			samples := metrics.RecallSamples()
			require.Len(t, samples, 1)
			if mode == "cancel" || mode == "team_shared" {
				require.Equal(t, "error", samples[0].Outcome)
			} else {
				require.Equal(t, "ok", samples[0].Outcome)
				require.Equal(t, len(result.Results), samples[0].ResultCount)
			}
			require.Contains(t, progress, "recall_search")
			if mode == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
				return
			}
			if mode == "team_shared" {
				require.ErrorContains(t, err, "lexical read failed")
				return
			}
			require.NoError(t, err)
			require.Contains(t, progress, "provider_wait")
			for _, in := range r.inputs {
				if mode == "embedding" {
					require.Nil(t, in.PreparedText)
					require.Nil(t, in.PreparedContract)
				} else {
					require.NotNil(t, in.PreparedText)
					require.NotNil(t, in.PreparedContract)
				}
			}
			if mode == "private" {
				require.Len(t, result.Results, 1)
				require.Len(t, result.Degradations, 1)
				require.Equal(t, "space_branch_unavailable", result.Degradations[0].Code)
				return
			}
			require.Len(t, result.Results, 2)
			if mode == "embedding" {
				require.Len(t, result.Degradations, 1)
				require.Equal(t, string(domain.ErrorProviderUnavailable), result.Degradations[0].Code)
			} else {
				require.Empty(t, result.Degradations)
				require.Equal(t, 1, p.calls)
			}
		})
	}
}
func TestRecallLocalNamesAndGroups(t *testing.T) {
	h := &rc.EvidenceHydration{Hits: map[string]rc.RecallEvidenceHit{}, Groups: []topic.RecallEvidenceGroup{{ID: "pair", Members: []string{"a", "b"}}}}
	var order []recallCandidate
	for i, text := range []string{"title", "Ada Lovelace 1843", "Ada Lovelace 1815", "Ada Lovelace 1815", "Ada Lovelace 1815"} {
		id := []string{"top", "wrong", "a", "b", "matching"}[i]
		h.Hits[id] = rc.RecallEvidenceHit{Context: text, EvidenceID: id}
		order = append(order, recallCandidate{ID: id})
	}
	ranked, n := localOrder(order, &rc.RecallCandidateBatch{}, h, rc.RecallEvidenceInput{TextPlan: planText("Ada Lovelace 1815")})
	require.Equal(t, 1, n)
	require.Equal(t, []string{"top", "matching", "a", "b", "wrong"}, recallCandidateIDs(ranked))
}

func timingScrape(m *observability.PrometheusMetrics) string {
	w := httptest.NewRecorder()
	m.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	return w.Body.String()
}

func stageCount(tool, stage, outcome string, n int) string {
	return fmt.Sprintf("densemem_mcp_stage_duration_seconds_count{outcome=%q,stage=%q,tool=%q} %d\n", outcome, stage, tool, n)
}

func timedRecallContext(ctx context.Context, tool string) (context.Context, func() string) {
	metrics := observability.NewPrometheusMetrics()
	ctx, _ = observability.NewMCPObserver([]string{tool}, metrics, nil).Start(ctx, tool, time.Now(), nil)
	return ctx, func() string { return timingScrape(metrics) }
}

func TestMCPStageTimingRecallOverlap(t *testing.T) {
	for _, mode := range []string{"success", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			var mu sync.Mutex
			var spans []*tracepb.Span
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				var req collector.ExportTraceServiceRequest
				if err != nil || proto.Unmarshal(body, &req) != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				for _, rs := range req.ResourceSpans {
					for _, ss := range rs.ScopeSpans {
						spans = append(spans, ss.Spans...)
					}
				}
				w.Header().Set("Content-Type", "application/x-protobuf")
			}))
			defer server.Close()
			m := observability.NewPrometheusMetrics()
			exports, err := observability.NewOTLP(t.Context(), m, observability.OTLPOptions{TraceEndpoint: server.URL + "/v1/traces"})
			require.NoError(t, err)
			defer func() { require.NoError(t, exports.Shutdown(t.Context())) }()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			ctx = requestctx.WithActor(ctx, requestctx.Actor{TeamID: uuid.New(), OwnerID: uuid.New(), AllowedSpaces: []domain.MemorySpaceAccess{{ID: uuid.New(), Kind: domain.MemorySpacePrivate}, {ID: uuid.New(), Kind: domain.MemorySpaceTeamShared}}})
			const tool = "recall_memory"
			ctx, call := observability.NewMCPObserver([]string{tool}, m, exports).Start(ctx, tool, time.Now(), nil)
			p := &overlapEmbedding{started: make(chan struct{}), released: make(chan struct{}), joined: make(chan struct{})}
			reader := &overlapReader{spaceRecallStub: &spaceRecallStub{contract: &search.ActiveSearchContract{EmbeddingModel: "recall-model", EmbeddingDimensions: 3}}, started: p.started, lexicalDone: make(chan struct{})}
			service := NewRecallService(RecallDependencies{Search: reader, Provider: p})
			done := make(chan error, 1)
			go func() {
				_, e := service.Recall(ctx, RecallRequest{Query: "Ada Lovelace", TopicLimit: intPtr(0)})
				done <- e
			}()
			require.Eventually(t, func() bool { return strings.Contains(timingScrape(m), stageCount(tool, "lexical", "success", 2)) }, 5*time.Second, time.Millisecond)
			release := uint64(time.Now().UnixNano())
			outcome, stageOutcome := "success", "success"
			if mode == "cancel" {
				cancel()
				outcome, stageOutcome = "cancelled", "cancellation"
			} else {
				close(p.released)
			}
			select {
			case err = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("Recall failed to join")
			}
			call.Finish(ctx, time.Now(), outcome)
			body := timingScrape(m)
			require.Equal(t, 1, strings.Count(body, "densemem_mcp_tool_duration_seconds_count{"))
			require.Contains(t, body, fmt.Sprintf("densemem_mcp_tool_duration_seconds_count{outcome=%q,tool=%q} 1\n", outcome, tool))
			for _, stage := range []string{"query_embedding", "join"} {
				require.Contains(t, body, stageCount(tool, stage, stageOutcome, 1))
			}
			if mode == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
				for _, stage := range []string{"candidate_fetch", "space_merge"} {
					require.NotContains(t, body, "stage=\""+stage+"\",tool=\""+tool+"\"")
				}
			} else {
				require.NoError(t, err)
				require.Contains(t, body, stageCount(tool, "candidate_fetch", "success", 2))
				require.Contains(t, body, stageCount(tool, "space_merge", "success", 1))
			}
			require.NoError(t, exports.ForceFlush(t.Context()))
			mu.Lock()
			defer mu.Unlock()
			byName := map[string][]*tracepb.Span{}
			for _, s := range spans {
				byName[s.Name] = append(byName[s.Name], s)
			}
			for _, name := range []string{"mcp.recall_memory", "mcp.stage.join", "mcp.stage.query_embedding"} {
				require.Len(t, byName[name], 1)
			}
			root, join, embed := byName["mcp.recall_memory"][0], byName["mcp.stage.join"][0], byName["mcp.stage.query_embedding"][0]
			for _, s := range spans {
				if s == root {
					continue
				}
				require.Equal(t, root.TraceId, s.TraceId)
				require.Equal(t, root.SpanId, s.ParentSpanId)
				require.LessOrEqual(t, root.StartTimeUnixNano, s.StartTimeUnixNano)
				require.LessOrEqual(t, s.StartTimeUnixNano, s.EndTimeUnixNano)
				require.LessOrEqual(t, s.EndTimeUnixNano, root.EndTimeUnixNano)
			}
			require.Len(t, byName["mcp.stage.lexical"], 2)
			for _, s := range byName["mcp.stage.lexical"] {
				require.LessOrEqual(t, s.EndTimeUnixNano, release)
			}
			require.Less(t, embed.StartTimeUnixNano, release)
			require.GreaterOrEqual(t, embed.EndTimeUnixNano, release)
			require.LessOrEqual(t, embed.EndTimeUnixNano, join.EndTimeUnixNano)
			for _, span := range []*tracepb.Span{embed, join} {
				var recorded string
				for _, a := range span.Attributes {
					if a.Key == "outcome" {
						recorded = a.Value.GetStringValue()
					}
				}
				require.Equal(t, stageOutcome, recorded)
			}
		})
	}
}

func TestWeightReplayOrderAndFallback(t *testing.T) {
	hit := func(id string) search.SearchHit { return search.SearchHit{SourceID: id, SourceKind: "evidence"} }
	text := map[string]string{"a": "first", "b": "other", "c": "Ada Lovelace", "d": "name only"}
	p := RankingPacket{Text: []search.SearchHit{hit("d")}, Vector: []search.SearchHit{hit("a"), hit("b"), hit("c")}, Pool: []string{"a", "b", "c", "d"}, Limit: 3, Plan: planText("Ada Lovelace"), Hydrated: map[string]string{}}
	for id, v := range text {
		p.Hydrated[id] = fmt.Sprintf("%x", sha256.Sum256([]byte(v)))
	}
	before, _ := json.Marshal(p)
	full, err := ReplayRanking(p, text, 1, false)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "d", "b", "c"}, recallCandidateIDs(full.Fused))
	require.Equal(t, []string{"a", "c", "d"}, full.Selected)
	zero, err := ReplayRanking(p, text, 0, false)
	require.NoError(t, err)
	removed, err := ReplayRanking(p, text, 0, true)
	require.NoError(t, err)
	require.Contains(t, zero.Refined, "d")
	require.NotContains(t, removed.Refined, "d")
	require.Contains(t, zero.Selected, "b")
	after, _ := json.Marshal(p)
	require.Equal(t, before, after)
	p.Vector = nil
	fallback, err := ReplayRanking(p, text, 0, false)
	require.NoError(t, err)
	require.Equal(t, 1.0/61, fallback.Scores[0])
	delete(text, "d")
	_, err = ReplayRanking(p, text, 1, false)
	require.ErrorContains(t, err, "unverified_context")
}

func TestRetrievalPlanOnlyInProtectedPacket(t *testing.T) {
	var console bytes.Buffer
	protector := observability.NewCredentialProtector()
	r := NewRetrieval(&retrievalReadFixture{evidenceBatch: &rc.RecallCandidateBatch{}})
	r.logger = observability.NewConsoleWithProtector(slog.LevelDebug, protector, &console)
	r.protector = protector
	input := rc.RecallEvidenceInput{TeamID: uuid.NewString(), Query: "orchid valley", Limit: 10, TextPlan: planText("orchid valley")}
	require.NotEmpty(t, input.TextPlan.Terms)
	_, err := r.RecallEvidence(t.Context(), input)
	require.NoError(t, err)
	var capture string
	var body bytes.Buffer
	for _, line := range bytes.Split(bytes.TrimSpace(console.Bytes()), []byte("\n")) {
		var event struct {
			Msg     string
			Capture string                            `json:"diagnostic_capture_id"`
			Chunk   observability.DiagnosticBodyChunk `json:"payload_chunk"`
		}
		require.NoError(t, json.Unmarshal(line, &event))
		switch event.Msg {
		case "recall_ranking":
			require.NotContains(t, string(line), `"plan"`)
			require.NotContains(t, string(line), "orchid")
			capture = event.Capture
		case "recall_ranked_candidates":
			require.Equal(t, capture, event.Capture)
			body.WriteString(event.Chunk.Body)
		}
	}
	require.NotEmpty(t, capture)
	var packet RankingPacket
	require.NoError(t, json.Unmarshal(body.Bytes(), &packet))
	require.Equal(t, input.TextPlan, packet.Plan)
}
