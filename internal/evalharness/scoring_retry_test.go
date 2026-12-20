package evalharness

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
)

func TestScoringRequestRetry(t *testing.T) {
	for _, status := range []int{400, 401, 403, 429, 499, 500, 503, 524, 599} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			upstreamCount := atomic.Int32{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, http.MethodPost, r.Method)
				require.Equal(t, "/v1/chat/completions", r.URL.Path)
				require.Equal(t, "Bearer synthetic-provider-key", r.Header.Get("Authorization"))
				if upstreamCount.Add(1) == 1 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(status)
					return
				}
				_, _ = io.WriteString(w, completeFixtureAnswer)
			}))
			defer server.Close()
			question, obs, _, _, _ := scoringFixture()
			var log bytes.Buffer
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			result := RunHost(ctx, &HTTPClient{Capture: captureFixture(&log)},
				AnswerTransport{URL: server.URL + "/v1", Key: "synthetic-provider-key", Client: server.Client()},
				Manifest{Mode: "live", Phase: "answers", Dataset: "synthetic", Model: "fixture", ContextWindowTokens: 300000},
				HostQuestion{ID: question.ID, Query: question.Query}, obs.Initial, "single", "off")
			require.Empty(t, result.Error)
			require.Equal(t, "Postgres", result.Answer)
			require.Len(t, result.Attempts, 2)
			require.EqualValues(t, 2, upstreamCount.Load())
			require.Equal(t, "observed", result.Attempts[1].UsageState)
			require.NotContains(t, log.String(), "synthetic-provider-key")
			for _, event := range capturedEvents(t, log.Bytes()) {
				if event.Kind == "answer_transport_retry" {
					var retry map[string]any
					require.NoError(t, json.Unmarshal(event.Payload, &retry))
					require.EqualValues(t, status, retry["http_status"])
					require.EqualValues(t, 0, retry["wait_ms"])
					require.Equal(t, "header", retry["hint_source"])
					require.Equal(t, "synthetic", retry["dataset"])
					return
				}
			}
			t.Fatal("missing retry decision")
		})
	}

	t.Run("shared budget across semantic regenerations", func(t *testing.T) {
		var mu sync.Mutex
		var requests []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			mu.Lock()
			requests = append(requests, string(body))
			count := len(requests)
			mu.Unlock()
			if count%2 == 0 {
				_, _ = io.WriteString(w, `{"choices":[]}`)
				return
			}
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(524)
		}))
		defer server.Close()
		question, obs, _, _, _ := scoringFixture()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		result := RunHost(ctx, &HTTPClient{},
			AnswerTransport{URL: server.URL, Client: server.Client()},
			Manifest{Mode: "live", Model: "fixture", ContextWindowTokens: 300000},
			HostQuestion{ID: question.ID, Query: question.Query}, obs.Initial, "single", "off")
		require.Contains(t, result.Error, "attempt limit exhausted")
		require.Len(t, result.Attempts, 4)
		mu.Lock()
		defer mu.Unlock()
		require.Len(t, requests, 4)
		require.Equal(t, requests[0], requests[1], "transport retry does not change the request")
		require.Equal(t, requests[2], requests[3], "transport retry does not change the regenerated request")
		require.NotEqual(t, requests[0], requests[2], "semantic regeneration remains distinct")
	})
}

