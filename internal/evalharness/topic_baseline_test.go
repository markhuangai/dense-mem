package evalharness

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	judged "github.com/markhuangai/dense-mem/internal/testfixture/evaluation"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
)

func TestTopicMeasurementAdmission(t *testing.T) {
	m := Manifest{Mode: "live", Phase: "answers", Operation: "run", Version: 1, Condition: "enabled", Dataset: "hotpotqa", WorkflowRunID: "42", SourceRevision: strings.Repeat("d", 40), Image: "ghcr.io/markhuangai/dense-mem@sha256:" + strings.Repeat("e", 64), SeedImage: "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + strings.Repeat("f", 64), RegistryHash: strings.Repeat("a", 64), ScoringSet: scoringQuick, ReaderMode: readerSingle, DecisionProvider: "configured", MultiHop: new(true), AnswerWorkers: 4, QuestionIDs: make([]string, 100), Model: "dense-mem-testing", ContextWindowTokens: 500000, EmbeddingModel: "text-embedding-3-small", EmbeddingDimensions: 1536, DataDir: "data", OutputDir: "public", SeedDir: "seed", ModelDeadline: time.Now().Add(time.Hour)}
	for k, v := range map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_JOB": "datasets", "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1", "RUNNER_ENVIRONMENT": "github-hosted", "EVAL_TOPICS_ENABLED": "true", "EVAL_SCORING_SET": m.ScoringSet, "EVAL_READER_MODE": "single", "EVAL_MULTI_HOP": "true", "EVAL_DECISION_PROVIDER": "configured", "EVAL_IMAGE": m.Image, "EVAL_SOURCE_REVISION": m.SourceRevision} {
		t.Setenv(k, v)
	}
	file := filepath.Join(t.TempDir(), "manifest.json")
	read := func(m Manifest) error {
		m.RunID = m.DatasetRunID()
		require.NoError(t, writeJSON(file, m))
		_, err := ReadManifest(file)
		return err
	}
	roster := strings.Repeat("c", 64)
	m.HeadingPolicy = "remember.heading.v1"
	m.ExpectedHeadings = &HeadingMeasurement{Policy: m.HeadingPolicy, Digest: roster, Contract: roster, Generation: roster, Titles: 1, Vectors: 1}
	m.PreparedTopics = &TopicProof{Version: 1, Notice: strings.Repeat("a", 64), Digest: roster, Eligible: 100, Assigned: 98, Uncategorized: 2, Policy: roster}
	t.Setenv("EVAL_ROSTER_SHA256", roster)
	t.Setenv("EVAL_DATASET", m.Dataset)
	t.Setenv("EVAL_SEED_IMAGE", m.SeedImage)
	for _, route := range []string{"absent", "configured"} {
		t.Setenv("EVAL_DECISION_PROVIDER", route)
		m.DecisionProvider = route
		for _, arm := range []string{"off", "enabled"} {
			m.Condition = arm
			t.Setenv("EVAL_TOPICS_ENABLED", map[string]string{"off": "false", "enabled": "true"}[arm])
			require.NoError(t, read(m))
			bad := m
			bad.PreparedTopics = nil
			if arm == "enabled" {
				require.Error(t, read(bad))
			} else {
				require.NoError(t, read(bad))
			}
			bad = m
			bad.Condition = "probes"
			require.Error(t, read(bad))
			bad = m
			bad.ExpectedHeadings = nil
			require.Error(t, read(bad))
		}
	}
	t.Setenv("EVAL_TOPIC_ARM", "enabled")
	require.Error(t, read(m))
}

func TestTopicCoverageIncludesUncategorizedButNeverBlockedWork(t *testing.T) {
	s := topic.MaintenanceStatus{Enabled: true, DiscoveryComplete: true, CoverageComplete: true, Counts: topic.MaintenanceCounts{Eligible: 3, Organized: 2, Uncategorized: 1}}
	require.True(t, settled(s))
	for _, change := range []func(*topic.MaintenanceStatus){
		func(s *topic.MaintenanceStatus) { s.Work.WaitingPairs++ }, func(s *topic.MaintenanceStatus) { s.Work.MissingVectors++ },
		func(s *topic.MaintenanceStatus) { s.Counts.Eligible++ }, func(s *topic.MaintenanceStatus) { s.ActiveWork++ },
		func(s *topic.MaintenanceStatus) { s.Communities.Failed++ }, func(s *topic.MaintenanceStatus) { s.Equivalence.Pending++ },
		func(s *topic.MaintenanceStatus) { s.Usage.UnreconciledAttempts++ }, func(s *topic.MaintenanceStatus) { s.DiscoveryComplete = false },
	} {
		b := s
		change(&b)
		require.False(t, settled(b))
	}
	study := newTopicReport(Manifest{})
	s.Window = &topic.MaintenanceWindow{Policy: domain.TopicMaintenanceConfig{MaxConcurrency: 4}}
	require.NoError(t, study.checkPolicy(s))
	s.Window.Policy.MaxConcurrency++
	require.Error(t, study.checkPolicy(s))
}

