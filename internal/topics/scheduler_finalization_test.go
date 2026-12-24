package topics

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	contract "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
)

func TestMaintenanceFinalizationDiagnosticsSurviveCancellation(t *testing.T) {
	for _, parent := range []error{nil, context.Canceled, contract.ErrMaintenancePaused, contract.ErrWindowClosed} {
		var output bytes.Buffer
		scheduler := NewMaintenanceScheduler(nil, slog.New(slog.NewJSONHandler(&output, nil)))
		failure := &contract.MaintenanceFinalizationError{BatchID: "batch", RunID: "run", Phase: "source_updates", Duration: 5 * time.Second,
			Cause: errors.Join(context.DeadlineExceeded, &pgconn.PgError{Code: "57014", Message: "secret sentinel SQL parameters"})}
		scheduler.logTurnFailure(t.Context(), errors.Join(parent, failure))
		var fields map[string]any
		require.NoError(t, json.Unmarshal(output.Bytes(), &fields))
		require.Equal(t, "maintenance_finalization_failed", fields["error_code"])
		require.Equal(t, "batch", fields["batch_id"])
		require.Equal(t, "run", fields["run_id"])
		require.Equal(t, "source_updates", fields["phase"])
		require.Equal(t, "deadline_exceeded", fields["failure_class"])
		require.Equal(t, "57014", fields["sqlstate"])
		require.EqualValues(t, 5000, fields["duration_ms"])
		require.NotContains(t, output.String(), "sentinel")
		require.ErrorIs(t, failure, context.DeadlineExceeded)
	}
}

func TestMaintenanceFinalizationDiagnosticsBoundCauses(t *testing.T) {
	for _, item := range []struct {
		cause error
		class string
		state string
	}{
		{context.Canceled, "canceled", ""},
		{contract.ErrLeaseLost, "lease_lost", ""},
		{&pgconn.PgError{Code: "40P01", Message: "private details"}, "postgres", "40P01"},
		{&pgconn.PgError{Code: "secret-text"}, "internal_failure", ""},
		{errors.New("private details"), "internal_failure", ""},
	} {
		failure := &contract.MaintenanceFinalizationError{Cause: item.cause}
		require.Equal(t, item.class, failure.FailureClass())
		require.Equal(t, item.state, failure.SQLState())
		require.NotContains(t, failure.Error(), "private")
		NewMaintenanceScheduler(nil, nil).logTurnFailure(t.Context(), failure)
	}
	var output bytes.Buffer
	scheduler := NewMaintenanceScheduler(nil, slog.New(slog.NewTextHandler(&output, nil)))
	for _, err := range []error{nil, context.Canceled, contract.ErrMaintenanceDisabled, contract.ErrMaintenancePaused, contract.ErrWindowClosed} {
		scheduler.logTurnFailure(t.Context(), err)
	}
	require.Empty(t, output.String())
}

func TestMaintenanceSchedulerLogsTurnFailureDetails(t *testing.T) {
	diagnostics := MaintenanceDiagnostics(nil, observability.NewCredentialProtector(), nil)
	service := NewMaintenanceService(MaintenanceDependencies{Diagnostics: diagnostics})
	t.Run("accounting timeout with turn context", func(t *testing.T) {
		var output bytes.Buffer
		scheduler := NewMaintenanceScheduler(service, slog.New(slog.NewJSONHandler(&output, nil)))
		err := wrapMaintenanceTurnError("run-1", "batch-1", "team-1", "equivalence",
			errors.Join(contract.ErrAccounting, context.DeadlineExceeded))
		scheduler.logTurnFailure(t.Context(), err)
		var fields map[string]any
		require.NoError(t, json.Unmarshal(output.Bytes(), &fields))
		require.Equal(t, "topic maintenance failed", fields["msg"])
		require.Equal(t, "accounting_unavailable", fields["error_code"])
		require.Equal(t, "deadline_exceeded", fields["failure_class"])
		require.Equal(t, "run-1", fields["run_id"])
		require.Equal(t, "batch-1", fields["batch_id"])
		require.Equal(t, "team-1", fields["team_id"])
		require.Equal(t, "equivalence", fields["stage"])
		require.Contains(t, fields["error"], "topic maintenance accounting unavailable")
	})

	t.Run("postgres error preserves sqlstate", func(t *testing.T) {
		var output bytes.Buffer
		scheduler := NewMaintenanceScheduler(service, slog.New(slog.NewJSONHandler(&output, nil)))
		scheduler.logTurnFailure(t.Context(), &pgconn.PgError{Code: "40P01", Message: "deadlock detected"})
		var fields map[string]any
		require.NoError(t, json.Unmarshal(output.Bytes(), &fields))
		require.Equal(t, "maintenance_turn_failed", fields["error_code"])
		require.Equal(t, "postgres", fields["failure_class"])
		require.Equal(t, "40P01", fields["sqlstate"])
		require.Contains(t, fields["error"], "deadlock detected")
	})
}

