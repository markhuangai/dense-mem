package evalharness

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"

	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
)

func TestHTTPAnswerAdapterRegeneratesIncompleteEnvelopesAndKeepsDenominators(t *testing.T) {
	complete, err := json.Marshal(hostAction{Action: "answer", Answer: "Postgres", Citations: []Citation{}})
	require.NoError(t, err)
	valid, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": string(complete)}, "finish_reason": "stop"}}, "usage": map[string]int{"prompt_tokens": 2, "completion_tokens": 3, "total_tokens": 5}})
	require.NoError(t, err)
	for name, broken := range map[string]string{
		"malformed envelope": `{"choices":`,
		"empty choices":      `{"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`,
		"unfinished choice":  `{"choices":[{"message":{"content":"{}"},"finish_reason":"length"}],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`,
	} {
		for _, recovery := range []bool{true, false} {
			t.Run(name+map[bool]string{true: "/recover", false: "/exhaust"}[recovery], func(t *testing.T) {
				calls := 0
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls++
					w.Header().Set("Content-Type", "application/json")
					if recovery && calls == 2 {
						_, _ = w.Write(valid)
					} else {
						_, _ = w.Write([]byte(broken))
					}
				}))
				defer upstream.Close()
				question, observation, corpus, mapping, canonical := scoringFixture()
				result := RunHost(context.Background(), &HTTPClient{}, AnswerTransport{URL: upstream.URL, Key: "synthetic", Client: upstream.Client()}, Manifest{Model: "fixture", ContextWindowTokens: 300000}, HostQuestion{ID: question.ID, Query: question.Query}, observation.Initial, "single", "off")
				if recovery {
					require.Empty(t, result.Error)
					require.Equal(t, 2, calls)
				} else {
					require.Contains(t, result.Error, "regeneration exhausted")
					require.Equal(t, 3, calls)
				}
				require.Len(t, result.Attempts, calls)
				require.NotEmpty(t, result.Attempts[0].Error)
				if name == "malformed envelope" {
					require.Equal(t, "unavailable", result.Attempts[0].UsageState)
				} else {
					require.Equal(t, 5, result.Attempts[0].Total)
				}
				observation.Hosts[0] = result
				scores, err := ScoreObservation(question, observation, corpus, mapping, canonical)
				require.NoError(t, err)
				require.Equal(t, recovery, scores[0].Completed)
				report := NewReport(Manifest{Condition: "off"}, 3, 1)
				report.Scores = scores
				report.CaptureComplete = true
				report.ImportedRows = 3
				require.NoError(t, FinalizeReport(&report))
				require.Equal(t, 2, report.ExpectedAnswers)
				if recovery {
					require.Equal(t, 2, report.CompletedAnswers)
				} else {
					require.Equal(t, 1, report.CompletedAnswers)
				}
			})
		}
	}
}