func TestScoringRequestRetrySchedule(t *testing.T) {
	for _, c := range []struct {
		name     string
		first    []string
		second   []string
		failures int
		deadline time.Duration
		cancel   bool
		network  bool
		wantWait time.Duration
		want     int
		wantErr  error
	}{
		{name: "three fallback waits and no body shortcut", failures: 4, wantWait: 3 * time.Minute, want: 4, wantErr: errScoringAttemptsExhausted},
		{name: "fallback then eight seconds", second: []string{"8"}, failures: 2, wantWait: 68 * time.Second, want: 3},
		{name: "single HTTP date", first: []string{"future-date"}, failures: 1, wantWait: 7 * time.Second, want: 2},
		{name: "elapsed date", first: []string{"past-date"}, failures: 1, want: 2},
		{name: "duplicate headers are not hints", first: []string{"0", "0"}, failures: 1, wantWait: time.Minute, want: 2},
		{name: "invalid header", first: []string{"-1"}, failures: 1, wantWait: time.Minute, want: 2},
		{name: "network interruption", network: true, failures: 1, wantWait: time.Minute, want: 2},
		{name: "delay does not fit deadline", failures: 1, deadline: 60 * time.Second, want: 1, wantErr: context.DeadlineExceeded},
		{name: "cancellation while waiting", failures: 1, cancel: true, wantWait: 2 * time.Second, want: 1, wantErr: context.Canceled},
		{name: "large valid hint cannot overflow", first: []string{"999999999999999999999"}, failures: 1, deadline: time.Minute, want: 1, wantErr: context.DeadlineExceeded},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				deadline := c.deadline
				if deadline == 0 {
					deadline = 4 * time.Minute
				}
				ctx, cancel := context.WithTimeout(t.Context(), deadline)
				defer cancel()
				if c.cancel {
					timer := time.AfterFunc(2*time.Second, cancel)
					defer timer.Stop()
				}
				calls := 0
				transport := AnswerTransport{URL: "https://fixture.invalid", Client: &http.Client{Transport: importStatusTransport(func(*http.Request) (*http.Response, error) {
					calls++
					if calls == 1 && c.network {
						return nil, io.ErrUnexpectedEOF
					}
					if calls > c.failures {
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(completeFixtureAnswer))}, nil
					}
					hints := c.first
					if calls == 2 {
						hints = c.second
					}
					header := http.Header{}
					for _, hint := range hints {
						switch hint {
						case "future-date":
							hint = start.Add(7 * time.Second).UTC().Format(http.TimeFormat)
						case "past-date":
							hint = start.Add(-7 * time.Second).UTC().Format(http.TimeFormat)
						}
						header.Add("Retry-After", hint)
					}
					return &http.Response{StatusCode: 524, Header: header, Body: io.NopCloser(strings.NewReader(`{"status":524,"retryable":true,"retry_after":0}`))}, nil
				})}}
				result := HostResult{Policy: "single"}
				retries := 0
				_, err := (answerExchange{client: &HTTPClient{}, transport: transport, live: true}).complete(ctx, modelprovider.StructuredRequest{}, &result, 0, &retries)
				if c.wantErr == nil {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, c.wantErr)
				}
				require.Equal(t, c.want, calls)
				require.Equal(t, c.wantWait, time.Since(start))
			})
		})
	}
}

