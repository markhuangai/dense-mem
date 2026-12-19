package evalharness

import (
	"bytes"
	"encoding/json"
	w "github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"strings"
	"testing"
)

func TestRerankRejectsExplicitLegacyNullAliasesAndWrongHostedJob(t *testing.T) {
	for _, v := range []string{"null", "{}", "true", `{"version":3}`} {
		for _, obj := range []any{&Manifest{}, &Reproducibility{}} {
			require.Error(t, json.Unmarshal([]byte(`{"rerank_binding":`+v+`}`), obj))
		}
	}
	for _, v := range []string{`{"rerank":null}`, `{"RERANK":{}}`, `{"rerank_partial":null}`, `{"RERANK_PARTIAL":{}}`, `{"rerank_unavailable":null}`, `{"rerank_unavailable":""}`} {
		require.Error(t, json.Unmarshal([]byte(v), &CaseScore{}))
		require.Error(t, json.Unmarshal([]byte(v), &trialMeasurement{}))
	}
	for _, obj := range []any{Manifest{}, Reproducibility{}, CaseScore{}, trialMeasurement{}} {
		b, e := json.Marshal(obj)
		require.NoError(t, e)
		require.NotContains(t, string(b), "rerank")
	}
	m := splitFixture(t, "multi_turn")
	sha := strings.Repeat("a", 40)
	b := w.JobBinding{Version: 3, WorkflowRunID: m.WorkflowRunID, RunAttempt: 1, JobID: "51", WorkflowSHA: sha, HeadRef: "refs/heads/news", PreviewStatusID: "1", ProductionE2EStatusID: "2", RepositoryCIStatusID: "3"}
	m.RerankBinding = b
	require.Error(t, m.validateTrial())
	m.RerankBinding = w.JobBinding{}
	m.RecallTrial = "rerank"
	m.Strategy = "ordinary"
	m.Version = 4
	m.RerankBinding = b
	m.Mode = "live"
	r := NewReport(m, 1, 1)
	require.Equal(t, 4, r.Identity.Version)
	require.Equal(t, b, r.Identity.RerankBinding)
	q := r.Identity
	q.RerankBinding.JobID = "99"
	x, _ := json.Marshal(q)
	y, _ := json.Marshal(r.Identity)
	require.NotEqual(t, bytesHash(x), bytesHash(y))
}
func TestRerankCommittedRowsPartialProofAndSafeNumericShape(t *testing.T) {
	q, packet, corpus, mapping, canonical := scoringFixture()
	q.ID = "hotpotqa:0"
	seed := RetrievalSeed{Corpus: corpus, Mapping: mapping, Canonical: canonical}
	hits := []ReplayHit{{ID: testEvidenceA1, Context: "Alpha. "}}
	s, e := seed.ScoreReplay(q, hits)
	require.NoError(t, e)
	s.Policy, s.Completed, s.MemoryCalls = "multi_turn", true, 1
	s.InitialMS, s.ElapsedMS, s.FullMS = 17, 2, 19
	s.FirstReaderVersion, s.ReaderVersion = firstReaderVersion, readerVersion
	s.FirstReaderDigest, s.ReaderDigest, e = TrialReaderDigests(q.Query, s.Policy, packet.Initial)
	require.NoError(t, e)
	s.TrialOutcome = makeTrialOutcome(s, packet.Initial, HostResult{})
	m := Manifest{Version: 4, TrialIdentity: TrialIdentity{RecallTrial: "rerank", ReaderPolicy: "multi_turn"}, Strategy: "ordinary", Phase: "answers", Condition: "off", OutputDir: filepath.Join(t.TempDir(), "output")}
	report := NewReport(m, 1, 1)
	cp, e := newScoreCheckpoint(m.OutputDir, report)
	require.NoError(t, e)
	require.NoError(t, cp.save(0, s))
	original, e := json.Marshal(s)
	require.NoError(t, e)
	measured := s
	sample := int64(2000)
	measured.Timing = &TrialTiming{Version: 2, Calls: []CallTiming{{Tool: "recall_memory", Successful: true, ClientUS: 17000, ServerUS: 12000, Residual: 12000, Statements: 1}}}
	measured.Membership, e = seed.MeasureSources(q, s, []string{testEvidenceA1}, hits)
	require.NoError(t, e)
	v := RerankOrder{Recall: [3]float64{s.Recall1, s.Recall5, s.Recall10}, TextCoverage: s.InitialTextCoverage, Membership: measured.Membership}
	mask := v.Membership.CandidateUnion
	measured.Rerank = &RerankMeasurement{Version: 1, FinalUnion: "verified", Complete: true, InitialSearchUS: &sample, Calls: []RerankCall{{Call: 0, Stop: "off", Lookups: []RerankLookup{{Lookup: 0, Scored: 1, Reasons: map[string]int{"complete_valid_score_distribution": 1}, Channels: mask, Hydrated: mask, Grouping: "disabled", BeforeGrouping: mask, AfterGrouping: mask, AfterRefinement: mask, Preselection: mask, Shortlist: mask, Before: v, After: v, Reranking: scoredDecisionWork()}}, Reranking: scoredDecisionWork()}}}
	measured.Timing.Calls[0].ProviderAttempts = 1
	require.NoError(t, validateRerankScoreForQuestion(measured, "ordinary", &q))
	traced := measured
	trace := measured.Timing.Calls[0]
	trace.Tool, trace.ProviderAttempts = "trace_memory", 0
	traced.Timing = &TrialTiming{Version: 2, Calls: []CallTiming{measured.Timing.Calls[0], trace}}
	traced.MemoryCalls = 2
	require.NoError(t, validateRerankScoreForQuestion(traced, "ordinary", &q), "Trace contributes time but not a fabricated Recall order")
	traced.Rerank = &RerankMeasurement{
		Version: 1, Complete: true, InitialSearchUS: measured.Rerank.InitialSearchUS, FinalUnion: "verified",
		Calls: []RerankCall{measured.Rerank.Calls[0], measured.Rerank.Calls[0]},
	}
	require.Error(t, validateRerankScoreForQuestion(traced, "ordinary", &q), "a second Recall measurement requires a second Recall call")
	for _, check := range []struct {
		name  string
		alter func(*CaseScore)
	}{
		{"no actual reader calls", func(s *CaseScore) { s.MemoryCalls = 0 }},
		{"outcome contradicts the returned answer coverage", func(s *CaseScore) { s.TrialOutcome.Hit10 = !s.TrialOutcome.Hit10 }},
		{"final membership without an authenticated rerank", func(s *CaseScore) { s.Rerank = nil }},
		{"legacy timing on a v4 score", func(s *CaseScore) { s.Timing.Version = 1 }},
		{"unknown availability code", func(s *CaseScore) { s.RerankUnavailable = "unknown" }},
		{"unavailable score cannot declare a complete measure", func(s *CaseScore) { s.RerankUnavailable = "replay_conflict" }},
		{"initial lookup longer than the owned clock", func(s *CaseScore) { us := s.Timing.Calls[0].ServerUS + 1; s.Rerank.InitialSearchUS = &us }},
		{"call belongs to a different ordinal", func(s *CaseScore) { s.Rerank.Calls[0].Call = 1 }},
		{"final reported order differs from actual SDK order", func(s *CaseScore) {
			v := 0.0
			if s.InitialTextCoverage == v {
				v = 1
			}
			s.Rerank.Calls[0].Lookups[0].After.TextCoverage = v
		}},
	} {
		t.Run(check.name, func(t *testing.T) {
			var altered CaseScore
			raw, err := json.Marshal(measured)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(raw, &altered))
			check.alter(&altered)
			require.Error(t, validateRerankScoreForQuestion(altered, "ordinary", &q))
		})
	}
	require.NoError(t, cp.savePartialTiming([]CaseScore{measured}, []Question{q}))
	var side trialCheckpoint
	require.NoError(t, readJSON(filepath.Join(cp.directory, trialCheckpointFile), &side))
	scores := []CaseScore{s}
	require.NoError(t, side.join(cp.hash, scores, []Question{q}, "rerank", "ordinary"))
	require.Equal(t, measured.Rerank, scores[0].Rerank)
	require.Error(t, side.join("another job", []CaseScore{s}, []Question{q}, "rerank", "ordinary"))
	require.Error(t, side.join(cp.hash, []CaseScore{s}, []Question{q}, "hop", "ordinary"))
	again, _ := json.Marshal(s)
	require.Equal(t, original, again)
	b, e := json.Marshal(measured.Rerank)
	require.NoError(t, e)
	require.False(t, bytes.Contains(b, []byte(testEvidenceA1)))
	require.False(t, bytes.Contains(b, []byte("Alpha.")))
	require.Error(t, json.Unmarshal(bytes.Replace(b, []byte(`"lookup":0,`), []byte{}, 1), &RerankMeasurement{}))
	require.Error(t, json.Unmarshal(bytes.Replace(b, []byte(`"lookup":0`), []byte(`"lookup":null`), 1), &RerankMeasurement{}))
	fault := measured
	fault.Membership = nil
	fault.Rerank.FinalUnion = "lower_bound"
	require.Error(t, validateRerankScore(fault, "ordinary"))
	fault.Rerank.FinalUnion = "verified"
	latency := successfulTimings([]CaseScore{measured})
	require.Equal(t, "rerank-timing-v1", latency.Version)
	require.Equal(t, float64(2), latency.InitialSearch.P50)
	missing := measured
	missing.Rerank = nil
	missing.Membership = nil
	missing.RerankUnavailable = "physical_capture_unavailable"
	require.NoError(t, validateRerankScore(missing, "ordinary"))
	partial := measured
	partial.RerankPartial = &RerankPartialMeasurement{Version: 1, Scope: "certified_lower_bound", Calls: []RerankPartialCall{{
		RerankCall: measured.Rerank.Calls[0], Timing: measured.Timing.Calls[0],
	}}}
	partial.RerankUnavailable = "timing_unavailable"
	partial.Rerank, partial.Membership, partial.Timing = nil, nil, nil
	require.NoError(t, validateRerankScore(partial, "ordinary"))
	require.NoError(t, cp.savePartialTiming([]CaseScore{partial}, []Question{q}))
	require.NoError(t, readJSON(filepath.Join(cp.directory, trialCheckpointFile), &side))
	scores = []CaseScore{s}
	require.NoError(t, side.join(cp.hash, scores, []Question{q}, "rerank", "ordinary"))
	require.Equal(t, partial.RerankPartial, scores[0].RerankPartial)
	require.Nil(t, scores[0].Timing)
	require.Nil(t, scores[0].Membership)
	require.Nil(t, scores[0].Rerank)
	require.Error(t, side.join(cp.hash, []CaseScore{s}, []Question{q}, "hop", "ordinary"))
	row := side.Rows[q.ID]
	row.RerankPartial.Calls[0].Lookups[0].Reranking.ValidatedTasks = 0
	side.Rows[q.ID] = row
	side.Hash, e = side.digest(cp.hash)
	require.NoError(t, e)
	require.Error(t, side.join(cp.hash, []CaseScore{s}, []Question{q}, "rerank", "ordinary"), "a recomputed envelope cannot repair impossible work")
	latency = successfulTimings([]CaseScore{missing})
	require.Nil(t, latency.InitialSearch)
	require.NotNil(t, latency.ReturnedRecall)
}
func TestRerankCostsNeverSynthesizeUsageOrHTTP(t *testing.T) {
	require.True(t, (DecisionWork{Tasks: 1, NotDispatched: 1, Failed: 1}).valid())
	require.False(t, (DecisionWork{Tasks: 1, Failed: 1}).valid())
	require.False(t, (DecisionWork{Tasks: 1, Batches: 1, Requests: 1, Validated: 1, InputTokens: 4}).valid())
	require.False(t, (DecisionWork{Tasks: 1, Batches: 1, Requests: 1, Validated: 1, ModelReported: 1}).valid())
	require.True(t, (DecisionWork{Tasks: 1, Batches: 1, Requests: 1, Validated: 1, ValidatedTasks: 1, ModelReported: 1, ModelConfigured: 1, InputReports: 1}).valid())
}

