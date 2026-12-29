//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const rememberReliabilityMigrationVersion int64 = 20260823010001

func insertRememberReliabilityIdentityFixture(t *testing.T, ctx context.Context, db *sql.DB) (string, string) {
	t.Helper()
	teamID, profileID, identityID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO teams (id, name, description, metadata, config)
			VALUES ($1::uuid, $2, '', '{}'::jsonb, '{}'::jsonb)
		`, teamID, "remember-reliability-"+teamID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO actor_identities (id, kind, team_id, display_name)
			VALUES ($1::uuid, 'human', $2::uuid, 'Remember reliability owner')
		`, identityID, teamID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO ownership_aliases (team_id, legacy_owner_id, canonical_identity_id, reason)
			VALUES ($1::uuid, $2::uuid, $3::uuid, 'migration_test')
		`, teamID, profileID, identityID); err != nil {
			return err
		}
		return nil
	}))
	return teamID, profileID
}
