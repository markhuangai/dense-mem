package search

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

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