func TestHTTPAnswerAdapterKeepsPartialUsageUnavailableFields(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"total_tokens":5}}`))
	}))
	defer upstream.Close()
	result, err := (AnswerTransport{URL: upstream.URL, Key: "synthetic", Client: upstream.Client()}).Complete(context.Background(), modelprovider.StructuredRequest{})
	require.NoError(t, err)
	require.True(t, result.UsageAvailable)
	require.Equal(t, 2, result.PromptTokens)
	require.Equal(t, -1, result.CompletionTokens)
	require.Equal(t, 5, result.TotalTokens)
}

func TestAnswerWireCaptureProtectsFailedResponseAndPreservesExactBody(t *testing.T) {
	var output bytes.Buffer
	capture := captureFixture(&output)
	key := "dedicated-provider-canary"
	capture.Protector = observability.NewCredentialProtector(key)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "Bearer "+key, r.Header.Get("Authorization"))
		w.WriteHeader(503)
		_, _ = w.Write([]byte("public failure detail " + key))
	}))
	defer upstream.Close()
	_, err := (AnswerTransport{URL: upstream.URL, Key: key, Client: upstream.Client(), Capture: capture}).Complete(context.Background(), modelprovider.StructuredRequest{Model: "fixture"})
	require.Error(t, err)
	var protected strings.Builder
	for _, event := range capturedEvents(t, output.Bytes()) {
		body, err := json.Marshal(event)
		require.NoError(t, err)
		protected.Write(body)
	}
	require.Contains(t, protected.String(), "public failure detail")
	require.NotContains(t, protected.String(), key)
	require.NotContains(t, protected.String(), "Authorization")
	require.NotContains(t, protected.String(), upstream.URL)
}

type boundedWireSink int

func (s *boundedWireSink) Write(data []byte) (int, error) {
	if *s == 0 {
		return 0, io.ErrClosedPipe
	}
	*s--
	return len(data), nil
}

func TestAnswerWireCapturePropagatesSinkFailures(t *testing.T) {
	var count atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		count.Add(1)
		_, _ = io.WriteString(w, completeFixtureAnswer)
	}))
	defer upstream.Close()
	request := modelprovider.StructuredRequest{Model: "fixture"}
	fail := func(accepted boundedWireSink) {
		t.Helper()
		capture := &Capture{Logger: slog.New(slog.NewJSONHandler(&accepted, &slog.HandlerOptions{Level: slog.LevelDebug})), Protector: observability.NewCredentialProtector()}
		_, err := (AnswerTransport{URL: upstream.URL, Client: upstream.Client(), Capture: capture}).Complete(t.Context(), request)
		require.ErrorContains(t, err, "benchmark console write failed")
	}
	fail(0)
	require.Zero(t, count.Load(), "a failed request capture must prevent dispatch")
	fail(1)
	require.EqualValues(t, 1, count.Load())
	upstream.Close()
	fail(1)
	require.EqualValues(t, 1, count.Load(), "a no-response record must also surface a failed sink")
}

func TestCanceledHostStartsNoFurtherProviderAttempts(t *testing.T) {
	_, observation, _, _, _ := scoringFixture()
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	transport := scriptedAnswer(func(context.Context, modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		calls++
		cancel()
		return modelprovider.StructuredResult{Content: `{"action":"answer"}`}, nil
	})
	result := RunHost(ctx, &HTTPClient{}, transport, Manifest{Model: "fixture", ContextWindowTokens: 500000}, HostQuestion{ID: "q", Query: "question"}, observation.Initial, "single", "off")
	require.Equal(t, 1, calls)
	require.Len(t, result.Attempts, 1)
	require.Contains(t, result.Error, "canceled")
}

const completeFixtureAnswer = `{"choices":[{"message":{"content":"{\"action\":\"answer\",\"query\":\"\",\"topic_id\":\"\",\"evidence_id\":\"\",\"answer\":\"Postgres\",\"citations\":[]}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}`

func TestAnswerTransportRetriesKeepOneTurnAndOneBudget(t *testing.T) {
	for _, scenario := range []string{"interrupted body and gateway timeout", "budget across regeneration", "invalid fifth response", "permanent status"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var requests []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("reading answer request: %v", err)
					return
				}
				mu.Lock()
				requests = append(requests, string(body))
				count := len(requests)
				mu.Unlock()
				w.Header().Set("Retry-After", "0")
				switch {
				case scenario == "invalid fifth response" && count < 5:
					w.WriteHeader(http.StatusServiceUnavailable)
				case scenario == "invalid fifth response" && count == 5:
					_, _ = w.Write([]byte(`{"choices":[]}`))
				case scenario == "permanent status":
					w.WriteHeader(http.StatusUnauthorized)
				case count == 1:
					w.WriteHeader(524)
				case scenario == "budget across regeneration" && count == 2:
					_, _ = w.Write([]byte(`{"choices":[]}`))
				case scenario == "budget across regeneration":
					w.WriteHeader(http.StatusServiceUnavailable)
				case count == 2:
					w.Header().Set("Content-Length", "999")
					w.WriteHeader(200)
					io.WriteString(w, "{")
				default:
					_, _ = w.Write([]byte(completeFixtureAnswer))
				}
			}))
			defer upstream.Close()
			question, observation, _, _, _ := scoringFixture()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			client := &HTTPClient{Capture: captureFixture(&bytes.Buffer{})}
			result := RunHost(ctx, client, AnswerTransport{URL: upstream.URL, Client: upstream.Client()},
				Manifest{Mode: "live", Model: "fixture", ContextWindowTokens: 300000}, HostQuestion{ID: question.ID, Query: question.Query}, observation.Initial, "single", "off")
			mu.Lock()
			defer mu.Unlock()
			switch scenario {
			case "interrupted body and gateway timeout":
				require.Empty(t, result.Error)
				require.Equal(t, "Postgres", result.Answer)
				require.Len(t, result.Attempts, 3)
				require.Equal(t, requests[0], requests[1])
				require.Equal(t, requests[0], requests[2])
				require.Equal(t, "unavailable", result.Attempts[0].UsageState)
				require.Contains(t, result.Attempts[1].Error, "HTTP transport failed")
				require.Equal(t, "observed", result.Attempts[2].UsageState)

			case "invalid fifth response":
				require.Contains(t, result.Error, "answer turn transport budget exhausted")
				require.Len(t, result.Attempts, 5)
				require.EqualValues(t, 4, result.ReaderWait.Retries)
			case "budget across regeneration":
				require.Contains(t, result.Error, "503")
				require.Len(t, result.Attempts, 5)
				require.Equal(t, requests[0], requests[1])
				require.Equal(t, requests[2], requests[3])
				require.NotEqual(t, requests[1], requests[2])
			case "permanent status":
				require.Contains(t, result.Error, "401")
				require.Len(t, result.Attempts, 5)
			}
			require.Len(t, result.Calls, 1)
			require.Len(t, requests, len(result.Attempts))
			for i, attempt := range result.Attempts {
				require.Equal(t, i+1, attempt.Number)
			}
		})
	}
}

