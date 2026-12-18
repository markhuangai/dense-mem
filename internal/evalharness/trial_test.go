package evalharness

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/stretchr/testify/require"
)

func splitFixture(t *testing.T, policy string) Manifest {
	t.Helper()
	matrix := `{"version":1,"recall_trial":"split","cells":[{"dataset":"hotpotqa","strategy":"ordinary","reader_policy":"single"},{"dataset":"hotpotqa","strategy":"ordinary","reader_policy":"multi_turn"}]}`
	m := Manifest{
		Version: 2, WorkflowRunID: "42", PR: "81", SourceRevision: strings.Repeat("a", 40), RegistryHash: strings.Repeat("c", 64),
		TrialIdentity: TrialIdentity{RecallTrial: "split", ReaderPolicy: policy, RunAttempt: 1, SourceRepository: "markhuangai/dense-mem", BaseRevision: strings.Repeat("b", 40), SeedVersion: "20261214T004300000Z-v2.9.6", ManifestHash: bytesHash([]byte(matrix))},
		Dataset:       "hotpotqa", Mode: "fixtures", Phase: "answers", Condition: "off", Operation: "run", Model: "fixture", ContextWindowTokens: 300000, EmbeddingDimensions: 1536, EmbeddingModel: "text-embedding-3-small", AnswerWorkers: 6,
		Image: "ghcr.io/markhuangai/dense-mem@sha256:" + strings.Repeat("a", 64), SeedImage: "sha256:" + strings.Repeat("d", 64),
		SeedDir: "seed", DataDir: "data", OutputDir: filepath.Join(t.TempDir(), "public"), ModelDeadline: time.Now().Add(time.Hour).Truncate(time.Second).UTC(),
	}
	m.RunID = m.DatasetRunID()
	for key, value := range map[string]string{
		"GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted", "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1",
		"EVAL_TRIAL_MANIFEST": matrix, "EVAL_MANIFEST_SHA256": m.ManifestHash, "EVAL_READER_POLICY": policy, "EVAL_RECALL_TRIAL": "split",
		"EVAL_SOURCE_REPOSITORY": m.SourceRepository, "EVAL_SOURCE_REVISION": m.SourceRevision, "EVAL_BASE_REVISION": m.BaseRevision,
		"EVAL_IMAGE": m.Image, "EVAL_SEED_IMAGE": m.SeedImage, "EVAL_SEED_VERSION": m.SeedVersion, "EVAL_PR_NUMBER": m.PR, "EVAL_DATASET": m.Dataset,
		"EVAL_MODE": "fixtures", "EVAL_ANSWER_WORKERS": "6", "EVAL_PHASE": "answers", "EVAL_RETRIEVAL_PASS": "", "EVAL_MODEL_DEADLINE_EPOCH": strconv.FormatInt(m.ModelDeadline.Unix(), 10),
	} {
		t.Setenv(key, value)
	}
	return m
}

func TestSplitEvaluationAdmission(t *testing.T) {
	for _, policy := range []string{"single", "multi_turn"} {
		m := splitFixture(t, policy)
		path := filepath.Join(t.TempDir(), "manifest.json")
		require.Equal(t, "42-hotpotqa-off-"+policy, m.RunID)
		require.NoError(t, writeJSON(path, m))
		got, err := ReadManifest(path)
		require.NoError(t, err)
		require.Equal(t, m, got)
		registry, err := ReadRegistry("../../tests/eval/fixtures/datasets.json")
		require.NoError(t, err)
		require.NoError(t, got.VerifyTrialMatrix(registry))
		public, err := ReadRegistry("../../tests/eval/datasets.json")
		require.NoError(t, err)
		require.Error(t, got.VerifyTrialMatrix(public))
		t.Setenv("EVAL_TRIAL_MANIFEST", "{}")
		require.Error(t, got.VerifyTrialMatrix(registry))
		for _, change := range []func(*Manifest){
			func(b *Manifest) { b.ReaderPolicy = "unknown" }, func(b *Manifest) { b.RecallTrial = "" }, func(b *Manifest) { b.RecallTrial = "unknown" },
			func(b *Manifest) { b.BaseRevision = strings.Repeat("f", 40) }, func(b *Manifest) { b.RunAttempt = 2 },
			func(b *Manifest) { b.SeedVersion = "latest" }, func(b *Manifest) { b.Pass = "default-live-1" }, func(b *Manifest) { b.Phase = "previous_prompt" },
			func(b *Manifest) { b.Dataset = "unregistered" }, func(b *Manifest) { b.Model = "other" }, func(b *Manifest) { b.AnswerWorkers = 4 },
		} {
			b := m
			change(&b)
			b.RunID = b.DatasetRunID()
			require.NoError(t, writeJSON(path, b))
			_, err = ReadManifest(path)
			require.Error(t, err)
		}
	}
}

