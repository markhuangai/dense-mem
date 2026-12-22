package evalharness

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
)

func TestScoringCreditBalanceExhaustedStopsAfterOneDispatch(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(429)
		_, _ = io.WriteString(w, `{"error":{"type":"insufficient_quota","code":"credit_balance_exhausted","message":"private detail"}}`)
	}))
	defer server.Close()
	client := &HTTPClient{Capture: captureFixture(&bytes.Buffer{})}
	exchange := answerExchange{live: true, client: client, transport: AnswerTransport{URL: server.URL, Client: server.Client()}, questionID: "q", condition: "off"}
	result := HostResult{Policy: "single"}
	attempts := 0
	_, err := exchange.complete(t.Context(), modelprovider.StructuredRequest{}, &result, 0, &attempts)
	require.ErrorIs(t, err, modelprovider.ErrCreditBalanceExhausted)
	require.NotContains(t, err.Error(), "private detail")
	require.EqualValues(t, 1, calls.Load())
	require.Zero(t, result.ReaderWait.Retries)
}

func TestScoringRequestRetry(t *testing.T) {
	for _, status := range []int{400, 401, 403, 429, 499, 500, 503, 524, 599} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var calls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls < 5 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(status)
					if status == 429 {
						_, _ = io.WriteString(w, `{"error":{"message":"credit_balance_exhausted"}}`)
					}
					return
				}
				io.WriteString(w, completeFixtureAnswer)
			}))
			defer server.Close()
			client := &HTTPClient{Capture: captureFixture(&bytes.Buffer{})}
			exchange := answerExchange{live: true, client: client, transport: AnswerTransport{URL: server.URL, Client: server.Client()}, questionID: "q", condition: "off"}
			result := HostResult{Policy: "single"}
			attempts := 0
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, err := exchange.complete(ctx, modelprovider.StructuredRequest{}, &result, 0, &attempts)
			require.NoError(t, err)
			require.Len(t, result.Attempts, 5)
			require.Equal(t, 5, result.ReaderWait.Attempts)
			require.Equal(t, 4, result.ReaderWait.Retries)
		})
	}
}

func TestMemoryReadRetry(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		body bool
		want int
	}{
		{"refused", syscall.ECONNREFUSED, false, 5},
		{"connection reset", syscall.ECONNRESET, false, 5},
		{"network down", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ENETDOWN}, false, 5},
		{"dns", &net.DNSError{Err: "no such host"}, false, 5},
		{"closed", net.ErrClosed, false, 5},
		{"TLS alert", tls.AlertError(80), false, 5},
		{"TLS record", tls.RecordHeaderError{}, false, 5},
		{"request timeout", context.DeadlineExceeded, false, 5},
		{"opaque before response", errors.New("opaque"), false, 1},
		{"opaque stream reset", errors.New("opaque"), true, 5},
		{"unexpected EOF", io.ErrUnexpectedEOF, true, 5},
		{"bad checksum", gzip.ErrChecksum, true, 1},
		{"bad gzip header", gzip.ErrHeader, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				client := &HTTPClient{BaseURL: "https://fixture", APIKey: "synthetic", Capture: captureFixture(&bytes.Buffer{}), Client: &http.Client{Transport: importStatusTransport(func(*http.Request) (*http.Response, error) {
					calls++
					if !tc.body {
						return nil, tc.err
					}
					return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(io.MultiReader(strings.NewReader("{"), iotest.ErrReader(tc.err)))}, nil
				})}}
				start := time.Now()
				call := scoringMemoryCall(t.Context(), client, "recall_memory", map[string]any{"query": "question"}, nil, "q", 0)
				require.NotEmpty(t, call.Error)
				require.Equal(t, tc.want, calls)
				require.Equal(t, time.Duration(tc.want-1)*time.Minute, time.Since(start))
			})
		})
	}
}

