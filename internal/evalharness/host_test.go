package evalharness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/stretchr/testify/require"
)

type scriptedAnswer func(context.Context, modelprovider.StructuredRequest) (modelprovider.StructuredResult, error)

func (f scriptedAnswer) Complete(ctx context.Context, request modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
	return f(ctx, request)
}

func TestConditionProgressCountsCompletedAndFailedAnswers(t *testing.T) {
	question, observation, bySource, mapping, canonical := scoringFixture()
	failedQuestion := question
	failedQuestion.ID, failedQuestion.Query = "failed-question", "Provider failure"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "recall_memory", r.Header.Get("Mcp-Name"))
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"structuredContent": observation.Initial.Result}}))
	}))
	defer server.Close()
	var logs bytes.Buffer
	client := &HTTPClient{BaseURL: server.URL, APIKey: "synthetic", Client: server.Client(), Capture: captureFixture(&logs)}
	transport := scriptedAnswer(func(_ context.Context, request modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		var input struct{ Question string }
		require.NoError(t, json.Unmarshal([]byte(request.Messages[1].Content), &input))
		if input.Question == failedQuestion.Query {
			return modelprovider.StructuredResult{}, errors.New("provider unavailable")
		}
		body, err := json.Marshal(hostAction{Action: "answer", Answer: "Postgres", Citations: []Citation{}})
		return modelprovider.StructuredResult{Content: string(body)}, err
	})
	corpus := []CorpusItem{}
	for _, item := range bySource {
		corpus = append(corpus, item)
	}
	scores, err := runCondition(context.Background(), Manifest{Model: "synthetic", ContextWindowTokens: 500000}, corpus, []Question{question, failedQuestion}, mapping, canonical, client, transport, nil)
	require.NoError(t, err)
	require.Len(t, scores, 4)
	progress := capturedProgress(t, logs.Bytes())
	require.GreaterOrEqual(t, len(progress), 2)
	require.Equal(t, captureProgress{Stage: "questions", Condition: "off", Unit: "answers", Total: 4, Remaining: 4}, progress[0])
	require.Equal(t, captureProgress{Stage: "questions", Condition: "off", Unit: "answers", Total: 4, Completed: 2, Failed: 2}, progress[len(progress)-1])
}

func TestIndependentHostsShareInitialRecallAndEnforceEightCalls(t *testing.T) {
	additional := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		additional++
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"structuredContent": map[string]any{"results": []any{}, "related_topics": []any{}}}}))
	}))
	defer server.Close()
	client := &HTTPClient{BaseURL: server.URL, APIKey: "synthetic", Client: server.Client()}
	q, observation, _, _, _ := scoringFixture()
	q.Answers = []string{"gold-answer-canary"}
	q.GoldSources = []string{"gold-source-canary"}
	initial := observation.Initial
	requests := []modelprovider.StructuredRequest{}
	transport := scriptedAnswer(func(ctx context.Context, request modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		requests = append(requests, request)
		encoded, _ := json.Marshal(request.Messages)
		require.NotContains(t, string(encoded), "gold-answer-canary")
		require.NotContains(t, string(encoded), "gold-source-canary")
		var body struct {
			Policy    string `json:"policy"`
			Remaining int    `json:"remaining_memory_calls"`
		}
		for _, message := range request.Messages {
			if message.Role == "user" {
				_ = json.Unmarshal([]byte(message.Content), &body)
			}
		}
		action := hostAction{Action: "answer", Answer: "Postgres", Citations: []Citation{}}
		if body.Policy == "multi_turn" && body.Remaining > 0 {
			action.Action = "recall"
			action.Query = "additional question"
		}
		data, _ := json.Marshal(action)
		return modelprovider.StructuredResult{Content: string(data)}, nil
	})
	manifest := Manifest{Model: "synthetic-model", ContextWindowTokens: 300000}
	single := RunHost(context.Background(), client, transport, manifest, HostQuestion{ID: q.ID, Query: q.Query}, initial, "single", "off")
	multi := RunHost(context.Background(), client, transport, manifest, HostQuestion{ID: q.ID, Query: q.Query}, initial, "multi_turn", "off")
	require.Empty(t, single.Error)
	require.Empty(t, multi.Error)
	require.Len(t, single.Calls, 1)
	require.Len(t, multi.Calls, 8)
	require.Equal(t, 7, additional)
	require.Equal(t, initial, single.Calls[0])
	require.Equal(t, initial, multi.Calls[0])
	require.Equal(t, requests[0].Messages[0], requests[1].Messages[0])
	require.Len(t, requests[1].Messages, 2, "the second policy starts an independent conversation")
	for _, attempt := range multi.Attempts {
		require.Equal(t, "unavailable", attempt.UsageState)
	}
	_, present := initial.Result["unexpected_mutation"]
	require.False(t, present)
}

