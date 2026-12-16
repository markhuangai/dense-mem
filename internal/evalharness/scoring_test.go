package evalharness

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"

	"github.com/stretchr/testify/require"
)

const (
	testEvidenceA1    = "11111111-1111-4111-8111-111111111111"
	testEvidenceA2    = "22222222-2222-4222-8222-222222222222"
	testEvidenceB     = "33333333-3333-4333-8333-333333333333"
	testEvidenceOther = "44444444-4444-4444-8444-444444444444"
)

func scoringFixture() (Question, Observation, map[string]CorpusItem, KnowledgeMapping, map[string]CanonicalEvidence) {
	q := Question{ID: "question", Query: "Which storage?", Answers: []string{"The PostgreSQL database", "Postgres"}, GoldSources: []string{"source-a", "source-b"}}
	corpus := map[string]CorpusItem{"source-a": {SourceDocID: "source-a", Content: "Alpha. Beta."}, "source-b": {SourceDocID: "source-b", Content: "Gamma."}, "unjudged": {SourceDocID: "unjudged", Content: "Unjudged."}}
	mapping := newKnowledgeMapping()
	mapping.Partitions = map[string][]ImportedPartition{"source-a": {{EvidenceID: testEvidenceA1, SpanStart: 0, SpanEnd: 7}, {EvidenceID: testEvidenceA2, SpanStart: 7, SpanEnd: 12}}, "source-b": {{EvidenceID: testEvidenceB, SpanStart: 0, SpanEnd: 6}}, "unjudged": {{EvidenceID: testEvidenceOther, SpanStart: 0, SpanEnd: 9}}}
	for source, parts := range mapping.Partitions {
		for i := range parts {
			parts[i].PartitionIndex = i
			parts[i].SourceItemID = uuid.NewSHA1(uuid.NameSpaceOID, []byte(source)).String()
			parts[i].OccurrenceID = uuid.NewSHA1(uuid.NameSpaceOID, []byte(source+parts[i].EvidenceID)).String()
			parts[i].ContentHash = knowledge.EvidenceContentHash(string([]rune(corpus[source].Content)[parts[i].SpanStart:parts[i].SpanEnd]))
		}
		mapping.Partitions[source] = parts
	}
	canonical := map[string]CanonicalEvidence{testEvidenceA1: {SourceID: "source-a", Content: "Alpha. "}, testEvidenceA2: {SourceID: "source-a", Content: "Beta."}, testEvidenceB: {SourceID: "source-b", Content: "Gamma."}, testEvidenceOther: {SourceID: "unjudged", Content: "Unjudged."}}
	initial := MemoryCall{Tool: "recall_memory", Result: map[string]any{"results": []any{map[string]any{"evidence_id": testEvidenceA1, "context": "Alpha. ", "equivalent_evidence_ids": []any{testEvidenceB}}, map[string]any{"evidence_id": testEvidenceA2, "context": "Beta."}, map[string]any{"evidence_id": testEvidenceB, "context": "truncated"}}}}
	hosts := []HostResult{}
	for _, policy := range []string{"single", "multi_turn"} {
		hosts = append(hosts, HostResult{Policy: policy, Answer: "Postgres", Citations: []Citation{{EvidenceID: testEvidenceA1, Quote: "Alpha."}, {EvidenceID: testEvidenceB, Quote: "Gamma."}}, Calls: []MemoryCall{initial}})
	}
	return q, Observation{QuestionID: q.ID, Condition: "off", Initial: initial, Hosts: hosts}, corpus, mapping, canonical
}

