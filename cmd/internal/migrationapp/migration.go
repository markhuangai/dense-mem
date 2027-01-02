package migrationapp

import (
	"context"
	"database/sql"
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

	ctx, cancel := WithTimeout(parent, timeout)
	defer cancel()

	startedAt := time.Now()
	logInfo(ctx, logger,
		"running postgres migrations",
		"direction", direction,
		"timeout_seconds", int64(timeout/time.Second),
	)

	stop := func() {}
	if direction == "up" {
		var progress *postgres.MigrationProgress
		ctx, progress = postgres.ObserveMigration(ctx)
		done, stopped := make(chan struct{}), make(chan struct{})
		go reportHeartbeat(ctx, done, stopped, logger, interval, progress)
		stop = sync.OnceFunc(func() {
			close(done)
			<-stopped
		})
		defer stop()
	}

	err = migrate(ctx, db)
	stop()
	if err != nil {
		return err
	}

	logInfo(ctx, logger,
		"postgres migrations completed",
		"direction", direction,
		"elapsed_seconds", int64(time.Since(startedAt)/time.Second),
	)
	return nil
}

func reportHeartbeat(ctx context.Context, stop <-chan struct{}, stopped chan<- struct{}, logger infoLogger, interval time.Duration, progress *postgres.MigrationProgress) {
	defer close(stopped)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			logInfo(context.WithoutCancel(ctx), logger, "postgres_v3_migration_cancellation_requested", progress.Attributes()...)
			return
		case <-ticker.C:
			logInfo(context.WithoutCancel(ctx), logger, "postgres_v3_migration_heartbeat", progress.Attributes()...)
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