func TestMaintenanceFailureDiagnosticsProtectErrorBeforeTruncation(t *testing.T) {
	for _, kind := range []string{"configured", "request-scoped"} {
		t.Run(kind, func(t *testing.T) {
			const secret = "synthetic-maintenance-diagnostic-secret"
			ctx := t.Context()
			protector := observability.NewCredentialProtector(secret)
			if kind == "request-scoped" {
				protector = observability.NewCredentialProtector()
				ctx = observability.WithAuthenticationSecrets(ctx, secret)
			}
			var output bytes.Buffer
			root := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &output)
			sink := &captureLogSink{}
			service := NewMaintenanceService(MaintenanceDependencies{Diagnostics: MaintenanceDiagnostics(sink, protector, root.Slog())})
			prefix := strings.Repeat("x", maxDiagnosticErrorBytes-15)
			err := errors.New(prefix + secret + "界 beyond the cap")
			expected := prefix + observability.CredentialProtectionRedacted + "..."

			NewMaintenanceScheduler(service, root.Slog()).logTurnFailure(ctx, err)
			var fields map[string]any
			require.NoError(t, json.Unmarshal(output.Bytes(), &fields))
			require.Equal(t, expected, fields["error"])
			require.True(t, utf8.ValidString(expected))
			require.LessOrEqual(t, len(expected), maxDiagnosticErrorBytes)

			claim := contract.MaintenanceClaim{ID: uuid.NewString(), RunID: uuid.NewString(), TeamID: uuid.NewString()}
			service.recordFailureDiagnostics(ctx, claim, "assignment", contract.OrganizationResult{}, "maintenance_failure", err, nil)
			require.Len(t, sink.records, 1)
			require.Equal(t, "topic_failure_capture", sink.records[0].Message)
			require.Equal(t, expected, sink.records[0].Attrs["error"])
		})
	}
}

type maintenancePreparationRepository struct {
	contract.MaintenanceRepository
	turn         contract.MaintenanceTurn
	noTurn       bool
	refusal      string
	discoveryErr error
	batchErr     error
}

func (*maintenancePreparationRepository) CurrentMaintenanceWindow(context.Context, time.Time) (*contract.MaintenanceWindow, error) {
	return nil, nil
}

func (*maintenancePreparationRepository) EnsureMaintenanceWindow(_ context.Context, policy domain.TopicMaintenanceConfig, _ time.Time) (*contract.MaintenanceWindow, error) {
	return &contract.MaintenanceWindow{ID: uuid.NewString(), Policy: policy}, nil
}

func (repository *maintenancePreparationRepository) ClaimMaintenanceTurn(context.Context, string, time.Time, time.Duration) (*contract.MaintenanceTurn, error) {
	if repository.noTurn {
		return nil, nil
	}
	return &repository.turn, nil
}

func (repository *maintenancePreparationRepository) DiscoverMaintenance(context.Context, contract.MaintenanceTurn, int) (contract.MaintenanceDiscoveryResult, error) {
	return contract.MaintenanceDiscoveryResult{}, repository.discoveryErr
}

func (repository *maintenancePreparationRepository) ClaimMaintenanceBatch(ctx context.Context, _ contract.MaintenanceTurn, _ string, _ time.Time) (*contract.MaintenanceClaim, error) {
	if repository.refusal != "" {
		contract.RecordMaintenanceRefusal(ctx, "assignment", repository.refusal)
	}
	return nil, repository.batchErr
}

