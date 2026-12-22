package evalharness

import (
	"encoding/json"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitialSupportMeasuredZeroAndUnavailable(t *testing.T) {
	m, err := initialRoster([]Question{{ID: "q"}})
	require.NoError(t, err)
	m.Outcomes[0].Status = "validated"
	for _, value := range []string{"null", "0"} {
		require.NoError(t, m.summarize())
		b, err := json.Marshal(m.Summary)
		require.NoError(t, err)
		for _, k := range []string{"timely_any_support", "timely_all_support"} {
			require.Contains(t, string(b), `"`+k+`":`+value)
		}
		m.Outcomes[0].Support = &SentenceCoverage{Mapped: 1}
	}
}
func TestInitialOutcomesDeadlineRecoveryAndSupport(t *testing.T) {
	roster := []Question{{ID: "a"}, {ID: "b"}, {ID: "c"}, {ID: "d"}}
	_, err := initialRoster([]Question{{ID: "x"}, {ID: "x"}})
	require.Error(t, err)
	m, err := initialRoster(roster)
	require.NoError(t, err)
	dir := t.TempDir()
	cp := &scoreCheckpoint{directory: dir, hash: "seed", initial: m}
	for i, ns := range []int64{499999000, 500000000, 5000} {
		r := m.Outcomes[i]
		r.Status = "validated"
		r.ElapsedNS = ns
		r.Degraded = i == 2
		r.Support = &SentenceCoverage{Delivered: 1, Mapped: 1}
		r.Hits = 1
		require.NoError(t, cp.saveInitial(r))
	}
	require.NoError(t, m.summarize())
	require.Equal(t, 4, m.Summary.Assigned)
	require.Equal(t, 2, m.Summary.Under500)
	require.Equal(t, 1, *m.Summary.TimelyAll)
	require.Equal(t, int64(499999000), *m.Summary.P50)
	require.Equal(t, int64(500000000), *m.Summary.P95)
	recovered, _ := initialRoster(roster)
	for i := range recovered.Outcomes {
		recovered.Outcomes[i].Status = "missing"
	}
	require.Error(t, recovered.restore(dir, initialFilename(0), "other"))
	require.NoError(t, recovered.restore(dir, initialFilename(0), "seed"))
	require.Error(t, recovered.restore(dir, initialFilename(0), "seed"))
	require.FileExists(t, filepath.Join(dir, initialFilename(0)))
	require.NoError(t, recovered.summarize())
	require.Equal(t, 4, recovered.Summary.Assigned)
	require.Equal(t, 1, recovered.Summary.Validated)
}
func TestInitialSentenceCoverageUsesReturnedRunes(t *testing.T) {
	facts := []SupportFact{{"s", 1, 4}, {"s", 1, 4}}
	mapping := KnowledgeMapping{Partitions: map[string][]ImportedPartition{"s": {{EvidenceID: "a", SpanStart: 0, SpanEnd: 2}, {EvidenceID: "b", SpanStart: 2, SpanEnd: 5}}}}
	canonical := map[string]CanonicalEvidence{"a": {SourceID: "s", Content: "🌊青"}, "b": {SourceID: "s", Content: "石桥。"}}
	rows := []any{map[string]any{"evidence_id": "a", "context": "青"}, map[string]any{"evidence_id": "b", "context": "石桥"}}
	require.Equal(t, &SentenceCoverage{Delivered: 1, Mapped: 1}, sentenceCoverage(facts, rows, mapping, canonical))
	require.Equal(t, &SentenceCoverage{Mapped: 1}, sentenceCoverage(facts, rows[:1], mapping, canonical))
	require.Nil(t, sentenceCoverage(append(facts, SupportFact{}), rows, mapping, canonical))
	require.Nil(t, sentenceCoverage(nil, rows, mapping, canonical))
}

func TestLiveDecisionSelectionRequiresEffectiveProof(t *testing.T) {
	for _, hop := range []bool{false, true} {
		for _, provider := range []string{"default", "configured", "absent"} {
			m := Manifest{DecisionProvider: provider, MultiHop: &hop}
			configured := provider != "absent"
			s := ServerSettings{DecisionConfigured: &configured, RecallReranking: new(configured), MultiHop: &hop, DecisionRoute: "openai/gpt-6-luna"}
			if !configured {
				s.DecisionRoute = "absent"
			}
			require.NoError(t, s.verifySelection(m))
			s.MultiHop = new(!hop)
			require.Error(t, s.verifySelection(m))
			s.MultiHop = &hop
			s.RecallReranking = new(false)
			require.Equal(t, provider == "configured", s.verifySelection(m) != nil)
			s.DecisionConfigured = new(!configured)
			require.Error(t, s.verifySelection(m))
			s.DecisionConfigured = nil
			require.Error(t, s.verifySelection(m))
		}
	}
}

func TestInterruptedBeforeFirstReader(t *testing.T) {
	m := Manifest{RunID: "42-hotpotqa-off", WorkflowRunID: "42", Dataset: "hotpotqa", ReaderMode: "single", Condition: "off", Phase: "answers", Operation: "run", Mode: "live", DecisionProvider: "absent", MultiHop: new(false), OutputDir: filepath.Join(t.TempDir(), "public")}
	questions := []Question{{ID: "one"}, {ID: "two"}}
	report := NewReport(m, 2, 2)
	report.Identity.CanonicalHash = strings.Repeat("a", 64)
	report.ImportedRows = 2
	report.ServerSettings = &ServerSettings{DecisionRoute: "absent", DecisionConfigured: new(false), RecallReranking: new(false), MultiHop: new(false)}
	var err error
	report.Initial, err = initialRoster(questions)
	require.NoError(t, err)
	cp, err := newScoreCheckpoint(m.OutputDir, report)
	require.NoError(t, err)
	first := report.Initial.Outcomes[0]
	first.Status = "validated"
	first.ElapsedNS = 499999000
	first.Correlation = opaqueReference("one")
	first.Digest = initialDigest(nil, nil)
	require.NoError(t, cp.saveInitial(first))
	require.NoError(t, os.MkdirAll(m.OutputDir, 0700))
	drift := m
	drift.DecisionProvider = "configured"
	_, _, err = RecoverScores(drift, 2, questions)
	require.Error(t, err)
	recovered, saved, err := RecoverScores(m, 2, questions)
	require.NoError(t, err)
	require.True(t, saved)
	require.NotNil(t, recovered.Scores)
	require.Empty(t, recovered.Scores)
	require.Equal(t, 1, recovered.Initial.Summary.Statuses["missing"])
	require.Equal(t, 0.5, *recovered.Initial.Summary.Under500Rate)
	foreign := recovered
	foreign.Identity.WorkflowRunID = "other"
	require.ErrorContains(t, FinalizeReport(&foreign), "initial assignment")
	recovered.Scores = []CaseScore{{QuestionID: "one", InitialDigest: opaqueReference("different")}}
	require.ErrorContains(t, FinalizeReport(&recovered), "differs from committed initial Recall")
	recovered.Initial.Outcomes[1].Correlation = first.Correlation
	require.Error(t, recovered.Initial.summarize())
}

func TestDeliveredBoundarySpace(t *testing.T) {
	facts := []SupportFact{{"s", 0, 10}}
	mapping := KnowledgeMapping{Partitions: map[string][]ImportedPartition{"s": {{EvidenceID: "a", SpanEnd: 5}, {EvidenceID: "b", SpanStart: 5, SpanEnd: 10}}}}
	canonical := map[string]CanonicalEvidence{"a": {SourceID: "s", Content: "Blue "}, "b": {SourceID: "s", Content: "River"}}
	rows := []any{map[string]any{"evidence_id": "a", "context": "Blue "}, map[string]any{"evidence_id": "b", "context": "River"}}
	require.Equal(t, 1, sentenceCoverage(facts, rows, mapping, canonical).Delivered)
	normalized := initialDigest(rows, canonical)
	rows[0].(map[string]any)["context"] = "Blue"
	require.Equal(t, normalized, initialDigest(rows, canonical))
	require.Zero(t, sentenceCoverage(facts, rows, mapping, canonical).Delivered)
}
