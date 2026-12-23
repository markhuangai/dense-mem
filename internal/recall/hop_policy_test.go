package recall

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/stretchr/testify/require"
)

func TestRecallHopPolicyIsFreshAcrossCallsAndStableWhileInFlight(t *testing.T) {
	space := hopFixtureSpace(domain.MemorySpaceTeamShared)
	actor := hopFixtureActor(space)
	bounded, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ctx := hopFixtureContext(bounded, actor, nil)
	const query = "question"
	clue, target := hopFixtureHit("雪"), hopFixtureHit("山")
	store := &hopPolicyStore{q: query, base: map[string][]rc.RecallEvidenceHit{space.ID.String(): {clue}}, next: map[string][]rc.RecallEvidenceHit{space.ID.String(): {target}}}
	var enabled atomic.Bool
	enabled.Store(true)
	reads, assessments := 0, 0
	srv := NewRecallService(RecallDependencies{Search: store, DisableQueryEmbedding: true,
		Hop:              HopConfig{ReadEnabled: func(context.Context) (bool, error) { reads++; return enabled.Load(), nil }},
		DecisionSettings: hopPolicySettings{}, Decisions: hopPolicyDecision(func(c context.Context, r modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
			if err := modelprovider.NotifyAdmission(c); err != nil {
				return modelprovider.DecisionResult{}, err
			}
			assessments++
			if assessments%2 == 1 {
				return hopFixtureChoice(r, "雪")
			}
			return hopFixtureChoice(r, "")
		})})
	zero := 0
	req := RecallRequest{Query: query, Limit: 10, TopicLimit: &zero}
	entered, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	store.probe = func(c context.Context, _ []string) error {
		var err error
		once.Do(func() {
			close(entered)
			select {
			case <-resume:
			case <-c.Done():
				err = c.Err()
			}
		})
		return err
	}
	type reply struct {
		result *RecallResult
		err    error
	}
	done := make(chan reply, 1)
	go func() { r, err := srv.Recall(ctx, req); done <- reply{r, err} }()
	select {
	case <-entered:
	case completed := <-done:
		t.Fatalf("Recall ended before hydration: %v", completed.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// An authorized toggle committed while search is blocked does not change this request.
	enabled.Store(false)
	close(resume)
	first := <-done
	require.NoError(t, first.err)
	require.Contains(t, recallResultEvidenceIDs(first.result.Results), target.EvidenceID)
	require.Equal(t, 1, reads)
	require.Equal(t, 2, assessments)
	before := len(store.reads)
	next, err := srv.Recall(ctx, req)
	require.NoError(t, err)
	require.NotContains(t, recallResultEvidenceIDs(next.Results), target.EvidenceID)
	require.Equal(t, 2, reads)
	require.Equal(t, 2, assessments)
	require.NotEmpty(t, store.reads[before:])
	for _, r := range store.reads[before:] {
		require.Equal(t, query, r.Query)
	}
	enabled.Store(true)
	final, err := srv.Recall(ctx, req)
	require.NoError(t, err)
	require.Contains(t, recallResultEvidenceIDs(final.Results), target.EvidenceID)
	require.Equal(t, 3, reads)
	require.Equal(t, 4, assessments)
}

func TestRecallHopPolicyDegradesOnlyOptionalWorkAndPreservesAdmission(t *testing.T) {
	space := hopFixtureSpace(domain.MemorySpaceTeamShared)
	ctx := hopFixtureContext(t.Context(), hopFixtureActor(space), nil)
	store := &hopPolicyStore{q: "q", base: map[string][]rc.RecallEvidenceHit{space.ID.String(): {hopFixtureHit("snow")}}}
	reads := 0
	deps := RecallDependencies{Search: store, DisableQueryEmbedding: true,
		Hop:              HopConfig{ReadEnabled: func(context.Context) (bool, error) { reads++; return true, errors.New("synthetic-read-detail") }},
		DecisionSettings: hopPolicySettings{}, Decisions: hopPolicyDecision(func(context.Context, modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
			t.Fatal("disabled assessor called")
			return modelprovider.DecisionResult{}, nil
		})}
	srv := NewRecallService(deps)
	zero := 0
	req := RecallRequest{Query: "q", Limit: 10, TopicLimit: &zero}
	_, err := srv.Recall(ctx, RecallRequest{})
	require.ErrorIs(t, err, ErrInvalidInput)
	_, err = srv.Recall(t.Context(), req)
	require.ErrorIs(t, err, ErrRecallAuthContext)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = srv.Recall(canceled, req)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, reads)
	require.Empty(t, store.reads)
	result, err := srv.Recall(ctx, req)
	require.NoError(t, err)
	require.Len(t, result.Results, 1)
	require.Equal(t, 1, reads)
	require.NotNil(t, result.Degradation)
	require.Equal(t, "evidence", result.Degradation.Frontier)
	require.Equal(t, "recall_hop_settings_unavailable", result.Degradation.Code)
	require.True(t, result.Degradation.Optional)
	require.NotContains(t, result.Degradation.Message, "synthetic-read-detail")
	deps.Search = nil
	out, err := NewRecallService(deps).Recall(ctx, req)
	require.ErrorContains(t, err, "search repository is required")
	require.Nil(t, out)
	failCtx, stop := context.WithCancel(ctx)
	defer stop()
	deps.Search = store
	deps.Hop.ReadEnabled = func(context.Context) (bool, error) { stop(); return true, nil }
	before := len(store.reads)
	_, err = NewRecallService(deps).Recall(failCtx, req)
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, store.reads, before)
}

