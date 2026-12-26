package search

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/provider/structured"
	"github.com/stretchr/testify/assert"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/markhuangai/dense-mem/internal/service/semanticwrite"
	"github.com/stretchr/testify/require"
)

type headingWorkTest struct {
	knowledge.HeadingWork
	failure error
	usage   []knowledge.HeadingUsage
	saved   map[string][]float32
}

func (w *headingWorkTest) Check(ctx context.Context, _ knowledge.HeadingItem) error { return ctx.Err() }
func (w *headingWorkTest) Publish(ctx context.Context, _ knowledge.HeadingItem, v map[string][]float32) error {
	if w.failure != nil {
		return w.failure
	}
	w.saved = v
	return ctx.Err()
}
func TestHeadingUnitMaintenance(t *testing.T) {
	item := knowledge.HeadingItem{Decision: knowledge.Heading{Kind: "title", Text: "Atlas", Model: "configured"}, Parts: []knowledge.HeadingPart{{Body: "Atlas\n"}, {Index: 1, Body: "Tail"}, {Index: 2, Body: "Reused", Reused: true}, {Index: 3, Body: "Current", CurrentInputHash: knowledge.HeadingInputHash("Atlas\nCurrent")}}}
	item.Contract = knowledge.ActiveSearchContract{EmbeddingContractID: uuid.NewString(), EmbeddingDimensions: 2, EmbeddingModel: "m", SearchIndexGenerationID: uuid.NewString(), IndexGeneration: 1}
	provider := &searchReconciliationProviderStub{model: "m", dimensions: 2, embedBatch: func(ctx context.Context, texts []string) ([][]float32, string, error) {
		require.True(t, modelprovider.CachePolicy(ctx).Enabled)
		require.Equal(t, []string{"Atlas\nTail"}, texts)
		return [][]float32{{1, 0}}, "m", nil
	}}
	source := &headingCacheSource{}
	worker := HeadingMaintenance{CacheSettings: source, Executor: semanticwrite.NewProviderExecutor(provider), Logger: slog.Default()}
	w := &headingWorkTest{}
	require.NoError(t, worker.prepare(t.Context(), w, item))
	require.Equal(t, []float32{1, 0}, w.saved[knowledge.HeadingInputHash("Atlas\nTail")])
	item.Decision = knowledge.Heading{Kind: "skip", Model: "configured"}
	require.NoError(t, worker.prepare(t.Context(), w, item))
	require.Empty(t, w.saved)
	require.Equal(t, 1, provider.batchCalls)
	require.Equal(t, 2, source.reads)
}
func TestHeadingUnitDiagnostics(t *testing.T) {
	var buf bytes.Buffer
	worker := HeadingMaintenance{Logger: slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), Protector: observability.NewCredentialProtector("private-key-123456789")}
	w := &headingWorkTest{failure: knowledge.ErrHeadingAccess}
	item := knowledge.HeadingItem{ID: uuid.NewString(), Original: "Original private-key-123456789", Decision: knowledge.Heading{Kind: "skip", Model: "configured"}}
	require.ErrorIs(t, worker.prepare(t.Context(), w, item), w.failure)
	require.Contains(t, buf.String(), "heading_publication_discarded")
	require.NotContains(t, buf.String(), "private-key-123456789")
	require.Contains(t, buf.String(), item.ID)
	require.NotContains(t, buf.String(), "heading_publication_committed")
}

func (w *headingWorkTest) Record(ctx context.Context, u knowledge.HeadingUsage) error {
	w.usage = append(w.usage, u)
	return ctx.Err()
}