func TestMemoryReadRetryIdentity(t *testing.T) {
	for _, tool := range []string{"recall_memory", "trace_memory"} {
		t.Run(tool, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("Retry-After", "0")
				w.Header().Set("X-Correlation-ID", "00000000-0000-4000-8000-00000000000"+strconv.Itoa(calls))
				switch calls {
				case 1:
					w.Header().Set("Content-Length", "999")
					io.WriteString(w, "{")
				case 2, 3, 4:
					w.WriteHeader(403)
				default:
					io.WriteString(w, `{"result":{"structuredContent":{"results":[],"recall_id":"accepted"}}}`)
				}
			}))
			defer srv.Close()
			client := &HTTPClient{BaseURL: srv.URL, APIKey: "fixture", Client: srv.Client(), Capture: captureFixture(&bytes.Buffer{})}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			call := scoringMemoryCall(ctx, client, tool, map[string]any{"query": "fixture"}, nil, "q", 0)
			require.Empty(t, call.Error)
			require.Equal(t, "accepted", call.Result["recall_id"])
			require.Equal(t, "00000000-0000-4000-8000-000000000005", call.CorrelationID)
		})
	}
}

func TestScoringPreflightDoesNotCountAttempts(t *testing.T) {
	for _, url := range []string{"", "://", "ftp://invalid"} {
		result := HostResult{Policy: "single"}
		exchange := answerExchange{live: true, client: &HTTPClient{}, transport: AnswerTransport{URL: url}}
		var dispatched int
		_, err := exchange.complete(t.Context(), modelprovider.StructuredRequest{}, &result, 0, &dispatched)
		require.Error(t, err)
		require.Zero(t, dispatched)
		require.Empty(t, result.Attempts)
		require.Zero(t, result.ReaderWait.Attempts)
	}
}

func TestMemoryReadRetrySchedules(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		calls := 0
		client := &HTTPClient{Capture: captureFixture(&logs), BaseURL: "https://fixture", APIKey: "test", Client: &http.Client{Transport: importStatusTransport(func(*http.Request) (*http.Response, error) {
			calls++
			status := 503
			h := http.Header{}
			if calls == 1 {
				h.Set("Retry-After", "invalid")
			}
			if calls == 2 {
				status = 429
				h.Set("Retry-After", "8")
			}
			if calls == 3 {
				status = 200
			}
			return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(`{"result":{"isError":true,"structuredContent":{"error":"terminal"}}}`))}, nil
		})}}
		start := time.Now()
		call := scoringMemoryCall(t.Context(), client, "recall_memory", nil, nil, "q", 1)
		require.NotEmpty(t, call.Error)
		require.Equal(t, 3, calls)
		require.Equal(t, 68*time.Second, time.Since(start))
		require.Equal(t, 68000.0, call.ElapsedMS)
		var sources []string
		var planned, actual []int64
		for _, e := range capturedEvents(t, logs.Bytes()) {
			var data struct {
				Source  string    `json:"hint_source"`
				Ignored bool      `json:"ignored_header"`
				Reason  string    `json:"reason"`
				Outcome string    `json:"outcome"`
				Due     time.Time `json:"due_at"`
				Policy  string    `json:"policy"`
				Index   int       `json:"call_index"`
				Wait    int64     `json:"wait_ms"`
				Actual  int64     `json:"actual_wait_ms"`
			}
			require.NoError(t, json.Unmarshal(e.Payload, &data))
			switch e.Kind {
			case "memory_transport_attempt":
				require.Equal(t, 1, data.Index)
				require.Equal(t, "multi_turn", data.Policy)
				if len(sources) < 2 {
					require.Equal(t, len(sources) == 0, data.Ignored)
					require.Equal(t, "scheduled", data.Reason)
					require.True(t, data.Due.Equal(start.Add([]time.Duration{time.Minute, 68 * time.Second}[len(sources)])))
				}
				sources = append(sources, data.Source)
				planned = append(planned, data.Wait)
			case "memory_retry_wait":
				require.Equal(t, "admitted", data.Outcome)
				actual = append(actual, data.Actual)
			}
		}
		require.Equal(t, []string{"fallback", "header", ""}, sources)
		require.Equal(t, []int64{60000, 8000, 0}, planned)
		require.Equal(t, []int64{60000, 8000}, actual)
	})
}

