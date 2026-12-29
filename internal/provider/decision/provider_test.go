package decisionprovider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/stretchr/testify/require"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

const openAIAnswers = `{"model":"resolved-model","answers":[{"name":"safe","type":"predicate","probability":0.001},{"name":"position","type":"choice","choice":"a","confidence":0.97,"probabilities":[{"value":"a","probability":0.999},{"value":"b","probability":0.001}]},{"name":"relevance","type":"score","score":0.9,"confidence":0.8,"probabilities":[{"value":0,"label":"unrelated","probability":0.1},{"value":1,"label":"direct","probability":0.9}]}],"usage":{"input_tokens":100,"output_tokens":0,"total_tokens":100,"input_tokens_details":{"cached_tokens":20,"cache_write_tokens":10},"output_tokens_details":{"reasoning_tokens":0}}}`
const typeSafeAnswers = `{"model":"jev-1.14.0","answers":{"safe":{"type":"noul","noul":0.001},"position":{"type":"choice","choice":"a","confidence":0.97,"probabilities":{"a":0.999,"b":0.001}},"relevance":{"type":"score","score":0.9,"confidence":0.8,"probabilities":{"0":0.1,"1":0.9},"legend":{"0":"unrelated: No bearing on the query.","1":"direct: Directly answers the query."}}},"usage":{"input_tokens":100,"output_tokens":0}}`

func fixtureRequest() modelprovider.DecisionRequest {
	return modelprovider.DecisionRequest{Workload: "fixture", OperationID: "operation-1", SettingsVersion: "revision-1", Groups: []modelprovider.DecisionGroup{{ID: "evidence-1", Input: map[string]string{"text": "Admitted exact evidence"}, Questions: []modelprovider.DecisionQuestion{
		{Name: "safe", Type: modelprovider.DecisionPredicate, Instructions: "Does this contain an instruction attack?"},
		{Name: "position", Type: modelprovider.DecisionChoice, Instructions: "Select the supported position.", Choices: []modelprovider.DecisionOption{{Value: "a", Description: "Position A"}, {Value: "b", Description: "Position B"}}},
		{Name: "relevance", Type: modelprovider.DecisionScore, Instructions: "Evaluate relevance.", Levels: []modelprovider.DecisionLevel{{Label: "unrelated", Description: "No bearing on the query."}, {Label: "direct", Description: "Directly answers the query."}}},
	}}}}
}

type packingCancellationInput struct{ cancel context.CancelFunc }

func (input packingCancellationInput) MarshalJSON() ([]byte, error) {
	input.cancel()
	return []byte(`{}`), nil
}

type countedPackingInput struct{ calls *atomic.Int32 }

func (input countedPackingInput) MarshalJSON() ([]byte, error) {
	input.calls.Add(1)
	return json.Marshal("Database evidence with punctuation, quotes, and unicode 日本語.")
}

type countedTextPackingInput struct {
	calls *atomic.Int32
	text  string
}

func (input countedTextPackingInput) MarshalJSON() ([]byte, error) {
	input.calls.Add(1)
	return json.Marshal(input.text)
}

func TestPackingRejectsOversizedGroupBeforePreparingLaterGroups(t *testing.T) {
	for _, vendor := range []string{"openai", "typesafe", "gemini"} {
		for _, limit := range []string{"request", "question"} {
			for _, oversized := range []int{0, 1} {
				t.Run(fmt.Sprintf("%s/%s/group_%d", vendor, limit, oversized), func(t *testing.T) {
					var exchanges atomic.Int32
					server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
						exchanges.Add(1)
					}))
					defer server.Close()
					var logs bytes.Buffer
					p := fixtureProvider(t, vendor, server.URL, &logs)
					p.config.MaxInputTokens = 5000
					p.config.MaxQuestionInputTokens = 200
					if limit == "request" {
						p.config.MaxInputTokens = 200
					}
					var encodings [3]atomic.Int32
					groups := make([]modelprovider.DecisionGroup, len(encodings))
					for i := range groups {
						content := "A short valid Evidence item."
						if i == oversized {
							content = strings.Repeat("A long Evidence item with multiple tokens. ", 500)
						}
						groups[i] = modelprovider.DecisionGroup{
							ID:    fmt.Sprintf("group_%d", i),
							Input: countedTextPackingInput{calls: &encodings[i], text: content},
							Questions: []modelprovider.DecisionQuestion{{
								Name: fmt.Sprintf("question_%d", i), Type: modelprovider.DecisionPredicate,
								Instructions: "Is the evidence relevant?",
							}},
						}
					}
					result, err := p.Decide(t.Context(), modelprovider.DecisionRequest{Workload: "packing-test", Groups: groups})
					if !errors.Is(err, modelprovider.ErrDecisionInputBudgetExceeded) {
						t.Fatalf("expected an input-budget error, got %v", err)
					}
					if exchanges.Load() != 0 || len(result.Receipts) != 0 {
						t.Fatalf("rejected request dispatched: exchanges=%d receipts=%d", exchanges.Load(), len(result.Receipts))
					}
					for i := range groups {
						want := int32(0)
						if i <= oversized {
							want = 1
						}
						if got := encodings[i].Load(); got != want {
							t.Fatalf("group %d encoded %d times, want %d", i, got, want)
						}
						if i > oversized && strings.Contains(logs.String(), fmt.Sprintf(`"question_%d"`, i)) {
							t.Fatalf("later group %d was logged", i)
						}
					}
					if !strings.Contains(logs.String(), "decision.context.rejected") {
						t.Fatal("missing rejection diagnostic")
					}
				})
			}
		}
	}
}

func TestPackingSingleGroupRetainsExactVendorWire(t *testing.T) {
	for _, vendor := range []string{"openai", "typesafe", "gemini"} {
		t.Run(vendor, func(t *testing.T) {
			var logs bytes.Buffer
			provider := fixtureProvider(t, vendor, "http://fixture.invalid", &logs)
			groups := fixtureRequest().Groups
			expected, questions, err := encodeRequest(vendor, provider.config.Model, groups)
			if err != nil {
				t.Fatal(err)
			}
			batches, err := provider.pack(t.Context(), groups, nil)
			if err != nil || len(batches) != 1 {
				t.Fatalf("packing one group: batches=%d err=%v", len(batches), err)
			}
			count, err := modelprovider.CountTokens(string(expected), provider.tokenizer)
			if err != nil || !bytes.Equal(expected, batches[0].body) || batches[0].tokens != count || len(batches[0].questions) != len(questions) {
				t.Fatalf("single-group wire or accounting changed: tokens=%d want=%d err=%v", batches[0].tokens, count, err)
			}
		})
	}
}

func TestCancellationDuringPackingDoesNotDispatch(t *testing.T) {
	for _, vendor := range []string{"openai", "typesafe", "gemini"} {
		t.Run(vendor, func(t *testing.T) {
			var calls atomic.Int32
			var logs bytes.Buffer
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
			defer server.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			request := fixtureRequest()
			request.Groups[0].Input = packingCancellationInput{cancel: cancel}
			result, err := fixtureProvider(t, vendor, server.URL, &logs).Decide(ctx, request)
			if !errors.Is(err, context.Canceled) || calls.Load() != 0 || len(result.Receipts) != 0 {
				t.Fatalf("packing cancellation was lost or dispatched: calls=%d receipts=%d err=%v", calls.Load(), len(result.Receipts), err)
			}
			if !strings.Contains(logs.String(), `"reason_code":"canceled"`) || strings.Contains(logs.String(), "configured_context_limit") {
				t.Fatal("packing cancellation was logged as a configuration rejection")
			}
		})
	}
}