func TestHeadingUnitDiagnosticsRecovery(t *testing.T) {
	var log bytes.Buffer
	level := new(slog.LevelVar)
	level.Set(slog.LevelDebug)
	provider := &searchReconciliationProviderStub{model: "m", dimensions: 2, embedBatch: func(_ context.Context, texts []string) ([][]float32, string, error) {
		require.Equal(t, []string{"Atlas\nTail"}, texts)
		return [][]float32{{1, 0}}, "m", nil
	}}
	const secret = "private-key-123456789"
	s := HeadingMaintenance{Logger: slog.New(slog.NewJSONHandler(&log, &slog.HandlerOptions{Level: level})), Executor: semanticwrite.NewProviderExecutor(provider), Protector: observability.NewCredentialProtector(secret)}
	item := knowledge.HeadingItem{ID: uuid.NewString(), DecisionID: uuid.NewString(), Original: strings.Repeat("東京", 1400) + secret, Decision: knowledge.Heading{Kind: "title", Text: "Atlas", Model: "m"}, Parts: []knowledge.HeadingPart{{Body: "Atlas\n"}, {Index: 1, Body: "Tail", CurrentInputHash: "incorrect"}}}
	item.Contract = knowledge.ActiveSearchContract{EmbeddingContractID: uuid.NewString(), EmbeddingDimensions: 2, EmbeddingModel: "m", SearchIndexGenerationID: uuid.NewString(), IndexGeneration: 1}
	w := &headingWorkTest{failure: knowledge.ErrHeadingAccess}
	require.ErrorIs(t, s.prepare(t.Context(), w, item), w.failure)
	require.Nil(t, w.saved)
	require.Equal(t, 1, provider.batchCalls)
	captured := log.String()
	for _, field := range []string{"heading_publication_discarded", "access_unavailable", "incorrect", knowledge.HeadingInputHash("Atlas\nTail"), item.DecisionID, "heading_link_excluded"} {
		require.Contains(t, captured, field)
	}
	require.NotContains(t, captured, secret)
	var body strings.Builder
	var chunks []observability.DiagnosticBodyChunk
	for _, line := range strings.Split(strings.TrimSpace(captured), "\n") {
		var record struct {
			Msg   string                            `json:"msg"`
			Chunk observability.DiagnosticBodyChunk `json:"payload_chunk"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &record))
		if record.Msg != "heading_source" {
			continue
		}
		chunk := record.Chunk
		require.Equal(t, len(chunks), chunk.Index)
		require.Equal(t, "captured", chunk.State)
		require.LessOrEqual(t, len(chunk.Body), 2048)
		chunks = append(chunks, chunk)
		body.WriteString(chunk.Body)
	}
	require.Greater(t, len(chunks), 1)
	for _, chunk := range chunks {
		require.Equal(t, len(chunks), chunk.Count)
		require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(body.String()))), chunk.SHA256)
	}
	require.Contains(t, body.String(), strings.Repeat("東京", 1400))
	require.NotContains(t, body.String(), secret)
	log.Reset()
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, s.prepare(cancelled, w, item), context.Canceled)
	require.NotContains(t, log.String(), "heading_publication_committed")
	require.Equal(t, 1, provider.batchCalls)
	require.Contains(t, log.String(), "worker_interrupted")
	w.failure = nil
	require.NoError(t, s.prepare(t.Context(), w, item))
	require.Contains(t, log.String(), "heading_publication_committed")
	level.Set(slog.LevelInfo)
	log.Reset()
	require.NoError(t, s.prepare(t.Context(), w, item))
	require.Empty(t, log.String())
}

func TestHeadingUnitMaintenanceDispatchCounts(t *testing.T) {
	w := &headingWorkTest{}
	p := &searchReconciliationProviderStub{model: "m", dimensions: 2, embedBatch: func(ctx context.Context, texts []string) ([][]float32, string, error) {
		require.Equal(t, "heading_embedding", observability.ExchangeScopeFromContext(ctx).OperationID)
		for i := range 3 {
			if i == 1 {
				requestctx.ReportProgress(ctx, requestctx.ProgressUpdate{Stage: "provider_retry"})
			}
			if err := modelprovider.NotifyAdmission(ctx); err != nil {
				return nil, "", err
			}
			if i == 1 {
				require.NoError(t, modelprovider.NotifyEmbeddingUsage(ctx, 17))
			}
		}
		return [][]float32{{1, 0}, {0, 1}}, "m", nil
	}}
	worker := HeadingMaintenance{Logger: slog.Default(), Executor: semanticwrite.NewProviderExecutor(p)}
	item := knowledge.HeadingItem{Decision: knowledge.Heading{Kind: "title", Text: "Atlas", Model: "m"}, Parts: []knowledge.HeadingPart{{Index: 1, Body: "A"}, {Index: 2, Body: "B"}}}
	item.Contract = knowledge.ActiveSearchContract{EmbeddingModel: "m", EmbeddingDimensions: 2, EmbeddingContractID: uuid.NewString(), SearchIndexGenerationID: uuid.NewString(), IndexGeneration: 1}
	require.NoError(t, worker.prepare(t.Context(), w, item))
	require.Equal(t, []knowledge.HeadingUsage{{Embeddings: 1, Unknown: 1}, {Embeddings: 1, Unknown: 1, Retries: 1}, {Input: 17, Unknown: -1}, {Embeddings: 1, Unknown: 1}}, w.usage)
}

type headingCacheSource struct{ reads int }

func (s *headingCacheSource) ReadPromptCache(context.Context) modelprovider.PromptCache {
	s.reads++
	return modelprovider.PromptCache{Verified: true, Enabled: s.reads == 1, Revision: "fixture"}
}

func TestHeadingUnitHistoricalContract(t *testing.T) {
	const secret = "test-heading-private-canary"
	item := knowledge.HeadingItem{ID: uuid.NewString(), DecisionID: uuid.NewString(), RunID: uuid.NewString(),
		Original: "Atlas\nTail", Parts: []knowledge.HeadingPart{{Body: "Atlas\n", End: 6}, {Index: 1, Body: "Tail"}}}
	const title = `{"heading":{"kind":"title","text":""}}`
	legacy := fmt.Sprintf(`{"item_id":%q,"heading":{"kind":"skip","text":""}}`, uuid.NewString())
	for _, tc := range []struct {
		name    string
		replies []string
		want    string
	}{
		{"server bound title", []string{title}, "title"},
		{"generated", []string{`{"heading":{"kind":"generated","text":"Atlas"}}`}, "generated"},
		{"skip", []string{`{"heading":{"kind":"skip","text":""}}`}, "skip"},
		{"full regeneration", []string{legacy, title}, "title"},
		{"untrusted identifiers", []string{legacy, fmt.Sprintf(`{"item_id":%q,"heading":{"kind":"skip","text":""}}`, item.ID), legacy}, ""},
		{"closed schema", []string{`{"heading":null}`, `{"heading":{"kind":"skip","text":"","extra":0}}`, title + title}, ""},
		{"missing or duplicate", []string{`{"heading":{"kind":"skip"}}`, `{"heading":{"kind":"title","kind":"skip","text":""}}`, `{"heading":{"kind":"title","text":null}}`}, ""},
		{"semantic rejection", []string{`{"heading":{"kind":"generated","text":"Orion"}}`, `{"heading":{"kind":"skip","text":"Atlas"}}`, `{"heading":{"kind":"title","text":"Atlas"}}`}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := int(calls.Add(1)) - 1
				if i >= len(tc.replies) {
					t.Error("extra request")
					w.WriteHeader(400)
					return
				}
				raw, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				var wire struct {
					Messages []modelprovider.Message `json:"messages"`
					Format   struct {
						Schema struct {
							Name   string          `json:"name"`
							Schema json.RawMessage `json:"schema"`
						} `json:"json_schema"`
					} `json:"response_format"`
				}
				assert.NoError(t, json.Unmarshal(raw, &wire))
				assert.Equal(t, "remember_heading_v2", wire.Format.Schema.Name)
				assert.NotContains(t, string(wire.Format.Schema.Schema), "item_id")
				if len(wire.Messages) < 2 {
					t.Error("missing messages")
					return
				}
				assert.JSONEq(t, `{"passages":["Atlas\n","Tail"]}`, wire.Messages[1].Content)
				assert.NotContains(t, wire.Messages[0].Content, "item_id")
				if i == 0 {
					assert.NotContains(t, string(raw), item.ID)
				}
				assert.NotContains(t, string(raw), item.DecisionID)
				fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}],"usage":{"prompt_tokens":40,"completion_tokens":10,"total_tokens":50}}`, tc.replies[i])
			}))
			defer server.Close()
			cfg := &config.Config{AIVerifierAPIURL: server.URL, AIVerifierAPIKey: secret, AIVerifierModel: "fixture"}
			limits := assessor.DefaultSemanticAssessmentLimits()
			limits.ProviderModel = cfg.AIVerifierModel
			var log bytes.Buffer
			worker := HeadingMaintenance{Limits: limits, Transport: structured.NewOpenAI(cfg, server.Client()),
				Logger: slog.New(slog.NewJSONHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})), Protector: observability.NewCredentialProtector(secret)}
			work := &headingWorkTest{}
			if tc.name == "untrusted identifiers" {
				last := item
				last.Attempts = 5
				require.ErrorIs(t, worker.prepare(t.Context(), work, last), knowledge.ErrHeadingAssessment)
				require.Nil(t, work.saved)
				require.Contains(t, log.String(), "heading_retry_exhausted")
				require.Contains(t, log.String(), "assessment_failed")
				require.NotContains(t, log.String(), "heading_publication_committed")
				var replies []string
				for _, line := range strings.Split(strings.TrimSpace(log.String()), "\n") {
					var event struct {
						Message string                            `json:"msg"`
						Chunk   observability.DiagnosticBodyChunk `json:"payload_chunk"`
					}
					require.NoError(t, json.Unmarshal([]byte(line), &event))
					if event.Message == "heading_response" {
						require.Equal(t, "captured", event.Chunk.State)
						require.Equal(t, 1, event.Chunk.Count)
						replies = append(replies, event.Chunk.Body)
					}
				}
				require.Equal(t, tc.replies, replies)
				require.NotContains(t, log.String(), secret)
				require.NotContains(t, log.String(), base64.StdEncoding.EncodeToString([]byte(secret)))
				require.EqualValues(t, 3, calls.Load())
				return
			}
			got, err := worker.decide(t.Context(), work, item)
			if tc.want == "" {
				require.Error(t, err)
				require.Zero(t, got)
				require.Contains(t, log.String(), "invalid_response")
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, got.Kind)
				require.Equal(t, "fixture", got.Model)
			}
			require.Equal(t, len(tc.replies), int(calls.Load()))
			require.Contains(t, log.String(), item.DecisionID)
			require.Contains(t, log.String(), "heading_response")
			require.NotContains(t, log.String(), secret)
			var usage knowledge.HeadingUsage
			for _, u := range work.usage {
				usage.Assessments += u.Assessments
				usage.Retries += u.Retries
				usage.Unknown += u.Unknown
			}
			require.Equal(t, knowledge.HeadingUsage{Assessments: len(tc.replies), Retries: len(tc.replies) - 1}, usage)
		})
	}
}