func TestTopicWireAccountingPreservesMultiplicityAndUncertainty(t *testing.T) {
	study := newTopicReport(Manifest{})
	u := study.phase("catch_up").stage("equivalence")
	u.Logical, u.Requests, u.Input = 2, 2, 14
	u.Regenerations = 1
	b := &topicBatch{stage: u}
	study.batches["private-batch"] = b
	for i := range 2 {
		receipt := topicReceipt{Assessment: "check", Participants: []string{"source"}, Attempt: i + 1, Input: 7}
		receipt.Identity.Hash = "request"
		b.receipts = append(b.receipts, receipt)
		study.Observe(Dispatch{Operation: "private-batch", Attempt: i + 1, RequestHash: "request", Input: new(int64(7)), Cached: new(int64(2)), Regenerated: i > 0})
	}
	study.calls[opaqueReference("owned")] = "scoring"
	study.Observe(Dispatch{Correlation: "owned", Stage: "embedding", Input: new(int64(3)), CostUSD: new(0.01)})
	study.Observe(Dispatch{Correlation: "owned", Stage: "embedding", Failed: true, Timeout: true})
	study.Observe(Dispatch{Correlation: "owned", Stage: "intake_partition", Input: new(int64(8))})
	study.Observe(Dispatch{Correlation: "unknown", Stage: "embedding"})
	require.EqualValues(t, 1, study.phase("unattributed").stage("embedding").Unmatched)
	study.finish(&Report{})
	require.EqualValues(t, 2, u.Requests)
	require.EqualValues(t, 14, u.Input)
	require.EqualValues(t, 4, u.Cached)
	require.EqualValues(t, 1, u.Regenerations)
	require.Zero(t, u.Unmatched+u.Unreconciled)
	wire := study.phase("scoring").stage("embedding")
	require.EqualValues(t, 1, wire.Unknown)
	require.EqualValues(t, 1, wire.Timeouts)
	require.EqualValues(t, 1, wire.Priced)
	require.Equal(t, 0.01, *wire.CostUSD)
	require.EqualValues(t, 1, study.phase("scoring").stage("intake_partition").Partial)
	body, err := json.Marshal(study)
	require.NoError(t, err)
	require.NotContains(t, string(body), "private-batch")
}

func TestTopicRecoveryKeepsInitialScoresWithoutReader(t *testing.T) {
	m := Manifest{Condition: topicEnabled, Phase: "answers", Mode: "live", Operation: "run", RunID: "42-popqa-enabled", Dataset: "popqa", ReaderMode: readerSingle, DecisionProvider: "configured", MultiHop: new(true), OutputDir: filepath.Join(t.TempDir(), "public")}
	m.PreparedTopics = &TopicProof{Version: 1, Notice: strings.Repeat("a", 64), Eligible: 1, Assigned: 1, Digest: strings.Repeat("c", 64), Policy: strings.Repeat("d", 64)}
	q := []Question{{ID: "one"}}
	r := NewReport(m, 1, 1)
	r.Identity.CanonicalHash = strings.Repeat("c", 64)
	r.ImportedRows = 1
	r.Topics = newTopicReport(m)
	r.ServerSettings = &ServerSettings{DecisionRoute: "openai/gpt-6-luna", DecisionConfigured: new(true), MultiHop: new(true), RecallReranking: new(true)}
	require.NoError(t, r.AssignInitial(q))
	cp, err := newScoreCheckpoint(m.OutputDir, r)
	require.NoError(t, err)
	initial := r.Initial.Outcomes[0]
	initial.Status = "validated"
	initial.Sources = &InitialSources{0.5, 1, true}
	initial.Digest = initialDigest(nil, nil)
	require.NoError(t, cp.saveInitial(initial))
	drift := m
	drift.Condition = "off"
	_, _, err = RecoverScores(drift, 1, q)
	require.Error(t, err)
	require.NoError(t, os.MkdirAll(m.OutputDir, 0700))
	recovered, saved, err := RecoverScores(m, 1, q)
	require.NoError(t, err)
	require.True(t, saved)
	require.False(t, recovered.Complete)
	require.Empty(t, recovered.Scores)
	require.Equal(t, initial.Sources, recovered.Initial.Outcomes[0].Sources)
}

