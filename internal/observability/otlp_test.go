package observability

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"go.opentelemetry.io/otel/trace"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	prombridge "go.opentelemetry.io/contrib/bridges/prometheus"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	metricsv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	tracev1 "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestOTLPAggregatesCountersAndHistogramBucketsAcrossIdentity(t *testing.T) {
	registry := prometheus.NewRegistry()
	counter := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "densemem_recall_requests_total"}, []string{"team_id", "profile_id", "credential_id", "outcome"})
	histogram := prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "densemem_recall_duration_seconds", Buckets: []float64{1, 2, 5}}, []string{"team_id", "profile_id"})
	registry.MustRegister(counter, histogram)
	counter.WithLabelValues("team-a", "owner-a", "credential-secret-a", "success").(prometheus.ExemplarAdder).AddWithExemplar(2, prometheus.Labels{"content": "exemplar-content-canary"})
	counter.WithLabelValues("team-b", "owner-b", "credential-secret-b", "success").Add(3)
	histogram.WithLabelValues("team-a", "owner-a").(prometheus.ExemplarObserver).ObserveWithExemplar(0.5, prometheus.Labels{"content": "exemplar-content-canary"})
	histogram.WithLabelValues("team-b", "owner-b").Observe(3)
	producer := prombridge.NewMetricProducer(prombridge.WithGatherer(exportGatherer{source: registry}))
	metrics, err := producer.Produce(context.Background())
	require.NoError(t, err)
	for _, metric := range metrics[0].Metrics {
		switch data := metric.Data.(type) {
		case metricdata.Sum[float64]:
			require.Len(t, data.DataPoints, 1)
			require.Equal(t, float64(5), data.DataPoints[0].Value)
			require.Equal(t, 1, data.DataPoints[0].Attributes.Len())
		case metricdata.Histogram[float64]:
			require.Len(t, data.DataPoints, 1)
			point := data.DataPoints[0]
			require.Equal(t, uint64(2), point.Count)
			require.Equal(t, 3.5, point.Sum)
			require.Equal(t, []uint64{1, 0, 1, 0}, point.BucketCounts)
			require.Zero(t, point.Attributes.Len())
			require.Empty(t, point.Exemplars)
		default:
			t.Fatalf("unexpected metric type %T", data)
		}
	}
	raw, err := json.Marshal(metrics)
	require.NoError(t, err)
	for _, canary := range []string{"team-a", "owner-b", "credential-secret", "exemplar-content-canary"} {
		require.NotContains(t, string(raw), canary)
	}
}

func TestOTLPPreservesProductionSuccessOutcomes(t *testing.T) {
	metrics := NewPrometheusMetrics()
	metrics.ObserveRecallLatencyFor(context.Background(), 1)
	metrics.ObserveRecallFor(context.Background(), 1, 1, "outcome-content-canary")
	metrics.ObserveRememberAcknowledgement(context.Background(), 1, "ok")
	families, err := (exportGatherer{source: metrics.registry}).Gather()
	require.NoError(t, err)
	observed := make(map[string]map[string]float64)
	for _, family := range families {
		if family.GetName() != "densemem_recall_requests_total" && family.GetName() != "densemem_remember_acknowledgements_total" {
			continue
		}
		outcomes := make(map[string]float64)
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "outcome" {
					outcomes[label.GetValue()] = metric.GetCounter().GetValue()
				}
			}
		}
		observed[family.GetName()] = outcomes
	}
	require.Equal(t, map[string]float64{"ok": 1, "other": 1}, observed["densemem_recall_requests_total"])
	require.Equal(t, map[string]float64{"ok": 1}, observed["densemem_remember_acknowledgements_total"])
}

