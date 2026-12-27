-- Compare the historical receipts with each other. The tables they describe
-- may since have changed, been renamed, or been retired with approval.
WITH units AS (
    SELECT migration_version, work_unit, min(row_count) AS rows, min(fingerprint) AS fingerprint,
        bool_and(complete) AND min(row_count)=max(row_count) AND min(fingerprint)=max(fingerprint)
        AND array_agg(phase ORDER BY phase)=CASE
            WHEN migration_version<>20261113010001 THEN ARRAY['copy','verify']
            WHEN work_unit IN ('ontology_record_revisions','ontology_draft_revisions')
                THEN ARRAY['copy','snapshot','verify']
            ELSE ARRAY['snapshot','verify'] END AS matched
    FROM data_migration_checkpoints GROUP BY migration_version, work_unit
)
SELECT
 (SELECT bool_and(matched) FROM units) IS TRUE AND
 -- 20260831010001 reconciled source and attempt counts and hashes.
 -- Validate its retained evidence without hashing mutable application data.
 (SELECT version='dense-mem.v2.6.1.cutover.v1' AND status='compatible'
   AND metadata @> '{"release":"dense-mem.v2.6.1","active_search_documents_verified":true,"retired_tables_dropped":true}'
   AND corpus_hash='sha256:'||(metadata->>'source_hash') AND gate_report_hash='sha256:'||(metadata->>'attempt_hash')
   AND corpus_hash=gate_report_hash AND metadata->'source_count'=metadata->'attempt_count'
   AND (metadata->'correction_superseded_count')::text ~ '^[0-9]+$'
   AND NOT EXISTS (SELECT FROM unnest(ARRAY['source','attempt','placement_item','placement_outcome','assessment_history',
     'source_revision_intent','supersession_intent','quarantine_payload','quarantine_payload_event','quarantine_tombstone']) AS f(name)
     WHERE ((metadata->(name||'_count'))::text ~ '^[0-9]+$' AND (metadata->(name||'_hash'))::text ~ '^"[0-9a-f]{64}"$') IS NOT TRUE)
   FROM v2_compatibility_markers WHERE marker_kind='v2_cutover' ORDER BY created_at DESC,marker_id DESC LIMIT 1) IS TRUE
 -- The feature snapshot follows the Evidence-only cleanup. Erasure marks
 -- mappings purged in place. Transfer activation publishes imported rows
 -- and their destination fence atomically. Imports must be complete but
 -- cannot replace a missing local mapping. Saved constraints stay local.
 AND EXISTS (SELECT FROM private_memory_migration_state
   JOIN units mappings ON mappings.migration_version=20261113010001 AND mappings.work_unit='private_memory_migration_records'
   JOIN units saved ON saved.migration_version=mappings.migration_version AND saved.work_unit='private_memory_migration_constraints'
   WHERE singleton AND phase='complete' AND planner_version='private-memory.v2.7.0.1'
   AND (SELECT count(*) FILTER (WHERE NOT m.completed OR (f.team_id IS NULL AND NOT m.projection_rebuilt))=0
          AND count(*) FILTER (WHERE f.team_id IS NULL)=mappings.rows
        FROM private_memory_migration_records m LEFT JOIN team_transfer_fences f
          ON f.team_id=m.team_id AND f.direction='destination' AND f.state='active')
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
       THEN value::text ~ '^"[0-9a-f]{64}"$' ELSE value::text ~ '^[0-9]+$' END)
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
   AND (SELECT count(*)=5 AND bool_and(work_unit IN ('membership_heads','recall_capture','translated_topic_markers','retired_definition_markers','community_work'))
     AND r.source_fingerprint=encode(sha256(convert_to(string_agg(work_unit||':'||rows||':'||fingerprint,',' ORDER BY work_unit),'UTF8')),'hex')
     AND m.metadata->'marker_dispositions'=jsonb_object_agg(work_unit,jsonb_build_object('rows',rows,'fingerprint',fingerprint))
       FILTER (WHERE work_unit IN ('translated_topic_markers','retired_definition_markers'))
     FROM units WHERE migration_version=r.migration_version))
 AND EXISTS(SELECT FROM data_migration_runs r JOIN units u USING(migration_version)
   WHERE r.migration_version=20261125010001 AND r.executor_version='relational-topics-v1'
   AND r.inventory_fingerprint=encode(sha256('topics/memberships/equivalences'::bytea),'hex')
   AND r.schema_fingerprint=encode(sha256('scoped-current-records-v1'::bytea),'hex')
   AND u.work_unit='current_topic_records' AND u.fingerprint=r.source_fingerprint
   AND (SELECT count(*)=1 FROM units WHERE migration_version=20261125010001)),
 (SELECT report FROM private_memory_migration_state WHERE singleton AND source_fingerprint IS NOT NULL);