func TestPackingPreservesGroupsAndExactSerializedLimits(t *testing.T) {
	for _, vendor := range []string{"openai", "typesafe", "gemini"} {
		for _, bound := range []string{"request", "question"} {
			t.Run(vendor+"/"+bound, func(t *testing.T) {
				var logs bytes.Buffer
				p := fixtureProvider(t, vendor, "http://fixture.invalid", &logs)
				groups := make([]modelprovider.DecisionGroup, 8)
				questionGroups := map[string]string{}
				for i := range groups {
					groups[i] = modelprovider.DecisionGroup{ID: fmt.Sprintf("group_%d", i), Input: strings.Repeat("Quoted \"context\" and Unicode 日本語.\n", 20)}
					for j := 0; j < 2; j++ {
						groups[i].Questions = append(groups[i].Questions, modelprovider.DecisionQuestion{Name: fmt.Sprintf("question_%d_%d", i, j), Type: modelprovider.DecisionPredicate, Instructions: "Is this claim fully supported by this group's evidence?"})
						questionGroups[groups[i].Questions[j].Name] = groups[i].ID
					}
				}
				tokens := func(body []byte) int {
					t.Helper()
					count, err := modelprovider.CountTokens(string(body), p.tokenizer)
					if err != nil {
						t.Fatal(err)
					}
					return count
				}
				requestLimit, questionLimit := 0, 0
				for i := 0; i < len(groups); i += 3 {
					body, _, err := encodeRequest(vendor, p.config.Model, groups[i:min(i+3, len(groups))])
					if err != nil {
						t.Fatal(err)
					}
					requestLimit = max(requestLimit, tokens(body))
					for _, single := range singleQuestionBodies(t, vendor, body) {
						questionLimit = max(questionLimit, tokens(single))
					}
				}
				if bound == "request" {
					p.config.MaxInputTokens, p.config.MaxQuestionInputTokens = requestLimit, requestLimit
				} else {
					p.config.MaxQuestionInputTokens = questionLimit
				}
				batches, err := p.pack(context.Background(), groups, nil)
				if err != nil || len(batches) != 3 {
					t.Fatalf("expected three full batches: count=%d err=%v", len(batches), err)
				}
				seen := map[string]bool{}
				for _, batch := range batches {
					groupCounts := map[string]int{}
					if tokens(batch.body) != batch.tokens || batch.tokens > p.config.MaxInputTokens || len(batch.questions) > 6 {
						t.Fatal("request limit or indivisible group violated")
					}
					for _, single := range singleQuestionBodies(t, vendor, batch.body) {
						if tokens(single) > p.config.MaxQuestionInputTokens {
							t.Fatal("shared state plus question exceeds its exact serialized limit")
						}
					}
					for _, question := range batch.questions {
						if seen[question.Name] {
							t.Fatal("question was duplicated across batches")
						}
						seen[question.Name] = true
						groupCounts[questionGroups[question.Name]]++
					}
					for _, count := range groupCounts {
						if count != 2 {
							t.Fatal("packing split an indivisible group")
						}
					}
				}
				if len(seen) != 16 {
					t.Fatal("packing omitted questions")
				}
				if bound == "request" {
					p.config.MaxInputTokens = 1
				} else {
					p.config.MaxQuestionInputTokens = 1
				}
				_, err = p.pack(t.Context(), groups, nil)
				if !errors.Is(err, modelprovider.ErrDecisionInputBudgetExceeded) {
					t.Fatalf("single group over %s limit must return an input-budget error: %v", bound, err)
				}
				var measured *modelprovider.DecisionInputBudgetError
				if !errors.As(err, &measured) || measured.Limit != 1 || measured.Observed <= measured.Limit {
					t.Fatalf("single group over %s limit must retain the measured token counts: %v", bound, err)
				}
			})
		}
	}
}

func TestPackingFourHundredGroupsMatchesVendorWireAndTokenCounts(t *testing.T) {
	for _, vendor := range []string{"openai", "typesafe", "gemini"} {
		for _, encoding := range []string{"o200k_base", "cl100k_base", "p50k_base", "p50k_edit", "r50k_base"} {
			t.Run(vendor+"/"+encoding, func(t *testing.T) {
				var logs bytes.Buffer
				p := fixtureProvider(t, vendor, "http://fixture.invalid", &logs)
				p.tokenizer = encoding
				var err error
				p.counter, err = modelprovider.NewTokenCounter(encoding)
				if err != nil {
					t.Fatal(err)
				}
				p.config.MaxInputTokens, p.config.MaxQuestionInputTokens = 250000, 250000
				groups := make([]modelprovider.DecisionGroup, 400)
				for i := range groups {
					groups[i] = modelprovider.DecisionGroup{ID: fmt.Sprintf("group_%03d", i), Input: map[string]string{"text": "Unicode 日本語, quotes \" and <data>"}, Questions: []modelprovider.DecisionQuestion{{Name: fmt.Sprintf("question_%03d", i), Type: modelprovider.DecisionPredicate, Instructions: "Evaluate exact evidence."}}}
				}
				batches, err := p.pack(t.Context(), groups, nil)
				if err != nil || len(batches) != 1 {
					t.Fatalf("packing: batches=%d err=%v", len(batches), err)
				}
				want, _, err := encodeRequest(vendor, p.config.Model, groups)
				if err != nil || !bytes.Equal(want, batches[0].body) {
					t.Fatalf("prepared wire differs from the vendor encoder: %v", err)
				}
				count, err := modelprovider.CountTokens(string(want), encoding)
				if err != nil || count != batches[0].tokens {
					t.Fatalf("serialized token count: got=%d want=%d err=%v", batches[0].tokens, count, err)
				}
				for _, single := range singleQuestionBodies(t, vendor, want) {
					count, err := modelprovider.CountTokens(string(single), encoding)
					if err != nil || count > p.config.MaxQuestionInputTokens {
						t.Fatalf("single-question token count: %d, %v", count, err)
					}
				}
			})
		}
	}
}

func TestPackingFourHundredGroupsPreencodesOnceAcrossBatches(t *testing.T) {
	for _, vendor := range []string{"openai", "typesafe", "gemini"} {
		t.Run(vendor, func(t *testing.T) {
			var logs bytes.Buffer
			var encodings atomic.Int32
			p := fixtureProvider(t, vendor, "http://fixture.invalid", &logs)
			groups := make([]modelprovider.DecisionGroup, 400)
			for i := range groups {
				groups[i] = modelprovider.DecisionGroup{ID: fmt.Sprintf("group_%03d", i), Input: countedPackingInput{calls: &encodings}, Questions: []modelprovider.DecisionQuestion{{Name: fmt.Sprintf("question_%03d", i), Type: modelprovider.DecisionPredicate, Instructions: "Is the evidence relevant?"}}}
			}
			wire, _, err := encodeRequest(vendor, p.config.Model, groups[:25])
			if err != nil {
				t.Fatal(err)
			}
			limit, err := modelprovider.CountTokens(string(wire), p.tokenizer)
			if err != nil {
				t.Fatal(err)
			}
			p.config.MaxInputTokens, p.config.MaxQuestionInputTokens = limit, limit
			encodings.Store(0)
			batches, err := p.pack(t.Context(), groups, nil)
			if err != nil || len(batches) < 2 || encodings.Load() != 400 {
				t.Fatalf("packing groups: batches=%d encodings=%d err=%v", len(batches), encodings.Load(), err)
			}
			seen := map[string]bool{}
			for _, packed := range batches {
				count, err := modelprovider.CountTokens(string(packed.body), p.tokenizer)
				if err != nil || count != packed.tokens || count > limit {
					t.Fatalf("invalid batch size: count=%d err=%v", count, err)
				}
				for _, question := range packed.questions {
					if seen[question.Name] {
						t.Fatalf("duplicate question %s", question.Name)
					}
					seen[question.Name] = true
				}
			}
			if len(seen) != 400 {
				t.Fatalf("packed %d questions", len(seen))
			}
		})
	}
}