type observedAnswerWait struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *observedAnswerWait) Deadline() (time.Time, bool) {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Deadline()
}

func TestAnswer429HoldsOtherWorkersAndCancellationInterruptsTheHold(t *testing.T) {
	var count atomic.Int32
	dispatched := make(chan time.Time, 4)
	releaseBody := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dispatched <- time.Now()
		if count.Add(1) == 1 {
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusTooManyRequests)
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-releaseBody:
				_, _ = w.Write([]byte("provider rate limited the answer"))
			}
			return
		}
		_, _ = w.Write([]byte(completeFixtureAnswer))
	}))
	defer upstream.Close()
	question, observation, _, _, _ := scoringFixture()
	client := &HTTPClient{Capture: captureFixture(&bytes.Buffer{})}
	transport := AnswerTransport{URL: upstream.URL, Client: upstream.Client()}
	manifest := Manifest{Mode: "live", Model: "fixture", ContextWindowTokens: 300000}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	run := func(ctx context.Context) HostResult {
		return RunHost(ctx, client, transport, manifest, HostQuestion{ID: question.ID, Query: question.Query}, observation.Initial, "single", "off")
	}
	results := make(chan HostResult, 2)
	go func() { results <- run(ctx) }()
	var heldUntil time.Time
	require.Eventually(t, func() bool {
		client.answerAdmission.mu.Lock()
		defer client.answerAdmission.mu.Unlock()
		heldUntil = client.answerAdmission.until
		return !heldUntil.IsZero()
	}, 4*time.Second, 5*time.Millisecond)
	first := <-dispatched
	require.GreaterOrEqual(t, heldUntil.Sub(first), 3*time.Second)
	short, stopShort := context.WithTimeout(ctx, 500*time.Millisecond)
	shortResult := run(short)
	stopShort()
	require.Contains(t, shortResult.Error, "deadline exceeded")
	require.Empty(t, shortResult.Attempts)
	cancelled, stop := context.WithCancel(ctx)
	defer stop()
	waiting := &observedAnswerWait{Context: cancelled, waiting: make(chan struct{})}
	stopped := make(chan HostResult, 1)
	go func() { stopped <- run(waiting) }()
	select {
	case <-waiting.waiting:
	case <-ctx.Done():
		t.Fatal("answer worker did not enter the 429 wait")
	}
	stop()
	select {
	case result := <-stopped:
		require.Contains(t, result.Error, "canceled")
		require.Empty(t, result.Attempts)
	case <-time.After(time.Second):
		t.Fatal("cancellation did not interrupt the 429 wait")
	}
	go func() { results <- run(ctx) }()
	select {
	case <-dispatched:
		t.Fatal("another worker dispatched while the 429 body was still open")
	case <-time.After(100 * time.Millisecond):
	}
	require.EqualValues(t, 1, count.Load())
	close(releaseBody)
	for range 2 {
		require.Empty(t, (<-results).Error)
		require.False(t, (<-dispatched).Before(heldUntil))
	}
	require.EqualValues(t, 3, count.Load())
}