func TestHostRejectsInventedTopicsTraceAndMalformedCompleteResponses(t *testing.T) {
	_, observation, _, _, _ := scoringFixture()
	calls := []MemoryCall{observation.Initial}
	for _, action := range []hostAction{{Action: "trace", EvidenceID: "undelivered", Citations: []Citation{}}, {Action: "topic", TopicID: "invented", Citations: []Citation{}}} {
		require.Error(t, validateHostAction(action, calls, []string{"trace", "topic"}))
	}
	calls[0].Result["related_topics"] = []any{map[string]any{"topic_id": "returned"}}
	require.NoError(t, validateHostAction(hostAction{Action: "topic", TopicID: "returned", Citations: []Citation{}}, calls, []string{"topic"}))
	require.NoError(t, validateHostAction(hostAction{Action: "trace", EvidenceID: testEvidenceA1, Citations: []Citation{}}, calls, []string{"trace"}))
	count := 0
	transport := scriptedAnswer(func(context.Context, modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		count++
		return modelprovider.StructuredResult{Content: `{"action":"answer"}`, UsageAvailable: true, PromptTokens: 2, CompletionTokens: 3, TotalTokens: 5}, nil
	})
	result := RunHost(context.Background(), &HTTPClient{}, transport, Manifest{Model: "fixture", ContextWindowTokens: 300000}, HostQuestion{ID: "q", Query: "question"}, observation.Initial, "single", "off")
	require.Equal(t, 3, count)
	require.Contains(t, result.Error, "regeneration exhausted")
	require.Len(t, result.Attempts, 3)
	require.Equal(t, 5, result.Attempts[0].Total)
	count = 0
	result = RunHost(context.Background(), &HTTPClient{}, transport, Manifest{Model: "fixture", ContextWindowTokens: 1}, HostQuestion{ID: "q", Query: strings.Repeat("overlong ", 100)}, observation.Initial, "single", "off")
	require.Contains(t, result.Error, "context")
	require.Zero(t, count)
}

