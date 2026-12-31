//go:build integration

package serverapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type runnerAnswerTransport func(context.Context, modelprovider.StructuredRequest) (modelprovider.StructuredResult, error)

func (f runnerAnswerTransport) Complete(ctx context.Context, request modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
	return f(ctx, request)
}

func TestRunnerCampaignConditionsAndCapture(t *testing.T) {
	t.Run("probe storage", func(t *testing.T) {
		f := newRunnerServiceFixture(t)
		f.provider.failures = 0
		f.native.Client.Capture = &evalharness.Capture{}
		require.NoError(t, f.native.ProbeStorageForTest(t.Context()))
	})
	for _, scenario := range []string{"verified", "topics settled", "topics absent", "topics absent off", "topics absent followup", "topics failed assignment", "topics stalled", "answer 524", "active ontology at restore", "ontology changed during scoring", "terminal capture failed", "terminal protection failed"} {
		t.Run(scenario, func(t *testing.T) { testRunnerOffCampaign(t, scenario) })
	}
}

func testRunnerOffCampaign(t *testing.T, scenario string) {
	absent := strings.HasPrefix(scenario, "topics absent")
	followup := scenario == "topics absent followup"
	failedAssignment := scenario == "topics failed assignment"
	var traffic *runnerRecallTraffic
	if absent || scenario == "topics settled" {
		traffic = &runnerRecallTraffic{multiHop: !followup}
	}
	f := runnerFixtureWithDecision(t, "", !absent, failedAssignment, traffic)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	setOntology := func(value string) error {
		return f.native.Control(ctx, http.MethodPatch, "/config/topic-maintenance", map[string]any{"items": []map[string]string{{"key": domain.AppConfigTopicMaintenanceEnabled, "value": value}}}, nil)
	}
	require.NoError(t, setOntology("false"))
	manifest := f.manifest
	manifest.RunID, manifest.Dataset = "native-runner", "synthetic"
	manifest.SourceRevision = strings.Repeat("a", 40)
	manifest.Image = "ghcr.io/markhuangai/dense-mem@sha256:" + strings.Repeat("b", 64)
	manifest.RegistryHash = strings.Repeat("c", 64)
	manifest.ModelDeadline, manifest.OutputDir = time.Now().Add(time.Minute), t.TempDir()
	var logs bytes.Buffer
	f.native.Client.Capture = &evalharness.Capture{RunID: manifest.RunID, Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})), Protector: evalharness.NewRunnerCredentialProtector(f.native.Client.APIKey, f.native.ControlToken)}
	corpus := []evalharness.CorpusItem{{SourceDocID: "source-one", Content: "Project Alpha stores durable memory in PostgreSQL."}}
	questions := []evalharness.Question{{ID: "question-one", Query: "Where does Project Alpha store durable memory?", Answers: []string{"PostgreSQL", "private-gold-answer-canary"}, GoldSources: []string{"source-one"}}}
	var calls atomic.Int32
	var initialPackets [2]evalharness.MemoryCall
	var transport modelprovider.StructuredTransport = runnerAnswerTransport(func(_ context.Context, request modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		for _, message := range request.Messages {
			if strings.Contains(message.Content, "private-gold-answer-canary") {
				return modelprovider.StructuredResult{}, errors.New("gold answer leaked into provider input")
			}
		}
		var input struct {
			Policy string                   `json:"policy"`
			Calls  []evalharness.MemoryCall `json:"memory_calls"`
		}
		// Use the initial packet for the final citation. The follow-up excludes
		// the only Evidence already returned by the initial Recall.
		if len(request.Messages) < 2 || json.Unmarshal([]byte(request.Messages[1].Content), &input) != nil || len(input.Calls) != 1 {
			return modelprovider.StructuredResult{}, errors.New("answer did not receive one initial memory packet")
		}
		if followup && input.Policy == "multi_turn" && len(request.Messages) == 2 {
			return modelprovider.StructuredResult{Content: `{"action":"recall","query":"Project Alpha database","topic_id":"","evidence_id":"","answer":"","citations":[]}`}, nil
		}
		position := calls.Add(1) - 1
		if position >= int32(len(initialPackets)) {
			return modelprovider.StructuredResult{}, errors.New("unexpected extra answer call")
		}
		if position == 0 && scenario == "ontology changed during scoring" {
			if err := setOntology("true"); err != nil {
				return modelprovider.StructuredResult{}, err
			}
		}
		initialPackets[position] = input.Calls[0]
		results, ok := input.Calls[0].Result["results"].([]any)
		if !ok || len(results) == 0 {
			return modelprovider.StructuredResult{}, errors.New("initial Recall delivered no Evidence")
		}
		first, ok := results[0].(map[string]any)
		if !ok {
			return modelprovider.StructuredResult{}, errors.New("initial Recall has invalid Evidence")
		}
		id, _ := first["evidence_id"].(string)
		body, err := json.Marshal(map[string]any{"action": "answer", "query": "", "topic_id": "", "evidence_id": "", "answer": "PostgreSQL", "citations": []evalharness.Citation{{EvidenceID: id, Quote: "PostgreSQL"}}})
		return modelprovider.StructuredResult{Content: string(body)}, err
	})
	manifest.SeedDir, manifest.BaseRelease = t.TempDir(), "v2.8.1-rc.5"
	seed, err := evalharness.Prepare(ctx, manifest, corpus, f.native.Client, f.native)
	require.NoError(t, err)
	runnerSealSyntheticSeed(t, manifest.SeedDir, seed)
	require.NoError(t, os.WriteFile(filepath.Join(manifest.SeedDir, "NOTICE.md"), []byte("synthetic seed"), 0600))
	manifest.ImportWorkers, manifest.Condition = 0, "off"
	if scenario == "active ontology at restore" {
		require.NoError(t, setOntology("true"))
	}
	const requestCredential = "runner-request-credential-canary"
	if scenario == "terminal capture failed" {
		ctx = observability.WithAuthenticationSecrets(ctx, requestCredential)
		f.native.RuntimeLogs = func(context.Context) error {
			return errors.New("runtime collector unavailable: " + f.native.ControlToken + " " + requestCredential)
		}
	}
	if scenario == "terminal protection failed" {
		protector := f.native.Client.Capture.Protector
		logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &logs)
		capture := evalharness.NewConsoleCapture(&logs, logger.ContextSlog(), protector, manifest.RunID)
		f.native.Client.Capture = capture
		f.native.RuntimeLogs = func(ctx context.Context) error {
			return capture.EmitContext(observability.WithAuthenticationSecrets(ctx, manifest.RunID), "runtime_log", "withheld fixture")
		}
	}
	if scenario == "answer 524" {
		manifest.Mode, manifest.Phase = "live", "answers"
		manifest.DecisionProvider = "default"
		manifest.ReaderMode, manifest.MultiHop = "single+multiple", new(false)
		const key = "answer-provider-credential-canary"
		ctx = observability.WithAuthenticationSecrets(ctx, requestCredential)
		protector := evalharness.NewRunnerCredentialProtector(f.native.Client.APIKey, f.native.ControlToken, key)
		logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &logs)
		capture := evalharness.NewConsoleCapture(&logs, logger.ContextSlog(), protector, manifest.RunID)
		f.native.Client.Capture = capture
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 5 {
				_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{\"action\":\"answer\",\"query\":\"\",\"topic_id\":\"\",\"evidence_id\":\"\",\"answer\":\"PostgreSQL\",\"citations\":[]}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`)
				return
			}
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(524)
			_ = json.NewEncoder(w).Encode(map[string]any{"status": 524, "retryable": true, "retry_after": 120, "ray_id": "public-ray", "detail": strings.Repeat("public detail ", 1100), "configured": key, "request": requestCredential, "encoded": base64.StdEncoding.EncodeToString([]byte(requestCredential)), "encoded_key": base64.StdEncoding.EncodeToString([]byte(key))})
		}))
		defer server.Close()
		transport = evalharness.AnswerTransport{URL: server.URL, Key: key, Client: server.Client(), Capture: capture}
	}
	if strings.HasPrefix(scenario, "topics ") {
		if scenario == "topics absent off" {
			traffic.throttleAssignment.Store(true)
			f.maintenance.WithSeedGeneration("local-fixture-hotpotqa", 64)
		}
		if failedAssignment {
			manifest.SeedBuildID = "local-" + strings.Repeat("1", 32)
		}
		manifest.Condition = "enabled"
		manifest.Mode, manifest.Phase = "live", "answers"
		manifest.DecisionProvider, manifest.ReaderMode, manifest.MultiHop = "configured", "single", new(false)
		if scenario == "topics stalled" {
			manifest.ModelDeadline = time.Now().Add(3 * time.Second)
		} else {
			run, stop := context.WithCancel(ctx)
			finished := make(chan error, 1)
			defer func() { stop(); require.NoError(t, <-finished) }()
			go func() {
				for {
					select {
					case <-run.Done():
						finished <- nil
						return
					case <-time.After(100 * time.Millisecond):
					}
					s, err := f.maintenance.Status(ctx)
					if err != nil {
						finished <- err
						return
					}
					if !s.Paused && s.Enabled && (!s.CoverageComplete || (s.LatestRun != nil && s.LatestRun.Kind == "run" && s.LatestRun.Status == "pending")) {
						if _, err = f.maintenance.RunTurn(ctx); err != nil {
							if failedAssignment {
								status, statusErr := f.maintenance.Status(ctx)
								if statusErr == nil && status.Counts.Failed == 1 {
									finished <- nil
									return
								}
							}
							finished <- err
							return
						}
					}
				}
			}()
		}
		proof, prepErr := f.native.PrepareTopicFixture(ctx, manifest)
		if failedAssignment {
			require.ErrorContains(t, prepErr, "assignment failure has no retry")
			require.Zero(t, calls.Load())
			require.True(t, f.snapshot(t).TopicMaintenance.Paused)
			verifyTopicFailureLog(t, f, manifest, logs.Bytes())
			return
		}
		if scenario == "topics stalled" {
			require.ErrorIs(t, prepErr, context.DeadlineExceeded)
			require.Zero(t, calls.Load())
			require.FileExists(t, filepath.Join(manifest.OutputDir, "progress.json"))
			require.True(t, f.snapshot(t).TopicMaintenance.Paused)
			return
		}
		require.NoError(t, prepErr)
		if scenario == "topics absent off" {
			require.False(t, traffic.throttleAssignment.Load())
			var retried int
			require.NoError(t, f.native.DB.QueryRowContext(ctx, `SELECT count(*) FROM topic_maintenance_attempts a
 JOIN topic_maintenance_attempts r USING(batch_id,assessment_id)
 JOIN topic_maintenance_batches b USING(batch_id)
 WHERE b.team_id=$1::uuid AND b.batch_kind='assignment' AND a.attempt=1 AND r.attempt=2
 AND a.reconciled_at IS NOT NULL AND r.reconciled_at IS NOT NULL
 AND r.call_kind='generation:rate_limit_retry' AND a.request_identity=r.request_identity
 AND a.participants=r.participants AND NOT a.canceled_before_dispatch AND NOT r.canceled_before_dispatch`, f.native.Scope.TeamID).Scan(&retried))
			require.Equal(t, 1, retried)
		}
		manifest.PreparedTopics = &proof
		disabled := manifest
		disabled.Condition = "off"
		_, _, _, _, checkErr := evalharness.VerifySeed(ctx, disabled, corpus, f.native.Client, f.native)
		require.NoError(t, checkErr)
		invalid := proof
		invalid.Digest = strings.Repeat("0", 64)
		disabled.PreparedTopics = &invalid
		_, _, _, _, checkErr = evalharness.VerifySeed(ctx, disabled, corpus, f.native.Client, f.native)
		require.Error(t, checkErr)
		manifest.MultiHop = &traffic.multiHop
		if absent {
			manifest.DecisionProvider = "absent"
			if followup {
				manifest.ReaderMode = "single+multiple"
			}
			if scenario == "topics absent off" {
				manifest.Condition = "off"
				verifyColdTopics(t, ctx, f, manifest, corpus, true)
			}
		} else {
			verifyColdTopics(t, ctx, f, manifest, corpus, false)
			require.NoError(t, f.native.Control(ctx, http.MethodPatch, "/config/decisions", map[string]any{"items": []map[string]string{{"key": domain.AppConfigDecisionReranking, "value": "false"}}}, nil))
		}
		require.False(t, f.snapshot(t).TopicMaintenance.Enabled)
	}
	providerCalls := f.provider.calls
	report, err := evalharness.Run(ctx, manifest, corpus, questions, f.native.Client, transport, f.native)
	require.Equal(t, providerCalls, f.provider.calls, "scoring never imports the corpus again")
	if scenario == "topics settled" || absent {
		require.NoError(t, err)
		require.True(t, report.Complete)
		require.Equal(t, manifest.PreparedTopics, report.PreparedTopics)
		require.Empty(t, report.NativeMeasurements)
		require.True(t, f.snapshot(t).TopicMaintenance.Paused)
		require.Equal(t, seed.CanonicalHash, report.Identity.CanonicalHash)
		require.Equal(t, manifest.Condition, report.Scores[0].Condition)
		require.Equal(t, !absent, *report.ServerSettings.RecallReranking)
		require.Contains(t, report.ServerUsage, "recall_reranking")
		require.Contains(t, report.ServerUsage, "recall_evidence_assessment")
		if absent {
			require.Equal(t, "absent", report.ServerSettings.DecisionRoute)
			require.Zero(t, report.ServerUsage["recall_reranking"].Attempts)
			require.Zero(t, report.ServerUsage["recall_evidence_assessment"].Attempts)
			if followup {
				require.Zero(t, traffic.generationHop.Load())
				require.Len(t, report.Scores, 2)
				require.Equal(t, "multi_turn", report.Scores[0].Policy)
				require.Len(t, report.Scores[0].Followups, 1)
				call := report.Scores[0].Followups[0]
				require.Equal(t, "recall_memory", call.Tool)
				require.False(t, call.Failed)
			} else {
				require.EqualValues(t, 1, traffic.generationHop.Load())
			}
			return
		}
		require.Positive(t, report.ServerUsage["recall_reranking"].Attempts)
		require.Equal(t, 1, report.ServerUsage["recall_evidence_assessment"].Attempts)
		require.Zero(t, traffic.generationHop.Load())
		_, err = f.maintenance.Command(ctx, domain.TopicMaintenanceCommand{Action: "resume", OperationKey: uuid.NewString()}, "", "")
		require.NoError(t, err)
		before := f.snapshot(t).TopicMaintenance
		require.NoError(t, f.native.EmptyTopicPassForTest(ctx))
		after := f.snapshot(t).TopicMaintenance
		require.Equal(t, before.Usage, after.Usage)
		require.NotNil(t, after.LatestRun)
		require.NotEqual(t, before.LatestRun.ID, after.LatestRun.ID)
		require.Equal(t, "run", after.LatestRun.Kind)
		require.Equal(t, "completed", after.LatestRun.Status)
		require.Zero(t, after.LatestRun.CompletedBatches)
		require.NoError(t, f.native.Pause(ctx))
		require.NoError(t, setOntology("false"))
		// A manual run changes the ledger even when it spends no tokens.
		// Run has already drained and closed its scoring capture.
		var verifyLogs bytes.Buffer
		capture := evalharness.NewConsoleCapture(&verifyLogs, nil, f.native.Client.Capture.Protector, manifest.RunID)
		f.native.Client.Capture = capture
		_, _, _, _, err = evalharness.VerifySeed(ctx, manifest, corpus, f.native.Client, f.native)
		require.ErrorContains(t, err, "prepared Topics differ from pinned proof")
		require.Nil(t, capture.FirstFailure())
		require.Contains(t, verifyLogs.String(), `"kind":"seed_verification_failed"`)
		require.Contains(t, verifyLogs.String(), "prepared Topics differ from pinned proof")
		require.NotContains(t, verifyLogs.String(), f.native.ControlToken)
		require.NotContains(t, verifyLogs.String(), f.native.Client.APIKey)
		return
	}
	require.Len(t, f.snapshot(t).ProviderAttempts, 0)
	require.Equal(t, 2, report.ExpectedAnswers)
	require.FileExists(t, filepath.Join(manifest.OutputDir, "scores.json"))
	require.False(t, strings.Contains(logs.String(), f.native.ControlToken), "console contains the configured control credential")
	require.False(t, strings.Contains(logs.String(), requestCredential), "console contains the presented request credential")
	switch scenario {
	case "answer 524":
		require.NoError(t, err)
		require.Equal(t, "default", report.Identity.DecisionProvider)
		require.NotNil(t, report.ServerSettings)
		require.Equal(t, "openai/gpt-6-luna", report.ServerSettings.DecisionRoute)
		require.EqualValues(t, 10, calls.Load())
		require.True(t, report.ModelVerified && report.CaptureComplete)
		require.False(t, report.Complete)
		require.Equal(t, seed.CanonicalHash, report.Identity.CanonicalHash)
		require.Equal(t, manifest.SourceRevision, report.Identity.SourceRevision)
		require.Equal(t, "public-rag-em-f1-canonical-sources-v2", report.Identity.ScoringPolicy)
		require.Len(t, report.Scores, 2)
		require.Equal(t, 1, report.CompletedAnswers)
		require.Len(t, report.Matrix, 2)
		require.Equal(t, 1, report.Matrix[0].Completed)
		require.Equal(t, 5, report.Matrix[0].ProviderCalls)
		require.Equal(t, 4, report.Matrix[0].UsageUnavailable)
		require.Equal(t, 1, report.Matrix[1].Failed)
		require.Equal(t, 5, report.Matrix[1].ProviderCalls)
		require.Equal(t, 5, report.Matrix[1].UsageUnavailable)
		require.Zero(t, report.Matrix[0].Missing+report.Matrix[1].Missing)
		saved, readErr := os.ReadFile(filepath.Join(manifest.OutputDir, "scores.json"))
		require.NoError(t, readErr)
		var persisted evalharness.Report
		require.NoError(t, json.Unmarshal(saved, &persisted))
		require.False(t, persisted.Complete)
		require.Equal(t, report.Scores, persisted.Scores)
		require.Equal(t, report.Identity, persisted.Identity)
		verifyRunner524Console(t, logs.Bytes(), manifest.RunID, requestCredential, "answer-provider-credential-canary", f.native.Client.APIKey, f.native.ControlToken)
		return
	case "active ontology at restore":
		require.ErrorContains(t, err, "unexpected native Topic maintenance state")
		require.Zero(t, calls.Load())
		require.Zero(t, report.CompletedAnswers)
		require.False(t, report.Complete)
		require.Contains(t, logs.String(), `"kind":"seed_verification_failed"`)
		return
	case "ontology changed during scoring":
		require.ErrorContains(t, err, "unexpected native Topic maintenance state")
		require.False(t, report.ModelVerified)
		require.False(t, report.Complete)
	case "terminal protection failed":
		require.ErrorContains(t, err, "capture did not drain")
		require.True(t, report.ModelVerified)
		require.False(t, report.Complete || report.CaptureComplete)
		require.NotNil(t, report.CaptureFailure)
		require.Equal(t, "metadata", report.CaptureFailure.Check)
		require.NotContains(t, logs.String(), "withheld fixture")
		saved, readErr := os.ReadFile(filepath.Join(manifest.OutputDir, "scores.json"))
		require.NoError(t, readErr)
		var persisted evalharness.Report
		require.NoError(t, json.Unmarshal(saved, &persisted))
		require.Equal(t, report.CaptureFailure, persisted.CaptureFailure)
	case "terminal capture failed":
		require.ErrorContains(t, err, "protected runtime capture")
		require.True(t, report.ModelVerified)
		require.False(t, report.CaptureComplete)
		require.False(t, report.Complete)
		require.Equal(t, "runtime_log_collection_failed", report.CaptureFailure.Reason)
	default:
		require.NoError(t, err)
		require.True(t, report.Complete)
		require.True(t, report.ModelVerified)
		require.True(t, report.CaptureComplete)
		require.Len(t, report.NativeMeasurements, 2)
		for _, observation := range report.NativeMeasurements {
			require.Equal(t, seed.CanonicalHash, observation.CanonicalHash)
		}
		require.Contains(t, report.Timings, "scoring_through_flush")
	}
	require.Equal(t, 2, report.CompletedAnswers)
	require.Equal(t, int32(2), calls.Load())
	require.Equal(t, initialPackets[0], initialPackets[1])
	for _, score := range report.Scores {
		require.Equal(t, 1.0, score.EM)
		require.Equal(t, 1, score.ValidCitations)
	}
	require.Equal(t, "off", report.Matrix[0].Condition)
	require.Equal(t, "off", report.Matrix[1].Condition)
	kinds := map[string]int{}
	var outcome struct {
		CompletedAnswers int                         `json:"completed_answers"`
		Failure          string                      `json:"failure"`
		CaptureFailure   *evalharness.CaptureFailure `json:"capture_failure"`
	}
	var campaignFailure struct {
		Stage string `json:"stage"`
		Error string `json:"error"`
	}
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var event evalharness.Event
		require.NoError(t, json.Unmarshal(line, &event))
		kinds[event.Kind]++
		if event.Kind == "campaign_failed" {
			require.NoError(t, json.Unmarshal(event.Payload, &campaignFailure))
		}
		if bytes.Contains(line, []byte(`"msg":"eval_dataset_outcome"`)) {
			require.NoError(t, json.Unmarshal(line, &outcome))
		}
	}
	if scenario == "terminal capture failed" {
		require.Equal(t, report.CompletedAnswers, outcome.CompletedAnswers)
		require.Equal(t, report.Failure, outcome.Failure)
		require.Equal(t, report.CaptureFailure, outcome.CaptureFailure)
		require.Equal(t, "log capture", campaignFailure.Stage)
		require.True(t, strings.Contains(campaignFailure.Error, "runtime collector unavailable"), "capture omits the collector failure detail")
		require.Equal(t, 2, strings.Count(campaignFailure.Error, observability.CredentialProtectionRedacted))
	}
	require.Equal(t, 1, kinds["initial_recall"])
	require.Equal(t, 1, kinds["seed_verified"])
	if scenario == "terminal protection failed" {
		require.Equal(t, report.CaptureFailure, outcome.CaptureFailure)
		require.Zero(t, kinds["finished"])
	} else {
		require.Equal(t, 1, kinds["finished"])
	}
	require.Zero(t, kinds["mapping"])
	require.Zero(t, kinds["canonical"])
}

