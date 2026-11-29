//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestActiveSemanticSpaceGenerationSemiJoinMatchesLegacy compares the
// once-per-statement predicate with the per-row helper it replaces, for every
// synthetic evidence_fragments row a caller can read in system, team and
// profile mode. Rows of another team are excluded in team and profile mode
// because the table's own RLS never returns them.
func TestActiveSemanticSpaceGenerationSemiJoinMatchesLegacy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	db, cleanup := openMigrationSQLDB(t, ctx)
	defer cleanup()
	require.NoError(t, NewMigratorWithDB(db).RunUp(ctx))
	fixture := seedSpacePolicyFixture(t, ctx, db)
	role := createSpacePolicyProbeRole(t, ctx, db, "space_generation_probe")
	grid, err := json.Marshal(fixture.grid(map[string]bool{"team_id": true, "space_id": true, "space_generation": true}))
	require.NoError(t, err)

	legacy := `fragment.space_generation = dense_mem_active_space_generation(fragment.team_id, fragment.space_id)`
	current := ActiveSemanticSpaceGenerationSQL("fragment")
	matched := 0
	for _, session := range fixture.sessions() {
		if session.mode != "system" && session.mode != "migration" && session.team == "" {
			continue
		}
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		require.NoError(t, applySpacePolicySession(ctx, tx, role, session))
		var differing, allowed int
		require.NoError(t, tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT
				count(*) FILTER (WHERE coalesce((%[1]s), false) IS DISTINCT FROM coalesce((%[2]s), false)),
				count(*) FILTER (WHERE coalesce((%[2]s), false))
			FROM (SELECT (jsonb_populate_record(NULL::public.evidence_fragments, cell.value)).* FROM jsonb_array_elements($1::jsonb) AS cell) AS fragment
			WHERE current_setting('app.tx_mode', true) IN ('system', 'migration')
			   OR fragment.team_id = NULLIF(current_setting('app.current_team_id', true), '')::uuid`, legacy, current),
			string(grid)).Scan(&differing, &allowed), session.name)
		require.Zero(t, differing, "%s: semi-join disagrees with the per-row helper", session.name)
		matched += allowed
		require.NoError(t, tx.Rollback())
	}
	require.Positive(t, matched, "the grid must contain rows in an active current generation")
}