func TestHostReturnedTopicAndAuthorizedTraceRemainIndependentAndBounded(t *testing.T) {
	for _, mismatch := range []bool{false, true} {
		t.Run(map[bool]string{false: "delivered Evidence", true: "wrong Trace identity"}[mismatch], func(t *testing.T) {
			_, observation, _, _, _ := scoringFixture()
			initial := observation.Initial
			initial.Result["related_topics"] = []any{map[string]any{"topic_id": "returned-topic"}}
			var logs bytes.Buffer
			var requests atomic.Int32
			seen := make(chan map[string]any, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var rpc struct {
					Params struct {
						Name      string
						Arguments map[string]any
					}
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&rpc))
				if requests.Add(1)%5 != 0 {
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(503)
					return
				}
				seen <- rpc.Params.Arguments
				var result map[string]any
				if rpc.Params.Name == "recall_memory" {
					require.Equal(t, []any{"returned-topic"}, rpc.Params.Arguments["topic_ids"])
					require.Contains(t, rpc.Params.Arguments["known_evidence_ids"], testEvidenceA1)
					result = map[string]any{"results": []any{}, "related_topics": []any{}}
				} else {
					require.Equal(t, "trace_memory", rpc.Params.Name)
					require.Equal(t, testEvidenceA1, rpc.Params.Arguments["evidence_id"])
					require.Equal(t, true, rpc.Params.Arguments["include_evidence_content"])
					require.EqualValues(t, 16384, rpc.Params.Arguments["max_fragment_content_runes"])
					id := testEvidenceA1
					if mismatch {
						id = testEvidenceA2
					}
					result = map[string]any{"evidence": map[string]any{"evidence_id": id, "content": "Exact canonical Evidence."}, "occurrences": []any{map[string]any{"content": "Exact source occurrence."}}}
				}
				require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"structuredContent": result}}))
			}))
			defer server.Close()
			client := &HTTPClient{BaseURL: server.URL, APIKey: "synthetic", Client: server.Client(), Capture: captureFixture(&logs)}
			turns := 0
			transport := scriptedAnswer(func(context.Context, modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
				turns++
				action := hostAction{Citations: []Citation{}}
				switch turns {
				case 1:
					action.Action, action.TopicID = "topic", "returned-topic"
				case 2:
					action.Action, action.EvidenceID = "trace", testEvidenceA1
				default:
					action.Action, action.Answer = "answer", "PostgreSQL"
					action.Citations = []Citation{{EvidenceID: testEvidenceA1, Quote: "Exact canonical Evidence."}}
				}
				body, err := json.Marshal(action)
				return modelprovider.StructuredResult{Content: string(body), UsageAvailable: true, PromptTokens: 2, CompletionTokens: 3, TotalTokens: 8}, err
			})
			result := RunHost(context.Background(), client, transport, Manifest{Mode: "live", Model: "synthetic", ContextWindowTokens: 300000}, HostQuestion{ID: "question", Query: "public question"}, initial, "multi_turn", "off")
			require.Len(t, result.Calls, 3)
			require.Equal(t, 2, len(seen))
			require.EqualValues(t, 10, requests.Load())
			if mismatch {
				require.Contains(t, result.Error, "Trace response differs")
				require.Equal(t, 2, turns)
				require.Empty(t, deliveredText(result.Calls[2]))
			} else {
				require.Empty(t, result.Error)
				require.Equal(t, 3, turns)
				require.Equal(t, []string{"Exact canonical Evidence.", "Exact source occurrence."}, deliveredText(result.Calls[2])[testEvidenceA1])
			}
			for _, attempt := range result.Attempts {
				require.Equal(t, "unreconciled", attempt.UsageState)
			}
			require.Equal(t, initial, result.Calls[0])
		})
	}
}

func TestHostRetainsFailedAttemptsAndStopsAfterInitialRecallFailure(t *testing.T) {
	_, observation, _, _, _ := scoringFixture()
	var logs bytes.Buffer
	capture := captureFixture(&logs)
	const key = "host-key-canary-4193"
	capture.Protector = NewRunnerCredentialProtector(key)
	client := &HTTPClient{Capture: capture}
	calls := 0
	transport := scriptedAnswer(func(context.Context, modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
		calls++
		return modelprovider.StructuredResult{}, errors.New("provider unavailable " + key)
	})
	manifest := Manifest{Model: "synthetic", ContextWindowTokens: 300000}
	result := RunHost(context.Background(), client, transport, manifest, HostQuestion{ID: "question", Query: "public question"}, observation.Initial, "single", "off")
	require.Equal(t, 1, calls)
	require.Contains(t, result.Error, "provider unavailable")
	require.NotContains(t, result.Error, key)
	require.Len(t, result.Attempts, 1)
	require.Equal(t, "unavailable", result.Attempts[0].UsageState)
	failed := observation.Initial
	failed.Error = "Recall unavailable"
	result = RunHost(context.Background(), client, transport, manifest, HostQuestion{}, failed, "single", "off")
	require.Equal(t, 1, calls)
	require.Equal(t, "initial Recall failed", result.Error)
	require.Empty(t, result.Attempts)
	result = RunHost(context.Background(), client, nil, manifest, HostQuestion{}, observation.Initial, "single", "off")
	require.Equal(t, "answer transport unavailable", result.Error)
}