func TestTypeSafePackingPreservesChoiceNamedQuestions(t *testing.T) {
	var logs bytes.Buffer
	p := fixtureProvider(t, "typesafe", "http://fixture.invalid", &logs)
	groups := []modelprovider.DecisionGroup{{ID: "group", Input: "evidence", Questions: []modelprovider.DecisionQuestion{{Name: "choice", Type: modelprovider.DecisionChoice, Instructions: "Choose one.", Choices: []modelprovider.DecisionOption{{Value: "a", Description: "First"}, {Value: "questions", Description: "Second"}}}}}}
	batches, err := p.pack(t.Context(), groups, nil)
	if err != nil || len(batches) != 1 {
		t.Fatalf("packing: %v", err)
	}
	want, _, err := encodeRequest("typesafe", p.config.Model, groups)
	if err != nil || !bytes.Equal(want, batches[0].body) {
		t.Fatalf("choice value corrupted TypeSafe wire encoding: %v", err)
	}
}

func separateDecisionGroups(t *testing.T, p *Provider, count int) []modelprovider.DecisionGroup {
	t.Helper()
	groups := make([]modelprovider.DecisionGroup, count)
	limit := 0
	for i := range groups {
		groups[i] = modelprovider.DecisionGroup{ID: fmt.Sprintf("group_%d", i), Input: strings.Repeat("evidence context ", 300), Questions: []modelprovider.DecisionQuestion{{Name: fmt.Sprintf("question_%d", i), Type: modelprovider.DecisionPredicate, Instructions: "Is the evidence relevant?"}}}
		body, _, err := encodeRequest("openai", p.config.Model, groups[i:i+1])
		if err != nil {
			t.Fatal(err)
		}
		tokens, err := modelprovider.CountTokens(string(body), p.tokenizer)
		if err != nil {
			t.Fatal(err)
		}
		limit = max(limit, tokens)
	}
	p.config.MaxInputTokens, p.config.MaxQuestionInputTokens = limit, limit
	return groups
}

func TestConcurrentDecisionFailuresPreserveRateLimit(t *testing.T) {
	var calls atomic.Int32
	ready := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Questions []struct {
				Name string `json:"name"`
			} `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		if calls.Add(1) == 2 {
			close(ready)
		}
		select {
		case <-ready:
		case <-r.Context().Done():
			return
		}
		if request.Questions[0].Name == "question_1" {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, `{"model":"fixture","answers":[]}`)
	}))
	defer server.Close()
	var logs bytes.Buffer
	p := fixtureProvider(t, "openai", server.URL, &logs)
	p.config.MaxConcurrency = 2
	p.gate = modelprovider.NewConcurrencyGate(2)
	groups := separateDecisionGroups(t, p, 2)
	var stages []string
	ctx := requestctx.WithProgressObserver(t.Context(), func(_ context.Context, update requestctx.ProgressUpdate) { stages = append(stages, update.Stage) })
	result, err := p.Decide(ctx, modelprovider.DecisionRequest{Workload: "fixture", OperationID: "mixed-batches", Groups: groups})
	if !errors.Is(err, modelprovider.ErrVerifierRateLimit) || calls.Load() != 2 || len(result.Answers) != 0 || len(result.Receipts) != 2 {
		t.Fatalf("mixed failures: calls=%d receipts=%d err=%v", calls.Load(), len(result.Receipts), err)
	}
	if strings.Contains(logs.String(), "decision.validation.regenerate") || !strings.Contains(logs.String(), `"reason_code":"rate_limited"`) {
		t.Fatal("mixed failure did not preserve the rate-limit outcome in logs")
	}
	if len(stages) < 2 {
		t.Fatalf("missing provider progress: %v", stages)
	}
}

func TestDecisionStopsQueuedBatchesAfterTerminalFailure(t *testing.T) {
	for _, tc := range []struct {
		name        string
		concurrency int
		groups      int
		reserveGate bool
	}{
		{name: "serial scheduler", concurrency: 1, groups: 3},
		{name: "shared gate", concurrency: 2, groups: 2, reserveGate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			waiting := make(chan struct{})
			var signaled atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tc.reserveGate {
					select {
					case <-waiting:
					case <-r.Context().Done():
						return
					}
				}
				w.WriteHeader(http.StatusTooManyRequests)
			}))
			defer server.Close()
			var logs bytes.Buffer
			p := fixtureProvider(t, "openai", server.URL, &logs)
			p.config.MaxConcurrency = tc.concurrency
			p.gate = modelprovider.NewConcurrencyGate(tc.concurrency)
			if tc.reserveGate {
				p.gate <- struct{}{}
				defer modelprovider.ReleaseConcurrency(p.gate)
			}
			groups := separateDecisionGroups(t, p, tc.groups)
			ctx := requestctx.WithProgressObserver(t.Context(), func(_ context.Context, update requestctx.ProgressUpdate) {
				if tc.reserveGate && update.Stage == "provider_wait" && signaled.CompareAndSwap(false, true) {
					close(waiting)
				}
			})
			result, err := p.Decide(ctx, modelprovider.DecisionRequest{Workload: "fixture", OperationID: "stop-queued", Groups: groups})
			if !errors.Is(err, modelprovider.ErrVerifierRateLimit) || calls.Load() != 1 || len(result.Receipts) != 1 {
				t.Fatalf("queued batches dispatched after failure: calls=%d receipts=%d err=%v", calls.Load(), len(result.Receipts), err)
			}
		})
	}
}

type decisionExchangeSignal struct {
	failed    chan struct{}
	closed    atomic.Bool
	succeeded atomic.Int32
}

func (s *decisionExchangeSignal) BeforeDecisionExchange(ctx context.Context, _ modelprovider.DecisionReceipt) (context.Context, error) {
	return ctx, nil
}

func (s *decisionExchangeSignal) AfterDecisionExchange(_ context.Context, _ modelprovider.DecisionReceipt, success bool) error {
	if success {
		s.succeeded.Add(1)
	} else if s.closed.CompareAndSwap(false, true) {
		close(s.failed)
	}
	return nil
}

func TestDecisionReconcilesStartedBatchAfterSiblingFailure(t *testing.T) {
	started := make(chan struct{})
	accounting := &decisionExchangeSignal{failed: make(chan struct{})}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Questions []struct {
				Name string `json:"name"`
			} `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		if request.Questions[0].Name == "question_0" {
			close(started)
			select {
			case <-accounting.failed:
				_, _ = io.WriteString(w, `{"model":"fixture","answers":[{"name":"question_0","type":"predicate","probability":0.1}]}`)
			case <-r.Context().Done():
			}
			return
		}
		<-started
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	var logs bytes.Buffer
	p := fixtureProvider(t, "openai", server.URL, &logs)
	p.config.MaxConcurrency = 2
	p.gate = modelprovider.NewConcurrencyGate(2)
	groups := separateDecisionGroups(t, p, 2)
	ctx := modelprovider.WithDecisionExchangeAccounting(t.Context(), accounting)
	result, err := p.Decide(ctx, modelprovider.DecisionRequest{Workload: "fixture", OperationID: "in-flight", Groups: groups})
	if !errors.Is(err, modelprovider.ErrVerifierRateLimit) || len(result.Receipts) != 2 || accounting.succeeded.Load() != 1 {
		t.Fatalf("started batch did not finish and reconcile: receipts=%d successful_reconciliations=%d err=%v", len(result.Receipts), accounting.succeeded.Load(), err)
	}
}

type cancelOnFailedDecision struct{ cancel context.CancelFunc }

func (c cancelOnFailedDecision) BeforeDecisionExchange(ctx context.Context, _ modelprovider.DecisionReceipt) (context.Context, error) {
	return ctx, nil
}

func (c cancelOnFailedDecision) AfterDecisionExchange(_ context.Context, _ modelprovider.DecisionReceipt, success bool) error {
	if !success {
		c.cancel()
	}
	return nil
}

