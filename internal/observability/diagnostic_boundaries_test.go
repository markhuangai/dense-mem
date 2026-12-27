package observability

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/modelprovider"
)

func TestCredentialSnapshotScalarBoundaries(t *testing.T) {
	protector := NewCredentialProtector()
	for _, v := range []any{nil, true, int32(-32), uint64(math.MaxUint64), float32(0.25), json.Number("1234"), "quote\"\n界", map[string]any{"nested": []any{false, nil}}} {
		raw, err := json.Marshal(v)
		require.NoError(t, err)
		at := protector.Snapshot(v, len(raw))
		require.Empty(t, at.UnavailableReason, "%T", v)
		encoded, err := json.Marshal(at.Value)
		require.NoError(t, err)
		require.Equal(t, raw, encoded)
		require.NotEmpty(t, protector.Snapshot(v, len(raw)-1).UnavailableReason, "%T", v)
	}
	const synthetic = "12345678912345"
	masked := NewCredentialProtector(synthetic).Snapshot(json.Number(synthetic), 512)
	require.Empty(t, masked.UnavailableReason)
	require.NotContains(t, masked.Value, synthetic)
	for _, bad := range []any{math.NaN(), math.Inf(1), json.Number("not-a-number")} {
		require.NotEmpty(t, protector.Snapshot(bad, 512).UnavailableReason)
	}
}

func TestMCPDiagnosticTransportFailures(t *testing.T) {
	var out bytes.Buffer
	protector := NewCredentialProtector()
	logger := NewConsoleWithProtector(slog.LevelDebug, protector, &out).ContextSlog()
	observer := NewMCPObserver([]string{"recall_memory", "remember"}, NewPrometheusMetrics(), nil)
	now := time.Now()
	ctx, call := observer.Start(t.Context(), "recall_memory", now, logger)
	ctx = WithExchangeScope(ctx, ExchangeScope{ExchangeID: "fixture", TeamID: "team"})
	RecordMCPStage(ctx, "assessment_http", now, nil)
	require.Len(t, call.intervals, 1)
	require.Equal(t, "fixture", call.intervals[0].Exchange)
	for _, replay := range []bool{true, false} {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.test/embeddings", strings.NewReader("sensitive-body"))
		require.NoError(t, err)
		if replay {
			req.GetBody = func() (io.ReadCloser, error) { return nil, errors.New("body cannot be reopened") }
		} else {
			req.GetBody = nil
		}
		client := DiagnosticHTTPClient(&http.Client{Transport: diagnosticTestTransport(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			got, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.Equal(t, "sensitive-body", string(got))
			return &http.Response{StatusCode: http.StatusBadGateway}, nil
		})}, logger, protector)
		resp, err := client.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusBadGateway, resp.StatusCode)
	}
	require.Len(t, call.intervals, 3)
	for _, interval := range call.intervals[1:] {
		require.Equal(t, "embedding_http", interval.Stage)
		require.Equal(t, "error", interval.Outcome)
	}
	call.Finish(ctx, time.Now(), "tool_error")
	require.NotContains(t, out.String(), "sensitive-body")
	require.Contains(t, out.String(), "unavailable")
	require.Contains(t, out.String(), "no_response")
	other, write := observer.Start(t.Context(), "remember", now, logger)
	RecordMCPStage(other, "assessment_http", now, nil)
	require.Empty(t, write.intervals)
	write.Finish(other, time.Now(), "success")
}

func TestDecisionDiagnosticSeverityAndLimits(t *testing.T) {
	for action, severity := range map[string]string{"fail_required_task": "ERROR", "retain_original_ranking": "WARN", "accept": "INFO"} {
		var output bytes.Buffer
		logger := NewConsoleWithProtector(slog.LevelInfo, NewCredentialProtector(), &output)
		// Exercise both the legacy logging interface and the context-aware logger.
		for _, sink := range []LogProvider{struct{ LogProvider }{logger}, logger} {
			output.Reset()
			LogDecisionStage(t.Context(), sink, "operation", modelprovider.DecisionStage{Action: action})
			require.Contains(t, output.String(), severity)
			require.Contains(t, output.String(), "decision.policy.completed")
			require.NotContains(t, output.String(), "decision.policy.answers")
		}
	}
	require.Contains(t, string(DecisionLogValue(math.NaN())), "diagnostic_encoding_failed")
	require.Contains(t, string(DecisionLogValue(strings.Repeat("x", MaxOperationMetadataBytes/4))), "diagnostic_body_limit")
	_, err := NewOTLP(t.Context(), nil, OTLPOptions{})
	require.ErrorContains(t, err, "requires telemetry")
}

func TestDiagnosticSnapshotCutsBetweenExchangeBodies(t *testing.T) {
	const limit = modelprovider.MaxProviderDiagnosticBodyBytes
	body := make([]byte, limit)
	for _, size := range []int{1, limit} {
		r := NewProviderExchangeRecorder(nil)
		for n := 0; n < MaxProviderDiagnosticSnapshotBytes/limit-1; n++ {
			r.exchanges = append(r.exchanges, modelprovider.ProviderExchange{ResponseBody: body})
		}
		r.exchanges = append(r.exchanges, modelprovider.ProviderExchange{RequestBody: body[:2]}, modelprovider.ProviderExchange{RequestBody: body[:size], ResponseBody: body})
		snapshot := r.Snapshot()
		last := snapshot[len(snapshot)-1]
		require.Equal(t, "truncated", last.CaptureState)
		require.Len(t, last.RequestBody, min(size, limit-2))
		require.Equal(t, limit-2, len(last.RequestBody)+len(last.ResponseBody))
		require.Len(t, r.exchanges[len(snapshot)-1].ResponseBody, limit)
	}
}