func TestCondition524Admission(t *testing.T) {
	for _, mode := range []string{"drain", "all parked", "cancel queued"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q, observation, bySource, mapping, canonical := scoringFixture()
				corpus := []CorpusItem{}
				for _, item := range bySource {
					corpus = append(corpus, item)
				}
				questions := make([]Question, 18)
				for i := range questions {
					q.ID = fmt.Sprint(i)
					q.Query = "question " + q.ID
					questions[i] = q
				}
				manifest := Manifest{Mode: "live", ReaderMode: readerBoth, AnswerWorkers: 6, Model: "fixture", ContextWindowTokens: 300000}
				checkpoint, err := newScoreCheckpoint(filepath.Join(t.TempDir(), "output"), Report{})
				require.NoError(t, err)
				var recalls, calls, active, peak atomic.Int32
				packet, err := json.Marshal(map[string]any{"result": map[string]any{"structuredContent": observation.Initial.Result}})
				require.NoError(t, err)
				client := &HTTPClient{BaseURL: "https://memory", APIKey: "fixture", Client: &http.Client{Transport: importStatusTransport(func(*http.Request) (*http.Response, error) {
					recalls.Add(1)
					return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(packet))}, nil
				})}}
				release := make(chan struct{})
				timeout := make(chan struct{})
				var original []byte
				var retried atomic.Bool
				transport := AnswerTransport{URL: "https://fixture", Client: &http.Client{Transport: importStatusTransport(func(r *http.Request) (*http.Response, error) {
					current := active.Add(1)
					defer active.Add(-1)
					for old := peak.Load(); current > old; old = peak.Load() {
						if peak.CompareAndSwap(old, current) {
							break
						}
					}
					n := calls.Add(1)
					body, err := io.ReadAll(r.Body)
					if err != nil {
						return nil, err
					}
					if n == 6 || mode == "all parked" {
						if mode != "all parked" {
							original = body
							<-timeout
						}
						return &http.Response{StatusCode: 524, Body: io.NopCloser(strings.NewReader(cloudflareTimeout))}, nil
					}
					select {
					case <-release:
					case <-r.Context().Done():
						return nil, r.Context().Err()
					}
					if n > 7 && bytes.Equal(original, body) {
						retried.Store(true)
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(completeFixtureAnswer))}, nil
				})}}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var scores []CaseScore
				var runErr error
				done := make(chan struct{})
				go func() {
					defer close(done)
					scores, runErr = runCondition(ctx, manifest, corpus, questions, mapping, canonical, client, transport, checkpoint)
				}()
				synctest.Wait()
				if mode == "all parked" {
					require.EqualValues(t, 12, recalls.Load())
					require.EqualValues(t, 12, calls.Load())
				} else {
					require.EqualValues(t, 6, calls.Load())
					close(timeout)
					synctest.Wait()
					require.EqualValues(t, 7, recalls.Load())
					require.EqualValues(t, 7, calls.Load())
					require.EqualValues(t, 6, active.Load())
					time.Sleep(121 * time.Second)
					synctest.Wait()
					require.EqualValues(t, 7, calls.Load())
				}
				files, err := os.ReadDir(checkpoint.directory)
				require.NoError(t, err)
				require.Len(t, files, 1)
				if mode != "drain" {
					cancel()
					<-done
					require.ErrorIs(t, runErr, context.Canceled)
					require.Zero(t, active.Load())
					return
				}
				close(release)
				<-done
				require.True(t, retried.Load())
				require.NoError(t, runErr)
				require.EqualValues(t, 6, peak.Load())
				require.EqualValues(t, 18, recalls.Load())
				require.EqualValues(t, 37, calls.Load())
				require.Len(t, scores, 36)
				for i := range questions {
					for _, policy := range []string{"single", "multi_turn"} {
						data, err := os.ReadFile(filepath.Join(checkpoint.directory, scoreFilename(i, policy)))
						require.NoError(t, err)
						var record checkpointScore
						require.NoError(t, json.Unmarshal(data, &record))
						require.True(t, record.Score.Completed)
						require.Equal(t, questions[i].ID, record.Score.QuestionID)
						require.Equal(t, policy, record.Score.Policy)
					}
				}
			})
		})
	}
}

