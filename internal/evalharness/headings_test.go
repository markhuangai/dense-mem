package evalharness

import (
	"encoding/json"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHeadingUnitEvaluation(t *testing.T) {
	native := &Native{}
	lock, measurement, err := native.prepareHeadings(t.Context(), "unverified")
	require.Error(t, err)
	require.Nil(t, lock)
	require.Nil(t, measurement)
	encoded, err := json.Marshal(HeadingMeasurement{Policy: "remember.heading.v1", Titles: 1, Skipped: 2, Generated: 3, Vectors: 4, Digest: "proof"})
	require.NoError(t, err)
	require.JSONEq(t, `{"policy":"remember.heading.v1","titles":1,"skipped":2,"generated":3,"vectors":4,"digest":"proof"}`, string(encoded))
}

func TestHeadingUnitEvaluationRecovery(t *testing.T) {
	q, _, sources, _, _ := scoringFixture()
	for _, state := range []string{"interrupted", "missing", "corrupt", "wrong_source", "no_vectors"} {
		t.Run(state, func(t *testing.T) {
			m := Manifest{RunID: "42-hotpotqa-off", WorkflowRunID: "42", Dataset: "hotpotqa", Condition: "off", Model: "fixture", ContextWindowTokens: 300000, HeadingPolicy: "remember.heading.v1", OutputDir: filepath.Join(t.TempDir(), "public")}
			require.NoError(t, os.Mkdir(m.OutputDir, 0700))
			report := NewReport(m, len(sources), 1)
			report.Identity.CanonicalHash = strings.Repeat("a", 64)
			report.ImportedRows = len(sources)
			report.Headings = &HeadingMeasurement{Policy: m.HeadingPolicy, Vectors: 2, Digest: strings.Repeat("b", 64)}
			switch state {
			case "missing":
				report.Headings = nil
			case "corrupt":
				report.Headings.Digest = "invalid"
			case "wrong_source":
				report.Identity.SourceRevision = "foreign"
			case "no_vectors":
				report.Headings.Vectors = 0
			}
			_, err := newScoreCheckpoint(m.OutputDir, report)
			require.NoError(t, err)
			got, recovered, err := RecoverScores(m, len(sources), []Question{q})
			if state != "interrupted" {
				require.Error(t, err)
				require.False(t, recovered)
				require.NoFileExists(t, filepath.Join(m.OutputDir, "scores.json"))
				return
			}
			require.NoError(t, err)
			require.True(t, recovered)
			require.False(t, got.Complete)
			require.Equal(t, report.Headings, got.Headings)
			require.Equal(t, 2, got.ExpectedAnswers)
			require.Len(t, got.Matrix, 2)
			for _, reader := range got.Matrix {
				require.Equal(t, 1, reader.Missing)
			}
		})
	}
}

func TestHeadingUnitEvaluationMembership(t *testing.T) {
	q, _, _, _, canonical := scoringFixture()
	c := &Capture{InitialRecalls: map[string]*InitialHops{}}
	c.RegisterInitial("first", q)
	h := c.InitialRecalls["first"]
	h.MeasureUnion([]string{testEvidenceA1, testEvidenceA2, testEvidenceB}, []string{testEvidenceA1, testEvidenceA2}, canonical)
	h.Finish(false, 1)
	m := membership(h.gold, []string{"source-a"})
	report := Report{Scores: []CaseScore{{QuestionID: q.ID, Recall10: .5, Membership: m, Policy: "single"}, {QuestionID: q.ID, Recall10: .5, Membership: m, Policy: "multi_turn"}}}
	cp, err := newScoreCheckpoint(filepath.Join(t.TempDir(), "public"), Report{})
	require.NoError(t, err)
	require.NoError(t, c.attachMembership(&report, cp, []Question{q}))
	for _, s := range report.Scores {
		var record checkpointScore
		require.NoError(t, readJSON(filepath.Join(cp.directory, scoreFilename(0, s.Policy)), &record))
		require.Equal(t, s.Membership, record.Score.Membership)
		require.True(t, matchesOrdinals(record.Score, q))
		require.Equal(t, []uint32{3}, s.Membership.Union)
		require.Equal(t, []uint32{1}, s.Membership.Returned)
		raw, err := json.Marshal(s.Membership)
		require.NoError(t, err)
		require.NotContains(t, string(raw), "source-a")
		require.NotContains(t, string(raw), testEvidenceA1)
	}
	q.GoldSources = []string{"source-a", "unjudged"}
	require.False(t, matchesOrdinals(report.Scores[0], q))
	h.union.Union[0] = 2
	require.False(t, h.union.valid(.5, true))
}