func TestMemoryReadRetry(t *testing.T) {
	question, obs, bySource, mapping, canonical := scoringFixture()
	obs.Initial.Result["related_topics"] = []any{map[string]any{"topic_id": "returned-topic"}}
	var mu sync.Mutex
	seen := map[string][]map[string]any{}
	initialID := uuid.NewString()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/mcp", r.URL.Path)
		require.Equal(t, "Bearer synthetic-mcp-key", r.Header.Get("Authorization"))
		var rpc struct {
			Params struct {
				Name      string
				Arguments map[string]any
			}
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&rpc))
		name, args := rpc.Params.Name, rpc.Params.Arguments
		key := name
		result := map[string]any{"results": []any{}, "related_topics": []any{}}
		switch {
		case name == "remember":
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(503)
			mu.Lock()
			seen[name] = append(seen[name], args)
			mu.Unlock()
			return
		case name == "trace_memory":
			require.Equal(t, testEvidenceA1, args["evidence_id"])
			result = map[string]any{"evidence": map[string]any{"evidence_id": testEvidenceA1, "content": "Alpha. "}}
		case args["query"] == question.Query:
			key, result = "initial", obs.Initial.Result
		case args["topic_ids"] != nil:
			key = "topic"
			require.Equal(t, []any{"returned-topic"}, args["topic_ids"])
			require.Contains(t, args["known_evidence_ids"], testEvidenceA1)
		default:
			key, _ = args["query"].(string)
			require.True(t, strings.HasPrefix(key, "follow-up-"))
			require.Contains(t, args["known_evidence_ids"], testEvidenceA1)
		}
		mu.Lock()
		seen[key] = append(seen[key], args)
		n := len(seen[key])
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(503)
			return
		}
		if key == "initial" {
			w.Header().Set("X-Correlation-ID", initialID)
		}
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"structuredContent": result}}))
	}))
	defer server.Close()
	var log bytes.Buffer
	client := &HTTPClient{BaseURL: server.URL, APIKey: "synthetic-mcp-key", Client: server.Client(), Capture: captureFixture(&log)}
	failedOnce := false
	transport := scriptedAnswer(func(_ context.Context, request modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		var input struct {
			Policy    string
			Remaining int `json:"remaining_memory_calls"`
		}
		require.NoError(t, json.Unmarshal([]byte(request.Messages[len(request.Messages)-1].Content), &input))
		action := hostAction{Action: "answer", Answer: "Postgres", Citations: []Citation{}}
		if input.Policy == "single" && !failedOnce {
			failedOnce = true
			return modelprovider.StructuredResult{}, &HTTPStatusError{StatusCode: 503, retryAt: time.Now()}
		}
		if input.Policy == "multi_turn" {
			switch input.Remaining {
			case 7, 4, 3, 2, 1:
				action.Action, action.Query = "recall", fmt.Sprintf("follow-up-%d", input.Remaining)
			case 6:
				action.Action, action.TopicID = "topic", "returned-topic"
			case 5:
				action.Action, action.EvidenceID = "trace", testEvidenceA1
			}
		}
		body, err := json.Marshal(action)
		return modelprovider.StructuredResult{Content: string(body)}, err
	})
	var corpus []CorpusItem
	for _, item := range bySource {
		corpus = append(corpus, item)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	scores, err := runCondition(ctx, Manifest{Mode: "live", Phase: "answers", Dataset: "synthetic", Model: "fixture", ContextWindowTokens: 300000},
		corpus, []Question{question}, mapping, canonical, client, transport, nil)
	require.NoError(t, err)
	require.Len(t, scores, 2)
	require.True(t, scores[0].Completed && scores[1].Completed)
	require.True(t, failedOnce)
	require.Error(t, client.CallTool(ctx, "remember", map[string]any{}, nil))
	mu.Lock()
	defer mu.Unlock()
	for _, kind := range []string{"initial", "follow-up-7", "topic", "trace_memory", "follow-up-4", "follow-up-3", "follow-up-2", "follow-up-1"} {
		require.Len(t, seen[kind], 2, kind)
		require.Equal(t, seen[kind][0], seen[kind][1], kind)
	}
	require.Len(t, seen["remember"], 1, "the ordinary HTTP client never adds retries to writes")
	var initial, attempts, delivered int
	for _, event := range capturedEvents(t, log.Bytes()) {
		switch event.Kind {
		case "initial_recall":
			initial++
			require.Contains(t, string(event.Payload), initialID)
		case "memory_transport_attempt":
			attempts++
			require.NotContains(t, string(event.Payload), "synthetic-mcp-key")
			require.NotContains(t, string(event.Payload), "Alpha.")
		case "host_memory":
			delivered++
		}
	}
	require.Equal(t, 1, initial)
	require.Equal(t, 16, attempts)
	require.Equal(t, 7, delivered, "the reader still gets at most eight logical memory calls including the shared initial call")
}