func TestScoringSharedRecallExhaustion(t *testing.T) {
	q, obs, items, mapping, canonical := scoringFixture()
	other := q
	other.ID, other.Query = "independent", "second question"
	var corpus []CorpusItem
	for _, item := range items {
		corpus = append(corpus, item)
	}
	var failures, successes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if bytes.Contains(body, []byte(q.Query)) {
			failures.Add(1)
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(401)
			return
		}
		successes.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"structuredContent": obs.Initial.Result}})
	}))
	defer server.Close()
	client := &HTTPClient{BaseURL: server.URL, APIKey: "fixture", Client: server.Client(), Capture: newRunnerCaptureFixture(io.Discard, "shared")}
	transport := scriptedAnswer(func(context.Context, modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		body, err := json.Marshal(hostAction{Action: "answer", Answer: "Postgres", Citations: []Citation{}})
		return modelprovider.StructuredResult{Content: string(body)}, err
	})
	m := Manifest{Model: "fixture", Mode: "live", Phase: "answers", ReaderMode: readerBoth, Condition: "off", ContextWindowTokens: 500000, AnswerWorkers: 1}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	scores, err := runCondition(ctx, m, corpus, []Question{q, other}, mapping, canonical, client, transport, nil)
	require.NoError(t, err)
	require.EqualValues(t, 5, failures.Load())
	require.EqualValues(t, 1, successes.Load())
	require.Len(t, scores, 4)
	for _, score := range scores {
		require.Equal(t, score.QuestionID == other.ID, score.Completed)
		require.Equal(t, 1, score.MemoryCalls)
		if !score.Completed {
			require.Zero(t, score.ProviderCalls)
		}
	}
}

func TestMemoryReadRetryCompressedStream(t *testing.T) {
	var body bytes.Buffer
	writer := gzip.NewWriter(&body)
	_, err := io.WriteString(writer, `{"result":{"structuredContent":{"results":[]}}}`)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	for _, truncated := range []bool{true, false} {
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data := bytes.Clone(body.Bytes())
			if requests.Add(1) == 1 {
				if truncated {
					data = data[:len(data)-2]
				} else {
					data[len(data)-8] ^= 1
				}
			}
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Retry-After", "0")
			w.Write(data)
		}))
		client := &HTTPClient{BaseURL: srv.URL, APIKey: "fixture", Client: srv.Client(), Capture: captureFixture(&bytes.Buffer{})}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		call := scoringMemoryCall(ctx, client, "recall_memory", nil, nil, "q", 0)
		cancel()
		srv.Close()
		if truncated {
			require.Empty(t, call.Error)
			require.EqualValues(t, 2, requests.Load())
		} else {
			require.NotEmpty(t, call.Error)
			require.EqualValues(t, 1, requests.Load())
		}
	}
}

func TestScoringConnectionAbortedBeforeHeaders(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if h2 {
				if r.ProtoMajor != 2 {
					t.Error("expected HTTP/2")
				}
				panic(http.ErrAbortHandler)
			}
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			if err := conn.(*net.TCPConn).SetLinger(0); err != nil {
				t.Error(err)
			}
			conn.Close()
		}))
		if h2 {
			srv.EnableHTTP2 = true
			srv.StartTLS()
		} else {
			srv.Start()
		}
		client := &HTTPClient{BaseURL: srv.URL, Client: srv.Client(), APIKey: "fixture"}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		var timing ReaderWaitTiming
		err := client.CallTool(context.WithValue(ctx, readerHTTPKey{}, &timing), "recall_memory", nil, nil)
		cancel()
		srv.Close()
		var network *httpNetworkError
		require.ErrorAs(t, err, &network)
		require.Equal(t, 1, timing.Attempts)
		require.Equal(t, "scheduled", planScoringRetry(t.Context(), err, 1).reason)
	}
}