func (*maintenancePreparationRepository) ReleaseMaintenanceTurn(context.Context, contract.MaintenanceTurn) error {
	return nil
}

func (*maintenancePreparationRepository) RecordMaintenanceFailure(context.Context, string, string, time.Time) error {
	return nil
}

func TestMaintenancePreparationFailureDiagnostics(t *testing.T) {
	const secret = "synthetic-preparation-credential"
	storageErr := errors.New("database preparation failed: " + secret)
	for _, test := range []struct {
		name       string
		failure    error
		batchClaim bool
		capture    bool
	}{
		{name: "discovery", failure: storageErr, capture: true},
		{name: "batch claim", failure: storageErr, batchClaim: true, capture: true},
		{name: "paused", failure: contract.ErrMaintenancePaused, batchClaim: true},
		{name: "disabled", failure: contract.ErrMaintenanceDisabled},
		{name: "window closed", failure: contract.ErrWindowClosed, batchClaim: true},
		{name: "canceled", failure: context.Canceled},
	} {
		t.Run(test.name, func(t *testing.T) {
			turn := contract.MaintenanceTurn{RunID: uuid.NewString(), TeamID: uuid.NewString()}
			repository := &maintenancePreparationRepository{turn: turn}
			if test.batchClaim {
				repository.batchErr = test.failure
			} else {
				repository.discoveryErr = test.failure
			}
			sink := &captureLogSink{}
			service := NewMaintenanceService(MaintenanceDependencies{
				Repository:   repository,
				Config:       testConfig(true),
				DefaultModel: "fixture-model",
				Diagnostics:  MaintenanceDiagnostics(sink, observability.NewCredentialProtector(secret), nil),
				Organizer: func(model string, contextWindowTokens int64, _ assessment.AttemptAccounting) *Service {
					return NewService(nil, assessment.NewProvider(nil, model, assessor.DefaultSemanticAssessmentLimits(), int(contextWindowTokens)))
				},
			})
			work, progress, err := service.prepareTurn(t.Context())
			require.ErrorIs(t, err, test.failure)
			require.Nil(t, work)
			require.True(t, progress)
			if !test.capture {
				require.Empty(t, sink.records)
				return
			}
			require.Len(t, sink.records, 1)
			record := sink.records[0]
			require.Equal(t, "topic_failure_capture", record.Message)
			require.Equal(t, turn.TeamID, record.TeamID)
			require.Equal(t, turn.RunID, record.Attrs["run_id"])
			require.Equal(t, turn.RunID, record.Attrs["reference_id"])
			require.Equal(t, "", record.Attrs["batch_id"])
			require.Equal(t, "preparation", record.Attrs["stage"])
			require.Equal(t, "maintenance_failure", record.Attrs["failure_code"])
			require.Equal(t, "database preparation failed: "+observability.CredentialProtectionRedacted, record.Attrs["error"])
		})
	}
}

func logEvents(t *testing.T, output *bytes.Buffer, message string) []map[string]any {
	t.Helper()
	var events []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var fields map[string]any
		require.NoError(t, json.Unmarshal(line, &fields))
		if fields["msg"] == message {
			events = append(events, fields)
		}
	}
	return events
}

// TestTopicSchedulerLogsTickWhenCapacityFull runs one scheduler pass in which
// every team lease is taken, so no turn is claimed, and expects exactly one
// tick that says so.
func TestTopicSchedulerLogsTickWhenCapacityFull(t *testing.T) {
	service := NewMaintenanceService(MaintenanceDependencies{
		Repository:   &maintenancePreparationRepository{noTurn: true},
		Config:       testAssignmentSettings{Enabled: true, ContextWindowTokens: 500000, MaxConcurrency: 1},
		DefaultModel: "fixture-model",
		Organizer: func(model string, contextWindowTokens int64, _ assessment.AttemptAccounting) *Service {
			return NewService(nil, assessment.NewProvider(nil, model, assessor.DefaultSemanticAssessmentLimits(), int(contextWindowTokens)))
		},
	})
	var output bytes.Buffer
	NewMaintenanceScheduler(service, slog.New(slog.NewJSONHandler(&output, nil))).run(t.Context())
	ticks := logEvents(t, &output, "topic maintenance tick")
	require.Len(t, ticks, 1)
	require.Equal(t, "INFO", ticks[0]["level"])
	require.EqualValues(t, 1, ticks[0]["turns"])
	require.EqualValues(t, 0, ticks[0]["admitted"])
	require.EqualValues(t, 1, ticks[0]["blocked"])
	require.GreaterOrEqual(t, ticks[0]["duration_ms"].(float64), float64(0))

	output.Reset()
	NewMaintenanceScheduler(NewMaintenanceService(MaintenanceDependencies{Config: testConfig(false)}), slog.New(slog.NewJSONHandler(&output, nil))).run(t.Context())
	require.Len(t, logEvents(t, &output, "topic maintenance tick"), 1, "a disabled pass still reports its tick")
}