func TestMemoryReadRetrySchedulingAndNonTransportFailures(t *testing.T) {
	t.Run("other work borrows the slot while the read waits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			active := semaphore.NewWeighted(1)
			slot := &answerSlot{active: active}
			require.NoError(t, slot.acquire(t.Context()))
			var calls atomic.Int32
			client := &HTTPClient{BaseURL: "https://fixture.invalid", APIKey: "synthetic", Client: &http.Client{Transport: importStatusTransport(func(*http.Request) (*http.Response, error) {
				if calls.Add(1) == 1 {
					return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(""))}, nil
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"result":{"structuredContent":{"results":[]}}}`))}, nil
			})}}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
			defer cancel()
			done := make(chan MemoryCall, 1)
			go func() {
				defer slot.release()
				call, err := (answerExchange{slot: slot, client: client, live: true}).readMemory(ctx, "multi_turn", 1, "recall_memory", map[string]any{"query": "fixture"})
				if err != nil {
					t.Error(err)
				}
				done <- call
			}()
			synctest.Wait()
			require.EqualValues(t, 1, calls.Load())
			require.True(t, active.TryAcquire(1), "a parked request must release its active slot")
			time.Sleep(time.Minute + time.Second)
			require.EqualValues(t, 1, calls.Load(), "retry cannot send before it reacquires its slot")
			active.Release(1)
			require.Empty(t, (<-done).Error)
			require.EqualValues(t, 2, calls.Load())
		})
	})
	for _, c := range []struct{ name, body, want string }{
		{name: "structured MCP error", body: `{"result":{"isError":true,"structuredContent":{"message":"denied"}}}`, want: "MCP recall_memory"},
		{name: "protocol error", body: `{"error":{"code":-32603,"message":"failed"}}`, want: "MCP protocol error"},
		{name: "malformed result", body: `{}`, want: "no structured result"},
	} {
		t.Run(c.name, func(t *testing.T) {
			calls := 0
			client := &HTTPClient{BaseURL: "https://fixture.invalid", APIKey: "synthetic", Capture: captureFixture(&bytes.Buffer{}), Client: &http.Client{Transport: importStatusTransport(func(*http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(c.body))}, nil
			})}}
			call, err := (answerExchange{client: client, live: true}).readMemory(t.Context(), "shared_initial", 0, "recall_memory", nil)
			require.NoError(t, err)
			require.Contains(t, call.Error, c.want)
			require.Equal(t, 1, calls)
		})
	}
	t.Run("capture failure does not authorize another send", func(t *testing.T) {
		calls := 0
		client := &HTTPClient{BaseURL: "https://fixture.invalid", APIKey: "synthetic", Capture: &Capture{}, Client: &http.Client{Transport: importStatusTransport(func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 503, Header: http.Header{"Retry-After": []string{"0"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
		})}}
		_, err := (answerExchange{client: client, live: true}).readMemory(t.Context(), "shared_initial", 0, "recall_memory", nil)
		require.ErrorContains(t, err, "capture is required")
		require.Equal(t, 1, calls)
	})
	calls := 0
	client := &HTTPClient{BaseURL: "https://fixture.invalid", APIKey: "synthetic", Client: &http.Client{Transport: importStatusTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("local transport configuration failure")
	})}}
	call, err := (answerExchange{client: client, live: true}).readMemory(t.Context(), "shared_initial", 0, "recall_memory", nil)
	require.NoError(t, err)
	require.NotEmpty(t, call.Error)
	require.Equal(t, 1, calls)
}

type scoringReadFunc func([]byte) (int, error)

func (f scoringReadFunc) Read(p []byte) (int, error) { return f(p) }

type scoringWriteFunc func([]byte) (int, error)

func (f scoringWriteFunc) Write(p []byte) (int, error) { return f(p) }

func delayedScoringBody(content string, beforeRead func()) io.ReadCloser {
	reader := strings.NewReader(content)
	return io.NopCloser(scoringReadFunc(func(p []byte) (int, error) {
		if beforeRead != nil {
			beforeRead()
			beforeRead = nil
		}
		return reader.Read(p)
	}))
}

func TestScoringRequestRetryStartsAfterFailedBodyAndProtectedCapture(t *testing.T) {
	for _, tc := range []struct {
		name, hint string
		early, due time.Duration
	}{
		{name: "fallback starts after the failed attempt returns", early: time.Minute, due: 85 * time.Second},
		{name: "valid hint stays relative to the headers", hint: "30", early: 30 * time.Second, due: 30 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
				defer cancel()
				client := &HTTPClient{}
				calls := 0
				wireDelayed := false
				wire := NewConsoleCapture(scoringWriteFunc(func(p []byte) (int, error) {
					if calls == 1 && bytes.Contains(p, []byte(`"kind":"answer_wire_response"`)) {
						wireDelayed = true
						time.Sleep(5 * time.Second)
					}
					return len(p), nil
				}), nil, observability.NewCredentialProtector(), "fixture-answer")
				transport := AnswerTransport{URL: "https://fixture.invalid", Capture: wire, Client: &http.Client{Transport: importStatusTransport(func(*http.Request) (*http.Response, error) {
					calls++
					if calls == 2 {
						require.Equal(t, tc.due, time.Since(start))
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(completeFixtureAnswer))}, nil
					}
					header := make(http.Header)
					if tc.hint != "" {
						header.Set("Retry-After", tc.hint)
					}
					body := delayedScoringBody("", func() {
						require.True(t, start.Add(tc.early).Equal(client.answerAdmission.readyAt()), "publish a hold before the error body finishes")
						time.Sleep(20 * time.Second)
					})
					return &http.Response{StatusCode: 429, Header: header, Body: body}, nil
				})}}
				result, retries := HostResult{Policy: "single"}, 0
				_, err := (answerExchange{client: client, transport: transport, live: true}).complete(ctx, modelprovider.StructuredRequest{}, &result, 0, &retries)
				require.NoError(t, err)
				require.True(t, wireDelayed)
				require.Equal(t, 2, calls)
				require.True(t, start.Add(tc.due).Equal(client.answerAdmission.readyAt()))
			})
		})
	}
}

func TestScoringRequestRetryTypedConnectionsAndTerminalErrors(t *testing.T) {
	socketError := func(code syscall.Errno) error {
		return &net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: code}}
	}
	for _, tc := range []struct {
		name  string
		cause error
		retry bool
	}{
		{name: "refused connection", cause: socketError(syscall.ECONNREFUSED), retry: true},
		{name: "no network route", cause: socketError(syscall.ENETUNREACH), retry: true},
		{name: "host unreachable", cause: socketError(syscall.EHOSTUNREACH), retry: true},
		{name: "cancelled", cause: context.Canceled},
		{name: "TLS protocol", cause: tls.RecordHeaderError{Msg: "not a TLS record"}},
		{name: "HTTP protocol", cause: &http.ProtocolError{ErrorString: "invalid protocol"}},
		{name: "DNS configuration", cause: &net.DNSError{Err: "no such host", Name: "fixture.invalid", IsNotFound: true}},
		{name: "local permission", cause: &os.SyscallError{Syscall: "socket", Err: syscall.EACCES}},
	} {
		for _, reader := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/recall=%t", tc.name, reader), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					start := time.Now()
					ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
					defer cancel()
					calls := 0
					httpClient := &http.Client{Transport: importStatusTransport(func(*http.Request) (*http.Response, error) {
						calls++
						if calls == 1 {
							return nil, tc.cause
						}
						body := completeFixtureAnswer
						if reader {
							body = `{"result":{"structuredContent":{"results":[]}}}`
						}
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
					})}
					client := &HTTPClient{BaseURL: "https://fixture.invalid", APIKey: "synthetic", Client: httpClient}
					exchange := answerExchange{client: client, live: true}
					var succeeded bool
					if reader {
						call, err := exchange.readMemory(ctx, "shared_initial", 0, "recall_memory", nil)
						require.NoError(t, err)
						succeeded = call.Error == ""
					} else {
						exchange.transport = AnswerTransport{URL: "https://fixture.invalid", Client: httpClient}
						result, retries := HostResult{Policy: "single"}, 0
						_, err := exchange.complete(ctx, modelprovider.StructuredRequest{}, &result, 0, &retries)
						succeeded = err == nil
					}
					require.Equal(t, tc.retry, succeeded)
					if tc.retry {
						require.Equal(t, 2, calls)
						require.Equal(t, time.Minute, time.Since(start))
					} else {
						require.Equal(t, 1, calls)
						require.Zero(t, time.Since(start))
					}
				})
			})
		}
	}
}

func TestMemoryReadRetryJoinsConcurrentTransportFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		var mu sync.Mutex
		counts := map[string]int{}
		client := &HTTPClient{BaseURL: "https://fixture.invalid", APIKey: "synthetic-mcp-key", Capture: captureFixture(&log),
			Client: &http.Client{Transport: importStatusTransport(func(r *http.Request) (*http.Response, error) {
				var body struct {
					Params struct{ Arguments map[string]string }
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					return nil, err
				}
				query := body.Params.Arguments["query"]
				mu.Lock()
				counts[query]++
				n := counts[query]
				mu.Unlock()
				if n == 1 {
					return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"result":{"structuredContent":{"results":[]}}}`))}, nil
			})}}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		var waiting sync.WaitGroup
		for _, question := range []string{"a", "b"} {
			waiting.Go(func() {
				exchange := answerExchange{client: client, dataset: "fixture", questionID: question, condition: "off", live: true}
				call, err := exchange.readMemory(ctx, "shared_initial", 0, "recall_memory", map[string]any{"query": "private-fixture-query-" + question})
				if err != nil || call.Error != "" {
					t.Errorf("question %s did not finish: capture=%v operation=%s", question, err, call.Error)
				}
			})
		}
		waiting.Wait()
		transportFailures := map[string]int{}
		byQuestion := map[string]string{}
		for _, event := range capturedEvents(t, log.Bytes()) {
			var data struct {
				ExchangeID    string `json:"exchange_id"`
				CorrelationID string `json:"correlation_id"`
				Operation     string `json:"operation_id"`
				Question      string `json:"question_id"`
				Network       string `json:"network_failure"`
				Stage         string `json:"stage"`
				Attempt       int    `json:"attempt"`
			}
			require.NoError(t, json.Unmarshal(event.Payload, &data))
			if event.Kind == "runtime_transport_failure" {
				require.Equal(t, "request", data.Stage)
				transportFailures[data.ExchangeID]++
			}
			if event.Kind == "memory_transport_attempt" && data.Attempt == 1 {
				require.Equal(t, "connection_refused", data.Network)
				require.Empty(t, data.CorrelationID, "there was no server response")
				require.Equal(t, "off:shared_initial:"+data.Question+":memory:0", data.Operation)
				_, err := uuid.Parse(data.ExchangeID)
				require.NoError(t, err)
				byQuestion[data.Question] = data.ExchangeID
			}
		}
		require.Len(t, transportFailures, 2)
		require.Len(t, byQuestion, 2)
		require.NotEqual(t, byQuestion["a"], byQuestion["b"])
		require.Equal(t, 1, transportFailures[byQuestion["a"]])
		require.Equal(t, 1, transportFailures[byQuestion["b"]])
		require.NotContains(t, log.String(), "private-fixture-query-")
		require.NotContains(t, log.String(), "synthetic-mcp-key")
	})
}