func TestRunnerCampaignNativeMappingsFreezeAndRecall(t *testing.T) {
	f := newRunnerServiceFixture(t)
	ctx := context.Background()
	client := f.native.Client
	corpus := []evalharness.CorpusItem{{SourceDocID: "one", Content: "Project Alpha stores durable memory in PostgreSQL."}, {SourceDocID: "two", Content: "Project Beta stores durable memory in PostgreSQL."}, {SourceDocID: "unjudged", Content: "PostgreSQL stores durable memory for Project Alpha."}}
	mapping, err := client.ImportCorpusWithConcurrency(ctx, corpus, 1)
	require.NoError(t, err)
	require.Equal(t, 4, f.provider.calls, "one failed attempt is retained and recovered once")
	canonical, err := f.native.VerifyMappings(ctx, corpus, mapping)
	require.NoError(t, err)
	require.Len(t, mapping.Partitions, 3)
	require.Equal(t, mapping.Partitions["one"][0].EvidenceID, mapping.Partitions["unjudged"][0].EvidenceID)
	require.NotEqual(t, mapping.Partitions["one"][0].ContentHash, mapping.Partitions["unjudged"][0].ContentHash)
	require.Len(t, canonical, 2, "semantic reuse preserves an exact original source rather than inventing a second retrieved source")
	calls := f.provider.calls
	replayed, err := client.ImportCorpusWithConcurrency(ctx, corpus, 1)
	require.NoError(t, err)
	require.Equal(t, mapping, replayed)
	require.Equal(t, calls, f.provider.calls)

	ordinary := f.manifest
	ordinary.ImportWorkers, ordinary.OutputDir = 1, t.TempDir()
	f.provider.failures = 2
	withFailure := append([]evalharness.CorpusItem{{SourceDocID: "failed", Content: "The ordinary proof records this unavailable document."}}, corpus...)
	require.NoError(t, evalharness.ObserveOrdinaryIntake(ctx, ordinary, withFailure, client, f.native))
	type ordinaryOutcome struct {
		SourceID string `json:"source_id"`
		Outcome  string `json:"outcome"`
		Attempts int    `json:"attempts"`
	}
	var report struct {
		Expected int
		Accepted int
		Outcomes []ordinaryOutcome
	}
	reportPath := filepath.Join(ordinary.OutputDir, "ordinary-intake.json")
	body, err := os.ReadFile(reportPath)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(body, &report))
	require.Equal(t, 4, report.Expected)
	require.Equal(t, 3, report.Accepted)
	require.Equal(t, []ordinaryOutcome{
		{SourceID: "failed", Outcome: "provider_unavailable", Attempts: 2},
		{SourceID: "one", Outcome: "accepted", Attempts: 1},
		{SourceID: "two", Outcome: "accepted", Attempts: 1},
		{SourceID: "unjudged", Outcome: "accepted", Attempts: 1},
	}, report.Outcomes)
	require.Equal(t, calls+2, f.provider.calls, "accepted rows were replayed")

	unwritable := ordinary
	unwritable.OutputDir = filepath.Join(t.TempDir(), "missing")
	require.ErrorIs(t, evalharness.ObserveOrdinaryIntake(ctx, unwritable, corpus, client, f.native), os.ErrNotExist)
	ordinary.ImportWorkers = 0
	require.ErrorContains(t, evalharness.ObserveOrdinaryIntake(ctx, ordinary, corpus, client, f.native), "import workers")
	for _, change := range []func(*evalharness.Native){func(n *evalharness.Native) { n.Scope.OwnerID = uuid.NewString() }, func(n *evalharness.Native) { n.Scope.Generation++ }} {
		wrong := *f.native
		change(&wrong)
		_, err := wrong.VerifyMappings(ctx, corpus, mapping)
		require.Error(t, err)
	}
	corrupted := mapping
	corrupted.Partitions = map[string][]evalharness.ImportedPartition{}
	for source, parts := range mapping.Partitions {
		corrupted.Partitions[source] = append([]evalharness.ImportedPartition(nil), parts...)
	}
	corrupted.Partitions["one"][0].ContentHash = "invalid"
	_, err = f.native.VerifyMappings(ctx, corpus, corrupted)
	require.ErrorContains(t, err, "partition receipt")
	before := f.snapshot(t)
	_, err = f.maintenance.Command(ctx, domain.TopicMaintenanceCommand{Action: "resume", OperationKey: uuid.NewString()}, "", "")
	require.NoError(t, err)
	ready := false
	for range 100 {
		_, err = f.maintenance.RunTurn(ctx)
		require.NoError(t, err)
		if evalharness.NativeReady(f.snapshot(t), true, false, f.manifest, f.native.Scope.TeamID) == nil {
			ready = true
			break
		}
	}
	require.True(t, ready, "native coverage must converge")
	rls := postgres.NewRLS()
	require.NoError(t, rls.WithSystemTx(ctx, f.admin, func(tx *gorm.DB) error {
		return tx.Exec(`UPDATE search_documents SET search_state='pending',embedding=NULL WHERE team_id=?`, f.native.Scope.TeamID).Error
	}))
	require.ErrorContains(t, evalharness.NativeReady(f.snapshot(t), true, false, f.manifest, f.native.Scope.TeamID), "search")
	repaired, err := f.reconciliation.Run(ctx)
	require.NoError(t, err)
	require.Positive(t, repaired.UpdatedCount)
	require.NoError(t, f.native.Pause(ctx))
	frozen := f.snapshot(t)
	require.NoError(t, evalharness.NativeReady(frozen, true, true, f.manifest, f.native.Scope.TeamID))
	require.Equal(t, before.CanonicalHash, frozen.CanonicalHash)
	var recalled map[string]any
	require.NoError(t, client.CallTool(ctx, "recall_memory", map[string]any{"query": "What stores durable memory for Project Alpha?", "limit": 10}, &recalled))
	require.NotEmpty(t, recalled["results"])
	for _, name := range []string{"eval_list_knowledge_refs", "eval_run_recall_case"} {
		require.Error(t, client.CallTool(ctx, name, map[string]any{}, &recalled))
	}
	require.Equal(t, before.CanonicalHash, f.snapshot(t).CanonicalHash)

	// An unchanged assignment can finish a batch without writing an assignment
	// outcome, even when the Evidence equivalence assessment used the provider.
	batchID, assessmentID := uuid.NewString(), uuid.NewString()
	key := "equivalence:" + batchID + ":" + mapping.Partitions["one"][0].EvidenceID
	require.NoError(t, rls.WithSystemTx(ctx, f.admin, func(tx *gorm.DB) error {
		var runID, windowID string
		if err := tx.Raw(`SELECT run_id::text,window_id::text FROM topic_maintenance_runs
			WHERE kind='scheduled' ORDER BY created_at DESC LIMIT 1`).Row().Scan(&runID, &windowID); err != nil {
			return err
		}
		scope := f.native.Scope
		if err := tx.Exec(`INSERT INTO topic_maintenance_batches(batch_id,run_id,window_id,team_id,shared_space_id,
			space_generation,lease_token,lease_until,sources,revisions,status,created_at,completed_at)
			VALUES(?::uuid,?::uuid,?::uuid,?::uuid,?::uuid,?,gen_random_uuid(),now(),'[]','{}','completed',now(),now())`,
			batchID, runID, windowID, scope.TeamID, scope.SpaceID, scope.Generation).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO topic_maintenance_attempts(batch_id,assessment_id,attempt,window_id,
			reserved_input,reserved_output,estimated_input_tokens,max_output_tokens,admitted_at)
			VALUES(?::uuid,?::uuid,1,?::uuid,0,0,100,100,now())`, batchID, assessmentID, windowID).Error; err != nil {
			return err
		}
		if err := tx.Exec(`UPDATE topic_maintenance_attempts
			SET reported_input=50,reported_output=20,reported_total=70,reconciled_at=now()
			WHERE batch_id=?::uuid AND assessment_id=?::uuid AND attempt=1`, batchID, assessmentID).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO evidence_equivalence_outcomes(team_id,shared_space_id,space_generation,operation_key,assessment_id,
			input_hash,batch_hash,body) VALUES(?::uuid,?::uuid,?,?,?::uuid,'sha256:'||repeat('0',64),'sha256:'||repeat('1',64),'{}')`,
			scope.TeamID, scope.SpaceID, scope.Generation, key, assessmentID).Error
	}))
	withEquivalence := f.snapshot(t)
	foundEquivalence := false
	for _, attempt := range withEquivalence.ProviderAttempts {
		if attempt.AssessmentID == assessmentID {
			foundEquivalence = true
			require.Equal(t, key, attempt.OperationKey)
			require.True(t, attempt.Terminal)
			require.EqualValues(t, 70, attempt.Total)
		}
	}
	require.True(t, foundEquivalence)
	require.NoError(t, evalharness.NativeReady(withEquivalence, true, true, f.manifest, f.native.Scope.TeamID))
}

