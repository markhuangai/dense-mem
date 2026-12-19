package observability

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/stretchr/testify/require"
)

func TestEvidenceOnlyUnitAuthenticationSecretsRemainSeparateFromLoggedCorrelation(t *testing.T) {
	const apiKey, password = "configured-api-key-canary", "configured-database-password-canary"
	ctx := WithAuthenticationSecrets(t.Context(), apiKey, password)
	require.Empty(t, correlation.FromContext(ctx))
	const id = "d9f96a34-1a70-43df-a6bd-b72e614ab22c"
	ctx = correlation.WithID(ctx, id)
	var console bytes.Buffer
	logger := NewWithHandler(slog.NewJSONHandler(&console, &slog.HandlerOptions{Level: slog.LevelDebug}))
	LogDiagnosticBody(ctx, logger.ContextSlog(), NewCredentialProtector(apiKey, password), "ai_exchange_payload",
		[]byte(`{"message":"exact admitted text","password":"ordinary admitted value","authentication":"`+apiKey+`","credential":"`+password+`"}`), 1<<20)
	require.NotContains(t, console.String(), apiKey)
	require.NotContains(t, console.String(), password)
	require.Contains(t, console.String(), id)
	require.Contains(t, console.String(), "exact admitted text")
	require.Contains(t, console.String(), "ordinary admitted value")
	require.Contains(t, console.String(), CredentialProtectionRedacted)
}

func TestDebugPayloadsStayOutOfPortalOperationLogs(t *testing.T) {
	var console bytes.Buffer
	logger := NewWithHandler(slog.NewJSONHandler(&console, &slog.HandlerOptions{Level: slog.LevelDebug}))
	sink := &recordingLogSink{}
	require.NoError(t, logger.AttachSink(sink))
	LogDiagnosticBody(context.Background(), logger.ContextSlog(), NewCredentialProtector(), "ai_exchange_payload", []byte(`{"messages":"successful body canary"}`), 1<<20)
	logger.InfoContext(context.Background(), "operation_completed", String("outcome", "completed"))
	require.Contains(t, console.String(), "successful body canary")
	require.Len(t, sink.records, 1)
	require.Equal(t, "operation_completed", sink.records[0].Message)
	encoded, err := json.Marshal(sink.records)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "successful body canary")
}

func TestDiagnosticChunksProtectBeforeSplittingAndPreserveWireText(t *testing.T) {
	secret := "actual-configured-key"
	body := strings.Repeat("x", 2040) + secret + ` {"secret":"ordinary content"} {not json}` + strings.Repeat("\u0001", 3000)
	chunks := CaptureDiagnosticBody(context.Background(), NewCredentialProtector(secret), []byte(body), 1<<20)
	var got strings.Builder
	for index, chunk := range chunks {
		require.Equal(t, index, chunk.Index)
		require.Equal(t, len(chunks), chunk.Count)
		require.Equal(t, "captured", chunk.State)
		encoded, err := json.Marshal(map[string]any{"payload_chunk": chunk, "team_id": strings.Repeat("a", 36), "run_id": strings.Repeat("b", 36)})
		require.NoError(t, err)
		require.Less(t, len(encoded), MaxOperationMetadataBytes)
		require.NotContains(t, string(encoded), secret)
		got.WriteString(chunk.Body)
	}
	require.Equal(t, strings.ReplaceAll(body, secret, CredentialProtectionRedacted), got.String())
	digest := sha256.Sum256([]byte(got.String()))
	require.Equal(t, hex.EncodeToString(digest[:]), chunks[0].SHA256)
}