func TestConditionReportRejectsInvalidScoringAxes(t *testing.T) {
	for _, test := range []struct {
		name, want string
		questions  int
		scores     []CaseScore
	}{
		{"zero denominator", "invalid expected denominator", 0, nil},
		{"retired condition", "invalid scored condition or policy", 1, []CaseScore{{Condition: "on", Policy: "single"}}},
		{"duplicate observation", "duplicate scored observation", 1, []CaseScore{{Condition: "off", Policy: "single", QuestionID: "a"}, {Condition: "off", Policy: "single", QuestionID: "a"}}},
		{"too many observations", "exceeds public denominator", 1, []CaseScore{{Condition: "off", Policy: "single", QuestionID: "a"}, {Condition: "off", Policy: "single", QuestionID: "b"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			report := NewReport(Manifest{Condition: "off"}, 1, test.questions)
			report.Scores = test.scores
			require.ErrorContains(t, FinalizeReport(&report), test.want)
			require.False(t, report.Complete)
		})
	}
}

func TestScoringSeparatesRankedSourcesDeliveredTextAnswersAndCitations(t *testing.T) {
	q, observation, corpus, mapping, canonical := scoringFixture()
	scores, err := ScoreObservation(q, observation, corpus, mapping, canonical)
	require.NoError(t, err)
	require.Len(t, scores, 2)
	for _, score := range scores {
		require.Equal(t, 0.5, score.Recall1)
		require.Equal(t, 1.0, score.Recall5)
		require.Equal(t, 0.5, score.InitialTextCoverage)
		require.Equal(t, 1.0, score.EM)
		require.Equal(t, 1, score.ValidCitations)
		require.Equal(t, 2, score.Citations)
	}
	observation.Initial.Result["results"] = []any{map[string]any{"evidence_id": testEvidenceOther, "context": "Unjudged.", "equivalent_evidence_ids": []any{testEvidenceA1, testEvidenceA2, testEvidenceB}}}
	for i := range observation.Hosts {
		observation.Hosts[i].Calls[0] = observation.Initial
	}
	scores, err = ScoreObservation(q, observation, corpus, mapping, canonical)
	require.NoError(t, err)
	require.Zero(t, scores[0].Recall10)
	require.Zero(t, scores[0].FinalTextCoverage)
}

func TestScoringRejectsAlteredConversationAndQuestionEvidence(t *testing.T) {
	for name, change := range map[string]func(*Question, *Observation){
		"condition":        func(_ *Question, o *Observation) { o.Condition = "unknown" },
		"question":         func(q *Question, _ *Observation) { q.ID = "different" },
		"unmapped gold":    func(q *Question, _ *Observation) { q.GoldSources = []string{"unknown"} },
		"missing gold":     func(q *Question, _ *Observation) { q.GoldSources = nil },
		"duplicate policy": func(_ *Question, o *Observation) { o.Hosts[1].Policy = o.Hosts[0].Policy },
		"missing calls":    func(_ *Question, o *Observation) { o.Hosts[0].Calls = nil },
		"call bound":       func(_ *Question, o *Observation) { o.Hosts[1].Calls = make([]MemoryCall, 9) },
		"changed initial": func(_ *Question, o *Observation) {
			o.Hosts[0].Calls = []MemoryCall{{Tool: "recall_memory", Result: map[string]any{"results": []any{}}}}
		},
		"missing policy": func(_ *Question, o *Observation) { o.Hosts = o.Hosts[:1] },
		"unknown usage": func(_ *Question, o *Observation) {
			o.Hosts[0].Attempts = []ProviderAttempt{{UsageState: "guessed"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			q, observation, corpus, mapping, canonical := scoringFixture()
			change(&q, &observation)
			scores, err := ScoreObservation(q, observation, corpus, mapping, canonical)
			require.Error(t, err)
			require.Nil(t, scores)
		})
	}
}

func TestAnswerNormalizationAndFailureDenominators(t *testing.T) {
	em, f1 := AnswerScore("The, quick fox!", []string{"quick fox", "wrong"})
	require.Equal(t, 1.0, em)
	require.Equal(t, 1.0, f1)
	em, f1 = AnswerScore("red red blue", []string{"red blue blue"})
	require.Zero(t, em)
	require.InDelta(t, 2.0/3, f1, 1e-10)
	q, observation, corpus, mapping, canonical := scoringFixture()
	observation.Hosts[0].Error = "provider failed"
	scores, err := ScoreObservation(q, observation, corpus, mapping, canonical)
	require.NoError(t, err)
	require.Zero(t, scores[0].EM)
	report := NewReport(Manifest{Condition: "off"}, 3, 1000)
	report.Scores = scores
	report.CaptureComplete = true
	report.ImportedRows = 3
	require.NoError(t, FinalizeReport(&report))
	require.Equal(t, 2000, report.ExpectedAnswers)
	require.Equal(t, 1, report.CompletedAnswers)
	require.False(t, report.Complete)
	require.Equal(t, 999, report.Matrix[0].Missing)
	require.Equal(t, 1, report.Matrix[0].Failed)
	report.Scores = append(report.Scores, scores[0])
	require.ErrorContains(t, FinalizeReport(&report), "duplicate")
}

func TestFinalizeReportIsIndependentOfConcurrentScoreOrder(t *testing.T) {
	var expected []byte
	for _, order := range []string{"012", "021", "102", "120", "201", "210"} {
		report := NewReport(Manifest{Condition: "off"}, 3, 3)
		report.ImportedRows, report.CaptureComplete, report.ModelVerified = 3, true, true
		for _, policy := range []string{"single", "multi_turn"} {
			for _, index := range order {
				report.Scores = append(report.Scores, CaseScore{
					QuestionID: string(index), Condition: "off", Policy: policy,
					Completed: true, F1: []float64{1, 0.1, 0.1}[index-'0'],
				})
			}
		}
		require.NoError(t, FinalizeReport(&report))
		require.True(t, report.Complete)
		encoded, err := json.Marshal(report)
		require.NoError(t, err)
		if expected == nil {
			expected = encoded
		} else if !bytes.Equal(expected, encoded) {
			t.Fatalf("report differs for score order %s; F1 mean is %.17g", order, report.Matrix[0].Mean.F1)
		}
	}
}

func TestAxisPerformanceUsesCapturedHostTimeAndObservedLatency(t *testing.T) {
	report := NewReport(Manifest{Condition: "off"}, 3, 2)
	report.ElapsedMS = 100000
	report.Scores = []CaseScore{
		{QuestionID: "one", Condition: "off", Policy: "single", Completed: true, ElapsedMS: 100},
		{QuestionID: "two", Condition: "off", Policy: "single", Completed: false, ElapsedMS: 300},
		{QuestionID: "one", Condition: "off", Policy: "multi_turn", Completed: true, ElapsedMS: 1000},
		{QuestionID: "two", Condition: "off", Policy: "multi_turn", Completed: true, ElapsedMS: 1000},
	}
	for _, campaignTime := range []float64{100000, 1000000} {
		report.ElapsedMS = campaignTime
		require.NoError(t, FinalizeReport(&report))
		for i, expected := range []struct{ elapsed, mean, throughput float64 }{
			{400, 200, 2.5}, {2000, 1000, 1},
		} {
			axis := report.Matrix[i]
			require.Equal(t, expected.elapsed, axis.HostElapsedMS)
			require.Equal(t, expected.mean, axis.Mean.ElapsedMS)
			require.NotNil(t, axis.ThroughputPerSecond)
			require.Equal(t, expected.throughput, *axis.ThroughputPerSecond)
		}
		require.Equal(t, 1, report.Matrix[0].Failed)
	}
	untimed := NewReport(Manifest{Condition: "off"}, 3, 2)
	untimed.Scores = []CaseScore{{QuestionID: "one", Condition: "off", Policy: "single", Completed: true}}
	require.NoError(t, FinalizeReport(&untimed))
	for _, axis := range untimed.Matrix {
		require.Nil(t, axis.ThroughputPerSecond)
	}
}

func TestAnswerNormalizationRules(t *testing.T) {
	for _, tc := range []struct {
		answer  string
		aliases []string
		em, f1  float64
	}{
		{"", []string{"!!!", ""}, 0, 0}, {" \t", []string{"a"}, 0, 0}, {"!!!", []string{""}, 0, 0}, {"???", []string{"!!!"}, 0, 0},
		{" The ", []string{"THE"}, 1, 1}, {"the", []string{"an"}, 0, 0}, {" !!! ", []string{"", "!!!"}, 1, 1},
		{"A red, red dog", []string{"!!!", "red dog"}, 0, 0.8}, {"dog", []string{"cat", "", "The dog."}, 1, 1},
	} {
		em, f1 := AnswerScore(tc.answer, tc.aliases)
		require.Equal(t, tc.em, em)
		require.Equal(t, tc.f1, f1)
	}
	for _, phase := range []string{"answers", "previous_prompt"} {
		require.Equal(t, "public-rag-em-f1-canonical-sources-v2", NewReport(Manifest{Phase: phase}, 1, 1).Identity.ScoringPolicy)
	}
	require.Equal(t, "initial-recall-canonical-sources-v1", NewReport(Manifest{Phase: "retrieval"}, 1, 1).Identity.ScoringPolicy)
}

func TestAnswerNormalizationCaptureAndRecovery(t *testing.T) {
	q, o, items, mapping, canonical := scoringFixture()
	q.Answers = []string{"hidden-reference", "!!!"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"structuredContent": o.Initial.Result}}))
	}))
	defer server.Close()
	var logs bytes.Buffer
	client := &HTTPClient{BaseURL: server.URL, Client: server.Client(), APIKey: "synthetic", Capture: newRunnerCaptureFixture(&logs, "edge")}
	transport := scriptedAnswer(func(_ context.Context, r modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		for _, m := range r.Messages {
			require.NotContains(t, m.Content, "hidden-reference")
		}
		answer := "!!!"
		if strings.Contains(r.Messages[1].Content, `"policy":"multi_turn"`) {
			answer = ""
		}
		body, err := json.Marshal(hostAction{Action: "answer", Answer: answer, Citations: []Citation{}})
		return modelprovider.StructuredResult{Content: string(body)}, err
	})
	m := Manifest{Model: "synthetic", ContextWindowTokens: 500000, Condition: "off", OutputDir: t.TempDir() + "/public"}
	require.NoError(t, os.Mkdir(m.OutputDir, 0700))
	report := NewReport(m, len(items), 1)
	report.ImportedRows = len(items)
	report.Identity.CanonicalHash = strings.Repeat("a", 64)
	cp, err := newScoreCheckpoint(m.OutputDir, report)
	require.NoError(t, err)
	var corpus []CorpusItem
	for _, item := range items {
		corpus = append(corpus, item)
	}
	scores, err := runCondition(t.Context(), m, corpus, []Question{q}, mapping, canonical, client, transport, cp)
	require.NoError(t, err)
	require.Len(t, scores, 2)
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var record struct{ Kind, Level string }
		require.NoError(t, json.Unmarshal(line, &record))
		if record.Kind == "answer_normalization_edge" || record.Kind == "observation" {
			require.Equal(t, "DEBUG", record.Level)
		}
	}
	var observed Observation
	edges := map[string]map[string]any{}
	for _, event := range capturedEvents(t, logs.Bytes()) {
		switch event.Kind {
		case "observation":
			require.NoError(t, json.Unmarshal(event.Payload, &observed))
		case "answer_normalization_edge":
			var edge map[string]any
			require.NoError(t, json.Unmarshal(event.Payload, &edge))
			edges[edge["policy"].(string)] = edge
		}
	}
	require.Equal(t, q.ID, observed.QuestionID)
	require.Len(t, observed.Hosts, 2)
	require.Len(t, edges, 2)
	for _, host := range observed.Hosts {
		edge := edges[host.Policy]
		require.Equal(t, observed.QuestionID, edge["question_id"])
		require.Equal(t, observed.Condition, edge["condition"])
		require.Equal(t, 0.0, edge["ordinal"])
		require.Equal(t, answerScoringPolicy, edge["scoring_policy"])
		decision := edge["decision"].(map[string]any)
		blank := host.Policy == "multi_turn"
		require.Equal(t, blank, host.Answer == "")
		require.Equal(t, blank, decision["blank"])
		require.Equal(t, !blank, decision["stripped"])
		require.Equal(t, !blank, decision["literal_fallback"])
		require.Contains(t, decision, "winning_alias_ordinal")
		if blank {
			require.Nil(t, decision["winning_alias_ordinal"])
			require.Equal(t, 0.0, edge["em"])
			require.Equal(t, 0.0, edge["f1"])
		} else {
			require.Equal(t, "!!!", host.Answer)
			require.Equal(t, 1.0, decision["winning_alias_ordinal"])
			require.Equal(t, 1.0, edge["em"])
			require.Equal(t, 1.0, edge["f1"])
		}
	}
	restored, recovered, err := RecoverScores(m, len(items), []Question{q})
	require.NoError(t, err)
	require.True(t, recovered)
	require.Equal(t, answerScoringPolicy, restored.Identity.ScoringPolicy)
	for _, axis := range restored.Matrix {
		want := map[string]float64{"single": 1, "multi_turn": 0}[axis.Policy]
		require.Equal(t, want, axis.Mean.EM)
		require.Equal(t, want, axis.Mean.F1)
	}
	report.Identity.ScoringPolicy = "public-rag-em-f1-canonical-sources-v1"
	require.NoError(t, writeScoreFile(filepath.Join(m.OutputDir, "scores.json"), report))
	_, _, err = RecoverScores(m, len(items), []Question{q})
	require.ErrorContains(t, err, "different identity")
	var sink edgeFailureWriter
	client.Capture = newRunnerCaptureFixture(&sink, "edge")
	m.OutputDir = filepath.Join(t.TempDir(), "public")
	report.Identity.ScoringPolicy = answerScoringPolicy
	cp, err = newScoreCheckpoint(m.OutputDir, report)
	require.NoError(t, err)
	scores, err = runCondition(t.Context(), m, corpus, []Question{q}, mapping, canonical, client, transport, cp)
	require.ErrorContains(t, err, "console write failed")
	require.Len(t, scores, 1)
	require.Equal(t, 1.0, scores[0].EM)
	require.FileExists(t, filepath.Join(cp.directory, scoreFilename(0, "single")))
	require.Equal(t, "answer_normalization_edge", client.Capture.FirstFailure().Kind)
}

