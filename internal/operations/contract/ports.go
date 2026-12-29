// Package contract defines the narrow ports owned by the operations capability.
package contract

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/markhuangai/dense-mem/internal/domain"
)

// OperationLogRepository persists structured operation logs.
type OperationLogRepository interface {
	AppendBatch(context.Context, []domain.OperationLog) error
	List(context.Context, domain.OperationLogFilter) (*domain.OperationLogPage, error)
	PruneBefore(context.Context, time.Time) (int64, error)
	ProbeOperationLogSink(context.Context) error
}

func NormalizeOperationLogFilter(filter domain.OperationLogFilter) domain.OperationLogFilter {
	if filter.Limit <= 0 {
		filter.Limit = 100
	}
	if filter.Limit > 500 {
		filter.Limit = 500
	}
	if filter.Offset < 0 {
		filter.Offset = 0
	}
	filter.Sort = strings.ToLower(strings.TrimSpace(filter.Sort))
	if filter.Sort != "severity" {
		filter.Sort = "timestamp"
	}
	filter.Direction = strings.ToLower(strings.TrimSpace(filter.Direction))
	if filter.Direction != "asc" {
		filter.Direction = "desc"
	}
	filter.Severity = strings.ToUpper(strings.TrimSpace(filter.Severity))
	filter.Event = strings.TrimSpace(filter.Event)
	filter.Message = strings.TrimSpace(filter.Message)
	filter.CorrelationID = strings.TrimSpace(filter.CorrelationID)
	filter.InvocationID = strings.TrimSpace(filter.InvocationID)
	filter.RequestHash = strings.TrimSpace(filter.RequestHash)
	filter.AttemptID = strings.TrimSpace(filter.AttemptID)
	filter.Classification = strings.TrimSpace(filter.Classification)
	filter.ReferenceType = strings.TrimSpace(filter.ReferenceType)
	filter.ReferenceID = strings.TrimSpace(filter.ReferenceID)
	if filter.From != nil {
		value := filter.From.UTC()
		filter.From = &value
	}
	if filter.To != nil {
		value := filter.To.UTC()
		filter.To = &value
	}
	return filter
}

func NormalizeOperationLogSeverity(severity string) string {
	severity = strings.ToUpper(strings.TrimSpace(severity))
	if severity == "" {
		return "INFO"
	}
	return severity
}

type OperationLogPartitionMaintainer interface {
	MaintainOperationLogPartitions(context.Context, int, int64) (OperationLogPartitionMaintenanceResult, error)
	MeasureOperationLogStorage(context.Context) (OperationLogStorageUsage, error)
}

type OperationLogStorageUsage struct {
	TotalBytes      int64
	ActiveDayBytes  int64
	DefaultBytes    int64
	DefaultNonempty bool
}

type OperationLogPartitionMaintenanceResult struct {
	OperationLogStorageUsage
	LockAcquired             bool
	RetentionPending         bool
	CreatedPartitions        int
	DroppedExpiredPartitions int
	DroppedBudgetPartitions  int
	PrunedDefaultRows        int64
	PrunedBoundaryRows       int64
	ReclaimedBytes           int64
	DefaultConflictDays      int
}

// UsageMetricsRepository persists bounded runtime usage aggregates.
type UsageMetricsRepository interface {
	UpsertBuckets(context.Context, uuid.UUID, []domain.UsageMetricBucket) error
	PruneBefore(context.Context, time.Time) error
	Snapshot(context.Context, domain.UsageMetricsFilter) (*domain.UsageMetricsSnapshot, error)
}

// OperationalTelemetryReader reads bounded system-wide aggregates from the
// canonical ledgers. It never returns tenant or profile identifiers.
type OperationalTelemetryReader interface {
	ReadOperationalTelemetry(context.Context) (OperationalTelemetrySnapshot, error)
}

type OperationalTelemetrySnapshot struct{ RememberAttempts []WindowedTelemetryCount }

type WindowedTelemetryCount struct {
	Window string
	Kind   string
	Count  float64
}

type NamedTelemetryCount struct {
	Kind  string
	Count float64
}

// TelemetryPricingReader provides the current operator-managed rate card.
// CachedTelemetryPricingRuntimeConfig must not perform a storage read because
// provider paths use it while recording usage.
type TelemetryPricingReader interface {
	TelemetryPricingRuntimeConfig(context.Context) (domain.TelemetryPricingRuntimeConfig, error)
	CachedTelemetryPricingRuntimeConfig() (domain.TelemetryPricingRuntimeConfig, bool)
}

// AuthorityReader reads the compatibility marker used by active boot.
type AuthorityReader interface {
	GetLatestMarker(context.Context) (*domain.CompatibilityMarker, error)
}
