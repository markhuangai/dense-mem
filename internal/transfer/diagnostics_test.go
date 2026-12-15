package transfer

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"context"
	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/observability"
	semantic "github.com/markhuangai/dense-mem/internal/semanticwrite/contract"
	"github.com/stretchr/testify/require"
)

type transferDiagnosticSink struct{ records []observability.LogRecord }

func (s *transferDiagnosticSink) WriteLog(_ context.Context, record observability.LogRecord) error {
	s.records = append(s.records, record)
	return nil
}

func TestTeamTransferRejectionDiagnosticsExcludeAuthorityAndUnverifiedFields(t *testing.T) {
	var console bytes.Buffer
	sink := &transferDiagnosticSink{}
	logger := observability.NewConsoleWithProtector(observability.LevelTrace, nil, &console)
	require.NoError(t, logger.AttachSink(sink))
	service := NewService(nil, nil, nil, nil, logger)
	reference, proof, submitted := "private-operator-reference-canary", "private-authority-proof-canary", "submitted-sensitive-value-canary"
	diagnostic := rejectionDiagnostic{Name: "transfer_peer_operation_rejected", Stage: "peer_operation", Admitted: true, Actor: Actor{IdentityID: uuid.New(), Class: "sso", Reference: reference, AuthorityVersion: proof}, PairingID: uuid.New(), JobID: uuid.New(), OperationID: uuid.New(), ExpectedVersion: Digest([]byte("server-issued-review")), ObservedVersion: submitted, ExpectedSchema: Digest([]byte("supported-schema")), ObservedSchema: submitted, ObservedProtocol: submitted, Purpose: submitted, HasAcknowledgements: true, RequiredAcknowledgements: []string{"search_rebuild"}, Acknowledgements: []string{"search_rebuild", submitted}, NextAction: "refresh_review"}
	ctx := correlation.WithID(t.Context(), uuid.NewString())
	service.rejection(ctx, time.Now(), diagnostic, ErrDenied)
	require.Len(t, sink.records, 1)
	require.Equal(t, "WARN", sink.records[0].Severity)
	require.Equal(t, "omitted", sink.records[0].Attrs["observed_version"])
	require.Equal(t, "unsupported", sink.records[0].Attrs["operation"])
	encoded, err := json.Marshal(sink.records)
	require.NoError(t, err)
	for _, secret := range []string{reference, proof, submitted} {
		require.False(t, strings.Contains(console.String(), secret), "console must exclude private or unverified values")
		require.False(t, strings.Contains(string(encoded), secret), "sink must exclude private or unverified values")
	}
	require.Contains(t, console.String(), "search_rebuild")
	require.Contains(t, console.String(), diagnostic.PairingID.String())
}

func TestTeamTransferInitialPeerRejectionOmitsSubmittedIdentifiers(t *testing.T) {
	var console bytes.Buffer
	logger := observability.NewConsoleWithProtector(observability.LevelTrace, nil, &console)
	service := NewService(nil, nil, nil, nil, logger)
	pairing, job, operation := uuid.New(), uuid.New(), uuid.New()
	service.rejection(t.Context(), time.Now(), rejectionDiagnostic{Name: "transfer_peer_rejected", Stage: "peer_admission", Reason: "transport_proof_invalid", PairingID: pairing, JobID: job, OperationID: operation}, ErrDenied)
	for _, id := range []uuid.UUID{pairing, job, operation} {
		require.False(t, strings.Contains(console.String(), id.String()), "initial security rejection must omit submitted IDs")
	}
	require.Contains(t, console.String(), "transport_proof_invalid")
}

func TestTeamTransferDiagnosticRecoveryActions(t *testing.T) {
	var console bytes.Buffer
	sink := &transferDiagnosticSink{}
	logger := observability.NewConsoleWithProtector(observability.LevelTrace, nil, &console)
	require.NoError(t, logger.AttachSink(sink))
	svc := NewService(nil, nil, nil, nil, logger)
	_, _, job, record := transferPrivacyFixture(t)
	job.Decision = "private-decision-canary"
	ctx := t.Context()
	for _, tc := range []struct{ reason, action string }{
		{"authorization_denied", "restore_or_reapprove_authority"},
		{"provider_outcome_unknown", "review_rebuild"},
		{"checkpoint_release_failed", "reread_checkpoint"},
	} {
		svc.workerLog(ctx, job, tc.reason, ErrDenied)
		require.Equal(t, tc.action, sink.records[len(sink.records)-1].Attrs["next_action"])
	}
	svc.workerLog(ctx, job, "peer_rate_wait", nil)
	require.Contains(t, console.String(), "wait_for_peer_capacity")
	svc.privacyLog(ctx, record, "peer_unreachable", &PeerFailure{Transient: true, Status: 503, Reason: "connection_failed"})
	require.Equal(t, "WARN", sink.records[len(sink.records)-1].Severity)
	svc.privacyLog(ctx, record, "invalid_inventory", ErrIntegrity)
	require.Equal(t, "ERROR", sink.records[len(sink.records)-1].Severity)
	require.NotContains(t, console.String(), job.Decision)
}