func TestAnswer524MultiTurn(t *testing.T) {
	q, observation, _, _, _ := scoringFixture()
	var recalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if recalls.Add(1) < 5 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(499)
			return
		}
		var request struct {
			Params struct {
				Arguments struct {
					Known []string `json:"known_evidence_ids"`
				}
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		if !slices.Equal(request.Params.Arguments.Known, knownEvidence([]MemoryCall{observation.Initial})) {
			t.Error("incorrect exclusion list")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"structuredContent": map[string]any{"results": []any{}}}})
	}))
	defer server.Close()
	var inputs []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		inputs = append(inputs, string(data))
		switch len(inputs) {
		case 1, 2, 3, 5, 6, 7:
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(524)
		case 4:
			action, _ := json.Marshal(hostAction{Action: "recall", Query: "more memory", Citations: []Citation{}})
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": string(action)}, "finish_reason": "stop"}}})
		default:
			_, _ = io.WriteString(w, completeFixtureAnswer)
		}
	}))
	client := &HTTPClient{BaseURL: server.URL, APIKey: "fixture", Client: server.Client(), Capture: captureFixture(&bytes.Buffer{})}
	result := RunHost(t.Context(), client, AnswerTransport{URL: upstream.URL, Client: upstream.Client()}, Manifest{Mode: "live", Model: "fixture", ContextWindowTokens: 300000}, HostQuestion{ID: q.ID, Query: q.Query}, observation.Initial, "multi_turn", "off")
	upstream.Close()
	require.Empty(t, result.Error)
	require.Len(t, result.Calls, 2)
	require.Len(t, inputs, 8)
	require.NotEqual(t, inputs[0], inputs[4])
	for i, input := range inputs {
		require.Equal(t, inputs[i/4*4], input)
	}
	require.EqualValues(t, 5, recalls.Load())
	require.Equal(t, 6, result.ReaderWait.Retries)
}

