package observability

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	operationscontract "github.com/markhuangai/dense-mem/internal/operations/contract"
)

type operationalTelemetryReaderFunc func(context.Context) (operationscontract.OperationalTelemetrySnapshot, error)

func (f operationalTelemetryReaderFunc) ReadOperationalTelemetry(ctx context.Context) (operationscontract.OperationalTelemetrySnapshot, error) {
	return f(ctx)
}

func TestOperationalMetricsBoundLabelsAndCoverLongDurations(t *testing.T) {
	metrics := NewPrometheusMetrics()
	operationCtx := WithAIOperation(context.Background(), AIOperationSemanticAssessment, 1)
	metrics.ObserveLogicalOperation("private-request-8e1c", "query=customer secret", "provider error raw", 181*time.Second)
	metrics.ObserveMCPToolResult("private-request-8e1c", 1)
	metrics.ObserveVerifierTokens(operationCtx, "private-model-name", 11, 7, 18)

	recorder := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	body := recorder.Body.String()
	require.NotContains(t, body, "private-request-8e1c")
	require.NotContains(t, body, "customer secret")
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "densemem_operation_provider_tokens_total") {
			require.NotContains(t, line, "private-model-name")
		}
	}
	require.Contains(t, body, `densemem_mcp_tool_results_total{outcome="unknown"} 1`)
	require.Contains(t, body, `densemem_operation_provider_tokens_total{component="verifier",kind="input",operation="semantic_assessment",source="provider"} 11`)
	require.Contains(t, body, `densemem_operation_provider_tokens_total{component="verifier",kind="output",operation="semantic_assessment",source="provider"} 7`)
	require.Contains(t, body, `densemem_operation_provider_tokens_total{component="verifier",kind="total",operation="semantic_assessment",source="provider"} 18`)
	require.Contains(t, body, `densemem_verifier_tokens_total{kind="prompt",model="private-model-name"`)
	require.Contains(t, body, `densemem_logical_operation_duration_seconds_bucket{operation="unknown",outcome="unknown",le="180"} 0`)
	require.Contains(t, body, `densemem_logical_operation_duration_seconds_bucket{operation="unknown",outcome="unknown",le="240"} 1`)
}

func TestVerifierTokenTotalIsDerivedWhenOneSideIsZero(t *testing.T) {
	for _, test := range []struct {
		name             string
		promptTokens     int64
		completionTokens int64
		wantTotal        int64
	}{
		{name: "prompt only", promptTokens: 11, wantTotal: 11},
		{name: "completion only", completionTokens: 7, wantTotal: 7},
	} {
		t.Run(test.name, func(t *testing.T) {
			metrics := NewPrometheusMetrics()
			ctx := WithAIOperation(context.Background(), AIOperationSemanticAssessment, 1)
			metrics.ObserveVerifierTokens(ctx, "model", test.promptTokens, test.completionTokens, 0)

			recorder := httptest.NewRecorder()
			metrics.Handler().ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
			require.Contains(t, recorder.Body.String(), fmt.Sprintf(
				`densemem_operation_provider_tokens_total{component="verifier",kind="total",operation="semantic_assessment",source="provider"} %d`,
				test.wantTotal,
			))
		})
	}
}

func TestRecallHopDecisionProviderTokenAggregatesCountOnce(t *testing.T) {
	metrics := NewPrometheusMetrics()
	assessment := WithAIOperation(t.Context(), AIOperationRecallAssessment, 1)
	embedding := WithAIOperation(t.Context(), AIOperationRecallEmbedding, 1)
	reranking := WithAIOperation(t.Context(), AIOperationRecallReranking, 1)
	record := func(ctx context.Context, component string, in, out int64) {
		RecordAIOperationUsage(ctx, metrics, AIOperationUsage{
			Component: component, Model: "fixture", InputTokens: in, OutputTokens: out, Source: AITokenSourceProvider,
		})
	}
	record(assessment, AIComponentDecision, 11, 7)
	// The generation and embedding transports already record their aggregates.
	RecordVerifierTokens(assessment, metrics, "fixture", 13, 5, 18)
	record(assessment, AIComponentVerifier, 13, 5)
	RecordEmbeddingTokens(embedding, metrics, "fixture", 19, 19)
	record(embedding, AIComponentEmbedding, 19, 0)
	record(reranking, AIComponentDecision, 23, 3)

	recorder := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	for _, row := range []struct {
		operation, component string
		in, out, total       float64
	}{
		{"recall_evidence_assessment", "decision", 11, 7, 18},
		{"recall_evidence_assessment", "verifier", 13, 5, 18},
		{"recall_embedding", "embedding", 19, 0, 19},
		{"recall_reranking", "decision", 0, 0, 0},
	} {
		for kind, want := range map[string]float64{"input": row.in, "output": row.out, "total": row.total} {
			got := prometheusCounterValue(t, recorder.Body.String(), "densemem_operation_provider_tokens_total",
				fmt.Sprintf("operation=%q", row.operation), fmt.Sprintf("component=%q", row.component),
				fmt.Sprintf("kind=%q", kind), `source="provider"`)
			require.Equal(t, want, got, "%s/%s/%s", row.operation, row.component, kind)
		}
	}
}