func TestTopicLockWaitObserverWarnsAtTenSeconds(t *testing.T) {
	require.Nil(t, MaintenanceLockWaits(nil))
	var output bytes.Buffer
	observe := MaintenanceLockWaits(slog.New(slog.NewJSONHandler(&output, nil)))
	wait := contract.LockWait{Lock: "team", Phase: "batch_completion", Stage: "assignment", TeamID: "team-1", RunID: "run-1", BatchID: "batch-1"}
	wait.Wait = 1500 * time.Millisecond
	observe(t.Context(), wait)
	wait.Wait = 10 * time.Second
	observe(t.Context(), wait)
	events := logEvents(t, &output, "topic maintenance lock wait")
	require.Len(t, events, 2)
	require.Equal(t, "INFO", events[0]["level"])
	require.Equal(t, "WARN", events[1]["level"])
	require.EqualValues(t, 1500, events[0]["wait_ms"])
	require.EqualValues(t, 10000, events[1]["wait_ms"])
	for key, value := range map[string]string{"lock": "team", "phase": "batch_completion", "stage": "assignment", "team_id": "team-1", "run_id": "run-1", "batch_id": "batch-1"} {
		require.Equal(t, value, events[1][key], key)
	}
}

func TestTopicMaintenancePreparationReportsAdmission(t *testing.T) {
	refused := &contract.MaintenanceAdmission{Reason: contract.MaintenanceTeamLocked, Stage: "community"}
	for _, test := range []struct {
		name      string
		work      *maintenanceWork
		admission *contract.MaintenanceAdmission
		err       error
		want      maintenancePreparationAdmission
	}{
		{"assignment admitted", &maintenanceWork{}, refused, nil, maintenancePreparationAdmission{contract.MaintenanceAdmitted, "assignment"}},
		{"community admitted", &maintenanceWork{claim: contract.MaintenanceClaim{Kind: "community"}}, &contract.MaintenanceAdmission{}, nil, maintenancePreparationAdmission{contract.MaintenanceAdmitted, "community"}},
		{"embedding admitted", &maintenanceWork{embedding: &contract.TopicEmbeddingBatch{}}, &contract.MaintenanceAdmission{}, nil, maintenancePreparationAdmission{contract.MaintenanceAdmitted, "topic_embedding"}},
		{"stale claim", nil, &contract.MaintenanceAdmission{}, contract.ErrSourceStale, maintenancePreparationAdmission{contract.MaintenanceStale, "consolidation"}},
		{"refused claim", nil, refused, nil, maintenancePreparationAdmission{contract.MaintenanceTeamLocked, "community"}},
		{"no work", nil, &contract.MaintenanceAdmission{}, nil, maintenancePreparationAdmission{contract.MaintenanceNoWork, ""}},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, preparationAdmission(test.work, test.admission, "consolidation", test.err))
		})
	}
}