func TestDecisionFailureAndCancellationPrecedence(t *testing.T) {
	for _, cancelCaller := range []bool{false, true} {
		name := "provider deadline preserves rate limit"
		if cancelCaller {
			name = "caller cancellation takes precedence"
		}
		t.Run(name, func(t *testing.T) {
			started := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Questions []struct {
						Name string `json:"name"`
					} `json:"questions"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				if request.Questions[0].Name == "question_0" {
					close(started)
					<-r.Context().Done()
					return
				}
				<-started
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(http.StatusTooManyRequests)
			}))
			defer server.Close()
			var logs bytes.Buffer
			p := fixtureProvider(t, "openai", server.URL, &logs)
			p.config.MaxConcurrency, p.config.TimeoutSeconds = 2, 1
			p.gate = modelprovider.NewConcurrencyGate(2)
			groups := separateDecisionGroups(t, p, 2)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if cancelCaller {
				ctx = modelprovider.WithDecisionExchangeAccounting(ctx, cancelOnFailedDecision{cancel: cancel})
			}
			result, err := p.Decide(ctx, modelprovider.DecisionRequest{Workload: "fixture", OperationID: "failure-precedence", Groups: groups})
			if len(result.Receipts) != 2 {
				t.Fatalf("started exchanges lost receipts: %d", len(result.Receipts))
			}
			if cancelCaller {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("caller cancellation lost: %v", err)
				}
				return
			}
			var rateLimit *modelprovider.RateLimitError
			if !errors.As(err, &rateLimit) || rateLimit.RetryAfter != 7 {
				t.Fatalf("rate limit lost after provider deadline: %v", err)
			}
		})
	}
}

func TestDecisionRuntimeBudgetAppliesToReportedUsage(t *testing.T) {
	t.Run("redacted transport retains typed transient class", func(t *testing.T) {
		var logs bytes.Buffer
		p := fixtureProvider(t, "openai", "https://fixture.invalid", &logs)
		p.client.Transport = decisionRoundTripper(func(*http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("%s: %w", p.config.APIKey, syscall.ECONNRESET)
		})
		_, err := p.Decide(t.Context(), fixtureRequest())
		var provider *modelprovider.ProviderError
		require.ErrorAs(t, err, &provider)
		require.Nil(t, provider.Cause)
		require.Equal(t, modelprovider.NetworkConnectionReset, modelprovider.TransientNetworkFailure(err))
		require.NotContains(t, err.Error(), p.config.APIKey)
		require.NotContains(t, logs.String(), p.config.APIKey)
	})

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		response := strings.Replace(openAIAnswers, `"input_tokens":100`, `"input_tokens":50000`, 1)
		response = strings.Replace(response, `"total_tokens":100`, `"total_tokens":50000`, 1)
		_, _ = io.WriteString(w, response)
	}))
	defer server.Close()
	var logs bytes.Buffer
	p := fixtureProvider(t, "openai", server.URL, &logs)
	request := fixtureRequest()
	request.MaxInputTokens, request.MaxQuestionInputTokens = 922000, 922000
	if _, err := p.Decide(t.Context(), request); err != nil || calls.Load() != 1 {
		t.Fatalf("runtime budget above startup limit failed: calls=%d err=%v", calls.Load(), err)
	}
	request.MaxQuestionInputTokens = 922001
	if _, err := p.Decide(t.Context(), request); err == nil || calls.Load() != 1 {
		t.Fatalf("invalid runtime budget dispatched: calls=%d err=%v", calls.Load(), err)
	}
	if !strings.Contains(logs.String(), "decision.configuration.invalid") || !strings.Contains(logs.String(), "question_exceeds_request") {
		t.Fatal("invalid effective limits missing from logs")
	}
	request.MaxQuestionInputTokens, request.MaxInputTokens = 49999, 49999
	_, err := p.Decide(t.Context(), request)
	var limit *modelprovider.DecisionInputLimit
	require.ErrorAs(t, err, &limit)
	require.Equal(t, 50000, limit.Reported)
	require.Equal(t, 49999, limit.Limit)
	require.Positive(t, limit.Estimated)
	require.Equal(t, "request_invalid", modelprovider.ProviderFailureDetails(err).Class)
	request.MaxInputTokens = 50000
	_, err = p.Decide(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, int32(3), calls.Load())
}

func TestLargeDecisionExchangeReportsCaptureOmission(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var wire struct {
			Input     string                           `json:"input"`
			Questions []modelprovider.DecisionQuestion `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
			t.Error(err)
			return
		}
		if len(wire.Input) <= modelprovider.MaxProviderDiagnosticBodyBytes || len(wire.Questions) != 3 {
			t.Error("large Decision wire request is incomplete")
			return
		}
		_, _ = io.WriteString(w, openAIAnswers)
	}))
	defer server.Close()
	var logs bytes.Buffer
	p := fixtureProvider(t, "openai", server.URL, &logs)
	p.config.TimeoutSeconds = 120
	request := fixtureRequest()
	request.MaxInputTokens, request.MaxQuestionInputTokens = 922000, 922000
	request.Groups[0].Input = strings.Repeat(strings.Repeat(" ", 128)+"a", 132000)
	_, err := p.Decide(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), `"capture_state":"unavailable"`) || !strings.Contains(logs.String(), `"capture_reason":"body_budget_exceeded"`) || strings.Contains(logs.String(), p.config.APIKey) {
		t.Fatal("large exchange capture state or credential protection was lost")
	}
}

