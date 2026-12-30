//go:build integration

package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/recall"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
)

// A concrete PostgreSQL adapter still owns all reads, snapshots and scope
// fences. Only the logical limits issued to it are retained by this observer.
type rerankReadProbe struct {
	*Store
	limits *rerankObservedLimits
}

type rerankObservedLimits struct {
	mu     sync.Mutex
	values []rc.RecallChannelReads
}

func (s rerankReadProbe) ReadEvidenceCandidates(ctx context.Context, in RecallEvidenceInput, c *ActiveSearchContract, n int) (*rc.RecallCandidateBatch, error) {
	b, err := s.Store.ReadEvidenceCandidates(ctx, in, c, n)
	if err == nil && b != nil && b.ReadLimits != nil {
		s.limits.mu.Lock()
		s.limits.values = append(s.limits.values, *b.ReadLimits)
		s.limits.mu.Unlock()
	}
	return b, err
}

func (s rerankReadProbe) WithEvidenceSnapshot(ctx context.Context, team string, fn func(rc.SearchRepository) error) error {
	return s.Store.WithEvidenceSnapshot(ctx, team, func(r rc.SearchRepository) error {
		bound, ok := r.(*Store)
		if !ok {
			return errors.New("fixture expected a real transaction-bound PostgreSQL store")
		}
		return fn(rerankReadProbe{bound, s.limits})
	})
}

type positionReranker struct {
	preferID string
	calls    int
	ids      []string
}

func (p *positionReranker) Decide(ctx context.Context, req modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
	if err := modelprovider.NotifyAdmission(ctx); err != nil {
		return modelprovider.DecisionResult{}, err
	}
	p.calls++
	if req.Workload != "recall_reranking" || len(req.Groups) != 50 {
		return modelprovider.DecisionResult{}, errors.New("expected one complete fifty-item shortlist")
	}
	result := modelprovider.DecisionResult{Answers: map[string]modelprovider.DecisionAnswer{}}
	for i, g := range req.Groups {
		if g.Reference == "" || len(g.Questions) != 1 {
			return modelprovider.DecisionResult{}, errors.New("unbound fixture question")
		}
		q := g.Questions[0]
		if q.Type != modelprovider.DecisionScore || len(q.Levels) < 2 {
			return modelprovider.DecisionResult{}, errors.New("fixture expected a typed score")
		}
		p.ids = append(p.ids, g.Reference)
		score := 0
		if p.preferID != "" && g.Reference == p.preferID || p.preferID == "" && i == 20 {
			score = len(q.Levels) - 1
		}
		probs := map[string]float64{}
		for j := range q.Levels {
			probs[strconv.Itoa(j)] = 0
		}
		probs[strconv.Itoa(score)] = 1
		n, confidence := float64(score), 1.0
		result.Answers[q.Name] = modelprovider.DecisionAnswer{Type: q.Type, Score: &n, Confidence: &confidence, Probabilities: probs}
	}
	return result, nil
}

func TestRecallRerankDepthAndIsolation(t *testing.T) {
	t.Run("actual_channel_reads", testRerankActualChannelReads)
	t.Run("authorized_shortlist_promotes_position_21", testRerankPromotedPosition)
	t.Run("final_conflicts_topics_and_selection", testRerankFinalContexts)
}