func TestMemoryReadRetryExcludesTrailingCaptureFromInitialMS(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		calls := 0
		capture := NewConsoleCapture(scoringWriteFunc(func(p []byte) (int, error) {
			if calls == 2 && bytes.Contains(p, []byte(`"kind":"memory_transport_attempt"`)) {
				time.Sleep(11 * time.Second)
			}
			return len(p), nil
		}), nil, observability.NewCredentialProtector(), "fixture-recall")
		client := &HTTPClient{BaseURL: "https://fixture.invalid", APIKey: "synthetic", Capture: capture,
			Client: &http.Client{Transport: importStatusTransport(func(*http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					body := delayedScoringBody("", func() { time.Sleep(20 * time.Second) })
					return &http.Response{StatusCode: 503, Body: body}, nil
				}
				require.Equal(t, 80*time.Second, time.Since(start), "fallback starts after the failed response body")
				body := delayedScoringBody(`{"result":{"structuredContent":{"results":[]}}}`, func() { time.Sleep(2 * time.Second) })
				return &http.Response{StatusCode: 200, Body: body}, nil
			})}}
		call, err := (answerExchange{client: client, live: true, questionID: "fixture"}).readMemory(ctx, "shared_initial", 0, "recall_memory", nil)
		require.NoError(t, err)
		require.Empty(t, call.Error)
		question, observation, corpus, mapping, canonical := scoringFixture()
		observation.Initial = call
		score, _, err := scoreInitial(question, observation, corpus, mapping, canonical)
		require.NoError(t, err)
		require.Equal(t, float64(82000), score.InitialMS)
		require.Equal(t, 93*time.Second, time.Since(start))
	})
}

