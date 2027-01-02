package observability

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Equivalence maintenance batch outcomes. Interrupted batches stopped because
// maintenance was paused, disabled, out of window, or shut down.
const (
	EquivalenceMaintenanceBatchOK          = "ok"
	EquivalenceMaintenanceBatchFailed      = "failed"
	EquivalenceMaintenanceBatchInterrupted = "interrupted"
)

var (
	equivalenceMaintenanceStages   = []string{"equivalence"}
	equivalenceMaintenanceOutcomes = []string{EquivalenceMaintenanceBatchOK, EquivalenceMaintenanceBatchFailed, EquivalenceMaintenanceBatchInterrupted}
	equivalenceMaintenanceLocks    = []string{"state", "run", "team", "catalog", "batch_fence"}
)

// EquivalenceMaintenanceMetrics is the optional Equivalence maintenance metric surface.
type EquivalenceMaintenanceMetrics interface {
	ObserveEquivalenceMaintenanceBatch(stage, outcome string)
	ObserveEquivalenceMaintenanceSlowLockWait(lock string, wait time.Duration)
}

type equivalenceMaintenancePrometheusMetrics struct {
	batches       *prometheus.CounterVec
	slowLockWaits *prometheus.HistogramVec
}

func newEquivalenceMaintenancePrometheusMetrics() *equivalenceMaintenancePrometheusMetrics {
	m := &equivalenceMaintenancePrometheusMetrics{
		batches: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "densemem_equivalence_maintenance_batches_total",
			Help: "Equivalence maintenance batches by stage and outcome.",
		}, []string{"stage", "outcome"}),
		slowLockWaits: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "densemem_equivalence_maintenance_slow_lock_wait_seconds",
			Help:    "Equivalence maintenance lock waits of at least one second, by lock.",
			Buckets: []float64{1, 2, 5, 10, 30, 60, 120, 300},
		}, []string{"lock"}),
	}
	for _, stage := range append(append([]string(nil), equivalenceMaintenanceStages...), unknownMetricLabel) {
		for _, outcome := range equivalenceMaintenanceOutcomes {
			m.batches.WithLabelValues(stage, outcome)
		}
	}
	for _, lock := range append(append([]string(nil), equivalenceMaintenanceLocks...), unknownMetricLabel) {
		m.slowLockWaits.WithLabelValues(lock)
	}
	return m
}

func (m *equivalenceMaintenancePrometheusMetrics) collectors() []prometheus.Collector {
	if m == nil {
		return nil
	}
	return []prometheus.Collector{m.batches, m.slowLockWaits}
}

func (m *PrometheusMetrics) ObserveEquivalenceMaintenanceBatch(stage, outcome string) {
	if m == nil || m.equivalenceMaintenance == nil {
		return
	}
	m.equivalenceMaintenance.batches.WithLabelValues(
		boundedMetricLabel(stage, equivalenceMaintenanceStages),
		boundedMetricLabel(outcome, equivalenceMaintenanceOutcomes),
	).Inc()
}

func (m *PrometheusMetrics) ObserveEquivalenceMaintenanceSlowLockWait(lock string, wait time.Duration) {
	if m == nil || m.equivalenceMaintenance == nil || wait < 0 {
		return
	}
	m.equivalenceMaintenance.slowLockWaits.WithLabelValues(boundedMetricLabel(lock, equivalenceMaintenanceLocks)).Observe(wait.Seconds())
}

// RecordEquivalenceMaintenanceBatch records one batch outcome when the configured
// metrics backend supports Equivalence maintenance metrics.
func RecordEquivalenceMaintenanceBatch(metrics DiscoverabilityMetrics, stage, outcome string) {
	if recorder, ok := metrics.(EquivalenceMaintenanceMetrics); ok {
		recorder.ObserveEquivalenceMaintenanceBatch(stage, outcome)
	}
}

// RecordEquivalenceMaintenanceSlowLockWait records one reported lock wait when the
// configured metrics backend supports Equivalence maintenance metrics.
func RecordEquivalenceMaintenanceSlowLockWait(metrics DiscoverabilityMetrics, lock string, wait time.Duration) {
	if recorder, ok := metrics.(EquivalenceMaintenanceMetrics); ok {
		recorder.ObserveEquivalenceMaintenanceSlowLockWait(lock, wait)
	}
}
