//go:build integration

package postgres

import (
	"database/sql"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMemorySpacePrivateInitializerCanUpsertUnderForceRLS(t *testing.T) {
	testV3Origins(t, checkPrivateInitializer)
}

func checkPrivateInitializer(t *testing.T, sqlDB *sql.DB) {
	ctx := t.Context()
	teamID := uuid.New()
	ownerID, membershipID := uuid.New(), uuid.New()
	require.NoError(t, execPostgresTxMode(ctx, sqlDB, "system", func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO teams (id, name, description, metadata, config)
			VALUES ($1, $2, '', '{}'::jsonb, '{}'::jsonb)
		`, teamID, "memory-space-policy-test")
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO actor_identities(id,kind,team_id,display_name) VALUES ($1,'api_client',$2,'initializer owner')`, ownerID, teamID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO team_memberships(id,team_id,actor_identity_id,maximum_grants) VALUES ($1,$2,$3,ARRAY['read','write'])`, membershipID, teamID, ownerID)
		return err
	}))

	var firstID, secondID uuid.UUID
	require.NoError(t, execPostgresTxMode(ctx, sqlDB, "team", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT set_config('app.current_team_id', $1, true)`, teamID.String()); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT dense_mem_ensure_private_space($1, $2)`, teamID, membershipID).Scan(&firstID); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT dense_mem_ensure_private_space($1, $2)`, teamID, membershipID).Scan(&secondID)
	}))
	assert.Equal(t, firstID, secondID, "private-space initialization should be idempotent")
}
