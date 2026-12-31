//go:build integration

package migrationapp

import (
	"context"
	"time"

	"github.com/markhuangai/dense-mem/internal/storage/postgres"
	"gorm.io/gorm"
)

func runLegacyUp(parent context.Context, db *gorm.DB, timeout time.Duration, logger infoLogger) error {
	return run(parent, db, timeout, "up", logger, func(ctx context.Context, db *gorm.DB) error {
		migrator, err := postgres.NewLegacyMigrator(db)
		if err != nil {
			return err
		}
		if _, err := migrator.CheckUpgradeFloor(ctx); err != nil {
			return err
		}
		ctx = postgres.WithTopicMaintenanceCleanupObserver(ctx, func(summary postgres.TopicMaintenanceCleanupSummary) {
			reportTopicMaintenanceCleanup(ctx, logger, summary)
		})
		return migrateFeatureStorage(ctx, migrator, logger)
	})
}

func runLegacyDown(parent context.Context, db *gorm.DB, timeout time.Duration, logger infoLogger) error {
	return run(parent, db, timeout, "down", logger, func(ctx context.Context, db *gorm.DB) error {
		migrator, err := postgres.NewLegacyMigrator(db)
		if err != nil {
			return err
		}
		return migrator.RunDown(ctx)
	})
}
