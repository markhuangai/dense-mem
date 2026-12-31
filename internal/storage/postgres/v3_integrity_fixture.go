//go:build integration

package postgres

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// StopAtIntegrityForTest interrupts the real installer after its second
// ordinary step. No shortened manifest or alternate production path is used.
func StopAtIntegrityForTest(t testing.TB, db *gorm.DB) {
	t.Helper()
	stopBeforeNextMigration(t, db, V3IntegrityVersion)
}

// StopBeforeDeletionForTest installs through audit retention.
func StopBeforeDeletionForTest(t testing.TB, db *gorm.DB) {
	t.Helper()
	stopBeforeNextMigration(t, db, V3AuditRetentionVersion)
}

// StopAtDeletionForTest sets up the last historical schema for populated upgrades.
func StopAtDeletionForTest(t testing.TB, db *gorm.DB) {
	t.Helper()
	stopBeforeNextMigration(t, db, V3DeletionVersion)
}

func stopBeforeNextMigration(t testing.TB, db *gorm.DB, target int64) {
	t.Helper()
	m, err := NewMigrator(db)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err = m.WithLogger(migrationStop{cancel, target}).RunUp(ctx)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Error(t, err)
	var version int64
	require.NoError(t, db.Raw("SELECT max(version_id) FROM goose_db_version WHERE is_applied").Row().Scan(&version))
	require.Equal(t, target, version)
}

type migrationStop struct {
	cancel context.CancelFunc
	target int64
}

func (l migrationStop) Error(string, ...any) {}
func (l migrationStop) Info(message string, fields ...any) {
	if message != "postgres_v3_migration" {
		return
	}
	var committed, target bool
	for i := 0; i+1 < len(fields); i += 2 {
		switch fields[i] {
		case "stage":
			committed = fields[i+1] == "committed"
		case "migration_version":
			target = fields[i+1] == l.target
		}
	}
	if committed && target {
		l.cancel()
	}
}