func TestReaderInputProjection(t *testing.T) {
	q, o, _, _, _ := scoringFixture()
	call := o.Initial
	call.ElapsedMS = 123
	call.Arguments = map[string]any{"query": q.Query, "limit": 10}
	call.Result["recall_id"] = "rec-random"
	call.Result["correlation_id"] = "operational"
	call.Result["suggested_actions"] = []any{map[string]any{"recall_event_id": "feedback", "guidance": "retain"}}
	call.Result["conflicts"] = []any{map[string]any{"quote": "original", "correlation_id": "semantic"}}
	original, err := json.Marshal(call)
	require.NoError(t, err)
	run := func(policy string, call MemoryCall) string {
		var logs bytes.Buffer
		capture := captureFixture(&logs)
		require.NoError(t, capture.Emit("initial_recall", map[string]any{"call": call, "question_id": q.ID}))
		var wire string
		transport := scriptedAnswer(func(_ context.Context, r modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
			wire = r.Messages[1].Content
			data, err := json.Marshal(hostAction{Action: "answer", Answer: "Postgres", Citations: []Citation{}})
			return modelprovider.StructuredResult{Content: string(data)}, err
		})
		got := RunHost(t.Context(), &HTTPClient{Capture: capture}, transport, Manifest{Model: "fixture", ContextWindowTokens: 300000}, HostQuestion{ID: q.ID, Query: q.Query}, call, policy, "off")
		require.Empty(t, got.Error)
		require.Equal(t, readerVersion, got.ReaderVersion)
		require.Equal(t, bytesHash([]byte(wire)), got.ReaderDigest)
		previous, err := json.Marshal(map[string]any{"memory_calls": got.Calls, "question": q.Query, "policy": policy, "remaining_memory_calls": 7})
		require.NoError(t, err)
		var old map[string]any
		require.NoError(t, json.Unmarshal(previous, &old))
		raw := old["memory_calls"].([]any)[0].(map[string]any)
		delete(raw, "elapsed_ms")
		result := raw["result"].(map[string]any)
		delete(result, "correlation_id")
		delete(result, "recall_id")
		delete(result["suggested_actions"].([]any)[0].(map[string]any), "recall_event_id")
		expected, err := json.Marshal(old)
		require.NoError(t, err)
		require.JSONEq(t, string(expected), wire)
		events := capturedEvents(t, logs.Bytes())
		require.Equal(t, "initial_recall", events[0].Kind)
		require.Contains(t, string(events[0].Payload), "elapsed_ms")
		require.Equal(t, "reader_input_identity", events[1].Kind)
		require.Contains(t, string(events[1].Payload), got.ReaderDigest)
		require.Equal(t, "reader_turn_size", events[2].Kind)
		require.Equal(t, "answer_request", events[3].Kind)
		return wire
	}
	first := run("single", call)
	after, err := json.Marshal(call)
	require.NoError(t, err)
	require.Equal(t, original, after)
	call.ElapsedMS++
	call.Result["recall_id"] = "another"
	call.Result["correlation_id"] = "different"
	call.Result["suggested_actions"] = []any{map[string]any{"guidance": "retain", "recall_event_id": "changed"}}
	call.Arguments = map[string]any{"limit": 10, "query": q.Query}
	require.Equal(t, first, run("single", call))
	require.NotEqual(t, first, run("multi_turn", call))
	call.Result["conflicts"].([]any)[0].(map[string]any)["quote"] = "changed"
	second := run("single", call)
	require.NotEqual(t, first, second)
	rows := call.Result["results"].([]any)
	rows[0], rows[1] = rows[1], rows[0]
	require.NotEqual(t, second, run("single", call))
	multi, err := readerMessage(q.Query, "multi_turn", []MemoryCall{call, {Tool: "trace_memory", Error: "unavailable", ElapsedMS: 8}})
	require.NoError(t, err)
	require.Contains(t, string(multi), `"remaining_memory_calls":6`)
	require.Contains(t, string(multi), "unavailable")
	require.NotContains(t, string(multi), "elapsed_ms")
	for _, bad := range []MemoryCall{{Error: "failed"}, {Result: map[string]any{"invalid": make(chan int)}}} {
		failed := RunHost(t.Context(), &HTTPClient{}, nil, Manifest{}, HostQuestion{}, bad, "single", "off")
		require.NotEmpty(t, failed.Error)
		require.Empty(t, failed.ReaderDigest)
		require.Empty(t, failed.ReaderVersion)
	}
}

