package topics

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/embedding"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/operations"
	decisionprovider "github.com/markhuangai/dense-mem/internal/provider/decision"
	"github.com/markhuangai/dense-mem/internal/provider/structured"
	"github.com/markhuangai/dense-mem/internal/service/semanticwrite"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	"github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTopicEmbeddingBackfillDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		status int
		stall  bool
	}{{200, false}, {401, false}, {403, false}, {429, false}, {501, false}, {503, false}, {401, true}} {
		status, stall := tc.status, tc.stall
		name := fmt.Sprintf("interrupted HTTP %d", status)
		if stall {
			name = "401 headers followed by a stalled body"
		}
		t.Run(name, func(t *testing.T) {
			const key = "synthetic-provider-key"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if stall {
					_, _ = io.Copy(io.Discard, r.Body)
					w.WriteHeader(status)
					w.(http.Flusher).Flush()
					select {
					case <-r.Context().Done():
					case <-time.After(5 * time.Second):
					}
					return
				}
				w.Header().Set("Content-Length", "100")
				w.Header().Set("Retry-After", "180")
				w.WriteHeader(status)
				if status == 429 {
					_, _ = io.WriteString(w, `{"error":{"code":"insufficient_quota"}}`)
				} else {
					_, _ = io.WriteString(w, "{")
				}
			}))
			defer server.Close()
			check := func(client string, err error) {
				t.Helper()
				failure := workFailure(err)
				require.Equal(t, status == 200 || status == 503, failure.Transient, "%s: %+v", client, failure)
				if status == 503 {
					require.Equal(t, 3*time.Minute, failure.RetryAfter, client)
				}
			}
			protector := observability.NewCredentialProtector("decision-test-key")
			logger := observability.NewConsoleWithProtector(observability.LevelTrace, protector, io.Discard)
			provider, err := decisionprovider.New(config.DecisionProviderConfig{Provider: "openai", APIURL: server.URL, APIKey: "decision-test-key", Model: "fixture", MaxInputTokens: 1024, MaxQuestionInputTokens: 1024, TimeoutSeconds: 1, MaxConcurrency: 1}, "cl100k_base", server.Client(), logger, protector, nil)
			require.NoError(t, err)
			_, err = provider.Decide(t.Context(), modelprovider.DecisionRequest{Workload: "fixture", OperationID: uuid.NewString(), SettingsVersion: "revision", Groups: []modelprovider.DecisionGroup{{ID: "first", Reference: "first", Input: "stone", Questions: []modelprovider.DecisionQuestion{{Name: "first", Type: modelprovider.DecisionPredicate, Instructions: "Are these facts equivalent?"}}}}})
			require.Error(t, err)
			check("decision", err)
			cfg := &config.Config{AIVerifierAPIURL: server.URL, AIVerifierAPIKey: key, AIVerifierModel: "structured-fixture"}
			structuredClient := structured.NewOpenAI(cfg, server.Client())
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			_, err = structuredClient.Complete(ctx, modelprovider.StructuredRequest{Model: cfg.AIVerifierModel, SchemaName: "fixture", Schema: map[string]any{"type": "object"}, Messages: []modelprovider.Message{{Role: "user", Content: "fixture"}}})
			require.Error(t, err)
			check("structured", err)
			vectorClient := embedding.NewOpenAIEmbeddingProvider(&config.Config{AIAPIURL: server.URL, AIAPIKey: key, AIEmbeddingModel: "fixture", AIEmbeddingDimensions: 3, AIEmbeddingTimeoutSeconds: 5}, server.Client())
			if stall {
				executor := semanticwrite.NewProviderExecutor(embedding.NewRetryEmbeddingProviderWithKey(vectorClient, logger, key))
				_, err = executor.Execute(t.Context(), semanticwrite.Plan{Fence: semanticwrite.Fence{Model: "fixture", Dimensions: 3, EmbeddingContractID: uuid.NewString(), SearchGenerationID: uuid.NewString(), SearchGenerationVersion: 1}, Timeout: 500 * time.Millisecond, Documents: []semanticwrite.Document{{Hash: "stone", Text: "stone"}}})
				require.Error(t, err)
				check("embedding", err)
				return
			}
			_, _, err = vectorClient.EmbedBatch(t.Context(), []string{"stone"})
			require.Error(t, err)
			check("embedding", &semanticwrite.ExecutionError{Kind: semanticwrite.ErrProviderUnavailable, Cause: err})
		})
	}

	for _, mode := range []string{"disconnect", "truncated", "malformed", "delayed", "quota"} {
		t.Run("structured "+mode, func(t *testing.T) {
			const key = "synthetic-private-provider-key"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch mode {
				case "disconnect":
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					_ = conn.Close()
				case "truncated":
					w.Header().Set("Content-Length", "100")
					_, _ = io.WriteString(w, "{")
				case "malformed":
					_, _ = io.WriteString(w, "{")
				case "quota":
					w.WriteHeader(429)
					io.WriteString(w, `{"error":{"code":"insufficient_quota"}}`)
				case "delayed":
					w.Header().Set("Retry-After", "180")
					http.Error(w, "busy", http.StatusServiceUnavailable)
				}
			}))
			defer server.Close()
			cfg := &config.Config{AIVerifierAPIURL: server.URL, AIVerifierAPIKey: key, AIVerifierModel: "structured-fixture"}
			provider := structured.NewOpenAI(cfg, server.Client())
			_, err := provider.Complete(t.Context(), modelprovider.StructuredRequest{Model: cfg.AIVerifierModel, SchemaName: "fixture", Schema: map[string]any{"type": "object"}, Messages: []modelprovider.Message{{Role: "user", Content: "fixture"}}})
			require.Error(t, err)
			require.NotContains(t, err.Error(), key)
			f := workFailure(err)
			now := time.Now()
			if mode == "quota" {
				require.Equal(t, "provider_quota_exhausted", f.Reason)
				require.Contains(t, workRemedy(f.Reason), "credit")
			}
			if mode == "malformed" || mode == "quota" {
				require.False(t, f.Transient)
				require.Nil(t, f.Next("community", 1, now))
				require.Nil(t, f.Next("consolidation", 1, now))
				return
			}
			require.True(t, f.Transient)
			delay := time.Minute
			if mode == "delayed" {
				delay = 3 * time.Minute
			}
			require.Equal(t, now.Add(delay), *f.Next("consolidation", 1, now))
			require.Equal(t, now.Add(24*time.Hour), *f.Next("community", 1, now))
		})
	}

	for _, tc := range []struct {
		status       int
		reason, hint string
	}{
		{400, "http_4xx", "rejected request"},
		{401, "provider_authentication_failed", "credentials"},
		{403, "provider_permission_denied", "model access"},
		{408, "provider_timeout", "next eligible time"},
		{413, "provider_context_rejected", "input limits"},
		{422, "provider_context_rejected", "input limits"},
		{429, "provider_quota_exhausted", "credit"},
	} {
		t.Run(fmt.Sprintf("Decision HTTP %d remedy", tc.status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "120")
				w.WriteHeader(tc.status)
				if tc.status == 429 {
					io.WriteString(w, `{"error":{"code":"insufficient_quota"}}`)
				}
			}))
			defer server.Close()
			protector := observability.NewCredentialProtector("decision-test-key")
			logger := observability.NewConsoleWithProtector(observability.LevelTrace, protector, io.Discard)
			provider, err := decisionprovider.New(config.DecisionProviderConfig{Provider: "openai", APIURL: server.URL, APIKey: "decision-test-key", Model: "fixture", MaxInputTokens: 1024, MaxQuestionInputTokens: 1024, TimeoutSeconds: 5, MaxConcurrency: 1}, "cl100k_base", server.Client(), logger, protector, nil)
			require.NoError(t, err)
			result, err := provider.Decide(t.Context(), modelprovider.DecisionRequest{Workload: "fixture", OperationID: uuid.NewString(), SettingsVersion: "revision", Groups: []modelprovider.DecisionGroup{{ID: "first", Reference: "first", Input: "stone", Questions: []modelprovider.DecisionQuestion{{Name: "first", Type: modelprovider.DecisionPredicate, Instructions: "Are these facts equivalent?"}}}}})
			require.Error(t, err)
			require.Empty(t, result.Answers)
			require.Equal(t, modelprovider.ProviderFailureClassHTTPClient, modelprovider.ProviderFailureDetails(err).Class)
			f := workFailure(err)
			require.Equal(t, tc.reason, f.Reason)
			require.Contains(t, workRemedy(f.Reason), tc.hint)
			require.Equal(t, tc.status == 408, f.Transient)
			if f.Transient {
				require.Equal(t, 2*time.Minute, f.RetryAfter)
			}
		})
	}
	for _, mode := range []string{"temporary", "mixed", "two overruns"} {
		t.Run("concurrent Decision exchanges "+mode, func(t *testing.T) {
			names := []string{"first", "second"}
			if mode == "two overruns" {
				names = append(names, "third")
			}
			const budget = 1024
			var calls atomic.Int32
			both := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var wire struct {
					Questions []modelprovider.DecisionQuestion `json:"questions"`
				}
				if err := json.NewDecoder(r.Body).Decode(&wire); err != nil || len(wire.Questions) != 1 {
					t.Error("expected one packed question")
					w.WriteHeader(400)
					return
				}
				if int(calls.Add(1)) == len(names) {
					close(both)
				}
				select {
				case <-both:
				case <-r.Context().Done():
					return
				}
				name := wire.Questions[0].Name
				if mode == "two overruns" {
					tokens := map[string]int{"first": 1025, "second": 1300, "third": 1000}[name]
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"model":"fixture","answers":[{"name":"%s","type":"predicate","probability":0.99}],"usage":{"input_tokens":%d,"output_tokens":2,"total_tokens":%d}}`, name, tokens, tokens+2)
					return
				}
				if name == "second" && mode == "mixed" {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `{"model":"fixture","answers":[{"name":"second","type":"predicate","probability":0.99}],"usage":{"input_tokens":1025,"output_tokens":2,"total_tokens":1027}}`)
					return
				}
				delay := "60"
				if name == "second" {
					delay = "180"
				}
				w.Header().Set("Retry-After", delay)
				http.Error(w, "busy", http.StatusServiceUnavailable)
			}))
			defer server.Close()
			protector := observability.NewCredentialProtector("decision-test-key")
			logger := observability.NewConsoleWithProtector(observability.LevelTrace, protector, io.Discard)
			provider, err := decisionprovider.New(config.DecisionProviderConfig{Provider: "openai", APIURL: server.URL, APIKey: "decision-test-key", Model: "fixture", MaxInputTokens: budget, MaxQuestionInputTokens: budget, TimeoutSeconds: 5, MaxConcurrency: len(names)}, "cl100k_base", server.Client(), logger, protector, nil)
			require.NoError(t, err)
			req := modelprovider.DecisionRequest{Workload: "fixture", OperationID: uuid.NewString(), SettingsVersion: "revision"}
			for _, name := range names {
				req.Groups = append(req.Groups, modelprovider.DecisionGroup{ID: name, Reference: name, Input: strings.Repeat(" stone", 650), Questions: []modelprovider.DecisionQuestion{{Name: name, Type: modelprovider.DecisionPredicate, Instructions: "Are these facts equivalent?"}}})
			}
			result, err := provider.Decide(t.Context(), req)
			require.Error(t, err)
			require.Len(t, result.Receipts, len(names))
			require.Empty(t, result.Answers)
			require.EqualValues(t, len(names), calls.Load())
			f := workFailure(err)
			if mode == "two overruns" {
				var claim contract.MaintenanceClaim
				captureDecisionLimit(&claim, errors.Join(err, err))
				require.Len(t, claim.LimitFailures, 2)
				require.False(t, f.Transient)
				for i, id := range names {
					limits := itemLimits(claim.LimitFailures, id)
					var output bytes.Buffer
					observability.NewConsoleWithProtector(observability.LevelTrace, protector, &output).Slog().Warn("topic_maintenance.item_disposition", "limit_failures", loggedDecisionLimits(claim.LimitFailures, id))
					var event struct {
						Limits []contract.DecisionLimit `json:"limit_failures"`
					}
					require.NoError(t, json.Unmarshal(output.Bytes(), &event))
					require.Equal(t, limits, event.Limits)
					require.Equal(t, 1025, limits[0].Reported)
					require.Equal(t, 1300, limits[1].Reported)
					for n, limit := range limits {
						require.Nil(t, limit.References)
						require.Equal(t, n == i, limit.Affected)
					}
				}
				return
			}
			if mode == "mixed" {
				require.False(t, f.Transient)
				require.Equal(t, "reported_context_limit", f.Reason)
				require.Equal(t, "request_invalid", maintenanceDiagnosticError(err))
				var claim contract.MaintenanceClaim
				captureDecisionLimit(&claim, err)
				require.Len(t, claim.LimitFailures, 1)
				require.Equal(t, 2, claim.LimitFailures[0].Exchange)
				require.Equal(t, []string{"second"}, claim.LimitFailures[0].References)
				require.Nil(t, f.Next("community", 1, time.Now()))
			} else {
				require.True(t, f.Transient)
				require.Equal(t, 3*time.Minute, f.RetryAfter)
				now := time.Now()
				require.Equal(t, now.Add(3*time.Minute), *f.Next("consolidation", 1, now))
			}
		})
	}
	t.Run("typed causes only", func(t *testing.T) {
		mismatch := workFailure(&semanticwrite.ExecutionError{Kind: semanticwrite.ErrProviderResponseInvalid, Reason: semanticwrite.ReasonContractMismatch})
		require.Equal(t, "provider_contract_mismatch", mismatch.Reason)
		require.Contains(t, workRemedy(mismatch.Reason), "No request was sent")
		for _, test := range []struct {
			cause error
			retry bool
		}{
			{x509.UnknownAuthorityError{Cert: &x509.Certificate{}}, false},
			{&net.DNSError{IsTemporary: true}, true},
			{syscall.ECONNRESET, true},
		} {
			err := &semanticwrite.ExecutionError{Reason: semanticwrite.ReasonProviderCall, Kind: semanticwrite.ErrProviderUnavailable, Cause: &url.Error{Op: "Post", URL: "https://fixture.invalid", Err: test.cause}}
			failure := workFailure(err)
			require.Equal(t, test.retry, failure.Transient)
			require.Equal(t, test.retry, failure.Next("topic_embedding", 1, time.Now()) != nil)
		}
		for _, tc := range []struct {
			err   error
			retry bool
		}{
			{&modelprovider.ProviderError{StatusCode: 429, FailureClass: modelprovider.ProviderFailureClassHTTPClient}, false},
			{&modelprovider.RateLimitError{RetryAfter: 120}, true},
			{&modelprovider.ProviderError{StatusCode: 529}, true},
			{&modelprovider.ProviderError{StatusCode: 503}, true},
			{&modelprovider.ProviderError{StatusCode: 403}, false},
			{&modelprovider.DecisionInputLimit{Reported: 100, Limit: 99}, false},
			{errors.New("provider unavailable"), false},
			{context.Canceled, false},
		} {
			f := workFailure(fmt.Errorf("wrapped: %w", tc.err))
			require.Equal(t, tc.retry, f.Transient)
			require.Nil(t, f.Next("equivalence", 1, time.Now()))
		}
	})
	const configured = "fixture-embedding-configured-credential"
	const scoped = "fixture-embedding-request-credential"
	const model = "fixture-embedding-model"
	const stage = "topic_embedding_backfill"
	const admitted = `Topic vocabulary includes {"token":"literary token","password":"example password"}.`
	failureBody := fmt.Sprintf(`{"error":{"code":"upstream_unavailable","type":"unavailable","token":"literal topic token","password":"literal topic password","echo":"%s %s"}}`, configured, scoped)
	for _, test := range []struct {
		name, body string
		status     int
		shedding   bool
	}{
		{"HTTP 503", failureBody, http.StatusServiceUnavailable, false},
		{"HTTP 503 while database logs are shed", failureBody, http.StatusServiceUnavailable, true},
		{"HTTP 200", `{"data":[{"index":1,"embedding":[0,1,0]},{"index":0,"embedding":[1,0,0]}],"usage":{"prompt_tokens":17}}`, http.StatusOK, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := observability.WithAuthenticationSecrets(t.Context(), scoped)
			turn := contract.MaintenanceTurn{
				RunID: uuid.NewString(), TeamID: uuid.NewString(), SpaceID: uuid.NewString(), LeaseToken: uuid.NewString(),
				Stage: 1, Generation: 7, LeaseUntil: time.Now().Add(time.Minute),
			}
			batch := contract.TopicEmbeddingBatch{
				Fence: semanticwrite.Fence{
					Model: model, Dimensions: 3, EmbeddingContractID: uuid.NewString(),
					SearchGenerationID: uuid.NewString(), SearchGenerationVersion: 2,
				},
				Topics: []contract.TopicEmbeddingCandidate{
					{ID: uuid.NewString(), Version: 3, Text: admitted},
					{ID: uuid.NewString(), Version: 9, Text: "Fixture credential echoes " + configured + " " + scoped},
				},
			}
			requestBody, err := json.Marshal(struct {
				Model      string   `json:"model"`
				Input      []string `json:"input"`
				Dimensions int      `json:"dimensions"`
			}{model, []string{batch.Topics[0].Text, batch.Topics[1].Text}, 3})
			require.NoError(t, err)
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				calls.Add(1)
				assert.Equal(t, http.MethodPost, request.Method)
				assert.Equal(t, "/embeddings", request.URL.Path)
				assert.True(t, request.Header.Get("Authorization") == "Bearer "+configured)
				body, readErr := io.ReadAll(request.Body)
				assert.NoError(t, readErr)
				assert.True(t, bytes.Equal(requestBody, body), "provider should receive the original admitted text")
				writer.Header().Set("Content-Type", "application/json")
				writer.WriteHeader(test.status)
				_, writeErr := io.WriteString(writer, test.body)
				assert.NoError(t, writeErr)
			}))
			defer server.Close()

			var output bytes.Buffer
			sink := &captureLogSink{}
			protector := observability.NewCredentialProtector(configured)
			level := slog.LevelInfo
			var diagnosticSink observability.LogSink = sink
			if test.shedding {
				level = slog.LevelDebug
				diagnosticSink = sheddingTopicDiagnosticSink{}
			}
			root := observability.NewConsoleWithProtector(level, protector, &output)
			require.NoError(t, root.AttachSink(sink))
			client := observability.DiagnosticHTTPClient(server.Client(), root.ContextSlog(), protector)
			provider := embedding.NewOpenAIEmbeddingProvider(&config.Config{
				AIAPIURL: server.URL, AIAPIKey: configured, AIEmbeddingModel: model,
				AIEmbeddingDimensions: 3, AIEmbeddingTimeoutSeconds: 5,
			}, client)
			repository := &topicEmbeddingTurnRecorder{maintenancePreparationRepository: maintenancePreparationRepository{turn: turn}, batch: batch}
			service := NewMaintenanceService(MaintenanceDependencies{
				Repository:   repository,
				Config:       testConfig(true),
				DefaultModel: model,
				Logger:       root.ContextSlog(),
				Diagnostics:  MaintenanceDiagnostics(diagnosticSink, protector, root.ContextSlog()),
				Organizer: func(model string, contextWindowTokens int64, _ assessment.AttemptAccounting) *Service {
					return NewService(nil, assessment.NewProvider(nil, model, assessor.DefaultSemanticAssessmentLimits(), int(contextWindowTokens)))
				},
			}).WithTopicEmbeddings(repository, provider, 5*time.Second)

			progress, turnError := service.RunTurn(ctx)
			require.True(t, progress)
			require.EqualValues(t, 1, calls.Load())
			NewMaintenanceScheduler(service, root.ContextSlog()).logTurnFailure(ctx, turnError)
			require.Empty(t, repository.released, "admission already released the turn")
			require.NotNil(t, repository.batch.Claim)
			require.Equal(t, repository.batch.Claim.ID, repository.finalized)
			require.Equal(t, []string{batch.Topics[0].ID, batch.Topics[1].ID}, repository.participants)
			require.NotContains(t, output.String(), configured)
			require.NotContains(t, output.String(), scoped)
			events := make(map[string]map[string]any)
			var consolePayloads, consoleManifests []observability.LogRecord
			for line := range bytes.SplitSeq(bytes.TrimSpace(output.Bytes()), []byte{'\n'}) {
				var fields map[string]any
				require.NoError(t, json.Unmarshal(line, &fields))
				message := fields["msg"].(string)
				events[message] = fields
				if message == "topic_failure_payload" || message == "topic_failure_capture" {
					record := observability.LogRecord{Message: message, Severity: fields["level"].(string), TeamID: fields["team_id"].(string), Attrs: fields}
					if message == "topic_failure_payload" {
						consolePayloads = append(consolePayloads, record)
					} else {
						consoleManifests = append(consoleManifests, record)
					}
				}
			}

			var manifests, payloads []observability.LogRecord
			for _, record := range sink.records {
				switch record.Message {
				case "topic_failure_capture":
					manifests = append(manifests, record)
				case "topic_failure_payload":
					payloads = append(payloads, record)
				}
			}
			if !test.shedding {
				require.Empty(t, consoleManifests, "INFO filters protected DEBUG captures")
			}
			if test.shedding {
				require.Empty(t, manifests)
				require.Empty(t, payloads)
				manifests, payloads = consoleManifests, consolePayloads
				require.Contains(t, events, "topic_failure_diagnostics_unavailable")
			}
			event := events["topic_embedding.backfill_completed"]
			if test.status == http.StatusOK {
				require.NoError(t, turnError)
				require.Empty(t, repository.failures)
				require.EqualValues(t, 17, repository.tokens)
				require.Equal(t, []semanticwrite.Result{{
					Fence: batch.Fence, Model: model, Embeddings: []semanticwrite.Embedding{
						{DocumentHash: batch.Topics[0].ID + "@3", Vector: []float32{1, 0, 0}},
						{DocumentHash: batch.Topics[1].ID + "@9", Vector: []float32{0, 1, 0}},
					},
				}}, repository.completions)
				require.Equal(t, "INFO", event["level"])
				require.EqualValues(t, 2, event["committed_count"])
				require.EqualValues(t, 0, event["stale_count"])
				require.Empty(t, manifests)
				require.Empty(t, payloads)
				require.NotContains(t, events, "topic maintenance failed")
			} else {
				require.ErrorIs(t, turnError, semanticwrite.ErrProviderUnavailable)
				require.EqualError(t, turnError, "semantic write: embedding provider unavailable: provider call failed")
				var failure *maintenanceTurnError
				require.ErrorAs(t, turnError, &failure)
				require.Equal(t, repository.finalized, failure.BatchID)
				require.Equal(t, turn.RunID, failure.RunID)
				require.Equal(t, turn.TeamID, failure.TeamID)
				require.Equal(t, stage, failure.Stage)
				_, err := uuid.Parse(failure.BatchID)
				require.NoError(t, err)
				require.Equal(t, []string{turn.RunID + ":topic_embedding_failed"}, repository.failures)
				require.Empty(t, repository.completions)
				scheduler := events["topic maintenance failed"]
				require.Equal(t, "ERROR", scheduler["level"])
				require.Equal(t, "provider_unavailable", scheduler["error_code"])
				require.Equal(t, "provider", scheduler["failure_class"])
				require.Equal(t, turn.RunID, scheduler["run_id"])
				require.Equal(t, turn.TeamID, scheduler["team_id"])
				require.Equal(t, stage, scheduler["stage"])
				require.Equal(t, failure.BatchID, scheduler["batch_id"])
				require.Equal(t, turnError.Error(), scheduler["error"])

				event = events["topic_embedding.backfill_failed"]
				require.Equal(t, "WARN", event["level"])
				require.Equal(t, "provider_unavailable", event["reason_code"])
				require.Equal(t, "provider_server_error", event["provider_reason"])
				require.Equal(t, true, event["transient"])
				require.EqualValues(t, 0, event["committed_count"])
				require.EqualValues(t, 2, event["stale_count"])
				require.Equal(t, failure.BatchID, event["batch_id"])
				require.NotContains(t, events, "topic_embedding.backfill_completed")
				require.Len(t, manifests, 1)
				require.Len(t, payloads, 2)
				manifest := manifests[0].Attrs
				require.Equal(t, stage, manifest["stage"])
				require.Equal(t, "topic_embedding_failed", manifest["failure_code"])
				require.Equal(t, turnError.Error(), manifest["error"])
				require.EqualValues(t, 1, manifest["exchange_count"])
				require.EqualValues(t, 2, manifest["record_count"])
				captureID := manifest["attempt_id"]
				require.NotEmpty(t, captureID)
				for _, record := range append(manifests, payloads...) {
					require.Equal(t, "DEBUG", record.Severity)
					require.Equal(t, turn.TeamID, record.TeamID)
					require.Equal(t, turn.RunID, record.Attrs["run_id"])
					require.Equal(t, failure.BatchID, record.Attrs["batch_id"])
					require.Equal(t, "topic_run", record.Attrs["reference_type"])
					require.Equal(t, turn.RunID, record.Attrs["reference_id"])
					require.Equal(t, captureID, record.Attrs["attempt_id"])
				}
				redactor := strings.NewReplacer(configured, observability.CredentialProtectionRedacted, scoped, observability.CredentialProtectionRedacted)
				wantBodies := map[string]string{"request": redactor.Replace(string(requestBody)), "response": redactor.Replace(failureBody)}
				for _, record := range payloads {
					direction := record.Attrs["direction"].(string)
					want, exists := wantBodies[direction]
					require.True(t, exists, "unexpected or duplicate payload direction %q", direction)
					delete(wantBodies, direction)
					require.Equal(t, "embedding", record.Attrs["component"])
					require.Equal(t, model, record.Attrs["model"])
					require.EqualValues(t, 503, record.Attrs["status_code"])
					require.EqualValues(t, 0, record.Attrs["exchange"])
					require.Equal(t, "captured", record.Attrs["capture_state"])
					chunk := record.Attrs["payload_chunk"].(map[string]any)
					require.Equal(t, "captured", chunk["state"])
					require.EqualValues(t, 0, chunk["index"])
					require.EqualValues(t, 1, chunk["count"])
					require.Equal(t, want, chunk["body"])
					require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(want))), chunk["sha256"])
				}
				require.Empty(t, wantBodies)
			}
			require.Equal(t, turn.RunID, event["run_id"])
			require.Equal(t, turn.TeamID, event["team_id"])
			require.Equal(t, turn.SpaceID, event["space_id"])
			require.EqualValues(t, turn.Generation, event["space_generation"])
			require.Equal(t, stage, event["stage"])
			require.NotEmpty(t, event["batch_id"])
			require.Equal(t, batch.Fence.EmbeddingContractID, event["embedding_contract_id"])
			require.EqualValues(t, 3, event["expected_dimensions"])
			require.Equal(t, []any{batch.Topics[0].ID, batch.Topics[1].ID}, event["topic_ids"])
			require.GreaterOrEqual(t, event["duration_ms"], float64(0))
		})
	}
}

func TestTopicEmbeddingBackfillProviderClassification(t *testing.T) {
	for _, test := range []struct {
		err  error
		code string
	}{
		{semanticwrite.ErrProviderUnavailable, "provider_unavailable"},
		{errors.Join(semanticwrite.ErrProviderTimeout, context.DeadlineExceeded), modelprovider.ProviderFailureClassTimeout},
		{semanticwrite.ErrProviderResponseInvalid, "provider_response_invalid"},
	} {
		t.Run(test.code, func(t *testing.T) {
			err := wrapMaintenanceTurnError("run", "batch", "team", "topic_embedding_backfill", test.err)
			require.Equal(t, test.code, maintenanceDiagnosticError(err))
			require.Equal(t, "provider", turnFailureClass(err))
		})
	}
}

type topicEmbeddingTurnRecorder struct {
	maintenancePreparationRepository
	batch        contract.TopicEmbeddingBatch
	completions  []semanticwrite.Result
	failures     []string
	released     []contract.MaintenanceTurn
	finalized    string
	participants []string
	tokens       int64
}

func (r *topicEmbeddingTurnRecorder) ReadTopicEmbeddingBatch(_ context.Context, _ contract.MaintenanceTurn) (*contract.TopicEmbeddingBatch, error) {
	return &r.batch, nil
}

func (r *topicEmbeddingTurnRecorder) ClaimTopicEmbeddings(_ context.Context, turn contract.MaintenanceTurn, _ string, _ time.Time, batch *contract.TopicEmbeddingBatch) (bool, error) {
	batch.Claim = &contract.MaintenanceClaim{ID: uuid.NewString(), Kind: "topic_embedding", TeamID: turn.TeamID, SpaceID: turn.SpaceID, Generation: turn.Generation, RunID: turn.RunID}
	return true, nil
}

func (r *topicEmbeddingTurnRecorder) AdmitVectorExchange(_ context.Context, claim contract.MaintenanceClaim) error {
	r.participants = claim.Participants
	return nil
}

func (r *topicEmbeddingTurnRecorder) RecordVectorUsage(_ context.Context, _ contract.MaintenanceClaim, tokens int64) error {
	r.tokens += tokens
	return nil
}

func (r *topicEmbeddingTurnRecorder) CompleteMaintenanceBatch(_ context.Context, claim contract.MaintenanceClaim, _ contract.OrganizationResult, _ string, _ time.Time) error {
	r.finalized = claim.ID
	return nil
}

func (r *topicEmbeddingTurnRecorder) CompleteTopicEmbeddingBatch(_ context.Context, _ contract.MaintenanceTurn, _ contract.TopicEmbeddingBatch, result semanticwrite.Result) (int, error) {
	r.completions = append(r.completions, result)
	return len(result.Embeddings), nil
}

func (r *topicEmbeddingTurnRecorder) RecordMaintenanceFailure(_ context.Context, runID, code string, _ time.Time) error {
	r.failures = append(r.failures, runID+":"+code)
	return nil
}

func (r *topicEmbeddingTurnRecorder) ReleaseMaintenanceTurn(_ context.Context, turn contract.MaintenanceTurn) error {
	r.released = append(r.released, turn)
	return nil
}

type sheddingTopicDiagnosticSink struct{}

func (sheddingTopicDiagnosticSink) WriteLog(context.Context, observability.LogRecord) error {
	return operations.ErrOperationLogStorageBudget
}