func TestScoringRequestRetryPreservesResponseBodyOutcome(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		bodyErr  error
		hints    []string
		delay    time.Duration
		attempts int
	}{
		{name: "truncated success uses its hint", status: 200, bodyErr: io.ErrUnexpectedEOF, hints: []string{"7"}, delay: 7 * time.Second, attempts: 2},
		{name: "truncated final 300 uses its hint", status: 300, bodyErr: io.ErrUnexpectedEOF, hints: []string{"8"}, delay: 8 * time.Second, attempts: 2},
		{name: "complete final 300 does not retry", status: 300, hints: []string{"0"}, attempts: 1},
		{name: "truncated server error preserves both causes", status: 503, bodyErr: io.ErrUnexpectedEOF, hints: []string{"9"}, delay: 9 * time.Second, attempts: 2},
		{name: "duplicate hint on truncated success falls back", status: 200, bodyErr: io.ErrUnexpectedEOF, hints: []string{"0", "0"}, delay: time.Minute, attempts: 2},
		{name: "local body error does not retry", status: 200, bodyErr: errors.New("local response reader failure"), hints: []string{"0"}, attempts: 1},
	} {
		for _, recall := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/recall=%t", tc.name, recall), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					start := time.Now()
					ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
					defer cancel()
					var log bytes.Buffer
					capture := captureFixture(&log)
					calls := 0
					wire := &http.Client{Transport: importStatusTransport(func(r *http.Request) (*http.Response, error) {
						calls++
						require.Equal(t, "fixture.invalid", r.URL.Host)
						require.Equal(t, http.MethodPost, r.Method)
						if calls == 1 {
							header := http.Header{"Retry-After": tc.hints}
							body := io.NopCloser(strings.NewReader("complete fixture body"))
							if tc.bodyErr != nil {
								body = io.NopCloser(scoringReadFunc(func(p []byte) (int, error) {
									return copy(p, "partial fixture body"), tc.bodyErr
								}))
							}
							// 300 remains the terminal HTTP response; there is no redirect.
							return &http.Response{StatusCode: tc.status, Header: header, Body: body}, nil
						}
						body := completeFixtureAnswer
						if recall {
							body = `{"result":{"structuredContent":{"results":[]}}}`
						}
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
					})}
					client := &HTTPClient{BaseURL: "https://fixture.invalid", APIKey: "synthetic", Client: wire, Capture: capture}
					exchange := answerExchange{client: client, live: true}
					ok := false
					decision := "memory_transport_attempt"
					if recall {
						call, err := exchange.readMemory(ctx, "shared_initial", 0, "recall_memory", nil)
						require.NoError(t, err)
						ok = call.Error == ""
					} else {
						decision = "answer_transport_retry"
						exchange.transport = AnswerTransport{URL: "https://fixture.invalid", Client: wire, Capture: capture}
						result, retries := HostResult{Policy: "single"}, 0
						_, err := exchange.complete(ctx, modelprovider.StructuredRequest{}, &result, 0, &retries)
						ok = err == nil
					}
					require.Equal(t, tc.attempts == 2, ok)
					require.Equal(t, tc.attempts, calls)
					require.Equal(t, tc.delay, time.Since(start))
					var observed bool
					for _, event := range capturedEvents(t, log.Bytes()) {
						if event.Kind != decision {
							continue
						}
						var metadata struct {
							Attempt int    `json:"attempt"`
							Status  int    `json:"http_status"`
							Network string `json:"network_failure"`
							Hint    string `json:"hint_source"`
						}
						require.NoError(t, json.Unmarshal(event.Payload, &metadata))
						if metadata.Attempt != 1 {
							continue
						}
						observed = true
						require.Equal(t, tc.status, metadata.Status)
						if tc.attempts == 2 {
							require.Equal(t, modelprovider.NetworkInterruptedResponse, metadata.Network)
							if len(tc.hints) == 1 {
								require.Equal(t, "header", metadata.Hint)
							} else {
								require.Equal(t, "fallback", metadata.Hint)
							}
						} else {
							require.Empty(t, metadata.Network)
						}
					}
					require.Equal(t, recall || tc.attempts == 2, observed)
				})
			})
		}
	}
}

