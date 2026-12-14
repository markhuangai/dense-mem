package recall

import (
	"context"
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
