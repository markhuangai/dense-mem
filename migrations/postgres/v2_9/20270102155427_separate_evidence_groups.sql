-- Lock/rewrite impact: offline, lock all application tables in catalog order.
-- Allow five seconds to acquire locks and time for scans and deletes proportional
-- to the former catalog and work ledger, and rebuilding one index on memory_spaces.
-- New scope columns use a constant default without rewriting existing rows.
-- RLS impact: forced RLS stays enabled. Temporary owner policies are scoped to
-- this system transaction. Preserve team and generation checks on retained records.
-- Backfill: preserve the original group IDs, versions, dependencies, source hashes,
-- pause state and group attempts. One transaction can restart from the preceding step.
-- Backward compatibility: stop all writers. The previous installer rejects this version.
-- Rollback: irreversible. Test a backup restore first. Repair forward after reopening.

-- +goose Up
-- +goose StatementBegin
SET LOCAL app.tx_mode = 'system';

-- Transfer the policy that previously selected the grouping worker and provider.
-- Do not silently overwrite an unrecognized destination key.
DROP POLICY community_mode_lock ON app_config;
DROP POLICY community_mode_read ON app_config;
UPDATE app_config SET key=replace(key,'TOPIC_MAINTENANCE_','EQUIVALENCE_MAINTENANCE_')
 WHERE key IN ('TOPIC_MAINTENANCE_ENABLED','TOPIC_MAINTENANCE_CADENCE_HOURS',
  'TOPIC_MAINTENANCE_START_TIME_LOCAL','TOPIC_MAINTENANCE_MODEL','TOPIC_MAINTENANCE_MAX_CONCURRENCY',
  'TOPIC_MAINTENANCE_TEAM_MAX_CONCURRENCY','TOPIC_MAINTENANCE_TEAM_OVERRIDES_JSON',
  'TOPIC_MAINTENANCE_CONTEXT_WINDOW_TOKENS');
UPDATE app_config SET key='DECISION_EVIDENCE_EQUIVALENCE_ENABLED' WHERE key='DECISION_TOPIC_ASSIGNMENT_ENABLED';
DELETE FROM app_config WHERE starts_with(key,'TOPIC_') OR starts_with(key,'ONTOLOGY_')
 OR key='DECISION_COMMUNITY_PLACEMENT_ENABLED';

-- Preserve only the keys needed to prove the historical conversion.
DROP POLICY local_delete_scrub ON historical_topic_marker_dispositions;
DROP POLICY marker_history_copy ON historical_topic_marker_dispositions;
ALTER TABLE historical_topic_marker_dispositions DROP COLUMN original_marker,
 DROP CONSTRAINT historical_topic_marker_dispositions_reason_check;
CREATE POLICY convert_marker_reason ON historical_topic_marker_dispositions FOR UPDATE TO CURRENT_USER
 USING (current_setting('app.tx_mode',true)='system') WITH CHECK (reason='translated');
UPDATE historical_topic_marker_dispositions SET reason='translated' WHERE reason='translated_active_topic';
DROP POLICY convert_marker_reason ON historical_topic_marker_dispositions;
ALTER TABLE historical_topic_marker_dispositions ADD CONSTRAINT migration_marker_reason
 CHECK (reason IN ('translated','retired_vocabulary'));
ALTER TABLE historical_topic_marker_dispositions RENAME TO historical_migration_markers;

DROP TRIGGER topic_maintenance_dirty ON topic_record_heads;
DROP TRIGGER topic_membership_pair ON topic_record_heads;
DROP TRIGGER topic_schedule_community ON topic_record_heads;
DROP TRIGGER topic_record_head_guard ON topic_record_heads;
DROP TRIGGER topic_record_revisions_append_only ON topic_record_revisions;
DROP TRIGGER topic_source_dependencies_append_only ON topic_source_dependencies;
DROP TRIGGER topic_publications_append_only ON topic_publications;
DROP TRIGGER topic_maintenance_attempt_guard ON topic_maintenance_attempts;
DROP TRIGGER historical_organization_assessments_append_only ON historical_organization_assessments;
DROP VIEW topic_draft_head_records, topic_draft_revision_records;
DROP VIEW topic_all_draft_payloads;
-- Replace the view in place so the application role keeps its grants.
CREATE OR REPLACE VIEW topic_revision_records WITH (security_invoker=true) AS
 SELECT r.team_id,r.shared_space_id,r.space_generation,r.record_id,r.version,r.kind,r.publication_id,
        r.retired,p.body,r.fingerprint,r.created_at
 FROM topic_record_revisions r JOIN evidence_equivalence_revision_payloads p
 USING(team_id,shared_space_id,space_generation,record_id,version);
