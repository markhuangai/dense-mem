package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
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
	"github.com/markhuangai/dense-mem/internal/config"
	embedprovider "github.com/markhuangai/dense-mem/internal/embedding"
	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/topics"
	"github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
)

type topicDiagnosticSink struct{}

func (topicDiagnosticSink) WriteLog(context.Context, observability.LogRecord) error { return nil }

func TestPackedTopicFailureCapture(t *testing.T) {
	const secret = "fixture-credential-123456789"
	var logs, output bytes.Buffer
	protector := evalharness.NewRunnerCredentialProtector(secret)
	logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &logs).ContextSlog()
	diagnostics := topics.MaintenanceDiagnostics(topicDiagnosticSink{}, protector, logger)
	recorder := diagnostics.NewRecorder()
	request := []byte(`{"content":"` + strings.Repeat("evidence ", 1000) + secret + `"}`)
	recorder.RecordProviderExchange(t.Context(), modelprovider.ProviderExchange{
		Component: "organizer", Model: "fixture", StatusCode: 200, CaptureState: "captured",
		RequestBody: request, ResponseBody: []byte(`{"result":"invalid"}`),
	})
	claim := contract.MaintenanceClaim{ID: uuid.NewString(), TeamID: uuid.NewString(), RunID: uuid.NewString(), Kind: "assignment"}
	require.NoError(t, diagnostics.RecordFailure(t.Context(), claim, contract.OrganizationResult{FailureCode: "provider_response_invalid"}, recorder.Snapshot()))
	require.NotContains(t, logs.String(), secret)
	require.Contains(t, logs.String(), observability.CredentialProtectionRedacted)
	var first struct {
		Message string                            `json:"msg"`
		Chunk   observability.DiagnosticBodyChunk `json:"payload_chunk"`
	}
	require.NoError(t, json.NewDecoder(bytes.NewReader(logs.Bytes())).Decode(&first))
	require.Equal(t, "topic_failure_payload", first.Message)
	require.Greater(t, len(first.Chunk.Body), 2048)
	require.Equal(t, 1, first.Chunk.Count)
	single, _, _ := bytes.Cut(logs.Bytes(), []byte("\n"))

	// A paused batch can span multiple packed chunks in the same log.
	start := logs.Len()
	paused := diagnostics.NewRecorder()
	paused.RecordProviderExchange(t.Context(), modelprovider.ProviderExchange{
		RequestBody:  []byte(`{"content":"` + strings.Repeat("evidence ", 3000) + secret + `"}`),
		ResponseBody: []byte("{}"), CaptureState: "captured",
	})
	require.NoError(t, diagnostics.RecordFailure(t.Context(), claim, contract.OrganizationResult{FailureCode: "maintenance_paused"}, paused.Snapshot()))
	require.NotContains(t, logs.String(), secret)
	part, rest, ok := bytes.Cut(logs.Bytes()[start:], []byte("\n"))
	require.True(t, ok)
	var multi map[string]any
	require.NoError(t, json.Unmarshal(part, &multi))
	require.Greater(t, multi["payload_chunk"].(map[string]any)["count"].(float64), 1.0)
	capture := evalharness.NewConsoleCapture(&output, nil, protector, "fixture")
	capture.Topics = &evalharness.TopicReport{Phases: map[string]*evalharness.TopicPhase{}}
	usage := map[string]evalharness.UsageTotals{}
	require.NoError(t, logReader(t.Context(), bytes.NewReader(logs.Bytes()), capture, usage))
	require.Empty(t, usage, "failure diagnostics must not count as additional provider calls")
	dir := filepath.Join(t.TempDir(), "public")
	require.NoError(t, os.Mkdir(dir, 0700))
	require.NoError(t, capture.Topics.VerifyPreparationCapture(dir))
	require.FileExists(t, filepath.Join(dir, "topic-usage.json"))
	require.FileExists(t, filepath.Join(filepath.Dir(dir), "topic-capture.json"))

	// Cut the real record inside the body, after the console's event name.
	cut := bytes.Index(single, []byte("evidence "))
	require.Positive(t, cut)
	truncated := evalharness.NewConsoleCapture(io.Discard, nil, protector, "fixture")
	require.ErrorContains(t, logReader(t.Context(), bytes.NewReader(single[:cut+1]), truncated, usage), "invalid_payload_chunk")
	var warnings bytes.Buffer
	warningCapture := evalharness.NewConsoleCapture(&warnings, nil, protector, "fixture")
	warning := "Docker warning mentioning topic_failure_payload\n" + `{"detail":{"msg":"topic_failure_payload"},"msg":"other","data":`
	warning += "\n" + `{"level":"INFO","msg":"topic_seed_generation_rate","target_rpm":200,"http_429":1}`
	require.NoError(t, logReader(t.Context(), strings.NewReader(warning), warningCapture, usage))
	events := runtimeCaptureEvents(t, warnings.Bytes())
	require.Len(t, events, 3)
	require.Equal(t, "runtime_log", events[2].Kind)
	require.Contains(t, string(events[2].Payload), "topic_seed_generation_rate")
	for _, event := range events[:2] {
		require.Equal(t, "runtime_log", event.Kind)
		require.Contains(t, string(event.Payload), "topic_failure_payload")
	}

	checkRejected := func(event map[string]any, tail []byte, reason string) {
		t.Helper()
		var damaged bytes.Buffer
		require.NoError(t, json.NewEncoder(&damaged).Encode(event))
		damaged.Write(tail)
		c := evalharness.NewConsoleCapture(io.Discard, nil, protector, "fixture")
		require.ErrorContains(t, logReader(t.Context(), &damaged, c, usage), reason)
	}
	// The last part still carries the correct size. Checking only it would pass.
	multi["payload_chunk"].(map[string]any)["original_bytes"] = 1
	checkRejected(multi, rest, "chunk_length_mismatch")
	for _, tc := range []struct {
		field  string
		value  any
		reason string
	}{
		{"payload_chunk", nil, "invalid_payload_chunk"},
		{"payload_chunk", json.RawMessage("null"), "invalid_payload_chunk"},
		{"payload_chunk", observability.CredentialProtectionRedacted, "invalid_payload_chunk"},
		{"original_bytes", "invalid", "invalid_payload_chunk"},
		{"original_bytes", nil, "invalid_payload_chunk"},
		{"original_bytes", -1, "invalid_payload_chunk"},
		{"original_bytes", 1, "chunk_length_mismatch"},
		{"index", nil, "invalid_payload_chunk"},
		{"body", nil, "invalid_payload_chunk"},
		{"body", "x" + first.Chunk.Body[1:], "chunk_hash_mismatch"},
		{"count", 2, "missing_chunks"},
		{"body", strings.Repeat("x", observability.MaxOperationMetadataBytes+1), "inconsistent_chunks"},
		{"msg", "ai_exchange_payload", "inconsistent_chunks"},
	} {
		var event map[string]any
		require.NoError(t, json.Unmarshal(single, &event))
		fields := event["payload_chunk"].(map[string]any)
		if tc.field == "payload_chunk" || tc.field == "msg" {
			fields = event
		}
		if tc.value == nil {
			delete(fields, tc.field)
		} else {
			fields[tc.field] = tc.value
		}
		checkRejected(event, nil, tc.reason)
	}
}

