package observability

import (
	"strings"
	"testing"
	"time"
)

func TestEquivalenceMaintenanceMetricsSeedBoundedLabels(t *testing.T) {
	metrics := NewPrometheusMetrics()
	body := scrapePrometheusMetrics(t, metrics)
	for _, want := range []string{
		`densemem_equivalence_maintenance_batches_total{outcome="ok",stage="equivalence"} 0`,
		`densemem_equivalence_maintenance_batches_total{outcome="failed",stage="equivalence"} 0`,
		`densemem_equivalence_maintenance_batches_total{outcome="interrupted",stage="equivalence"} 0`,
		`densemem_equivalence_maintenance_slow_lock_wait_seconds_count{lock="batch_fence"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("scraped metrics missing seeded series %q\n%s", want, body)
		}
	}
}

func TestEquivalenceMaintenanceMetricsRecordBatchesAndSlowLockWaits(t *testing.T) {
	metrics := NewPrometheusMetrics()
	RecordEquivalenceMaintenanceBatch(metrics, "equivalence", EquivalenceMaintenanceBatchFailed)
	RecordEquivalenceMaintenanceBatch(metrics, "provider supplied stage", "provider supplied outcome")
	RecordEquivalenceMaintenanceSlowLockWait(metrics, "team", 1500*time.Millisecond)
	RecordEquivalenceMaintenanceSlowLockWait(metrics, "arbitrary lock name", 12*time.Second)
	RecordEquivalenceMaintenanceSlowLockWait(metrics, "team", -time.Second)

	body := scrapePrometheusMetrics(t, metrics)
	for _, want := range []string{
		`densemem_equivalence_maintenance_batches_total{outcome="failed",stage="equivalence"} 1`,
		`densemem_equivalence_maintenance_batches_total{outcome="unknown",stage="unknown"} 1`,
		`densemem_equivalence_maintenance_slow_lock_wait_seconds_count{lock="team"} 1`,
		`densemem_equivalence_maintenance_slow_lock_wait_seconds_bucket{lock="team",le="2"} 1`,
		`densemem_equivalence_maintenance_slow_lock_wait_seconds_bucket{lock="team",le="1"} 0`,
		`densemem_equivalence_maintenance_slow_lock_wait_seconds_count{lock="unknown"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("scraped metrics missing %q\n%s", want, body)
		}
	}
	for _, leaked := range []string{"provider supplied", "arbitrary lock name"} {
		if strings.Contains(body, leaked) {
			t.Fatalf("Equivalence maintenance metric leaked an unbounded label %q", leaked)
		}
	}

	RecordEquivalenceMaintenanceBatch(NoopDiscoverabilityMetrics(), "equivalence", EquivalenceMaintenanceBatchOK)
	RecordEquivalenceMaintenanceSlowLockWait(NoopDiscoverabilityMetrics(), "team", time.Second)
	RecordEquivalenceMaintenanceBatch(nil, "equivalence", EquivalenceMaintenanceBatchOK)
	RecordEquivalenceMaintenanceSlowLockWait(nil, "team", time.Second)
}