func TestScoringFixturesAndFixedRetrievalNeverRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q, obs, items, mapping, canonical := scoringFixture()
		var corpus []CorpusItem
		for _, item := range items {
			corpus = append(corpus, item)
		}
		manifest := Manifest{Mode: "fixtures", Phase: "answers", Condition: "off", AnswerWorkers: 1, ContextWindowTokens: 300000, Model: "fixture"}
		var requests int
		status := 400
		client := &HTTPClient{BaseURL: "https://fixture", APIKey: "fixture", Client: &http.Client{Transport: importStatusTransport(func(*http.Request) (*http.Response, error) {
			requests++
			return &http.Response{StatusCode: status, Body: http.NoBody}, nil
		})}}
		start := time.Now()
		scores, err := runCondition(t.Context(), manifest, corpus, []Question{q}, mapping, canonical, client, nil, nil)
		require.NoError(t, err)
		require.Len(t, scores, 2)
		require.Equal(t, 1, requests)
		host := RunHost(t.Context(), client, AnswerTransport{URL: client.BaseURL, Client: client.Client}, manifest, HostQuestion{ID: q.ID, Query: q.Query}, obs.Initial, "single", "off")
		require.Len(t, host.Attempts, 1)
		require.NotEmpty(t, host.Error)
		require.Equal(t, 2, requests)
		manifest.Mode, manifest.Phase = "live", "retrieval"
		status = 503
		scores, err = runCondition(t.Context(), manifest, corpus, []Question{q}, mapping, canonical, client, nil, nil)
		require.NoError(t, err)
		require.Len(t, scores, 1)
		require.False(t, scores[0].Completed)
		require.Equal(t, "retrieval", scores[0].Policy)
		require.Equal(t, 3, requests)
		require.Zero(t, time.Since(start))
	})
}