func TestRuntimeLogCollectorProviderUsageFieldReceipts(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		want        string
	}{
		{"null_and_missing", `"usage":{"prompt_tokens":null,"completion_tokens":null,"total_tokens":0},`,
			`{"attempts":1,"available":0,"unavailable":0,"partial":1,"reported_input_tokens":0,"reported_output_tokens":0,"reported_total_tokens":0}`},
		{"no_usage", "",
			`{"attempts":1,"available":0,"unavailable":1,"partial":0,"reported_input_tokens":0,"reported_output_tokens":0,"reported_total_tokens":0}`},
		{"missing_output", `"usage":{"prompt_tokens":7,"total_tokens":7},`,
			`{"attempts":1,"available":0,"unavailable":0,"partial":1,"reported_input_tokens":7,"reported_output_tokens":0,"reported_total_tokens":7}`},
		{"explicit_zero_output", `"usage":{"prompt_tokens":7,"completion_tokens":0,"total_tokens":7},`,
			`{"attempts":1,"available":1,"unavailable":0,"partial":0,"reported_input_tokens":7,"reported_output_tokens":0,"reported_total_tokens":7}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var source, console bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&source, &slog.HandlerOptions{Level: slog.LevelDebug}))
			protector := evalharness.NewRunnerCredentialProtector()
			capture := evalharness.NewConsoleCapture(&console, nil, protector, "fixture-run")
			exchange, correlation := uuid.NewString(), uuid.NewString()
			for _, wire := range []struct{ direction, body string }{
				{"request", `{"model":"text-embedding-3-small","dimensions":1536,"input":["test fixture query"]}`},
				{"response", `{"object":"list","model":"text-embedding-3-small",` + tc.usage +
					`"data":[{"object":"embedding","index":0,"embedding":[` + strings.Repeat("0.01,", 1535) + `0.01]}]}`},
			} {
				observability.LogDiagnosticBody(t.Context(), logger, protector, "ai_exchange_payload", []byte(wire.body), maxReplayPacket,
					slog.String("direction", wire.direction), slog.String("exchange_id", exchange), slog.String("correlation_id", correlation))
			}
			ctx := context.WithValue(t.Context(), searchLogKey{}, &searchLogs{answers: true})
			got := map[string]evalharness.UsageTotals{}
			require.NoError(t, logReader(ctx, &source, capture, got))
			require.Len(t, got, 1)
			encoded, err := json.Marshal(got["embedding"])
			require.NoError(t, err)
			require.Equal(t, tc.want, string(encoded))
		})
	}
}

func TestTopicDecisionUsageCountsOnlyDispatches(t *testing.T) {
	var logs, out bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	protector := evalharness.NewRunnerCredentialProtector("private-key-canary")
	capture := evalharness.NewConsoleCapture(&out, nil, protector, "test")
	capture.Topics = &evalharness.TopicReport{Phases: map[string]*evalharness.TopicPhase{}}
	ctx := context.WithValue(t.Context(), searchLogKey{}, &searchLogs{answers: true})
	correlation := uuid.NewString()
	bindTopicTestCall(capture, correlation)
	for i, a := range []int{1, 1, 1, 2} {
		attrs := []slog.Attr{slog.String("correlation_id", correlation), slog.String("operation_id", "fixture-op"), slog.String("workload", "topic_assignment"), slog.Int("attempt", a), slog.Int("batch", 1)}
		observability.LogDiagnosticBody(ctx, logger, protector, "decision.exchange.payload", []byte(`{"request":"test"}`), maxReplayPacket, append(attrs, slog.String("direction", "request"))...)
		if i == 0 {
			observability.LogDiagnosticBody(ctx, logger, protector, "decision.exchange.payload", []byte("{}"), maxReplayPacket, append(attrs, slog.String("direction", "response"))...)
			logger.LogAttrs(ctx, slog.LevelInfo, "decision.exchange.completed", append(attrs, slog.Any("diagnostics", map[string]int{"queue_ms": 14}))...)
			continue
		}
		observability.LogDiagnosticBody(ctx, logger, protector, "decision.exchange.payload", []byte(`{"usage":{"input_tokens":11,"output_tokens":4,"input_tokens_details":{"cached_tokens":2}},"private":"private-key-canary"}`), maxReplayPacket, append(attrs, slog.String("direction", "response"))...)
		logger.LogAttrs(ctx, slog.LevelInfo, "decision.exchange.completed", append(attrs, slog.Int("status", 200), slog.Any("diagnostics", map[string]int{"http_ms": 0}))...)
	}
	logger.Info("decision.exchange.completed", "operation_id", "not-sent", "workload", "topic_assignment", "diagnostics", map[string]int{"queue_ms": 14})
	require.NoError(t, logReader(ctx, &logs, capture, map[string]evalharness.UsageTotals{}))
	u := capture.Topics.Phases["scoring"].Stages["foreground_assignment"]
	require.EqualValues(t, 3, u.Requests)
	require.EqualValues(t, 33, u.Input)
	require.Zero(t, u.Unmatched)
	require.EqualValues(t, 6, u.Cached)
	require.EqualValues(t, 1, u.Regenerations)
	require.NotContains(t, out.String(), "private-key-canary")
	require.Nil(t, reportedUsage([]byte(`{"usage":{"prompt_tokens":8}}`)).Cached)
	require.Equal(t, new(int64(0)), reportedUsage([]byte(`{"usage":{"prompt_tokens":8,"prompt_tokens_details":{"cached_tokens":0}}}`)).Cached)
}

func bindTopicTestCall(c *evalharness.Capture, correlation string) {
	c.Topics.BindScoringCalls(&evalharness.InitialMeasurements{Outcomes: []evalharness.InitialOutcome{
		{Transport: []evalharness.TransportAttempt{{Correlation: hashBytes([]byte(correlation))}}},
	}})
}

func TestAmbiguousTopicDecisionBodiesAreExplicit(t *testing.T) {
	var logs, out bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	protector := evalharness.NewRunnerCredentialProtector()
	capture := evalharness.NewConsoleCapture(&out, nil, protector, "test")
	capture.Topics = &evalharness.TopicReport{Phases: map[string]*evalharness.TopicPhase{}}
	ctx := context.WithValue(t.Context(), searchLogKey{}, &searchLogs{answers: true})
	correlation := uuid.NewString()
	bindTopicTestCall(capture, correlation)
	attrs := []slog.Attr{slog.String("operation_id", "shared-id"), slog.String("correlation_id", correlation), slog.String("workload", "topic_assignment"), slog.Int("batch", 1), slog.Int("attempt", 1)}
	for range 2 {
		observability.LogDiagnosticBody(ctx, logger, protector, "decision.exchange.payload", []byte(`{"usage":{"input_tokens":99,"output_tokens":1,"cost_usd":8}}`), maxReplayPacket, append(attrs, slog.String("direction", "response"))...)
	}
	logger.LogAttrs(ctx, slog.LevelInfo, "decision.exchange.completed", append(attrs, slog.Int("status", 200), slog.Any("diagnostics", map[string]int{"http_ms": 1}), slog.Any("usage", map[string]int{"input_tokens": 7, "output_tokens": 1}))...)
	require.NoError(t, logReader(ctx, &logs, capture, map[string]evalharness.UsageTotals{}))
	u := capture.Topics.Phases["scoring"].Stages["foreground_assignment"]
	require.EqualValues(t, 1, u.Requests)
	require.EqualValues(t, 1, u.Unmatched)
	require.EqualValues(t, 7, u.Input)
	require.Nil(t, u.CostUSD)
	require.EqualValues(t, 1, capture.Topics.Phases["unattributed"].Stages["decision"].Unmatched)
}

func TestTopicEmbeddingRetryProtectedConsole(t *testing.T) {
	const secret = "fixture-private-1186-test-key"
	encoded := base64.StdEncoding.EncodeToString([]byte(secret))
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(503)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": "capacity " + secret + " " + encoded}})
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0,0]},{"index":1,"embedding":[0,1,0]}]}`))
	}))
	defer server.Close()
	var logs, output bytes.Buffer
	correlation, team, profile := uuid.NewString(), uuid.NewString(), uuid.NewString()
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})).With("correlation_id", correlation, "team_id", team, "profile_id", profile)
	protector := evalharness.NewRunnerCredentialProtector(secret)
	httpClient := observability.DiagnosticHTTPClient(server.Client(), logger, protector)
	provider := embedprovider.NewOpenAIEmbeddingProvider(&config.Config{AIAPIURL: server.URL, AIAPIKey: secret, AIEmbeddingModel: "fixture-embedding", AIEmbeddingDimensions: 3, AIEmbeddingMaxBatchItems: 2, AIEmbeddingTimeoutSeconds: 5}, httpClient)
	vectors, _, err := embedprovider.NewRetryEmbeddingProviderWithKey(provider, nil, secret).EmbedBatch(t.Context(), []string{"one", "two"})
	require.NoError(t, err)
	require.Len(t, vectors, 2)
	require.EqualValues(t, 2, calls.Load())
	capture := evalharness.NewConsoleCapture(&output, nil, protector, "fixture-run")
	capture.Topics = &evalharness.TopicReport{Phases: map[string]*evalharness.TopicPhase{}}
	bindTopicTestCall(capture, correlation)
	require.NoError(t, logReader(t.Context(), &logs, capture, map[string]evalharness.UsageTotals{}))
	u := capture.Topics.Phases["scoring"].Stages["embedding"]
	require.EqualValues(t, 2, u.Logical)
	require.EqualValues(t, 2, u.Requests)
	require.EqualValues(t, 1, u.Retries)
	require.EqualValues(t, 1, u.Failures)
	require.EqualValues(t, 2, u.Unknown)
	for _, value := range []string{team, profile, correlation, "fixture-embedding", "capacity", "503", "200", "topic_embedding_dispatch", `"missing_usage":true`, `"retry":true`, `"failed":false`, `"failed":true`, observability.CredentialProtectionRedacted} {
		require.Contains(t, output.String(), value)
	}
	require.NotContains(t, output.String(), secret)
	require.NotContains(t, output.String(), encoded)
}

