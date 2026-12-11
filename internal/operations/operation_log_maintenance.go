package operations

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/markhuangai/dense-mem/internal/domain"
	operationscontract "github.com/markhuangai/dense-mem/internal/operations/contract"
)

const (
	operationLogBudgetInterval = time.Minute
	operationLogBudgetBatches  = 50
	operationLogBudgetReason   = "storage_budget_exceeded"
)

func (s *OperationLogServiceImpl) MaintainAtStartup(ctx context.Context) {
	if s == nil || s.repo == nil {
		return
	}
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	_ = s.maintainOperationLogs(ctx, "startup")
}

func (s *OperationLogServiceImpl) Prune(ctx context.Context) error {
	if s == nil || s.repo == nil {
		return nil
	}
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	return s.maintainOperationLogs(ctx, "hourly")
}

func (s *OperationLogServiceImpl) operationLogMaintenanceConfig(ctx context.Context) (domain.OperationLogRuntimeConfig, error) {
	if s.retention == nil {
		return domain.OperationLogRuntimeConfig{
			RetentionDays: domain.DefaultOperationLogRetentionDays,
			MaxMiB:        domain.DefaultOperationLogMaxMiB,
		}, nil
	}
	cfg, err := s.retention.OperationLogRuntimeConfig(ctx)
	if err != nil {
		return domain.OperationLogRuntimeConfig{}, fmt.Errorf("read operation log retention: %w", err)
	}
	if cfg.RetentionDays <= 0 {
		return cfg, errors.New("operation log retention must be positive")
	}
	if _, ok := s.repo.(operationscontract.OperationLogPartitionMaintainer); ok && cfg.MaxMiB <= 0 {
		return cfg, errors.New("operation log storage threshold must be positive")
	}
	return cfg, nil
}

func operationLogSQLState(err error) string {
	var state interface{ SQLState() string }
	if errors.As(err, &state) {
		return state.SQLState()
	}
	return ""
}

// maintainOperationLogs runs with flushMu held so scheduled and request-driven
// work share the same budget counters and never nest a repository transaction.
func (s *OperationLogServiceImpl) maintainOperationLogs(ctx context.Context, trigger string) (err error) {
	started := time.Now().UTC()
	ctx, cancel := context.WithTimeout(ctx, operationLogPersistTimeout)
	defer cancel()
	s.stateMu.RLock()
	logger := s.pruneLogger
	s.stateMu.RUnlock()
	cfg, configErr := s.operationLogMaintenanceConfig(ctx)
	cutoff := started.AddDate(0, 0, -cfg.RetentionDays)
	var result operationscontract.OperationLogPartitionMaintenanceResult
	deleted := int64(0)
	defer func() {
		if logger == nil {
			return
		}
		logCtx := sinkSuppressedLogContext(ctx)
		attrs := []any{"trigger", trigger, "retention_days", cfg.RetentionDays, "retention_available", configErr == nil,
			"max_bytes", cfg.MaxBytes(), "cutoff", cutoff, "deleted_rows", deleted, "duration_ms", time.Since(started).Milliseconds()}
		if err != nil {
			event := "operation_log_partition_maintain_failed"
			if trigger == "hourly" {
				event = "operation_log_prune_failed"
			}
			logger.ErrorContext(logCtx, event, append(attrs, "event", event, "db_sqlstate", operationLogSQLState(err), "error", err)...)
			return
		}
		s.stateMu.RLock()
		shedding := s.budgetShedding
		s.stateMu.RUnlock()
		logger.InfoContext(logCtx, "operation_log_prune_completed", append(attrs, "event", "operation_log_prune_completed",
			"lock_acquired", result.LockAcquired, "partitions_created", result.CreatedPartitions,
			"partitions_dropped_age", result.DroppedExpiredPartitions, "partitions_dropped_budget", result.DroppedBudgetPartitions,
			"pruned_boundary_rows", result.PrunedBoundaryRows, "pruned_default_rows", result.PrunedDefaultRows,
			"reclaimed_bytes", result.ReclaimedBytes, "total_bytes", result.TotalBytes, "active_day_bytes", result.ActiveDayBytes,
			"default_bytes", result.DefaultBytes, "default_conflict_days", result.DefaultConflictDays, "retention_pending", result.RetentionPending,
			"budget_shedding", shedding)...)
		if result.DefaultNonempty {
			logger.WarnContext(logCtx, "operation_log_default_partition_nonempty", "event", "operation_log_default_partition_nonempty",
				"default_bytes", result.DefaultBytes, "default_conflict_days", result.DefaultConflictDays, "pruned_default_rows", result.PrunedDefaultRows)
		}
	}()
	if configErr != nil {
		return configErr
	}
	if maintainer, ok := s.repo.(operationscontract.OperationLogPartitionMaintainer); ok {
		result, err = maintainer.MaintainOperationLogPartitions(ctx, cfg.RetentionDays, s.operationLogReclaimThreshold(cfg.MaxBytes()))
		if err != nil {
			return err
		}
		deleted = result.PrunedDefaultRows
		s.budgetChecked, s.budgetBatches = started, 0
		s.retentionPending = result.RetentionPending || !result.LockAcquired
		s.updateBudgetShedding(ctx, result.OperationLogStorageUsage, cfg.MaxBytes())
		return nil
	}
	deleted, err = s.repo.PruneBefore(ctx, cutoff)
	return err
}

