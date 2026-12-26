package evalharness

import (
	"encoding/json"
	"fmt"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHeadingUnitEvaluation(t *testing.T) {
	native := &Native{}
	lock, measurement, err := native.acquireHeadings(t.Context(), Manifest{HeadingPolicy: "unverified", Operation: "backfill-headings"})
	require.Error(t, err)
	require.Nil(t, lock)
	require.Nil(t, measurement)
	encoded, err := json.Marshal(HeadingMeasurement{Policy: "remember.heading.v1", Titles: 1, Skipped: 2, Generated: 3, Vectors: 4, Digest: "proof"})
	require.NoError(t, err)
	require.JSONEq(t, `{"policy":"remember.heading.v1","titles":1,"skipped":2,"generated":3,"vectors":4,"digest":"proof"}`, string(encoded))
}

func TestHeadingUnitEvaluationRecovery(t *testing.T) {
	q, _, sources, _, _ := scoringFixture()
	for _, state := range []string{"interrupted", "missing", "corrupt", "wrong_source", "no_vectors", "different_proof", "wrong_sample"} {
		t.Run(state, func(t *testing.T) {
			m := Manifest{RunID: "42-hotpotqa-off", WorkflowRunID: "42", Dataset: "hotpotqa", Condition: "off", Model: "fixture", ContextWindowTokens: 300000, HeadingPolicy: "remember.heading.v1", OutputDir: filepath.Join(t.TempDir(), "public")}
			require.NoError(t, os.Mkdir(m.OutputDir, 0700))
			report := NewReport(m, len(sources), 1)
			report.Identity.CanonicalHash = strings.Repeat("a", 64)
			report.ImportedRows = len(sources)
			report.Headings = &HeadingMeasurement{Policy: m.HeadingPolicy, Vectors: 2, Digest: strings.Repeat("b", 64)}
			proof := report.Headings.Proof()
			m.ExpectedHeadings = &proof
			switch state {
			case "different_proof":
				proof.Digest = strings.Repeat("a", 64)
			case "wrong_sample":
				report.Identity.Smoke = true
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

func TestHeadingUnitLocalBackfill(t *testing.T) {
	m := Manifest{Version: 1, SeedBuildID: "local-" + strings.Repeat("a", 32), Mode: "live", Dataset: "musique", Operation: "backfill-headings",
		Image: "ghcr.io/markhuangai/dense-mem-preview@sha256:" + strings.Repeat("b", 64), SourceRevision: strings.Repeat("c", 40), BaseRelease: "v2.9.8",
		RegistryHash: strings.Repeat("d", 64), SeedImage: "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + strings.Repeat("f", 64),
		HeadingPolicy: "remember.heading.v1", Model: "dense-mem-testing", EmbeddingModel: "text-embedding-3-small", EmbeddingDimensions: 1536,
		ContextWindowTokens: 500000, ModelDeadline: time.Now().UTC().Add(time.Hour).Truncate(time.Second), DataDir: "data", SeedDir: "seed", OutputDir: "public"}
	m.RunID = m.DatasetRunID()
	for key, value := range map[string]string{"GITHUB_ACTIONS": "", "EVAL_LOCAL_SEED_ID": m.SeedBuildID, "EVAL_IMAGE": m.Image,
		"EVAL_SOURCE_REVISION": m.SourceRevision, "EVAL_SEED_IMAGE": m.SeedImage} {
		t.Setenv(key, value)
	}
	file := filepath.Join(t.TempDir(), "manifest.json")
	read := func(v Manifest) error {
		require.NoError(t, writeJSON(file, v))
		_, err := ReadManifest(file)
		return err
	}
	require.NoError(t, read(m))
	require.Equal(t, m.SeedImage, m.PostgresRuntimeImage())
	m.ResumeScope = &Scope{}
	require.NoError(t, read(m))
	for _, mutate := range []func(*Manifest){
		func(v *Manifest) { v.Phase = "answers" }, func(v *Manifest) { v.AnswerWorkers = 4 }, func(v *Manifest) { v.ImportWorkers = 1 },
		func(v *Manifest) { v.SkipAISecurityReview = true }, func(v *Manifest) { v.IntakeProof = true }, func(v *Manifest) { v.DecisionProvider = "configured" },
		func(v *Manifest) { v.HeadingPolicy = "" }, func(v *Manifest) { v.ScoringSet = scoringSmoke }, func(v *Manifest) { v.SeedImage += "0" },
		func(v *Manifest) { v.SourceRevision = strings.Repeat("e", 40) }, func(v *Manifest) { v.Image = strings.ReplaceAll(v.Image, "bbb", "ccc") },
	} {
		v := m
		mutate(&v)
		require.Error(t, read(v))
	}
	m.Operation, m.ResumeScope, m.SeedImage = "verify-seed", nil, "sha256:"+strings.Repeat("a", 64)
	require.ErrorContains(t, read(m), "frozen heading proof")
	m.ExpectedHeadings = &HeadingMeasurement{Policy: m.HeadingPolicy, Digest: strings.Repeat("a", 64), Titles: 1, Vectors: 2,
		Contract: strings.Repeat("b", 64), Generation: strings.Repeat("c", 64)}
	require.NoError(t, read(m))
	m.ExpectedHeadings.Assessments = 1
	require.ErrorContains(t, read(m), "frozen heading proof")
}

func TestHeadingUnitSmokeRoster(t *testing.T) {
	questions := make([]Question, 1000)
	for i := range questions {
		questions[i].ID = fmt.Sprintf("hotpotqa:%d", i)
	}
	m := Manifest{Mode: "live", ReaderMode: "single", ScoringSet: scoringSmoke}
	roster, err := initialRoster(questions[:10])
	require.NoError(t, err)
	m.PlannedRosterSHA256 = roster.Roster
	for _, q := range questions[:10] {
		m.QuestionIDs = append(m.QuestionIDs, q.ID)
	}
	for _, n := range []int{0, 10, 999} {
		_, err := m.ScoringQuestions(questions[:n])
		require.Error(t, err)
	}
	sample, err := m.ScoringQuestions(questions)
	require.NoError(t, err)
	require.Equal(t, questions[:10], sample)
	require.Equal(t, 10, cap(sample))
	report := NewReport(m, 9811, len(sample))
	require.True(t, report.Identity.Smoke)
	require.Equal(t, 10, report.ExpectedAnswers)
	m.ScoringSet = scoringFull
	roster, err = initialRoster(questions)
	require.NoError(t, err)
	m.PlannedRosterSHA256 = roster.Roster
	for _, q := range questions[10:] {
		m.QuestionIDs = append(m.QuestionIDs, q.ID)
	}
	full, err := m.ScoringQuestions(questions)
	require.NoError(t, err)
	require.Equal(t, questions, full)
}
