package evalharness

import (
	"bytes"
	"encoding/json"
	"errors"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAnswerInstructionControl(t *testing.T) {
	old := Manifest{Phase: "previous_prompt"}
	require.Equal(t, hostInstruction, answerInstruction(old))
	require.Contains(t, answerInstruction(Manifest{}), hostInstruction)
	require.Contains(t, answerInstruction(Manifest{}), "shortest complete answer")
	require.NotEqual(t, NewReport(old, 1, 1).Identity.PromptHash, NewReport(Manifest{}, 1, 1).Identity.PromptHash)
}
func TestRetrievalPhaseDenominators(t *testing.T) {
	q, obs, c, m, k := scoringFixture()
	obs.Hosts = nil
	s, _, err := scoreInitial(q, obs, c, m, k)
	require.NoError(t, err)
	require.True(t, s.AllSupport5)
	require.Equal(t, 0.5, s.InitialTextCoverage)
	s.Completed = true
	s.Policy = "retrieval"
	s.InitialMS = 45
	for _, mode := range []string{"normal", "missing", "duplicate", "degraded", "failed", "mixed"} {
		r := NewReport(Manifest{Phase: "retrieval", Pass: "l-fixed-1", Condition: "off"}, 3, 2)
		r.ImportedRows = 3
		r.ModelVerified = true
		r.CaptureComplete = true
		r.Scores = []CaseScore{s}
		next := s
		next.QuestionID = "second"
		next.InitialMS = 100
		switch mode {
		case "duplicate":
			next = s
		case "degraded":
			next.Degraded = true
		case "failed":
			next.Completed = false
		case "mixed":
			next.Policy = "single"
		}
		if mode != "missing" {
			r.Scores = append(r.Scores, next)
		}
		err = FinalizeReport(&r)
		if mode == "duplicate" || mode == "mixed" {
			require.Error(t, err)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, mode == "normal", r.Complete)
		require.Zero(t, r.ExpectedAnswers)
		require.Empty(t, r.Scores)
		if mode == "normal" {
			require.Equal(t, 100.0, *r.SearchSummary.P95)
			require.Equal(t, 1.0, r.SearchSummary.All10)
		} else {
			require.Equal(t, 0.5, r.SearchSummary.R5)
			require.Equal(t, 45.0, *r.SearchSummary.P95)
			require.Equal(t, 1, r.SearchSummary.Missing+r.SearchSummary.Failed)
		}
	}
}

func TestRetrievalPhaseNoHostsAndRecovery(t *testing.T) {
	q, obs, bySource, mapping, canonical := scoringFixture()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Mcp-Name") != "recall_memory" {
			http.Error(w, "unexpected tool", 400)
			return
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"structuredContent": obs.Initial.Result}}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	var logs bytes.Buffer
	client := &HTTPClient{BaseURL: server.URL, APIKey: "synthetic", Client: server.Client(), Capture: captureFixture(&logs)}
	var corpus []CorpusItem
	for _, item := range bySource {
		corpus = append(corpus, item)
	}
	m := Manifest{Phase: "retrieval", Condition: "off", Pass: "l-live-1", OutputDir: filepath.Join(t.TempDir(), "public")}
	require.NoError(t, os.Mkdir(m.OutputDir, 0700))
	report := NewReport(m, len(corpus), 2)
	report.ImportedRows = len(corpus)
	report.Identity.CanonicalHash = strings.Repeat("a", 64)
	checkpoint, err := newScoreCheckpoint(m.OutputDir, report)
	require.NoError(t, err)
	scores, err := runCondition(t.Context(), m, corpus, []Question{q}, mapping, canonical, client, nil, checkpoint)
	require.NoError(t, err)
	require.Len(t, scores, 1)
	require.True(t, scores[0].Completed)
	require.Zero(t, scores[0].ProviderCalls)
	other := m
	other.Pass = "b-live-1"
	questions := []Question{q, {ID: "missing"}}
	_, _, err = RecoverScores(other, len(corpus), questions)
	require.Error(t, err)
	recovered, saved, err := RecoverScores(m, len(corpus), questions)
	require.NoError(t, err)
	require.True(t, saved)
	require.False(t, recovered.Complete)
	require.Equal(t, 1, recovered.SearchSummary.Missing)
	require.Equal(t, 1, recovered.SearchSummary.Completed)
}