type edgeFailureWriter struct{ bytes.Buffer }

func (w *edgeFailureWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("answer_normalization_edge")) {
		return 0, io.ErrClosedPipe
	}
	return w.Buffer.Write(p)
}

func TestReaderInputRoster(t *testing.T) {
	q, o, corpus, mapping, canonical := scoringFixture()
	for i := range o.Hosts {
		o.Hosts[i].ReaderVersion = readerVersion
		o.Hosts[i].ReaderDigest = bytesHash([]byte(o.Hosts[i].Policy))
	}
	scores, err := ScoreObservation(q, o, corpus, mapping, canonical)
	require.NoError(t, err)
	left := NewReport(Manifest{Dataset: "hotpotqa", Phase: "answer"}, len(corpus), 1)
	left.Identity.PromptHash = bytesHash([]byte(answerInstruction(Manifest{})))
	left.Scores = scores
	right := left
	right.Scores = []CaseScore{scores[1], scores[0]}
	check := func(control bool) string {
		var logs bytes.Buffer
		issues, err := CompareReaderInputs([]Question{q}, left, right, control, captureFixture(&logs))
		require.NoError(t, err)
		require.Equal(t, "reader_input_comparison", capturedEvents(t, logs.Bytes())[0].Kind)
		return strings.Join(issues, "\n")
	}
	require.Empty(t, check(false))
	right.Identity.PromptHash = bytesHash([]byte(hostInstruction))
	require.NotEmpty(t, check(false))
	require.Empty(t, check(true))
	right.Scores[0].ReaderDigest = ""
	right.Scores[0].InitialDigest = bytesHash([]byte("changed"))
	right.Scores[1] = right.Scores[0]
	right.Scores = append(right.Scores, CaseScore{QuestionID: "unexpected"})
	result := check(true)
	for _, kind := range []string{"missing", "extra", "duplicate", "unverifiable", "reader mismatch", "retrieval mismatch"} {
		require.Contains(t, result, kind)
	}
}