func TestAnswerRetryAfterAcceptsDeltaAndHTTPDate(t *testing.T) {
	now := time.Date(2026, 11, 20, 4, 0, 0, 0, time.UTC)
	require.Equal(t, now.Add(7*time.Second), answerRetryAfter("7", now))
	require.True(t, now.Add(time.Minute).Equal(answerRetryAfter(now.Add(time.Minute).Format(http.TimeFormat), now)))
	for _, header := range []string{"9223372037", "999999999999999999999"} {
		require.Equal(t, now.Add(time.Duration(1<<63-1)), answerRetryAfter(header, now))
	}
	for _, header := range []string{"", "-1", "+1", "garbage", "999999999999999999999junk"} {
		require.True(t, answerRetryAfter(header, now).IsZero())
	}
}

const cloudflareTimeout = `{"status":524,"retryable":true,"retry_after":120,"ray_id":"fixture"}`

func TestHTTPAnswer524Hints(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		for _, tc := range []struct {
			headers []string
			body    string
			delay   time.Duration
			source  string
		}{
			{nil, cloudflareTimeout, 0, ""},
			{[]string{"0"}, cloudflareTimeout, 0, "header"},
			{[]string{"5"}, cloudflareTimeout, 5 * time.Second, "header"},
			{[]string{now.Add(time.Minute).UTC().Format(http.TimeFormat)}, "", time.Minute, "header"},
			{[]string{now.Add(-time.Minute).UTC().Format(http.TimeFormat)}, "", -time.Minute, "header"},
			{[]string{"5", "6"}, cloudflareTimeout, 0, ""},
			{[]string{"bogus"}, cloudflareTimeout, 0, ""},
		} {
			client := &http.Client{Transport: importStatusTransport(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 524, Header: http.Header{"Retry-After": tc.headers}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})}
			_, err := (AnswerTransport{URL: "https://fixture", Client: client}).Complete(t.Context(), modelprovider.StructuredRequest{})
			var status *HTTPStatusError
			require.ErrorAs(t, err, &status)
			require.Equal(t, tc.source, status.hintSource)
			require.Equal(t, len(tc.headers) > 0 && tc.source != "header", status.ignoredHeader)
			if tc.source == "" {
				require.Equal(t, time.Minute, scoringDue(status.retryAt).Sub(now))
			} else {
				require.Equal(t, tc.delay, status.retryAt.Sub(now))
			}
		}

	})
}

func TestHTTPAnswer524Interrupted(t *testing.T) {
	for _, header := range []string{"", "7"} {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "999")
			if header != "" {
				w.Header().Set("Retry-After", header)
			}
			w.WriteHeader(524)
			_, _ = io.WriteString(w, cloudflareTimeout)
		}))
		var logs bytes.Buffer
		start := time.Now()
		_, err := (AnswerTransport{URL: upstream.URL, Client: upstream.Client(), Capture: newRunnerCaptureFixture(&logs, "interrupted")}).Complete(t.Context(), modelprovider.StructuredRequest{})
		upstream.Close()
		var status *HTTPStatusError
		require.ErrorAs(t, err, &status)
		require.Equal(t, header == "", status.retryAt.IsZero())
		if header != "" {
			require.GreaterOrEqual(t, status.retryAt.Sub(start), 7*time.Second)
		}
		events := capturedEvents(t, logs.Bytes())
		require.Len(t, events, 2)
		require.Contains(t, string(events[1].Payload), `"state":"interrupted"`)
	}
}

