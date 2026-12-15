package postgres

import (
	"encoding/json"
	"fmt"
	"time"
)

// RecallMetadataPredicate accepts only adapter-owned fragment aliases; authenticated root scope remains the caller's responsibility.
func RecallMetadataPredicate(fragmentAlias string, filter map[string]string, knownAt *time.Time) (string, []any) {
	if filter == nil {
		return "", nil
	}
	// A map of strings has no unsupported JSON values or cycles, so encoding cannot fail.
	encoded, _ := json.Marshal(filter)
	// Materialized IDs and the lateral lookup keep RLS occurrence scans out of the per-fragment join.
	return fmt.Sprintf(` AND EXISTS (
 WITH metadata_candidate_ids AS MATERIALIZED (
   SELECT candidate_occurrence.occurrence_id
   FROM evidence_occurrences AS candidate_occurrence
   WHERE candidate_occurrence.team_id=%[1]s.team_id
     AND candidate_occurrence.canonical_fragment_id=%[1]s.fragment_id
     AND candidate_occurrence.space_id=%[1]s.space_id
     AND candidate_occurrence.space_generation=%[1]s.space_generation
   UNION
   SELECT %[1]s.fragment_id
   UNION
   SELECT candidate_alias.alias_fragment_id
   FROM evidence_exact_aliases AS candidate_alias
   WHERE candidate_alias.team_id=%[1]s.team_id
     AND candidate_alias.canonical_fragment_id=%[1]s.fragment_id
     AND candidate_alias.space_id=%[1]s.space_id
     AND candidate_alias.space_generation=%[1]s.space_generation
 )
 SELECT 1 FROM metadata_candidate_ids
 CROSS JOIN LATERAL (
   SELECT candidate_occurrence.* FROM evidence_occurrences AS candidate_occurrence
   WHERE candidate_occurrence.team_id=%[1]s.team_id
     AND candidate_occurrence.occurrence_id=metadata_candidate_ids.occurrence_id
   OFFSET 0
 ) AS metadata_occurrence
 LEFT JOIN evidence_exact_aliases AS metadata_alias
   ON metadata_alias.team_id=metadata_occurrence.team_id
  AND metadata_alias.alias_fragment_id=metadata_occurrence.occurrence_id
  AND metadata_alias.space_id=metadata_occurrence.space_id
  AND metadata_alias.space_generation=metadata_occurrence.space_generation
 CROSS JOIN (SELECT ?::timestamptz AS known_at, ?::jsonb AS filter) AS metadata_input
 WHERE metadata_occurrence.team_id=%[1]s.team_id
   AND metadata_occurrence.space_id=%[1]s.space_id
   AND metadata_occurrence.space_generation=%[1]s.space_generation
   AND CASE WHEN metadata_alias.created_at>COALESCE(metadata_input.known_at,'infinity'::timestamptz)
       THEN metadata_alias.alias_fragment_id
       ELSE COALESCE(metadata_alias.canonical_fragment_id,metadata_occurrence.canonical_fragment_id) END=%[1]s.fragment_id
   AND metadata_occurrence.metadata @> metadata_input.filter
   AND (metadata_input.known_at IS NULL OR metadata_occurrence.created_at<=metadata_input.known_at)
   AND EXISTS (SELECT 1 FROM memory_spaces AS metadata_space
       WHERE metadata_space.team_id=metadata_occurrence.team_id AND metadata_space.id=metadata_occurrence.space_id
       AND metadata_space.lifecycle_state='active' AND metadata_space.generation=metadata_occurrence.space_generation)
   AND EXISTS (SELECT 1 FROM knowledge_ingests AS metadata_ingest
       WHERE metadata_ingest.team_id=metadata_occurrence.team_id AND metadata_ingest.ingest_id=metadata_occurrence.ingest_id
       AND metadata_ingest.status='completed')
   AND NOT EXISTS (SELECT 1 FROM evidence_lifecycle_events AS metadata_lifecycle
       WHERE metadata_lifecycle.team_id=metadata_occurrence.team_id
       AND (metadata_lifecycle.target_occurrence_id=metadata_occurrence.occurrence_id
         OR metadata_lifecycle.target_fragment_id=metadata_alias.alias_fragment_id)
       AND (metadata_input.known_at IS NULL OR metadata_lifecycle.created_at<=metadata_input.known_at))
   AND NOT EXISTS (SELECT 1 FROM evidence_quarantines AS metadata_quarantine
       WHERE metadata_quarantine.team_id=metadata_occurrence.team_id
       AND metadata_quarantine.fragment_id=metadata_occurrence.occurrence_id AND metadata_quarantine.status='active')
   AND (metadata_occurrence.source_id IS NULL OR EXISTS (SELECT 1 FROM evidence_sources AS metadata_source
       WHERE metadata_source.team_id=metadata_occurrence.team_id AND metadata_source.source_id=metadata_occurrence.source_id
       AND (metadata_source.current_revision_id=metadata_occurrence.source_revision_id
         OR (metadata_alias.created_at>COALESCE(metadata_input.known_at,'infinity'::timestamptz)
           AND NOT EXISTS (SELECT 1 FROM evidence_source_revisions AS metadata_revision
             WHERE metadata_revision.team_id=metadata_occurrence.team_id AND metadata_revision.source_id=metadata_occurrence.source_id
             AND metadata_revision.owner_profile_id=metadata_occurrence.owner_profile_id
             AND metadata_revision.supersedes_revision_id=metadata_occurrence.source_revision_id
             AND metadata_revision.created_at<=metadata_input.known_at)))))
 )`, fragmentAlias), []any{knownAt, string(encoded)}
}