func verifyRunner524Console(t *testing.T, logs []byte, run string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		require.False(t, bytes.Contains(logs, []byte(secret)))
		require.False(t, bytes.Contains(logs, []byte(base64.StdEncoding.EncodeToString([]byte(secret)))))
	}
	type envelope struct {
		evalharness.Event
		Run       string                             `json:"run_id"`
		Seq       int                                `json:"sequence"`
		Chunk     *observability.DiagnosticBodyChunk `json:"payload_chunk"`
		Message   string                             `json:"msg"`
		Level     string                             `json:"level"`
		Completed int                                `json:"completed_answers"`
		Expected  int                                `json:"expected_answers"`
	}
	var pending envelope
	var body strings.Builder
	index := 0
	kinds := map[string]int{}
	exchanges := map[string]string{}
	requests := map[string]string{}
	statuses := map[string]int{}
	reasons := map[string]string{}
	waits := map[string]float64{}
	for _, line := range bytes.Split(bytes.TrimSpace(logs), []byte("\n")) {
		var row envelope
		require.NoError(t, json.Unmarshal(line, &row))
		if row.Message == "eval_dataset_outcome" {
			require.Equal(t, "ERROR", row.Level)
			require.Equal(t, 1, row.Completed)
			require.Equal(t, 2, row.Expected)
			kinds[row.Message]++
		}
		if row.Kind == "" {
			continue
		}
		require.Equal(t, run, row.Run)
		if chunk := row.Chunk; chunk != nil {
			if index == 0 {
				pending = row
				body.Reset()
			}
			require.Equal(t, "captured", chunk.State)
			require.Equal(t, pending.Seq, row.Seq)
			require.Equal(t, pending.Kind, row.Kind)
			require.Equal(t, pending.Chunk.Count, chunk.Count)
			require.Equal(t, pending.Chunk.OriginalBytes, chunk.OriginalBytes)
			require.Equal(t, pending.Chunk.SHA256, chunk.SHA256)
			require.Equal(t, index, chunk.Index)
			body.WriteString(chunk.Body)
			index++
			if index < chunk.Count {
				continue
			}
			require.Equal(t, chunk.Count, index)
			require.Equal(t, chunk.OriginalBytes, body.Len())
			sum := sha256.Sum256([]byte(body.String()))
			require.Equal(t, chunk.SHA256, hex.EncodeToString(sum[:]))
			var event evalharness.Event
			require.NoError(t, json.Unmarshal([]byte(body.String()), &event))
			require.Equal(t, row.Kind, event.Kind)
			row.Payload = event.Payload
			index = 0
		}
		require.Zero(t, index)
		kinds[row.Kind]++
		if row.Kind == "observation" {
			var obs evalharness.Observation
			require.NoError(t, json.Unmarshal(row.Payload, &obs))
			require.Len(t, obs.Hosts, 2)
			require.Equal(t, "PostgreSQL", obs.Hosts[0].Answer)
			require.Len(t, obs.Hosts[0].Attempts, 5)
			require.Len(t, obs.Hosts[1].Attempts, 5)
			require.Contains(t, obs.Hosts[1].Error, "524")
		}
		if row.Kind != "answer_wire_request" && row.Kind != "answer_wire_response" && row.Kind != "answer_transport_retry" && row.Kind != "answer_retry_wait" {
			continue
		}
		var data map[string]any
		require.NoError(t, json.Unmarshal(row.Payload, &data))
		op := fmt.Sprint(data["operation_id"])
		id := fmt.Sprint(data["exchange_id"])
		attempt := fmt.Sprintf("%s/%v", op, data["attempt"])
		switch row.Kind {
		case "answer_wire_request":
			require.Empty(t, exchanges[id])
			exchanges[id] = attempt
			payload, err := json.Marshal(data["body"])
			require.NoError(t, err)
			require.True(t, bytes.Contains(payload, []byte("Project Alpha")))
			if prev := requests[op]; prev != "" {
				require.True(t, prev == string(payload))
			}
			requests[op] = string(payload)
		case "answer_wire_response":
			require.Equal(t, attempt, exchanges[id])
			require.Equal(t, "captured", data["state"])
			require.GreaterOrEqual(t, data["headers_ms"].(float64), 0.0)
			require.GreaterOrEqual(t, data["body_ms"].(float64), 0.0)
			require.InDelta(t, data["http_ms"], data["headers_ms"].(float64)+data["body_ms"].(float64), 0.001)
			statuses[attempt] = int(data["status_code"].(float64))
			if statuses[attempt] == 524 {
				require.NotNil(t, row.Chunk)
				require.True(t, strings.Contains(data["body"].(string), "public-ray"))
				require.True(t, strings.Contains(data["body"].(string), observability.CredentialProtectionRedacted))
			}
		case "answer_transport_retry":
			require.Equal(t, "WARN", row.Level)
			require.Equal(t, "header", data["hint_source"])
			require.EqualValues(t, 4, data["retry_limit"])
			require.Equal(t, 5-data["attempt"].(float64), data["retries_remaining"])
			reasons[attempt] = data["reason"].(string)
			if reasons[attempt] == "exhausted" {
				require.Zero(t, data["wait_ms"])
				require.Equal(t, false, data["retrying"])
			}
		case "answer_retry_wait":
			require.Equal(t, "admitted", data["outcome"])
			waits[attempt] = data["actual_wait_ms"].(float64)
			require.Equal(t, "DEBUG", row.Level)
			require.Equal(t, "", data["interrupted_stage"])
			sum := 0.0
			for _, k := range []string{"timer_ms", "slot_ms", "admission_ms", "overhead_ms"} {
				ms := data[k].(float64)
				require.GreaterOrEqual(t, ms, 0.0)
				sum += ms
			}
			require.InDelta(t, waits[attempt], sum, 0.001)
		}
	}
	require.Zero(t, index)
	for kind, count := range map[string]int{"seed_verified": 1, "initial_recall": 1, "observation": 1, "finished": 1, "eval_dataset_outcome": 1, "server_settings": 1, "answer_wire_request": 10, "answer_wire_response": 10, "answer_transport_retry": 9, "answer_retry_wait": 8} {
		require.Equal(t, count, kinds[kind], kind)
	}
	const single = "off:single:question-one/"
	const multi = "off:multi_turn:question-one/"
	require.Equal(t, map[string]int{single + "1": 524, single + "2": 524, single + "3": 524, single + "4": 524, single + "5": 200,
		multi + "1": 524, multi + "2": 524, multi + "3": 524, multi + "4": 524, multi + "5": 524}, statuses)
	require.Equal(t, "exhausted", reasons[multi+"5"])
	for _, attempt := range []string{single + "1", single + "2", single + "3", single + "4", multi + "1", multi + "2", multi + "3", multi + "4"} {
		require.Equal(t, "scheduled", reasons[attempt])
		require.Greater(t, waits[attempt], 1000.0)
	}
}