func TestAnswer524DeadlineAndSharedHold(t *testing.T) {
	for _, limit := range []time.Duration{120 * time.Second, 180 * time.Second} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			defer cancel()
			client := &HTTPClient{}
			var calls int
			start := time.Now()
			transport := AnswerTransport{URL: "https://fixture", Client: &http.Client{Transport: importStatusTransport(func(*http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					time.AfterFunc(time.Minute, func() { client.answerAdmission.hold(start.Add(140 * time.Second)) })
					return &http.Response{StatusCode: 524, Header: http.Header{"Retry-After": {"120"}}, Body: io.NopCloser(strings.NewReader(cloudflareTimeout))}, nil
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(completeFixtureAnswer))}, nil
			})}}
			result := HostResult{Policy: "single"}
			retries := 0
			_, err := (answerExchange{live: true, client: client, transport: transport}).complete(ctx, modelprovider.StructuredRequest{}, &result, 0, &retries)
			if limit == 120*time.Second {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.Equal(t, 1, calls)
				require.Zero(t, time.Since(start))
			} else {
				require.NoError(t, err)
				require.Equal(t, 2, calls)
				require.Equal(t, 140*time.Second, time.Since(start))
			}
		})
	}
}

func TestAnswer524Exhaustion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		capture := newRunnerCaptureFixture(&logs, "exhaust")
		calls := 0
		transport := AnswerTransport{URL: "https://fixture", Capture: capture, Client: &http.Client{Transport: importStatusTransport(func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 524, Body: io.NopCloser(strings.NewReader(cloudflareTimeout))}, nil
		})}}
		exchange := answerExchange{live: true, client: &HTTPClient{Capture: capture}, transport: transport, questionID: "one", condition: "off"}
		result := HostResult{Policy: "single"}
		retries := 0
		start := time.Now()
		_, err := exchange.complete(t.Context(), modelprovider.StructuredRequest{}, &result, 0, &retries)
		require.ErrorContains(t, err, "524")
		require.Equal(t, 5, calls)
		require.Equal(t, 240*time.Second, time.Since(start))
		require.Len(t, result.Attempts, 5)
		waits, decisions := 0, 0
		for _, event := range capturedEvents(t, logs.Bytes()) {
			switch event.Kind {
			case "answer_retry_wait":
				waits++
				require.Contains(t, string(event.Payload), `"actual_wait_ms":60000`)
			case "answer_transport_retry":
				decisions++
				var decision map[string]any
				require.NoError(t, json.Unmarshal(event.Payload, &decision))
				require.EqualValues(t, decisions, decision["attempt"])
				require.EqualValues(t, 4, decision["retry_limit"])
				require.EqualValues(t, 5-decisions, decision["retries_remaining"])
				if decisions == 5 {
					require.Equal(t, "exhausted", decision["reason"])
					require.Zero(t, decision["wait_ms"])
					require.Equal(t, false, decision["retrying"])
				}
			}
		}
		require.Equal(t, 5, decisions)
		require.Equal(t, 5, strings.Count(logs.String(), `"level":"WARN"`))
		require.Equal(t, 4, waits)
	})
}

func TestAnswer524ConditionalRetry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		statuses []int
		wait     time.Duration
		failure  string
	}{
		{"gateway recovery", []int{503, 503, 524, 200}, 3 * time.Minute, ""},
		{"deadline", []int{524}, 0, "context deadline exceeded"},
		{"other status exhausted", []int{524, 524, 524, 524, 503}, 4 * time.Minute, "503"},
		{"exhausted shared hold", []int{524, 524, 524, 524, 429}, 4 * time.Minute, "429"},
		{"shared across regeneration", []int{524, 200, 503, 200, 503}, 2 * time.Minute, "503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer
				client := &HTTPClient{Capture: newRunnerCaptureFixture(&logs, "mixed")}
				count := 0
				transport := AnswerTransport{URL: "https://fixture", Capture: client.Capture, Client: &http.Client{Transport: importStatusTransport(func(*http.Request) (*http.Response, error) {
					require.Less(t, count, len(tc.statuses))
					status := tc.statuses[count]
					count++
					body := ""
					if status == 200 {
						body = completeFixtureAnswer
						if count < len(tc.statuses) {
							body = `{"choices":[]}`
						}
					}
					header := http.Header{}
					if status == 429 {
						header.Set("Retry-After", "60")
					}
					return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}, nil
				})}}
				q, obs, _, _, _ := scoringFixture()
				start := time.Now()
				ctx := t.Context()
				reason := "exhausted"
				if tc.name == "deadline" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
					defer cancel()
					reason = "deadline"
				}
				result := RunHost(ctx, client, transport, Manifest{Mode: "live", Model: "fixture", ContextWindowTokens: 300000},
					HostQuestion{ID: q.ID, Query: q.Query}, obs.Initial, "single", "off")
				require.Equal(t, len(tc.statuses), count)
				require.Len(t, result.Attempts, count)
				require.Len(t, result.Calls, 1)
				require.Equal(t, tc.wait, time.Since(start))
				if tc.failure == "" {
					require.Empty(t, result.Error)
					require.Equal(t, "Postgres", result.Answer)
				} else {
					require.Contains(t, result.Error, tc.failure)
					events := capturedEvents(t, logs.Bytes())
					decision := events[len(events)-2]
					require.Equal(t, "answer_transport_retry", decision.Kind)
					var data map[string]any
					require.NoError(t, json.Unmarshal(decision.Payload, &data))
					require.Equal(t, reason, data["reason"])
					require.Equal(t, false, data["retrying"])
					require.Zero(t, data["wait_ms"])
					if reason == "deadline" {
						require.EqualValues(t, 4, data["retries_remaining"])
					} else {
						require.Zero(t, data["retries_remaining"])
					}
				}
				if tc.failure == "429" {
					require.NoError(t, client.answerAdmission.wait(t.Context(), time.Time{}))
					require.Equal(t, tc.wait+time.Minute, time.Since(start))
				}
			})
		})
	}
}