func TestTeamTransferDiagnosticComparisonBounds(t *testing.T) {
	var console bytes.Buffer
	sink := &transferDiagnosticSink{}
	logger := observability.NewConsoleWithProtector(observability.LevelTrace, nil, &console)
	require.NoError(t, logger.AttachSink(sink))
	svc := NewService(nil, nil, nil, nil, logger)
	code := "sso_setup_" + uuid.NewString()
	diagnostic := rejectionDiagnostic{Name: "transfer_peer_operation_rejected", Admitted: true,
		ExpectedPhase: Downloading, ObservedPhase: "private-phase-canary", ExpectedOrdinalKnown: true, HasOrdinal: true, ExpectedOrdinal: 2, ObservedOrdinal: 3,
		HasAcknowledgements: true, RequiredAcknowledgements: []string{code, "private-warning-canary"},
		Acknowledgements: []string{code, code, "private-warning-canary"}, ObservedFingerprint: strings.Repeat("z", 64), ObservedFingerprintVerified: true}
	for cause, reason := range map[error]string{ErrInvalid: "invalid_request", ErrIntegrity: "integrity_failed", ErrNotFound: "not_admitted"} {
		svc.rejection(t.Context(), time.Now(), diagnostic, cause)
		attrs := sink.records[len(sink.records)-1].Attrs
		require.Equal(t, reason, attrs["cause_class"])
		require.Equal(t, "unsupported", attrs["observed_phase"])
		require.Equal(t, "omitted", attrs["observed_fingerprint"])
		require.EqualValues(t, 1, attrs["duplicate_acknowledgements"])
		require.EqualValues(t, 1, attrs["acknowledgements_omitted"])
		require.EqualValues(t, 2, attrs["expected_ordinal"])
		require.EqualValues(t, 3, attrs["observed_ordinal"])
	}
	require.Contains(t, console.String(), code)
	require.NotContains(t, console.String(), "private-")
}

func TestTeamTransferBasicLoggerKeepsPayloadsPrivate(t *testing.T) {
	var console bytes.Buffer
	logger := struct{ observability.LogProvider }{observability.NewConsoleWithProtector(observability.LevelTrace, nil, &console)}
	svc := NewService(nil, nil, nil, nil, logger)
	_, _, job, record := transferPrivacyFixture(t)
	job.PreparedReceipt = "private-prepared-canary"
	record.LocalReceipt = "private-receipt-canary"
	ctx := t.Context()
	svc.workerLog(ctx, job, "step_finished", nil)
	svc.workerLog(ctx, job, "authorization_denied", ErrDenied)
	svc.partEvent(ctx, job, "transfer_part_committed", 1, 1024)
	svc.privacyLog(ctx, record, "peer_unreachable", ErrPeerUnavailable)
	svc.rejection(ctx, time.Now(), rejectionDiagnostic{Name: "transfer_peer_rejected"}, ErrInvalid)
	for _, name := range []string{"transfer_review_created", "transfer_comparison_page", "transfer_comparison_rejected"} {
		svc.event(ctx, name, job.Actor, job.PairingID, job.ID, "preview", "")
		require.Contains(t, console.String(), name)
	}
	rebuilder := NewSearchRebuilder(nil, nil, nil, logger)
	batch := &RebuildBatch{ID: uuid.New(), ConsentVersion: "reviewed"}
	batch.Plan.Documents = append(batch.Plan.Documents, semantic.Document{Text: "private-document-canary"})
	rebuilder.batchLog(ctx, job, batch, "transfer_rebuild_batch_started", nil, 0)
	rebuilder.batchLog(ctx, job, batch, "transfer_rebuild_batch_unknown", ErrProviderOutcomeUnknown, time.Second)
	for _, event := range []string{"transfer_worker_step", "transfer_part_committed", "transfer_privacy_pending", "transfer_peer_rejected", "transfer_rebuild_batch_unknown", "transfer_rebuild_batch_started"} {
		require.Contains(t, console.String(), event)
	}
	require.NotContains(t, console.String(), "canary")
}