func TestTopicFailurePayloadPacksChunksWithinRecordBudget(t *testing.T) {
	sink := &captureLogSink{}
	capture := MaintenanceDiagnostics(sink, observability.NewCredentialProtector(), nil)
	// Quotes and newlines expand under JSON escaping, so packing must measure
	// the marshaled record rather than the raw body.
	request := []byte(strings.Repeat(`{"text":"line \"quoted\"\n"} `, 1800))
	response := []byte(`{"error":"short"}`)
	claim := contract.MaintenanceClaim{ID: uuid.NewString(), RunID: uuid.NewString(), TeamID: uuid.NewString(), Kind: "assignment"}
	require.NoError(t, capture.RecordFailure(t.Context(), claim, contract.OrganizationResult{FailureCode: "provider_unavailable"},
		[]modelprovider.ProviderExchange{{Component: "organizer", Model: "fixture-model", RequestBody: request, ResponseBody: response, CaptureState: "captured"}}))

	unpacked := len(observability.ChunkProtectedDiagnosticBody(request, modelprovider.MaxProviderDiagnosticBodyBytes))
	bodies := map[string][]observability.DiagnosticBodyChunk{}
	var manifest map[string]any
	payloads := 0
	for _, record := range sink.records {
		encoded, err := json.Marshal(record.Attrs)
		require.NoError(t, err)
		require.LessOrEqual(t, len(encoded), observability.MaxOperationMetadataBytes)
		switch record.Message {
		case "topic_failure_capture":
			manifest = record.Attrs
		case "topic_failure_payload":
			payloads++
			var chunk observability.DiagnosticBodyChunk
			raw, err := json.Marshal(record.Attrs["payload_chunk"])
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(raw, &chunk))
			direction := record.Attrs["direction"].(string)
			bodies[direction] = append(bodies[direction], chunk)
		}
	}
	require.NotNil(t, manifest)
	require.EqualValues(t, payloads, manifest["record_count"])
	for direction, original := range map[string][]byte{"request": request, "response": response} {
		chunks := bodies[direction]
		var joined strings.Builder
		for index, chunk := range chunks {
			require.Equal(t, index, chunk.Index)
			require.Equal(t, len(chunks), chunk.Count)
			require.Equal(t, chunks[0].SHA256, chunk.SHA256)
			joined.WriteString(chunk.Body)
		}
		require.Equal(t, string(original), joined.String(), direction)
		digest := sha256.Sum256(original)
		require.Equal(t, hex.EncodeToString(digest[:]), chunks[0].SHA256)
	}
	require.Greater(t, unpacked, 10)
	require.Less(t, len(bodies["request"]), unpacked/3, "consecutive chunks must be packed into fewer records")
	require.Len(t, bodies["response"], 1)
}

// TestTopicMaintenanceEventsReachConsoleAndSink runs the lock-wait, tick and
// preparation admission events through the real root logger at INFO with an
// attached sink: each reaches the console as JSON and the sink, DEBUG is
// filtered, and configured credentials are protected.
func TestTopicMaintenanceEventsReachConsoleAndSink(t *testing.T) {
	const secret = "synthetic-topic-credential"
	var console bytes.Buffer
	root := observability.NewConsoleWithProtector(slog.LevelInfo, observability.NewCredentialProtector(secret), &console)
	sink := &captureLogSink{}
	require.NoError(t, root.AttachSink(sink))
	logger := root.Slog()
	logger.Debug("topic_maintenance_debug_probe")

	MaintenanceLockWaits(logger)(t.Context(), contract.LockWait{Lock: "team", Phase: "phase " + secret, Stage: "assignment",
		TeamID: uuid.NewString(), RunID: uuid.NewString(), BatchID: uuid.NewString(), Wait: 2 * time.Second})
	turn := contract.MaintenanceTurn{RunID: uuid.NewString(), TeamID: uuid.NewString()}
	repository := &maintenancePreparationRepository{turn: turn, refusal: contract.MaintenanceTeamLocked}
	service := NewMaintenanceService(MaintenanceDependencies{
		Repository: repository, Config: testAssignmentSettings{Enabled: true, ContextWindowTokens: 500000, MaxConcurrency: 1},
		DefaultModel: "fixture-model", Logger: logger,
		Organizer: func(model string, contextWindowTokens int64, _ assessment.AttemptAccounting) *Service {
			return NewService(nil, assessment.NewProvider(nil, model, assessor.DefaultSemanticAssessmentLimits(), int(contextWindowTokens)))
		},
	})
	NewMaintenanceScheduler(service, logger).run(t.Context())

	sink.mu.Lock()
	defer sink.mu.Unlock()
	persisted := map[string]observability.LogRecord{}
	for _, record := range sink.records {
		require.NotEqual(t, "DEBUG", record.Severity, "DEBUG must be filtered at INFO")
		persisted[record.Message] = record
	}
	for _, message := range []string{"topic maintenance lock wait", "topic maintenance tick", "topic maintenance preparation"} {
		record, ok := persisted[message]
		require.True(t, ok, "%s must reach the sink", message)
		require.Equal(t, "INFO", record.Severity, message)
		require.Contains(t, console.String(), `"msg":"`+message+`"`)
	}
	require.Equal(t, "team", persisted["topic maintenance lock wait"].Attrs["lock"])
	require.Equal(t, contract.MaintenanceTeamLocked, persisted["topic maintenance preparation"].Attrs["admission"])
	require.Equal(t, "assignment", persisted["topic maintenance preparation"].Attrs["stage"])
	require.NotContains(t, console.String(), "topic_maintenance_debug_probe")
	require.NotContains(t, console.String(), secret)
	for _, line := range bytes.Split(bytes.TrimSpace(console.Bytes()), []byte("\n")) {
		var fields map[string]any
		require.NoError(t, json.Unmarshal(line, &fields), "console output must be JSON")
	}
}