func TestProtectedDiagnosticChunksKeepBoundsAndUTF8(t *testing.T) {
	for _, test := range []struct {
		body   []byte
		limit  int
		reason CredentialProtectionUnavailableReason
	}{
		{nil, 0, CredentialProtectionAvailable},
		{[]byte(strings.Repeat("é😀", 1000) + CredentialProtectionRedacted), 1 << 20, CredentialProtectionAvailable},
		{[]byte("retained"), 0, CredentialProtectionBodyBudgetExceeded},
		{[]byte("retained"), 1, CredentialProtectionBodyBudgetExceeded},
		{[]byte{0xff}, 100, CredentialProtectionInvalidEncoding},
	} {
		chunks := ChunkProtectedDiagnosticBody(test.body, test.limit)
		var body strings.Builder
		for index, chunk := range chunks {
			require.Equal(t, index, chunk.Index)
			require.Equal(t, len(chunks), chunk.Count)
			require.Equal(t, len(test.body), chunk.OriginalBytes)
			require.Equal(t, int(test.reason), chunk.Reason)
			if test.reason != CredentialProtectionAvailable {
				require.Equal(t, "unavailable", chunk.State)
				require.Empty(t, chunk.Body)
				continue
			}
			require.Equal(t, "captured", chunk.State)
			require.True(t, utf8.ValidString(chunk.Body))
			body.WriteString(chunk.Body)
		}
		if test.reason == CredentialProtectionAvailable {
			require.Equal(t, string(test.body), body.String())
			digest := sha256.Sum256(test.body)
			require.Equal(t, hex.EncodeToString(digest[:]), chunks[0].SHA256)
		}
	}
}

type proofFixtureRejectsSerialization struct{ *CredentialProtector }

func (proofFixtureRejectsSerialization) CheckDiagnosticChunkSerialization([]DiagnosticBodyChunk, int, ...string) CredentialProtectionUnavailableReason {
	return CredentialProtectionFormattingFailed
}

func TestDiagnosticBodyProofDescribesFinalProtectedCapture(t *testing.T) {
	const canary = "synthetic-proof-redaction-canary"
	const event = "proof_fixture"
	protector := NewCredentialProtector()
	for _, tc := range []struct {
		name      string
		wire      string
		protector DiagnosticProtector
		limit     int
		level     slog.Level
		exact     bool
		captured  bool
		reason    string
	}{
		{"empty", "", nil, 0, slog.LevelDebug, true, true, ""},
		{"escaped wire text stays exact", `{"message":"preserve \u754c"}`, protector, 1 << 20, slog.LevelDebug, true, true, ""},
		{"protected replacement", "fixture content: " + canary, NewCredentialProtector(canary), 1 << 20, slog.LevelDebug, false, true, "protected_replacement"},
		{"body length limit", "sample", protector, 5, slog.LevelDebug, false, false, CredentialProtectionBodyBudgetExceeded.Code()},
		{"chunk serialization denied", "sample", proofFixtureRejectsSerialization{protector}, 1 << 20, slog.LevelDebug, false, false, CredentialProtectionFormattingFailed.Code()},
		{"debug disabled", "sample", protector, 1 << 20, slog.LevelInfo, false, false, "debug_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var console bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&console, &slog.HandlerOptions{Level: tc.level}))
			proof := LogDiagnosticBodyProof(t.Context(), logger, tc.protector, event, []byte(tc.wire), tc.limit)
			require.Equal(t, tc.exact, proof.Exact)
			require.Equal(t, tc.reason, proof.Reason)
			if tc.level != slog.LevelDebug {
				require.Empty(t, proof.SHA256)
				require.Empty(t, console.String())
				return
			}
			var logged struct {
				Message string              `json:"msg"`
				Chunk   DiagnosticBodyChunk `json:"payload_chunk"`
			}
			require.NoError(t, json.NewDecoder(&console).Decode(&logged))
			require.Equal(t, event, logged.Message)
			require.Equal(t, proof.SHA256, logged.Chunk.SHA256)
			if tc.captured {
				require.Len(t, proof.SHA256, 64)
				require.Equal(t, "captured", logged.Chunk.State)
				if tc.exact {
					require.Equal(t, tc.wire, logged.Chunk.Body)
				} else {
					require.NotContains(t, logged.Chunk.Body, canary)
					require.Contains(t, logged.Chunk.Body, CredentialProtectionRedacted)
				}
			} else {
				require.Empty(t, proof.SHA256)
				require.Equal(t, "unavailable", logged.Chunk.State)
				require.Empty(t, logged.Chunk.Body)
				require.Equal(t, tc.reason, logged.Chunk.ReasonCode)
			}
		})
	}
}

