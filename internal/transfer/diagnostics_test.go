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
