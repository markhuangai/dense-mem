package topics

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/embedding"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/operations"
	"github.com/markhuangai/dense-mem/internal/service/semanticwrite"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	"github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTopicEmbeddingBackfillDiagnostics(t *testing.T) {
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
		{"HTTP 200", `{"data":[{"index":1,"embedding":[0,1,0]},{"index":0,"embedding":[1,0,0]}]}`, http.StatusOK, false},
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
			require.Equal(t, []contract.MaintenanceTurn{turn}, repository.released)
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
	batch       contract.TopicEmbeddingBatch
	completions []semanticwrite.Result
	failures    []string
	released    []contract.MaintenanceTurn
}

func (r *topicEmbeddingTurnRecorder) ReadTopicEmbeddingBatch(_ context.Context, _ contract.MaintenanceTurn) (*contract.TopicEmbeddingBatch, error) {
	return &r.batch, nil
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