func TestRecallHopOTLPExportsAssessmentUsageSeparately(t *testing.T) {
	metrics := NewPrometheusMetrics()
	for operation, input := range map[string]int64{
		AIOperationRecallAssessment: 7,
		AIOperationRecallReranking:  3,
	} {
		ctx := WithAIOperation(t.Context(), operation, 1)
		RecordAIOperationUsage(ctx, metrics, AIOperationUsage{
			Component: AIComponentDecision, Model: "unlisted-model", InputTokens: input, Source: AITokenSourceProvider,
		})
	}

	families, err := (exportGatherer{source: metrics.registry}).Gather()
	require.NoError(t, err)
	tokens := make(map[string]float64)
	for _, family := range families {
		if family.GetName() != "densemem_ai_operation_tokens_total" {
			continue
		}
		for _, sample := range family.GetMetric() {
			for _, label := range sample.GetLabel() {
				if label.GetName() == "operation" {
					tokens[label.GetValue()] += sample.GetCounter().GetValue()
				}
			}
		}
	}
	require.Equal(t, map[string]float64{"recall_evidence_assessment": 7, "recall_reranking": 3}, tokens)
}

func TestOTLPPreservesBoundedProducerLabelVocabularies(t *testing.T) {
	metrics := NewPrometheusMetrics()
	for _, outcome := range []string{"ok", "provider_error", "malformed_exhausted", "catalog_error"} {
		metrics.ObserveAssessorCall(1, 1, 0.001, outcome)
	}
	for _, outcome := range []string{"ok", "error", "timeout", "malformed", "rate_limited", "provider_error"} {
		metrics.ObserveVerifierLatencyFor(context.Background(), "safe-model", 1, outcome)
	}
	for _, outcome := range []string{"ok", "error", "timeout", "rate_limited", "network_error", "provider_quota_exhausted", "provider_authentication_failed", "provider_permission_denied", "provider_contract_rejected", "provider_response_invalid"} {
		metrics.ObserveEmbeddingLatencyFor(context.Background(), "safe-model", 1, outcome)
	}
	for _, operation := range []ReadOperation{ReadOperationEvidenceRecall, ReadOperationSearchContract, ReadOperationSearchReadiness, ReadOperationFullTextSearch, ReadOperationVectorSearch} {
		for _, outcome := range []ReadOutcome{ReadOutcomeSuccess, ReadOutcomeError, ReadOutcomeCancellation, ReadOutcomeDeadlineExceeded} {
			metrics.ObserveReadStage(operation, ReadStageTotal, outcome, time.Millisecond, 1)
		}
		metrics.IncReadSQLStatement(operation, ReadStageTotal)
	}
	for _, operation := range []string{AIOperationTopicAssignment, AIOperationCommunityPlacement, AIOperationEvidenceEquivalence} {
		ctx := WithAIOperation(context.Background(), operation, 1)
		metrics.ObserveAIOperationUsage(ctx, AIOperationUsage{
			Component: AIComponentVerifier, Model: "safe-model", InputTokens: 1, Source: AITokenSourceProvider,
		})
	}
	signature := func(metric *dto.Metric) string {
		labels := make(map[string]string)
		for _, label := range metric.GetLabel() {
			name, value := label.GetName(), label.GetValue()
			if name != "operation" && name != "outcome" && name != "classification" {
				continue
			}
			if name != "outcome" && value == unknownMetricLabel {
				value = "other"
			}
			labels[name] = value
		}
		raw, err := json.Marshal(labels)
		require.NoError(t, err)
		return string(raw)
	}
	exported, err := (exportGatherer{source: metrics.registry, models: map[string]bool{"safe-model": true}}).Gather()
	require.NoError(t, err)
	labelsByFamily := make(map[string]map[string]bool)
	for _, family := range exported {
		labelsByFamily[family.GetName()] = make(map[string]bool)
		for _, metric := range family.GetMetric() {
			labelsByFamily[family.GetName()][signature(metric)] = true
		}
	}
	source, err := metrics.registry.Gather()
	require.NoError(t, err)
	for _, family := range source {
		labels, exported := labelsByFamily[family.GetName()]
		if !exported {
			continue
		}
		for _, metric := range family.GetMetric() {
			require.True(t, labels[signature(metric)], "%s lost producer labels %s", family.GetName(), signature(metric))
		}
	}
}

