package evalharness

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/modelprovider"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
)

func TestHotpotPilotAdmission(t *testing.T) {
	pin := hotpotPilot
	head := strings.Repeat("b", 64)
	m := Manifest{Operation: "run", Version: 1, Mode: "live", Phase: "answers", Dataset: "hotpotqa", WorkflowRunID: "42",
		SourceRevision: strings.Repeat("a", 40), Image: pin.Application, SeedImage: pin.Seed, RegistryHash: pin.Binding.Registry,
		AnswerWorkers: 4, ReaderMode: readerSingle, MultiHop: new(true), DecisionProvider: "absent", ScoringSet: scoringQuick,
		Model: "dense-mem-testing", ContextWindowTokens: 500000, EmbeddingModel: "text-embedding-3-small", EmbeddingDimensions: 1536,
		HeadingPolicy: "remember.heading.v1", PreparedTopics: &pin.Binding.Proof, SeedDir: "seed", DataDir: "data", OutputDir: "out", ModelDeadline: time.Now().Add(time.Hour)}
	m.ExpectedHeadings = &HeadingMeasurement{Policy: m.HeadingPolicy, Digest: head, Contract: head, Generation: head, Titles: 1, Vectors: 1}
	for i := range 1000 {
		m.QuestionIDs = append(m.QuestionIDs, fmt.Sprintf("hotpotqa:%d", i))
	}
	rank := func(id string) string { return bytesHash([]byte("dense-mem-quick-v1\n" + id)) }
	slices.SortFunc(m.QuestionIDs, func(a, b string) int { return strings.Compare(rank(a), rank(b)) })
	m.QuestionIDs = m.QuestionIDs[:100]
	for k, v := range map[string]string{
		"GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted", "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1",
		"GITHUB_SHA": m.SourceRevision, "GITHUB_REF": "refs/heads/eval/hotpotqa-quick100-pilot", "GITHUB_EVENT_NAME": "workflow_dispatch",
		"GITHUB_REPOSITORY": "markhuangai/dense-mem", "EVAL_SOURCE_PR": "100", "EVAL_SEED_VERSION": pin.Tag,
		"EVAL_IMAGE_REVISION": pin.Revision, "EVAL_SEED_IMAGE": pin.Seed, "EVAL_ROSTER_SHA256": pin.Roster,
		"EVAL_SCORING_SET": m.ScoringSet, "EVAL_READER_MODE": "single", "EVAL_MULTI_HOP": "true", "EVAL_DECISION_PROVIDER": "absent",
	} {
		t.Setenv(k, v)
	}
	path := filepath.Join(t.TempDir(), "manifest.json")
	read := func(v Manifest) error {
		v.RunID = v.DatasetRunID()
		require.NoError(t, writeJSON(path, v))
		_, err := ReadManifest(path)
		return err
	}
	require.False(t, pin.Binding.Proof.valid())
	for _, arm := range []string{"off", "enabled"} {
		m.Condition = arm
		t.Setenv("EVAL_TOPICS_ENABLED", map[string]string{"off": "false", "enabled": "true"}[arm])
		require.NoError(t, read(m))
		r := NewReport(m, 9811, 100)
		require.Equal(t, 100, r.ExpectedAnswers)
		require.Contains(t, strings.Join(r.Limitations, " "), "one failed assignment")
		for _, change := range []func(*Manifest){
			func(v *Manifest) { v.PreparedTopics = nil }, func(v *Manifest) { v.PreparedTopics.Digest = head },
			func(v *Manifest) { v.PreparedTopics.Failed = 0 }, func(v *Manifest) { v.PreparedTopics.PendingConsolidation++ },
			func(v *Manifest) { v.SeedImage = seedPrefixForPilotTest + head }, func(v *Manifest) { v.Dataset = "popqa" },
			func(v *Manifest) { v.AnswerWorkers = 5 }, func(v *Manifest) { v.RegistryHash = head },
			func(v *Manifest) { v.QuestionIDs = v.QuestionIDs[:99] }, func(v *Manifest) { v.ExpectedHeadings = nil },
			func(v *Manifest) { v.Image = "ghcr.io/markhuangai/dense-mem-preview@sha256:" + head },
		} {
			v, proof := m, *m.PreparedTopics
			v.PreparedTopics = &proof
			change(&v)
			require.Error(t, read(v))
		}
	}
	for key, value := range map[string]string{"GITHUB_REF": "refs/heads/main", "EVAL_SOURCE_PR": "", "EVAL_SEED_VERSION": "latest", "EVAL_ROSTER_SHA256": head, "GITHUB_EVENT_NAME": "push"} {
		t.Run(key, func(t *testing.T) { t.Setenv(key, value); require.Error(t, read(m)) })
	}
}