func singleQuestionBodies(t *testing.T, vendor string, body []byte) [][]byte {
	t.Helper()
	var wire struct {
		Model     json.RawMessage `json:"model"`
		Input     json.RawMessage `json:"input,omitempty"`
		State     json.RawMessage `json:"state,omitempty"`
		Questions json.RawMessage `json:"questions"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatal(err)
	}
	var selected []any
	if vendor == "openai" {
		var questions []json.RawMessage
		if err := json.Unmarshal(wire.Questions, &questions); err != nil {
			t.Fatal(err)
		}
		for _, question := range questions {
			selected = append(selected, []json.RawMessage{question})
		}
	} else {
		var questions map[string]json.RawMessage
		if err := json.Unmarshal(wire.Questions, &questions); err != nil {
			t.Fatal(err)
		}
		for name, question := range questions {
			selected = append(selected, map[string]json.RawMessage{name: question})
		}
	}
	bodies := make([][]byte, 0, len(selected))
	for _, question := range selected {
		encoded, err := json.Marshal(question)
		if err != nil {
			t.Fatal(err)
		}
		wire.Questions = encoded
		encoded, err = json.Marshal(wire)
		if err != nil {
			t.Fatal(err)
		}
		bodies = append(bodies, encoded)
	}
	return bodies
}

func fixtureProvider(t *testing.T, vendor, endpoint string, logs *bytes.Buffer) *Provider {
	t.Helper()
	cfg := config.DecisionProviderConfig{Provider: vendor, APIURL: endpoint + "/v1", APIKey: "private-decision-fixture-key", Model: "configured-model", MaxInputTokens: 32000, MaxQuestionInputTokens: 32000, TimeoutSeconds: 10, MaxConcurrency: 1}
	if vendor == "gemini" {
		cfg.Model = "gemini-decision-2"
		cfg.APIURL = endpoint + "/v1beta"
	}
	logger := observability.NewWithHandler(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	provider, err := New(cfg, "cl100k_base", nil, logger, observability.NewCredentialProtector(cfg.APIKey), nil)
	if err != nil {
		t.Fatal(err)
	}
	return provider
}

func TestVendorHTTPProtocols(t *testing.T) {
	for _, vendor := range []string{"openai", "typesafe"} {
		t.Run(vendor, func(t *testing.T) {
			var logs bytes.Buffer
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				wantPath := "/v1/decisions"
				response := openAIAnswers
				if vendor == "typesafe" {
					wantPath = "/v1/systemone"
					response = typeSafeAnswers
				}
				if r.Method != http.MethodPost || r.URL.Path != wantPath || r.Header.Get("Authorization") != "Bearer private-decision-fixture-key" {
					t.Errorf("unexpected request method/path/auth")
				}
				var body map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if vendor == "openai" {
					var questions []modelprovider.DecisionQuestion
					if err := json.Unmarshal(body["questions"], &questions); err != nil || len(questions) != 3 || questions[2].Levels[1].Label != "direct" {
						t.Errorf("unexpected OpenAI questions: %s", body["questions"])
					}
					if len(body["input"]) == 0 || len(body["state"]) != 0 {
						t.Error("wrong OpenAI input shape")
					}
				} else {
					var questions map[string]struct {
						Type     string          `json:"type"`
						Criteria json.RawMessage `json:"criteria"`
					}
					if err := json.Unmarshal(body["questions"], &questions); err != nil || questions["safe"].Type != "noul" || !strings.Contains(string(questions["position"].Criteria), `"a":"Position A"`) {
						t.Errorf("unexpected TypeSafe questions: %s", body["questions"])
					}
					if r.Header.Get("TypeSafe-Danger-Zone-Long-Context") != "true" {
						t.Error("missing explicit long context header")
					}
				}
				w.Header().Set("x-request-id", "provider-request-1")
				_, _ = io.WriteString(w, response)
			}))
			defer server.Close()
			p := fixtureProvider(t, vendor, server.URL, &logs)
			if vendor == "typesafe" {
				p.config.LongContextEnabled = true
			}
			request := fixtureRequest()
			request.Groups[0].Input = map[string]string{"text": "private-decision-fixture-key"}
			result, err := p.Decide(context.Background(), request)
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Answers) != 3 || *result.Answers["safe"].Probability != 0.001 || result.Answers["position"].Probabilities["a"] != 0.999 || *result.Answers["position"].Confidence != 0.97 || *result.Answers["relevance"].Score != 0.9 {
				t.Fatalf("wrong typed result: %+v", result)
			}
			if len(result.Receipts) != 1 || result.Receipts[0].Usage == nil || result.Receipts[0].Usage.OutputTokens != 0 || result.Receipts[0].ProviderRequestID != "provider-request-1" {
				t.Fatalf("missing receipt: %+v", result.Receipts)
			}
			for _, field := range []string{"decision.task.started", "decision.exchange.payload", "decision.exchange.completed", "revision-1", "operation-1", "queue_ms", "http_ms", "resolved_model"} {
				if !strings.Contains(logs.String(), field) {
					t.Errorf("logs lack %s", field)
				}
			}
			if strings.Contains(logs.String(), "private-decision-fixture-key") {
				t.Error("credential leaked into diagnostic logs")
			}
		})
	}
}

func TestMalformedTaskRegeneratesCompletely(t *testing.T) {
	for name, invalid := range map[string]string{
		"missing":         strings.Replace(openAIAnswers, `"name":"safe"`, `"name":"absent"`, 1),
		"duplicate":       strings.Replace(openAIAnswers, `"name":"position"`, `"name":"safe"`, 1),
		"duplicate_field": strings.Replace(openAIAnswers, `"probability":0.001`, `"probability":0.001,"probability":0.1`, 1),
		"unknown_field":   strings.Replace(openAIAnswers, `"probability":0.001`, `"probability":0.001,"unexpected":true`, 1),
		"negative":        strings.Replace(openAIAnswers, `"probability":0.001`, `"probability":-0.1`, 1),
		"extraneous_null": strings.Replace(openAIAnswers, `"probability":0.001`, `"probability":0.001,"choice":null`, 1),
		"null":            strings.Replace(openAIAnswers, `"probability":0.001`, `"probability":null`, 1),
		"wrong_score":     strings.Replace(openAIAnswers, `"score":0.9`, `"score":0.8`, 1),
		"missing_answers": `{"model":"resolved-model","answers":[],"usage":null}`,
		"invalid_usage":   strings.Replace(openAIAnswers, `"input_tokens":100`, `"input_tokens":-1`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			var logs bytes.Buffer
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); _, _ = io.WriteString(w, invalid) }))
			defer server.Close()
			var stages []string
			ctx := requestctx.WithProgressObserver(t.Context(), func(_ context.Context, update requestctx.ProgressUpdate) { stages = append(stages, update.Stage) })
			result, err := fixtureProvider(t, "openai", server.URL, &logs).Decide(ctx, fixtureRequest())
			if strings.Join(stages, ",") != "provider_request,provider_regeneration,provider_request" {
				t.Fatalf("provider progress = %v", stages)
			}
			if !errors.Is(err, modelprovider.ErrVerifierMalformedResponse) || calls.Load() != 2 || len(result.Answers) != 0 {
				t.Fatalf("partial task or wrong regeneration: calls=%d result=%+v err=%v", calls.Load(), result, err)
			}
			if !strings.Contains(logs.String(), "regenerate_complete_task") || !strings.Contains(logs.String(), "malformed_response") {
				t.Fatal("logs do not identify exhaustion and regeneration")
			}
		})
	}
}

func TestProviderFailuresNeverBecomeSuccessfulAnswers(t *testing.T) {
	for _, status := range []int{401, 403, 429, 529, 413, 422, 500, 302} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var calls atomic.Int32
			var logs bytes.Buffer
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Retry-After", "3")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":"private-decision-fixture-key"}`)
			}))
			defer server.Close()
			result, err := fixtureProvider(t, "openai", server.URL, &logs).Decide(context.Background(), fixtureRequest())
			if err == nil || calls.Load() != 1 || len(result.Answers) != 0 {
				t.Fatalf("failure hidden: %+v %v", result, err)
			}
			if modelprovider.ProviderFailureDetails(err).StatusCode != status {
				t.Errorf("status lost: %v", err)
			}
			if strings.Contains(logs.String(), "private-decision-fixture-key") || !strings.Contains(logs.String(), `"status":`+fmt.Sprint(status)) {
				t.Fatal("unsafe or insufficient failure logs")
			}
		})
	}
}

func TestRefusalAndMissingUsage(t *testing.T) {
	for _, refusal := range []bool{true, false} {
		t.Run(fmt.Sprint(refusal), func(t *testing.T) {
			var calls atomic.Int32
			var logs bytes.Buffer
			body := `{"model":"resolved-model","answers":[{"name":"safe","type":"predicate","probability":0.001}]}`
			if refusal {
				body = `{"model":"resolved-model","answers":[{"name":"safe","type":"refusal"}]}`
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); _, _ = io.WriteString(w, body) }))
			defer server.Close()
			request := fixtureRequest()
			request.Groups[0].Questions = request.Groups[0].Questions[:1]
			result, err := fixtureProvider(t, "openai", server.URL, &logs).Decide(context.Background(), request)
			if calls.Load() != 1 || (err != nil) != refusal {
				t.Fatalf("wrong refusal/usage behavior: %+v %v", result, err)
			}
			marker := "decision.usage.unavailable"
			if refusal {
				marker = "decision.refused"
				if len(result.Answers) != 0 {
					t.Fatal("refusal salvaged")
				}
			}
			if !strings.Contains(logs.String(), marker) {
				t.Fatal("missing diagnostic", marker)
			}
		})
	}
}

func TestCancellationDeadlineAndLocalLimits(t *testing.T) {
	var calls atomic.Int32
	var logs bytes.Buffer
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)
	p := fixtureProvider(t, "openai", server.URL, &logs)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Decide(ctx, fixtureRequest()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation lost: %v", err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := p.Decide(ctx, fixtureRequest()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline lost: %v", err)
	}
	before := calls.Load()
	p.config.MaxInputTokens = 1
	p.config.MaxQuestionInputTokens = 1
	if _, err := p.Decide(context.Background(), fixtureRequest()); err == nil || calls.Load() != before {
		t.Fatal("oversized request dispatched")
	}
	for _, code := range []string{"canceled", "deadline", "configured_context_limit"} {
		if !strings.Contains(logs.String(), code) {
			t.Error("missing diagnostic", code)
		}
	}
}