func TestOTLPHTTPProtobufUsesOnlyApprovedContentAndSeparateHeaders(t *testing.T) {
	var mu sync.Mutex
	var traces []*tracev1.ExportTraceServiceRequest
	var metrics []*metricsv1.ExportMetricsServiceRequest
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/v1/traces":
			if r.Header.Get("Authorization") != "Bearer trace-secret" {
				w.WriteHeader(401)
				return
			}
			value := new(tracev1.ExportTraceServiceRequest)
			if proto.Unmarshal(raw, value) != nil {
				w.WriteHeader(400)
				return
			}
			traces = append(traces, value)
		case "/v1/metrics":
			if r.Header.Get("Authorization") != "Bearer metric-secret" {
				w.WriteHeader(401)
				return
			}
			value := new(metricsv1.ExportMetricsServiceRequest)
			if proto.Unmarshal(raw, value) != nil {
				w.WriteHeader(400)
				return
			}
			metrics = append(metrics, value)
		default:
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer collector.Close()
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "content=environment-content-canary")
	recorder := NewPrometheusMetrics()
	recorder.ObserveRecall(5, 2, "success")
	recorder.ObserveVerifierLatencyFor(context.Background(), "trace-secret", 1, "outcome-content-canary")
	recorder.ObserveEmbeddingLatencyFor(context.Background(), "safe-model", 1, "success")
	exports, err := NewOTLP(context.Background(), recorder, OTLPOptions{Tools: []string{"remember", "list_evidence"}, TraceEndpoint: collector.URL + "/v1/traces", MetricEndpoint: collector.URL + "/v1/metrics", TraceHeaders: map[string]string{"Authorization": "Bearer trace-secret"}, MetricHeaders: map[string]string{"Authorization": "Bearer metric-secret"}, Models: []string{"safe-model", "trace-secret"}, Protector: NewCredentialProtector("trace-secret", "metric-secret")})
	require.NoError(t, err)
	defer exports.Shutdown(context.Background())
	member, err := baggage.NewMember("content", "baggage-content-canary")
	require.NoError(t, err)
	bag, err := baggage.New(member)
	require.NoError(t, err)
	observer := NewMCPObserver([]string{"remember", "list_evidence"}, recorder, exports)
	var console bytes.Buffer
	logger := NewConsoleWithProtector(slog.LevelDebug, NewCredentialProtector(), &console)
	parent := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}, Remote: true})
	inbound := trace.ContextWithRemoteSpanContext(baggage.ContextWithBaggage(t.Context(), bag), parent)
	a, b := requestctx.Actor{TeamID: uuid.New(), OwnerID: uuid.New()}, requestctx.Actor{TeamID: uuid.New(), OwnerID: uuid.New()}
	ctx, call := observer.Start(requestctx.WithActor(inbound, a), "remember", time.Now().Add(-time.Millisecond), logger.ContextSlog())
	StartMCPStage(ctx, "assessment").Finish(nil)
	StartMCPStage(ctx, "untrusted-tool-content-canary").Finish(nil)
	call.Finish(ctx, time.Now(), "success")
	ctx, call = observer.Start(requestctx.WithActor(inbound, b), "list_evidence", time.Now(), nil)
	StartMCPStage(ctx, "page_read").Finish(context.DeadlineExceeded)
	call.Finish(ctx, time.Now(), "exception-content-canary")
	_, unknown := observer.Start(t.Context(), "untrusted-tool-content-canary", time.Now(), nil)
	require.Nil(t, unknown)
	recorder.ObserveRememberPhase("assessment", "success", time.Second)
	recorder.ObserveReadStage(ReadOperationEvidenceRecall, ReadStageFusion, ReadOutcomeSuccess, time.Millisecond, 1)
	require.NoError(t, exports.ForceFlush(context.Background()))
	mu.Lock()
	defer mu.Unlock()
	require.NotEmpty(t, traces)
	require.NotEmpty(t, metrics)
	for _, values := range [][]proto.Message{{traces[0]}, {metrics[0]}} {
		for _, value := range values {
			raw := protojson.Format(value)
			for _, canary := range []string{"trace-secret", "metric-secret", "content-canary", "untrusted-tool", "exception-content"} {
				require.NotContains(t, raw, canary)
			}
			require.Contains(t, raw, "dense-mem")
		}
	}
	w := httptest.NewRecorder()
	recorder.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, v := range []string{a.TeamID.String(), a.OwnerID.String(), b.TeamID.String(), b.OwnerID.String(), "untrusted-tool-content-canary"} {
		require.NotContains(t, w.Body.String(), v)
		require.NotContains(t, protojson.Format(traces[0]), v)
		require.NotContains(t, protojson.Format(metrics[0]), v)
	}
	spans := traces[0].ResourceSpans[0].ScopeSpans[0].Spans
	require.Len(t, spans, 4)
	require.Equal(t, "mcp.remember", spans[0].Name)
	require.Contains(t, console.String(), hex.EncodeToString(spans[0].TraceId))
	require.Equal(t, "mcp.list_evidence", spans[2].Name)
	require.Equal(t, "mcp.stage.page_read", spans[3].Name)
	require.NotEqual(t, spans[0].TraceId, spans[2].TraceId)
	for _, i := range []int{0, 2} {
		root, child := spans[i], spans[i+1]
		require.Empty(t, root.ParentSpanId)
		require.NotEqual(t, parent.TraceID().String(), hex.EncodeToString(root.TraceId))
		require.Equal(t, root.SpanId, child.ParentSpanId)
		require.Equal(t, root.TraceId, child.TraceId)
		require.LessOrEqual(t, root.StartTimeUnixNano, child.StartTimeUnixNano)
		require.LessOrEqual(t, child.EndTimeUnixNano, root.EndTimeUnixNano)
	}
	require.Zero(t, exports.Health().PendingSpans)
	labels := map[string]map[string]bool{}
	for _, rm := range metrics[0].ResourceMetrics {
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				for _, point := range m.GetHistogram().GetDataPoints() {
					for _, a := range point.Attributes {
						if labels[m.Name] == nil {
							labels[m.Name] = map[string]bool{}
						}
						labels[m.Name][a.Key+"="+a.Value.GetStringValue()] = true
					}
				}
			}
		}
	}
	require.True(t, labels["densemem_mcp_tool_duration_seconds"]["tool=list_evidence"])
	require.True(t, labels["densemem_mcp_stage_duration_seconds"]["stage=page_read"])
	require.True(t, labels["densemem_read_stage_duration_seconds"]["stage=fusion"])
	require.True(t, labels["densemem_remember_phase_duration_seconds"]["phase=assessment"])
	require.False(t, exports.Health().Traces.Degraded)
	require.False(t, exports.Health().Metrics.Degraded)
}

