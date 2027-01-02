package serverapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/equivalence"
	"github.com/markhuangai/dense-mem/internal/equivalence/assessment"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
)

func TestEquivalenceSemanticAssessmentRealLogger(t *testing.T) {
	for _, level := range []slog.Level{observability.LevelTrace, slog.LevelDebug, slog.LevelInfo} {
		t.Run(level.String(), func(t *testing.T) {
			const secret = "assessment-operational-credential"
			team, operation, id := uuid.NewString(), uuid.NewString(), uuid.NewString()
			ctx := observability.WithExchangeScope(context.Background(), observability.ExchangeScope{TeamID: team, OperationID: operation, RunID: "run", BatchID: "batch"})
			sink := &equivalenceDiagnosticTestSink{}
			console, records := captureDiagnosticConsole(t, func() {
				protector := observability.NewCredentialProtector(secret)
				root := observability.NewWithProtector(level, protector)
				require.NoError(t, root.AttachSink(sink))
				observe := equivalence.MaintenanceDiagnostics(nil, protector, root.ContextSlog()).Observe
				request := assessment.Request{RequestID: id, Items: []assessment.Item{{Ref: "s0", Context: map[string]string{
					"token": "exact admitted token", "password": "exact admitted password", "secret": "exact admitted secret",
					"content": strings.Repeat("admitted source context ", 250) + secret}}}}
				observe(ctx, assessment.Diagnostic{Stage: "prepared", TeamID: team, Request: &request, Model: "test-model"})
				observe(ctx, assessment.Diagnostic{Stage: "rejected", Request: &request, Attempt: 1, Error: errors.New("invalid pair " + secret)})
				observe(ctx, assessment.Diagnostic{Stage: "completed", Request: &request, Result: &contract.OrganizationResult{AssessmentID: id, Current: true}})
			})
			require.NotContains(t, console, secret)
			require.Contains(t, console, "equivalence_semantic_assessment_rejected")
			require.Contains(t, console, "equivalence_semantic_assessment_completed")
			require.NotContains(t, console, "equivalence_semantic_assessment_failed")
			var body []byte
			count := 0
			for _, record := range records {
				require.Equal(t, team, record["team_id"])
				require.Equal(t, operation, record["operation_id"])
				require.Equal(t, id, record["assessment_id"])
				if record["msg"] != "equivalence_semantic_assessment" || record["stage"] != "prepared" || record["payload_chunk"] == nil {
					continue
				}
				encoded, err := json.Marshal(record["payload_chunk"])
				require.NoError(t, err)
				var chunk observability.DiagnosticBodyChunk
				require.NoError(t, json.Unmarshal(encoded, &chunk))
				require.Equal(t, "captured", chunk.State)
				require.Equal(t, count, chunk.Index)
				require.LessOrEqual(t, len([]byte(chunk.Body)), 2048)
				body = append(body, []byte(chunk.Body)...)
				count++
				if count == chunk.Count {
					digest := sha256.Sum256(body)
					require.Equal(t, hex.EncodeToString(digest[:]), chunk.SHA256)
				}
			}
			if level <= slog.LevelDebug {
				require.Greater(t, count, 1)
				var payload struct {
					Request assessment.Request `json:"request"`
				}
				require.NoError(t, json.Unmarshal(body, &payload))
				require.Equal(t, "exact admitted token", payload.Request.Items[0].Context["token"])
				require.Equal(t, "exact admitted password", payload.Request.Items[0].Context["password"])
				require.Equal(t, "exact admitted secret", payload.Request.Items[0].Context["secret"])
				require.Contains(t, payload.Request.Items[0].Context["content"], observability.CredentialProtectionRedacted)
			} else {
				require.Zero(t, count)
				require.NotContains(t, console, "exact admitted")
			}
			for _, record := range sink.records {
				require.NotContains(t, record.Attrs, "payload_chunk")
			}
		})
	}
}

func TestEquivalenceSemanticAssessmentIncompleteAndFailed(t *testing.T) {
	console, _ := captureDiagnosticConsole(t, func() {
		protector := observability.NewCredentialProtector()
		root := observability.NewWithProtector(slog.LevelDebug, protector)
		observe := equivalence.MaintenanceDiagnostics(nil, protector, root.ContextSlog()).Observe
		request := assessment.Request{RequestID: uuid.NewString(), Items: []assessment.Item{{Text: strings.Repeat("x", 16*1024*1024+1)}}}
		observe(context.Background(), assessment.Diagnostic{Stage: "completed", Request: &request,
			Result: &contract.OrganizationResult{AssessmentID: request.RequestID, FailureCode: "stale_input"}, Error: contract.ErrSourceStale})
	})
	require.Contains(t, console, "equivalence_semantic_assessment_capture_incomplete")
	require.Contains(t, console, "body_bytes_exceeded")
	require.Contains(t, console, "equivalence_semantic_assessment_failed")
	require.NotContains(t, console, "equivalence_semantic_assessment_completed")
	require.NotContains(t, console, strings.Repeat("x", 100))
}

func TestEquivalenceDiagnosticLogsNeverTriggerCredentialProtectionUnsupported(t *testing.T) {
	const secret = "equivalence-log-operational-secret"
	team, id := uuid.NewString(), uuid.NewString()
	var console bytes.Buffer
	sink := &equivalenceDiagnosticTestSink{}
	protector := observability.NewCredentialProtector(secret)
	root := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &console)
	require.NoError(t, root.AttachSink(sink))
	logger := root.ContextSlog()
	ctx := observability.WithExchangeScope(context.Background(), observability.ExchangeScope{TeamID: team, OperationID: uuid.NewString(), RunID: uuid.NewString(), BatchID: uuid.NewString()})

	httpMS := int64(42)
	expectedCount, actualCount := 2, 1
	observe := equivalence.MaintenanceDiagnostics(sink, protector, logger).Observe
	observe(ctx, assessment.Diagnostic{
		Stage: "completed", TeamID: team, Model: "test-model",
		Result: &contract.OrganizationResult{
			AssessmentID: id, FailureCode: "response_invalid",
			Attempts: []contract.AssessmentAttempt{{
				Number: 1, EstimatedInputTokens: 100, EstimatedOutputTokens: 20, FailureCode: "response_invalid",
				Diagnostics: &modelprovider.CallDiagnostics{HTTPMS: &httpMS},
				Validation:  &contract.AssessmentValidation{Stage: "schema", Code: "missing_item", FieldFamily: "items", ExpectedCount: &expectedCount, ActualCount: &actualCount},
			}},
		},
		Error: errors.New("assessment failed with " + secret),
	})

	require.NotContains(t, console.String(), secret)
	require.NotContains(t, console.String(), "diagnostic_unavailable_reason")
	var sawAssessmentFailed bool
	for _, record := range sink.records {
		require.NotContains(t, record.Attrs, "diagnostic_unavailable_reason", "record %s should not hit CredentialProtectionUnsupported", record.Message)
		encoded, err := json.Marshal(record.Attrs)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), secret)
		if record.Message == "equivalence_semantic_assessment_failed" {
			sawAssessmentFailed = true
			attempts, ok := record.Attrs["attempts"].([]any)
			require.True(t, ok, "attempts must remain structured array, got %T", record.Attrs["attempts"])
			require.Len(t, attempts, 1)
		}
	}
	require.True(t, sawAssessmentFailed)
}