func TestEndCampaignReport(t *testing.T) {
	q, o, corpus, mapping, canonical := scoringFixture()
	for i := range o.Hosts {
		o.Hosts[i].ReaderVersion = readerVersion
		o.Hosts[i].ReaderDigest = bytesHash([]byte(o.Hosts[i].Policy))
	}
	rows, err := ScoreObservation(q, o, corpus, mapping, canonical)
	require.NoError(t, err)
	for stage, expected := range map[string]string{
		"answers":         "6da96d5a3090757fb4763f081830579e1eff0a04ab58f4405522529d7dfddbe2",
		"previous_prompt": "4c39746206934cc87577648fb8ab3323293ff127d949a09ef1f2b407583c7cee",
		"fixtures":        "6da96d5a3090757fb4763f081830579e1eff0a04ab58f4405522529d7dfddbe2",
	} {
		t.Run(stage, func(t *testing.T) {
			phase := stage
			if stage == "fixtures" {
				phase = "answers"
			}
			m := Manifest{CampaignStage: stage, Phase: phase, Condition: "off", PR: "7", AnswerWorkers: 6, CampaignPins: strings.Repeat("a", 64), ModelDeadline: time.Unix(1800000000, 0)}
			fresh := func() Report {
				r := NewReport(m, len(corpus), 1)
				r.Scores = append([]CaseScore{}, rows...)
				r.ImportedRows, r.ModelVerified, r.CaptureComplete = len(corpus), true, true
				return r
			}
			r := fresh()
			require.Equal(t, expected, r.Identity.PromptHash)
			require.NoError(t, FinalizeReport(&r))
			require.True(t, r.Complete)
			for _, change := range []func(*Report){
				func(r *Report) { r.Identity.PR = "" }, func(r *Report) { r.Identity.PromptHash = strings.Repeat("b", 64) },
				func(r *Report) { r.Identity.ScoringPolicy = "v1" }, func(r *Report) { r.Identity.HistoryPolicy = "previous" },
				func(r *Report) { r.Identity.TextFollowupPolicy = "" }, func(r *Report) { r.Identity.Phase = "other" },
				func(r *Report) { r.Scores[0].ReaderDigest = "" }, func(r *Report) { r.Scores[0].InitialDigest = "" }} {
				invalid := fresh()
				change(&invalid)
				require.Error(t, FinalizeReport(&invalid))
				require.False(t, invalid.Complete)
			}
			for _, change := range []func(*Report){
				func(r *Report) { r.Scores[1].Degraded = true }, func(r *Report) { r.CaptureFailure = &CaptureFailure{Reason: "interrupted"} },
				func(r *Report) { r.ModelVerified = false }, func(r *Report) { r.Scores = r.Scores[:1] }} {
				partial := fresh()
				change(&partial)
				require.NoError(t, FinalizeReport(&partial))
				require.False(t, partial.Complete)
			}
		})
	}
}

func TestEndCampaignProtectedCapture(t *testing.T) {
	var output bytes.Buffer
	capture := newRunnerCaptureFixture(&output, "42-hotpotqa-off")
	payload := largeAnswerRequest()
	require.NoError(t, capture.EmitContext(t.Context(), "reader_input_identity", map[string]string{
		"campaign_stage": "answers", "input": payload, "authorization": runnerCaptureCanary,
	}))
	require.Contains(t, output.String(), `"level":"DEBUG"`)
	require.Contains(t, output.String(), `"payload_chunk"`)
	require.NotContains(t, output.String(), runnerCaptureCanary)
	events := capturedEvents(t, output.Bytes())
	require.Len(t, events, 1)
	var got map[string]string
	require.NoError(t, json.Unmarshal(events[0].Payload, &got))
	require.Equal(t, payload, got["input"])
	require.Equal(t, "answers", got["campaign_stage"])
	require.Equal(t, 16<<20, captureLimit)
}