func TestAnswer524ReadmissionStages(t *testing.T) {
	t.Run("retry releases worker", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			slot := &answerSlot{active: semaphore.NewWeighted(1)}
			require.NoError(t, slot.acquire(t.Context()))
			defer slot.release()
			e := answerExchange{live: true, client: &HTTPClient{}, slot: slot}
			var w retryWait
			var err error
			done := make(chan struct{})
			go func() {
				defer close(done)
				w, err = e.readmit(t.Context(), time.Now().Add(time.Second))
			}()
			synctest.Wait()
			require.True(t, slot.active.TryAcquire(1))
			slot.active.Release(1)
			<-done
			require.NoError(t, err)
			require.True(t, slot.held)
			require.Equal(t, 1000.0, *w.timer)
			require.Zero(t, *w.slot)
			require.Equal(t, *w.timer, w.total)
			require.Empty(t, w.interrupted)
		})
	})
	for _, stage := range []string{"timer", "slot", "admission", ""} {
		t.Run("interrupt-"+stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				slot := &answerSlot{active: semaphore.NewWeighted(1)}
				require.NoError(t, slot.acquire(ctx))
				defer slot.release()
				e := answerExchange{live: true, client: &HTTPClient{}, slot: slot}
				start := time.Now()
				done := make(chan struct{})
				var w retryWait
				var err error
				go func() { defer close(done); w, err = e.readmit(ctx, start.Add(time.Second)) }()
				synctest.Wait()
				other := answerSlot{active: slot.active}
				require.NoError(t, other.acquire(ctx))
				defer other.release()
				require.NoError(t, e.client.answerAdmission.wait(ctx, time.Time{}))
				e.client.answerAdmission.hold(start.Add(3 * time.Second))
				if stage == "timer" {
					time.Sleep(500 * time.Microsecond)
					cancel()
				} else {
					time.Sleep(1500 * time.Millisecond)
					if stage == "slot" {
						cancel()
					} else {
						other.release()
						synctest.Wait()
						if stage == "admission" {
							time.Sleep(time.Second)
							cancel()
						}
					}
				}
				<-done
				require.Equal(t, stage, w.interrupted)
				if stage != "" {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.NoError(t, err)
				}
				require.Zero(t, w.overhead)
				switch stage {
				case "timer":
					require.Equal(t, 0.5, *w.timer)
					require.Nil(t, w.slot)
					require.Nil(t, w.admission)
				case "slot":
					require.Equal(t, 500.0, *w.slot)
					require.Nil(t, w.admission)
				default:
					require.Equal(t, 1000.0, *w.timer)
					require.Equal(t, 500.0, *w.slot)
					require.Equal(t, w.total, *w.timer+*w.slot+*w.admission)
					if stage == "" {
						require.Equal(t, 1500.0, *w.admission)
					} else {
						require.Equal(t, 1000.0, *w.admission)
					}
				}
			})
		})
	}
}
