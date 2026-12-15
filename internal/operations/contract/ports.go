// Package contract defines the narrow ports owned by the operations capability.
package contract

import (
	"context"
	"errors"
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

type TelemetryQuerier interface {
	Instant(context.Context, string) (TelemetryScalar, error)
	Range(context.Context, string, time.Time, time.Time, time.Duration) ([]TelemetryPoint, error)
}

type TelemetryScalar struct {
	Value     float64
	Available bool
	Labels    map[string]string
}

type TelemetryPoint struct {
	Timestamp string  `json:"timestamp"`
	Value     float64 `json:"value"`
}

type TelemetryQueryError struct {
	Reason string
	Cause  error
}

func (err *TelemetryQueryError) Error() string {
	return "telemetry backend query failed"
}

func (err *TelemetryQueryError) Unwrap() error {
	if err == nil {
		return nil
	}
	return err.Cause
}

func TelemetryQueryFailureReason(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "context_canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "context_deadline_exceeded"
	}
	var queryErr *TelemetryQueryError
	if errors.As(err, &queryErr) && queryErr.Reason != "" {
		return queryErr.Reason
	}
	return "transport_failed"
}

func NormalizeTelemetryQueryTimeout(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return 5 * time.Second
	}
	return timeout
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