func TestProviderUsageAggregateCardinalityDoesNotFollowModelNames(t *testing.T) {
	metrics := NewPrometheusMetrics()
	ctx := WithAIOperation(context.Background(), AIOperationSemanticAssessment, 1)
	for index := 0; index < 100; index++ {
		RecordVerifierTokens(ctx, metrics, fmt.Sprintf("model-%d", index), 1, 0, 1)
	}
	body := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(body, httptest.NewRequest("GET", "/metrics", nil))
	const wantSeries = (9 + 1) * 4 * 3 * 3 // known operations plus unknown, components, token kinds, and sources
	var aggregateSeries int
	for _, line := range strings.Split(body.Body.String(), "\n") {
		if strings.HasPrefix(line, "densemem_operation_provider_tokens_total{") {
			aggregateSeries++
			require.NotContains(t, line, `model="`)
			require.NotContains(t, line, "model-")
		}
	}
	require.Equal(t, wantSeries, aggregateSeries)
	inputTokens := prometheusCounterValue(t, body.Body.String(), "densemem_operation_provider_tokens_total",
		`component="verifier"`, `kind="input"`, `operation="semantic_assessment"`, `source="provider"`)
	require.Equal(t, float64(100), inputTokens)
}

func TestOperationalTelemetryCollectorEmitsDurableSnapshotAndFixedLabelSets(t *testing.T) {
	metrics := NewPrometheusMetrics()
	reader := operationalTelemetryReaderFunc(func(context.Context) (operationscontract.OperationalTelemetrySnapshot, error) {
		return operationscontract.OperationalTelemetrySnapshot{
			RememberAttempts: []operationscontract.WindowedTelemetryCount{
				{Window: "1h", Kind: "completed", Count: 4}, {Window: "1h", Kind: "completed", Count: 3}, {Window: "unbounded", Kind: "raw-status", Count: 99},
			},
		}, nil
	})
	require.NoError(t, metrics.RegisterOperationalTelemetryCollector(reader, nil))

	recorder := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	body := recorder.Body.String()
	require.Contains(t, body, `densemem_operational_ledger_collection_success 1`)
	require.NotContains(t, body, "densemem_operational_dream_run_attempts")
	require.NotContains(t, body, "densemem_operational_hypothesis_backlog")
	require.NotContains(t, body, "densemem_operational_hypothesis_oldest_backlog_age_seconds")
	require.Contains(t, body, `densemem_operational_remember_attempts{outcome="completed",window="1h"} 7`)
	require.NotContains(t, body, "private-query")
	require.NotContains(t, body, "raw-lane")
	require.NotContains(t, body, "raw-status")
}

func TestOperationalTelemetryCollectorDoesNotPublishFalseZerosOnPartialFailure(t *testing.T) {
	metrics := NewPrometheusMetrics()
	reader := operationalTelemetryReaderFunc(func(context.Context) (operationscontract.OperationalTelemetrySnapshot, error) {
		return operationscontract.OperationalTelemetrySnapshot{RememberAttempts: []operationscontract.WindowedTelemetryCount{{Window: "1h", Kind: "completed", Count: 12}}}, errors.New("remember attempt query failed")
	})
	require.NoError(t, metrics.RegisterOperationalTelemetryCollector(reader, nil))

	recorder := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	body := recorder.Body.String()
	require.Contains(t, body, `densemem_operational_ledger_collection_success 0`)
	require.NotContains(t, body, "densemem_operational_remember_attempts")
	require.NotContains(t, body, "remember attempt query failed")
}

func TestOperationalTelemetryCollectorCoalescesInFlightLedgerReads(t *testing.T) {
	readerStarted := make(chan struct{})
	releaseReader := make(chan struct{})
	var calls atomic.Int32
	reader := operationalTelemetryReaderFunc(func(ctx context.Context) (operationscontract.OperationalTelemetrySnapshot, error) {
		if calls.Add(1) == 1 {
			close(readerStarted)
			select {
			case <-releaseReader:
			case <-ctx.Done():
				return operationscontract.OperationalTelemetrySnapshot{}, ctx.Err()
			}
		}
		return operationscontract.OperationalTelemetrySnapshot{
			RememberAttempts: []operationscontract.WindowedTelemetryCount{{Window: "1h", Kind: "completed", Count: 7}},
		}, nil
	})
	collector := NewOperationalTelemetryCollector(reader, nil)
	defer func() {
		select {
		case <-releaseReader:
		default:
			close(releaseReader)
		}
	}()

	firstRead := collector.readOperationalTelemetry()
	select {
	case <-readerStarted:
	case <-time.After(time.Second):
		t.Fatal("first read did not start")
	}
	secondRead := collector.readOperationalTelemetry()
	close(releaseReader)

	firstResult := <-firstRead
	secondResult := <-secondRead
	require.NoError(t, firstResult.Err)
	require.NoError(t, secondResult.Err)
	require.True(t, firstResult.Shared)
	require.True(t, secondResult.Shared)
	require.Equal(t, operationscontract.OperationalTelemetrySnapshot{
		RememberAttempts: []operationscontract.WindowedTelemetryCount{{Window: "1h", Kind: "completed", Count: 7}},
	}, firstResult.Val)
	require.Equal(t, firstResult.Val, secondResult.Val)
	require.Equal(t, int32(1), calls.Load())
}