func TestScoringRequestRetryOmitsOversizeFailedBodyWithRealCaptureQueue(t *testing.T) {
	const canary = "synthetic-omitted-body-content"
	for _, tc := range []struct {
		name, padding string
		count         int
		omit          bool
		interrupted   bool
		sinkFails     bool
	}{
		{name: "raw body over budget", padding: "x", count: captureLimit, omit: true},
		{name: "under raw cap but payload over budget", padding: "x", count: captureLimit - len(canary) - 1, omit: true},
		{name: "escaped body over budget", padding: "<", count: captureLimit/6 + 1, omit: true},
		{name: "interrupted 200 escapes over budget", padding: "<", count: captureLimit/6 + 1, omit: true, interrupted: true},
		{name: "eligible body retained", padding: "x", count: 10},
		{name: "real sink failure", padding: "x", count: captureLimit, omit: true, sinkFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
				defer cancel()
				var log bytes.Buffer
				capture := NewConsoleCapture(scoringWriteFunc(func(p []byte) (int, error) {
					if tc.sinkFails && bytes.Contains(p, []byte(`"state":"omitted_body_bytes_exceeded"`)) {
						return 0, io.ErrClosedPipe
					}
					return log.Write(p)
				}), nil, observability.NewCredentialProtector(), "fixture-oversize")
				capture.BeginCapture(cancel)
				status := http.StatusServiceUnavailable
				if tc.interrupted {
					status = http.StatusOK
				}
				calls := 0
				wire := &http.Client{Transport: importStatusTransport(func(*http.Request) (*http.Response, error) {
					calls++
					if calls == 1 {
						header := make(http.Header)
						header.Set("Retry-After", "5")
						body := io.MultiReader(strings.NewReader(canary), strings.NewReader(strings.Repeat(tc.padding, tc.count)))
						if tc.interrupted {
							body = io.MultiReader(body, scoringReadFunc(func([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }))
						}
						return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(body)}, nil
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(completeFixtureAnswer))}, nil
				})}
				client := &HTTPClient{Capture: capture}
				transport := AnswerTransport{URL: "https://fixture.invalid", Client: wire, Capture: capture}
				result, retries := HostResult{Policy: "single"}, 0
				_, err := (answerExchange{client: client, transport: transport, live: true}).complete(ctx, modelprovider.StructuredRequest{}, &result, 0, &retries)
				drainErr := capture.finishQueue(t.Context())
				if tc.omit {
					require.NotContains(t, log.String(), canary)
				}
				if tc.sinkFails {
					require.Error(t, err)
					require.Error(t, drainErr)
					require.Equal(t, 1, calls)
					failure := capture.FirstFailure()
					require.NotNil(t, failure)
					require.Equal(t, "console_write_failed", failure.Reason)
					require.Equal(t, "answer_wire_response", failure.Kind)
					return
				}
				require.NoError(t, err)
				require.NoError(t, drainErr)
				require.Nil(t, capture.FirstFailure())
				require.Equal(t, 2, calls)
				var exchange string
				var sawFailureReceipt, sawInterruptedRetry bool
				for _, event := range capturedEvents(t, log.Bytes()) {
					if tc.interrupted && event.Kind == "answer_transport_retry" {
						var receipt map[string]any
						require.NoError(t, json.Unmarshal(event.Payload, &receipt))
						require.EqualValues(t, status, receipt["http_status"])
						require.Equal(t, modelprovider.NetworkInterruptedResponse, receipt["network_failure"])
						require.Equal(t, "header", receipt["hint_source"])
						require.EqualValues(t, 5000, receipt["wait_ms"])
						sawInterruptedRetry = true
					}
					if event.Kind != "answer_wire_request" && event.Kind != "answer_wire_response" {
						continue
					}
					var wire struct {
						ID      string          `json:"exchange_id"`
						Attempt int             `json:"attempt"`
						State   string          `json:"state"`
						Status  int             `json:"status_code"`
						Body    json.RawMessage `json:"body"`
						HTTPMS  *float64        `json:"http_ms"`
					}
					require.NoError(t, json.Unmarshal(event.Payload, &wire))
					if event.Kind == "answer_wire_request" {
						var body map[string]json.RawMessage
						require.NoError(t, json.Unmarshal(wire.Body, &body))
						require.NotNil(t, body)
						if wire.Attempt == 1 {
							exchange = wire.ID
							require.NotEmpty(t, exchange)
						}
						continue
					}
					var body *string
					require.NoError(t, json.Unmarshal(wire.Body, &body))
					require.NotNil(t, body)
					if wire.Attempt != 1 {
						continue
					}
					sawFailureReceipt = true
					require.NotEmpty(t, exchange, "missing first wire request")
					require.Equal(t, exchange, wire.ID)
					require.Equal(t, status, wire.Status)
					require.NotNil(t, wire.HTTPMS)
					if tc.omit {
						require.Equal(t, "omitted_body_bytes_exceeded", wire.State)
						require.Empty(t, *body)
					} else {
						require.Equal(t, "captured", wire.State)
						require.Equal(t, canary+strings.Repeat(tc.padding, tc.count), *body)
					}
				}
				require.True(t, sawFailureReceipt)
				require.Equal(t, tc.interrupted, sawInterruptedRetry)
			})
		})
	}
}

