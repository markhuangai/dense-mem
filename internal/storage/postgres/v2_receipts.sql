-- Compare the historical receipts with each other. The tables they describe
-- may since have changed, been renamed, or been retired with approval.
-- The first inventory is featureSources at 20261113010000, grouped by
-- ordered primary key types. Later conversions used explicit keysets.
-- A final cursor has exactly these keys, never a partial-row byte offset.
WITH layouts(migration_version, key_types, names) AS (VALUES
        (20261113010001,'boolean','ontology_maintenance_state private_memory_migration_state security_settings'),
        (20261113010001,'text','app_config private_memory_erasure_idempotency_keys recall_feedback_events security_ip_bans'),
        (20261113010001,'text','security_ip_failures sso_control_oauth_states sso_control_sessions sso_directory_oauth_tokens'),
        (20261113010001,'text','sso_oauth_states sso_sessions user_portal_sessions'),
        (20261113010001,'text text','identity_external_links private_memory_migration_constraints'),
        (20261113010001,'timestamptz uuid uuid text varchar(16) smallint','usage_credential_buckets usage_metric_buckets'),
        (20261113010001,'uuid','actor_identities audit_log credentials embedding_contracts memory_spaces ontology_maintenance_batches'),
        (20261113010001,'uuid','ontology_maintenance_runs ontology_maintenance_windows operation_logs'),
        (20261113010001,'uuid','private_memory_erasure_operations private_memory_legal_holds private_memory_migration_records'),
        (20261113010001,'uuid','private_memory_retention_runs search_index_generations search_reconciliation_runs'),
        (20261113010001,'uuid','sso_control_admin_groups sso_directory_connectors sso_directory_groups sso_directory_issues'),
        (20261113010001,'uuid','sso_directory_users sso_group_mappings sso_identities sso_providers team_memberships teams'),
        (20261113010001,'uuid','usage_metric_flushes v2_compatibility_markers v2_migration_corpus_items v2_migration_errors'),
        (20261113010001,'uuid','v2_migration_exclusions v2_migration_gate_results v2_migration_operator_actions v2_migration_runs'),
        (20261113010001,'uuid','v2_migration_source_maps'),
        (20261113010001,'uuid text','membership_grants sso_entitlement_cache v2_migration_checkpoints'),
        (20261113010001,'uuid uuid','evidence_conflict_cases evidence_conflict_events evidence_conflict_positions evidence_exact_aliases'),
        (20261113010001,'uuid uuid','evidence_fragments evidence_lifecycle_events evidence_lifecycle_operations evidence_occurrences'),
        (20261113010001,'uuid uuid','evidence_quarantines evidence_security_events evidence_source_revisions evidence_sources'),
        (20261113010001,'uuid uuid','knowledge_ingests ownership_aliases remember_attempt_diagnostics remember_attempt_events'),
        (20261113010001,'uuid uuid','remember_attempts remember_failure_artifacts remember_invocation_diagnostics search_documents'),
        (20261113010001,'uuid uuid','search_projection_generations semantic_assessments sso_directory_group_bindings'),
        (20261113010001,'uuid uuid bigint','ontology_catalog_heads ontology_maintenance_teams'),
        (20261113010001,'uuid uuid bigint text','ontology_assessments'),
        (20261113010001,'uuid uuid bigint text text','ontology_maintenance_markers ontology_maintenance_sources'),
        (20261113010001,'uuid uuid bigint uuid','ontology_publications ontology_record_heads'),
        (20261113010001,'uuid uuid bigint uuid bigint','ontology_record_revisions'),
        (20261113010001,'uuid uuid bigint uuid bigint text text','ontology_source_dependencies'),
        (20261113010001,'uuid uuid bigint uuid bigint uuid','ontology_revision_dependencies'),
        (20261113010001,'uuid uuid bigint uuid uuid','ontology_draft_heads'),
        (20261113010001,'uuid uuid bigint uuid uuid bigint','ontology_draft_revisions'),
        (20261113010001,'uuid uuid integer','evidence_security_signals ontology_maintenance_attempts'),
        (20261113010001,'uuid uuid text','session_events'),
        (20261113010001,'uuid uuid text text','private_memory_erased_operations'),
        (20261113010001,'uuid uuid uuid','session_submission_diagnostics session_submission_receipts session_submissions'),
        (20261113010001,'uuid uuid uuid','sso_directory_group_memberships'),
        (20261113010001,'uuid uuid uuid integer','session_extraction_checkpoints'),
        (20261124010001,'text','recall_capture'),
        (20261124010001,'uuid uuid bigint uuid','membership_heads community_work'),
        (20261124010001,'uuid uuid bigint text','translated_topic_markers retired_definition_markers'),
        (20261125010001,'uuid uuid bigint uuid','current_topic_records')
), keys AS (
    SELECT migration_version, unnest(string_to_array(names,' ')) AS work_unit,
        string_to_array(key_types,' ') AS types
    FROM layouts
), checkpoints AS (
    SELECT *, ceil(row_count/100.0) AS pages
    FROM data_migration_checkpoints FULL JOIN (
        -- The detached tables were optional only if already retired when
        -- the feature executor took its snapshot.
        SELECT * FROM keys WHERE NOT starts_with(work_unit,'v2_migration_') OR NOT EXISTS (
            SELECT FROM goose_db_version r JOIN goose_db_version f ON r.id<f.id
            WHERE r.version_id=20260917010001 AND f.version_id=20261113010001)
    ) expected USING (migration_version,work_unit)
), units AS (
    SELECT migration_version, work_unit, min(row_count) AS rows, min(fingerprint) AS fingerprint,
        jsonb_agg(cursor)->0 AS last_key,
        bool_and(complete IS TRUE AND types IS NOT NULL)
        AND min(row_count)=max(row_count) AND min(fingerprint)=max(fingerprint)
        AND min(batch_count)=max(batch_count) AND count(DISTINCT cursor)=1
        AND bool_and(CASE WHEN row_count=0 THEN fingerprint='' AND cursor='[]'::jsonb
            WHEN jsonb_typeof(cursor)='array' THEN fingerprint ~ '^[0-9a-f]{64}$'
              AND jsonb_array_length(cursor)=cardinality(types) AND NOT EXISTS (
                SELECT FROM jsonb_array_elements(cursor) WITH ORDINALITY part(value,i)
                WHERE (jsonb_typeof(value)=CASE types[i] WHEN 'boolean' THEN 'boolean'
                    WHEN 'bigint' THEN 'number' WHEN 'integer' THEN 'number' WHEN 'smallint' THEN 'number'
                    ELSE 'string' END AND pg_input_is_valid(value#>>'{}',types[i])) IS NOT TRUE)
            ELSE false END)
        -- Feature scans split a bytea (<1 GiB) into at most 128 chunks of
        -- 8 MiB per row and count the empty final page. Topic scans count
        -- only nonempty pages, with an additional byte limit on recall.
        -- Relational Topics finish on a short page, possibly empty.
        AND bool_and(CASE migration_version
            WHEN 20261113010001 THEN batch_count BETWEEN pages+1 AND 1+row_count*CASE
                -- Copying or verifying a payload rejected split rows.
                WHEN work_unit IN ('ontology_record_revisions','ontology_draft_revisions','ontology_draft_heads')
                THEN 1.0 ELSE 128.0 END
            WHEN 20261124010001 THEN CASE WHEN work_unit='recall_capture' THEN batch_count BETWEEN pages AND row_count
                                          ELSE batch_count=pages END
            WHEN 20261125010001 THEN batch_count=row_count/100+1
            ELSE false END)
        AND array_agg(phase ORDER BY phase)=CASE
            WHEN migration_version<>20261113010001 THEN ARRAY['copy','verify']
            WHEN work_unit IN ('ontology_record_revisions','ontology_draft_revisions')
                THEN ARRAY['copy','snapshot','verify']
            ELSE ARRAY['snapshot','verify'] END AS matched
    FROM checkpoints GROUP BY migration_version, work_unit
), imported AS (
    SELECT team_id FROM team_transfer_fences WHERE direction='destination' AND state='active'
), retained(work_unit,team_id,row_key) AS (
    -- Releasing a hold or completing an erasure changes state in place.
    -- New operations may add records. Neither removes historical keys.
    SELECT 'private_memory_legal_holds',team_id,jsonb_build_array(id) FROM private_memory_legal_holds
    UNION ALL SELECT 'private_memory_erasure_operations',team_id,jsonb_build_array(id) FROM private_memory_erasure_operations
    UNION ALL SELECT 'private_memory_erasure_idempotency_keys',o.team_id,jsonb_build_array(k.idempotency_scope_hash)
        FROM private_memory_erasure_idempotency_keys k JOIN private_memory_erasure_operations o ON o.id=k.operation_id
    UNION ALL SELECT 'private_memory_erased_operations',team_id,jsonb_build_array(team_id,owner_profile_id,operation_kind,key_hash)
        FROM private_memory_erased_operations
    UNION ALL SELECT 'private_memory_retention_runs',NULL,jsonb_build_array(id) FROM private_memory_retention_runs
    UNION ALL SELECT CASE reason WHEN 'translated_active_topic' THEN 'translated_topic_markers' ELSE 'retired_definition_markers' END,
        team_id,jsonb_build_array(team_id,shared_space_id,space_generation,anchor_id) FROM historical_topic_marker_dispositions
)
SELECT
 (SELECT bool_and(matched) FROM units) IS TRUE AND
 -- 20260831010001 reconciled source and attempt counts and hashes.
 -- Validate its retained evidence without hashing mutable application data.
 (SELECT version='dense-mem.v2.6.1.cutover.v1' AND status='compatible'
   AND metadata @> '{"release":"dense-mem.v2.6.1","active_search_documents_verified":true,"retired_tables_dropped":true}'
   AND corpus_hash='sha256:'||(metadata->>'source_hash') AND gate_report_hash='sha256:'||(metadata->>'attempt_hash')
   AND corpus_hash=gate_report_hash AND metadata->'source_count'=metadata->'attempt_count'
   -- Retained payloads are the last seven days of the event inventory.
   AND metadata->'quarantine_payload_count'<=metadata->'quarantine_payload_event_count'
   AND (metadata->'quarantine_payload_count'=metadata->'quarantine_payload_event_count')
     =(metadata->'quarantine_payload_hash'=metadata->'quarantine_payload_event_hash')
   AND (metadata->'correction_superseded_count')::text ~ '^[0-9]+$'
   AND NOT EXISTS (SELECT FROM unnest(ARRAY['source','attempt','placement_item','placement_outcome','assessment_history',
     'source_revision_intent','supersession_intent','quarantine_payload','quarantine_payload_event','quarantine_tombstone']) AS f(name)
     WHERE ((metadata->(name||'_count'))::text ~ '^[0-9]+$' AND (metadata->(name||'_hash'))::text ~ '^"[0-9a-f]{64}"$'
       -- Every inventory below is scoped to the retained ingests.
       AND (metadata->'source_count'<>'0'::jsonb OR metadata->(name||'_count')='0'::jsonb)
       AND (metadata->(name||'_count')='0'::jsonb)=(metadata->>(name||'_hash')=encode(sha256(''::bytea),'hex'))) IS NOT TRUE)
   FROM v2_compatibility_markers WHERE marker_kind='v2_cutover' ORDER BY created_at DESC,marker_id DESC LIMIT 1) IS TRUE
 -- Check the retained count and the last known key without rehashing
 -- mutable records. The two marker archives only grow through imports.
 AND NOT EXISTS (
   SELECT FROM units u WHERE work_unit IN ('private_memory_legal_holds','private_memory_erasure_operations',
     'private_memory_erasure_idempotency_keys','private_memory_erased_operations','private_memory_retention_runs',
     'translated_topic_markers','retired_definition_markers')
   AND (u.rows>0 OR u.migration_version=20261124010001)
   AND NOT (SELECT CASE WHEN u.migration_version=20261124010001 THEN count(*)=u.rows ELSE count(*)>=u.rows END
               AND (u.rows=0 OR bool_or(r.row_key=u.last_key))
            FROM retained r WHERE r.work_unit=u.work_unit
            AND NOT EXISTS (SELECT FROM imported i WHERE i.team_id=r.team_id)))
 -- The feature snapshot follows the Evidence-only cleanup. Erasure marks
 -- mappings purged in place. Transfer activation publishes imported rows
 -- and their destination fence atomically. Imports must be complete but
 -- cannot replace a missing local mapping. Saved constraints stay local.
 AND EXISTS (SELECT FROM private_memory_migration_state
   JOIN units mappings ON mappings.migration_version=20261113010001 AND mappings.work_unit='private_memory_migration_records'
   JOIN units saved ON saved.migration_version=mappings.migration_version AND saved.work_unit='private_memory_migration_constraints'
   WHERE singleton AND phase='complete' AND planner_version='private-memory.v2.7.0.1'
   AND (SELECT count(*) FILTER (WHERE NOT m.completed)=0
          AND count(*) FILTER (WHERE f.team_id IS NULL)=mappings.rows
          -- v2.7 marked only the now-retired relationships. Later converters
          -- marked every local mapping. Neither leaves a mixture of flags.
          AND count(*) FILTER (WHERE f.team_id IS NULL AND m.projection_rebuilt) IN (0,mappings.rows)
        FROM private_memory_migration_records m LEFT JOIN imported f USING(team_id))
   AND (SELECT count(*) FROM private_memory_migration_constraints)=saved.rows
   AND CASE WHEN source_fingerprint IS NULL THEN mappings.rows=0 AND saved.rows=0 AND report='{}'::jsonb
     ELSE source_fingerprint ~ '^sha256:[0-9a-f]{64}$' AND report->>'source_fingerprint'=source_fingerprint
       AND report->>'planner_version'=planner_version AND report->'blockers'='[]'::jsonb END)
 AND (SELECT count(*)=3 FROM v2_compatibility_markers WHERE marker_kind IN ('evidence_only','feature_storage','topic_storage'))
 AND (SELECT count(*)=3 AND bool_and(phase='complete' AND inventory_fingerprint<>'' AND schema_fingerprint<>'' AND source_fingerprint IS NOT NULL) FROM data_migration_runs)
 AND EXISTS(SELECT FROM v2_compatibility_markers WHERE marker_kind='evidence_only' AND version='dense-mem.v2.8.0'
 AND status='compatible' AND metadata @> '{"retained_fingerprints_verified":true,"transaction_outcome":"committed",
 "inventory_sha256":"b0d41120350071869ff9c3d77c6ddbb562341c41c06422f173b30cb4958df754"}'
 AND (metadata->'legacy_operation_keys')::text ~ '^[0-9]+$' AND (metadata->'resumable_sessions')::text ~ '^[0-9]+$'
 -- SHA-256 over comma-separated, C-sorted keys from the immutable
 -- 20261110010000 inventory. The data itself may have changed since then.
 AND NOT EXISTS (
   SELECT FROM (VALUES
     ('retained_counts','1e4f0abfa45693bb317a8a3f4240addf62e4456224d9ffbe84ba9536bd6cb9cf'),
     ('retained_fingerprint_sha256','1e4f0abfa45693bb317a8a3f4240addf62e4456224d9ffbe84ba9536bd6cb9cf'),
     ('removed_counts','1b4da7ae49695b29e67b35b3551cac3e5858ca15abf006cd4621f7d1a7b76037'),
     ('reset_ontology_counts','514e664e934ba1f948374dd1bd9fd1b73d7b6225f83276cfcc09c8dbe0b2cb96')
   ) inventory(field, digest)
   WHERE (SELECT encode(sha256(convert_to(string_agg(key,',' ORDER BY key COLLATE "C"),'UTF8')),'hex')=digest
     AND bool_and(key ~ '^[a-z_]+$' AND CASE WHEN field='retained_fingerprint_sha256'
       THEN value::text ~ '^"[0-9a-f]{64}"$'
         AND (metadata->'retained_counts'->key='0'::jsonb)=(value=to_jsonb(encode(sha256(''::bytea),'hex')))
       ELSE value::text ~ '^[0-9]+$' END)
     FROM jsonb_each(CASE WHEN jsonb_typeof(metadata->field)='object' THEN metadata->field END)) IS NOT TRUE))
 AND EXISTS(SELECT FROM v2_compatibility_markers m JOIN data_migration_runs r ON r.migration_version=20261113010001
   WHERE m.marker_kind='feature_storage' AND m.version='feature-storage-v1' AND r.executor_version=m.version
   AND m.status='compatible' AND r.source_fingerprint=$1 AND r.inventory_fingerprint=$2
   AND r.schema_fingerprint ~ '^sha256:[0-9a-f]{64}$'
   AND m.metadata->>'source_fingerprint'=r.source_fingerprint AND m.metadata->>'inventory_fingerprint'=r.inventory_fingerprint
   AND m.metadata @> '{"migration_version":20261113010001,"retained_fingerprints_verified":true,"transaction_outcome":"committed"}')
 AND EXISTS(SELECT FROM v2_compatibility_markers m JOIN data_migration_runs r ON r.migration_version=20261124010001
   WHERE m.marker_kind='topic_storage' AND m.version='topic-storage-v1' AND r.executor_version=m.version AND m.status='compatible'
   AND r.inventory_fingerprint=encode(sha256('topic-storage-v1:membership-heads/recall-feedback/topic-marker-dispositions/community-work'::bytea),'hex')
   AND r.schema_fingerprint ~ '^sha256:[0-9a-f]{64}$'
   AND m.metadata->>'source_fingerprint'=r.source_fingerprint
   AND m.metadata @> '{"renamed_relations":32,"converted_units_verified":true,"transaction_outcome":"committed"}'
   AND (SELECT r.source_fingerprint=encode(sha256(convert_to(string_agg(work_unit||':'||rows||':'||fingerprint,',' ORDER BY work_unit),'UTF8')),'hex')
     AND m.metadata->'marker_dispositions'=jsonb_object_agg(work_unit,jsonb_build_object('rows',rows,'fingerprint',fingerprint))
       FILTER (WHERE work_unit IN ('translated_topic_markers','retired_definition_markers'))
     FROM units WHERE migration_version=r.migration_version))
 AND EXISTS(SELECT FROM data_migration_runs r JOIN units u USING(migration_version)
   WHERE r.migration_version=20261125010001 AND r.executor_version='relational-topics-v1'
   AND r.inventory_fingerprint=encode(sha256('topics/memberships/equivalences'::bytea),'hex')
   AND r.schema_fingerprint=encode(sha256('scoped-current-records-v1'::bytea),'hex')
   AND u.work_unit='current_topic_records' AND u.fingerprint=r.source_fingerprint),
 (SELECT report FROM private_memory_migration_state WHERE singleton AND source_fingerprint IS NOT NULL);
