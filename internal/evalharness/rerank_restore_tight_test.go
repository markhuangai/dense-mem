package evalharness

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRerankV2RestoredTimingRequiresObservedNumericFields(t *testing.T) {
	timing := TrialTiming{Version: 2, Calls: []CallTiming{{Tool: "recall_memory", Successful: true, Statements: 1}}}
	full, err := json.Marshal(timing)
	require.NoError(t, err)
	for _, target := range []any{&CaseScore{}, &trialMeasurement{}} {
		raw := append(append([]byte("{\"timing\":"), full...), '}')
		require.NoError(t, json.Unmarshal(raw, target))
		for _, field := range []string{"reader_http_us", "server_us", "sql_only_us", "provider_attempts", "embedding_http_us"} {
			t.Run(field, func(t *testing.T) {
				key := "\"" + field + "\":"
				missing := strings.Replace(string(raw), key+"0,", "", 1)
				require.NotEqual(t, string(raw), missing)
				require.Error(t, json.Unmarshal([]byte(missing), target))
				null := strings.Replace(string(raw), key+"0", key+"null", 1)
				require.Error(t, json.Unmarshal([]byte(null), target))
			})
		}
	}
	// Older shapes are not retroactively subject to the v2 fields.
	var old TrialTiming
	require.NoError(t, json.Unmarshal([]byte("{\"version\":1,\"calls\":[{\"tool\":\"recall_memory\",\"server_us\":0}]}"), &old))
	require.Equal(t, 1, old.Version)
}

func TestRerankCompletedHealthyTargetAndVerifiedFinalHydration(t *testing.T) {
	membership := func(union, returned uint32) *SourceMembership {
		return &SourceMembership{Version: 1, OrdinalHash: strings.Repeat("a", 64), GoldCount: 2,
			CandidateUnion: []uint32{union}, Returned: []uint32{returned}}
	}
	makeLookup := func(index int, m *SourceMembership, r [3]float64, work DecisionWork, name string) RerankLookup {
		mask := m.CandidateUnion
		order := RerankOrder{Recall: r, Membership: m}
		return RerankLookup{Lookup: index, Reasons: map[string]int{name: 1}, Reranking: work, Scored: work.ValidatedTasks,
			Degraded: work.Tasks - work.ValidatedTasks, Skipped: 1 - work.Tasks, Channels: mask, Hydrated: mask, Grouping: "disabled",
			BeforeGrouping: mask, AfterGrouping: mask, AfterRefinement: mask, Preselection: mask, Shortlist: mask, Before: order, After: order}
	}
	scored := scoredDecisionWork()
	failed := DecisionWork{Tasks: 1, Batches: 1, Requests: 1, Failed: 1}
	initial := makeLookup(0, membership(1, 1), [3]float64{.5, .5, .5}, scored, "complete_valid_score_distribution")
	optional := makeLookup(1, membership(2, 0), [3]float64{}, failed, "optional_provider_failure")
	var initialUS int64
	c := RerankCall{Stop: "search_degraded", Rounds: 1, AttemptedLookups: 1, TargetDecisionFallback: true,
		Reranking: scored, Assessment: scored, Lookups: []RerankLookup{initial, optional}}
	c.Reranking.Add(failed)
	s := CaseScore{Policy: "single", Completed: true, Degraded: true, MemoryCalls: 1, InitialMS: 2, Recall1: .5, Recall5: .5, Recall10: .5,
		Membership: membership(3, 1), TrialOutcome: &TrialOutcome{Version: 1, Hit1: true, Hit5: true, Hit10: true},
		Timing: &TrialTiming{Version: 2, Calls: []CallTiming{{Tool: "recall_memory", Successful: true,
			ClientUS: 2000, ServerUS: 1000, Residual: 1000, Statements: 1, ProviderAttempts: 3}}},
		Rerank: &RerankMeasurement{Version: 1, Complete: true, InitialSearchUS: &initialUS, OptionalFallbackOnly: true,
			FinalUnion: "verified", Calls: []RerankCall{c}}}
	require.NoError(t, validateRerankScore(s, "decision_hop"))
	s.Recall1 = .25
	require.Error(t, validateRerankScore(s, "decision_hop"), "a numerically plausible but nondiscrete returned top-one fraction is not evidence")
	s.Recall1 = .5
	s.Rerank.Calls[0].TargetDecisionFallback = false
	require.Error(t, validateRerankScore(s, "decision_hop"))
	s.Rerank.OptionalFallbackOnly = false
	require.NoError(t, validateRerankScore(s, "decision_hop"), "a genuine degraded projection does not become a healthy optional-Decision fallback")
	s.Rerank.OptionalFallbackOnly = true
	s.Rerank.Calls[0].TargetDecisionFallback = true
	s.Rerank.Calls[0].Lookups = []RerankLookup{initial}
	s.Rerank.Calls[0].Reranking = scored
	require.Error(t, validateRerankScore(s, "decision_hop"), "an incomplete target cannot certify its healthy optional fallback")
	unhealthy := makeLookup(1, membership(2, 0), [3]float64{}, DecisionWork{}, "projection_unhealthy")
	s.Rerank.Calls[0].Lookups = []RerankLookup{initial, unhealthy}
	require.Error(t, validateRerankScore(s, "decision_hop"), "an unhealthy projection is not eligible for optional-only")
	s.Rerank.Calls[0].Lookups = []RerankLookup{initial, makeLookup(1, membership(0, 0), [3]float64{}, failed, "optional_provider_failure")}
	s.Rerank.Calls[0].Reranking.Add(failed)
	require.Error(t, validateRerankScore(s, "decision_hop"), "a verified final union cannot expand beyond certified hydrated stages")
	s.Rerank.FinalUnion, s.Membership = "lower_bound", membership(1, 1)
	require.NoError(t, validateRerankScore(s, "decision_hop"))
}

func TestRerankV2TraceCannotClaimDecisionOnlyTime(t *testing.T) {
	for _, field := range []string{"assessment", "rerank"} {
		t.Run(field, func(t *testing.T) {
			trace := CallTiming{Tool: "trace_memory", Successful: true, ClientUS: 1000, ServerUS: 1000, Statements: 1,
				ProviderAttempts: 1, ProviderOnly: 5, Residual: 995}
			if field == "assessment" {
				trace.Assessment = 5
			} else {
				trace.Rerank = 5
			}
			timing := TrialTiming{Version: 1, Calls: []CallTiming{{Tool: "recall_memory", Successful: true,
				ClientUS: 1000, ServerUS: 1000, Statements: 1, Residual: 1000}, trace}}
			score := CaseScore{MemoryCalls: 2, InitialMS: 1}
			require.NoError(t, timing.Validate(score), "preserve legacy interpretation")
			timing.Version = 2
			require.ErrorContains(t, timing.Validate(score), "unexpected Decision time in Trace")
		})
	}
}