func TestScoringRequestRetryChecksOuterCaptureBoundary(t *testing.T) {
	const kind = "answer_wire_response"
	record := map[string]any{
		"exchange_id": "f08273d4-70ab-4176-8feb-af94329b5614", "operation_id": "fixture:single:q", "attempt": 1,
		"state": "captured", "status_code": 503, "body": "",
		"headers_ms": 12.0, "body_ms": 3.0, "http_ms": 15.0,
	}
	sizes := func() (int, int) {
		t.Helper()
		raw, err := json.Marshal(record)
		require.NoError(t, err)
		envelope, err := json.Marshal(Event{Kind: kind, Payload: raw})
		require.NoError(t, err)
		return len(raw), len(envelope)
	}
	_, emptyEnvelope := sizes()
	body := strings.Repeat("x", captureLimit-emptyEnvelope-1)
	record["body"] = body
	payloadBytes, envelopeBytes := sizes()
	require.Less(t, payloadBytes, captureLimit)
	require.Equal(t, captureLimit-1, envelopeBytes)
	require.False(t, captureRecordTooLarge(kind, record), "an eligible body must not be omitted")
	record["body"] = body + "xx"
	payloadBytes, envelopeBytes = sizes()
	require.Less(t, payloadBytes, captureLimit, "this receipt would be admitted by the queue")
	require.Equal(t, captureLimit+1, envelopeBytes)
	require.True(t, captureRecordTooLarge(kind, record), "the outer protection input would exceed its unchanged limit")
}
