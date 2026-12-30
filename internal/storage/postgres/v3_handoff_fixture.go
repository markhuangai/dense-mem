//go:build integration

package postgres

import (
	"context"
	"github.com/pressly/goose/v3/lock"
	"gorm.io/gorm"
)

// InstallHandoffIntegrityFixture replays the two original transactional steps so
// a prepared or released handoff can reach its old recovery checkpoint.
// The current installer must reject these handoffs before its first write.
func InstallHandoffIntegrityFixture(ctx context.Context, db *gorm.DB) error {
	pool, err := db.DB()
	if err != nil {
		return err
	}
	b, err := loadV3(MigrationsDir())
	if err != nil {
		return err
	}
	b.deletion = ""
	b.versions = b.versions[:2]
	b.event = &installation{}
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return err
	}
	provider, err := b.provider(pool, &admissionLock{SessionLocker: locker, b: b}, false)
	if err != nil {
		return err
	}
	for _, version := range b.versions {
		b.event.version = version
		if _, err = provider.ApplyVersion(ctx, version, true); err != nil {
			return err
		}
	}
	return nil
}
