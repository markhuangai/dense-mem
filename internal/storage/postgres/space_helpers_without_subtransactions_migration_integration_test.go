//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// spaceDefaultsSubtransactions inserts 200 rows through the
// dense_mem_memory_space_defaults trigger in one statement and reports the
// backend's subtransaction XID count and overflow state before rolling back.
func spaceDefaultsSubtransactions(t *testing.T, ctx context.Context, db *sql.DB, team, owner string) (int, bool) {
	t.Helper()
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `SELECT set_config('app.tx_mode', 'system', true)`)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO evidence_sources(source_key,team_id,owner_profile_id)
		SELECT 'subxact-' || g || '-' || $2, $1::uuid,$3::uuid FROM generate_series(1, 200) AS g`, team, uuid.NewString(), owner)
	require.NoError(t, err)
	var count int
	var overflowed bool
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT s.subxact_count, s.subxact_overflowed
		FROM pg_stat_get_backend_idset() AS backend(id), pg_stat_get_backend_subxact(backend.id) AS s
		WHERE pg_stat_get_backend_pid(backend.id) = pg_backend_pid()`).Scan(&count, &overflowed))
	return count, overflowed
}

func TestSpaceHelpersWithoutSubtransactionsRestoreMode(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	db, cleanup := openMigrationSQLDB(t, ctx)
	defer cleanup()
	require.NoError(t, NewMigratorWithDB(db).RunUp(ctx))
	fixture := seedSpacePolicyFixture(t, ctx, db)
	count, overflowed := spaceDefaultsSubtransactions(t, ctx, db, fixture.teamA, fixture.profileA1)
	require.False(t, overflowed)
	require.Zero(t, count, "the trigger must no longer open subtransactions")

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `SELECT set_config('app.tx_mode', 'team', true), set_config('app.current_team_id', $1, true)`, fixture.teamA)
	require.NoError(t, err)
	mode := func() string {
		var value string
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT current_setting('app.tx_mode', true)`).Scan(&value))
		return value
	}

	// An error raised after the trigger restored the mode keeps its message.
	_, err = tx.ExecContext(ctx, `SAVEPOINT stale_generation`)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO evidence_sources (source_key, team_id, space_id, space_generation,owner_profile_id)
		VALUES ($1, $2::uuid, $3::uuid, 1,$4::uuid)`, "stale-"+uuid.NewString(), fixture.teamA, fixture.sharedA, fixture.profileA1)
	require.ErrorContains(t, err, "memory space generation is stale")
	_, err = tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT stale_generation`)
	require.NoError(t, err)
	require.Equal(t, "team", mode())

	// An error raised while the trigger runs in system mode is undone by the
	// savepoint rollback, which is what the removed EXCEPTION block did.
	holder, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer holder.Rollback()
	_, err = holder.ExecContext(ctx, `SELECT set_config('app.tx_mode', 'system', true)`)
	require.NoError(t, err)
	_, err = holder.ExecContext(ctx, `SELECT id FROM memory_spaces WHERE id = $1::uuid FOR UPDATE`, fixture.sharedA)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `SET LOCAL lock_timeout = '200ms'`)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `SAVEPOINT locked_space`)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO evidence_sources (source_key,team_id,owner_profile_id) VALUES ($1,$2::uuid,$3::uuid)`,
		"locked-"+uuid.NewString(), fixture.teamA, fixture.profileA1)
	require.ErrorContains(t, err, "lock")
	_, err = tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT locked_space`)
	require.NoError(t, err)
	require.Equal(t, "team", mode(), "a savepoint rollback must restore the caller's mode")
	require.NoError(t, holder.Rollback())
	require.NoError(t, tx.Rollback())
}