const seedPrefixForPilotTest = "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:"

func TestHotpotPilotOnlyAllowsRecordedUnfinishedWork(t *testing.T) {
	s := topic.MaintenanceStatus{Paused: true, DiscoveryComplete: true,
		Counts: topic.MaintenanceCounts{Eligible: 13810, Organized: 13628, Uncategorized: 181, Failed: 1},
		Work:   topic.WorkCounts{PendingSeeds: 11578}, Equivalence: topic.EquivalenceCounts{Completed: 13810}}
	for _, s.Enabled = range []bool{false, true} {
		require.True(t, hotpotPilot.matchesStatus(s))
		require.False(t, settled(s))
		for _, mutate := range []func(*topic.MaintenanceStatus){
			func(s *topic.MaintenanceStatus) { s.Counts.Failed++ }, func(s *topic.MaintenanceStatus) { s.Counts.Ambiguous++ },
			func(s *topic.MaintenanceStatus) { s.Counts.Pending++ }, func(s *topic.MaintenanceStatus) { s.Work.PendingSeeds-- },
			func(s *topic.MaintenanceStatus) { s.Work.MissingVectors++ }, func(s *topic.MaintenanceStatus) { s.Work.Delayed++ },
			func(s *topic.MaintenanceStatus) { s.ActiveWork++ }, func(s *topic.MaintenanceStatus) { s.Usage.UnreconciledAttempts++ },
			func(s *topic.MaintenanceStatus) { s.Communities.Failed++ }, func(s *topic.MaintenanceStatus) { s.Equivalence.Pending++ },
			func(s *topic.MaintenanceStatus) { s.DiscoveryComplete = false }, func(s *topic.MaintenanceStatus) { s.Paused = false },
		} {
			bad := s
			mutate(&bad)
			require.False(t, hotpotPilot.matchesStatus(bad))
		}
	}
}

func TestHotpotPilotAnswerEquality(t *testing.T) {
	q, obs, items, mapping, canonical := scoringFixture()
	var corpus []CorpusItem
	for _, item := range items {
		corpus = append(corpus, item)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"structuredContent": obs.Initial.Result}})
	}))
	defer server.Close()
	client := &HTTPClient{BaseURL: server.URL, APIKey: "fixture", Client: server.Client(), Capture: newRunnerCaptureFixture(io.Discard, "hotpot-test")}
	answer := "Synthetic answer"
	transport := scriptedAnswer(func(context.Context, modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		body, err := json.Marshal(hostAction{Action: "answer", Answer: answer, Citations: []Citation{}})
		return modelprovider.StructuredResult{Content: string(body)}, err
	})
	m := Manifest{Model: "fixture", Mode: "fixtures", Phase: "answers", ReaderMode: readerSingle, Condition: "off", ContextWindowTokens: 500000, AnswerWorkers: 1}
	digest := func() string {
		scores, err := runCondition(t.Context(), m, corpus, []Question{q}, mapping, canonical, client, transport, nil)
		require.NoError(t, err)
		require.Len(t, scores, 1)
		require.True(t, scores[0].Completed)
		body, err := json.Marshal(scores)
		require.NoError(t, err)
		require.NotContains(t, string(body), answer)
		return scores[0].AnswerDigest
	}
	require.Empty(t, digest())
	m.SeedImage = hotpotPilot.Seed
	same := digest()
	require.Len(t, same, 64)
	m.Condition = topicEnabled
	require.Equal(t, same, digest())
	answer = "Different answer"
	require.NotEqual(t, same, digest())

	// An unavailable reader produced no answer to compare.
	failed, err := runCondition(t.Context(), m, corpus, []Question{q}, mapping, canonical, client, nil, nil)
	require.NoError(t, err)
	require.Len(t, failed, 1)
	require.False(t, failed[0].Completed)
	row, err := json.Marshal(failed[0])
	require.NoError(t, err)
	require.NotContains(t, string(row), "answer_sha256")
}