ALTER VIEW topic_revision_records RENAME TO equivalence_revision_records;
DROP VIEW topic_all_revision_payloads;
DROP TABLE topic_draft_heads, topic_draft_revisions, topic_draft_envelopes, topic_draft_payloads,
 topic_membership_draft_payloads, evidence_equivalence_draft_payloads, historical_topic_override_draft_payloads,
 topic_membership_revision_payloads, historical_topic_override_revision_payloads, topic_revision_payloads,
 topic_revision_dependencies, topic_assignment_outcomes, community_placement_outcomes,
 topic_maintenance_work, topic_maintenance_community_work, topic_memberships, topic_embeddings,
 topic_consolidation_assessments, topics;
DROP FUNCTION dense_mem_check_feature_draft, dense_mem_feature_draft_body,
 dense_mem_feature_payload_table, dense_mem_guard_topic_draft, dense_mem_persist_topic_draft,
 dense_mem_store_feature_draft, dense_mem_store_feature_revision, dense_mem_project_membership_pair,
 dense_mem_schedule_community_placement, dense_mem_topic_dirty_topic_record_heads,
 dense_mem_topic_search_vector, dense_mem_validate_topic_outcome, topic_assignment_support,
 dense_mem_feature_catalog_fingerprint;

-- Old group revisions and their original assessment proofs must remain reachable.
-- Authorize only the offline deletes, then restore append-only guards.
CREATE POLICY retire_catalog ON topic_record_heads FOR DELETE TO CURRENT_USER USING (current_setting('app.tx_mode',true)='system');
CREATE POLICY retire_catalog ON topic_source_dependencies FOR DELETE TO CURRENT_USER USING (current_setting('app.tx_mode',true)='system');
CREATE POLICY retire_catalog ON topic_record_revisions FOR DELETE TO CURRENT_USER USING (current_setting('app.tx_mode',true)='system');
CREATE POLICY retire_catalog ON topic_publications FOR DELETE TO CURRENT_USER USING (current_setting('app.tx_mode',true)='system');
CREATE POLICY retire_catalog ON historical_organization_assessments FOR DELETE TO CURRENT_USER USING (current_setting('app.tx_mode',true)='system');
DELETE FROM topic_record_heads WHERE kind <> 'evidence_group';
DELETE FROM topic_source_dependencies d USING topic_record_revisions r
 WHERE (r.team_id,r.shared_space_id,r.space_generation,r.record_id,r.version)=
       (d.team_id,d.shared_space_id,d.space_generation,d.record_id,d.record_version)
   AND r.kind <> 'evidence_group';
DELETE FROM topic_record_revisions WHERE kind <> 'evidence_group';
WITH RECURSIVE keep(team_id,shared_space_id,space_generation,publication_id) AS (
 SELECT team_id,shared_space_id,space_generation,publication_id FROM topic_record_revisions
 UNION
 SELECT p.team_id,p.shared_space_id,p.space_generation,p.rollback_of FROM topic_publications p
 JOIN keep USING(team_id,shared_space_id,space_generation,publication_id) WHERE p.rollback_of IS NOT NULL
)
DELETE FROM topic_publications p WHERE NOT EXISTS (SELECT FROM keep k WHERE
 (p.team_id,p.shared_space_id,p.space_generation,p.publication_id)=(k.team_id,k.shared_space_id,k.space_generation,k.publication_id));
