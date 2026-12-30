-- Lock/rewrite impact: offline fenced transition. ACCESS EXCLUSIVE on application
-- tables, no content rewrite. The receipt timestamp and dropped columns are metadata
-- changes. Validation scans the local job, privacy and Topic batch inventories.
-- RLS impact: all new records are forced-RLS, system-only. The deletion marker
-- is visible to the deleting transaction only for the duration of its write.
-- Backfill: keep historical identities in place. No memory is erased at upgrade.
-- Backward compatibility: old servers reject the new journal and transfer schema.
-- Rollback: restore the verified backup before reopening writers, else repair forward.
-- +goose Up
-- +goose StatementBegin
SET LOCAL search_path = public;
SET LOCAL app.tx_mode = 'system';

-- No live hold state survives. Keep the original keys for historical checks,
-- including imported identities. A NULL released_at means retired at cutover.
DROP POLICY session_submission_diagnostics_retention ON session_submission_diagnostics;
CREATE POLICY session_submission_diagnostics_retention ON session_submission_diagnostics
 FOR DELETE USING (current_setting('app.tx_mode',true)='system'
   AND current_setting('app.session_diagnostic_purge',true)='true' AND expires_at <= clock_timestamp());
DROP TRIGGER team_transfer_write_guard ON private_memory_legal_holds;
DROP POLICY private_memory_legal_holds_system_access ON private_memory_legal_holds;
DROP INDEX private_memory_legal_holds_active_unique;
-- Keep the original relation identity as an immutable receipt and empty wire slot.
ALTER TABLE private_memory_legal_holds DROP CONSTRAINT private_memory_legal_holds_team_id_space_id_fkey,
 DROP COLUMN actor_class, DROP COLUMN reason_code,
 ADD COLUMN retired_at timestamptz NOT NULL DEFAULT transaction_timestamp();
CREATE POLICY historical_read ON private_memory_legal_holds FOR SELECT USING (current_setting('app.tx_mode',true) IN ('system','migration'));
ALTER TABLE remember_attempt_diagnostics DROP COLUMN retained_by_legal_hold;
ALTER TABLE remember_invocation_diagnostics DROP COLUMN retained_by_legal_hold;
ALTER TABLE remember_failure_artifacts DROP COLUMN retained_by_legal_hold;
DO $$
DECLARE rel regclass;
BEGIN
 FOR rel IN SELECT tgrelid::regclass FROM pg_trigger
   WHERE tgfoid='public.dense_mem_guard_private_hold()'::regprocedure
 LOOP
   EXECUTE format('DROP TRIGGER private_memory_held_deletion ON %s',rel);
 END LOOP;
END $$;
DROP FUNCTION dense_mem_guard_private_hold();
DROP FUNCTION dense_mem_private_space_held(uuid,uuid);

-- Do not retain names, key material, settings or content in deletion receipts.
CREATE TABLE team_deletions (
 team_id uuid PRIMARY KEY, deletion_id uuid NOT NULL UNIQUE,
 deleted_at timestamptz NOT NULL DEFAULT transaction_timestamp(),
 deleting_xid xid8 NOT NULL DEFAULT pg_current_xact_id(),
 audit_expired_at timestamptz, expired_sealed_count bigint, expired_proof_sha256 text,
 CHECK ((audit_expired_at IS NULL AND expired_sealed_count IS NULL AND expired_proof_sha256 IS NULL)
     OR (audit_expired_at IS NOT NULL AND expired_sealed_count IS NOT NULL AND expired_sealed_count>=0
         AND (expired_proof_sha256 IS NULL OR expired_proof_sha256 ~ '^[0-9a-f]{64}$')))
);
ALTER TABLE team_deletions ENABLE ROW LEVEL SECURITY;
ALTER TABLE team_deletions FORCE ROW LEVEL SECURITY;
CREATE POLICY receipt_read ON team_deletions FOR SELECT USING (current_setting('app.tx_mode',true) IN ('system','migration'));
-- Only the audit expiry trigger can replace the expiring event with proof.
CREATE POLICY receipt_audit_expiry ON team_deletions FOR UPDATE USING (
 current_setting('app.tx_mode',true)='system' AND current_setting('app.audit_retention',true)='on'
 AND pg_trigger_depth()=1 AND audit_expired_at IS NULL)
 WITH CHECK (pg_trigger_depth()=1 AND audit_expired_at IS NOT NULL);
CREATE POLICY receipt_insert ON team_deletions FOR INSERT WITH CHECK (
 current_setting('app.tx_mode',true)='system' AND team_id=nullif(current_setting('app.current_team_id',true),'')::uuid
 AND audit_expired_at IS NULL AND deleting_xid=pg_current_xact_id() AND EXISTS (SELECT FROM teams t WHERE t.id=team_deletions.team_id AND t.deleted_at IS NOT NULL));