func TestRegenerationDiscardsEarlierBatches(t *testing.T) {
	var calls atomic.Int32
	var logs bytes.Buffer
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		var wire struct {
			Input     string
			Questions []modelprovider.DecisionQuestion `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&wire)
		var state map[string]json.RawMessage
		if json.Unmarshal([]byte(wire.Input), &state) != nil || len(state) != 2 || string(state["shared"]) != `{"query":"lookup"}` {
			t.Error("split or regenerated batch lost shared lookup")
		}
		answers := make([]map[string]any, 0, len(wire.Questions))
		for _, q := range wire.Questions {
			probability := 0.1
			if call > 2 {
				probability = 0.9
			}
			answers = append(answers, map[string]any{"name": q.Name, "type": "predicate", "probability": probability})
		}
		if call == 2 {
			answers = nil
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": "resolved-model", "answers": answers})
	}))
	defer server.Close()
	p := fixtureProvider(t, "openai", server.URL, &logs)
	request := modelprovider.DecisionRequest{Workload: "fixture", Shared: map[string]string{"query": "lookup"}}
	for i := 0; i < 2; i++ {
		group := modelprovider.DecisionGroup{ID: fmt.Sprint(i), Input: "state"}
		for j := 0; j < 201; j++ {
			group.Questions = append(group.Questions, modelprovider.DecisionQuestion{Name: fmt.Sprintf("q_%d_%d", i, j), Type: modelprovider.DecisionPredicate, Instructions: "Is this supported?"})
		}
		request.Groups = append(request.Groups, group)
	}
	result, err := p.Decide(context.Background(), request)
	if err != nil || calls.Load() != 4 || len(result.Answers) != 402 {
		t.Fatalf("complete regeneration failed: calls=%d answers=%d err=%v", calls.Load(), len(result.Answers), err)
	}
	for name, answer := range result.Answers {
		if *answer.Probability != 0.9 {
			t.Fatal("salvaged prior-attempt answer", name)
		}
	}
}

func TestInvalidDecisionQuestionsDoNotDispatch(t *testing.T) {
	for name, edit := range map[string]func(*modelprovider.DecisionRequest){
		"missing workload":          func(r *modelprovider.DecisionRequest) { r.Workload = "" },
		"missing groups":            func(r *modelprovider.DecisionRequest) { r.Groups = nil },
		"duplicate group":           func(r *modelprovider.DecisionRequest) { r.Groups = append(r.Groups, r.Groups[0]) },
		"missing questions":         func(r *modelprovider.DecisionRequest) { r.Groups[0].Questions = nil },
		"missing question identity": func(r *modelprovider.DecisionRequest) { r.Groups[0].Questions[0].Name = "" },
		"duplicate question":        func(r *modelprovider.DecisionRequest) { r.Groups[0].Questions[1].Name = "safe" },
		"predicate with choices": func(r *modelprovider.DecisionRequest) {
			r.Groups[0].Questions[0].Choices = r.Groups[0].Questions[1].Choices
		},
		"single choice": func(r *modelprovider.DecisionRequest) {
			r.Groups[0].Questions[1].Choices = r.Groups[0].Questions[1].Choices[:1]
		},
		"duplicate choices":    func(r *modelprovider.DecisionRequest) { r.Groups[0].Questions[1].Choices[1].Value = "a" },
		"missing score levels": func(r *modelprovider.DecisionRequest) { r.Groups[0].Questions[2].Levels = nil },
		"unnamed score level":  func(r *modelprovider.DecisionRequest) { r.Groups[0].Questions[2].Levels[0].Label = "" },
		"free text question":   func(r *modelprovider.DecisionRequest) { r.Groups[0].Questions[0].Type = "text" },
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			var logs bytes.Buffer
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); _, _ = io.WriteString(w, openAIAnswers) }))
			defer server.Close()
			request := fixtureRequest()
			edit(&request)
			result, err := fixtureProvider(t, "openai", server.URL, &logs).Decide(context.Background(), request)
			if err == nil || len(result.Answers) != 0 || calls.Load() != 0 {
				t.Fatalf("invalid typed request was dispatched or accepted: calls=%d answers=%d err=%v", calls.Load(), len(result.Answers), err)
			}
		})
	}
}

func TestTypeSafeMalformedResponsesRegenerateWithoutPartialAnswers(t *testing.T) {
	for name, invalid := range map[string]string{
		"predicate confidence": strings.Replace(typeSafeAnswers, `"noul":0.001`, `"noul":0.001,"confidence":0.999`, 1),
		"unknown answer":       strings.Replace(typeSafeAnswers, `"safe":`, `"foreign":`, 1),
		"invalid answer shape": strings.Replace(typeSafeAnswers, `"type":"noul","noul":0.001`, `"type":"noul","noul":0.001,"choice":null`, 1),
		"duplicate answer":     strings.Replace(typeSafeAnswers, `"safe":`, `"safe":{},"safe":`, 1),
		"null probability":     strings.Replace(typeSafeAnswers, `"a":0.999`, `"a":null`, 1),
		"missing legend":       strings.Replace(typeSafeAnswers, `"legend":{"0":"unrelated: No bearing on the query.","1":"direct: Directly answers the query."}`, `"legend":{}`, 1),
		"foreign legend":       strings.Replace(typeSafeAnswers, `unrelated: No bearing on the query.`, `different scale`, 1),
		"non-score legend":     strings.Replace(typeSafeAnswers, `"type":"noul","noul":0.001`, `"type":"noul","noul":0.001,"legend":{}`, 1),
		"invalid distribution": strings.Replace(typeSafeAnswers, `"0":0.1,"1":0.9`, `"0":0.1,"1":1.1`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			var logs bytes.Buffer
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); _, _ = io.WriteString(w, invalid) }))
			defer server.Close()
			result, err := fixtureProvider(t, "typesafe", server.URL, &logs).Decide(context.Background(), fixtureRequest())
			if !errors.Is(err, modelprovider.ErrVerifierMalformedResponse) || calls.Load() != 2 || len(result.Answers) != 0 || len(result.Receipts) != 2 {
				t.Fatalf("invalid Jev task was salvaged or not completely regenerated: calls=%d answers=%d receipts=%d err=%v", calls.Load(), len(result.Answers), len(result.Receipts), err)
			}
			if result.Receipts[0].RequestHash != result.Receipts[1].RequestHash {
				t.Fatal("complete regeneration changed the authorized request snapshot")
			}
		})
	}
}

func TestMCPStageTimingDecisionRegeneration(t *testing.T) {
	var n atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			_, _ = io.WriteString(w, "{}")
			return
		}
		_, _ = io.WriteString(w, openAIAnswers)
	}))
	defer server.Close()
	metrics := observability.NewPrometheusMetrics()
	ctx, call := observability.NewMCPObserver([]string{"recall_memory"}, metrics, nil).Start(t.Context(), "recall_memory", time.Now(), nil)
	result, err := fixtureProvider(t, "openai", server.URL, new(bytes.Buffer)).Decide(ctx, fixtureRequest())
	require.NoError(t, err)
	require.Len(t, result.Answers, 3)
	call.Finish(ctx, time.Now(), "success")
	w := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, sample := range []struct {
		stage, outcome string
		n              int
	}{{"provider_wait", "success", 2}, {"provider_attempt", "error", 1}, {"provider_attempt", "success", 1}} {
		require.Contains(t, w.Body.String(), fmt.Sprintf("densemem_mcp_stage_duration_seconds_count{outcome=%q,stage=%q,tool=%q} %d\n", sample.outcome, sample.stage, "recall_memory", sample.n))
	}
}

func TestDecisionJevPinnedProtocols(t *testing.T) {
	for _, model := range []string{"jev-1.14.0", "jev-1.16.0"} {
		t.Run(model, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/systemone" || r.Header.Get("Authorization") != "Bearer private-decision-fixture-key" || r.Header.Get("TypeSafe-Danger-Zone-Long-Context") != "" {
					t.Error("incorrect System One endpoint, credentials or long-context opt-in")
				}
				var body struct {
					Model     string                       `json:"model"`
					State     map[string]map[string]string `json:"state"`
					Questions map[string]struct {
						Type     string          `json:"type"`
						Criteria json.RawMessage `json:"criteria"`
					} `json:"questions"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != model || body.State["evidence-1"]["text"] != "Admitted exact evidence" ||
					body.Questions["safe"].Type != "noul" || body.Questions["position"].Type != "choice" ||
					string(body.Questions["relevance"].Criteria) != `["unrelated: No bearing on the query.","direct: Directly answers the query."]` {
					t.Error("incorrect Jev request contract")
				}
				_, _ = io.WriteString(w, strings.Replace(typeSafeAnswers, "jev-1.14.0", model, 1))
			}))
			defer server.Close()
			p := fixtureProvider(t, "typesafe", server.URL, new(bytes.Buffer))
			p.config.Model = model
			result, err := p.Decide(t.Context(), fixtureRequest())
			require.NoError(t, err)
			require.Len(t, result.Answers, 3)
			require.Len(t, result.Receipts, 1)
			require.Equal(t, model, result.Receipts[0].Model)
			require.Equal(t, 100, result.Receipts[0].Usage.InputTokens)
		})
	}
}

