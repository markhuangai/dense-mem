package postgres

const eligibleEvidenceSQL = `ingest.status='completed'
      AND (fragment.source_id IS NULL OR source.current_revision_id=fragment.source_revision_id)
      AND NOT EXISTS (SELECT 1 FROM evidence_quarantines AS quarantine
           WHERE quarantine.team_id=fragment.team_id AND quarantine.fragment_id=fragment.fragment_id AND quarantine.status='active')
      AND NOT EXISTS (SELECT 1 FROM evidence_lifecycle_events AS event
           WHERE event.team_id=fragment.team_id AND event.target_fragment_id=fragment.fragment_id)
      AND NOT (ingest.source_summary='overdue conflict deletion-only derivation'
           AND ingest.metadata->>'conflict_resolution_deletion_only'='true')`

const evidenceSourceSQL = `
WITH candidate AS (
    SELECT fragment.*,source.current_revision_id
    FROM evidence_fragments AS fragment
    JOIN LATERAL (
        SELECT ingest.status,ingest.source_summary,ingest.metadata FROM knowledge_ingests AS ingest
        WHERE ingest.team_id=fragment.team_id AND ingest.ingest_id=fragment.ingest_id LIMIT 1
    ) AS ingest ON TRUE
    LEFT JOIN evidence_sources AS source ON source.team_id=fragment.team_id AND source.source_id=fragment.source_id
    WHERE fragment.team_id=?::uuid AND fragment.space_id=?::uuid AND fragment.space_generation=?
      AND fragment.fragment_id=ANY(?::uuid[]) AND ` + eligibleEvidenceSQL + `
)
SELECT fragment_id::text,1::bigint,owner_profile_id::text,
       jsonb_build_object('content',content,'hash',content_hash,'authority',authority,'created_at',created_at::text,
           'source_id',COALESCE(source_id::text,''),'source_revision',COALESCE(source_revision_id::text,''),
           'current_revision',COALESCE(current_revision_id::text,''),'labels',labels::text,'metadata',metadata::text,
           'occurrences',COALESCE((SELECT jsonb_agg(jsonb_build_array(occurrence.occurrence_id,
               occurrence.owner_profile_id,occurrence.content_hash) ORDER BY occurrence.occurrence_id)::text
             FROM evidence_occurrences AS occurrence WHERE occurrence.team_id=candidate.team_id
               AND occurrence.space_id=candidate.space_id AND occurrence.space_generation=candidate.space_generation
               AND occurrence.canonical_fragment_id=candidate.fragment_id),'[]')),
       content_hash || ':' || owner_profile_id::text
FROM candidate`

const maintenanceEvidencePageSQL = `SELECT fragment_id::text AS id,1::bigint FROM evidence_fragments WHERE team_id=?::uuid AND space_id=?::uuid AND space_generation=? AND fragment_id>COALESCE(NULLIF(?,'')::uuid,'00000000-0000-0000-0000-000000000000'::uuid) ORDER BY fragment_id LIMIT ?`