CREATE FUNCTION dense_mem_deleting_team(t uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT current_setting('app.tx_mode',true)='system'
 AND t=nullif(current_setting('app.current_team_id',true),'')::uuid
 AND EXISTS(SELECT FROM public.team_deletions d WHERE d.team_id=t AND d.deleting_xid=pg_current_xact_id_if_assigned()
 AND d.deletion_id=nullif(current_setting('app.team_deletion_id',true),'')::uuid)
$$;
CREATE TABLE retired_memory_spaces (
 team_id uuid NOT NULL REFERENCES team_deletions, space_id uuid PRIMARY KEY,
 owner_membership_id uuid, generation bigint NOT NULL, migration_archive boolean NOT NULL
);
CREATE TABLE retired_team_memberships (
 team_id uuid NOT NULL REFERENCES team_deletions, id uuid PRIMARY KEY, actor_identity_id uuid NOT NULL
);
CREATE TABLE retired_ownership_aliases (
 team_id uuid NOT NULL REFERENCES team_deletions, legacy_owner_id uuid NOT NULL,
 canonical_identity_id uuid NOT NULL, PRIMARY KEY(team_id,legacy_owner_id)
);
DO $$
DECLARE rel text;
BEGIN
 FOREACH rel IN ARRAY ARRAY['retired_memory_spaces','retired_team_memberships','retired_ownership_aliases'] LOOP
   EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY',rel);
   EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY',rel);
   EXECUTE format('CREATE POLICY proof_read ON %I FOR SELECT USING (current_setting(''app.tx_mode'',true) IN (''system'',''migration''))',rel);
   EXECUTE format('CREATE POLICY proof_insert ON %I FOR INSERT WITH CHECK (dense_mem_deleting_team(team_id))',rel);
 END LOOP;
END $$;

-- Every row with a retained payload is bound to an immutable conversion key.
-- No text, key material or live entitlement is copied into these receipts.
CREATE TABLE retained_team_records (
 team_id uuid NOT NULL REFERENCES team_deletions,
 record_id uuid PRIMARY KEY REFERENCES private_memory_migration_records,
 disposition text NOT NULL CHECK (disposition IN ('human','mixed','child','support')),
 human_memberships uuid[] NOT NULL CHECK (cardinality(human_memberships)>0)
);
CREATE INDEX retained_records_by_team ON retained_team_records(team_id);
CREATE TABLE detached_memory_links (
 team_id uuid NOT NULL REFERENCES team_deletions, relation_name text NOT NULL,
 row_id uuid NOT NULL, link_name text NOT NULL, target_id uuid NOT NULL,
 PRIMARY KEY(team_id,relation_name,row_id,link_name)
);
DO $$
DECLARE rel text;
BEGIN
 FOREACH rel IN ARRAY ARRAY['retained_team_records','detached_memory_links'] LOOP
   EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY',rel);
   EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY',rel);
   EXECUTE format('CREATE POLICY proof_read ON %I FOR SELECT USING (current_setting(''app.tx_mode'',true) IN (''system'',''migration''))',rel);
   EXECUTE format('CREATE POLICY proof_insert ON %I FOR INSERT WITH CHECK (dense_mem_deleting_team(team_id))',rel);
 END LOOP;
END $$;

-- Capture only absences already admitted at the validated historical prefix.
-- The legacy converter did not keep the graph subtype in the mapping.
CREATE TABLE migration_record_omissions (
 record_id uuid PRIMARY KEY REFERENCES private_memory_migration_records,
 team_id uuid NOT NULL, source_table text NOT NULL CHECK(source_table IN ('audit_log','search_documents')),
 destination_key jsonb NOT NULL, destination_space_id uuid NOT NULL,
 transfer_job_id uuid
);
ALTER TABLE migration_record_omissions ENABLE ROW LEVEL SECURITY;
ALTER TABLE migration_record_omissions FORCE ROW LEVEL SECURITY;
CREATE POLICY omission_read ON migration_record_omissions FOR SELECT
 USING (current_setting('app.tx_mode',true) IN ('system','migration'));
CREATE POLICY omission_baseline ON migration_record_omissions FOR INSERT WITH CHECK (current_setting('app.tx_mode',true)='system');
INSERT INTO migration_record_omissions
 SELECT m.record_id,m.team_id,m.source_table,m.destination_key,m.destination_space_id,NULL
 FROM private_memory_migration_records m
 WHERE m.completed AND (
 (m.source_table='audit_log' AND NOT EXISTS(SELECT FROM audit_log a WHERE a.id=(m.destination_key->>0)::uuid)
  AND NOT EXISTS(SELECT FROM team_transfer_history h WHERE h.team_id=m.team_id AND h.source_event_id=(m.destination_key->>0)::uuid))
 OR (m.source_table='search_documents' AND m.purged_at IS NULL AND NOT EXISTS(SELECT FROM search_documents d
   WHERE d.team_id=m.team_id AND d.search_document_id=(m.destination_key->>1)::uuid)));
DROP POLICY omission_baseline ON migration_record_omissions;
CREATE POLICY omission_import ON migration_record_omissions FOR INSERT WITH CHECK (
 dense_mem_transfer_staging_team(team_id) AND transfer_job_id=NULLIF(current_setting('app.transfer_job_id',true),'')::uuid
 AND EXISTS (SELECT FROM team_transfer_jobs j WHERE j.id=transfer_job_id AND j.team_id=migration_record_omissions.team_id AND j.direction='destination'));

-- Record only actual removals. A scrubbed event may have lost its space
-- link and its mapping may already be closed. Keep the original mapping
-- space and match the immutable event key. Join once per retention batch.
CREATE POLICY omission_expiry ON migration_record_omissions FOR INSERT WITH CHECK (
 pg_trigger_depth()=1 AND current_setting('app.tx_mode',true)='system'
 AND current_setting('app.audit_retention',true)='on'
 AND source_table='audit_log' AND transfer_job_id IS NULL);
CREATE FUNCTION public.dense_mem_record_audit_expiry() RETURNS trigger
 LANGUAGE plpgsql SET search_path=pg_catalog,public AS $$
BEGIN
 INSERT INTO migration_record_omissions(record_id,team_id,source_table,destination_key,destination_space_id)
 SELECT m.record_id,m.team_id,m.source_table,m.destination_key,m.destination_space_id
 FROM expired_events e JOIN private_memory_migration_records m
   ON m.team_id=e.team_id AND m.destination_key=jsonb_build_array(e.id)
 WHERE m.completed AND m.source_table='audit_log'
   AND (m.destination_space_id=e.memory_space_id OR (e.memory_space_id IS NULL AND m.purged_at IS NOT NULL));
 RETURN NULL;
END;
$$;
CREATE TRIGGER record_audit_expiry AFTER DELETE ON audit_log
 REFERENCING OLD TABLE AS expired_events FOR EACH STATEMENT
 EXECUTE FUNCTION dense_mem_record_audit_expiry();

-- The following ledgers outlive the live identities. Keep the original
-- immutable keys and verify them against live and retired identities.
ALTER TABLE private_memory_erased_operations DROP CONSTRAINT private_memory_erased_operations_team_id_fkey;
ALTER TABLE private_memory_erasure_operations
 DROP CONSTRAINT private_memory_erasure_operations_team_id_fkey,
 DROP CONSTRAINT private_memory_erasure_operations_team_id_space_id_fkey,
 DROP CONSTRAINT private_memory_erasure_operations_legacy_source_space_id_fkey;
ALTER TABLE private_memory_migration_records
 DROP CONSTRAINT private_memory_mapping_destination_team_fk,
 DROP CONSTRAINT private_memory_mapping_membership_team_fk,
 DROP CONSTRAINT private_memory_mapping_source_team_fk,
 DROP CONSTRAINT private_memory_migration_records_destination_membership_id_fkey,
 DROP CONSTRAINT private_memory_migration_records_destination_space_id_fkey,
 DROP CONSTRAINT private_memory_migration_records_source_space_id_fkey,
 DROP CONSTRAINT private_memory_migration_records_team_id_fkey;
ALTER TABLE team_transfer_history DROP CONSTRAINT team_transfer_history_team_id_fkey;
ALTER TABLE usage_metric_buckets DROP CONSTRAINT usage_metric_buckets_team_id_fkey,
 DROP CONSTRAINT usage_metric_buckets_key_id_fkey;
ALTER TABLE usage_credential_buckets DROP CONSTRAINT usage_credential_buckets_team_id_fkey;
ALTER TABLE topic_maintenance_batches
 DROP CONSTRAINT topic_maintenance_batches_team_id_shared_space_id_fkey,
 DROP CONSTRAINT topic_maintenance_batches_check,
 ALTER COLUMN shared_space_id DROP NOT NULL,
 ADD CONSTRAINT batch_live_space FOREIGN KEY (team_id,shared_space_id) REFERENCES memory_spaces(team_id,id),
 ADD CONSTRAINT batch_identity CHECK (CASE WHEN shared_space_id IS NULL THEN status <> 'running'
       ELSE shared_space_id=dense_mem_team_shared_space(team_id) END);

-- Late accounting may still update counters, but only the deletion transaction
-- can detach a batch from its original shared space.
CREATE FUNCTION dense_mem_guard_batch_space() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' AND OLD.shared_space_id IS NOT NULL AND NEW.team_id=OLD.team_id
    AND dense_mem_deleting_team(OLD.team_id) AND EXISTS (
      SELECT FROM retired_memory_spaces r WHERE r.team_id=OLD.team_id
      AND r.space_id=OLD.shared_space_id AND r.owner_membership_id IS NULL) THEN
   RETURN NEW;
 END IF;
 RAISE EXCEPTION 'required batch space' USING ERRCODE='23502';
END $$;
CREATE TRIGGER require_batch_space BEFORE INSERT OR UPDATE OF team_id,shared_space_id ON topic_maintenance_batches
 FOR EACH ROW WHEN (NEW.shared_space_id IS NULL) EXECUTE FUNCTION dense_mem_guard_batch_space();

-- Normal writes cannot attach history to a non-existent or unrelated owner.
CREATE FUNCTION dense_mem_check_recorded_owner() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE row_data jsonb:=to_jsonb(NEW); sid uuid; mid uuid;
BEGIN
 IF NOT EXISTS(SELECT FROM teams WHERE id=NEW.team_id)
    AND NOT EXISTS(SELECT FROM team_deletions WHERE team_id=NEW.team_id) THEN
   RAISE EXCEPTION 'missing team identity' USING ERRCODE='23503';
 END IF;
 FOREACH sid IN ARRAY ARRAY[(row_data->>'space_id')::uuid,(row_data->>'source_space_id')::uuid,
    (row_data->>'legacy_source_space_id')::uuid,(row_data->>'destination_space_id')::uuid] LOOP
   IF sid IS NOT NULL AND NOT EXISTS(SELECT FROM memory_spaces WHERE team_id=NEW.team_id AND id=sid)
    AND NOT EXISTS(SELECT FROM retired_memory_spaces WHERE team_id=NEW.team_id AND space_id=sid) THEN
     RAISE EXCEPTION 'missing space identity' USING ERRCODE='23503';
   END IF;
 END LOOP;
 mid:=(row_data->>'destination_membership_id')::uuid;
 IF mid IS NOT NULL AND NOT EXISTS(SELECT FROM team_memberships WHERE team_id=NEW.team_id AND id=mid)
   AND NOT EXISTS(SELECT FROM retired_team_memberships WHERE team_id=NEW.team_id AND id=mid) THEN
   RAISE EXCEPTION 'missing membership identity' USING ERRCODE='23503';
 END IF;
 IF TG_TABLE_NAME='usage_metric_buckets' AND NOT EXISTS(SELECT FROM ownership_aliases
      WHERE team_id=NEW.team_id AND legacy_owner_id=(row_data->>'key_id')::uuid)
    AND NOT EXISTS(SELECT FROM retired_ownership_aliases WHERE team_id=NEW.team_id AND legacy_owner_id=(row_data->>'key_id')::uuid) THEN
    RAISE EXCEPTION 'missing usage owner' USING ERRCODE='23503';
 END IF;
 RETURN NEW;
END $$;
DO $$
DECLARE rel text;
BEGIN
 FOREACH rel IN ARRAY ARRAY['private_memory_erased_operations','private_memory_erasure_operations',
 'private_memory_migration_records','team_transfer_history','usage_metric_buckets','usage_credential_buckets'] LOOP
   EXECUTE format('CREATE TRIGGER verify_recorded_owner BEFORE INSERT OR UPDATE ON %I FOR EACH ROW EXECUTE FUNCTION dense_mem_check_recorded_owner()',rel);
 END LOOP;
END $$;

-- Keep the original audit event. Only its recoverable payload may be removed.
CREATE POLICY local_delete_scrub ON audit_log FOR UPDATE USING (dense_mem_deleting_team(team_id))
 WITH CHECK (dense_mem_deleting_team(team_id));
CREATE POLICY local_delete_scrub ON historical_topic_marker_dispositions FOR UPDATE
 USING (dense_mem_deleting_team(team_id)) WITH CHECK (dense_mem_deleting_team(team_id) AND original_marker='{}'::jsonb);

DO $$
DECLARE rel text;
BEGIN
 FOREACH rel IN ARRAY ARRAY[
 'community_placement_outcomes','evidence_equivalence_draft_payloads','evidence_equivalence_outcomes',
 'evidence_equivalence_revision_payloads','evidence_equivalences','historical_organization_assessments',
 'historical_topic_override_draft_payloads','historical_topic_override_revision_payloads',
 'topic_assignment_outcomes','topic_catalog_heads','topic_draft_envelopes','topic_draft_heads','topic_draft_payloads',
 'topic_draft_revisions','topic_embeddings','topic_membership_draft_payloads','topic_membership_revision_payloads',
 'topic_memberships','topic_publications','topic_record_heads','topic_record_revisions','topic_revision_dependencies',
 'topic_revision_payloads','topic_source_dependencies','topics','search_projection_generations',
 'remember_invocation_diagnostics','remember_attempt_diagnostics','remember_failure_artifacts','remember_attempts',
 'remember_attempt_events','semantic_assessments'] LOOP
   EXECUTE format('CREATE POLICY local_team_purge ON %I FOR DELETE USING (dense_mem_deleting_team(team_id))',rel);
 END LOOP;
END $$;

-- A deletion rebases surviving human rows without creating a fictitious
-- processing claim. The existing generation trigger still checks every field.
DO $$
DECLARE rel regclass;
BEGIN
 FOR rel IN SELECT polrelid::regclass FROM pg_policy
   WHERE polname='private_memory_generation_rebase' AND polrelid IN
    (SELECT oid FROM pg_class WHERE relnamespace='public'::regnamespace)
 LOOP
  EXECUTE format($policy$CREATE POLICY local_delete_rebase ON %s FOR UPDATE
    USING (dense_mem_deleting_team(team_id)
      AND space_id=nullif(current_setting('app.private_erasure_rebase_space_id',true),'')::uuid)
    WITH CHECK (dense_mem_deleting_team(team_id)
      AND space_id=nullif(current_setting('app.private_erasure_rebase_space_id',true),'')::uuid
      AND space_generation=dense_mem_active_space_generation(team_id,space_id))$policy$,rel);
 END LOOP;
END $$;

-- Opaque diagnostic captures supply no structured attribution.
CREATE FUNCTION dense_mem_citation_payload(payload bytea) RETURNS jsonb
 LANGUAGE plpgsql IMMUTABLE STRICT AS $$
BEGIN
 RETURN convert_from(payload,'UTF8')::jsonb;
EXCEPTION WHEN data_exception THEN RETURN NULL;
END $$;

-- Keep normal references mandatory. An archived child can lose exactly one
-- live pointer per update, after recording its historical target in this XID.
CREATE FUNCTION dense_mem_detaching_link(prior jsonb, proposed jsonb) RETURNS boolean
LANGUAGE sql STABLE AS $$
 SELECT dense_mem_deleting_team((prior->>'team_id')::uuid)
 AND EXISTS (SELECT FROM detached_memory_links receipt
  WHERE receipt.team_id=(prior->>'team_id')::uuid
    AND receipt.row_id=(prior->>CASE receipt.relation_name
      WHEN 'semantic_assessments' THEN 'semantic_assessment_id'
      WHEN 'remember_attempt_diagnostics' THEN 'diagnostic_id'
      WHEN 'remember_failure_artifacts' THEN 'artifact_id'
      WHEN 'evidence_conflict_positions' THEN 'position_id'
      WHEN 'evidence_occurrences' THEN 'occurrence_id'
      WHEN 'evidence_security_events' THEN 'security_event_id' END)::uuid
    AND prior->>receipt.link_name=receipt.target_id::text
    AND proposed=jsonb_set(prior,ARRAY[receipt.link_name],'null'::jsonb))
$$;
CREATE FUNCTION dense_mem_require_live_link() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE old_data jsonb:=to_jsonb(OLD); new_data jsonb:=to_jsonb(NEW);
BEGIN
 IF new_data->>TG_ARGV[1] IS NULL THEN
   IF TG_OP='INSERT' THEN RAISE EXCEPTION 'required live link' USING ERRCODE='23502'; END IF;
   IF old_data->>TG_ARGV[1] IS NOT NULL AND NOT (
     dense_mem_detaching_link(old_data,new_data) AND EXISTS (
     SELECT FROM detached_memory_links r WHERE r.team_id=OLD.team_id AND r.relation_name=TG_TABLE_NAME
     AND r.row_id=(old_data->>TG_ARGV[0])::uuid AND r.link_name=TG_ARGV[1]
     AND r.target_id=(old_data->>TG_ARGV[1])::uuid)) THEN
       RAISE EXCEPTION 'unverified link detachment' USING ERRCODE='23502';
   END IF;
 END IF;
 RETURN NEW;
END $$;
DO $$
DECLARE r record;
BEGIN
 FOR r IN SELECT * FROM (VALUES
 ('semantic_assessments','semantic_assessment_id','attempt_id'),
 ('remember_attempt_diagnostics','diagnostic_id','attempt_id'),
 ('remember_failure_artifacts','artifact_id','attempt_id'),
 ('evidence_conflict_positions','position_id','canonical_evidence_id'),
 ('evidence_conflict_positions','position_id','occurrence_id'),
 ('evidence_occurrences','occurrence_id','canonical_fragment_id'),
 ('evidence_security_events','security_event_id','fragment_id'),
 ('evidence_security_events','security_event_id','occurrence_id')
 ) AS edges(rel,pk,col) LOOP
   EXECUTE format('ALTER TABLE %I ALTER COLUMN %I DROP NOT NULL',r.rel,r.col);
   EXECUTE format('CREATE TRIGGER %I BEFORE INSERT OR UPDATE OF %I ON %I FOR EACH ROW EXECUTE FUNCTION dense_mem_require_live_link(%L,%L)',
     'require_'||r.col,r.col,r.rel,r.pk,r.col);
   EXECUTE format('CREATE POLICY %I ON %I FOR UPDATE USING (dense_mem_deleting_team(team_id)) WITH CHECK (dense_mem_deleting_team(team_id))',
     'detach_'||r.col,r.rel);
 END LOOP;
END $$;

CREATE OR REPLACE FUNCTION public.dense_mem_private_generation_rebase(old_row jsonb, new_row jsonb) RETURNS boolean
    LANGUAGE sql STABLE
    AS $$
 SELECT CASE WHEN nullif(current_setting('app.team_deletion_id',true),'') IS NOT NULL
    AND public.dense_mem_detaching_link(old_row,new_row) THEN true ELSE
 current_setting('app.tx_mode',true)='system'
 AND NULLIF(current_setting('app.private_erasure_rebase_space_id',true),'')::uuid=(old_row->>'space_id')::uuid
 AND (old_row-ARRAY['space_generation','search_tsv'])=(new_row-ARRAY['space_generation','search_tsv'])
 AND (new_row->>'space_generation')::bigint=(old_row->>'space_generation')::bigint+1
 AND EXISTS(SELECT 1 FROM public.memory_spaces space WHERE space.id=(new_row->>'space_id')::uuid AND space.team_id=(old_row->>'team_id')::uuid AND space.kind='private' AND space.lifecycle_state='active' AND space.generation=(new_row->>'space_generation')::bigint)
 AND (public.dense_mem_deleting_team((old_row->>'team_id')::uuid)
      OR EXISTS(SELECT 1 FROM public.private_memory_erasure_operations WHERE id=NULLIF(current_setting('app.private_erasure_operation_id',true),'')::uuid AND status='processing' AND team_id=(old_row->>'team_id')::uuid)
 ) AND public.dense_mem_v3_ready() END;
$$;

CREATE OR REPLACE FUNCTION public.dense_mem_guard_topic_draft() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP='DELETE' AND current_setting('app.tx_mode',true)='system'
    AND current_setting('app.team_deletion_id',true) <> ''
    AND dense_mem_deleting_team((to_jsonb(OLD)->>'team_id')::uuid) THEN RETURN OLD; END IF;
    IF TG_OP = 'DELETE' THEN RAISE EXCEPTION 'ontology drafts cannot be deleted'; END IF;
    IF NEW.team_id <> OLD.team_id OR NEW.shared_space_id <> OLD.shared_space_id
       OR NEW.space_generation <> OLD.space_generation OR NEW.owner_profile_id <> OLD.owner_profile_id
       OR NEW.draft_id <> OLD.draft_id OR NEW.version <> OLD.version + 1 OR OLD.state <> 'open' THEN
        RAISE EXCEPTION 'ontology draft identity is immutable and only open drafts can advance';
    END IF;
    RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION public.dense_mem_guard_topic_head() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP='DELETE' AND current_setting('app.tx_mode',true)='system'
    AND current_setting('app.team_deletion_id',true) <> ''
    AND dense_mem_deleting_team((to_jsonb(OLD)->>'team_id')::uuid) THEN RETURN OLD; END IF;
    IF TG_OP='DELETE' THEN RAISE EXCEPTION 'organization heads cannot be deleted'; END IF;
    IF NEW.team_id<>OLD.team_id OR NEW.shared_space_id<>OLD.shared_space_id OR NEW.space_generation<>OLD.space_generation THEN
        RAISE EXCEPTION 'organization head scope is immutable';
    END IF;
    IF TG_TABLE_NAME='topic_catalog_heads' THEN
        IF NEW.revision<>OLD.revision+1 THEN RAISE EXCEPTION 'catalog revision must advance once'; END IF;
    ELSIF current_setting('app.tx_mode',true)='migration' AND
        (to_jsonb(NEW)-'evidence_id'-'topic_id')=(to_jsonb(OLD)-'evidence_id'-'topic_id') THEN
        RETURN NEW;
    ELSIF NEW.record_id<>OLD.record_id OR NEW.kind<>OLD.kind OR NEW.version<>OLD.version+1 THEN
        RAISE EXCEPTION 'record identity is immutable and version must advance once';
    END IF;
    RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION public.prevent_append_only_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP='DELETE' AND current_setting('app.tx_mode',true)='system'
    AND current_setting('app.team_deletion_id',true) <> ''
    AND dense_mem_deleting_team((to_jsonb(OLD)->>'team_id')::uuid) THEN RETURN OLD; END IF;
    IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode', true) = 'system' THEN
        IF dense_mem_private_generation_rebase(to_jsonb(OLD), to_jsonb(NEW)) THEN RETURN NEW; END IF;
    END IF;
    IF TG_OP = 'DELETE'
       AND current_setting('app.tx_mode', true) = 'system'
       AND (
           NULLIF(current_setting('app.private_erasure_space_id', true), '')::uuid
               = NULLIF(to_jsonb(OLD)->>'space_id', '')::uuid
           OR (
               TG_TABLE_NAME IN ('remember_attempt_events', 'remember_failure_artifacts', 'semantic_assessments')
               AND EXISTS (
                   SELECT 1
                   FROM remember_attempts AS attempt
                   WHERE attempt.team_id = NULLIF(to_jsonb(OLD)->>'team_id', '')::uuid
                     AND attempt.attempt_id = NULLIF(to_jsonb(OLD)->>'attempt_id', '')::uuid
                     AND attempt.owner_profile_id = NULLIF(to_jsonb(OLD)->>'owner_profile_id', '')::uuid
                     AND attempt.space_id = NULLIF(current_setting('app.private_erasure_space_id', true), '')::uuid
               )
           )
           OR (
               TG_TABLE_NAME = 'remember_failure_artifacts'
               AND current_setting('app.remember_failure_artifact_purge', true) = 'true'
           )
           OR (
               TG_TABLE_NAME = 'remember_failure_artifacts'
               AND pg_trigger_depth() > 1
               AND NULLIF(current_setting('app.private_erasure_space_id', true), '') IS NOT NULL
           )
       ) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION '% is append-only: % operations are not allowed', TG_TABLE_NAME, TG_OP;
END;
$$;

CREATE OR REPLACE FUNCTION public.prevent_remember_attempt_diagnostics_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP='DELETE' AND current_setting('app.tx_mode',true)='system'
    AND current_setting('app.team_deletion_id',true) <> ''
    AND dense_mem_deleting_team((to_jsonb(OLD)->>'team_id')::uuid) THEN RETURN OLD; END IF;
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
 IF TG_OP='DELETE' AND current_setting('app.tx_mode',true)='system'
  AND ((current_setting('app.remember_attempt_diagnostic_purge',true)='true' AND OLD.expires_at<=clock_timestamp())
   OR OLD.space_id=NULLIF(current_setting('app.private_erasure_space_id',true),'')::uuid) THEN RETURN OLD; END IF;
 RAISE EXCEPTION '% is append-only: % operations are not allowed',TG_TABLE_NAME,TG_OP;
END $$;

CREATE OR REPLACE FUNCTION public.prevent_remember_invocation_diagnostic_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP='DELETE' AND current_setting('app.tx_mode',true)='system'
    AND current_setting('app.team_deletion_id',true) <> ''
    AND dense_mem_deleting_team((to_jsonb(OLD)->>'team_id')::uuid) THEN RETURN OLD; END IF;
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
 IF TG_OP = 'DELETE'
       AND current_setting('app.tx_mode', true) IN ('system', 'migration')
       AND (
           current_setting('app.remember_attempt_diagnostic_purge', true) = 'true'
           OR current_setting('app.tx_mode', true) = 'migration'
           OR OLD.space_id = NULLIF(current_setting('app.private_erasure_space_id', true), '')::uuid
       ) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'remember_invocation_diagnostics is append-only: % operations are not allowed', TG_OP;
END;
$$;

CREATE OR REPLACE FUNCTION public.dense_mem_guard_session_diagnostic() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
    IF TG_OP = 'DELETE' AND current_setting('app.tx_mode', true) = 'system' THEN
        IF NULLIF(current_setting('app.private_erasure_space_id', true), '')::uuid = OLD.space_id THEN
            RETURN OLD;
        END IF;
        IF current_setting('app.session_diagnostic_purge', true) = 'true'
           AND OLD.expires_at <= clock_timestamp()
 THEN
            RETURN OLD;
        END IF;
    END IF;
    RAISE EXCEPTION 'session diagnostics are immutable except for expired retention or private erasure';
END $$;

-- Keep audit expiry and transfer protections after private hold retirement.
CREATE OR REPLACE FUNCTION public.dense_mem_audit_retention_ready(event_id uuid, team uuid, space uuid)
RETURNS boolean LANGUAGE plpgsql SET search_path = pg_catalog, public AS $$
DECLARE
    affected uuid[];
BEGIN
    -- A transaction-wide snapshot could miss a hold committed before the locks.
    IF current_setting('transaction_isolation') <> 'read committed'
       OR current_setting('app.tx_mode', true) IS DISTINCT FROM 'system'
       OR current_setting('app.audit_retention', true) IS DISTINCT FROM 'on' THEN
        RETURN false;
    END IF;

    IF space IS NOT NULL AND team IS NULL THEN
        SELECT team_id INTO team FROM memory_spaces WHERE id=space;
        IF NOT FOUND THEN RETURN false; END IF;
    END IF;
    IF team IS NULL THEN RETURN true; END IF;
    IF NOT pg_try_advisory_xact_lock_shared(hashtextextended(team::text,573)) THEN RETURN false; END IF;
    IF NOT dense_mem_team_transfer_available(team) THEN RETURN false; END IF;
    IF space IS NULL THEN RETURN true; END IF;

    WITH roots(id) AS (
        SELECT space
        UNION
        SELECT m.source_space_id FROM private_memory_migration_records m
        WHERE m.team_id=team AND m.destination_space_id=space AND m.source_table='audit_log'
          AND m.destination_key=jsonb_build_array(event_id) AND m.purged_at IS NULL
    )
    SELECT array_agg(DISTINCT lineage.space_id) INTO affected FROM roots
    CROSS JOIN LATERAL dense_mem_private_lineage_spaces(roots.id) lineage;

    -- Do not wait behind a hold, erasure or team removal. Live claims acquire
    -- FOR UPDATE when switching out of queued, before taking the team lock.
    PERFORM id FROM memory_spaces WHERE id=ANY(affected) ORDER BY id FOR KEY SHARE NOWAIT;
    PERFORM id FROM private_memory_erasure_operations
    WHERE team_id=team AND space_id=ANY(affected) AND status IN ('queued','processing')
    ORDER BY id FOR KEY SHARE NOWAIT;

    -- A fresh statement sees protections committed before the locks. Historical
    -- scope membership and an unclaimed queue record alone are not holds.
    RETURN EXISTS(SELECT FROM memory_spaces WHERE id=space AND team_id=team)
       AND NOT EXISTS(SELECT FROM private_memory_erasure_operations
                      WHERE team_id=team AND space_id=ANY(affected) AND status='processing')
       AND NOT EXISTS(SELECT FROM team_transfer_copies
                      WHERE team_id=team AND space_id=ANY(affected) AND (state='held' OR local_hold))
       AND NOT EXISTS(
          SELECT FROM team_transfer_privacy_operations op
          WHERE op.phase<>'completed'
            AND (op.space_id=ANY(affected) OR EXISTS(
              SELECT FROM team_transfer_privacy_hold_spaces h
              WHERE h.operation_id=op.id AND h.space_id=ANY(affected)))
            AND (op.phase IN ('prepared','purging','pending_peer','held')
              OR (op.body->>'local_copy_hold')::boolean
              OR (op.body#>>'{peer_inventory,held}')::boolean));
EXCEPTION WHEN lock_not_available THEN RETURN false;
END;
$$;

CREATE OR REPLACE FUNCTION public.prevent_audit_log_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    days text;
BEGIN
    IF TG_OP = 'DELETE' AND current_setting('app.tx_mode',true)='system'
       AND current_setting('app.audit_retention',true)='on' THEN
        PERFORM 1 FROM app_config WHERE key='update_time' FOR SHARE NOWAIT;
        IF NOT FOUND THEN RAISE EXCEPTION 'audit retention policy unavailable'; END IF;
        SELECT value INTO days FROM app_config WHERE key='AUDIT_LOG_RETENTION_DAYS';
        IF NOT FOUND THEN days := '30'; END IF;
        IF days !~ '^[1-9][0-9]{0,2}$' OR days::integer > 365 THEN
            RAISE EXCEPTION 'invalid audit retention policy';
        END IF;
        IF OLD."timestamp" < now() - make_interval(hours => days::integer * 24)
           AND public.dense_mem_audit_retention_ready(OLD.id, OLD.team_id, OLD.memory_space_id) THEN
            IF OLD.operation='DELETE' AND OLD.entity_type='team' AND OLD.actor_role='control'
               AND OLD.entity_id=OLD.team_id::text THEN
                UPDATE public.team_deletions
                   SET audit_expired_at=transaction_timestamp(),
                       expired_sealed_count=coalesce((OLD.metadata->>'retained_sealed_records')::bigint,0),
                       expired_proof_sha256=OLD.metadata->>'deletion_proof_sha256'
                 WHERE team_id=OLD.team_id AND deletion_id=OLD.id AND audit_expired_at IS NULL;
            END IF;
            RETURN OLD;
        END IF;
        RETURN NULL;
    END IF;
    IF TG_OP = 'UPDATE'
       AND current_setting('app.tx_mode', true) = 'migration'
	   AND OLD.memory_space_id IS NULL
	   AND NEW.memory_space_id IS NOT NULL
	   AND (to_jsonb(NEW) - ARRAY['memory_space_id'])
	       = (to_jsonb(OLD) - ARRAY['memory_space_id']) THEN
		RETURN NEW;
	END IF;
    IF TG_OP = 'UPDATE'
       AND current_setting('app.tx_mode', true) = 'system'
       AND OLD.memory_space_id IS NOT NULL
       AND NEW.memory_space_id IS NULL
       AND (to_jsonb(NEW) - ARRAY['memory_space_id', 'updated_at'])
           = (to_jsonb(OLD) - ARRAY['memory_space_id', 'updated_at']) THEN
        RETURN NEW;
    END IF;
    IF TG_OP = 'UPDATE'
       AND current_setting('app.tx_mode', true) = 'system'
       AND (dense_mem_deleting_team(OLD.team_id) OR NULLIF(current_setting('app.private_erasure_space_id', true), '')::uuid = OLD.memory_space_id)
       AND NEW.before_payload IS NULL
       AND NEW.after_payload IS NULL
       AND NEW.metadata = '{"private_content_erased": true}'::jsonb
       AND (to_jsonb(NEW) - ARRAY['before_payload', 'after_payload', 'metadata', 'updated_at'])
           = (to_jsonb(OLD) - ARRAY['before_payload', 'after_payload', 'metadata', 'updated_at']) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'audit_log is append-only: % operations are not allowed', TG_OP;
END;
$$;

CREATE OR REPLACE FUNCTION public.dense_mem_transfer_guard() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE before_row jsonb; after_row jsonb; team uuid; fence team_transfer_fences; own_job uuid;
    previous_mode text:=current_setting('app.tx_mode',true); privacy_space uuid; privacy_action text; actual_space uuid; own_intent uuid; privacy_allowed boolean; reservation record; primary_key jsonb; local_tags text[]; prefix text;
BEGIN
    before_row:=CASE WHEN TG_OP='INSERT' THEN '{}'::jsonb ELSE to_jsonb(OLD) END;
    after_row:=CASE WHEN TG_OP='DELETE' THEN '{}'::jsonb ELSE to_jsonb(NEW) END;
    PERFORM set_config('app.tx_mode','system',true);
    own_job:=NULLIF(current_setting('app.transfer_job_id',true),'')::uuid;
    IF own_job IS NULL THEN PERFORM pg_advisory_xact_lock_shared(28130002); END IF;
    IF TG_OP<>'DELETE' THEN
        SELECT jsonb_agg(after_row->attribute.attname ORDER BY key.position) INTO primary_key
        FROM pg_index index_row CROSS JOIN LATERAL unnest(index_row.indkey) WITH ORDINALITY key(attnum,position)
        JOIN pg_attribute attribute ON attribute.attrelid=index_row.indrelid AND attribute.attnum=key.attnum
        WHERE index_row.indrelid=TG_RELID AND index_row.indisprimary;
        FOR reservation IN SELECT job.id,job.body->'review'->>'destination_name' AS destination_name,
            pairing.body->'request'->>'challenge' AS challenge,comparison.tag
            FROM team_transfer_jobs job JOIN team_transfer_pairings pairing ON pairing.id=job.pairing_id
            LEFT JOIN team_transfer_comparisons comparison ON comparison.pairing_id=job.pairing_id
                AND comparison.source_fingerprint=job.body->'review'->'inventory'->>'fingerprint'
                AND comparison.section=(SELECT ordinal-1 FROM jsonb_array_elements(job.body->'review'->'inventory'->'categories') WITH ORDINALITY category(value,ordinal) WHERE value->>'name'=TG_TABLE_NAME)
            WHERE job.direction='destination' AND job.phase NOT IN ('completed','aborted') AND job.id IS DISTINCT FROM own_job
        LOOP
            local_tags:=ARRAY[encode(sha256(convert_to(reservation.challenge||':'||TG_TABLE_NAME||':primary:'||primary_key::text,'UTF8')),'hex')];
            IF TG_TABLE_NAME IN ('sso_providers','sso_identities','identity_external_links','embedding_contracts') THEN local_tags:=ARRAY[]::text[]; END IF;
            IF TG_TABLE_NAME='credentials' AND after_row->>'kind'='api_key' THEN
                prefix:=after_row->>'key_prefix';
                local_tags:=local_tags||ARRAY[encode(sha256(convert_to(reservation.challenge||':credentials:lookup_exact:'||prefix,'UTF8')),'hex'),
                    encode(sha256(convert_to(reservation.challenge||':credentials:'||CASE WHEN length(prefix)=12 THEN 'lookup_with_legacy:' ELSE 'lookup_with_current:' END||left(prefix,12),'UTF8')),'hex')];
            END IF;
            IF reservation.tag=ANY(local_tags) OR (TG_TABLE_NAME='teams' AND lower(after_row->>'name')=lower(reservation.destination_name)) THEN
                RAISE EXCEPTION 'team transfer reserves this identifier' USING ERRCODE='55000';
            END IF;
        END LOOP;
    END IF;
    IF TG_TABLE_NAME IN ('actor_identities','sso_identities','sso_providers','identity_external_links') AND TG_OP<>'INSERT' THEN
        UPDATE team_transfer_fences source_fence SET invalidated=true,invalidation_reason='shared_identity_or_provider_changed',updated_at=clock_timestamp()
        WHERE source_fence.state='paused' AND EXISTS(SELECT 1 FROM team_memberships membership WHERE membership.team_id=source_fence.team_id
            AND CASE WHEN TG_TABLE_NAME='sso_providers' THEN membership.sso_provider_id=(before_row->>'id')::uuid
                WHEN TG_TABLE_NAME='identity_external_links' THEN membership.actor_identity_id=(before_row->>'identity_id')::uuid
                ELSE membership.actor_identity_id=(before_row->>'id')::uuid END);
    END IF;
    team:=NULLIF(COALESCE(after_row->>'team_id',before_row->>'team_id'),'')::uuid;
    IF TG_TABLE_NAME='teams' THEN team:=NULLIF(COALESCE(after_row->>'id',before_row->>'id'),'')::uuid; END IF;
    IF team IS NULL AND TG_TABLE_NAME='membership_grants' THEN
        SELECT team_id INTO team FROM team_memberships WHERE id=COALESCE(after_row->>'membership_id',before_row->>'membership_id')::uuid;
    END IF;
    PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
    IF team IS NOT NULL THEN
        PERFORM set_config('app.tx_mode','system',true);
        PERFORM id FROM teams WHERE id=team FOR SHARE;
        PERFORM pg_advisory_xact_lock_shared(hashtextextended(team::text,2813));
        SELECT * INTO fence FROM team_transfer_fences WHERE team_id=team;
        own_job:=NULLIF(current_setting('app.transfer_job_id',true),'')::uuid;
        own_intent:=NULLIF(current_setting('app.transfer_privacy_intent_id',true),'')::uuid;
        privacy_space:=NULLIF(current_setting('app.private_memory_requested_space_id',true),'')::uuid;
        privacy_action:=current_setting('app.private_memory_action',true);
        actual_space:=NULLIF(COALESCE(after_row->>'space_id',before_row->>'space_id',
            CASE WHEN TG_TABLE_NAME='memory_spaces' THEN COALESCE(after_row->>'id',before_row->>'id') END),'')::uuid;
        IF TG_TABLE_NAME<>'private_memory_erasure_operations' AND EXISTS(
            SELECT 1 FROM team_transfer_privacy_operations intent JOIN team_transfer_privacy_hold_spaces affected ON affected.operation_id=intent.id
            WHERE intent.kind='erasure' AND intent.phase IN ('prepared','purging','pending_peer')
                AND affected.space_id=actual_space AND intent.id IS DISTINCT FROM own_intent) THEN
            RAISE EXCEPTION 'transfer privacy preparation freezes this lineage' USING ERRCODE='55000';
        END IF;
        IF fence.job_id IS NOT NULL AND fence.state IN ('paused','staging','released') AND own_job IS DISTINCT FROM fence.job_id
           AND NOT (fence.state='released' AND previous_mode IN ('team','system')
             AND NULLIF(current_setting('app.team_deletion_id',true),'') IS NOT NULL
             AND team IS NOT DISTINCT FROM nullif(current_setting('app.current_team_id',true),'')::uuid
             AND EXISTS (SELECT FROM team_transfer_jobs WHERE id=fence.job_id AND team_id=fence.team_id AND phase='completed')
             AND (dense_mem_deleting_team(team) OR (TG_TABLE_NAME='teams' AND TG_OP='UPDATE'
                  AND after_row->>'status'='deleted' AND after_row->>'deleted_at' IS NOT NULL))) THEN
            privacy_allowed:=false;
            IF TG_TABLE_NAME='private_memory_erasure_operations' AND TG_OP='UPDATE' AND
                before_row-ARRAY['status','attempt_count','fence','worker_id','lease_until','next_attempt_at','last_error_code','started_at','completed_at','updated_at'] =
                after_row-ARRAY['status','attempt_count','fence','worker_id','lease_until','next_attempt_at','last_error_code','started_at','completed_at','updated_at'] THEN
                SELECT EXISTS(SELECT 1 FROM team_transfer_privacy_operations intent
                    WHERE intent.job_id=fence.job_id AND intent.local_operation_id=(after_row->>'id')::uuid
                        AND intent.phase='purging' AND COALESCE((intent.body->>'local_approved')::boolean,false)
                        AND COALESCE(intent.body->>'decision','')<>'' AND (
                            (after_row->>'status'='processing' AND after_row->>'worker_id'<>''
                                AND (after_row->>'fence')::bigint=(before_row->>'fence')::bigint+1
                                AND (intent.body->>'claim_fence')::bigint=(after_row->>'fence')::bigint
                                AND (intent.body->>'claim_authorized_until')::timestamptz>clock_timestamp()
                                AND (before_row->>'status'='queued' OR before_row->>'status'='processing' AND (before_row->>'lease_until')::timestamptz<clock_timestamp()))
                            OR (before_row->>'status'='processing' AND after_row->>'fence'=before_row->>'fence' AND (
                                (after_row->>'status'='processing' AND after_row->>'worker_id'=before_row->>'worker_id'
                                    AND (before_row->>'lease_until')::timestamptz>clock_timestamp()
                                    AND (after_row->>'lease_until')::timestamptz>(before_row->>'lease_until')::timestamptz)
                                OR (after_row->>'status' IN ('queued','failed') AND after_row->>'worker_id'='' AND after_row->>'lease_until' IS NULL)))))
                    INTO privacy_allowed;
            ELSIF fence.state='paused' AND privacy_space IS NOT NULL AND privacy_action='request' THEN
                privacy_allowed:=actual_space=privacy_space OR
                    (TG_TABLE_NAME='team_memberships' AND COALESCE(after_row->>'id',before_row->>'id')=(SELECT owner_membership_id::text FROM memory_spaces WHERE id=privacy_space)
                        AND TG_OP='UPDATE' AND after_row->>'status'<>'active') OR
                    (TG_TABLE_NAME='membership_grants' AND TG_OP='DELETE' AND before_row->>'membership_id'=(SELECT owner_membership_id::text FROM memory_spaces WHERE id=privacy_space)) OR
                    (TG_TABLE_NAME='credentials' AND TG_OP='UPDATE' AND after_row->>'status'<>'active' AND EXISTS(
                        SELECT 1 FROM memory_spaces space JOIN team_memberships membership ON membership.id=space.owner_membership_id
                        WHERE space.id=privacy_space AND membership.actor_identity_id=COALESCE(after_row->>'actor_identity_id',before_row->>'actor_identity_id')::uuid));
            END IF;
            IF privacy_allowed OR (fence.state='paused' AND TG_TABLE_NAME='credentials' AND TG_OP='UPDATE'
                AND (after_row->>'status'<>'active' OR after_row->>'revoked_at' IS NOT NULL)) OR
               (fence.state='paused' AND current_setting('app.transfer_security_action',true)='revoke_credential' AND TG_OP='UPDATE' AND
                ((TG_TABLE_NAME='team_memberships' AND after_row->>'status'<>'active') OR
                 (TG_TABLE_NAME='oauth_grants' AND after_row->>'revoked_at' IS NOT NULL) OR
                 (TG_TABLE_NAME='actor_identities' AND after_row->>'active'='false'))) THEN
                IF fence.state='paused' THEN
                    UPDATE team_transfer_fences SET invalidated=true,invalidation_reason='security_or_privacy_changed',updated_at=clock_timestamp() WHERE team_id=team;
                END IF;
                IF TG_TABLE_NAME='private_memory_erasure_operations' AND after_row->>'status'='completed' THEN
                    RAISE EXCEPTION 'transfer copies require coordinated privacy verification' USING ERRCODE='55000';
                END IF;
            ELSE
                RAISE EXCEPTION 'team transfer blocks this mutation' USING ERRCODE='55000';
            END IF;
        END IF;
        PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
    END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION public.dense_mem_space_allowed(candidate uuid) RETURNS boolean
    LANGUAGE sql STABLE
    AS $$
    SELECT current_setting('app.tx_mode', true) IN ('system', 'migration')
       OR (EXISTS (SELECT FROM public.teams t WHERE t.id=nullif(current_setting('app.current_team_id',true),'')::uuid AND t.deleted_at IS NULL)
          AND candidate::text = ANY(string_to_array(COALESCE(current_setting('app.allowed_space_ids', true), ''), ',')));
$$;

-- Delayed payloads must serialize with deletion, including inserts from
-- the restricted log-only pool. Keep safe transport metadata for diagnosis.
CREATE FUNCTION dense_mem_fence_deleted_log() RETURNS trigger
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,public AS $$
DECLARE prior_team text:=current_setting('app.current_team_id',true);
 prior_mode text:=current_setting('app.tx_mode',true);
 retired boolean;
BEGIN
 IF NEW.team_id IS NULL THEN RETURN NEW; END IF;
 PERFORM set_config('app.tx_mode','system',true);
 PERFORM set_config('app.current_team_id',NEW.team_id::text,true);
 PERFORM id FROM public.teams WHERE id=NEW.team_id AND deleted_at IS NULL FOR KEY SHARE;
 retired:=NOT FOUND AND EXISTS(SELECT FROM public.team_deletions WHERE team_id=NEW.team_id);
 PERFORM set_config('app.current_team_id',coalesce(prior_team,''),true);
 PERFORM set_config('app.tx_mode',coalesce(prior_mode,''),true);
 IF NOT retired THEN RETURN NEW; END IF;
 IF TG_TABLE_NAME='audit_log' THEN
   -- Appends may follow the transaction that changed a team. Preserve
   -- event identity and avoid reattaching an already removed key space.
   NEW.before_payload:=NULL;
   NEW.after_payload:=NULL;
   NEW.metadata:='{"private_content_erased":true}';
   NEW.memory_space_id:=NULL;
   RETURN NEW;
 END IF;
   -- Rebuild the two known post-commit outcomes. Do not pass arbitrary
   -- log fields through, even when a delayed event uses the same name.
   IF NEW.message='team_deletion' AND NEW.error='' AND NEW.attrs->>'actor_role'='control'
     AND (NEW.attrs->>'duration_ms') ~ '^[0-9]{1,10}$'
     AND (NEW.attrs->>'stage',NEW.attrs->>'outcome',NEW.attrs->>'reason',NEW.attrs->>'next_action') IN
       (('coordination','committed','cleanup_failed','inspect_cache'),
        ('commit','deleted','local_purge_verified','none'),
        ('commit','deleted','local_purge_with_sealed_exceptions','review_sealed_count'))
     AND ((NOT (NEW.attrs ? 'retained_sealed_records') AND NEW.attrs->>'reason'<>'local_purge_with_sealed_exceptions')
          OR (NEW.attrs->>'retained_sealed_records' ~ '^[1-9][0-9]{0,17}$' AND NEW.attrs->>'reason'<>'local_purge_verified')) THEN
     NEW.attrs:=jsonb_build_object('team_id',NEW.team_id,'actor_role','control','stage',NEW.attrs->>'stage',
        'outcome',NEW.attrs->>'outcome','reason',NEW.attrs->>'reason','next_action',NEW.attrs->>'next_action',
        'duration_ms',(NEW.attrs->>'duration_ms')::bigint)
      || CASE WHEN NEW.attrs ? 'retained_sealed_records' THEN jsonb_build_object('retained_sealed_records',(NEW.attrs->>'retained_sealed_records')::bigint) ELSE '{}'::jsonb END;
     RETURN NEW;
   END IF;
   NEW.attrs:='{"team_content_erased":true}';
   NEW.error:='';
   NEW.message:='deleted_team_event';
 RETURN NEW;
END $$;
CREATE TRIGGER deleted_team_log BEFORE INSERT ON operation_logs FOR EACH ROW
 EXECUTE FUNCTION dense_mem_fence_deleted_log();

-- Deletion receipts and subsequent non-content privacy decisions have
-- neither before nor after data. Keep their bounded metadata intact.
CREATE TRIGGER deleted_team_audit BEFORE INSERT ON audit_log FOR EACH ROW
 WHEN (NEW.team_id IS NOT NULL AND (NEW.before_payload IS NOT NULL OR NEW.after_payload IS NOT NULL
    OR NEW.entity_type IN ('profile','credential','api_key')))
 EXECUTE FUNCTION dense_mem_fence_deleted_log();

CREATE FUNCTION dense_mem_guard_retired_identity() RETURNS trigger
 LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog,public AS $$
DECLARE prior_mode text:=current_setting('app.tx_mode',true); retired boolean;
BEGIN
 PERFORM set_config('app.tx_mode','system',true);
 retired:=EXISTS(SELECT FROM public.team_deletions WHERE team_id=NEW.id);
 PERFORM set_config('app.tx_mode',coalesce(prior_mode,''),true);
 IF retired THEN
   RAISE EXCEPTION 'retired team identity' USING ERRCODE='23505';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER retired_team_id BEFORE INSERT ON teams FOR EACH ROW EXECUTE FUNCTION dense_mem_guard_retired_identity();

-- Under stopped-writer locks, invalidate accidental direct archive work.
-- An archive remains reachable only through its original writers' erasures.
UPDATE private_memory_erasure_operations o SET status='failed',last_error_code='archive_target',
 worker_id='',lease_until=NULL,next_attempt_at=NULL,fence=fence+1,updated_at=now(),completed_at=now()
 FROM memory_spaces s WHERE s.id=o.space_id AND s.team_id=o.team_id AND s.migration_archive
 AND o.status IN ('queued','processing') AND NOT EXISTS (
  SELECT FROM team_transfer_privacy_operations p WHERE p.local_operation_id=o.id AND p.phase<>'completed');
-- +goose StatementEnd
-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'local team deletion is irreversible'; END $$;
-- +goose StatementEnd
