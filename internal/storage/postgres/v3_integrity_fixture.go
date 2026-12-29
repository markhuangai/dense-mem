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
	m, err := NewMigrator(db)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err = m.WithLogger(integrityStop{cancel}).RunUp(ctx)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Error(t, err)
	var version int64
	require.NoError(t, db.Raw("SELECT max(version_id) FROM goose_db_version WHERE is_applied").Row().Scan(&version))
	require.Equal(t, V3IntegrityVersion, version)
}

type integrityStop struct{ cancel context.CancelFunc }

func (l integrityStop) Error(string, ...any) {}
func (l integrityStop) Info(message string, fields ...any) {
	if message != "postgres_v3_migration" {
		return
	}
	var committed, integrity bool
	for i := 0; i+1 < len(fields); i += 2 {
		switch fields[i] {
		case "stage":
			committed = fields[i+1] == "committed"
		case "migration_version":
			integrity = fields[i+1] == V3IntegrityVersion
		}
	}
	if committed && integrity {
		l.cancel()
	}
}