func TestOTLPSlowAndUnavailableCollectorKeepsAdmissionBounded(t *testing.T) {
	release := make(chan struct{})
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	exports, err := NewOTLP(context.Background(), NewPrometheusMetrics(), OTLPOptions{TraceEndpoint: collector.URL + "/v1/traces"})
	require.NoError(t, err)
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	defer collector.Close()
	defer exports.Shutdown(context.Background())
	defer closeRelease()
	started := time.Now()
	for i := 0; i < 10000; i++ {
		start := time.Now()
		exports.exportCall("recall_memory", "success", start, start, []mcpInterval{{Stage: "join", Outcome: "success", start: start, end: start}}, 0)
	}
	require.Less(t, time.Since(started), 2*time.Second)
	health := exports.Health()
	require.LessOrEqual(t, health.PendingSpans, int64(2048))
	require.Positive(t, health.DroppedSpans)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	require.Error(t, exports.ForceFlush(ctx))
	closeRelease()
	require.NoError(t, exports.ForceFlush(context.Background()))
	require.Positive(t, exports.Health().Traces.Failures)
	require.True(t, exports.Health().Traces.Degraded)
	require.Zero(t, exports.Health().PendingSpans)
}

func TestOTLPCollectionFailureReportsHealthAndLogsOnlyTransitions(t *testing.T) {
	var output bytes.Buffer
	health := exportHealthState{enabled: true, kind: "metrics", logger: NewConsoleWithHandler(slog.NewJSONHandler(&output, nil))}
	registry := prometheus.NewRegistry()
	gauge := prometheus.NewGauge(prometheus.GaugeOpts{Name: "densemem_recall_requests_total"})
	registry.MustRegister(gauge)
	gatherer := exportGatherer{source: registry, health: &health}
	for i := 0; i < 2; i++ {
		_, err := gatherer.Gather()
		require.ErrorContains(t, err, "metric type is unsupported")
	}
	require.True(t, health.snapshot().Degraded)
	require.Equal(t, uint64(2), health.snapshot().CollectionFailures)
	require.Equal(t, 1, bytes.Count(output.Bytes(), []byte("optional OTLP export degraded")))
	require.True(t, registry.Unregister(gauge))
	counter := prometheus.NewCounter(prometheus.CounterOpts{Name: "densemem_recall_requests_total"})
	registry.MustRegister(counter)
	_, err := gatherer.Gather()
	require.NoError(t, err)
	require.False(t, health.snapshot().Degraded)
	require.Equal(t, 1, bytes.Count(output.Bytes(), []byte("optional OTLP export recovered")))
	gatherer.source = prometheus.Gatherers{registry, registry}
	_, err = gatherer.Gather()
	require.ErrorContains(t, err, "metric collection failed")
	require.True(t, health.snapshot().Degraded)
	require.Equal(t, uint64(3), health.snapshot().CollectionFailures)
	require.NotContains(t, output.String(), "collected before")
}