// The operator must be able to identify the failed exchange from the protected
// event alone. Use the ledger only as an independent oracle for the assertions.
func verifyTopicFailureLog(t *testing.T, f *runnerServiceFixture, m evalharness.Manifest, logs []byte) {
	t.Helper()
	var event struct {
		Level   string `json:"level"`
		Kind    string `json:"kind"`
		Payload struct {
			Build       string                 `json:"build_id"`
			Run         string                 `json:"run_id"`
			Dataset     string                 `json:"dataset"`
			Scope       evalharness.Scope      `json:"scope"`
			Stage       string                 `json:"stage"`
			Maintenance string                 `json:"maintenance_run_id"`
			Batch       string                 `json:"batch_id"`
			Request     string                 `json:"request_id"`
			Omission    string                 `json:"request_id_omission"`
			Attempts    int                    `json:"attempts"`
			Elapsed     float64                `json:"elapsed_ms"`
			State       evalharness.TopicState `json:"state"`
			Cause       string                 `json:"cause"`
			Action      string                 `json:"action"`
		} `json:"payload"`
	}
	matches := 0
	for _, line := range bytes.Split(logs, []byte("\n")) {
		if !bytes.Contains(line, []byte(`"kind":"topic_preparation_blocked"`)) {
			continue
		}
		require.NoError(t, json.Unmarshal(line, &event))
		matches++
	}
	require.Equal(t, 1, matches)
	require.Equal(t, "DEBUG", event.Level)
	require.Equal(t, "topic_preparation_blocked", event.Kind)
	p := event.Payload
	require.Equal(t, m.SeedBuildID, p.Build)
	require.Equal(t, m.RunID, p.Run)
	require.Equal(t, m.Dataset, p.Dataset)
	require.Equal(t, f.native.Scope, p.Scope)
	require.Equal(t, "assignment", p.Stage)
	require.Positive(t, p.Elapsed)
	require.EqualValues(t, 1, p.State.Counts.Eligible)
	require.EqualValues(t, 1, p.State.Counts.Failed)
	require.Contains(t, p.Action, "pause and drain this dataset")
	require.Empty(t, p.Omission)
	require.NotEmpty(t, p.Request)
	require.NotContains(t, string(logs), f.native.ControlToken)
	var run, batch, request, reason string
	var attempts int
	err := f.native.DB.QueryRowContext(t.Context(), `SELECT b.run_id::text,b.batch_id::text,a.assessment_id::text,s.reason,count(*) OVER()
 FROM topic_maintenance_sources s JOIN topic_maintenance_batches b ON b.batch_id=s.assignment_batch_id
 JOIN topic_maintenance_attempts a USING(batch_id)
 WHERE s.team_id=$1::uuid AND s.status='failed' AND b.batch_kind='assignment'
 AND s.source_id=ANY(a.participants) AND a.reconciled_at IS NOT NULL
 ORDER BY a.admitted_at DESC LIMIT 1`, f.native.Scope.TeamID).Scan(&run, &batch, &request, &reason, &attempts)
	require.NoError(t, err)
	require.Equal(t, run, p.Maintenance)
	require.Equal(t, batch, p.Batch)
	require.Equal(t, request, p.Request)
	require.Equal(t, attempts, p.Attempts)
	require.NotEmpty(t, reason)
	require.Contains(t, p.Cause, reason)
}
