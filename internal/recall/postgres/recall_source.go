package postgres

import (
	"github.com/lib/pq"
)

func recallSourceFilter(column string, sourceIDs []string, args []any) (string, []any) {
	if sourceIDs == nil {
		return "", args
	}
	return " AND " + column + " = ANY(?::uuid[])", append(args, pq.Array(sourceIDs))
}

func recallEvidenceSourceJoin(bounded bool) string {
	if !bounded {
		return `JOIN evidence_fragments AS source_fragment
		  ON source_fragment.team_id = search_documents.team_id
		 AND source_fragment.fragment_id = search_documents.source_id`
	}
	// Keep bounded scoring on keyed source lookups even when table statistics underestimate the candidate pool.
	return `JOIN LATERAL (
		SELECT team_id, fragment_id, metadata, source_id, source_revision_id, owner_profile_id, created_at, space_id, space_generation FROM evidence_fragments
		WHERE team_id = search_documents.team_id AND fragment_id = search_documents.source_id
		LIMIT 1
	) AS source_fragment ON TRUE`
}
