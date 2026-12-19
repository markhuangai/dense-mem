package evalharness

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func scoredDecisionWork() DecisionWork {
	return DecisionWork{Tasks: 1, Batches: 1, Requests: 1, Validated: 1, ValidatedTasks: 1}
}

func TestRerankLogicalWorkNeedsClosedLookupAndAssessmentEvidence(t *testing.T) {
	basis := &SourceMembership{Version: 1, OrdinalHash: strings.Repeat("a", 64), GoldCount: 1, CandidateUnion: []uint32{1}, Returned: []uint32{1}}
	order := RerankOrder{Recall: [3]float64{1, 1, 1}, TextCoverage: 1, Membership: basis}
	mask := []uint32{1}
	newLookup := func(index int, work DecisionWork) RerankLookup {
		x := RerankLookup{Lookup: index, Grouping: "disabled", BeforeGrouping: mask, AfterGrouping: mask, AfterRefinement: mask,
			Preselection: mask, Channels: mask, Hydrated: mask, Shortlist: mask, Before: order, After: order, Reranking: work,
			Scored: work.ValidatedTasks, Degraded: work.Tasks - work.ValidatedTasks, Reasons: map[string]int{}}
		if x.Scored != 0 {
			x.Reasons["complete_valid_score_distribution"] = x.Scored
		}
		if x.Degraded != 0 {
			x.Reasons["optional_provider_failure"] = x.Degraded
		}
		return x
	}
	check := func(c RerankCall, strategy string, prefix bool) bool {
		timing := CallTiming{Tool: "recall_memory", Successful: true, ClientUS: 2000, ServerUS: 1000, Statements: 1, Residual: 1000, ProviderAttempts: 8}
		return validRerankCall(c, timing, CaseScore{InitialMS: 2}, strategy, basis, prefix)
	}
	require.False(t, (DecisionWork{Batches: 1, Requests: 1, Validated: 1}).valid())
	require.False(t, (DecisionWork{Requests: 1, ModelReported: 1, ModelOther: 1}).valid())
	require.True(t, (DecisionWork{Tasks: 1, Batches: 1, Requests: 1, Validated: 1, InterruptedTasks: 1}).valid())
	require.False(t, (DecisionWork{Tasks: 1, NotDispatched: 1, Failed: 1, InterruptedTasks: 1}).valid())
	require.True(t, (DecisionWork{Tasks: 1, ValidatedTasks: 1, Batches: 1, Requests: 2, Retries: 1, Validated: 1, Failed: 1}).valid())
	require.False(t, (DecisionWork{Tasks: 1, ValidatedTasks: 1, Batches: 1, Requests: 3, Retries: 2, Validated: 1, Failed: 2}).valid(),
		"a third wave exceeds the deployed complete-attempt limit")
	fallback := DecisionWork{Tasks: 1, Batches: 1, Requests: 1, Failed: 1}
	base := RerankCall{Stop: "off", Lookups: []RerankLookup{newLookup(0, scoredDecisionWork())}, Reranking: scoredDecisionWork()}
	require.True(t, check(base, "ordinary", false))
	empty := base
	empty.Lookups = []RerankLookup{newLookup(0, fallback)}
	empty.Reranking = fallback
	require.True(t, check(empty, "ordinary", false))
	empty.Reranking = scoredDecisionWork()
	require.False(t, check(empty, "ordinary", false), "a validated task is not a fallback")
	fault := base
	fault.Reranking.Add(scoredDecisionWork())
	require.False(t, check(fault, "ordinary", false), "an extra ordinary task has no lookup")
	fault = base
	fault.Lookups = []RerankLookup{newLookup(0, scoredDecisionWork())}
	fault.Lookups[0].AfterGrouping = []uint32{0}
	require.False(t, check(fault, "ordinary", false), "disabled grouping cannot report a loss")
	fault = base
	fault.Stop, fault.Rounds = "sufficient", 1
	require.False(t, check(fault, "decision_hop", false))
	fault.Assessment = scoredDecisionWork()
	require.True(t, check(fault, "decision_hop", false))
	fault.Stop = "assessment_unavailable"
	require.False(t, check(fault, "decision_hop", false))
	fault.Assessment = DecisionWork{Tasks: 1, Batches: 1, Requests: 2, Retries: 1, Failed: 1, Validated: 1}
	require.True(t, check(fault, "decision_hop", false), "logical cancellation can follow a physical validated body")
	fault.Assessment = DecisionWork{Tasks: 1, Batches: 1, Requests: 1, Validated: 1, InterruptedTasks: 1}
	require.True(t, check(fault, "decision_hop", false))
	fault.Stop, fault.AttemptedLookups, fault.Assessment = "deadline", 1, scoredDecisionWork()
	fault.AbandonedReranking = fallback
	require.True(t, check(fault, "decision_hop", false))
	fault.Stop = "exhausted"
	require.False(t, check(fault, "decision_hop", false))
	fault.Stop = "prefix_only"
	require.False(t, check(fault, "decision_hop", true), "an abandoned branch is not a completed lookup prefix")
	fault.AttemptedLookups, fault.Rounds = 0, 0
	fault.Assessment, fault.AbandonedReranking = DecisionWork{}, DecisionWork{}
	require.True(t, check(fault, "decision_hop", true))
	require.False(t, check(fault, "decision_hop", false))

	for _, tc := range []struct {
		stop                        string
		completed, attempted, turns int
		valid                       bool
	}{
		{"no_progress", 1, 1, 1, true},
		{"no_progress", 0, 0, 0, false},
		{"repeat_query", 1, 1, 1, true},
		{"exclusion_limit", 2, 2, 2, false},
		{"query_limit", 1, 1, 1, true},
		{"exhausted", 2, 2, 2, true},
		{"exhausted", 1, 1, 1, false},
		{"stale_evidence", 0, 0, 1, true},
		{"stale_evidence", 0, 0, 0, false},
		{"unknown_stop", 0, 0, 0, false},
	} {
		c := base
		c.Stop, c.Rounds, c.AttemptedLookups = tc.stop, tc.turns, tc.attempted
		c.Lookups = []RerankLookup{newLookup(0, scoredDecisionWork())}
		for j := 1; j <= tc.completed; j++ {
			c.Lookups = append(c.Lookups, newLookup(j, scoredDecisionWork()))
			c.Reranking.Add(scoredDecisionWork())
		}
		for range tc.turns {
			c.Assessment.Add(scoredDecisionWork())
		}
		require.Equal(t, tc.valid, check(c, "decision_hop", false), "%s must agree with the proved hop bounds", tc.stop)
	}
}