func TestMaintenanceStorageTimeoutDoesNotReplayProviderWork(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	timeout := context.DeadlineExceeded
	// A provider timeout permits a retry. The same cause after dispatch
	// cannot establish whether accounting or publication committed.
	due := workFailure(timeout).Next("topic_embedding", 1, now)
	require.NotNil(t, due)
	require.Equal(t, now.Add(time.Minute), *due)
	for _, tc := range []struct {
		stage        error
		reason, hint string
	}{
		{contract.ErrAccounting, "accounting_unavailable", "recorded usage"},
		{errPublicationUnconfirmed, "publication_unconfirmed", "current output"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			err := maintenanceStorageError(tc.stage, timeout)
			require.ErrorIs(t, err, timeout)
			require.ErrorIs(t, err, tc.stage)
			failure := workFailure(err)
			require.Equal(t, tc.reason, failure.Reason)
			require.Contains(t, workRemedy(failure.Reason), tc.hint)
			for _, stage := range []string{"topic_embedding", "consolidation", "community"} {
				require.Nil(t, failure.Next(stage, 1, now), stage)
			}
		})
	}
}

func TestMaintenancePermanentExchangeBlocksTaskRetry(t *testing.T) {
	transient := &modelprovider.ProviderError{StatusCode: http.StatusServiceUnavailable}
	denied := &modelprovider.ProviderError{StatusCode: http.StatusUnauthorized, FailureClass: modelprovider.ProviderFailureClassHTTPClient}
	require.True(t, workFailure(transient).Transient)
	for _, failures := range [][]error{{transient, denied}, {denied, transient}} {
		task := &modelprovider.DecisionExchangeFailures{Primary: failures[0], Failures: failures}
		failure := workFailure(task)
		require.Equal(t, "provider_authentication_failed", failure.Reason)
		require.Nil(t, failure.Next("consolidation", 1, time.Now()))
		require.Contains(t, workRemedy(failure.Reason), "credentials")
	}
}

func TestMaintenanceWorkRemediesDistinguishRecoveryPaths(t *testing.T) {
	for _, tc := range []struct{ reason, guidance string }{
		{"ambiguous_assignment", "not a failed run"},
		{"pending_assignment", "maintenance slot"},
		{"pending_equivalence", "current Evidence vector"},
		{"evidence_embedding_unavailable", "indexing"},
		{"missing_vector", "provider contact is unknown"},
		{"embedding_input_rejected", "batch size limits"},
		{"embedding_batch_blocked", "embedding succeeded"},
		{"embedding_connection_failed", "TLS certificate"},
		{"pending_seed", "Completed pairs are reused"},
		{"membership_repair", "repair its failed run first"},
		{"pending_publication", "without another model call"},
		{"pending_placement", "hierarchy checks"},
		{"community_hierarchy_conflict", "cycles and hierarchy depth"},
		{"in_progress", "Wait for the current batch"},
		{"stale_input", "newer published result"},
		{"history_unavailable", "protected logs"},
	} {
		require.Contains(t, workRemedy(tc.reason), tc.guidance, tc.reason)
	}
}