func TestSplitEvaluationOneReader(t *testing.T) {
	q, o, items, mapping, canonical := scoringFixture()
	var corpus []CorpusItem
	for _, item := range items {
		corpus = append(corpus, item)
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("X-Correlation-ID", uuid.NewString())
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"structuredContent": o.Initial.Result}})
	}))
	defer server.Close()
	questions := []Question{q, q}
	questions[0].ID, questions[1].ID = "hotpotqa:0", "hotpotqa:1"
	var previous CaseScore
	for _, policy := range []string{"single", "multi_turn"} {
		requests.Store(0)
		m := splitFixture(t, policy)
		client := &HTTPClient{BaseURL: server.URL, Client: server.Client(), APIKey: "fixture", Capture: newRunnerCaptureFixture(io.Discard, m.RunID)}
		transport := scriptedAnswer(func(_ context.Context, req modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
			if !strings.Contains(req.Messages[1].Content, `"policy":"`+policy+`"`) || strings.Contains(req.Messages[1].Content, "source-a") {
				t.Error("wrong reader or gold label in model request")
			}
			body, err := json.Marshal(hostAction{Action: "answer", Answer: "Postgres", Citations: []Citation{}})
			return modelprovider.StructuredResult{Content: string(body)}, err
		})
		scores, err := runCondition(t.Context(), m, corpus, questions, mapping, canonical, client, transport, nil)
		require.NoError(t, err)
		require.Len(t, scores, 2)
		require.EqualValues(t, 2, requests.Load())
		require.NotEqual(t, scores[0].QuestionID, scores[1].QuestionID)
		require.NotEmpty(t, scores[0].TrialObservation.Initial.CorrelationID)
		require.NotEqual(t, scores[0].TrialObservation.Initial.CorrelationID, scores[1].TrialObservation.Initial.CorrelationID)
		for _, score := range scores {
			require.True(t, score.Completed)
			require.Equal(t, policy, score.Policy)
			require.Equal(t, firstReaderVersion, score.FirstReaderVersion)
			require.Equal(t, scores[0].FirstReaderDigest, score.FirstReaderDigest)
			require.NotEmpty(t, score.ReaderDigest)
		}
		if policy == "multi_turn" {
			require.Equal(t, previous.FirstReaderDigest, scores[0].FirstReaderDigest)
			require.Equal(t, previous.InitialDigest, scores[0].InitialDigest)
			require.NotEqual(t, previous.ReaderDigest, scores[0].ReaderDigest)
		}
		previous = scores[0]
		t.Setenv("GITHUB_RUN_ATTEMPT", "2")
		_, err = runCondition(t.Context(), m, corpus, questions, mapping, canonical, client, transport, nil)
		require.Error(t, err)
		require.EqualValues(t, 2, requests.Load())
	}
}

