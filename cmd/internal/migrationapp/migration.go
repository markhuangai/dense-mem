package migrationapp

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	accesspg "github.com/markhuangai/dense-mem/internal/access/postgres"
	privacypg "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres"
	"gorm.io/gorm"
)

const HeartbeatInterval = 10 * time.Second

type infoLogger interface {
	Info(msg string, args ...any)
	Error(msg string, args ...any)
}

type migrationFunc func(context.Context, *gorm.DB) error

// WithTimeout leaves migrations without an added deadline when timeout is zero, while retaining parent cancellation.
func WithTimeout(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout == 0 {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, timeout)
}

func newInstaller(db *gorm.DB) (*postgres.Migrator, error) {
	m, err := postgres.NewMigrator(db)
	if err != nil {
		return nil, err
	}
	memory := privacypg.NewPrivateMemoryRepository(db, postgres.NewRLS())
	return m.WithUpgradePurger(func(ctx context.Context, sqlTx *sql.Tx, team, deletion uuid.UUID, origin string) error {
		tx := db.Session(&gorm.Session{NewDB: true, Context: ctx, SkipDefaultTransaction: true})
		tx.Statement.ConnPool = sqlTx
		return accesspg.PurgeDeletedTeamTx(ctx, tx, memory, team, deletion, origin)
	}), nil
}

func RunUp(parent context.Context, db *gorm.DB, timeout time.Duration, logger infoLogger) error {
	return run(parent, db, timeout, "up", logger, func(ctx context.Context, db *gorm.DB) error {
		m, err := newInstaller(db)
		if err != nil {
			return err
		}
		return m.WithLogger(logger).RunUp(ctx)
	})
}

func reportOperationLogPartitionMigration(ctx context.Context, logger infoLogger, s postgres.OperationLogPartitionMigrationSummary) {
	event := "operation_log_partition_migration_" + s.Phase
	attrs := []any{
		"event", event, "state", s.State, "cutoff_ts", s.Cutoff, "max_bytes", s.MaxBytes,
		"copied_rows", s.CopiedRows, "partitions_created", s.PartitionsCreated, "duration_ms", s.Elapsed.Milliseconds(),
		"budget_omitted_rows", s.BudgetOmitted, "age_omitted_rows", s.RetentionOmitted,
	}
	if s.State == "already_partitioned" {
		attrs = append(attrs, "legacy_bytes", nil, "reclaimed_bytes", nil)
	} else {
		attrs = append(attrs, "legacy_bytes", s.LegacyBytes, "reclaimed_bytes", s.ReclaimedBytes)
	}
	if s.State == "already_partitioned" && s.Phase != "completed" {
		attrs = append(attrs, "retained_bytes", nil, "overage_bytes", nil)
	} else {
		attrs = append(attrs, "retained_bytes", s.RetainedBytes, "overage_bytes", max(0, s.RetainedBytes-s.MaxBytes))
	}
	if progress := postgres.MigrationProgressFromContext(ctx); progress != nil {
		attrs = append(attrs, "migration_execution_id", progress.Snapshot().ExecutionID)
	}
	if s.Err != nil {
		logError(context.WithoutCancel(ctx), logger, event, append(attrs, "error", s.Err, "recovery_action", "verify_backup_and_quiescence_then_resume")...)
		return
	}
	logInfo(ctx, logger, event, attrs...)
}

func RunMigrationControlRetirement(parent context.Context, db *gorm.DB, timeout time.Duration, logger infoLogger) error {
	return run(parent, db, timeout, "migration-control-retirement", logger, func(ctx context.Context, db *gorm.DB) error {
		m, err := newInstaller(db)
		if err != nil {
			return err
		}
		return m.WithLogger(logger).RunMigrationControlRetirement(ctx)
	})
}

func RunDown(parent context.Context, db *gorm.DB, timeout time.Duration, logger infoLogger) error {
	return run(parent, db, timeout, "down", logger, func(ctx context.Context, db *gorm.DB) error {
		m, err := newInstaller(db)
		if err != nil {
			return err
		}
		return m.WithLogger(logger).RunDown(ctx)
	})
}