func TestTopicReconciliationDetectsDuplicateInsteadOfEqualCostParticipant(t *testing.T) {
	study := newTopicReport(Manifest{})
	u := study.phase("repair").stage("assignment")
	u.Requests, u.Logical, u.Input = 2, 2, 14
	b := &topicBatch{stage: u}
	study.batches["batch"] = b
	for _, id := range []string{"left", "right"} {
		receipt := topicReceipt{Assessment: id, Attempt: 1, Input: 7, Participants: []string{id}}
		receipt.Identity.Hash = id
		b.receipts = append(b.receipts, receipt)
	}
	for range 2 {
		study.Observe(Dispatch{Batch: "batch", RequestHash: "left", Assessment: "left", Attempt: 1, Input: new(int64(7)), Cached: new(int64(1))})
	}
	study.finish(&Report{})
	require.EqualValues(t, 2, u.Unmatched)
	require.EqualValues(t, 2, u.Requests)
	require.EqualValues(t, 1, u.Cached)
	require.EqualValues(t, 14, u.Input)
}

func TestProbeCredentialsProtectBothActorsAfterContextLoss(t *testing.T) {
	var console bytes.Buffer
	c := NewConsoleCapture(&console, nil, NewRunnerCredentialProtector("static-secret-canary"), "probe")
	ctx := t.Context()
	variants := []string{"static-secret-canary"}
	for _, key := range []string{"manager-key-canary-1186", "member-key-canary-1186"} {
		ctx = c.withProbeCredential(ctx, key)
		variants = append(variants, key, base64.StdEncoding.EncodeToString([]byte(key)), hex.EncodeToString([]byte(key)))
	}
	raw := strings.Join(variants, " ")
	require.NoError(t, c.Emit("terminal", map[string]string{"error": raw}))
	message := c.ProtectError(errors.New(raw))
	require.Contains(t, console.String(), "terminal")
	for _, secret := range variants {
		require.NotContains(t, message, secret)
		require.NotContains(t, console.String(), secret)
	}
}

func TestTopicReaderUsesDirectCostFromHTTP(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":2,"total_tokens":14,"prompt_tokens_details":{"cached_tokens":3},"cost_usd":0.012}}`))
	}))
	defer server.Close()
	var logs bytes.Buffer
	c := captureFixture(&logs)
	c.Topics = newTopicReport(Manifest{})
	exchange := answerExchange{client: &HTTPClient{Capture: c}, transport: AnswerTransport{URL: server.URL, Key: "synthetic", Client: server.Client(), Capture: c}}
	host := HostResult{Policy: "single"}
	_, err := exchange.complete(t.Context(), modelprovider.StructuredRequest{Model: "fixture"}, &host, 0, new(int))
	require.NoError(t, err)
	require.Len(t, host.Attempts, 1)
	c.Topics.finish(&Report{Scores: []CaseScore{{AnswerAttempts: host.Attempts}}})
	reader := c.Topics.phase("scoring").stage("reader")
	require.Equal(t, new(0.012), reader.CostUSD)
	require.EqualValues(t, 1, reader.Priced)
	require.EqualValues(t, 3, reader.Cached)
}

func TestTopicClientRequestsStaySeparateFromProviders(t *testing.T) {
	report := newTopicReport(Manifest{})
	report.finish(&Report{Initial: &InitialMeasurements{Outcomes: []InitialOutcome{
		{Transport: []TransportAttempt{{Number: 1, Failed: true, Timeout: true}, {Number: 2}}},
	}}})
	require.Equal(t, &TopicUsage{Logical: 1, Requests: 2, Failures: 1, Timeouts: 1, Retries: 1}, report.phase("scoring").stage("recall"))

	report = newTopicReport(Manifest{Condition: "probes"})
	p := probeWorkload{Native: &Native{Client: &HTTPClient{Capture: &Capture{}}}, report: report}
	p.observe(t.Context(), "replay", MemoryCall{Tool: "remember"}, nil)
	require.EqualValues(t, 1, report.phase("replay").stage("remember").Requests)
	probes := report.Probes
	probes.Idle, probes.Repair, probes.Unrelated, probes.Reused = true, true, true, true
	probes.Searches["enabled_alias"] = ProbeSearch{AliasRoute: true}
	probes.Searches["enabled_direct"] = ProbeSearch{DirectMemberVisible: true}
	require.True(t, report.probesVerified())
	report.phase("replay").stage("embedding").Requests++
	require.False(t, report.probesVerified())
}