func TestTopicDecisionContinuationCountsGroupsOnce(t *testing.T) {
	var logs, out bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	protector := evalharness.NewRunnerCredentialProtector("fixture-private-1186-test-key")
	capture := evalharness.NewConsoleCapture(&out, nil, protector, "test")
	capture.Topics = &evalharness.TopicReport{Phases: map[string]*evalharness.TopicPhase{}}
	correlation := uuid.NewString()
	bindTopicTestCall(capture, correlation)
	for batch := 1; batch <= 2; batch++ {
		attrs := []slog.Attr{slog.String("correlation_id", correlation), slog.String("operation_id", "fixture-op"), slog.String("workload", "recall_reranking"), slog.Int("attempt", 1), slog.Int("batch", batch), slog.Int("group_count", 5)}
		for _, direction := range []string{"request", "response"} {
			observability.LogDiagnosticBody(t.Context(), logger, protector, "decision.exchange.payload", []byte("{}"), maxReplayPacket, append(attrs, slog.String("direction", direction))...)
		}
		logger.LogAttrs(t.Context(), slog.LevelInfo, "decision.exchange.completed", append(attrs, slog.Int("status", 200), slog.Any("diagnostics", map[string]int{"http_ms": 1}))...)
	}
	require.NoError(t, logReader(context.WithValue(t.Context(), searchLogKey{}, &searchLogs{answers: true}), &logs, capture, map[string]evalharness.UsageTotals{}))
	u := capture.Topics.Phases["scoring"].Stages["recall_reranking"]
	require.EqualValues(t, 5, u.Logical)
	require.EqualValues(t, 2, u.Requests)
	require.Zero(t, u.UnknownBatches)
}

