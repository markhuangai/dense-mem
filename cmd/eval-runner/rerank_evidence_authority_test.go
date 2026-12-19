package main

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	h "github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/stretchr/testify/require"
)

func TestRerankVectorChannelNeedsAdmittedQueryAndPhysicalEmbedding(t *testing.T) {
	r, _, calls := makeRerankTimingRoster()
	r.manifest.EmbeddingModel, r.manifest.EmbeddingDimensions = "text-embedding-3-small", 3
	logs := r.trialLogs
	id := uuid.NewString()
	header, err := json.Marshal(replayLogIdentity{Correlation: calls[0], Team: logs.scope.TeamID, Owner: logs.scope.OwnerID, Credential: logs.scope.CredentialID})
	require.NoError(t, err)
	req, err := json.Marshal(map[string]any{"model": r.manifest.EmbeddingModel, "dimensions": 3, "input": []string{"Synthetic query"}})
	require.NoError(t, err)
	reply, err := json.Marshal(map[string]any{"data": []any{map[string]any{"index": 0, "embedding": []float64{1, 0, 0}}}})
	require.NoError(t, err)
	logs.observeRerankEmbedding(header, req, id, "request", "captured", 200)
	logs.observeRerankEmbedding(header, reply, id, "response", "captured", 200)
	p := logs.calls[calls[0]]
	p.embeddingWires = logs.rerankEmbeddingWire
	span := stageInterval{Stage: "embedding_http", Exchange: id, Offset: 20, Duration: 50, Outcome: "success"}
	require.False(t, p.matchRerankEmbedding(span, []stageInterval{span}), "an HTTP payload alone is not lookup evidence")
	begin := stageInterval{Stage: "query_embedding", Offset: 10, Duration: 80, Outcome: "success"}
	require.True(t, p.matchRerankEmbedding(span, []stageInterval{span, begin}))
	logs.rerankQueryProof = map[string]map[string]bool{calls[0]: p.provenQueries}
	require.True(t, logs.rerankChannelsBound(calls[0], "Synthetic query", true, true, false))
	require.False(t, logs.rerankChannelsBound(calls[0], "Other query", true, true, false))
	require.False(t, logs.rerankChannelsBound(calls[1], "Synthetic query", true, true, false))
	require.False(t, logs.rerankChannelsBound(calls[0], "Synthetic query", false, true, false))
	require.False(t, logs.rerankChannelsBound(calls[0], "Synthetic query", false, false, false))
	require.False(t, logs.rerankChannelsBound(calls[0], "", false, false, true))
	require.True(t, logs.rerankChannelsBound(calls[1], "", false, false, true))
	require.False(t, p.matchRerankEmbedding(span, []stageInterval{span, begin}), "one physical proof may not be counted twice")
	forged, err := json.Marshal(replayLogIdentity{Correlation: calls[0], Team: uuid.NewString(), Owner: logs.scope.OwnerID, Credential: logs.scope.CredentialID})
	require.NoError(t, err)
	spoof := uuid.NewString()
	logs.observeRerankEmbedding(forged, req, spoof, "request", "captured", 200)
	logs.observeRerankEmbedding(header, reply, spoof, "response", "captured", 200)
	span.Exchange = spoof
	require.False(t, p.matchRerankEmbedding(span, []stageInterval{span, begin}))
}

func TestRerankTargetOptionalOrderIsNotProjectionFailure(t *testing.T) {
	id := uuid.NewString()
	complete, targetDegraded, rankDegraded := true, true, false
	index := 1
	branch := hopBranch{searchState: "current", decisionFallback: true, selected: []string{id}, hydrated: map[string]string{id: "checked-content"}}
	step := hopRound{
		terminal: &hopLookupTerminal{Space: "shared", Completed: &complete, Disposition: "search_degraded"},
		search:   &hopSearchReceipt{hopSearch: hopSearch{TargetState: "current", TargetDegraded: &targetDegraded}},
		rank: &hopRank{SearchState: "current", SearchDegraded: &rankDegraded, Spaces: []hopRankSpace{{Space: "shared", Lookups: []hopRankLookup{{
			Lookup: &index, Eligible: []hopItem{{Space: "shared", ID: id, Rank: 1, Hash: "checked-content"}},
		}}}}},
		branches: map[string]hopBranch{"shared": branch},
	}
	require.True(t, validCompletedHopLookup(step, 1, nil))
	p := &hopRequest{}
	p.steps[1] = step
	c := h.RerankCall{AttemptedLookups: 1, Lookups: []h.RerankLookup{{Lookup: 0}, {Lookup: 1}}, Stop: "search_degraded"}
	require.True(t, targetOnlyDecisionFallback(p, c))
	branch.decisionFallback, branch.degraded, branch.searchState = false, true, "failed"
	p.steps[1].branches["shared"] = branch
	require.False(t, targetOnlyDecisionFallback(p, c))
	require.False(t, validCompletedHopLookup(step, 1, nil), "the real targeted projection contradicts the protected healthy target header")
}