func TestTopicProbeHTTPContracts(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ui/api/topics/records/{id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"id":"atlas","edit_version":7,"version":4,"definition":{"key":"atlas-storage","description":"old"}}}`))
	})
	mux.HandleFunc("POST /ui/api/topics/edits", func(w http.ResponseWriter, r *http.Request) {
		var body topic.SaveEditsInput
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Edits) != 1 {
			http.Error(w, "invalid edit", 400)
			return
		}
		edit := body.Edits[0]
		if edit.RecordID != "atlas" || edit.ExpectedVersion != 7 || edit.Definition == nil || edit.Definition.Key != "atlas-storage" || !strings.Contains(edit.Definition.Description, "PostgreSQL") {
			http.Error(w, "unexpected material edit", 400)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"records":[{"id":"atlas","version":8}]}}`))
	})
	mux.HandleFunc("POST /mcp", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Params struct{ Arguments map[string]any }
		}
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			http.Error(w, "invalid RPC", 400)
			return
		}
		if request.Params.Arguments["topic_ids"] != nil {
			_, _ = w.Write([]byte(`{"result":{"isError":true,"structuredContent":{"reason_code":"topic_unavailable"}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"result":{"structuredContent":{"results":[{"evidence_id":"a"},{"evidence_id":"b"}]}}}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client := &HTTPClient{BaseURL: server.URL, Client: server.Client(), APIKey: "fixture", Capture: &Capture{}}
	report := newTopicReport(Manifest{Condition: "probes"})
	p := probeWorkload{Native: &Native{Client: client}, report: report, definition: "wrong"}
	require.ErrorContains(t, p.editMemberTopic(t.Context()), "unavailable")
	p.definition = "atlas"
	require.NoError(t, p.editMemberTopic(t.Context()))
	for _, c := range judged.OntologyOrganizationCohort() {
		if c.ID == "paraphrases" {
			p.test = c
		}
	}
	require.Len(t, p.test.Sources, 2)
	p.ids = map[string]string{"a": p.test.Sources[0].ID, "b": p.test.Sources[1].ID}
	require.NoError(t, p.searches(t.Context(), "off"))
	require.Contains(t, report.Probes.Searches, "off_direct")
	require.False(t, report.Probes.Searches["off_direct"].Available)
	require.Equal(t, new(1), report.Probes.Searches["off_paraphrases"].Repeated)
	report.calls[opaqueReference("matched")] = "enabled_alias"
	packet := []byte(`{"Query":"atlasvault","OrganizationEnabled":true,"Organization":[{"SourceID":"a"}]}`)
	report.ObserveRanking("other", packet)
	require.False(t, report.Probes.Searches["enabled_alias"].AliasRoute)
	report.ObserveRanking("matched", packet)
	require.True(t, report.Probes.Searches["enabled_alias"].AliasRoute)
}

func TestTopicSerialEquivalenceReceipts(t *testing.T) {
	for _, ambiguous := range []bool{false, true} {
		report := newTopicReport(Manifest{})
		u := report.phase("catch_up").stage("equivalence")
		u.Requests = 2
		b := &topicBatch{stage: u}
		report.batches["batch"] = b
		for i, id := range []string{"first", "second"} {
			r := topicReceipt{Assessment: id, Attempt: 1, Participants: []string{"source"}, Input: 7, Output: int64(i + 1)}
			r.Identity.Hash = "same"
			b.receipts = append(b.receipts, r)
		}
		if ambiguous {
			other := b.receipts[0]
			other.Assessment, other.Participants = "third", []string{"other"}
			b.receipts = append(b.receipts, other)
			u.Requests++
		}
		for i := range 2 {
			report.Observe(Dispatch{Stage: "evidence_equivalence", Operation: "batch", Attempt: 1, RequestHash: "same", Input: new(int64(7)), Output: new(int64(i + 1)), Cached: new(int64(2)), CostUSD: new(0.01)})
		}
		report.finish(&Report{})
		if ambiguous {
			require.Positive(t, u.Unmatched)
			require.Zero(t, u.Priced)
			continue
		}
		require.Zero(t, u.Unmatched+u.Unreconciled)
		require.EqualValues(t, 2, u.Requests)
		require.EqualValues(t, 4, u.Cached)
		require.EqualValues(t, 2, u.Priced)
		require.Equal(t, new(0.02), u.CostUSD)
	}
}

func TestTopicProbePersistsCaptureFailure(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	for _, reason := range []string{"runtime_log_collection_failed", "chunk_hash_mismatch"} {
		m := Manifest{Condition: "probes", OutputDir: t.TempDir()}
		c := NewConsoleCapture(&bytes.Buffer{}, nil, NewRunnerCredentialProtector("synthetic-control"), "fixture")
		// Fail the first control call before any model or database access.
		n := &Native{DB: &sql.DB{}, ControlURL: server.URL, Client: &HTTPClient{Client: server.Client(), Capture: c},
			StopRuntime: func(context.Context, bool) error { return nil },
			RuntimeLogs: func(context.Context) error {
				if reason == "chunk_hash_mismatch" {
					c.RecordRuntimeLogFailure(CaptureFailure{Kind: "ai_exchange_payload", Reason: reason})
				}
				return errors.New("fixture log failure")
			}}
		require.Error(t, n.RunTopicProbes(t.Context(), m))
		raw, err := os.ReadFile(filepath.Join(m.OutputDir, "scores.json"))
		require.NoError(t, err)
		var report Report
		require.NoError(t, json.Unmarshal(raw, &report))
		require.False(t, report.Complete)
		require.False(t, report.CaptureComplete)
		require.NotNil(t, report.CaptureFailure)
		require.Equal(t, reason, report.CaptureFailure.Reason)
		require.Equal(t, "log capture", report.CaptureFailure.Phase)
	}
}

func TestTopicReaderSkippedBeforeDispatch(t *testing.T) {
	report := newTopicReport(Manifest{})
	report.finish(&Report{Scores: []CaseScore{
		{QuestionID: "failed-initial-recall"},
		{QuestionID: "failed-reader", AnswerAttempts: []ProviderAttempt{{Error: "failed", UsageState: "unavailable"}}},
	}})
	require.Equal(t, &TopicUsage{Logical: 2, Skipped: 1, Requests: 1, Failures: 1, Unknown: 1}, report.phase("scoring").stage("reader"))
}

func TestTopicDrainAfterInterrupt(t *testing.T) {
	for _, stuck := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			paused, disabled := false, false
			transport := importStatusTransport(func(req *http.Request) (*http.Response, error) {
				require.NoError(t, req.Context().Err())
				var status topic.MaintenanceStatus
				switch req.Method + " " + req.URL.Path {
				case "POST /control/api/topic-maintenance/pause":
					time.Sleep(100 * time.Millisecond) // Offset polling from the deadline in virtual time.
					paused = true
				case "GET /control/api/topic-maintenance/status":
					require.True(t, paused)
					require.Less(t, time.Since(start), 7*time.Minute)
					status.Paused, status.Enabled = true, !disabled
					if time.Since(start) < 5*time.Minute {
						status.ActiveWork = 1
					} else if stuck || time.Since(start) < 5*time.Minute+30*time.Second {
						status.Usage.UnreconciledAttempts = 1
					}
				case "PATCH /control/api/config/topic-maintenance":
					body, err := io.ReadAll(req.Body)
					require.NoError(t, err)
					require.Contains(t, string(body), `"key":"TOPIC_MAINTENANCE_ENABLED","value":"false"`)
					disabled = true
				default:
					t.Fatalf("unexpected control request %s %s", req.Method, req.URL.Path)
				}
				data, err := json.Marshal(map[string]any{"data": status})
				require.NoError(t, err)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(data))}, nil
			})
			n := Native{ControlURL: "https://fixture", Client: &HTTPClient{Client: &http.Client{Transport: transport}}}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			err := n.drainTopics(ctx, Manifest{})
			if stuck {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.False(t, disabled)
				require.Equal(t, 6*time.Minute, time.Since(start))
				return
			}
			require.NoError(t, err)
			require.True(t, disabled)
			require.GreaterOrEqual(t, time.Since(start), 5*time.Minute+30*time.Second)
			require.Less(t, time.Since(start), 6*time.Minute)
		})
	}
}

func TestTopicCaptureRequiredAcrossResume(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "public")
	require.NoError(t, os.Mkdir(dir, 0700))
	empty := newTopicReport(Manifest{})
	require.NoError(t, empty.verifyPriorCapture(dir)) // Interrupted before the first batch.
	makeReport := func(phase string, matched bool) *TopicReport {
		r := newTopicReport(Manifest{})
		r.batches["batch"] = &topicBatch{stage: r.phase(phase).stage("assignment"), ledgerHash: bytesHash([]byte("ledger")), receipts: []topicReceipt{{matched: matched}}}
		return r
	}
	prior := makeReport("prior", false)
	truncated := makeReport("catch_up", false)
	// Rotation can remove an entire earlier exchange while the tail is intact.
	batch := truncated.batches["batch"]
	batch.receipts = append(batch.receipts, topicReceipt{matched: true})
	require.ErrorContains(t, truncated.VerifyPreparationCapture(dir), "incomplete Topic exchange capture")
	require.NoFileExists(t, topicCaptureFile(dir))
	require.EqualValues(t, 1, batch.stage.Unmatched)
	require.Error(t, prior.verifyPriorCapture(dir))
	completed := makeReport("catch_up", true)
	phase := completed.phase("catch_up")
	phase.measure(2000, 0)
	phase.Items = 5 // Finalized batch count replaces the last progress sample.
	require.NoError(t, completed.VerifyPreparationCapture(dir))
	var usage map[string]TopicPhase
	require.NoError(t, readJSON(filepath.Join(dir, "topic-usage.json"), &usage))
	require.Equal(t, new(2.5), usage["catch_up"].PerSecond)
	require.Error(t, empty.verifyPriorCapture(dir)) // A stale restore lost the captured batch.
	require.NoError(t, prior.verifyPriorCapture(dir))
	require.NoError(t, prior.VerifyPreparationCapture(dir))
	changed := makeReport("prior", false)
	changed.batches["batch"].ledgerHash = bytesHash([]byte("different"))
	require.Error(t, changed.verifyPriorCapture(dir))
	require.NoError(t, writeJSON(topicCaptureFile(dir), nil))
	require.Error(t, empty.verifyPriorCapture(dir))
	require.NoError(t, writeJSON(topicCaptureFile(dir), map[string]string{}))
	require.NoError(t, empty.verifyPriorCapture(dir))
}

func TestTopicFailureDiagnostics(t *testing.T) {
	const secret = "private-test-token-123456789"
	var logs bytes.Buffer
	n := Native{Scope: Scope{TeamID: "scope-A"}, Client: &HTTPClient{Capture: NewConsoleCapture(&logs, nil, NewRunnerCredentialProtector(secret), "job")}}
	m := Manifest{RunID: "job", SeedBuildID: "build-43", Dataset: "hotpotqa"}
	report := newTopicReport(m)
	report.State.Counts.Eligible = 50
	failure := &topicWorkBlocked{work: topic.WorkItem{TeamID: "scope-A", RunID: "maintenance-run", BatchID: "blocked-batch", Stage: "community", Attempts: new(2), Reason: "timeout " + secret}}
	require.NoError(t, n.logTopicBlock(t.Context(), m, report, "catch_up", time.Now(), failure))
	for _, field := range []string{"topic_preparation_blocked", "build-43", "hotpotqa", "scope-A", "elapsed_ms", "eligible", "maintenance-run", "blocked-batch", "attempts", "request_id", "timeout", "pause and drain"} {
		require.Contains(t, logs.String(), field)
	}
	require.NotContains(t, logs.String(), secret)
	require.Contains(t, logs.String(), `"request_id":null`)
	require.Contains(t, logs.String(), `"request_id_omission":"no_scoped_batch"`)
	logs.Reset()
	failure.work.TeamID = "scope-B"
	require.NoError(t, n.logTopicBlock(t.Context(), m, report, "catch_up", time.Now(), failure))
	require.NotContains(t, logs.String(), "blocked-batch")
	require.NotContains(t, logs.String(), "scope-B")
	require.Contains(t, logs.String(), `"request_id_omission":"no_scoped_batch"`)
}

func TestPreparedNoticeDriftBeforeAndAfterScoring(t *testing.T) {
	dir := t.TempDir()
	m := Manifest{SeedDir: dir, PreparedTopics: &TopicProof{Notice: bytesHash([]byte("original"))}}
	n := new(Native)
	for _, enabled := range []bool{false, true} {
		for _, content := range []string{"", "changed"} {
			if content != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "NOTICE.md"), []byte(content), 0600))
			}
			require.ErrorContains(t, n.verifyTopicProof(t.Context(), m, NativeObservation{}, enabled), "notice missing or changed")
			if content != "" {
				require.NoError(t, os.Remove(filepath.Join(dir, "NOTICE.md")))
			}
		}
	}
}