func TestTopicEmbeddingLocalDeadline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer server.Close()
	var logs bytes.Buffer
	correlation := uuid.NewString()
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})).With("correlation_id", correlation)
	const key = "fixture-private-1186-test-key"
	protector := evalharness.NewRunnerCredentialProtector(key)
	client := observability.DiagnosticHTTPClient(server.Client(), logger, protector)
	deadline, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	provider := embedprovider.NewOpenAIEmbeddingProvider(&config.Config{AIAPIURL: server.URL, AIAPIKey: key, AIEmbeddingModel: "fixture-embedding", AIEmbeddingDimensions: 3, AIEmbeddingMaxBatchItems: 2, AIEmbeddingTimeoutSeconds: 5}, client)
	_, _, err := provider.EmbedBatch(deadline, []string{"one"})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	for _, missing := range []bool{false, true} {
		var input, out bytes.Buffer
		for _, line := range strings.SplitAfter(logs.String(), "\n") {
			if !missing || !strings.Contains(line, `"direction":"transport_error"`) {
				input.WriteString(line)
			}
		}
		capture := evalharness.NewConsoleCapture(&out, nil, protector, "test")
		capture.Topics = &evalharness.TopicReport{Phases: map[string]*evalharness.TopicPhase{}}
		bindTopicTestCall(capture, correlation)
		require.NoError(t, logReader(t.Context(), &input, capture, map[string]evalharness.UsageTotals{}))
		u := capture.Topics.Phases["scoring"].Stages["embedding"]
		require.EqualValues(t, 1, u.Failures)
		require.EqualValues(t, 1, u.Requests)
		require.EqualValues(t, 1, u.Timeouts+u.UnknownTimeouts)
		require.Equal(t, missing, u.UnknownTimeouts == 1, "synthetic diagnostic log: %s", logs.String())
	}
}