func TestExactDiagnosticBodyMatchUsesOrderedChunksAndExactBounds(t *testing.T) {
	body := []byte(strings.Repeat("p", 2047) + "界tail")
	chunks := ChunkProtectedDiagnosticBody(body, 4096)
	require.Len(t, chunks, 2)
	require.Len(t, chunks[0].Body, 2047, "a UTF-8 rune spans the nominal boundary")
	require.True(t, exactDiagnosticBodyMatch(body, chunks))
	require.False(t, exactDiagnosticBodyMatch(body, nil))
	require.False(t, exactDiagnosticBodyMatch(body, []DiagnosticBodyChunk{chunks[1], chunks[0]}))

	changed := chunks[1]
	changed.Body = "界tale"
	require.Len(t, changed.Body, len(chunks[1].Body))
	require.False(t, exactDiagnosticBodyMatch(body, []DiagnosticBodyChunk{chunks[0], changed}))

	for _, original := range [][]byte{body[:len(body)-1], append(bytes.Clone(body), 'x')} {
		left, right := chunks[0], chunks[1]
		left.OriginalBytes, right.OriginalBytes = len(original), len(original)
		require.False(t, exactDiagnosticBodyMatch(original, []DiagnosticBodyChunk{left, right}))
	}
}

func TestCredentialProtectorProtectDiagnosticBytesPreservesBoundedCaptureStates(t *testing.T) {
	protector := NewCredentialProtector("configured-secret")

	body, reason := protector.ProtectDiagnosticBytes(nil, 128)
	require.Empty(t, body)
	require.Equal(t, CredentialProtectionAvailable, reason)

	body, reason = protector.ProtectDiagnosticBytes([]byte(`{"message":"configured-secret"}`), 128)
	require.Equal(t, CredentialProtectionAvailable, reason)
	require.Contains(t, string(body), CredentialProtectionRedacted)
	require.NotContains(t, string(body), "configured-secret")

	body, reason = protector.ProtectDiagnosticBytes([]byte("provider failed: configured-secret"), 128)
	require.Equal(t, CredentialProtectionAvailable, reason)
	require.Contains(t, string(body), CredentialProtectionRedacted)

	body, reason = protector.ProtectDiagnosticBytes([]byte(`{"message":"too large"}`), 2)
	require.Nil(t, body)
	require.Equal(t, CredentialProtectionEncodedBudgetExceeded, reason)

	body, reason = protector.ProtectDiagnosticBytes([]byte(strings.Repeat(" ", 129)+`{}`), 128)
	require.Nil(t, body)
	require.Equal(t, CredentialProtectionEncodedBudgetExceeded, reason)

	body, reason = protector.ProtectDiagnosticBytes([]byte(`{}`), 0)
	require.Nil(t, body)
	require.Equal(t, CredentialProtectionInvalidBudget, reason)
}

func TestCredentialProtectorProtectDiagnosticBytesReportsUnavailableProtection(t *testing.T) {
	protector := NewCredentialProtector(strings.Repeat("x", MaxCredentialSecretBytes+1))
	body, reason := protector.ProtectDiagnosticBytes([]byte(`{"message":"admitted"}`), 128)
	require.Nil(t, body)
	require.Equal(t, CredentialProtectionSecretTooLong, reason)
}

func TestCredentialProtectorProtectDiagnosticBytesPreservesNumbersAndRejectsTrailingValues(t *testing.T) {
	protector := NewCredentialProtector()
	body, reason := protector.ProtectDiagnosticBytes([]byte(`{"value":9007199254740993}`), 128)
	require.Equal(t, CredentialProtectionAvailable, reason)
	require.Equal(t, `{"value":9007199254740993}`, string(body))

	body, reason = protector.ProtectDiagnosticBytes([]byte(`{"value":1} {"value":2}`), 128)
	require.Nil(t, body)
	require.Equal(t, CredentialProtectionFormattingFailed, reason)
}

func TestCredentialProtectorProtectDiagnosticBytesReportsUnavailableInvalidJSONProtection(t *testing.T) {
	protector := NewCredentialProtector(strings.Repeat("x", MaxCredentialSecretBytes+1))
	body, reason := protector.ProtectDiagnosticBytes([]byte("not-json"), 128)
	require.Nil(t, body)
	require.Equal(t, CredentialProtectionSecretTooLong, reason)
}