func (s *OperationLogServiceImpl) afterOperationLogBatch(ctx context.Context) error {
	s.budgetBatches++
	s.checkOperationLogBudget(ctx)
	return s.flushBudgetMarker(ctx)
}

func (s *OperationLogServiceImpl) checkOperationLogBudget(ctx context.Context) {
	maintainer, ok := s.repo.(operationscontract.OperationLogPartitionMaintainer)
	if !ok || s.budgetMarker != nil {
		return
	}
	now := time.Now().UTC()
	if s.budgetChecked.IsZero() {
		s.budgetChecked = now
	}
	if s.budgetBatches < operationLogBudgetBatches && now.Sub(s.budgetChecked) < operationLogBudgetInterval {
		return
	}
	newDay := !now.Truncate(24 * time.Hour).Equal(s.budgetChecked.Truncate(24 * time.Hour))
	s.budgetChecked, s.budgetBatches = now, 0
	ctx, cancel := context.WithTimeout(ctx, operationLogPersistTimeout)
	defer cancel()
	cfg, err := s.operationLogMaintenanceConfig(ctx)
	var usage operationscontract.OperationLogStorageUsage
	if err == nil {
		usage, err = maintainer.MeasureOperationLogStorage(ctx)
	}
	if err != nil {
		s.stateMu.RLock()
		logger := s.pruneLogger
		s.stateMu.RUnlock()
		if logger != nil {
			logger.ErrorContext(sinkSuppressedLogContext(ctx), "operation_log_partition_maintain_failed",
				"event", "operation_log_partition_maintain_failed", "trigger", "budget_check", "phase", "measure",
				"retention_days", cfg.RetentionDays, "max_bytes", cfg.MaxBytes(), "error", err,
				"db_sqlstate", operationLogSQLState(err), "duration_ms", time.Since(now).Milliseconds())
		}
		return
	}
	if usage.TotalBytes >= s.operationLogReclaimThreshold(cfg.MaxBytes()) || newDay || s.retentionPending {
		if err := s.maintainOperationLogs(ctx, "budget_check"); err != nil {
			s.retentionPending = true
			s.updateBudgetShedding(ctx, usage, cfg.MaxBytes())
		}
		return
	}
	s.updateBudgetShedding(ctx, usage, cfg.MaxBytes())
}

func (s *OperationLogServiceImpl) operationLogReclaimThreshold(limit int64) int64 {
	s.stateMu.RLock()
	defer s.stateMu.RUnlock()
	if s.budgetShedding {
		// PostgreSQL reclaims through an exclusive limit, while recovery includes the target byte.
		return operationLogRecoveryBytes(limit) + 1
	}
	return limit
}

func operationLogRecoveryBytes(limit int64) int64 {
	return limit * 95 / 100
}

func (s *OperationLogServiceImpl) shedOperationLogs(count int) bool {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if !s.budgetShedding {
		return false
	}
	s.budgetDropped += int64(count)
	s.dropped += int64(count)
	return true
}

func (s *OperationLogServiceImpl) updateBudgetShedding(ctx context.Context, usage operationscontract.OperationLogStorageUsage, limit int64) {
	if s.budgetMarker != nil {
		return
	}
	now := time.Now().UTC()
	s.stateMu.Lock()
	event := "operation_log_storage_budget_exceeded"
	attrs := map[string]any{
		"reason": operationLogBudgetReason, "total_bytes": usage.TotalBytes, "active_day_bytes": usage.ActiveDayBytes,
		"default_bytes": usage.DefaultBytes, "max_bytes": limit, "dropped_total": s.dropped,
	}
	switch {
	case !s.budgetShedding && usage.TotalBytes >= limit:
		s.budgetShedding, s.budgetStarted = true, now
	case s.budgetShedding && usage.TotalBytes <= operationLogRecoveryBytes(limit):
		event = "operation_log_gap_recovered"
		attrs["dropped_events"] = s.budgetDropped
		attrs["shed_duration_ms"] = now.Sub(s.budgetStarted).Milliseconds()
		attrs["drop_episode_closed"] = true
		s.budgetShedding, s.budgetDropped = false, 0
	default:
		s.stateMu.Unlock()
		return
	}
	severity, rank := operationLogGapSeverity(s.minimumLevel)
	logger := s.pruneLogger
	s.stateMu.Unlock()
	attrs["event"] = event
	s.budgetMarker = &domain.OperationLog{
		ID: uuid.New(), Timestamp: now, Severity: severity, SeverityRank: rank, Message: event, Attrs: attrs,
	}
	if logger != nil {
		fields := make([]any, 0, 2*len(attrs))
		for key, value := range attrs {
			fields = append(fields, key, value)
		}
		logger.Log(sinkSuppressedLogContext(ctx), operationLogGapLogLevel(severity), event, fields...)
	}
}

func (s *OperationLogServiceImpl) flushBudgetMarker(ctx context.Context) error {
	if s.budgetMarker == nil {
		return nil
	}
	if err := s.persist(ctx, []domain.OperationLog{*s.budgetMarker}); err != nil {
		s.markFailure(err, 1, len(s.failed))
		return err
	}
	s.budgetMarker = nil
	s.markHealthy()
	return nil
}