func TestHeadingUnitHistoricalReverseCompletion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	first := make(chan struct{}, 1)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		name := "Boreal"
		if bytes.Contains(body, []byte("Atlas")) {
			first <- struct{}{}
			select {
			case <-ctx.Done():
				return
			case <-release:
			}
			name = "Atlas"
		}
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, `{"heading":{"kind":"generated","text":"`+name+`"}}`)
	}))
	defer server.Close()
	cfg := &config.Config{AIVerifierAPIURL: server.URL, AIVerifierAPIKey: "test-key", AIVerifierModel: "fixture"}
	worker := HeadingMaintenance{Limits: assessor.DefaultSemanticAssessmentLimits(), Transport: structured.NewOpenAI(cfg, server.Client()), Logger: slog.Default()}
	worker.Limits.ProviderModel = cfg.AIVerifierModel
	decide := func(name string) (knowledge.Heading, error) {
		item := knowledge.HeadingItem{ID: uuid.NewString(), DecisionID: uuid.NewString(), RunID: uuid.NewString(),
			Original: name + " moved.\nTail", Parts: []knowledge.HeadingPart{{Body: name + " moved.\n", End: len(name) + 8}, {Index: 1, Body: "Tail"}}}
		return worker.decide(ctx, &headingWorkTest{}, item)
	}
	type result struct {
		h   knowledge.Heading
		err error
	}
	done := make(chan result, 1)
	go func() {
		h, err := decide("Atlas")
		done <- result{h, err}
	}()
	select {
	case <-first:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	h, err := decide("Boreal")
	close(release)
	got := <-done
	require.NoError(t, err)
	require.NoError(t, got.err)
	require.Equal(t, "Boreal", h.Text)
	require.Equal(t, "Atlas", got.h.Text)
}