func TestRerankPartialCanCrossTraceButNotAnUnprovedRecall(t *testing.T) {
	q, _, _, _, _ := scoringFixture()
	ordinal, pin, err := ordinalKey(q)
	require.NoError(t, err)
	mask := []uint32{1}
	basis := &SourceMembership{Version: 1, OrdinalHash: pin, GoldCount: len(ordinal), CandidateUnion: mask, Returned: mask}
	clock := CallTiming{Tool: "recall_memory", Successful: true, ClientUS: 2000, ServerUS: 1000, Residual: 1000, Statements: 1, ProviderAttempts: 1}
	trace := clock
	trace.Tool = "trace_memory"
	makeCase := func() CaseScore {
		lookup := func() RerankLookup {
			r := RerankOrder{Recall: [3]float64{1.0 / float64(len(ordinal)), 1.0 / float64(len(ordinal)), 1.0 / float64(len(ordinal))}, Membership: basis}
			return RerankLookup{Scored: 1, Reasons: map[string]int{"complete_valid_score_distribution": 1},
				Grouping: "disabled", Channels: mask, Hydrated: mask, BeforeGrouping: mask, AfterGrouping: mask, AfterRefinement: mask, Preselection: mask,
				Shortlist: mask, Before: r, After: r, Reranking: scoredDecisionWork()}
		}
		owned := func(index int) RerankPartialCall {
			return RerankPartialCall{RerankCall: RerankCall{Call: index, Stop: "off", Lookups: []RerankLookup{lookup()}, Reranking: scoredDecisionWork()}, Timing: clock}
		}
		return CaseScore{QuestionID: q.ID, MemoryCalls: 3, InitialMS: 2, TrialOutcome: &TrialOutcome{Version: 1},
			RerankUnavailable: "physical_capture_unavailable", Timing: &TrialTiming{Version: 2, Calls: []CallTiming{clock, trace, clock}},
			RerankPartial: &RerankPartialMeasurement{Version: 1, Scope: "certified_lower_bound", Calls: []RerankPartialCall{owned(0), owned(2)}}}
	}
	require.NoError(t, validateRerankPartial(makeCase(), &q, "ordinary"))
	foreign := q
	foreign.ID += "-other"
	require.Error(t, validateRerankPartial(makeCase(), &foreign, "ordinary"))
	for _, check := range []struct {
		name  string
		alter func(*CaseScore)
	}{
		{"unproved intervening Recall", func(s *CaseScore) { s.Timing.Calls[1].Tool = "recall_memory" }},
		{"different independently verified clock", func(s *CaseScore) { s.Timing.Calls[2].ProviderAttempts++ }},
		{"no bound gold ordinal universe", func(s *CaseScore) { s.RerankPartial.Calls[0].Lookups[0].Before.Membership = nil }},
		{"initial request never completed", func(s *CaseScore) { s.TrialOutcome.Failure = "initial_recall" }},
	} {
		t.Run(check.name, func(t *testing.T) {
			s := makeCase()
			check.alter(&s)
			require.Error(t, validateRerankPartial(s, &q, "ordinary"))
		})
	}
}
