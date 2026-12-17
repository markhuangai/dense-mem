package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
)

func TestSplitEvaluationProviderUsageFieldReceipts(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		split       bool
		want        string
	}{
		{"split_missing_output", `"usage":{"prompt_tokens":7,"total_tokens":7},`, true,
			`{"attempts":1,"available":0,"unavailable":0,"partial":1,"reported_input_tokens":7,"reported_output_tokens":0,"reported_total_tokens":7,"reported_input_attempts":1,"reported_total_attempts":1}`},
		{"split_explicit_zero_output", `"usage":{"prompt_tokens":7,"completion_tokens":0,"total_tokens":7},`, true,
			`{"attempts":1,"available":1,"unavailable":0,"partial":0,"reported_input_tokens":7,"reported_output_tokens":0,"reported_total_tokens":7,"reported_input_attempts":1,"reported_output_attempts":1,"reported_total_attempts":1}`},
		{"split_null_and_missing", `"usage":{"prompt_tokens":null,"completion_tokens":null,"total_tokens":0},`, true,
			`{"attempts":1,"available":0,"unavailable":0,"partial":1,"reported_input_tokens":0,"reported_output_tokens":0,"reported_total_tokens":0,"reported_total_attempts":1}`},
		{"split_no_usage", "", true,
			`{"attempts":1,"available":0,"unavailable":1,"partial":0,"reported_input_tokens":0,"reported_output_tokens":0,"reported_total_tokens":0}`},
		{"legacy_missing_output", `"usage":{"prompt_tokens":7,"total_tokens":7},`, false,
			`{"attempts":1,"available":0,"unavailable":0,"partial":1,"reported_input_tokens":7,"reported_output_tokens":0,"reported_total_tokens":7}`},
		{"legacy_explicit_zero_output", `"usage":{"prompt_tokens":7,"completion_tokens":0,"total_tokens":7},`, false,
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
			ctx := context.WithValue(t.Context(), searchLogKey{}, &searchLogs{split: tc.split, answers: true})
			got := map[string]evalharness.UsageTotals{}
			require.NoError(t, logReader(ctx, &source, capture, got))
			require.Len(t, got, 1)
			encoded, err := json.Marshal(got["embedding"])
			require.NoError(t, err)
			require.Equal(t, tc.want, string(encoded))
		})
	}
}
