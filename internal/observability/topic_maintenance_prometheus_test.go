package observability

import (
	"strings"
	"testing"
	"time"
)

func TestTopicMaintenanceMetricsSeedBoundedLabels(t *testing.T) {
	metrics := NewPrometheusMetrics()
	body := scrapePrometheusMetrics(t, metrics)
	for _, want := range []string{
		`densemem_topic_maintenance_batches_total{outcome="ok",stage="assignment"} 0`,
		`densemem_topic_maintenance_batches_total{outcome="failed",stage="community"} 0`,
		`densemem_topic_maintenance_batches_total{outcome="interrupted",stage="equivalence"} 0`,
		`densemem_topic_maintenance_slow_lock_wait_seconds_count{lock="batch_fence"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("scraped metrics missing seeded series %q\n%s", want, body)
		}
	}
}

func TestTopicMaintenanceMetricsRecordBatchesAndSlowLockWaits(t *testing.T) {
	metrics := NewPrometheusMetrics()
	RecordTopicMaintenanceBatch(metrics, "consolidation", TopicMaintenanceBatchFailed)
	RecordTopicMaintenanceBatch(metrics, "provider supplied stage", "provider supplied outcome")
	RecordTopicMaintenanceSlowLockWait(metrics, "team", 1500*time.Millisecond)
	RecordTopicMaintenanceSlowLockWait(metrics, "arbitrary lock name", 12*time.Second)
	RecordTopicMaintenanceSlowLockWait(metrics, "team", -time.Second)

	body := scrapePrometheusMetrics(t, metrics)
	for _, want := range []string{
		`densemem_topic_maintenance_batches_total{outcome="failed",stage="consolidation"} 1`,
		`densemem_topic_maintenance_batches_total{outcome="unknown",stage="unknown"} 1`,
		`densemem_topic_maintenance_slow_lock_wait_seconds_count{lock="team"} 1`,
		`densemem_topic_maintenance_slow_lock_wait_seconds_bucket{lock="team",le="2"} 1`,
		`densemem_topic_maintenance_slow_lock_wait_seconds_bucket{lock="team",le="1"} 0`,
		`densemem_topic_maintenance_slow_lock_wait_seconds_count{lock="unknown"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("scraped metrics missing %q\n%s", want, body)
		}
	}
	for _, leaked := range []string{"provider supplied", "arbitrary lock name"} {
		if strings.Contains(body, leaked) {
			t.Fatalf("Topic maintenance metric leaked an unbounded label %q", leaked)
		}
	}

	RecordTopicMaintenanceBatch(NoopDiscoverabilityMetrics(), "assignment", TopicMaintenanceBatchOK)
	RecordTopicMaintenanceSlowLockWait(NoopDiscoverabilityMetrics(), "team", time.Second)
	RecordTopicMaintenanceBatch(nil, "assignment", TopicMaintenanceBatchOK)
	RecordTopicMaintenanceSlowLockWait(nil, "team", time.Second)
}