DELETE FROM historical_organization_assessments a WHERE NOT EXISTS (
 SELECT FROM evidence_equivalence_revision_payloads e WHERE
 (e.team_id,e.shared_space_id,e.space_generation,e.body#>>'{group,assessment_id}')=
 (a.team_id,a.shared_space_id,a.space_generation,a.assessment_id::text));
DROP POLICY retire_catalog ON topic_record_heads;
DROP POLICY retire_catalog ON topic_source_dependencies;
DROP POLICY retire_catalog ON topic_record_revisions;
DROP POLICY retire_catalog ON topic_publications;
DROP POLICY retire_catalog ON historical_organization_assessments;
-- Keep only grouping batches and attempts. In-flight group work is fenced by
-- its existing lease and recovery rules. Never claim work for a retired stage.
DELETE FROM topic_maintenance_attempts a USING topic_maintenance_batches b
 WHERE a.batch_id=b.batch_id AND b.batch_kind<>'equivalence';
DELETE FROM topic_maintenance_batches WHERE batch_kind<>'equivalence';
DELETE FROM topic_maintenance_markers WHERE target_kind NOT IN ('evidence','ingest','source','team','space');
ALTER TABLE topic_maintenance_batches
 DROP CONSTRAINT topic_maintenance_batches_batch_kind_check,
 ALTER COLUMN batch_kind SET DEFAULT 'equivalence', ADD CONSTRAINT equivalence_batch_kind CHECK(batch_kind='equivalence'),
 DROP COLUMN community_topic_id, DROP COLUMN assignment_inputs, DROP COLUMN vector_exchanges,
 DROP COLUMN vector_calls, DROP COLUMN vector_reports, DROP COLUMN vector_input;
ALTER TABLE topic_maintenance_sources DROP COLUMN status, DROP COLUMN reason, DROP COLUMN assessment_id,
 DROP COLUMN last_run_id, DROP COLUMN last_assignment_input_hash, DROP COLUMN force_reassessment,
 DROP COLUMN assignment_support, DROP COLUMN failure_dependencies, DROP COLUMN assignment_batch_id,
 DROP COLUMN search_tsv, DROP COLUMN vocabulary_words;
ALTER TABLE topic_maintenance_state DROP COLUMN placement_checkpoint;
ALTER TABLE topic_maintenance_teams DROP COLUMN next_stage;
UPDATE topic_maintenance_teams SET discovery_cursor='', discovery_kind=0, lease_until=NULL, lease_token=NULL,
 next_discovery_at=now();
UPDATE topic_maintenance_runs SET status='incomplete',failure_code='retired_stage',updated_at=now()
 WHERE kind='reassess' AND status IN ('pending','running');
ALTER TABLE topic_record_heads DROP COLUMN names, DROP COLUMN evidence_id, DROP COLUMN topic_id,
 DROP CONSTRAINT topic_record_heads_kind_check, ADD CONSTRAINT equivalence_head_kind CHECK(kind='evidence_group');
ALTER TABLE topic_record_revisions DROP CONSTRAINT topic_record_revisions_kind_check,
 ADD CONSTRAINT equivalence_revision_kind CHECK(kind='evidence_group');

-- Rename in place so ownership, grants, FKs, sequences and policies survive.
ALTER TABLE topic_catalog_heads RENAME TO equivalence_catalog_heads;
ALTER TABLE topic_publications RENAME TO equivalence_publications;
ALTER TABLE topic_record_heads RENAME TO equivalence_record_heads;
ALTER TABLE topic_record_revisions RENAME TO equivalence_record_revisions;
ALTER TABLE topic_source_dependencies RENAME TO equivalence_source_dependencies;
ALTER TABLE topic_maintenance_attempts RENAME TO equivalence_maintenance_attempts;
ALTER TABLE topic_maintenance_batches RENAME TO equivalence_maintenance_batches;
ALTER TABLE topic_maintenance_markers RENAME TO equivalence_maintenance_markers;
ALTER TABLE topic_maintenance_runs RENAME TO equivalence_maintenance_runs;
ALTER TABLE topic_maintenance_sources RENAME TO equivalence_maintenance_sources;
ALTER TABLE topic_maintenance_state RENAME TO equivalence_maintenance_state;
ALTER TABLE topic_maintenance_teams RENAME TO equivalence_maintenance_teams;
ALTER TABLE topic_maintenance_windows RENAME TO equivalence_maintenance_windows;
ALTER SEQUENCE topic_publication_revision RENAME TO equivalence_publication_revision;
ALTER SEQUENCE topic_maintenance_marker_seq RENAME TO equivalence_maintenance_marker_seq;

-- Keep long generated names within PostgreSQL's identifier limit, including
-- suffixes distinguishing multiple keys on the same relation.
DO $rename$
DECLARE obj record;
BEGIN
 FOR obj IN SELECT conrelid::regclass AS relation,conname AS name FROM pg_constraint
   WHERE connamespace='public'::regnamespace AND conname LIKE '%topic%' AND conrelid<>0
 LOOP
   EXECUTE format('ALTER TABLE %s RENAME CONSTRAINT %I TO %I',obj.relation,obj.name,replace(obj.name,'topic','group'));
 END LOOP;
 FOR obj IN SELECT indexname AS name FROM pg_indexes WHERE schemaname='public' AND indexname LIKE '%topic%'
 LOOP
   EXECUTE format('ALTER INDEX public.%I RENAME TO %I',obj.name,replace(obj.name,'topic','group'));
 END LOOP;
 FOR obj IN SELECT tgrelid::regclass AS relation,tgname AS name FROM pg_trigger
   WHERE NOT tgisinternal AND tgrelid IN (SELECT oid FROM pg_class WHERE relnamespace='public'::regnamespace)
     AND tgname LIKE '%topic%'
 LOOP
   EXECUTE format('ALTER TRIGGER %I ON %s RENAME TO %I',obj.name,obj.relation,replace(obj.name,'topic','group'));
 END LOOP;
 FOR obj IN SELECT tablename,policyname AS name FROM pg_policies WHERE schemaname='public' AND policyname LIKE '%topic%'
 LOOP
   EXECUTE format('ALTER POLICY %I ON public.%I RENAME TO %I',obj.name,obj.tablename,replace(obj.name,'topic','group'));
 END LOOP;
END $rename$;
CREATE OR REPLACE FUNCTION public.dense_mem_check_feature_payload()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE expected TEXT; n INTEGER;
BEGIN
    SELECT kind INTO expected FROM equivalence_record_revisions WHERE (team_id,shared_space_id,space_generation,record_id,version)=(NEW.team_id,NEW.shared_space_id,NEW.space_generation,NEW.record_id,NEW.version);
    SELECT count(*) INTO n FROM evidence_equivalence_revision_payloads WHERE (team_id,shared_space_id,space_generation,record_id,version)=(NEW.team_id,NEW.shared_space_id,NEW.space_generation,NEW.record_id,NEW.version)
        AND expected='evidence_group' AND body->>'id'=NEW.record_id::text AND (body->>'version')::bigint=NEW.version;
    IF n<>1 OR (SELECT count(*) FROM evidence_equivalence_revision_payloads WHERE (team_id,shared_space_id,space_generation,record_id,version)=(NEW.team_id,NEW.shared_space_id,NEW.space_generation,NEW.record_id,NEW.version))<>1 THEN
        RAISE EXCEPTION 'feature_storage_blocked: missing or mismatched revision payload';
    END IF;
    RETURN NULL;
END $function$;
ALTER FUNCTION dense_mem_enqueue_topic_marker RENAME TO dense_mem_enqueue_equivalence_marker;
CREATE OR REPLACE FUNCTION public.dense_mem_enqueue_equivalence_marker(p_team uuid, p_space uuid, p_generation bigint, p_anchor text, p_id text, p_kind text, p_target text)
 RETURNS void
 LANGUAGE plpgsql
AS $function$
DECLARE shared_id UUID; active_generation BIGINT;
    scoped_writer BOOLEAN:=COALESCE(p_space IS NOT NULL AND p_generation IS NOT NULL AND current_setting('app.tx_mode',true) IN ('team','profile'),false);
BEGIN
    -- Scoped RLS already fences the shared generation of queued work.
    IF scoped_writer THEN
        PERFORM 1 FROM equivalence_maintenance_markers
            WHERE team_id=p_team AND shared_space_id=p_space AND space_generation=p_generation
            AND anchor_kind=p_anchor AND anchor_id=p_id AND cursor=''
            AND target_kind IS NOT DISTINCT FROM p_kind AND target_id IS NOT DISTINCT FROM p_target
            FOR UPDATE;
        IF FOUND THEN RETURN; END IF;
    END IF;
    SELECT space.id,space.generation INTO shared_id,active_generation FROM memory_spaces AS space
        JOIN teams AS team ON team.id=space.team_id AND team.status='active' AND team.deleted_at IS NULL
        WHERE space.team_id=p_team AND space.kind='team_shared' AND space.lifecycle_state='active'
        AND (p_space IS NULL OR space.id=p_space) AND (p_generation IS NULL OR space.generation=p_generation);
    IF shared_id IS NULL THEN RETURN; END IF;
    -- Lock coalesced work so a writer waiting behind consumption recreates its marker.
    IF NOT scoped_writer THEN
        PERFORM 1 FROM equivalence_maintenance_markers
            WHERE team_id=p_team AND shared_space_id=shared_id AND space_generation=active_generation
            AND anchor_kind=p_anchor AND anchor_id=p_id AND cursor=''
            AND target_kind IS NOT DISTINCT FROM p_kind AND target_id IS NOT DISTINCT FROM p_target
            FOR UPDATE;
        IF FOUND THEN RETURN; END IF;
    END IF;
    INSERT INTO equivalence_maintenance_markers(team_id,shared_space_id,space_generation,anchor_kind,anchor_id,target_kind,target_id)
        VALUES(p_team,shared_id,active_generation,p_anchor,p_id,p_kind,p_target)
        ON CONFLICT(team_id,shared_space_id,space_generation,anchor_kind,anchor_id) DO UPDATE
        SET marker_sequence=nextval('equivalence_maintenance_marker_seq'),cursor='',target_kind=EXCLUDED.target_kind,target_id=EXCLUDED.target_id
        WHERE equivalence_maintenance_markers.cursor<>'' OR equivalence_maintenance_markers.target_kind IS DISTINCT FROM EXCLUDED.target_kind
        OR equivalence_maintenance_markers.target_id IS DISTINCT FROM EXCLUDED.target_id;
END $function$;
ALTER FUNCTION dense_mem_guard_topic_allowance RENAME TO dense_mem_guard_equivalence_allowance;
CREATE OR REPLACE FUNCTION public.dense_mem_guard_equivalence_allowance()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
 IF OLD.kind='allowance' OR (TG_OP='UPDATE' AND NEW.kind='allowance') THEN
  RAISE EXCEPTION 'equivalence allowance history is immutable';
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END $function$;
ALTER FUNCTION dense_mem_guard_topic_attempt RENAME TO dense_mem_guard_equivalence_attempt;
CREATE OR REPLACE FUNCTION public.dense_mem_guard_equivalence_attempt()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.estimated_input_tokens IS NULL OR NEW.max_output_tokens IS NULL
     OR NEW.reserved_input<>0 OR NEW.reserved_output<>0 OR NEW.reconciled_at IS NOT NULL
     OR NEW.reported_input IS NOT NULL OR NEW.reported_output IS NOT NULL OR NEW.reported_total IS NOT NULL THEN
   RAISE EXCEPTION 'equivalence spending reservations are retired; record per-call admission';
  END IF;
 ELSIF TG_OP='DELETE' OR OLD.reconciled_at IS NOT NULL OR NEW.reconciled_at IS NULL
    OR ROW(NEW.batch_id,NEW.assessment_id,NEW.attempt,NEW.window_id,NEW.reserved_input,NEW.reserved_output,NEW.admitted_at,NEW.estimated_input_tokens,NEW.max_output_tokens)
       IS DISTINCT FROM ROW(OLD.batch_id,OLD.assessment_id,OLD.attempt,OLD.window_id,OLD.reserved_input,OLD.reserved_output,OLD.admitted_at,OLD.estimated_input_tokens,OLD.max_output_tokens) THEN
  RAISE EXCEPTION 'equivalence admission identity is immutable and terminal usage records once';
 END IF;
 RETURN NEW;
END $function$;
ALTER FUNCTION dense_mem_guard_topic_head RENAME TO dense_mem_guard_equivalence_head;
CREATE OR REPLACE FUNCTION public.dense_mem_guard_equivalence_head()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
 IF TG_OP='DELETE' AND current_setting('app.tx_mode',true)='system'
    AND current_setting('app.team_deletion_id',true) <> ''
    AND dense_mem_deleting_team((to_jsonb(OLD)->>'team_id')::uuid) THEN RETURN OLD; END IF;
    IF TG_OP='DELETE' THEN RAISE EXCEPTION 'organization heads cannot be deleted'; END IF;
    IF NEW.team_id<>OLD.team_id OR NEW.shared_space_id<>OLD.shared_space_id OR NEW.space_generation<>OLD.space_generation THEN
        RAISE EXCEPTION 'organization head scope is immutable';
    END IF;
    IF TG_TABLE_NAME='equivalence_catalog_heads' THEN
        IF NEW.revision<>OLD.revision+1 THEN RAISE EXCEPTION 'catalog revision must advance once'; END IF;
    ELSIF NEW.record_id<>OLD.record_id OR NEW.kind<>OLD.kind OR NEW.version<>OLD.version+1 THEN
        RAISE EXCEPTION 'record identity is immutable and version must advance once';
    END IF;
    RETURN NEW;
END $function$;
ALTER FUNCTION dense_mem_guard_topic_window RENAME TO dense_mem_guard_equivalence_window;
CREATE OR REPLACE FUNCTION public.dense_mem_guard_equivalence_window()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
 IF TG_OP='INSERT' THEN
  IF COALESCE((NEW.policy->>'context_window_tokens')::bigint,0) NOT BETWEEN 1 AND 1000000000
     OR NEW.policy ? 'input_tokens' OR NEW.policy ? 'output_tokens'
     OR ROW(NEW.charged_input,NEW.charged_output,NEW.reported_input,NEW.reported_output,NEW.reserved_input,NEW.reserved_output,NEW.additional_input,NEW.additional_output,NEW.overrun)
        IS DISTINCT FROM ROW(0::bigint,0::bigint,0::bigint,0::bigint,0::bigint,0::bigint,0::bigint,0::bigint,false) THEN
   RAISE EXCEPTION 'equivalence spending budgets are retired; configure per-call context capacity';
  END IF;
 ELSIF TG_OP='DELETE' OR NEW IS DISTINCT FROM OLD THEN
  RAISE EXCEPTION 'equivalence window identity, policy and historical accounting are immutable';
 END IF;
 RETURN NEW;
END $function$;
ALTER FUNCTION dense_mem_insert_topic_revision RENAME TO dense_mem_insert_equivalence_revision;
CREATE OR REPLACE FUNCTION public.dense_mem_insert_equivalence_revision(team uuid, space uuid, generation bigint, publication uuid, payload jsonb)
 RETURNS void
 LANGUAGE plpgsql
AS $function$
BEGIN
    INSERT INTO equivalence_record_revisions(team_id,shared_space_id,space_generation,record_id,version,kind,publication_id,retired,fingerprint)
        VALUES(team,space,generation,(payload->>'id')::uuid,(payload->>'version')::bigint,payload->>'kind',publication,(payload->>'retired')::boolean,payload->>'fingerprint');
    INSERT INTO evidence_equivalence_revision_payloads(team_id,shared_space_id,space_generation,record_id,version,body)
        VALUES(team,space,generation,(payload->>'id')::uuid,(payload->>'version')::bigint,payload);
END $function$;
ALTER FUNCTION dense_mem_reject_topic_allowance RENAME TO dense_mem_reject_equivalence_allowance;
CREATE OR REPLACE FUNCTION public.dense_mem_reject_equivalence_allowance()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
 IF NEW.kind='allowance' THEN RAISE EXCEPTION 'equivalence allowance grants are retired'; END IF;
 RETURN NEW;
END $function$;
ALTER FUNCTION dense_mem_topic_dirty_evidence_fragments RENAME TO dense_mem_equivalence_dirty_evidence_fragments;
CREATE OR REPLACE FUNCTION public.dense_mem_equivalence_dirty_evidence_fragments()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$DECLARE row_value evidence_fragments%ROWTYPE; BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
            IF TG_OP='UPDATE' AND ROW(NEW.content_hash,NEW.content,NEW.authority,NEW.labels,NEW.metadata,NEW.source_revision_id) IS NOT DISTINCT FROM ROW(OLD.content_hash,OLD.content,OLD.authority,OLD.labels,OLD.metadata,OLD.source_revision_id) THEN RETURN NEW; END IF;
            IF TG_OP='DELETE' THEN row_value:=OLD; ELSE row_value:=NEW; END IF;

            PERFORM dense_mem_enqueue_equivalence_marker(row_value.team_id,row_value.space_id,row_value.space_generation,'evidence_fragments',row_value.fragment_id::text,'evidence',row_value.fragment_id::text);
            RETURN row_value; END$function$;
ALTER FUNCTION dense_mem_topic_dirty_evidence_lifecycle_events RENAME TO dense_mem_equivalence_dirty_evidence_lifecycle_events;
CREATE OR REPLACE FUNCTION public.dense_mem_equivalence_dirty_evidence_lifecycle_events()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$DECLARE row_value evidence_lifecycle_events%ROWTYPE; BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
            IF TG_OP='UPDATE' AND ROW(NEW.target_fragment_id) IS NOT DISTINCT FROM ROW(OLD.target_fragment_id) THEN RETURN NEW; END IF;
            IF TG_OP='DELETE' THEN row_value:=OLD; ELSE row_value:=NEW; END IF;

            PERFORM dense_mem_enqueue_equivalence_marker(row_value.team_id,row_value.space_id,row_value.space_generation,'evidence_lifecycle_events',row_value.lifecycle_event_id::text,'evidence',row_value.target_fragment_id::text);
            RETURN row_value; END$function$;
ALTER FUNCTION dense_mem_topic_dirty_evidence_occurrences RENAME TO dense_mem_equivalence_dirty_evidence_occurrences;
CREATE OR REPLACE FUNCTION public.dense_mem_equivalence_dirty_evidence_occurrences()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$DECLARE row_value evidence_occurrences%ROWTYPE; BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
            IF TG_OP='UPDATE' AND ROW(NEW.canonical_fragment_id,NEW.owner_profile_id,NEW.content_hash) IS NOT DISTINCT FROM ROW(OLD.canonical_fragment_id,OLD.owner_profile_id,OLD.content_hash) THEN RETURN NEW; END IF;
            IF TG_OP='DELETE' THEN row_value:=OLD; ELSE row_value:=NEW; END IF;

            PERFORM dense_mem_enqueue_equivalence_marker(row_value.team_id,row_value.space_id,row_value.space_generation,'evidence_occurrences',row_value.occurrence_id::text,'evidence',row_value.canonical_fragment_id::text);
            RETURN row_value; END$function$;
ALTER FUNCTION dense_mem_topic_dirty_evidence_quarantines RENAME TO dense_mem_equivalence_dirty_evidence_quarantines;
CREATE OR REPLACE FUNCTION public.dense_mem_equivalence_dirty_evidence_quarantines()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$DECLARE row_value evidence_quarantines%ROWTYPE; BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
            IF TG_OP='UPDATE' AND ROW(NEW.status,NEW.fragment_id) IS NOT DISTINCT FROM ROW(OLD.status,OLD.fragment_id) THEN RETURN NEW; END IF;
            IF TG_OP='DELETE' THEN row_value:=OLD; ELSE row_value:=NEW; END IF;

            PERFORM dense_mem_enqueue_equivalence_marker(row_value.team_id,row_value.space_id,row_value.space_generation,'evidence_quarantines',row_value.quarantine_id::text,'evidence',row_value.fragment_id::text);
            RETURN row_value; END$function$;
ALTER FUNCTION dense_mem_topic_dirty_evidence_sources RENAME TO dense_mem_equivalence_dirty_evidence_sources;
CREATE OR REPLACE FUNCTION public.dense_mem_equivalence_dirty_evidence_sources()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$DECLARE row_value evidence_sources%ROWTYPE; BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
            IF TG_OP='UPDATE' AND ROW(NEW.current_revision_id) IS NOT DISTINCT FROM ROW(OLD.current_revision_id) THEN RETURN NEW; END IF;
            IF TG_OP='DELETE' THEN row_value:=OLD; ELSE row_value:=NEW; END IF;

            PERFORM dense_mem_enqueue_equivalence_marker(row_value.team_id,row_value.space_id,row_value.space_generation,'evidence_sources',row_value.source_id::text,'source',row_value.source_id::text);
            RETURN row_value; END$function$;
ALTER FUNCTION dense_mem_topic_dirty_knowledge_ingests RENAME TO dense_mem_equivalence_dirty_knowledge_ingests;
CREATE OR REPLACE FUNCTION public.dense_mem_equivalence_dirty_knowledge_ingests()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$DECLARE row_value knowledge_ingests%ROWTYPE; BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
            IF TG_OP='UPDATE' AND ROW(NEW.status,NEW.source_summary,NEW.metadata) IS NOT DISTINCT FROM ROW(OLD.status,OLD.source_summary,OLD.metadata) THEN RETURN NEW; END IF;
            IF TG_OP='DELETE' THEN row_value:=OLD; ELSE row_value:=NEW; END IF;

            PERFORM dense_mem_enqueue_equivalence_marker(row_value.team_id,row_value.space_id,row_value.space_generation,'knowledge_ingests',row_value.ingest_id::text,'ingest',row_value.ingest_id::text);
            RETURN row_value; END$function$;
ALTER FUNCTION dense_mem_topic_dirty_memory_spaces RENAME TO dense_mem_equivalence_dirty_memory_spaces;
CREATE OR REPLACE FUNCTION public.dense_mem_equivalence_dirty_memory_spaces()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$DECLARE row_value memory_spaces%ROWTYPE; BEGIN
            IF TG_OP='UPDATE' AND ROW(NEW.generation,NEW.lifecycle_state) IS NOT DISTINCT FROM ROW(OLD.generation,OLD.lifecycle_state) THEN RETURN NEW; END IF;
            IF TG_OP='DELETE' THEN row_value:=OLD; ELSE row_value:=NEW; END IF;
            IF TG_OP='DELETE' THEN RETURN row_value; END IF;
            PERFORM dense_mem_enqueue_equivalence_marker(row_value.team_id,row_value.id,row_value.generation,'memory_spaces',row_value.id::text,'space',row_value.id::text);
            RETURN row_value; END$function$;
ALTER FUNCTION dense_mem_topic_dirty_teams RENAME TO dense_mem_equivalence_dirty_teams;
CREATE OR REPLACE FUNCTION public.dense_mem_equivalence_dirty_teams()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$DECLARE row_value teams%ROWTYPE; BEGIN
            IF TG_OP='UPDATE' AND ROW(NEW.status,NEW.deleted_at) IS NOT DISTINCT FROM ROW(OLD.status,OLD.deleted_at) THEN RETURN NEW; END IF;
            IF TG_OP='DELETE' THEN row_value:=OLD; ELSE row_value:=NEW; END IF;
            IF TG_OP='DELETE' THEN RETURN row_value; END IF;
            PERFORM dense_mem_enqueue_equivalence_marker(row_value.id,NULL::uuid,NULL::bigint,'teams',row_value.id::text,'team',row_value.id::text);
            RETURN row_value; END$function$;
ALTER TABLE historical_organization_assessments RENAME TO historical_group_assessments;

-- A CHECK calling dense_mem_team_shared_space depends on another table's
-- contents during COPY. In a logical restore the group tables can load first.
-- A real foreign key checks the complete restored data in the post-data phase.
-- The existing team/kind lookup is unique because id is the primary key.
DROP INDEX memory_spaces_team_kind_idx;
CREATE UNIQUE INDEX memory_spaces_team_kind_idx ON memory_spaces(team_id,kind,id);
ALTER TABLE equivalence_maintenance_batches DROP CONSTRAINT batch_identity,
 ADD CONSTRAINT batch_identity CHECK (shared_space_id IS NOT NULL OR status <> 'running');
DO $scopes$
DECLARE entry record;
BEGIN
 FOR entry IN SELECT * FROM (VALUES
   ('equivalence_catalog_heads', 'group_catalog_heads_check', 'group_catalog_heads_team_id_shared_space_id_fkey', 'RESTRICT'),
   ('equivalence_maintenance_markers', 'group_maintenance_markers_check', 'group_maintenance_markers_team_id_shared_space_id_fkey', 'CASCADE'),
   ('equivalence_maintenance_sources', 'group_maintenance_sources_check', 'group_maintenance_sources_team_id_shared_space_id_fkey', 'CASCADE'),
   ('equivalence_maintenance_teams', 'group_maintenance_teams_check', 'group_maintenance_teams_team_id_shared_space_id_fkey', 'CASCADE'),
   ('equivalence_maintenance_batches', NULL, 'batch_live_space', 'NO ACTION'),
   ('evidence_equivalence_outcomes', 'historical_organization_assessments_check', 'evidence_equivalence_outcomes_team_id_shared_space_id_fkey', 'RESTRICT'),
   ('historical_group_assessments', 'historical_organization_assessments_check', 'historical_organization_assessments_team_id_shared_spa_f83cbc5a', 'RESTRICT')
 ) AS refs(relation, old_check, old_fk, on_delete)
 LOOP
   IF entry.old_check IS NOT NULL THEN
     EXECUTE format('ALTER TABLE public.%I DROP CONSTRAINT %I',entry.relation,entry.old_check);
   END IF;
   EXECUTE format('ALTER TABLE public.%I DROP CONSTRAINT %I,
     ADD COLUMN shared_space_kind text NOT NULL DEFAULT ''team_shared'' CHECK (shared_space_kind=''team_shared''),
     ADD CONSTRAINT group_shared_space FOREIGN KEY(team_id,shared_space_kind,shared_space_id)
       REFERENCES public.memory_spaces(team_id,kind,id) ON DELETE %s',entry.relation,entry.old_fk,entry.on_delete);
 END LOOP;
END $scopes$;

CREATE TRIGGER equivalence_record_head_guard BEFORE DELETE OR UPDATE ON equivalence_record_heads
 FOR EACH ROW EXECUTE FUNCTION dense_mem_guard_equivalence_head();
CREATE TRIGGER equivalence_attempt_guard BEFORE DELETE OR UPDATE ON equivalence_maintenance_attempts
 FOR EACH ROW EXECUTE FUNCTION dense_mem_guard_equivalence_attempt();
CREATE TRIGGER equivalence_source_dependencies_append_only BEFORE DELETE OR UPDATE ON equivalence_source_dependencies
 FOR EACH ROW EXECUTE FUNCTION prevent_append_only_mutation();
CREATE TRIGGER equivalence_record_revisions_append_only BEFORE DELETE OR UPDATE ON equivalence_record_revisions
 FOR EACH ROW EXECUTE FUNCTION prevent_append_only_mutation();
CREATE TRIGGER equivalence_publications_append_only BEFORE DELETE OR UPDATE ON equivalence_publications
 FOR EACH ROW EXECUTE FUNCTION prevent_append_only_mutation();
CREATE TRIGGER historical_group_assessments_append_only BEFORE DELETE OR UPDATE ON historical_group_assessments
 FOR EACH ROW EXECUTE FUNCTION prevent_append_only_mutation();
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'Evidence grouping separation is irreversible'; END $$;
-- +goose StatementEnd