func TestRetrievalPhaseNoCompletedTiming(t *testing.T) {
	m := Manifest{Phase: "retrieval", Condition: "off", Pass: "b-live-1", OutputDir: filepath.Join(t.TempDir(), "public")}
	require.NoError(t, os.Mkdir(m.OutputDir, 0700))
	r := NewReport(m, 1, 1)
	r.ImportedRows = 1
	r.Identity.CanonicalHash = strings.Repeat("b", 64)
	_, err := newScoreCheckpoint(m.OutputDir, r)
	require.NoError(t, err)
	recovered, saved, err := RecoverScores(m, 1, []Question{{ID: "missing"}})
	require.NoError(t, err)
	require.True(t, saved)
	require.Nil(t, recovered.SearchSummary.P50)
	require.Nil(t, recovered.SearchSummary.P95)
	require.Nil(t, recovered.SearchSummary.P99)
}

func TestRetrievalPhaseReplayFailurePreservesScores(t *testing.T) {
	q, _, bySource, mapping, canonical := scoringFixture()
	next := q
	next.ID = "second"
	questions := []Question{q, next}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusBadRequest)
	}))
	defer server.Close()
	var logs bytes.Buffer
	capture := captureFixture(&logs)
	capture.Replay = &replayCaptureFixture{initialErr: errors.New("invalid_initial_recall")}
	capture.BeginCapture(func() {})
	client := &HTTPClient{BaseURL: server.URL, APIKey: "synthetic", Client: server.Client(), Capture: capture}
	var corpus []CorpusItem
	for _, item := range bySource {
		corpus = append(corpus, item)
	}
	m := Manifest{Phase: "retrieval", Condition: "off", Pass: "l-fixed-1", OutputDir: filepath.Join(t.TempDir(), "public")}
	require.NoError(t, os.Mkdir(m.OutputDir, 0700))
	report := NewReport(m, len(corpus), len(questions))
	report.ImportedRows = len(corpus)
	report.Identity.CanonicalHash = strings.Repeat("a", 64)
	checkpoint, err := newScoreCheckpoint(m.OutputDir, report)
	require.NoError(t, err)
	scores, err := runCondition(t.Context(), m, corpus, questions, mapping, canonical, client, nil, checkpoint)
	require.NoError(t, err)
	require.Len(t, scores, 2)
	require.ErrorContains(t, capture.DrainCapture(t.Context(), Scope{}, canonical, report, true), "incomplete replay capture")
	recovered, saved, err := RecoverScores(m, len(corpus), questions)
	require.NoError(t, err)
	require.True(t, saved)
	require.Equal(t, 2, recovered.SearchSummary.Failed)
	require.Zero(t, recovered.SearchSummary.Missing)
}

func TestWeightReplayCanonicalScoring(t *testing.T) {
	q, o, c, m, k := scoringFixture()
	seed := RetrievalSeed{Corpus: c, Mapping: m, Canonical: k}
	want, _, err := scoreInitial(q, o, c, m, k)
	require.NoError(t, err)
	got, err := seed.ScoreReplay(q, []ReplayHit{{testEvidenceA1, "Alpha. "}, {testEvidenceA2, "Beta."}, {testEvidenceB, "truncated"}})
	require.NoError(t, err)
	require.Equal(t, want, got)
	_, err = seed.ScoreReplay(q, []ReplayHit{{"unknown", "Alpha."}})
	require.Error(t, err)
}