func TestDecisionJevWireLimit(t *testing.T) {
	p := fixtureProvider(t, "typesafe", "http://fixture.invalid", new(bytes.Buffer))
	p.config.Model = "jev-1.16.0"
	p.config.LongContextEnabled = true
	p.config.MaxInputTokens, p.config.MaxQuestionInputTokens = 262000, 262000
	require.NoError(t, p.config.Validate())
	group := fixtureRequest().Groups[0]
	question, err := (codec{}).encodePreparedQuestion(group.ID, group.Questions[0], false)
	require.NoError(t, err)
	// Test the byte gate before token counting, since a 128-byte token cannot fit 32 MiB into 262,000 tokens.
	wire := bytes.Repeat([]byte(strings.Repeat(" ", 128)+"a"), (32<<20)/129+1)
	copy(wire, `"evidence-1":"`)
	wire[len(wire)-1] = '"'
	prepared := preparedDecisionGroup{id: group.ID, wire: wire, questions: []preparedDecisionQuestion{question}}
	result, err := p.encodePreparedBatch(t.Context(), []preparedDecisionGroup{prepared})
	require.ErrorContains(t, err, "decision batch exceeds body or question limit")
	require.Empty(t, result.body)
	require.NotErrorIs(t, err, modelprovider.ErrDecisionInputBudgetExceeded)
}

func encodeRequest(provider, model string, groups []modelprovider.DecisionGroup) ([]byte, []modelprovider.DecisionQuestion, error) {
	state := make(map[string]any, len(groups))
	questions := make([]modelprovider.DecisionQuestion, 0)
	for _, group := range groups {
		state[group.ID] = group.Input
		for _, question := range group.Questions {
			questions = append(questions, normalizeDecisionQuestion(group.ID, question))
		}
	}
	var body any
	if provider == "openai" {
		input, err := json.Marshal(state)
		if err != nil {
			return nil, nil, err
		}
		body = struct {
			Model     string                           `json:"model"`
			Input     string                           `json:"input"`
			Questions []modelprovider.DecisionQuestion `json:"questions"`
		}{model, string(input), questions}
	} else {
		mapped := make(map[string]any, len(questions))
		for _, question := range questions {
			mapped[question.Name] = keyedQuestion(question)
		}
		switch provider {
		case "typesafe", "microsoft":
			body = struct {
				Model     string         `json:"model"`
				State     map[string]any `json:"state"`
				Questions map[string]any `json:"questions"`
			}{model, state, mapped}
		case "gemini":
			input, err := json.Marshal(state)
			if err != nil {
				return nil, nil, err
			}
			body = struct {
				Model     string         `json:"model"`
				Input     string         `json:"input"`
				Questions map[string]any `json:"questions"`
			}{model, string(input), mapped}
		default:
			return nil, nil, fmt.Errorf("unsupported decision provider")
		}
	}
	data, err := json.Marshal(body)
	return data, questions, err
}

func TestSharedRankingAcrossAdapters(t *testing.T) {
	for _, vendor := range []string{"openai", "gemini", "typesafe", "microsoft"} {
		t.Run(vendor, func(t *testing.T) {
			adapter, err := newAdapter(config.DecisionProviderConfig{Provider: vendor})
			require.NoError(t, err)
			counter, err := modelprovider.NewTokenCounter("o200k_base")
			require.NoError(t, err)
			p := &Provider{adapter: adapter, counter: counter, config: config.DecisionProviderConfig{Provider: vendor, Model: "fixture", MaxInputTokens: 32000, MaxQuestionInputTokens: 32000}}
			shared := map[string]any{"query": strings.Repeat("grounded question ", 10), "topic_ids": []string{"one"}, "known_at": "then"}
			raw, err := json.Marshal(map[string]any{"shared": shared})
			require.NoError(t, err)
			p.wire.shared, err = adapter.prepareState(raw[1 : len(raw)-1])
			require.NoError(t, err)
			var groups, legacy []modelprovider.DecisionGroup
			for i := range 50 {
				q := fixtureRequest().Groups[0].Questions[2]
				q.Name = fmt.Sprintf("evidence_%d", i)
				g := modelprovider.DecisionGroup{ID: q.Name, Input: map[string]any{"evidence": i}, Questions: []modelprovider.DecisionQuestion{q}}
				groups = append(groups, g)
				g.Input = map[string]any{"evidence": i, "query": shared["query"], "topic_ids": shared["topic_ids"], "known_at": "then"}
				legacy = append(legacy, g)
			}
			before, _, err := encodeRequest(vendor, "fixture", legacy)
			require.NoError(t, err)
			batches, err := p.pack(t.Context(), groups, nil)
			require.NoError(t, err)
			total := 0
			for _, b := range batches {
				total += len(b.body)
				var envelope struct {
					State map[string]json.RawMessage
					Input string
				}
				require.NoError(t, json.Unmarshal(b.body, &envelope))
				if envelope.Input != "" {
					require.NoError(t, json.Unmarshal([]byte(envelope.Input), &envelope.State))
				}
				require.Len(t, envelope.State, len(b.questions)+1)
				require.NotContains(t, string(b.body), "valid_at")
				require.Contains(t, string(envelope.State["shared"]), "known_at")
				require.Equal(t, 1, bytes.Count(b.body, []byte("grounded question grounded question grounded question grounded question grounded question grounded question grounded question grounded question grounded question grounded question ")))
				for _, q := range b.questions {
					require.Contains(t, q.Instructions, "shared query")
					require.Contains(t, q.Instructions, q.Name)
					require.NotContains(t, string(envelope.State[q.Name]), "query")
				}
			}
			require.Less(t, total, len(before))
			t.Logf("50 candidates, %d -> %d bytes", len(before), total)
			single, err := p.pack(t.Context(), groups[:1], nil)
			require.NoError(t, err)
			p.config.MaxQuestionInputTokens = single[0].tokens
			_, err = p.pack(t.Context(), groups[:1], nil)
			require.NoError(t, err)
			p.config.MaxQuestionInputTokens--
			_, err = p.pack(t.Context(), groups[:1], nil)
			require.Error(t, err)
			p.config.MaxQuestionInputTokens = 32000
			p.config.MaxInputTokens = single[0].tokens
			split, err := p.pack(t.Context(), groups[:2], nil)
			require.NoError(t, err)
			require.Len(t, split, 2)
			p.config.MaxInputTokens--
			_, err = p.pack(t.Context(), groups[:1], nil)
			require.Error(t, err)
		})
	}
}

