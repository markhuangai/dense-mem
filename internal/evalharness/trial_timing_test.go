package evalharness

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
)

func TestRecallTrialTimingEchoIsNotReaderInput(t *testing.T) {
	var logs bytes.Buffer
	c := &HTTPClient{BaseURL: "https://service", APIKey: "fixture", Capture: newRunnerCaptureFixture(&logs, "echo")}
	c.Client = &http.Client{Transport: importStatusTransport(func(req *http.Request) (*http.Response, error) {
		h := http.Header{}
		h.Set("X-Correlation-ID", uuid.NewString())
		return &http.Response{StatusCode: 200, Header: h, Body: io.NopCloser(strings.NewReader(`{"result":{"structuredContent":{"results":[]}}}`))}, nil
	})}
	args := map[string]any{"query": "same text"}
	var prior string
	for _, name := range []string{"recall_memory", "recall_memory", "trace_memory"} {
		call := memoryCall(t.Context(), c, name, args)
		require.NoError(t, uuid.Validate(call.CorrelationID))
		require.NotEqual(t, prior, call.CorrelationID)
		prior = call.CorrelationID
		body, err := readerMessage("question", "multi_turn", []MemoryCall{call})
		require.NoError(t, err)
		require.NotContains(t, string(body), prior)
		call.CorrelationID = ""
		again, err := readerMessage("question", "multi_turn", []MemoryCall{call})
		require.NoError(t, err)
		require.Equal(t, body, again)
	}
}

func TestRecallTrialTimingInterleaved524ProtectedConsole(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		capture := newRunnerCaptureFixture(&logs, "test-hotpotqa-single")
		const secret = "request-credential-canary-trial"
		const text = "Exact admitted text. Never trim.  "
		ctx := observability.WithAuthenticationSecrets(t.Context(), secret)
		encoded := base64.StdEncoding.EncodeToString([]byte(secret))
		transport := AnswerTransport{URL: "https://fixture", Key: runnerCaptureCanary, Capture: capture, Client: &http.Client{Transport: importStatusTransport(func(req *http.Request) (*http.Response, error) {
			scope := observability.ExchangeScopeFromContext(req.Context())
			status, body := 200, completeFixtureAnswer
			if scope.OperationID == "off:single:first" && scope.Attempt == 1 {
				status = 524
				body = text + secret + " " + encoded + " " + runnerCaptureCanary
			}
			time.Sleep(7 * time.Millisecond)
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})}}
		client := &HTTPClient{Capture: capture}
		run := func(id string) (HostResult, error) {
			e := answerExchange{client: client, transport: transport, runID: capture.RunID, questionID: id, condition: "off"}
			result := HostResult{Policy: "single"}
			retries := 0
			_, err := e.complete(ctx, modelprovider.StructuredRequest{}, &result, 0, &retries)
			return result, err
		}
		var first HostResult
		var firstErr error
		done := make(chan struct{})
		go func() { defer close(done); first, firstErr = run("first") }()
		// Let the second question finish during the first question's backoff.
		time.Sleep(100 * time.Millisecond)
		second, err := run("second")
		require.NoError(t, err)
		<-done
		require.NoError(t, firstErr)
		require.Equal(t, ReaderWaitTiming{Attempts: 2, HTTPUS: 14000, Retries: 1, Timeouts: 1, BackoffUS: 1000000}, first.ReaderWait)
		require.Equal(t, ReaderWaitTiming{Attempts: 1, HTTPUS: 7000}, second.ReaderWait)
		for _, value := range []string{secret, encoded, runnerCaptureCanary} {
			require.NotContains(t, logs.String(), value)
		}
		require.Contains(t, logs.String(), `"level":"WARN"`)
		var order []string
		for _, e := range capturedEvents(t, logs.Bytes()) {
			if e.Kind != "answer_wire_response" {
				continue
			}
			var row struct {
				Operation string `json:"operation_id"`
				Attempt   int    `json:"attempt"`
				Status    int    `json:"status_code"`
				Exchange  string `json:"exchange_id"`
				Body      string `json:"body"`
			}
			require.NoError(t, json.Unmarshal(e.Payload, &row))
			require.NoError(t, uuid.Validate(row.Exchange))
			if len(order) == 0 {
				require.Equal(t, 524, row.Status)
				require.Equal(t, 1, row.Attempt)
				require.True(t, strings.HasPrefix(row.Body, text))
			} else {
				require.Equal(t, 200, row.Status)
			}
			order = append(order, row.Operation)
		}
		require.Equal(t, []string{"off:single:first", "off:single:second", "off:single:first"}, order)
	})
}

func TestRecallTrialTimingPercentilesAndRecovery(t *testing.T) {
	var scores []CaseScore
	for i := 1; i <= 100; i++ {
		score := CaseScore{Completed: i != 100, InitialMS: float64(i), FullMS: float64(i * 2), ElapsedMS: float64(i), MemoryCalls: 1, ProviderCalls: 1}
		score.Timing = &TrialTiming{Version: 1, ReaderWaitTiming: ReaderWaitTiming{Attempts: 1, HTTPUS: 500}, Calls: []CallTiming{{Tool: "recall_memory", Successful: true, ClientUS: int64(i * 1000), ServerUS: int64(i * 500), Statements: 1, SQLOnly: int64(i * 500)}}}
		require.NoError(t, score.Timing.Validate(score))
		scores = append(scores, score)
	}
	summary := successfulTimings(scores)
	require.Equal(t, 47.5, summary.InitialSearch.P95)
	require.Equal(t, 99.0, summary.ReturnedRecall.P99)
	require.Equal(t, 198.0, summary.TimeToAnswer.P99)
	require.Nil(t, successfulTimings(nil).InitialSearch)
	scores[0].Timing.Calls[0].Residual = 1
	require.Error(t, scores[0].Timing.Validate(scores[0]))
	scores[0].Timing = nil
	require.Error(t, scores[0].Timing.Validate(scores[0]))
}