func TestOperationalTelemetryCollectorCanReadDurableStateAfterRecreation(t *testing.T) {
	reader := operationalTelemetryReaderFunc(func(context.Context) (operationscontract.OperationalTelemetrySnapshot, error) {
		return operationscontract.OperationalTelemetrySnapshot{
			RememberAttempts: []operationscontract.WindowedTelemetryCount{{Window: "1h", Kind: "completed", Count: 9}},
		}, nil
	})
	read := func() string {
		metrics := NewPrometheusMetrics()
		require.NoError(t, metrics.RegisterOperationalTelemetryCollector(reader, nil))
		recorder := httptest.NewRecorder()
		metrics.Handler().ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
		return recorder.Body.String()
	}
	require.Contains(t, read(), `densemem_operational_remember_attempts{outcome="completed",window="1h"} 9`)
	require.Contains(t, read(), `densemem_operational_remember_attempts{outcome="completed",window="1h"} 9`)
}

func TestOperationalTelemetryCollectorRegistersWithRealPrometheusRegistry(t *testing.T) {
	registry := prometheus.NewRegistry()
	collector := NewOperationalTelemetryCollector(operationalTelemetryReaderFunc(func(context.Context) (operationscontract.OperationalTelemetrySnapshot, error) {
		return operationscontract.OperationalTelemetrySnapshot{}, nil
	}), nil)
	require.NoError(t, registry.Register(collector))
	families, err := registry.Gather()
	require.NoError(t, err)
	require.NotEmpty(t, families)
	for _, family := range families {
		if strings.HasPrefix(family.GetName(), "densemem_operational_") {
			require.NotEmpty(t, family.Metric)
		}
	}
}

func TestOperationalTelemetryCollectorCachesFailure(t *testing.T) {
	var calls atomic.Int32
	var failing atomic.Bool
	failing.Store(true)
	reader := operationalTelemetryReaderFunc(func(context.Context) (operationscontract.OperationalTelemetrySnapshot, error) {
		calls.Add(1)
		if failing.Load() {
			return operationscontract.OperationalTelemetrySnapshot{}, errors.New("ledger unavailable for synthetic-ledger-credential")
		}
		return operationscontract.OperationalTelemetrySnapshot{
			RememberAttempts: []operationscontract.WindowedTelemetryCount{{Window: "1h", Kind: "completed", Count: 3}},
		}, nil
	})
	var console bytes.Buffer
	root := NewConsoleWithProtector(slog.LevelInfo, NewCredentialProtector("synthetic-ledger-credential"), &console)
	sink := &collectorEventSink{}
	require.NoError(t, root.AttachSink(sink))
	collector := NewOperationalTelemetryCollector(reader, root)
	registry := prometheus.NewRegistry()
	require.NoError(t, registry.Register(collector))
	success := func() float64 {
		families, err := registry.Gather()
		require.NoError(t, err)
		for _, family := range families {
			if family.GetName() == "densemem_operational_ledger_collection_success" {
				return family.Metric[0].GetGauge().GetValue()
			}
		}
		t.Fatal("collection success gauge missing")
		return -1
	}
	events := func(message string) int {
		return strings.Count(console.String(), `"msg":"`+message+`"`)
	}
	expire := func() {
		collector.snapshotMu.Lock()
		collector.snapshotExpires = time.Time{}
		collector.snapshotMu.Unlock()
	}
	require.Zero(t, success())
	require.Zero(t, success())
	require.Equal(t, int32(1), calls.Load(), "a failure is cached for the same interval as a success")
	require.Equal(t, 1, events("operational_ledger_collection_failed"))
	require.Contains(t, console.String(), "ledger unavailable")
	require.NotContains(t, console.String(), "synthetic-ledger-credential")
	require.Contains(t, console.String(), `"cached_until":`)

	expire()
	require.Zero(t, success())
	require.Equal(t, int32(2), calls.Load())
	require.Equal(t, 1, events("operational_ledger_collection_failed"), "a continuing failure is not reported again")

	failing.Store(false)
	expire()
	require.Equal(t, 1.0, success())
	require.Equal(t, 1, events("operational_ledger_collection_recovered"))
	expire()
	require.Equal(t, 1.0, success())
	require.Equal(t, 1, events("operational_ledger_collection_recovered"))
	require.Equal(t, 1, events("operational_ledger_collection_failed"))
	severities := map[string]string{}
	for _, record := range sink.records {
		severities[record.Message] = record.Severity
	}
	require.Equal(t, map[string]string{"operational_ledger_collection_failed": "WARN", "operational_ledger_collection_recovered": "INFO"}, severities,
		"both state changes must reach the sink at their levels")
}

type collectorEventSink struct{ records []LogRecord }

func (s *collectorEventSink) WriteLog(_ context.Context, record LogRecord) error {
	s.records = append(s.records, record)
	return nil
}