func testRerankActualChannelReads(t *testing.T) {
	f := newRecallOntologyFixture(t)
	ctx := f.actor(0, "member")
	contract, err := f.search.GetActiveSearchContract(ctx)
	require.NoError(t, err)
	store := f.search.recall
	for i := range 63 {
		f.evidence(t, 0, fmt.Sprintf("citrine record %d", i), nil)
	}
	in := RecallEvidenceInput{TeamID: f.team, SpaceID: f.space, SpaceKind: "team_shared", Query: "citrine", QueryEmbedding: []float32{1, 0, 0}, Limit: 10}
	read := func(input RecallEvidenceInput, want rc.RecallChannelReads) *rc.RecallCandidateBatch {
		t.Helper()
		b, err := store.ReadEvidenceCandidates(ctx, input, contract, 60)
		require.NoError(t, err)
		require.NotNil(t, b)
		require.NotNil(t, b.ReadLimits)
		require.Equal(t, want, *b.ReadLimits)
		return b
	}
	fresh := rc.RecallChannelReads{LexicalLimit: 60, VectorLimit: 60}
	b := read(in, fresh)
	require.Len(t, b.TextHits, 60)
	require.Len(t, b.VectorHits, 60)
	in.PreparedText, err = store.ReadLexicalCandidates(ctx, in, contract, 200)
	require.NoError(t, err)
	require.Equal(t, 200, in.PreparedText.ReadLimit)
	require.Len(t, in.PreparedText.Hits, 63)
	in.PreparedContract = contract
	// Even with unchanged rows/contract, this is not a valid 60-deep page.
	require.Len(t, read(in, fresh).TextHits, 60)
	in.PreparedText, err = store.ReadLexicalCandidates(ctx, in, contract, 60)
	require.NoError(t, err)
	require.Equal(t, 60, in.PreparedText.ReadLimit)
	used := fresh
	used.PreparedUsed = true
	require.Len(t, read(in, used).TextHits, 60)
	removed := in.PreparedText.Hits[0].SourceID
	_, err = f.knowledge.RetractEvidence(f.actor(0, "member"), RetractEvidenceInput{TeamID: f.team, OwnerProfileID: f.owners[0], EvidenceIDs: []string{removed}, IdempotencyKey: uuid.NewString(), RequestHash: sha256Hex(removed), Reason: "test withdraws one prepared source"})
	require.NoError(t, err)
	b = read(in, fresh)
	require.Len(t, b.TextHits, 60)
	require.Len(t, b.VectorHits, 60)
	require.False(t, slices.ContainsFunc(append(slices.Clone(b.TextHits), b.VectorHits...), func(h SearchHit) bool { return h.SourceID == removed }), "a stale prepared row survived the bounded re-read")
	in.PreparedText = nil
	in.QueryEmbedding = nil
	read(in, rc.RecallChannelReads{LexicalLimit: 60})
	in.Query, in.QueryEmbedding = "", []float32{1, 0, 0}
	read(in, rc.RecallChannelReads{VectorLimit: 60})
}

func testRerankPromotedPosition(t *testing.T) {
	f := newRecallOntologyFixture(t)
	ctx := verifiedHopPostgresReader(t, f)
	hidden := seedHopDecoys(t, f)
	for i := range 62 {
		f.evidence(t, 0, fmt.Sprintf("citrine project ledger entry %d", i), map[string]any{"cohort": "hop"})
	}
	filtered := f.evidence(t, 0, "citrine project ledger from another cohort", map[string]any{"cohort": "filtered"})
	known := f.evidence(t, 0, "citrine project ledger already seen", map[string]any{"cohort": "hop"})
	hidden = append(hidden, filtered.ID, known.ID)
	zero := 0
	q := recall.RecallRequest{Query: "citrine project", Limit: 10, TopicLimit: &zero, MetadataFilter: map[string]string{"cohort": "hop"}, KnownEvidenceIDs: []string{known.ID}}
	probe := &rerankObservedLimits{}
	p := &positionReranker{}
	deps := recall.RecallDependencies{Search: rerankReadProbe{f.search.recall, probe}, DisableQueryEmbedding: true, Decisions: p, DecisionSettings: hopPGSettings{}}
	ordinary, err := recall.NewRecallService(deps).Recall(ctx, q)
	require.NoError(t, err)
	require.Len(t, ordinary.Results, 10)
	require.Zero(t, p.calls)
	count := len(probe.values)
	require.Positive(t, count)
	deps.DecisionSettings = hopPGSettings{rerank: true}
	ranked, err := recall.NewRecallService(deps).Recall(ctx, q)
	require.NoError(t, err)
	require.Equal(t, 1, p.calls)
	require.Len(t, p.ids, 50)
	require.Greater(t, len(probe.values), count)
	for _, read := range probe.values {
		require.Equal(t, 60, read.LexicalLimit)
		require.Zero(t, read.VectorLimit)
	}
	unique := map[string]bool{}
	for _, id := range p.ids {
		require.False(t, unique[id] || slices.Contains(hidden, id), "ineligible or repeated candidate entered the scoring request")
		unique[id] = true
	}
	for i, h := range ordinary.Results {
		require.True(t, p.ids[i] == h.EvidenceID, "before-scoring order no longer matches local order")
	}
	want := append([]string{p.ids[20]}, p.ids[:9]...)
	require.Len(t, ranked.Results, 10)
	refs := recall.SelectionRefs(ranked)
	require.Len(t, refs, 10)
	for i, h := range ranked.Results {
		require.True(t, h.EvidenceID == want[i] && h.Rank == i+1 && refs[i].ID == h.EvidenceID && refs[i].Rank == h.Rank, "returned order or selection refs disagree with stable scored slate")
	}

	// Positive control: this is a genuine, same-team, same-filter source. It
	// is discoverable at a diagnostic depth of 200 but absent even from the
	// actual 60-deep SQL page. Giving it a perfect fixture preference cannot
	// turn reranking into retrieval or invent a returned source.
	active, e := f.search.GetActiveSearchContract(ctx)
	require.NoError(t, e)
	input := RecallEvidenceInput{TeamID: f.team, SpaceID: f.space, SpaceKind: "team_shared", Query: q.Query, MetadataFilter: q.MetadataFilter, KnownEvidenceIDs: q.KnownEvidenceIDs, Limit: 10}
	wide, e := f.search.recall.ReadEvidenceCandidates(ctx, input, active, 200)
	require.NoError(t, e)
	fixed, e := f.search.recall.ReadEvidenceCandidates(ctx, input, active, 60)
	require.NoError(t, e)
	require.Len(t, wide.TextHits, 62)
	require.Len(t, fixed.TextHits, 60)
	absent := wide.TextHits[61].SourceID
	require.True(t, !unique[absent] && !slices.ContainsFunc(fixed.TextHits, func(h SearchHit) bool { return h.SourceID == absent }), "wider read did not certify an eligible but absent source")
	miss := &positionReranker{preferID: absent}
	deps.Decisions = miss
	unchanged, e := recall.NewRecallService(deps).Recall(ctx, q)
	require.NoError(t, e)
	require.True(t, miss.calls == 1 && slices.Equal(miss.ids, p.ids) && len(unchanged.Results) == len(ordinary.Results), "unavailable source changed the admitted slate")
	for i, h := range unchanged.Results {
		require.True(t, h.EvidenceID == ordinary.Results[i].EvidenceID && h.EvidenceID != absent, "a provider preference injected a missing source")
	}
}