func TestLiveDecisionRoutesIncludeFollowups(t *testing.T) {
	for _, tc := range []struct {
		setting, reason, route string
		mismatch               bool
	}{
		{"configured", "provider_enabled", "decision", false},
		{"configured", "task_disabled", "decision", true},
		{"configured", "provider_enabled", "generation", true},
		{"absent", "provider_absent", "generation", false},
		{"absent", "provider_enabled", "generation", true},
		{"absent", "provider_absent", "decision", true},
	} {
		ctx := context.WithValue(t.Context(), searchLogKey{}, &searchLogs{answers: true, decisionProvider: tc.setting})
		c := evalharness.NewConsoleCapture(io.Discard, nil, evalharness.NewRunnerCredentialProtector(), "route")
		first := "provider_enabled"
		if tc.setting == "absent" {
			first = "provider_absent"
		}
		lines := `{"msg":"recall_decision_route","correlation_id":"initial","reason":"` + first + `"}
{"msg":"recall_decision_route","correlation_id":"followup","reason":"` + tc.reason + `"}
{"msg":"recall_hop_assessment_attempt","correlation_id":"followup","operation_id":"op","exchange_id":"ex","attempt":1,"lookup":1,"route":"` + tc.route + `","outcome":"failed"}
`
		err := logReader(ctx, strings.NewReader(lines), c, map[string]evalharness.UsageTotals{})
		if tc.mismatch {
			require.ErrorContains(t, err, "route differs")
		} else {
			require.NoError(t, err)
		}
	}
}