// Exercise the shared and independent runners, not just the scorer helper.
// Deliberately vary the result order by question and give only multi_turn the
// extra supporting text. Each call gets fresh volatile identifiers.
func TestSplitEvaluationSharedAndSplitScoringParity(t *testing.T) {
	q, _, items, mapping, canonical := scoringFixture()
	q.ID = "hotpotqa:0"
	second := q
	second.ID, second.Query, second.Answers = "hotpotqa:1", "Which version?", []string{"Postgres v16"}
	questions := []Question{q, second}
	corpus := make([]CorpusItem, 0, len(items))
	for _, item := range items {
		corpus = append(corpus, item)
	}
	var initialCalls, followups atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Params struct {
				Arguments struct {
					Query string `json:"query"`
				} `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			t.Error(err)
			return
		}
		hit := func(id string) map[string]string {
			return map[string]string{"evidence_id": id, "context": canonical[id].Content}
		}
		var hits []map[string]string
		switch req.Params.Arguments.Query {
		case q.Query:
			initialCalls.Add(1)
			hits = []map[string]string{hit(testEvidenceA1), hit(testEvidenceA2)}
		case second.Query:
			initialCalls.Add(1)
			hits = []map[string]string{hit(testEvidenceOther), hit(testEvidenceA2), hit(testEvidenceA1)}
		case "retrieve remaining fixture evidence":
			followups.Add(1)
			hits = []map[string]string{hit(testEvidenceB)}
		default:
			t.Error("unexpected fixture query")
			http.Error(w, "unexpected fixture query", http.StatusBadRequest)
			return
		}
		w.Header().Set("X-Correlation-ID", uuid.NewString())
		if err := json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"structuredContent": map[string]any{
			"recall_id": uuid.NewString(), "results": hits,
		}}}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	reader := scriptedAnswer(func(_ context.Context, req modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		var input struct {
			Policy    string `json:"policy"`
			Remaining int    `json:"remaining_memory_calls"`
		}
		if err := json.Unmarshal([]byte(req.Messages[len(req.Messages)-1].Content), &input); err != nil {
			return modelprovider.StructuredResult{}, err
		}
		if input.Policy != "single" && input.Policy != "multi_turn" {
			return modelprovider.StructuredResult{}, errors.New("unexpected fixture reader")
		}
		answer := hostAction{Action: "answer", Answer: "Postgres", Citations: []Citation{{EvidenceID: testEvidenceA1, Quote: "Alpha."}}}
		if input.Policy == "multi_turn" {
			if input.Remaining == 7 {
				answer = hostAction{Action: "recall", Query: "retrieve remaining fixture evidence", Citations: []Citation{}}
			} else {
				answer.Citations = append(answer.Citations, Citation{EvidenceID: testEvidenceB, Quote: "Gamma."})
			}
		}
		body, err := json.Marshal(answer)
		return modelprovider.StructuredResult{Content: string(body)}, err
	})
	run := func(m Manifest) []CaseScore {
		t.Helper()
		client := &HTTPClient{BaseURL: server.URL, Client: server.Client(), APIKey: "fixture", Capture: newRunnerCaptureFixture(io.Discard, m.RunID)}
		scores, err := runCondition(t.Context(), m, corpus, questions, mapping, canonical, client, reader, nil)
		require.NoError(t, err)
		return scores
	}
	policies := []string{"single", "multi_turn"}
	m := splitFixture(t, "single")
	m.TrialIdentity, m.Version = TrialIdentity{}, 1
	m.RunID = m.DatasetRunID()
	shared := run(m)
	require.Len(t, shared, 4)
	require.EqualValues(t, 2, initialCalls.Load())
	require.EqualValues(t, 2, followups.Load())
	key := func(score CaseScore) [2]string { return [2]string{score.QuestionID, score.Policy} }
	stable := func(score CaseScore) CaseScore {
		score.InitialMS, score.ElapsedMS, score.FullMS = 0, 0, 0
		score.FirstReaderVersion, score.FirstReaderDigest, score.TrialObservation = "", "", nil
		return score
	}
	byQuestionPolicy := map[[2]string]CaseScore{}
	for _, score := range shared {
		require.True(t, score.Completed)
		require.Equal(t, readerVersion, score.ReaderVersion)
		require.NotEmpty(t, score.ReaderDigest)
		require.Equal(t, .5, score.Recall10)
		require.Equal(t, .5, score.InitialTextCoverage)
		require.Equal(t, score.Citations, score.ValidCitations)
		if score.QuestionID == q.ID {
			require.Equal(t, .5, score.Recall1)
			require.Equal(t, 1.0, score.EM)
			require.Equal(t, 1.0, score.F1)
		} else {
			require.Zero(t, score.Recall1)
			require.Zero(t, score.EM)
			require.InDelta(t, 2.0/3, score.F1, 1e-9)
		}
		citations := 1
		if score.Policy == "multi_turn" {
			citations = 2
		}
		require.Equal(t, citations, score.Citations)
		require.Equal(t, citations, score.MemoryCalls)
		require.Equal(t, float64(citations)/2, score.CitedGoldCoverage)
		require.Equal(t, float64(citations)/2, score.FinalTextCoverage)
		byQuestionPolicy[key(score)] = stable(score)
	}
	require.Len(t, byQuestionPolicy, 4)
	require.NotEqual(t, byQuestionPolicy[[2]string{q.ID, "single"}].InitialDigest, byQuestionPolicy[[2]string{second.ID, "single"}].InitialDigest)
	require.NotEqual(t, byQuestionPolicy[[2]string{q.ID, "single"}].ReaderDigest, byQuestionPolicy[[2]string{q.ID, "multi_turn"}].ReaderDigest)
	for _, policy := range policies {
		scores := run(splitFixture(t, policy))
		require.Len(t, scores, len(questions))
		for _, score := range scores {
			require.Equal(t, policy, score.Policy)
			require.Equal(t, firstReaderVersion, score.FirstReaderVersion)
			require.NotEmpty(t, score.FirstReaderDigest)
			require.Equal(t, byQuestionPolicy[key(score)], stable(score))
			delete(byQuestionPolicy, key(score))
		}
	}
	require.Empty(t, byQuestionPolicy)
	require.EqualValues(t, 6, initialCalls.Load())
	require.EqualValues(t, 4, followups.Load())
}

func TestSplitEvaluationNeutralProjection(t *testing.T) {
	q, o, _, _, _ := scoringFixture()
	call := o.Initial
	call.Arguments = map[string]any{"query": q.Query, "limit": 10}
	call.Result["related_topics"] = []any{"topic-a"}
	call.Result["conflicts"] = []any{"conflict-a"}
	project := func(c MemoryCall) string {
		b, err := readerMessage(q.Query, "", []MemoryCall{c})
		require.NoError(t, err)
		require.NotContains(t, string(b), `"policy"`)
		require.Contains(t, string(b), `"remaining_memory_calls":7`)
		return bytesHash(b)
	}
	base := project(call)
	call.ElapsedMS = 12
	call.CorrelationID = "volatile"
	call.Result["recall_id"] = "volatile"
	require.Equal(t, base, project(call))
	call.Result["related_topics"] = []any{"topic-b"}
	require.NotEqual(t, base, project(call))
	call.Result["related_topics"] = []any{"topic-a"}
	call.Result["conflicts"] = []any{"conflict-b"}
	require.NotEqual(t, base, project(call))
	call.Result["conflicts"] = []any{"conflict-a"}
	call.Error = "unavailable"
	require.NotEqual(t, base, project(call))
}

func TestSplitEvaluationMembershipAndCheckpoint(t *testing.T) {
	m := splitFixture(t, "single")
	q, _, items, mapping, canonical := scoringFixture()
	q.ID = "hotpotqa:0"
	q.GoldSources = append(q.GoldSources, "source-a")
	seed := RetrievalSeed{Mapping: mapping, Canonical: canonical, Corpus: items}
	hits := []ReplayHit{{ID: testEvidenceA1, Context: "Alpha. "}, {ID: testEvidenceA2, Context: "Beta."}}
	score, err := seed.ScoreReplay(q, hits)
	require.NoError(t, err)
	require.Equal(t, 0.5, score.Recall10)
	union := []string{testEvidenceA1, testEvidenceA2, testEvidenceB}
	ms, err := seed.MeasureSources(q, score, union, hits)
	require.NoError(t, err)
	require.Equal(t, []uint32{3}, ms.CandidateUnion)
	require.Equal(t, []uint32{1}, ms.Returned)
	require.Equal(t, 2, ms.GoldCount)
	_, err = seed.MeasureSources(q, score, union[1:], hits)
	require.Error(t, err)
	wrong := score
	wrong.Recall10 = 1
	_, err = seed.MeasureSources(q, wrong, union, hits)
	require.Error(t, err)
	delete(mapping.Partitions, "source-b")
	_, err = seed.MeasureSources(q, score, union, hits)
	require.Error(t, err)
	bad := *ms
	bad.Returned = []uint32{3}
	require.Error(t, bad.validate(score, &q))
	bad.Returned = []uint32{4}
	require.Error(t, bad.validate(score, &q))
	bad.Returned = []uint32{2}
	bad.CandidateUnion = []uint32{1}
	require.Error(t, bad.validate(score, &q))
	reversed := q
	reversed.GoldSources = []string{"source-b", "source-a"}
	require.NoError(t, ms.validate(score, &reversed))
	wrongSet := q
	wrongSet.GoldSources = []string{"source-a", "other"}
	require.Error(t, ms.validate(score, &wrongSet))

	require.NoError(t, os.Mkdir(m.OutputDir, 0700))
	report := NewReport(m, len(items), 1)
	report.ImportedRows = len(items)
	report.Identity.CanonicalHash = strings.Repeat("d", 64)
	report.Identity.MappingHash = strings.Repeat("e", 64)
	cp, err := newScoreCheckpoint(m.OutputDir, report)
	require.NoError(t, err)
	score.FirstReaderVersion, score.FirstReaderDigest = firstReaderVersion, strings.Repeat("e", 64)
	score.ReaderVersion, score.ReaderDigest = readerVersion, strings.Repeat("a", 64)
	score.Completed, score.Policy, score.MemoryCalls = true, "single", 1
	require.NoError(t, cp.save(0, score))
	base := filepath.Join(cp.directory, scoreFilename(0, "single"))
	original, err := os.ReadFile(base)
	require.NoError(t, err)
	score.Timing = &TrialTiming{Version: 1, Calls: []CallTiming{{Tool: "recall_memory", Successful: true, Statements: 1}}}
	score.Membership = ms
	score.WeightReplay = &WeightReplay{Version: 1, QueryGroup: 1, Arms: map[string]WeightScore{}}
	for _, name := range []string{"reduced", "full", "zero", "removed"} {
		score.WeightReplay.Arms[name] = WeightScore{Recall: [3]float64{score.Recall1, score.Recall5, score.Recall10}, Text: score.InitialTextCoverage, Returned: ms.Returned}
	}
	var premature checkpointScore
	require.NoError(t, json.Unmarshal(original, &premature))
	premature.Score.WeightReplay = score.WeightReplay
	require.NoError(t, cp.save(0, premature.Score))
	_, _, err = RecoverScores(m, len(items), []Question{q})
	require.ErrorContains(t, err, "score checkpoint is corrupt")
	require.NoError(t, os.WriteFile(base, original, 0600))
	report.Scores = []CaseScore{score}
	report.CaptureComplete, report.ModelVerified = true, true
	require.NoError(t, FinalizeReport(&report))
	require.True(t, report.Complete)
	require.Len(t, report.Matrix, 1)
	require.Equal(t, 1, report.ExpectedAnswers)
	require.NoError(t, cp.saveTrial(report.Scores, []Question{q}))
	after, err := os.ReadFile(base)
	require.NoError(t, err)
	require.Equal(t, original, after)
	body, err := os.ReadFile(filepath.Join(cp.directory, trialCheckpointFile))
	require.NoError(t, err)
	require.NotContains(t, string(body), testEvidenceA1)
	require.NotContains(t, string(body), "source-a")
	var measurements trialCheckpoint
	require.NoError(t, json.Unmarshal(body, &measurements))
	require.Error(t, measurements.join(strings.Repeat("f", 64), []CaseScore{score}, []Question{q}, "split", "ordinary"))
	_, _, err = RecoverScores(m, len(items), []Question{wrongSet})
	require.Error(t, err)
	stale := m
	stale.ReaderPolicy = "multi_turn"
	stale.RunID = stale.DatasetRunID()
	_, _, err = RecoverScores(stale, len(items), []Question{q})
	require.Error(t, err)
	recovered, saved, err := RecoverScores(m, len(items), []Question{reversed})
	require.NoError(t, err)
	require.True(t, saved)
	require.False(t, recovered.Complete)
	require.Equal(t, 1, recovered.CompletedAnswers)
	require.Equal(t, ms, recovered.Scores[0].Membership)
	require.Equal(t, score.Timing, recovered.Scores[0].Timing)
	require.Equal(t, score.WeightReplay, recovered.Scores[0].WeightReplay)
}

func TestSplitEvaluationOrdinalContractWithRealDatasetAdapters(t *testing.T) {
	for _, adapter := range []string{"hotpotqa", "2wikimultihopqa"} {
		t.Run(adapter, func(t *testing.T) {
			var row map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(`{"question":"Which two passages support the answer?","answer":"Example","supporting_facts":[["A",0],["B",0],["A",1]],"context":[["A",["Alpha."]],["B",["Beta."]]]}`), &row))
			lookup := map[string][]string{"A\nAlpha.": {"source-z"}, "B\nBeta.": {"source-a"}}
			expected := bytesHash([]byte(`["source-a","source-z"]`))
			for range 16 {
				q, err := adaptQuestion(adapter, row, 0, lookup)
				require.NoError(t, err)
				require.ElementsMatch(t, []string{"source-a", "source-z"}, q.GoldSources)
				ordinals, digest, err := ordinalKey(q)
				require.NoError(t, err)
				require.Equal(t, map[string]int{"source-a": 0, "source-z": 1}, ordinals)
				require.Equal(t, expected, digest)
			}
		})
	}
}
