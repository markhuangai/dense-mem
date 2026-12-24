//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"

	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/provider/structured"
	organization "github.com/markhuangai/dense-mem/internal/topics"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
)

type dispositionLogSink struct {
	mu      sync.Mutex
	records []observability.LogRecord
}

func (s *dispositionLogSink) WriteLog(_ context.Context, r observability.LogRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, r)
	return nil
}
func TestOntologyMaintenanceAttemptDiagnosticsOperatorLogIsBounded(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		t.Run(fmt.Sprint(invalid), func(t *testing.T) {
			f := newOrganizationFixture(t)
			source := f.organizationEvidence(t, 0, "Atlas uses PostgreSQL. raw-source-canary", nil)
			settings := maintenanceSettings(t, f)
			var output bytes.Buffer
			root := observability.NewConsoleWithProtector(observability.LevelTrace, observability.NewCredentialProtector("synthetic-provider-key"), &output)
			sink := &dispositionLogSink{}
			require.NoError(t, root.AttachSink(sink))
			logger := root.Slog()
			transport, _ := assignmentTestTransport(t, func(_ assignmentTestRequest, response *assignmentTestAnswer) {
				if invalid {
					response.Matches = []map[string]string{{"id": "synthetic-provider-key", "quote": "raw-source-canary"}}
				}
			}, nil)
			limits := maintenanceFixtureLimits()
			assigner := organization.NewAssignmentService(f.store, settings, transport, nil, limits, "fixture-model", logger)
			service := organization.NewMaintenanceService(organization.MaintenanceDependencies{Repository: f.store, Config: settings, DefaultModel: "fixture-model", ProviderTimeout: time.Minute,
				Logger: logger, Organizer: func(model string, contextWindowTokens int64, _ assessment.AttemptAccounting) *organization.Service {
					return organization.NewService(f.store, assessment.NewProvider(nil, model, limits, int(contextWindowTokens)))
				}}).WithTopicProcessing(assigner, assignmentOnlyStore{f.store}, nil, organization.CommunityAssessor{}, nil)
			for range 8 {
				_, err := service.RunTurn(context.Background())
				if strings.Contains(output.String(), `"msg":"topic_maintenance.batch_finalized"`) {
					if invalid {
						var failure *modelprovider.MalformedResponseError
						require.ErrorAs(t, err, &failure)
					} else {
						require.NoError(t, err)
					}
					break
				}
				require.NoError(t, err)
			}
			require.NotEmpty(t, output.String())
			require.NotContains(t, output.String(), "raw-source-canary")
			require.NotContains(t, output.String(), "synthetic-provider-key")
			var admissions, attempts, validations []map[string]any
			var finalized, diagnosis, disposition map[string]any
			for _, line := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n")) {
				var fields map[string]any
				require.NoError(t, json.Unmarshal(line, &fields))
				switch fields["msg"] {
				case "topic maintenance assessment attempt":
					if fields["outcome"] == "admitted" {
						admissions = append(admissions, fields)
					}
				case "structured_ai.attempt.completed":
					attempts = append(attempts, fields)
				case "structured_ai.repair.requested", "structured_ai.validation.exhausted":
					validations = append(validations, fields)
				case "topic_maintenance.batch_finalized":
					finalized = fields
				case "topic_maintenance.item_disposition":
					disposition = fields
				case "topic_assignment.generation_failed":
					diagnosis = fields
				}
			}
			attemptCount := 1
			if invalid {
				attemptCount = 3
			}
			require.NotEmpty(t, finalized)
			require.Len(t, admissions, attemptCount)
			for i, row := range admissions {
				require.Equal(t, "assignment", row["stage"])
				require.Equal(t, finalized["batch_id"], row["batch_id"])
				require.Equal(t, finalized["run_id"], row["run_id"])
				require.Equal(t, f.space, row["space_id"])
				require.Contains(t, row["participants"], source.ID)
				require.NotEmpty(t, row["call_kind"])
				require.Equal(t, attempts[i]["assessment_id"], row["assessment_id"])
				require.EqualValues(t, i+1, row["attempt"])
			}
			require.Len(t, attempts, attemptCount)
			for _, fields := range attempts {
				require.Equal(t, false, fields["usage_available"])
				require.Equal(t, finalized["run_id"], fields["run_id"])
				require.Equal(t, finalized["batch_id"], fields["batch_id"])
				diagnostics, ok := fields["transport"].(map[string]any)
				require.True(t, ok)
				for _, field := range []string{"queue_ms", "admission_ms", "http_ms"} {
					require.Contains(t, diagnostics, field)
				}
			}
			status, err := service.Status(t.Context())
			require.NoError(t, err)
			require.EqualValues(t, attemptCount, status.Usage.Attempts)
			require.Zero(t, status.Usage.UnreconciledAttempts)
			if invalid {
				require.Equal(t, source.ID, disposition["item_id"])
				require.Equal(t, finalized["batch_id"], disposition["batch_id"])
				require.Equal(t, "pending", disposition["previous_state"])
				require.Equal(t, "failed", disposition["resulting_state"])
				require.Equal(t, "attempted", disposition["dispatch"])
				require.Equal(t, "inspect_failed_run", disposition["next_action"])
				require.EqualValues(t, 3, disposition["internal_calls"])
				require.Equal(t, false, disposition["usage_available"])
				require.NotEmpty(t, disposition["reason"])
				require.Contains(t, disposition, "duration_ms")
				sink.mu.Lock()
				records := append([]observability.LogRecord(nil), sink.records...)
				sink.mu.Unlock()
				data, err := json.Marshal(records)
				require.NoError(t, err)
				require.NotContains(t, string(data), "synthetic-provider-key")
				require.NotContains(t, string(data), "raw-source-canary")
				require.Contains(t, string(data), "topic_maintenance.item_disposition")
				require.Contains(t, string(data), "inspect_failed_run")
				require.Contains(t, string(data), source.ID)
				require.Len(t, validations, 3)
				for _, fields := range validations {
					require.Equal(t, "topic_assignment", fields["validation_stage"])
					require.Equal(t, attempts[0]["assessment_id"], fields["assessment_id"])
				}
				require.Equal(t, "provider_response_invalid", diagnosis["reason_code"])
				require.NotEmpty(t, diagnosis["evidence_id"])
				require.Equal(t, finalized["batch_id"], diagnosis["operation_id"])
				require.EqualValues(t, 1, finalized["failed_count"])
				require.Equal(t, true, finalized["run_retryable"])
			} else {
				require.Empty(t, validations)
				require.Empty(t, diagnosis)
				require.EqualValues(t, 1, finalized["committed_count"])
			}
		})
	}
}