func run(parent context.Context, db *gorm.DB, timeout time.Duration, direction string, logger infoLogger, migrate migrationFunc) (err error) {
	return runWithInterval(parent, db, timeout, direction, logger, HeartbeatInterval, migrate)
}

func runWithInterval(parent context.Context, db *gorm.DB, timeout time.Duration, direction string, logger infoLogger, interval time.Duration, migrate migrationFunc) (err error) {
	if timeout < 0 {
		return fmt.Errorf("migration timeout must not be negative")
	}
	if interval <= 0 {
		return fmt.Errorf("migration heartbeat interval must be greater than zero")
	}
	if logger == nil {
		return fmt.Errorf("migration logger is required")
	}

	ctx, cancel := WithTimeout(withProgressSlot(parent), timeout)
	defer cancel()

	var execution *postgres.MigrationProgress
	if direction == "up" {
		ctx, execution = postgres.ObserveMigration(ctx, func(s postgres.MigrationSnapshot) {
			logInfo(ctx, logger, "evidence_only_migration_progress", progressAttrs(s)...)
		})
		detach := attachProgress(ctx, execution)
		defer detach()
	}
	startedAt := time.Now()
	logInfo(ctx, logger,
		"running postgres migrations",
		"direction", direction,
		"timeout_seconds", int64(timeout/time.Second),
	)

	stopHeartbeat := make(chan struct{})
	heartbeatStopped := make(chan struct{})
	var sqlDB *sql.DB
	if db != nil {
		sqlDB, _ = db.DB()
	}
	go reportHeartbeat(ctx, stopHeartbeat, heartbeatStopped, logger, interval, sqlDB)

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			close(stopHeartbeat)
			<-heartbeatStopped
		})
	}
	defer stop()

	err = migrate(ctx, db)
	stop()
	if err != nil {
		var bounded *postgres.MigrationFailure
		if execution != nil && execution.Snapshot().BackendPID > 0 && !errors.As(err, &bounded) {
			reason := postgres.MigrationFailureReason(err)
			logError(context.WithoutCancel(ctx), logger, "postgres migrations failed", append(progressAttrs(execution.Snapshot()), "error", reason, "transaction_outcome", "not_started")...)
			err = &postgres.MigrationFailure{Cause: err, Reason: reason}
		}
		return err
	}

	logInfo(ctx, logger,
		"postgres migrations completed",
		"direction", direction,
		"elapsed_seconds", int64(time.Since(startedAt)/time.Second),
	)
	return nil
}

func reportHeartbeat(ctx context.Context, stop <-chan struct{}, stopped chan<- struct{}, logger infoLogger, interval time.Duration, db *sql.DB) {
	defer close(stopped)

	samples := time.NewTicker(time.Second)
	defer samples.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			slot, _ := ctx.Value(progressSlotKey{}).(*progressSlot)
			if slot != nil {
				slot.mu.Lock()
				if slot.current != nil {
					logInfo(context.WithoutCancel(ctx), logger, "evidence_only_migration_cancellation_requested", progressAttrs(slot.current.Snapshot())...)
				}
				slot.mu.Unlock()
			}
			return
		case <-samples.C:
			heartbeatProgress(ctx, logger, db, true)
		case <-ticker.C:
			select {
			case <-stop:
				return
			default:
			}
			heartbeatProgress(ctx, logger, db, false)
		}
	}
}

func logInfo(ctx context.Context, logger infoLogger, message string, args ...any) {
	if contextual, ok := logger.(interface {
		InfoContext(context.Context, string, ...any)
	}); ok {
		contextual.InfoContext(ctx, message, args...)
		return
	}
	logger.Info(message, args...)
}

func logError(ctx context.Context, logger infoLogger, message string, args ...any) {
	if contextual, ok := logger.(interface {
		ErrorContext(context.Context, string, ...any)
	}); ok {
		contextual.ErrorContext(ctx, message, args...)
		return
	}
	logger.Error(message, args...)
}
