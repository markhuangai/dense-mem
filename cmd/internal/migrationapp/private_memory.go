package migrationapp

import (
	"context"

	"gorm.io/gorm"
)

// RunPrivateMemoryMigration verifies the optional preflight fingerprint before v3 entry.
func RunPrivateMemoryMigration(ctx context.Context, db *gorm.DB, expectedFingerprint string, logger infoLogger) error {
	migrator, err := newInstaller(db)
	if err != nil {
		return err
	}
	return migrator.WithPrivateFingerprint(expectedFingerprint).WithLogger(logger).RunUp(ctx)
}
