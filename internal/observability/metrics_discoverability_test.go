package observability

import (
	"context"
	"testing"
)

func TestNoopDiscoverabilityMetricsNeverPanics(t *testing.T) {
	m := NoopDiscoverabilityMetrics()
	m.ObserveEmbeddingLatency(10, "ok")
	m.IncEmbeddingError("timeout")
	m.ObserveRecallLatency(5)
	m.ObserveRecall(5, 2, "ok")
}

func TestInMemoryDiscoverabilityMetricsRecordsActiveSignals(t *testing.T) {
	m := NewInMemoryDiscoverabilityMetrics()
	m.ObserveEmbeddingLatency(123.4, "ok")
	m.IncEmbeddingError("timeout")
	m.ObserveRecallLatency(42)
	m.ObserveRecall(7.5, 3, "ok")

	if got := m.EmbeddingSamples(); len(got) != 1 || got[0].DurationMs != 123.4 || got[0].Outcome != "ok" {
		t.Fatalf("embedding samples = %+v", got)
	}
	if got := m.EmbeddingErrorCount("timeout"); got != 1 {
		t.Fatalf("embedding timeout count = %d; want 1", got)
	}
	if got := m.RecallLatencies(); len(got) != 2 || got[0] != 42 || got[1] != 7.5 {
		t.Fatalf("recall latencies = %+v", got)
	}
	if got := m.RecallSamples(); len(got) != 1 || got[0].ResultCount != 3 || got[0].Outcome != "ok" {
		t.Fatalf("recall samples = %+v", got)
	}
}

func TestRecordDiscoverabilityMetricsUsesUnscopedRecorder(t *testing.T) {
	metrics := NewInMemoryDiscoverabilityMetrics()
	ctx := context.Background()

	RecordEmbeddingLatency(ctx, metrics, "embed-model", 12, "ok")
	RecordEmbeddingError(ctx, metrics, "embed-model", "timeout")
	RecordEmbeddingTokens(ctx, metrics, "embed-model", 3, 5)
	RecordVerifierLatency(ctx, metrics, "verify-model", 9, "ok")
	RecordVerifierTokens(ctx, metrics, "verify-model", 2, 3, 5)
	RecordRecallLatency(ctx, metrics, 7)
	RecordRecall(ctx, metrics, 8, 2, "ok")

	if got := metrics.EmbeddingSamples(); len(got) != 1 || got[0].DurationMs != 12 {
		t.Fatalf("embedding samples = %+v", got)
	}
	if got := metrics.EmbeddingErrorCount("timeout"); got != 1 {
		t.Fatalf("embedding errors = %d, want 1", got)
	}
	if got := metrics.RecallSamples(); len(got) != 1 || got[0].ResultCount != 2 {
		t.Fatalf("recall samples = %+v", got)
	}
}

func TestInMemoryDiscoverabilityMetricsIsConcurrentSafe(t *testing.T) {
	m := NewInMemoryDiscoverabilityMetrics()
	done := make(chan struct{})
	for i := 0; i < 50; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			m.ObserveEmbeddingLatency(1, "ok")
			m.IncEmbeddingError("timeout")
			m.ObserveRecall(1, 1, "ok")
		}()
	}
	for i := 0; i < 50; i++ {
		<-done
	}
	if got := len(m.EmbeddingSamples()); got != 50 {
		t.Fatalf("embedding samples = %d; want 50", got)
	}
}
