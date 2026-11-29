package postgres

import "fmt"

// ActiveSemanticSpaceGenerationSQL returns the shared row predicate used by
// graph, trace, lifecycle, and search reads. The caller supplies only a
// trusted SQL alias from its fixed query; values remain bound parameters.
//
// The uncorrelated semi-join is evaluated once per statement instead of
// calling dense_mem_active_space_generation per row. It reads memory_spaces
// under the caller's RLS, which exposes every space of the current team (or
// every space in system and migration mode), so rows the caller can read get
// the same result. Callers use it as a WHERE conjunct, where the helper's NULL
// for a missing or inactive space and the semi-join's false both exclude the row.
func ActiveSemanticSpaceGenerationSQL(alias string) string {
	return fmt.Sprintf(`(%[1]s.team_id, %[1]s.space_id, %[1]s.space_generation) IN (
		SELECT generation_scope.team_id, generation_scope.id, generation_scope.generation
		FROM memory_spaces AS generation_scope WHERE generation_scope.lifecycle_state = 'active')`, alias)
}