func TestMemoryReadRetryWorkerSlot(t *testing.T) {
	for _, stage := range []string{"timer", "slot", "deadline", "success"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if stage == "deadline" {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, time.Minute)
					defer stop()
				}
				slot := &answerSlot{active: semaphore.NewWeighted(1)}
				require.NoError(t, slot.acquire(ctx))
				defer slot.release()
				var calls int
				var logs bytes.Buffer
				client := &HTTPClient{Capture: captureFixture(&logs), BaseURL: "https://fixture", APIKey: "fixture", Client: &http.Client{Transport: importStatusTransport(func(*http.Request) (*http.Response, error) {
					calls++
					if calls == 1 {
						return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
					}
					time.Sleep(3 * time.Millisecond)
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"result":{"structuredContent":{"results":[]}}}`))}, nil
				})}}
				start := time.Now()
				done := make(chan MemoryCall, 1)
				go func() { done <- scoringMemoryCall(ctx, client, "recall_memory", nil, slot, "q", 0) }()
				synctest.Wait()
				if stage == "deadline" {
					require.Equal(t, context.DeadlineExceeded.Error(), (<-done).Error)
					require.Equal(t, 1, calls)
					require.Zero(t, time.Since(start))
					require.True(t, slot.held)
					return
				}
				require.True(t, slot.active.TryAcquire(1))
				if stage != "timer" {
					time.Sleep(time.Minute)
					synctest.Wait()
				}
				require.Equal(t, 1, calls)
				if stage == "success" {
					// The retry is due, but another worker still holds the slot.
					time.Sleep(2 * time.Second)
					slot.active.Release(1)
					call := <-done
					require.Empty(t, call.Error)
					q, obs, corpus, mapping, canonical := scoringFixture()
					obs.Initial = call
					score, err := newAnswerScorer(q, obs, corpus, mapping, canonical)
					require.NoError(t, err)
					row, _, err := score(HostResult{Policy: "single", Calls: []MemoryCall{call}, ElapsedMS: 7})
					require.NoError(t, err)
					require.Equal(t, 62003.0, row.InitialMS)
					require.Equal(t, 62010.0, row.FullMS)
					var attempts []float64
					for _, event := range capturedEvents(t, logs.Bytes()) {
						if event.Kind == "memory_transport_attempt" {
							var data struct {
								ElapsedMS float64 `json:"elapsed_ms"`
							}
							require.NoError(t, json.Unmarshal(event.Payload, &data))
							attempts = append(attempts, data.ElapsedMS)
						}
					}
					require.Equal(t, []float64{0, 3}, attempts)
					require.True(t, slot.held)
					require.Equal(t, 2, calls)
				} else {
					cancel()
					require.Equal(t, context.Canceled.Error(), (<-done).Error)
					require.False(t, slot.held)
					slot.active.Release(1)
					require.Equal(t, 1, calls)
				}
			})
		})
	}
}

func TestInitialClockExcludesAnotherReader(t *testing.T) {
	q, obs, items, mapping, canonical := scoringFixture()
	other := q
	other.ID, other.Query = "independent", "second question"
	var corpus []CorpusItem
	for _, item := range items {
		corpus = append(corpus, item)
	}
	var calls atomic.Int32
	const hold = 300 * time.Millisecond
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"structuredContent": obs.Initial.Result}})
	}))
	defer server.Close()
	client := &HTTPClient{BaseURL: server.URL, APIKey: "fixture", Client: server.Client(), Capture: newRunnerCaptureFixture(io.Discard, "shared")}
	transport := scriptedAnswer(func(context.Context, modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		if calls.Add(1) == 1 {
			time.Sleep(hold)
		}
		body, err := json.Marshal(hostAction{Action: "answer", Answer: "Postgres", Citations: []Citation{}})
		return modelprovider.StructuredResult{Content: string(body)}, err
	})
	m := Manifest{Model: "fixture", Mode: "live", Phase: "answers", ReaderMode: readerSingle, Condition: "off", ContextWindowTokens: 500000, AnswerWorkers: 1}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	questions := []Question{q, other}
	roster, err := initialRoster(questions)
	require.NoError(t, err)
	checkpoint := &scoreCheckpoint{directory: t.TempDir(), initial: roster, hash: "fixture"}
	scores, err := runCondition(ctx, m, corpus, questions, mapping, canonical, client, transport, checkpoint)
	require.NoError(t, err)
	require.Len(t, scores, 2)
	require.EqualValues(t, 2, calls.Load())
	var maxWait int64
	for _, r := range roster.Outcomes {
		require.Equal(t, "validated", r.Status)
		maxWait = max(maxWait, r.WorkerWaitNS)
		require.Less(t, r.ElapsedNS, int64(hold))
	}
	require.GreaterOrEqual(t, maxWait, int64(hold))
}

func TestConcurrentInitialAndFollowupAttemptJoins(t *testing.T) {
	q, _, items, mapping, canonical := scoringFixture()
	q.ID, q.Query = "one", "one"
	other := q
	other.ID, other.Query = "two", "two"
	questions := []Question{q, other}
	var corpus []CorpusItem
	for _, item := range items {
		corpus = append(corpus, item)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var counts [4]atomic.Int32
	var arrived atomic.Int32
	ready := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var packet struct {
			Params struct{ Arguments struct{ Query string } }
		}
		if json.NewDecoder(r.Body).Decode(&packet) != nil {
			w.WriteHeader(400)
			return
		}
		query := packet.Params.Arguments.Query
		i, ok := map[string]int{"one": 0, "two": 1, "more one": 2, "more two": 3}[query]
		if !ok {
			t.Errorf("unexpected query %q", query)
			w.WriteHeader(400)
			return
		}
		n := counts[i].Add(1)
		w.Header().Set("X-Correlation-ID", "00000000-0000-4000-8000-0000000000"+strconv.Itoa(i)+strconv.Itoa(int(n)))
		if n == 1 {
			if i < 2 {
				if arrived.Add(1) == 2 {
					close(ready)
				}
				select {
				case <-ready:
				case <-ctx.Done():
					return
				}
			}
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(403)
			return
		}
		io.WriteString(w, `{"result":{"structuredContent":{"results":[]}}}`)
	}))
	defer server.Close()
	capture := newRunnerCaptureFixture(io.Discard, "joins")
	capture.InitialRecalls = map[string]*InitialHops{}
	client := &HTTPClient{BaseURL: server.URL, APIKey: "fixture", Client: server.Client(), Capture: capture}
	transport := scriptedAnswer(func(_ context.Context, r modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		var msg struct {
			Question, Policy string
			Remaining        int `json:"remaining_memory_calls"`
		}
		for _, m := range r.Messages {
			if m.Role == "user" {
				_ = json.Unmarshal([]byte(m.Content), &msg)
			}
		}
		action := hostAction{Action: "answer", Answer: "Postgres", Citations: []Citation{}}
		if msg.Policy == "multi_turn" && msg.Remaining == 7 {
			action.Action = "recall"
			action.Query = "more " + msg.Question
		}
		b, err := json.Marshal(action)
		return modelprovider.StructuredResult{Content: string(b)}, err
	})
	roster, err := initialRoster(questions)
	require.NoError(t, err)
	cp := &scoreCheckpoint{directory: t.TempDir(), initial: roster, hash: "fixture"}
	m := Manifest{Model: "fixture", Mode: "live", Phase: "answers", ReaderMode: readerBoth, Condition: "off", ContextWindowTokens: 500000, AnswerWorkers: 2}
	scores, err := runCondition(ctx, m, corpus, questions, mapping, canonical, client, transport, cp)
	require.NoError(t, err)
	require.Len(t, scores, 4)
	for n := 2; n >= 1; n-- {
		for i := range 4 {
			id := "00000000-0000-4000-8000-0000000000" + strconv.Itoa(i) + strconv.Itoa(n)
			capture.RecordStage(id, StageObservation{Stage: "embedding_http", Lookup: i, Attempt: n})
		}
	}
	check := func(i int, attempts []TransportAttempt) {
		require.Len(t, attempts, 2)
		capture.attachAttempts(attempts)
		for n, a := range attempts {
			require.NotNil(t, a.Evidence)
			require.Len(t, a.Evidence.Stages, 1)
			require.Equal(t, i, a.Evidence.Stages[0].Lookup)
			require.Equal(t, n+1, a.Evidence.Stages[0].Attempt)
			require.Equal(t, n == 0, a.Retry)
		}
	}
	for i, row := range roster.Outcomes {
		check(i, row.Transport)
	}
	for _, score := range scores {
		if score.Policy == "single" {
			require.Empty(t, score.Followups)
			continue
		}
		require.Len(t, score.Followups, 1)
		check(map[string]int{"one": 2, "two": 3}[score.QuestionID], score.Followups[0].Transport)
	}
}

type blockedAttemptSink struct{ writes int }

func (w *blockedAttemptSink) Write(data []byte) (int, error) {
	if bytes.Contains(data, []byte("memory_transport_attempt")) {
		w.writes++
		time.Sleep(100 * time.Millisecond)
	}
	return len(data), nil
}

func TestInitialClockStopsBeforeTerminalCapture(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q, obs, items, mapping, canonical := scoringFixture()
		packet, err := json.Marshal(map[string]any{"result": map[string]any{"structuredContent": obs.Initial.Result}})
		require.NoError(t, err)
		var corpus []CorpusItem
		for _, item := range items {
			corpus = append(corpus, item)
		}
		sink := new(blockedAttemptSink)
		client := &HTTPClient{BaseURL: "https://fixture", APIKey: "synthetic", Capture: newRunnerCaptureFixture(sink, "shared"), Client: &http.Client{Transport: importStatusTransport(func(*http.Request) (*http.Response, error) {
			time.Sleep(450 * time.Millisecond)
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(packet))}, nil
		})}}
		transport := scriptedAnswer(func(context.Context, modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
			body, err := json.Marshal(hostAction{Action: "answer", Answer: "Postgres", Citations: []Citation{}})
			return modelprovider.StructuredResult{Content: string(body)}, err
		})
		m := Manifest{Model: "fixture", Mode: "live", Phase: "answers", ReaderMode: readerSingle, Condition: "off", ContextWindowTokens: 500000, AnswerWorkers: 1}
		questions := []Question{q}
		roster, err := initialRoster(questions)
		require.NoError(t, err)
		checkpoint := &scoreCheckpoint{directory: t.TempDir(), initial: roster, hash: "fixture"}
		started := time.Now()
		scores, err := runCondition(t.Context(), m, corpus, questions, mapping, canonical, client, transport, checkpoint)
		require.NoError(t, err)
		require.Positive(t, sink.writes)
		require.GreaterOrEqual(t, time.Since(started), 550*time.Millisecond)
		require.Equal(t, "validated", roster.Outcomes[0].Status)
		require.Equal(t, int64(450*time.Millisecond), roster.Outcomes[0].ElapsedNS)
		require.Len(t, scores, 1)
		require.Equal(t, 450.0, scores[0].InitialMS)
	})
}
