package migrationapp

import (
	"context"

	"github.com/markhuangai/dense-mem/internal/storage/postgres"
	"gorm.io/gorm"
)

// RunPrivateMemoryMigration verifies the optional preflight fingerprint before v3 entry.
func RunPrivateMemoryMigration(ctx context.Context, db *gorm.DB, expectedFingerprint string, logger infoLogger) error {
	migrator, err := postgres.NewMigrator(db)
	if err != nil {
		return err
	}
	return migrator.WithPrivateFingerprint(expectedFingerprint).WithLogger(logger).RunUp(ctx)
}