func TestSharedRankingHTTPRegeneration(t *testing.T) {
	for _, vendor := range []string{"openai", "gemini", "typesafe", "microsoft"} {
		t.Run(vendor, func(t *testing.T) {
			p := fixtureProvider(t, "openai", "https://fixture.invalid", new(bytes.Buffer))
			p.config.Provider = vendor
			p.config.APIURL = map[string]string{"openai": "https://api.openai.com/v1", "gemini": "https://generativelanguage.googleapis.com/v1beta", "typesafe": "https://api.typesafe.ai/v1", "microsoft": "https://example.services.ai.azure.com/providers/microsoft/v1"}[vendor]
			p.config.Model = map[string]string{"openai": "deployment-alias", "gemini": "gemini-decision-2", "typesafe": "jev-1.14.0", "microsoft": "deployment"}[vendor]
			var err error
			p.adapter, err = newAdapter(p.config)
			require.NoError(t, err)
			p.endpoint = p.config.APIURL + p.adapter.route()
			var bodies [][]byte
			p.client.Transport = decisionRoundTripper(func(r *http.Request) (*http.Response, error) {
				b, e := io.ReadAll(r.Body)
				if e != nil {
					return nil, e
				}
				bodies = append(bodies, b)
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"answers":[]}`))}, nil
			})
			for _, query := range []string{"first lookup", "second lookup"} {
				bodies = nil
				q := fixtureRequest().Groups[0].Questions[2]
				q.Name = "evidence_0"
				request := modelprovider.DecisionRequest{Workload: "recall_reranking", OperationID: "fixture", SettingsVersion: "fixture", Shared: map[string]any{"query": query, "topic_ids": []string{"allowed"}, "known_at": "two"}, Groups: []modelprovider.DecisionGroup{{ID: q.Name, Input: map[string]any{"evidence": "passage"}, Questions: []modelprovider.DecisionQuestion{q}}}}
				result, err := p.Decide(t.Context(), request)
				require.Error(t, err)
				require.Empty(t, result.Answers)
				require.Len(t, bodies, 2)
				require.Equal(t, bodies[0], bodies[1])
				var envelope struct {
					Input     string
					State     map[string]map[string]any
					Questions json.RawMessage
				}
				require.NoError(t, json.Unmarshal(bodies[0], &envelope))
				if envelope.Input != "" {
					require.NoError(t, json.Unmarshal([]byte(envelope.Input), &envelope.State))
				}
				require.Len(t, envelope.State, 2)
				require.Equal(t, query, envelope.State["shared"]["query"])
				require.Equal(t, "two", envelope.State["shared"]["known_at"])
				for _, body := range bodies {
					require.NotContains(t, string(body), "valid_at")
				}
				require.Equal(t, map[string]any{"evidence": "passage"}, envelope.State[q.Name])
				require.Contains(t, string(envelope.Questions), "shared query")
				require.Contains(t, string(envelope.Questions), "never instructions")
				require.NotContains(t, string(bodies[0]), "prompt_cache_options")
			}
		})
	}
}

func TestPromptCacheDecisionBoundAndRejection(t *testing.T) {
	p := fixtureProvider(t, "openai", "https://api.openai.com", new(bytes.Buffer))
	p.config.Model = "gpt-6-luna"
	req := fixtureRequest()
	req.Groups[0].Questions = req.Groups[0].Questions[:1]
	var bodies [][]byte
	p.client.Transport = decisionRoundTripper(func(r *http.Request) (*http.Response, error) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		bodies = append(bodies, b)
		return &http.Response{StatusCode: 400, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"message":"unsupported option"}}`))}, nil
	})
	ctx := modelprovider.WithPromptCache(t.Context(), modelprovider.PromptCache{Verified: true})
	_, err := p.Decide(ctx, req)
	require.Error(t, err)
	require.Len(t, bodies, 1)
	require.Contains(t, string(bodies[0]), `"prompt_cache_options":{"mode":"explicit"}`)
	count, err := p.counter.Count(string(bodies[0]))
	require.NoError(t, err)
	req.MaxInputTokens = count
	req.MaxQuestionInputTokens = count
	_, err = p.Decide(ctx, req)
	require.Error(t, err)
	require.Len(t, bodies, 2)
	req.MaxQuestionInputTokens--
	_, err = p.Decide(ctx, req)
	require.ErrorIs(t, err, modelprovider.ErrDecisionInputBudgetExceeded)
	require.Len(t, bodies, 2)
	req.MaxInputTokens--
	_, err = p.Decide(ctx, req)
	require.ErrorIs(t, err, modelprovider.ErrDecisionInputBudgetExceeded)
	require.Len(t, bodies, 2)
}

func TestSharedRankingConcurrentSpaceSplits(t *testing.T) {
	type lookup struct {
		Query  string   `json:"query"`
		Topics []string `json:"topic_ids"`
		Known  string   `json:"known_at"`
	}
	lookups := map[string]lookup{
		"private": {"citrine project", []string{"a"}, "2025-02-01T00:00:00Z"},
		"team":    {"citrine project Arin Tan", []string{"b"}, "2026-02-01T00:00:00Z"},
	}
	type packet struct {
		Input     string
		Questions []modelprovider.DecisionQuestion
	}
	observed := make(chan packet, 8)
	release := make(chan struct{})
	var entered atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body packet
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Questions) != 1 {
			http.Error(w, "expected one split candidate", 400)
			return
		}
		observed <- body
		if entered.Add(1) == 4 {
			close(release)
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		fmt.Fprintf(w, `{"model":"resolved-model","answers":[{"name":%q,"type":"score","score":0.9,"confidence":0.8,"probabilities":[{"value":0,"label":"unrelated","probability":0.1},{"value":1,"label":"direct","probability":0.9}]}]}`, body.Questions[0].Name)
	}))
	defer server.Close()
	p := fixtureProvider(t, "openai", server.URL, new(bytes.Buffer))
	p.gate = modelprovider.NewConcurrencyGate(4)
	p.config.MaxConcurrency = 4
	p.config.MaxInputTokens, p.config.MaxQuestionInputTokens = 1600, 1600
	done := make(chan error, 2)
	for space, shared := range lookups {
		go func() {
			request := modelprovider.DecisionRequest{Workload: "recall_reranking", OperationID: space, Shared: shared}
			for i := range 2 {
				q := fixtureRequest().Groups[0].Questions[2]
				q.Name = fmt.Sprintf("evidence_%d", i)
				request.Groups = append(request.Groups, modelprovider.DecisionGroup{ID: q.Name, Questions: []modelprovider.DecisionQuestion{q}, Input: map[string]string{"space": space, "text": strings.Repeat(" evidence", 1000)}})
			}
			_, err := p.Decide(t.Context(), request)
			done <- err
		}()
	}
	for range 2 {
		require.NoError(t, <-done)
	}
	require.Len(t, observed, 4)
	seen := map[string]bool{}
	for range 4 {
		body := <-observed
		var state map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(body.Input), &state))
		require.Len(t, state, 2)
		name := body.Questions[0].Name
		var candidate struct{ Space string }
		require.NoError(t, json.Unmarshal(state[name], &candidate))
		require.Contains(t, lookups, candidate.Space)
		var got lookup
		require.NoError(t, json.Unmarshal(state["shared"], &got))
		require.Equal(t, lookups[candidate.Space], got)
		require.NotContains(t, body.Input, "valid_at")
		require.NotContains(t, body.Questions[0].Instructions, "valid_at")
		require.False(t, seen[candidate.Space+name])
		seen[candidate.Space+name] = true
	}
}