func TestRerankRestoredRankIsDiscreteAtEachCutoff(t *testing.T) {
	mask := []uint32{0b111111}
	basis := &SourceMembership{Version: 1, OrdinalHash: strings.Repeat("b", 64), GoldCount: 6, CandidateUnion: mask, Returned: mask}
	order := RerankOrder{Recall: [3]float64{1.0 / 6, 5.0 / 6, 1}, TextCoverage: 1, Membership: basis}
	l := RerankLookup{Lookup: 0, Scored: 1, Reasons: map[string]int{"complete_valid_score_distribution": 1},
		Grouping: "disabled", Channels: mask, Hydrated: mask, BeforeGrouping: mask, AfterGrouping: mask,
		AfterRefinement: mask, Preselection: mask, Shortlist: mask, Before: order, After: order, Reranking: scoredDecisionWork()}
	require.True(t, validRerankLookup(l, 0, basis))
	for _, bogus := range [][3]float64{{.1, 5.0 / 6, 1}, {2.0 / 6, 5.0 / 6, 1}, {1.0 / 6, 1, 1},
		{1.0 / 6, 5.0 / 6, 5.0 / 6}, {0, 5.0 / 6, 1}, {0, 0, 1}} {
		l.After.Recall = bogus
		require.False(t, validRerankLookup(l, 0, basis), "replayed fractions must credit actual discrete source slots")
	}
	l.After = order
	for _, tc := range []struct {
		name   string
		mutate func(*RerankLookup)
	}{
		{"unscored count attached to a closed lookup", func(x *RerankLookup) { x.Unscored = 1 }},
		{"unknown machine reason", func(x *RerankLookup) { x.Reasons = map[string]int{"nondiagnostic": 1} }},
		{"missing stage membership words", func(x *RerankLookup) { x.Hydrated = nil }},
		{"stage reports gold outside the proved channels", func(x *RerankLookup) { x.Hydrated = []uint32{1 << 9} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := l
			tc.mutate(&x)
			require.False(t, validRerankLookup(x, 0, basis))
		})
	}
	require.False(t, discreteRerankRecall([3]float64{}, 0), "a missing gold universe must not be published as zero recall")
}

func TestRerankReturnedRecallUsesOnlyNewlyAvailableSlots(t *testing.T) {
	mask := []uint32{0b111111}
	membership := &SourceMembership{Version: 1, OrdinalHash: strings.Repeat("c", 64), GoldCount: 6, CandidateUnion: mask, Returned: mask}
	order := RerankOrder{Recall: [3]float64{1.0 / 6, 5.0 / 6, 1}, TextCoverage: 1, Membership: membership}
	work := scoredDecisionWork()
	lookup := RerankLookup{Scored: 1, Reasons: map[string]int{"complete_valid_score_distribution": 1},
		Grouping: "disabled", Channels: mask, Hydrated: mask, BeforeGrouping: mask, AfterGrouping: mask,
		AfterRefinement: mask, Preselection: mask, Shortlist: mask, Before: order, After: order, Reranking: work}
	call := RerankCall{Stop: "sufficient", Rounds: 1, Lookups: []RerankLookup{lookup}, Reranking: work, Assessment: work}
	var initialUS int64
	reported := CaseScore{Policy: "single", Completed: true, MemoryCalls: 1, InitialMS: 2, AllSupport: true,
		Recall1: 1.0 / 6, Recall5: 5.0 / 6, Recall10: 1, Membership: membership,
		TrialOutcome: &TrialOutcome{Version: 1, Hit1: true, Hit5: true, Hit10: true},
		Timing: &TrialTiming{Version: 2, Calls: []CallTiming{{Tool: "recall_memory", Successful: true, ClientUS: 2000,
			ServerUS: 1000, Residual: 1000, Statements: 1, ProviderAttempts: 2}}},
		Rerank: &RerankMeasurement{Version: 1, Complete: true, InitialSearchUS: &initialUS, FinalUnion: "verified", Calls: []RerankCall{call}}}
	require.NoError(t, validateRerankScore(reported, "decision_hop"))
	reported.Recall1, reported.TrialOutcome.Hit1 = 0, false
	require.Error(t, validateRerankScore(reported, "decision_hop"), "four new slots cannot add five sources")
	reported.Recall5, reported.TrialOutcome.Hit5 = 0, false
	require.Error(t, validateRerankScore(reported, "decision_hop"), "five new slots cannot add six sources")
}