func TestOTLPRejectsHealthRegistrationCollision(t *testing.T) {
	metrics := NewPrometheusMetrics()
	metrics.registry.MustRegister(prometheus.NewGauge(prometheus.GaugeOpts{Name: "densemem_otlp_pending_spans"}))
	exports, err := NewOTLP(context.Background(), metrics, OTLPOptions{})
	require.Nil(t, exports)
	require.ErrorContains(t, err, "local health registration failed")
}

func TestMCPStageTimingConcurrentDetailLimit(t *testing.T) {
	for _, n := range []int{64, 65} {
		var console bytes.Buffer
		logger := NewConsoleWithProtector(slog.LevelDebug, NewCredentialProtector("configured-canary"), &console)
		metrics := NewPrometheusMetrics()
		observer := NewMCPObserver([]string{"recall_memory"}, metrics, nil)
		ctx, call := observer.Start(WithAuthenticationSecrets(t.Context(), "request-canary"), "recall_memory", time.Now(), logger.ContextSlog())
		var wg sync.WaitGroup
		for range n {
			wg.Go(func() { StartMCPStage(ctx, "provider_wait").Finish(context.Canceled) })
		}
		wg.Wait()
		StartMCPStage(ctx, "configured-canary").Finish(nil)
		call.Finish(ctx, time.Now(), "cancelled")
		var event struct {
			Intervals []mcpInterval `json:"intervals"`
			Omitted   int           `json:"omitted"`
			Elapsed   int64         `json:"elapsed_us"`
		}
		require.NoError(t, json.Unmarshal(console.Bytes(), &event))
		require.Len(t, event.Intervals, 64)
		require.Equal(t, n-64, event.Omitted)
		for _, item := range event.Intervals {
			require.Equal(t, "provider_wait", item.Stage)
			require.Equal(t, "cancellation", item.Outcome)
			require.GreaterOrEqual(t, item.Offset, int64(0))
			require.LessOrEqual(t, item.Offset+item.Duration, event.Elapsed)
		}
		w := httptest.NewRecorder()
		metrics.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		require.Contains(t, w.Body.String(), `densemem_mcp_stage_duration_seconds_count{outcome="cancellation",stage="provider_wait",tool="recall_memory"} `+strconv.Itoa(n)+"\n")
		require.Contains(t, w.Body.String(), `densemem_mcp_tool_duration_seconds_count{outcome="cancelled",tool="recall_memory"} 1`+"\n")
		require.NotContains(t, w.Body.String()+console.String(), "canary")
	}
}

