package observability

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Topic maintenance batch outcomes. Interrupted batches stopped because
// maintenance was paused, disabled, out of window, or shut down.
const (
	TopicMaintenanceBatchOK          = "ok"
	TopicMaintenanceBatchFailed      = "failed"
	TopicMaintenanceBatchInterrupted = "interrupted"
)

var (
	topicMaintenanceStages   = []string{"assignment", "topic_embedding", "consolidation", "community", "equivalence"}
	topicMaintenanceOutcomes = []string{TopicMaintenanceBatchOK, TopicMaintenanceBatchFailed, TopicMaintenanceBatchInterrupted}
	topicMaintenanceLocks    = []string{"state", "run", "team", "catalog", "batch_fence"}
)

// TopicMaintenanceMetrics is the optional Topic maintenance metric surface.
type TopicMaintenanceMetrics interface {
	ObserveTopicMaintenanceBatch(stage, outcome string)
	ObserveTopicMaintenanceSlowLockWait(lock string, wait time.Duration)
}

type topicMaintenancePrometheusMetrics struct {
	batches       *prometheus.CounterVec
	slowLockWaits *prometheus.HistogramVec
}

func newTopicMaintenancePrometheusMetrics() *topicMaintenancePrometheusMetrics {
	m := &topicMaintenancePrometheusMetrics{
		batches: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "densemem_topic_maintenance_batches_total",
			Help: "Topic maintenance batches by stage and outcome.",
		}, []string{"stage", "outcome"}),
		slowLockWaits: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "densemem_topic_maintenance_slow_lock_wait_seconds",
			Help:    "Topic maintenance lock waits of at least one second, by lock.",
			Buckets: []float64{1, 2, 5, 10, 30, 60, 120, 300},
		}, []string{"lock"}),
	}
	for _, stage := range append(append([]string(nil), topicMaintenanceStages...), unknownMetricLabel) {
		for _, outcome := range topicMaintenanceOutcomes {
			m.batches.WithLabelValues(stage, outcome)
		}
	}
	for _, lock := range append(append([]string(nil), topicMaintenanceLocks...), unknownMetricLabel) {
		m.slowLockWaits.WithLabelValues(lock)
	}
	return m
}

func (m *topicMaintenancePrometheusMetrics) collectors() []prometheus.Collector {
	if m == nil {
		return nil
	}
	return []prometheus.Collector{m.batches, m.slowLockWaits}
}

func (m *PrometheusMetrics) ObserveTopicMaintenanceBatch(stage, outcome string) {
	if m == nil || m.topicMaintenance == nil {
		return
	}
	m.topicMaintenance.batches.WithLabelValues(
		boundedMetricLabel(stage, topicMaintenanceStages),
		boundedMetricLabel(outcome, topicMaintenanceOutcomes),
	).Inc()
}

func (m *PrometheusMetrics) ObserveTopicMaintenanceSlowLockWait(lock string, wait time.Duration) {
	if m == nil || m.topicMaintenance == nil || wait < 0 {
		return
	}
	m.topicMaintenance.slowLockWaits.WithLabelValues(boundedMetricLabel(lock, topicMaintenanceLocks)).Observe(wait.Seconds())
}

// RecordTopicMaintenanceBatch records one batch outcome when the configured
// metrics backend supports Topic maintenance metrics.
func RecordTopicMaintenanceBatch(metrics DiscoverabilityMetrics, stage, outcome string) {
	if recorder, ok := metrics.(TopicMaintenanceMetrics); ok {
		recorder.ObserveTopicMaintenanceBatch(stage, outcome)
	}
}

// RecordTopicMaintenanceSlowLockWait records one reported lock wait when the
// configured metrics backend supports Topic maintenance metrics.
func RecordTopicMaintenanceSlowLockWait(metrics DiscoverabilityMetrics, lock string, wait time.Duration) {
	if recorder, ok := metrics.(TopicMaintenanceMetrics); ok {
		recorder.ObserveTopicMaintenanceSlowLockWait(lock, wait)
	}
}