func TestReaderInputWireConcurrent(t *testing.T) {
	q, o, corpus, mapping, canonical := scoringFixture()
	o.Initial.ElapsedMS = 39
	o.Initial.Result["recall_id"] = "generated"
	original, err := json.Marshal(o.Initial)
	require.NoError(t, err)
	initial, _, err := scoreInitial(q, o, corpus, mapping, canonical)
	require.NoError(t, err)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+runnerCaptureCanary {
			t.Error("missing provider authentication")
		}
		_, _ = io.WriteString(w, completeFixtureAnswer)
	}))
	defer upstream.Close()
	policies := []string{"single", "multi_turn", "single", "multi_turn"}
	hosts := make([]HostResult, len(policies))
	logs := make([]bytes.Buffer, len(policies))
	var wg sync.WaitGroup
	for i, policy := range policies {
		wg.Go(func() {
			run := fmt.Sprintf("wire-%d", i)
			c := newRunnerCaptureFixture(&logs[i], run)
			if err := c.Emit("initial_recall", map[string]any{"question_id": q.ID, "condition": "off", "call": o.Initial}); err != nil {
				t.Error(err)
				return
			}
			transport := AnswerTransport{URL: upstream.URL, Key: runnerCaptureCanary, Client: upstream.Client(), Capture: c}
			hosts[i] = RunHost(t.Context(), &HTTPClient{Capture: c}, transport, Manifest{RunID: run, Model: "fixture", ContextWindowTokens: 300000}, HostQuestion{ID: q.ID, Query: q.Query}, o.Initial, policy, "off")
		})
	}
	wg.Wait()
	for i, host := range hosts {
		require.Empty(t, host.Error)
		require.Equal(t, hosts[i%2].ReaderDigest, host.ReaderDigest)
		require.NotContains(t, logs[i].String(), runnerCaptureCanary)
		for _, line := range bytes.Split(bytes.TrimSpace(logs[i].Bytes()), []byte("\n")) {
			var row struct {
				Run   string `json:"run_id"`
				Level string
			}
			require.NoError(t, json.Unmarshal(line, &row))
			require.Equal(t, fmt.Sprintf("wire-%d", i), row.Run)
			require.Equal(t, "DEBUG", row.Level)
		}
		records := map[string]map[string]any{}
		for _, event := range capturedEvents(t, logs[i].Bytes()) {
			var fields map[string]any
			require.NoError(t, json.Unmarshal(event.Payload, &fields))
			records[event.Kind] = fields
		}
		for _, kind := range []string{"initial_recall", "reader_input_identity", "answer_request"} {
			require.Equal(t, q.ID, records[kind]["question_id"])
			require.Equal(t, "off", records[kind]["condition"])
		}
		for _, kind := range []string{"reader_input_identity", "answer_request", "answer_wire_request"} {
			require.Equal(t, "off:"+host.Policy+":"+q.ID, records[kind]["operation_id"])
			require.Equal(t, float64(1), records[kind]["attempt"])
			if kind != "answer_wire_request" {
				require.Equal(t, float64(1), records[kind]["turn"])
				require.Equal(t, host.Policy, records[kind]["policy"])
			}
		}
		messages := records["answer_wire_request"]["body"].(map[string]any)["messages"].([]any)
		identity := records["reader_input_identity"]
		require.Equal(t, readerVersion, identity["reader_input_version"])
		require.Equal(t, bytesHash([]byte(messages[0].(map[string]any)["content"].(string))), identity["prompt_sha256"])
		user := messages[1].(map[string]any)["content"].(string)
		require.Equal(t, bytesHash([]byte(user)), identity["reader_input_sha256"])
		require.Equal(t, host.ReaderDigest, identity["reader_input_sha256"])
		require.NotEqual(t, host.ReaderDigest, identity["prompt_sha256"])
		require.NotEqual(t, host.ReaderDigest, initial.InitialDigest)
		require.NotContains(t, user, "elapsed_ms")
		require.NotContains(t, user, "generated")
		require.Equal(t, "generated", records["initial_recall"]["call"].(map[string]any)["result"].(map[string]any)["recall_id"])
	}
	require.NotEqual(t, hosts[0].ReaderDigest, hosts[1].ReaderDigest)
	hosts[0].Calls[0].Result["recall_id"] = "local"
	require.Equal(t, "generated", hosts[1].Calls[0].Result["recall_id"])
	after, err := json.Marshal(o.Initial)
	require.NoError(t, err)
	require.Equal(t, original, after)
}