func TestRecallBoundStrategyRequiresAReadableMatchingPortalValue(t *testing.T) {
	space := hopFixtureSpace(domain.MemorySpaceTeamShared)
	ctx := hopFixtureContext(t.Context(), hopFixtureActor(space), nil)
	zero := 0
	req := RecallRequest{Query: "q", Limit: 1, TopicLimit: &zero}
	for _, want := range []bool{false, true} {
		store := &hopPolicyStore{q: "q", base: map[string][]rc.RecallEvidenceHit{space.ID.String(): {hopFixtureHit("snow")}}}
		value := want
		var readErr error
		reads := 0
		expected := want
		deps := RecallDependencies{Search: store, DisableQueryEmbedding: true, Hop: HopConfig{EvaluationExpected: &expected, ReadEnabled: func(context.Context) (bool, error) { reads++; return value, readErr }}}
		srv := NewRecallService(deps)
		expected = !want // server copied the validated binding; it is not another mutable flag.
		_, err := srv.Recall(ctx, req)
		require.NoError(t, err)
		n := len(store.reads)
		require.Positive(t, n)
		value = !want
		_, err = srv.Recall(ctx, req)
		require.ErrorIs(t, err, errHopPolicyMismatch)
		value = want
		readErr = errors.New("private db detail")
		_, err = srv.Recall(ctx, req)
		require.ErrorIs(t, err, errHopPolicyMismatch)
		require.NotContains(t, err.Error(), "private db detail")
		require.Equal(t, 3, reads)
		deps.Hop.ReadEnabled = nil
		_, err = NewRecallService(deps).Recall(ctx, req)
		require.ErrorIs(t, err, errHopPolicyMismatch)
		require.Len(t, store.reads, n)
	}
}

type cacheOnlySettings struct {
	modelprovider.DecisionSettings
	reads int
}

func (f *cacheOnlySettings) ReadPromptCache(context.Context) modelprovider.PromptCache {
	f.reads++
	return modelprovider.PromptCache{Enabled: true, Verified: true, Revision: "fixture"}
}

func TestRecallCacheOnlyReadRequiresAuthentication(t *testing.T) {
	source := &cacheOnlySettings{}
	s := &recallService{decisionSettings: source}
	var policy modelprovider.PromptCache
	_, _, err := s.hopPolicy(t.Context(), &policy)
	require.Error(t, err)
	require.Zero(t, source.reads)
	ctx := hopFixtureContext(t.Context(), hopFixtureActor(hopFixtureSpace(domain.MemorySpaceTeamShared)), nil)
	enabled, degraded, err := s.hopPolicy(ctx, &policy)
	require.NoError(t, err)
	require.False(t, enabled)
	require.Nil(t, degraded)
	require.True(t, policy.Enabled)
	frozen := modelprovider.WithPromptCache(ctx, policy)
	require.Equal(t, policy, modelprovider.CachePolicy(modelprovider.FreezePromptCache(frozen, source)))
	require.Equal(t, 1, source.reads)
}
