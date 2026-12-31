-- One row per eligible Evidence. Automatic merges can change the live Topic
-- IDs since the last assignment, so count current direct links, not proposals.
WITH eligible AS (
 SELECT s.*,o.status AS outcome,o.source_fingerprint AS assessed,
   EXISTS (SELECT FROM topic_memberships m JOIN topics t USING(team_id,shared_space_id,space_generation,topic_id)
     WHERE (m.team_id,m.shared_space_id,m.space_generation,m.evidence_id)=
       (s.team_id,s.shared_space_id,s.space_generation,s.source_id::uuid)
       AND NOT m.retired AND NOT t.retired AND m.source_fingerprint=s.fingerprint
       AND m.topic_version>=t.material_definition_version) AS member
 FROM topic_maintenance_sources s
 LEFT JOIN LATERAL (
   SELECT a.status,a.source_fingerprint FROM topic_assignment_outcomes a
   WHERE (a.team_id,a.shared_space_id,a.space_generation,a.evidence_id)=
     (s.team_id,s.shared_space_id,s.space_generation,s.source_id::uuid)
   ORDER BY a.created_at DESC,a.outcome_id LIMIT 1
 ) o ON true
 WHERE s.eligible AND s.source_kind='evidence'
 AND (s.team_id,s.shared_space_id,s.space_generation)=($1::uuid,$2::uuid,$3::bigint)
), verified AS (
 SELECT * FROM eligible WHERE fingerprint=assessed AND equivalence_status='completed'
), active_records AS (
 -- Placement can advance topics.version without publishing a definition.
 SELECT team_id,shared_space_id,space_generation,topic_id AS record_id,definition_version AS version,'topic' AS kind
 FROM topics WHERE NOT retired
 UNION ALL SELECT team_id,shared_space_id,space_generation,record_id,version,'assignment'
 FROM topic_memberships WHERE NOT retired
 UNION ALL SELECT team_id,shared_space_id,space_generation,record_id,version,'evidence_group'
 FROM evidence_equivalences WHERE NOT retired
), runs AS (
 SELECT r.* FROM topic_maintenance_runs r
 WHERE r.kind<>'scheduled' OR r.completed_batches<>0
 OR EXISTS (SELECT FROM topic_maintenance_batches b WHERE b.run_id=r.run_id)
 OR NOT (r.status='pending' OR (r.status='incomplete' AND r.failure_code='window_closed'))
), policies AS (
 SELECT refs.window_id,w.policy FROM (
   SELECT window_id FROM topic_maintenance_batches UNION SELECT window_id FROM runs WHERE window_id IS NOT NULL
 ) refs LEFT JOIN topic_maintenance_windows w USING(window_id)
), records AS (
 SELECT 'topic' k,to_jsonb(t) v FROM topics t
 UNION ALL SELECT 'membership',to_jsonb(m) FROM topic_memberships m
 UNION ALL SELECT 'equivalence',to_jsonb(e) FROM evidence_equivalences e
 -- Recall hydrates heads through the revision payloads and follows both
 -- dependency tables. The relational projections alone cannot prove those reads.
 UNION ALL SELECT 'head',to_jsonb(h) FROM topic_record_heads h
 UNION ALL SELECT 'revision',to_jsonb(r) FROM topic_record_revisions r
 UNION ALL SELECT 'payload',to_jsonb(p) FROM topic_all_revision_payloads p
 UNION ALL SELECT 'revision_dependency',to_jsonb(d) FROM topic_revision_dependencies d
 UNION ALL SELECT 'source_dependency',to_jsonb(d) FROM topic_source_dependencies d
 UNION ALL SELECT 'vector',to_jsonb(v) FROM topic_embeddings v
 UNION ALL SELECT 'sources',to_jsonb(s) FROM topic_maintenance_sources s
 UNION ALL SELECT 'assignment',to_jsonb(a) FROM topic_assignment_outcomes a
 UNION ALL SELECT 'comparison',to_jsonb(e) FROM evidence_equivalence_outcomes e
 UNION ALL SELECT 'placement',to_jsonb(p) FROM community_placement_outcomes p
 UNION ALL SELECT 'consolidation',to_jsonb(c) FROM topic_consolidation_assessments c
 UNION ALL SELECT 'batch',to_jsonb(b) FROM topic_maintenance_batches b
 UNION ALL SELECT 'attempt',to_jsonb(a) FROM topic_maintenance_attempts a
 UNION ALL SELECT 'work',to_jsonb(w) FROM topic_maintenance_work w
 UNION ALL SELECT 'community',to_jsonb(w) FROM topic_maintenance_community_work w
 -- EnsureMaintenanceWindow overwrites these three fields on pending and
 -- running turns, even if a successful retry retained an earlier failure code.
 -- Keep the run identity, command, batch counts and all actual work in the hash.
 UNION ALL SELECT 'run',CASE WHEN r.kind='scheduled' AND
   (r.status IN ('pending','running') OR (r.status='incomplete' AND r.failure_code='window_closed'))
   THEN to_jsonb(r)-'status'-'failure_code'-'updated_at' ELSE to_jsonb(r) END FROM runs r
 UNION ALL SELECT 'policy',to_jsonb(p) FROM policies p
), hashes AS (
 SELECT encode(sha256(convert_to(k||v::text,'UTF8')),'hex') h,
   (v ? 'team_id' AND (v->>'team_id',v->>'shared_space_id',v->>'space_generation')
     IS DISTINCT FROM ($1::uuid::text,$2::uuid::text,$3::bigint::text)) AS foreign_scope
 FROM records
)
SELECT (SELECT count(DISTINCT source_id) FROM eligible),
 (SELECT count(*) FROM verified WHERE status='organized' AND outcome='assigned' AND member),
 (SELECT count(*) FROM verified WHERE status='uncategorized' AND outcome='uncategorized' AND NOT member),
 (SELECT encode(sha256(convert_to(string_agg(h,'' ORDER BY h),'UTF8')),'hex') FROM hashes),
 (SELECT jsonb_agg(DISTINCT policy) FROM policies),
 EXISTS(SELECT FROM topic_maintenance_batches) AND NOT EXISTS (SELECT FROM hashes WHERE foreign_scope)
 AND NOT EXISTS (SELECT FROM active_records a LEFT JOIN topic_record_heads h
   USING(team_id,shared_space_id,space_generation,record_id,version,kind) WHERE h.record_id IS NULL OR h.retired)
 -- A logical restore loads rows before the payload constraint trigger exists.
 AND NOT EXISTS (SELECT FROM topic_record_revisions r LEFT JOIN topic_all_revision_payloads p
   USING(team_id,shared_space_id,space_generation,record_id,version,kind) WHERE p.record_id IS NULL)
 AND NOT EXISTS (SELECT FROM topic_maintenance_batches WHERE status<>'completed'
   OR vector_calls<>jsonb_array_length(vector_exchanges) OR vector_reports>vector_calls
   OR logical_count IS NULL OR skipped_count IS NULL)
 AND NOT EXISTS (SELECT FROM topic_maintenance_attempts a LEFT JOIN topic_maintenance_batches b USING(batch_id)
   WHERE b.batch_id IS NULL OR a.window_id<>b.window_id OR a.reconciled_at IS NULL)
