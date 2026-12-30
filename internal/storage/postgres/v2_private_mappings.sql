-- The v2 converter moves independent writers and attributes mixed context
-- to every writer. Retention and transfers can leave only the mapping.
WITH keys AS NOT MATERIALIZED (
 SELECT m.*,
   CASE
     WHEN source_table IN ('session_submissions','session_submission_receipts','session_events') THEN 'session'
     WHEN source_table IN ('evidence_fragments','evidence_occurrences','evidence_sources','evidence_source_revisions',
       'evidence_exact_aliases','evidence_lifecycle_operations','evidence_lifecycle_events','evidence_security_events',
       'evidence_security_signals','evidence_quarantines','search_documents','knowledge_ingests',
       'remember_attempts','remember_attempt_events') THEN 'writer'
     WHEN source_table IN ('audit_log','recall_feedback_events','evidence_conflict_cases',
       'evidence_conflict_positions','evidence_conflict_events') THEN 'context'
     WHEN source_table IN ('remember_attempt_diagnostics','remember_failure_artifacts','remember_invocation_diagnostics',
       'semantic_assessments','session_extraction_checkpoints','session_submission_diagnostics') THEN 'diagnostic'
   END AS kind,
   CASE WHEN source_table IN ('audit_log','recall_feedback_events') THEN 0
        WHEN starts_with(source_table,'session_') THEN 2 ELSE 1 END AS key_index
 FROM private_memory_migration_records m
), records AS NOT MATERIALIZED (
 SELECT k.*,source_key->>key_index AS original_id,
   CASE WHEN pg_input_is_valid(destination_key->>key_index,'uuid') THEN (destination_key->>key_index)::uuid END AS id
 FROM keys k
), owners AS (
 -- The report displays at most 1,000 writers. Retained moves can also
 -- identify writers past the displayed prefix, even after erasure.
 SELECT team_id,space_id,array_remove(array_agg(DISTINCT member ORDER BY member),NULL) AS members
 FROM (
   SELECT (entry->>'team_id')::uuid AS team_id,(entry->>'source_space_id')::uuid AS space_id,
     (entry->>'owner_membership_id')::uuid AS member
   FROM jsonb_array_elements($1::jsonb->'ownership_mappings') entry
   UNION ALL
   SELECT team_id,source_space_id,CASE WHEN kind IN ('writer','session') THEN original_membership_ids[1] END FROM records
 ) moves GROUP BY team_id,space_id
), writers AS (
 -- Retired graph-only writers may no longer be identifiable. Imported
 -- teams have no local report and do not contribute to its total.
 SELECT o.*, f.team_id IS NULL AND sum(cardinality(members)) FILTER (WHERE f.team_id IS NULL) OVER ()
    = ($1::jsonb->>'ownership_mapping_count')::bigint AS complete
 FROM owners o LEFT JOIN team_transfer_fences f ON f.team_id=o.team_id AND f.direction='destination' AND f.state='active'
)
SELECT m.record_id,m.source_space_id,m.source_table,m.source_key,m.destination_space_id,
   CASE WHEN m.kind IN ('writer','session') AND m.supporting_copy AND NOT m.sealed AND m.source_table<>'session_events' THEN m.original_id END,
   m.id,
   (m.completed AND (s.lifecycle_state<>'detached' OR m.purged_at IS NOT NULL
      OR (m.source_table='search_documents' AND e.owner_profile_id IS NULL))
    AND s.kind='private' AND s.owner_membership_id=m.destination_membership_id AND s.migration_archive=m.sealed
    AND cardinality(m.original_membership_ids)>0
    AND CASE
    WHEN m.kind IN ('context','diagnostic') THEN
      -- A standalone failed invocation need not have an attempt or even
      -- share the sole writer's owner. A truncated report cannot override it.
      (m.sealed OR m.original_membership_ids=ARRAY[m.destination_membership_id])
      AND CASE
        WHEN cardinality(w.members)>1 OR cardinality(m.original_membership_ids)>1 THEN
          m.sealed AND m.original_membership_ids @> w.members
          AND m.original_membership_ids=CASE WHEN w.complete THEN w.members
            ELSE ARRAY(SELECT id FROM team_memberships WHERE team_id=m.team_id AND id=ANY(m.original_membership_ids) ORDER BY id) END
        WHEN m.kind='diagnostic' THEN u.id IS NULL OR m.original_membership_ids=ARRAY[u.id]
        WHEN cardinality(w.members)>0 THEN m.original_membership_ids=w.members
        ELSE NOT w.complete OR m.original_membership_ids=ARRAY[m.destination_membership_id]
      END
      AND CASE WHEN m.key_index=2 THEN
        m.source_key->>1=m.source_space_id::text AND m.destination_key=jsonb_set(m.source_key,'{1}',to_jsonb(m.destination_space_id))
      ELSE m.source_key=m.destination_key END
      -- The Evidence-only cutover removed graph audits. Surviving audit
      -- payloads must be scrubbed on erasure.
      AND CASE WHEN m.source_table='audit_log' THEN
        m.destination_key=jsonb_build_array(m.id)
        AND (a.id IS NULL OR (a.team_id=m.team_id AND (a.memory_space_id=m.destination_space_id
          OR (a.memory_space_id IS NULL AND s.lifecycle_state='detached' AND m.purged_at IS NOT NULL))
          AND (m.purged_at IS NULL OR (a.before_payload IS NULL AND a.after_payload IS NULL
            AND a.metadata='{"private_content_erased":true}'::jsonb))))
      -- Retention prunes feedback and expiring diagnostics. Conflict
      -- history and assessments must survive until recorded erasure.
      WHEN e IS NOT DISTINCT FROM NULL THEN m.purged_at IS NOT NULL OR m.source_table IN (
        'recall_feedback_events','remember_attempt_diagnostics','remember_failure_artifacts',
        'remember_invocation_diagnostics','session_submission_diagnostics')
        -- Evidence-only removed window -1 and cleared resumable submissions.
        -- A later erasure can remove the parent after this cleanup. Its
        -- own mapping independently requires either the row or a purge.
        OR (m.source_table='session_extraction_checkpoints' AND m.id IS NOT NULL
          AND (m.source_key->3='-1'::jsonb OR NOT EXISTS (
            SELECT FROM session_submissions parent WHERE parent.team_id=m.team_id
              AND parent.space_id=m.destination_space_id AND parent.submission_id=m.id
              AND (parent.intake->>'ExtractionVersion'='session_evidence_excerpts_v2'
                AND parent.intake#>>'{EvidenceOnlyResume,cleared_checkpoints}' ~ '^[1-9][0-9]*$') IS NOT TRUE)))
      ELSE m.purged_at IS NULL AND e.space_id=m.destination_space_id
        AND e.space_generation=m.destination_generation END
    WHEN m.kind IN ('writer','session') THEN
      CASE WHEN m.kind='session' THEN
        m.source_key=jsonb_build_array(m.team_id,m.source_space_id,m.original_id)
        AND m.destination_key=jsonb_build_array(m.team_id,m.destination_space_id,m.destination_key->>2)
      WHEN m.source_table='evidence_security_signals' THEN
        jsonb_typeof(m.source_key->2)='number'
        AND m.source_key=jsonb_build_array(m.team_id,m.original_id,m.source_key->2)
        AND m.destination_key=jsonb_build_array(m.team_id,m.id,m.source_key->2)
      ELSE m.source_key=jsonb_build_array(m.team_id,m.original_id)
        AND m.destination_key=jsonb_build_array(m.team_id,m.id) END
      AND CASE WHEN m.source_table='session_events' THEN
        m.original_id ~ '^sha256:[a-f0-9]{64}$' AND m.source_key->2=m.destination_key->2
      ELSE pg_input_is_valid(m.original_id,'uuid') AND m.original_id<>'00000000-0000-0000-0000-000000000000'
        AND m.id::text=m.destination_key->>m.key_index
        AND CASE WHEN m.supporting_copy AND NOT m.sealed THEN
          m.source_table<>'evidence_fragments' OR (m.replacements->'fragment_id'=m.destination_key->1
            AND m.replacements->'_historical_ids'->m.original_id=m.destination_key->1)
        ELSE m.original_id=m.id::text END END
      -- External event identities can recur after a space reopens. An absent
      -- search projection says nothing about the separately verified Evidence.
      AND CASE WHEN m.purged_at IS NOT NULL THEN e.owner_profile_id IS NULL
        OR (m.source_table='session_events' AND e.space_generation>m.destination_generation)
        WHEN m.source_table='search_documents' AND e.owner_profile_id IS NULL THEN true
        ELSE e.space_id=m.destination_space_id AND e.space_generation=m.destination_generation
          AND (s.generation=m.destination_generation OR (s.lifecycle_state='sealed' AND s.generation-1=m.destination_generation))
          AND u.id IS NOT NULL AND m.original_membership_ids=ARRAY[u.id]
        END
    END) IS TRUE
FROM records m
LEFT JOIN memory_spaces s ON s.team_id=m.team_id AND s.id=m.destination_space_id
LEFT JOIN writers w ON m.kind IN ('context','diagnostic') AND w.team_id=m.team_id AND w.space_id=m.source_space_id
LEFT JOIN audit_log a ON m.source_table='audit_log' AND a.id=m.id
-- Look up only converted records, including the space for session primary keys.
LEFT JOIN LATERAL (
 SELECT NULL::uuid AS owner_profile_id,space_id,space_generation FROM recall_feedback_events WHERE m.source_table='recall_feedback_events' AND team_id=m.team_id AND recall_id=m.source_key->>0
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM remember_attempt_diagnostics WHERE m.source_table='remember_attempt_diagnostics' AND team_id=m.team_id AND diagnostic_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM remember_failure_artifacts WHERE m.source_table='remember_failure_artifacts' AND team_id=m.team_id AND artifact_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM remember_invocation_diagnostics WHERE m.source_table='remember_invocation_diagnostics' AND team_id=m.team_id AND invocation_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM semantic_assessments WHERE m.source_table='semantic_assessments' AND team_id=m.team_id AND semantic_assessment_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM session_submission_diagnostics WHERE m.source_table='session_submission_diagnostics' AND team_id=m.team_id AND space_id=m.destination_space_id AND diagnostic_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM session_extraction_checkpoints WHERE m.source_table='session_extraction_checkpoints' AND team_id=m.team_id AND space_id=m.destination_space_id AND submission_id=m.id AND to_jsonb(window_index)=m.source_key->3
 UNION ALL SELECT NULL::uuid,space_id,space_generation FROM evidence_conflict_cases WHERE m.source_table='evidence_conflict_cases' AND team_id=m.team_id AND conflict_id=m.id
 UNION ALL SELECT NULL::uuid,space_id,space_generation FROM evidence_conflict_positions WHERE m.source_table='evidence_conflict_positions' AND team_id=m.team_id AND position_id=m.id
 UNION ALL SELECT NULL::uuid,space_id,space_generation FROM evidence_conflict_events WHERE m.source_table='evidence_conflict_events' AND team_id=m.team_id AND conflict_event_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM evidence_fragments WHERE m.source_table='evidence_fragments' AND team_id=m.team_id AND fragment_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM evidence_occurrences WHERE m.source_table='evidence_occurrences' AND team_id=m.team_id AND occurrence_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM evidence_sources WHERE m.source_table='evidence_sources' AND team_id=m.team_id AND source_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM evidence_source_revisions WHERE m.source_table='evidence_source_revisions' AND team_id=m.team_id AND source_revision_id=m.id
 UNION ALL SELECT alias_owner_profile_id,space_id,space_generation FROM evidence_exact_aliases WHERE m.source_table='evidence_exact_aliases' AND team_id=m.team_id AND alias_fragment_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM evidence_lifecycle_operations WHERE m.source_table='evidence_lifecycle_operations' AND team_id=m.team_id AND lifecycle_operation_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM evidence_lifecycle_events WHERE m.source_table='evidence_lifecycle_events' AND team_id=m.team_id AND lifecycle_event_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM evidence_security_events WHERE m.source_table='evidence_security_events' AND team_id=m.team_id AND security_event_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM evidence_security_signals WHERE m.source_table='evidence_security_signals' AND team_id=m.team_id AND security_event_id=m.id AND to_jsonb(signal_index)=m.destination_key->2
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM evidence_quarantines WHERE m.source_table='evidence_quarantines' AND team_id=m.team_id AND quarantine_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM search_documents WHERE m.source_table='search_documents' AND team_id=m.team_id AND search_document_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM knowledge_ingests WHERE m.source_table='knowledge_ingests' AND team_id=m.team_id AND ingest_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM remember_attempts WHERE m.source_table='remember_attempts' AND team_id=m.team_id AND attempt_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM remember_attempt_events WHERE m.source_table='remember_attempt_events' AND team_id=m.team_id AND event_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM session_submissions WHERE m.source_table='session_submissions' AND team_id=m.team_id AND space_id=m.destination_space_id AND submission_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM session_submission_receipts WHERE m.source_table='session_submission_receipts' AND team_id=m.team_id AND space_id=m.destination_space_id AND receipt_id=m.id
 UNION ALL SELECT owner_profile_id,space_id,space_generation FROM session_events WHERE m.source_table='session_events' AND team_id=m.team_id AND space_id=m.destination_space_id AND identity_hash=m.destination_key->>-1
) e ON true
LEFT JOIN ownership_aliases alias ON alias.team_id=m.team_id AND alias.legacy_owner_id=e.owner_profile_id
LEFT JOIN team_memberships u ON u.team_id=alias.team_id AND u.actor_identity_id=alias.canonical_identity_id;