// Two complete real conflict pairs have disjoint memberships. Choosing each
// pair in turn must keep both authorized positions of that one conflict, not
// the other pair merely because it too entered the wider scoring slate.
func testRerankFinalContexts(t *testing.T) {
	f := newRecallOntologyFixture(t)
	ctx := verifiedHopPostgresReader(t, f)
	type pair struct {
		ids     []string
		topicID string
	}
	var pairs []pair
	for i, labels := range [][2]string{{"North", "South"}, {"Upper", "Lower"}} {
		identity := uuid.NewString()
		in := citedEvidenceRememberInput(f.team, f.owners[0], identity, labels[0]+" names the citrine office.", labels[1]+" names the citrine office.", f.space, f.generation)
		commitCitedEvidenceFixture(t, f.actor(0, "member"), f.knowledge, in)
		definition := topic.Record{ID: uuid.NewString(), Kind: topic.Topic, Definition: &topic.Definition{Key: fmt.Sprintf("citrine-%d", i), Label: fmt.Sprintf("Citrine %d", i)}}
		records := []topic.Record{definition}
		var ids []string
		for _, e := range in.Evidence {
			ids = append(ids, e.FragmentID)
			records = append(records, f.assignment(t, definition.ID, topic.SourceHandle{ID: e.FragmentID, Kind: topic.EvidenceSource, Version: 1}))
		}
		f.publication(t, records...)
		pairs = append(pairs, pair{ids, definition.ID})
	}
	for _, selected := range pairs {
		p := &heldInitialReranker{prefer: selected.ids[0], admitted: make(chan struct{}), release: make(chan struct{})}
		close(p.release)
		svc := recall.NewRecallService(recall.RecallDependencies{Search: f.search.recall, DisableQueryEmbedding: true,
			Decisions: p, DecisionSettings: hopPGSettings{rerank: true}, TopicMaintenanceConfig: evidenceOnlyTopicConfig(true)})
		r, err := svc.Recall(ctx, recall.RecallRequest{Query: "citrine", Limit: 1})
		require.NoError(t, err)
		require.Equal(t, 1, p.calls)
		require.True(t, len(r.Results) == 1 && r.Results[0].EvidenceID == selected.ids[0], "winner selection was not observable")
		require.True(t, len(r.Conflicts) == 1 && len(r.Conflicts[0].Positions) == 2, "dropped or unrelated conflict was returned")
		for _, id := range selected.ids {
			require.True(t, slices.ContainsFunc(r.Conflicts[0].Positions, func(x recall.RecallConflictPosition) bool { return x.EvidenceID == id }), "surviving conflict did not retain its two authorized positions")
		}
		require.True(t, len(r.RelatedTopics) == 1 && r.RelatedTopics[0].TopicID == selected.topicID && r.RelatedTopics[0].Rank == 1, "topic selection did not follow the actual last selected Evidence")
		refs := recall.SelectionRefs(r)
		require.True(t, len(refs) == 2 && refs[0].Type == "evidence" && refs[0].ID == selected.ids[0] && refs[0].Rank == 1 &&
			refs[1].Type == "topic" && refs[1].ID == selected.topicID && refs[1].Rank == 1, "diagnostic selection contains a provisional or unreturned reference")
	}
}