func TestOntologyMaintenanceAttemptDiagnosticsPersistenceAndFailureBoundaries(t *testing.T) {
	for _, mode := range []string{"reported", "unknown_usage", "timeout", "canceled", "reconciliation_failure", "decode_invalid", "validate_invalid", "repaired"} {
		t.Run(mode, func(t *testing.T) {
			x := newFinalizationFixture(t)
			f := x.f
			other := maintenanceOtherTeam(t, f)
			before := f.canonicalSnapshot(t)
			var publicationsBefore int
			require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_publications WHERE team_id=?::uuid`, f.team).Row().Scan(&publicationsBefore))
			if mode == "reconciliation_failure" {
				require.NoError(t, f.admin.Exec(`CREATE FUNCTION reject_diagnostic_reconciliation() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic reconciliation failure' USING ERRCODE='P0001'; END $$;
				 CREATE TRIGGER reject_diagnostic_reconciliation BEFORE UPDATE OF reconciled_at ON topic_maintenance_attempts FOR EACH ROW EXECUTE FUNCTION reject_diagnostic_reconciliation()`).Error)
			}
			var calls atomic.Int32
			bodyRead := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := calls.Add(1)
				var envelope struct {
					Messages []struct{ Role, Content string }
				}
				if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil {
					t.Error(err)
					return
				}
				if mode == "timeout" || mode == "canceled" {
					w.Header().Set("Content-Length", "1000")
					_, _ = w.Write([]byte(`{"choices":`))
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				var request assessment.Request
				if len(envelope.Messages) < 2 {
					t.Error("missing request")
					return
				}
				if err := json.Unmarshal([]byte(envelope.Messages[1].Content), &request); err != nil {
					t.Error(err)
					return
				}
				response := organizationFixtureResponse(request, nil)
				if mode == "validate_invalid" || (mode == "repaired" && call == 2) {
					response.Items = []assessment.Decision{}
				}
				encoded, err := json.Marshal(response)
				if err != nil {
					t.Error(err)
					return
				}
				content := string(encoded)
				if mode == "decode_invalid" || (mode == "repaired" && call == 1) {
					content = `{"synthetic-provider-secret raw-source-canary":true}`
				}
				body := map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": content}}}}
				if mode != "unknown_usage" {
					body["usage"] = map[string]int{"prompt_tokens": 17, "completion_tokens": 9, "total_tokens": 26}
				}
				_ = json.NewEncoder(w).Encode(body)
			}))
			defer server.Close()
			client := server.Client()
			client.Timeout = time.Second
			if mode == "timeout" {
				client.Timeout = 2 * time.Second
			}
			if mode == "canceled" {
				transport := client.Transport
				client.Transport = diagnosticRoundTripper(func(request *http.Request) (*http.Response, error) {
					response, err := transport.RoundTrip(request)
					if err == nil {
						response.Body = &diagnosticBodyReadSignal{ReadCloser: response.Body, started: bodyRead}
					}
					return response, err
				})
			}
			limits := maintenanceFixtureLimits()
			transport := structured.NewOpenAI(&config.Config{AIVerifierAPIURL: server.URL, AIVerifierModel: "fixture-model"}, client)
			provider := assessment.NewProviderWithAccounting(transport, "fixture-model", limits, finalizationAccounting{f.store, *x.claim}, int(x.window.Policy.ContextWindowTokens))
			service := organization.NewService(f.store, provider)
			ctx, cancel := context.WithCancel(topic.WithMaintenanceClaim(context.Background(), *x.claim))
			defer cancel()
			if mode == "canceled" {
				go func() {
					select {
					case <-bodyRead:
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			input := topic.OrganizationInput{OperationKey: "maintenance:" + x.claim.ID, Sources: x.claim.Sources}
			result, err := service.Organize(ctx, f.team, input)
			invalid := mode == "decode_invalid" || mode == "validate_invalid"
			failed := invalid || mode == "timeout" || mode == "canceled" || mode == "reconciliation_failure"
			if failed {
				require.Error(t, err)
				require.Nil(t, result.Publication)
				require.NotEmpty(t, result.FailureCode)
			} else {
				require.NoError(t, err)
			}
			attemptCount := 1
			if invalid || mode == "repaired" {
				attemptCount = 3
			}
			require.Len(t, result.Attempts, attemptCount)
			for i, attempt := range result.Attempts {
				require.True(t, attempt.Validation.Valid())
				if invalid || (mode == "repaired" && i < 2) {
					require.NotNil(t, attempt.Validation)
					require.Equal(t, "response_invalid", attempt.FailureCode)
					if mode == "decode_invalid" || (mode == "repaired" && i == 0) {
						require.Equal(t, &topic.AssessmentValidation{Stage: "decode", Code: "missing_field", FieldFamily: "request_id"}, attempt.Validation)
					} else {
						require.Equal(t, "validate", attempt.Validation.Stage)
						require.Equal(t, "item_count_mismatch", attempt.Validation.Code)
						require.Equal(t, "items", attempt.Validation.FieldFamily)
						require.Equal(t, len(x.claim.Sources), *attempt.Validation.ExpectedCount)
						require.Zero(t, *attempt.Validation.ActualCount)
					}
				} else {
					require.Nil(t, attempt.Validation)
				}
			}
			if invalid || mode == "repaired" {
				var count, reconciled, inputTokens, outputTokens, totalTokens int
				require.NoError(t, f.admin.Raw(`SELECT count(*),count(reconciled_at),sum(reported_input),sum(reported_output),sum(reported_total)
				 FROM topic_maintenance_attempts WHERE batch_id=?::uuid AND assessment_id=?::uuid`, x.claim.ID, result.AssessmentID).
					Row().Scan(&count, &reconciled, &inputTokens, &outputTokens, &totalTokens))
				require.Equal(t, 3, count)
				require.Equal(t, count, reconciled)
				require.Equal(t, 51, inputTokens)
				require.Equal(t, 27, outputTokens)
				require.Equal(t, 78, totalTokens)
				if invalid {
					require.Equal(t, "provider_response_invalid", result.FailureCode)
					var publications int
					require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_publications WHERE team_id=?::uuid`, f.team).Row().Scan(&publications))
					require.Equal(t, publicationsBefore, publications)
				} else {
					require.NotNil(t, result.Publication)
				}
			}
			attempt := result.Attempts[0]
			require.True(t, attempt.Diagnostics.Valid())
			require.NotNil(t, attempt.Diagnostics.QueueMS)
			require.NotNil(t, attempt.Diagnostics.AdmissionMS)
			require.NotNil(t, attempt.Diagnostics.HTTPMS)
			require.NotNil(t, attempt.Diagnostics.ReconciliationMS)
			if mode == "timeout" || mode == "canceled" {
				require.Equal(t, "response_body", attempt.Diagnostics.FailurePhase)
				require.False(t, attempt.ReportedUsageAvailable)
				require.Zero(t, attempt.ReportedTotalTokens)
			}
			if mode == "unknown_usage" {
				require.False(t, attempt.ReportedUsageAvailable)
			}
			if mode == "reported" {
				require.True(t, attempt.ReportedUsageAvailable)
				require.Equal(t, 26, attempt.ReportedTotalTokens)
			}
			if mode == "reconciliation_failure" {
				require.True(t, attempt.Diagnostics.ReconciliationFailed)
				require.Equal(t, "reconciliation", attempt.Diagnostics.FailurePhase)
			}
			var body []byte
			require.NoError(t, f.admin.Raw(`SELECT body FROM historical_organization_assessments WHERE assessment_id=?::uuid`, result.AssessmentID).Row().Scan(&body))
			var receipt topic.OrganizationReceipt
			require.NoError(t, json.Unmarshal(body, &receipt))
			require.NoError(t, topic.ValidateOrganizationReceipt(receipt))
			require.Equal(t, result.Attempts, receipt.Result.Attempts)
			require.NotContains(t, string(body), "synthetic-provider-secret")
			require.NotContains(t, string(body), "raw-source-canary")
			if failed {
				for _, outcome := range receipt.Result.Outcomes {
					require.Equal(t, "failed", outcome.Status)
				}
			}
			stable := context.Background()
			replayed, _, replayErr := f.store.FindOrganization(stable, f.team, input, provider.Identity())
			require.NoError(t, replayErr)
			require.Equal(t, result.Attempts, replayed.Attempts)
			input.Sources = input.Sources[:1]
			_, _, replayErr = f.store.FindOrganization(stable, f.team, input, provider.Identity())
			require.ErrorIs(t, replayErr, topic.ErrConflict)
			input.Sources = x.claim.Sources
			_, found, foreignErr := f.store.FindOrganization(stable, other.team, input, provider.Identity())
			require.True(t, foreignErr != nil || !found)
			require.EqualValues(t, attemptCount, calls.Load())
			require.Equal(t, before, f.canonicalSnapshot(t))
		})
	}
}

type diagnosticRoundTripper func(*http.Request) (*http.Response, error)

func (f diagnosticRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type diagnosticBodyReadSignal struct {
	io.ReadCloser
	started chan struct{}
	once    sync.Once
}

func (r *diagnosticBodyReadSignal) Read(body []byte) (int, error) {
	r.once.Do(func() { close(r.started) })
	return r.ReadCloser.Read(body)
}