func TestMCPStageTimingWithoutExporters(t *testing.T) {
	for _, level := range []slog.Level{LevelTrace, slog.LevelDebug, slog.LevelInfo} {
		var console bytes.Buffer
		logger := NewConsoleWithProtector(level, NewCredentialProtector(), &console)
		sink := &recordingLogSink{}
		require.NoError(t, logger.AttachSink(sink))
		observer := NewMCPObserver([]string{"recall_memory"}, nil, nil)
		ctx, call := observer.Start(t.Context(), "recall_memory", time.Now(), logger.ContextSlog())
		ctx, timings := WithReadTimings(ctx)
		_, read := StartReadStage(ctx, ReadOperationEvidenceRecall, ReadStageFusion)
		StartMCPStage(ctx, "join").Finish(nil)
		read.Finish(nil, 2)
		call.Finish(ctx, time.Now(), "success")
		require.Len(t, timings.Durations(), 1)
		require.Empty(t, sink.records)
		if level == slog.LevelInfo {
			require.Nil(t, call)
			require.Empty(t, console.String())
			continue
		}
		require.Contains(t, console.String(), "mcp_tool_timing")
		require.Contains(t, console.String(), "evidence_recall.fusion")
		require.Contains(t, console.String(), `"stage":"join"`)
		require.Equal(t, level == LevelTrace, strings.Contains(console.String(), "mcp_stage_started"))
		require.NotContains(t, console.String(), "trace_id")
	}
}

func TestMCPStageTimingOTLPScarceCapacityAndShutdown(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	var mu sync.Mutex
	var batches []*tracev1.ExportTraceServiceRequest
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		batch := new(tracev1.ExportTraceServiceRequest)
		if err != nil || proto.Unmarshal(body, batch) != nil {
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		batches = append(batches, batch)
		mu.Unlock()
		<-release
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer collector.Close()
	exports, err := NewOTLP(t.Context(), NewPrometheusMetrics(), OTLPOptions{TraceEndpoint: collector.URL + "/v1/traces"})
	require.NoError(t, err)
	defer unblock()
	now := time.Now()
	for range OTLPSpanQueueSize - 1 {
		exports.exportCall("remember", "success", now, now, nil, 0)
	}
	observer := NewMCPObserver([]string{"recall_memory"}, nil, exports)
	ctx, call := observer.Start(t.Context(), "recall_memory", time.Now(), nil)
	StartMCPStage(ctx, "join").Finish(nil)
	StartMCPStage(ctx, "lexical").Finish(nil)
	call.Finish(ctx, time.Now(), "success")
	health := exports.Health()
	unblock()
	require.NoError(t, exports.Shutdown(t.Context()))
	require.EqualValues(t, OTLPSpanQueueSize, health.PendingSpans)
	require.EqualValues(t, 2, health.DroppedSpans)
	require.Zero(t, exports.Health().PendingSpans)
	require.Empty(t, exports.exportCall("remember", "success", now, now, nil, 0))
	require.Zero(t, exports.Health().PendingSpans)
	mu.Lock()
	defer mu.Unlock()
	count, roots := 0, 0
	for _, batch := range batches {
		for _, rs := range batch.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				for _, span := range ss.Spans {
					count++
					require.Empty(t, span.ParentSpanId)
					if span.Name == "mcp.recall_memory" {
						roots++
						var omitted int64
						for _, attr := range span.Attributes {
							if attr.Key == "omitted" {
								omitted = attr.Value.GetIntValue()
							}
						}
						require.EqualValues(t, 2, omitted)
					}
				}
			}
		}
	}
	require.Equal(t, OTLPSpanQueueSize, count)
	require.Equal(t, 1, roots)
}
