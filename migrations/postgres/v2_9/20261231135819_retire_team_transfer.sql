-- Lock/rewrite impact: offline, ordered exclusive locks (five-second wait).
-- Dropping columns does not rewrite the tables. Re-key historical audit events
-- once, scan the verified inventories and update affected grants and headings.
-- RLS impact: system context throughout. Only the offline owner can populate
-- historical origins. No application role may change either history table.
-- Backfill: local state only, committed with the journal entry or retried in full.
-- Backward compatibility: old servers reject the new catalog and journal.
-- Rollback: irreversible. Restore the verified backup before reopening writes
-- or repair forward once any writer has resumed.

-- +goose Up
-- +goose StatementBegin
SET LOCAL search_path = public;
SET LOCAL app.tx_mode = 'system';

-- Earlier steps have verified activation, ownership, exact historical keys
-- and the original inventory. A lost acknowledgement cannot undo publication.
CREATE TABLE historical_team_origins (
    team_id uuid PRIMARY KEY,
    mapping_count bigint NOT NULL CHECK (mapping_count >= 0)
);
ALTER TABLE historical_team_origins ENABLE ROW LEVEL SECURITY;
ALTER TABLE historical_team_origins FORCE ROW LEVEL SECURITY;
CREATE POLICY proof_read ON historical_team_origins FOR SELECT
 USING (current_setting('app.tx_mode',true) IN ('system','migration'));
CREATE POLICY origin_baseline ON historical_team_origins FOR INSERT
 WITH CHECK (current_setting('app.tx_mode',true)='system');
INSERT INTO historical_team_origins
 SELECT f.team_id, count(m.record_id)
 FROM team_transfer_fences f LEFT JOIN private_memory_migration_records m USING(team_id)
 WHERE f.direction='destination' AND f.state='active'
 GROUP BY f.team_id;
DROP POLICY origin_baseline ON historical_team_origins;

-- Drop only triggers bound to the two retired functions, including on
-- tables that also have unrelated lifecycle and generation guards.
DO $$
DECLARE item record;
BEGIN
 FOR item IN SELECT tgname,tgrelid::regclass AS rel FROM pg_trigger
    WHERE tgfoid IN ('public.dense_mem_transfer_guard()'::regprocedure,
                     'public.dense_mem_transfer_invalidate_access()'::regprocedure)
      AND tgparentid=0 AND NOT tgisinternal
    ORDER BY tgrelid,tgname
 LOOP
    EXECUTE format('DROP TRIGGER %I ON %s',item.tgname,item.rel);
 END LOOP;
END $$;
DROP FUNCTION dense_mem_transfer_guard(), dense_mem_transfer_invalidate_access();
DROP POLICY transfer_history_insert ON remember_item_partitions;
DROP POLICY transfer_history_insert ON remember_submitted_items;
DROP POLICY transfer_history_insert ON session_events;
DROP POLICY transfer_history_insert ON session_extraction_checkpoints;
DROP POLICY transfer_history_insert ON session_submission_receipts;
DROP POLICY transfer_history_insert ON session_submissions;
DROP POLICY transfer_marker_history_insert ON historical_topic_marker_dispositions;
DROP POLICY omission_import ON migration_record_omissions;
ALTER POLICY omission_expiry ON migration_record_omissions WITH CHECK (
 pg_trigger_depth()=1 AND current_setting('app.tx_mode',true)='system'
 AND current_setting('app.audit_retention',true)='on' AND source_table='audit_log');
ALTER TABLE migration_record_omissions DROP COLUMN transfer_job_id;
CREATE OR REPLACE TRIGGER semantic_assessments_inherited_scope
 BEFORE INSERT ON semantic_assessments FOR EACH ROW
 EXECUTE FUNCTION dense_mem_inherited_private_scope();

-- Keep the bounded historical projection separate from this host's audit
-- stream. Its original team/event pair is enough to verify a mapped event.
DO $$
BEGIN
 IF EXISTS(SELECT FROM team_transfer_history h WHERE NOT EXISTS(
    SELECT FROM team_transfer_fences f WHERE f.team_id=h.team_id AND f.job_id=h.job_id
     AND f.direction='destination' AND f.state='active')) THEN
   RAISE EXCEPTION 'unverified historical audit origin';
 END IF;
END $$;
ALTER TABLE team_transfer_history RENAME TO historical_audit_events;
DROP POLICY transfer_internal ON historical_audit_events;
CREATE POLICY proof_read ON historical_audit_events FOR SELECT
 USING (current_setting('app.tx_mode',true) IN ('system','migration'));
ALTER TABLE historical_audit_events DROP COLUMN job_id;
ALTER TABLE historical_audit_events ADD PRIMARY KEY (team_id,source_event_id);
DO $$
DECLARE n name;
BEGIN
 FOR n IN SELECT conname FROM pg_constraint
   WHERE conrelid='historical_audit_events'::regclass AND contype='n'
   AND starts_with(conname,'team_transfer_history_')
 LOOP
   EXECUTE format('ALTER TABLE historical_audit_events RENAME CONSTRAINT %I TO %I',
       n,replace(n,'team_transfer_history_','historical_audit_events_'));
 END LOOP;
END $$;

-- A published source was already archived. Detach directory automation so a
-- later group sync cannot restore that old team or block unrelated grants.
UPDATE sso_directory_connectors c SET reconcile_version=reconcile_version+1,updated_at=now()
 WHERE EXISTS (SELECT FROM sso_directory_group_bindings b JOIN team_transfer_fences f USING(team_id)
   WHERE b.connector_id=c.id AND f.direction='source' AND f.state='released');
DELETE FROM sso_directory_group_bindings b USING team_transfer_fences f
 WHERE b.team_id=f.team_id AND f.direction='source' AND f.state='released';
UPDATE sso_group_mappings m SET enabled=false,retired_at=coalesce(retired_at,now()),updated_at=now()
 FROM team_transfer_fences f WHERE f.team_id=m.team_id AND f.direction='source' AND f.state='released';
UPDATE teams t SET directory_managed=false,directory_connector_id=NULL,directory_group_id=NULL
 FROM team_transfer_fences f WHERE t.id=f.team_id AND f.direction='source' AND f.state='released'
 AND t.status='archived' AND t.directory_managed;

-- Detach stale SSO memberships before the next directory sync. Its ordinary
-- revocation path requires an active team. Preserve the shared identity and
-- local ownership records for this and every other team.
WITH revoked AS (
 UPDATE team_memberships m SET status='revoked', team_admin=false, maximum_grants='{}',
    sso_entitlement_status=CASE WHEN sso_provider_id IS NULL THEN '' ELSE 'denied' END,
    updated_at=now()
 WHERE m.transfer_access_denied OR (m.status='active' AND m.sso_provider_id IS NOT NULL
   AND EXISTS (SELECT FROM team_transfer_fences f JOIN teams t ON t.id=f.team_id
     WHERE f.team_id=m.team_id AND f.direction='source' AND f.state='released' AND t.status='archived'))
 RETURNING id
)
DELETE FROM membership_grants g USING revoked r WHERE g.membership_id=r.id;

-- A decision obtained for another provider is no authority to disclose the
-- original here. Keep published headings and vectors available for reads.
UPDATE remember_headings h SET reason='provider_not_authorized'
 FROM historical_team_origins o WHERE h.team_id=o.team_id AND NOT h.local_heading_intake;
INSERT INTO remember_headings(team_id,source_item_id,owner_profile_id,space_id,space_generation,
 decision_id,original_hash,policy_version,model,kind,heading,status,reason,attempts)
 SELECT i.team_id,i.source_item_id,i.owner_profile_id,i.space_id,i.space_generation,
 gen_random_uuid(),i.content_hash,'remember.heading.v1','','undecided','','excluded','provider_not_authorized',5
 FROM remember_submitted_items i JOIN historical_team_origins USING(team_id)
 WHERE EXISTS(SELECT FROM remember_item_partitions p
   WHERE p.team_id=i.team_id AND p.source_item_id=i.source_item_id AND p.partition_index=1)
 AND NOT EXISTS(SELECT FROM remember_headings h WHERE h.team_id=i.team_id AND h.source_item_id=i.source_item_id);

-- A sealed archive is only ever purged through the original writer.
UPDATE private_memory_erasure_operations o SET status='failed',last_error_code='archive_target',
 worker_id='',lease_until=NULL,next_attempt_at=NULL,fence=fence+1,updated_at=now(),completed_at=now()
 FROM memory_spaces s WHERE s.id=o.space_id AND s.team_id=o.team_id AND s.migration_archive
 AND o.status IN ('queued','processing');

-- Confirm the authorized credential audit scrub before reopening any space.
DO $$
BEGIN
 IF EXISTS (SELECT FROM private_memory_erasure_operations o JOIN audit_log a
    ON a.team_id=o.team_id AND a.memory_space_id=o.space_id
    WHERE o.status='queued' AND o.last_error_code='transfer_peer_pending'
      AND (a.before_payload IS NOT NULL OR a.after_payload IS NOT NULL
        OR a.metadata IS DISTINCT FROM '{"private_content_erased":true}'::jsonb)) THEN
   RAISE EXCEPTION 'local purge has remaining audit payload';
 END IF;
END $$;

-- Admission verified the local proof, sealed generation and absence of
-- content under the table locks. Complete that purge without repeating it.
UPDATE memory_spaces s SET lifecycle_state=CASE WHEN o.retire_space THEN 'retired' ELSE 'active' END,
 private_content_at=NULL, sealed_at=CASE WHEN o.retire_space THEN coalesce(s.sealed_at,now()) END,
 retired_at=CASE WHEN o.retire_space THEN now() END, updated_at=now()
 FROM private_memory_erasure_operations o WHERE o.space_id=s.id AND o.team_id=s.team_id
 AND o.status='queued' AND o.last_error_code='transfer_peer_pending';
UPDATE private_memory_erasure_operations SET status='completed', completed_at=now(),
 updated_at=now(), worker_id='', fence=fence+1, lease_until=NULL, next_attempt_at=NULL, last_error_code=''
 WHERE status='queued' AND last_error_code='transfer_peer_pending';

-- No grant is inferred from a remote proposal. Only existing local orders
-- continue, still bound to their original owner and sealed generation.
UPDATE private_memory_erasure_operations o SET status='queued',worker_id='',lease_until=NULL,
 next_attempt_at=NULL,fence=fence+1,updated_at=now(),
 -- Return the interrupted attempt so even the last claim is runnable.
 attempt_count=greatest(0,o.attempt_count-1)
 WHERE o.status='processing' AND EXISTS (SELECT FROM team_transfer_privacy_operations p
   WHERE p.local_operation_id=o.id AND p.kind='erasure');

CREATE OR REPLACE VIEW public.heading_maintenance_items WITH (security_invoker='true') AS
 SELECT i.team_id,
    i.source_item_id,
    h.status,
    h.checked_at,
    h.retry_at,
    h.attempts,
    ((h.policy_version IS DISTINCT FROM 'remember.heading.v1'::text) OR (h.original_hash IS DISTINCT FROM i.content_hash)) AS invalid_decision,
    ((h.status = 'ready'::text) AND (h.vector_count <> ( SELECT count(*) AS count
           FROM (((public.recall_heading_vectors v
             JOIN public.evidence_occurrences o ON (((o.team_id = v.team_id) AND (o.occurrence_id = v.occurrence_id) AND (o.canonical_fragment_id = v.fragment_id) AND (v.input_hash = public.dense_mem_heading_input_hash(h.heading, o.content)) AND (NOT (EXISTS ( SELECT
                   FROM public.evidence_occurrences x
                  WHERE ((x.team_id = v.team_id) AND (x.canonical_fragment_id = v.fragment_id) AND (x.occurrence_id <> v.occurrence_id))))))))
             JOIN public.search_documents d ON (((d.team_id = v.team_id) AND (d.source_kind = 'evidence'::text) AND (d.source_id = v.fragment_id) AND (d.search_state = 'current'::text) AND (d.document_version = v.document_version) AND (d.document_hash = v.document_hash) AND (d.embedding_contract_id = v.embedding_contract_id) AND (d.embedding_dimensions = v.embedding_dimensions))))
             JOIN public.search_index_generations g ON (((g.search_index_generation_id = v.search_index_generation_id) AND (g.embedding_contract_id = v.embedding_contract_id) AND (g.activation_state = 'active'::text))))
          WHERE ((v.team_id = h.team_id) AND (v.decision_id = h.decision_id) AND (v.source_item_id = h.source_item_id))))) AS needs_repair
   FROM ((((((public.remember_submitted_items i
     JOIN public.teams t ON (((t.id = i.team_id) AND ((t.status)::text = 'active'::text) AND (t.deleted_at IS NULL))))
     JOIN public.memory_spaces s ON (((s.team_id = i.team_id) AND (s.id = i.space_id) AND (s.generation = i.space_generation) AND (s.lifecycle_state = 'active'::text) AND (NOT s.migration_archive))))
     JOIN public.ownership_aliases owner ON (((owner.team_id = i.team_id) AND (owner.legacy_owner_id = i.owner_profile_id))))
     JOIN public.team_memberships m ON (((m.team_id = i.team_id) AND (m.actor_identity_id = owner.canonical_identity_id) AND (m.status = 'active'::text) AND (m.sso_entitlement_status <> 'denied'::text))))
     JOIN public.actor_identities a ON (((a.id = m.actor_identity_id) AND a.active)))
     LEFT JOIN public.remember_headings h ON (((h.team_id = i.team_id) AND (h.source_item_id = i.source_item_id))))
  WHERE ((((s.kind = 'private'::text) AND (s.owner_membership_id = m.id) AND ('read'::text = ANY (m.maximum_grants))) OR ((s.kind = 'team_shared'::text) AND ('write'::text = ANY (m.maximum_grants)))) AND ((m.sso_provider_id IS NULL) OR (EXISTS ( SELECT
           FROM public.sso_providers sp
          WHERE ((sp.id = m.sso_provider_id) AND sp.enabled AND (sp.retired_at IS NULL) AND (m.sso_entitlement_status = 'active'::text))))) AND (h.reason IS DISTINCT FROM 'provider_not_authorized'::text) AND (EXISTS ( SELECT
           FROM public.remember_item_partitions p
          WHERE ((p.team_id = i.team_id) AND (p.source_item_id = i.source_item_id) AND (p.partition_index = 1)))) AND (current_setting('app.tx_mode'::text, true) = 'system'::text));

ALTER TABLE remember_headings DROP COLUMN local_heading_intake;
ALTER TABLE team_memberships DROP COLUMN transfer_access_denied;

-- All inserts now use the normal application rules.
CREATE OR REPLACE FUNCTION public.dense_mem_initialize_membership_private_space() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'public'
    AS $$
DECLARE previous_mode text:=current_setting('app.tx_mode',true);
BEGIN
    IF NEW.status='active' THEN
        PERFORM set_config('app.tx_mode','system',true);
        IF EXISTS(SELECT 1 FROM actor_identities WHERE id=NEW.actor_identity_id AND active) THEN
            PERFORM dense_mem_ensure_private_space(NEW.team_id,NEW.id);
        END IF;
        PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
    END IF;
    RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION public.dense_mem_sso_memory_grants(p_team uuid, p_identity uuid) RETURNS text[]
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'public'
    AS $$
DECLARE previous_mode TEXT; provider UUID; provider_revision BIGINT; subject_name TEXT; member UUID; maximum TEXT[]; membership_group_id TEXT; current_group TEXT;
 connector UUID; groups TEXT[]; allowed TEXT[] := ARRAY[]::text[]; mapped RECORD;
BEGIN
 previous_mode:=current_setting('app.tx_mode',true);
 IF previous_mode NOT IN ('team','profile','system','migration') OR
  (previous_mode IN ('team','profile') AND p_team IS DISTINCT FROM NULLIF(current_setting('app.current_team_id',true),'')::uuid) THEN RETURN allowed; END IF;
 PERFORM set_config('app.tx_mode','system',true);
 SELECT identity.provider_id,identity.subject,authority.authority_revision INTO provider,subject_name,provider_revision
 FROM sso_identities identity JOIN sso_providers authority ON authority.id=identity.provider_id
 WHERE identity.id=p_identity AND identity.active AND authority.enabled AND authority.retired_at IS NULL
 FOR SHARE OF authority;
 IF provider IS NOT NULL THEN
  PERFORM 1 FROM sso_directory_connectors WHERE provider_id=provider ORDER BY id FOR SHARE;
  PERFORM 1 FROM sso_identities WHERE id=p_identity AND provider_id=provider AND subject=subject_name AND active FOR SHARE;
  IF NOT FOUND THEN
   PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
   RETURN allowed;
  END IF;
  SELECT id INTO connector FROM sso_directory_connectors WHERE provider_id=provider AND status='active';
  IF connector IS NULL THEN
   SELECT cache.groups INTO groups FROM sso_entitlement_cache cache
   WHERE cache.provider_id=provider AND cache.subject=subject_name AND cache.status='active' AND cache.authority_revision=provider_revision AND cache.expires_at>clock_timestamp() FOR SHARE;
   FOR mapped IN SELECT mapping.scopes,mapping.role FROM sso_group_mappings mapping
    WHERE mapping.provider_id=provider AND mapping.team_id=p_team AND mapping.group_id=ANY(groups)
     AND mapping.enabled AND mapping.retired_at IS NULL ORDER BY mapping.id FOR SHARE LOOP
    allowed:=allowed || CASE WHEN mapped.role='manager' THEN ARRAY['read','write'] ELSE COALESCE(NULLIF(mapped.scopes,ARRAY[]::text[]),ARRAY['read']) END;
   END LOOP;
  ELSE
   SELECT sso_group_id INTO membership_group_id FROM team_memberships WHERE team_id=p_team AND actor_identity_id=p_identity;
   FOR mapped IN SELECT mapping.scopes,mapping.role FROM sso_group_mappings mapping
    JOIN sso_directory_groups directory_group ON directory_group.connector_id=connector AND directory_group.active
     AND mapping.group_id=CASE WHEN directory_group.external_id<>'' THEN directory_group.external_id ELSE directory_group.id::text END
    JOIN sso_directory_group_memberships edge ON edge.connector_id=connector AND edge.group_id=directory_group.id
    JOIN sso_directory_users directory_user ON directory_user.connector_id=connector AND directory_user.id=edge.user_id AND directory_user.active AND directory_user.identity_id=p_identity
    WHERE mapping.provider_id=provider AND mapping.team_id=p_team AND mapping.group_id=membership_group_id AND mapping.enabled AND mapping.retired_at IS NULL
    ORDER BY mapping.id,directory_group.id,directory_user.id FOR SHARE OF mapping,directory_group,edge,directory_user LOOP
    allowed:=allowed || CASE WHEN mapped.role='manager' THEN ARRAY['read','write'] ELSE COALESCE(NULLIF(mapped.scopes,ARRAY[]::text[]),ARRAY['read']) END;
   END LOOP;
  END IF;
  PERFORM 1 FROM actor_identities WHERE id=p_identity AND active FOR SHARE;
  IF NOT FOUND THEN allowed:=ARRAY[]::text[]; END IF;
  SELECT membership.id,membership.maximum_grants,membership.sso_group_id INTO member,maximum,current_group
  FROM team_memberships membership WHERE membership.team_id=p_team AND membership.actor_identity_id=p_identity
   AND membership.status='active' AND membership.sso_entitlement_status='active' AND membership.sso_provider_id=provider FOR SHARE;
  IF member IS NULL OR (connector IS NOT NULL AND current_group IS DISTINCT FROM membership_group_id) THEN allowed:=ARRAY[]::text[];
  ELSE
   SELECT COALESCE(array_agg(grant_name),ARRAY[]::text[]) INTO allowed FROM (
    SELECT grant_name FROM membership_grants WHERE membership_id=member AND grant_name=ANY(maximum) AND grant_name=ANY(allowed) FOR SHARE
   ) live_grants;
  END IF;
 END IF;
 PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
 RETURN allowed;
EXCEPTION WHEN OTHERS THEN PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true); RAISE;
END $$;

CREATE OR REPLACE FUNCTION public.dense_mem_evidence_fragment_occurrence_defaults() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    INSERT INTO evidence_occurrences(team_id,occurrence_id,canonical_fragment_id,canonical_owner_profile_id,
        ingest_id,owner_profile_id,space_id,space_generation,evidence_index,content,content_hash,source_type,
        authority,source_ref,source_id,source_revision_id,labels,metadata,force_insert,created_at)
    VALUES(NEW.team_id,NEW.fragment_id,NEW.fragment_id,NEW.owner_profile_id,NEW.ingest_id,NEW.owner_profile_id,
        NEW.space_id,NEW.space_generation,NEW.evidence_index,NEW.content,NEW.content_hash,NEW.source_type,
        NEW.authority,NEW.source_ref,NEW.source_id,NEW.source_revision_id,NEW.labels,NEW.metadata,NEW.force_insert,NEW.created_at)
    ON CONFLICT(team_id,occurrence_id) DO NOTHING;
    RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION public.dense_mem_memory_space_defaults() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'public'
    AS $$
DECLARE current_generation bigint; current_state text; current_space_team uuid;
    previous_mode text; previous_team text;
BEGIN
    IF TG_OP='UPDATE' AND current_setting('app.tx_mode',true)='system' THEN
        IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
    END IF;
    IF NEW.space_id IS NULL AND NEW.team_id IS NOT NULL THEN
        NEW.space_id:=dense_mem_team_shared_space(NEW.team_id);
    END IF;
    IF NEW.space_id IS NULL THEN NEW.space_generation:=NULL; RETURN NEW; END IF;
    previous_mode:=current_setting('app.tx_mode',true);
    previous_team:=current_setting('app.current_team_id',true);
    IF previous_mode IN ('team','profile') AND
       (NEW.team_id IS NULL OR NULLIF(previous_team,'')::uuid IS DISTINCT FROM NEW.team_id) THEN
        RAISE EXCEPTION 'memory space write is outside the authenticated team';
    ELSIF previous_mode NOT IN ('team','profile','system','migration') THEN
        RAISE EXCEPTION 'memory space write requires an authenticated transaction';
    END IF;
    PERFORM set_config('app.tx_mode','system',true);
    SELECT generation,lifecycle_state,team_id INTO current_generation,current_state,current_space_team
        FROM memory_spaces WHERE id=NEW.space_id FOR KEY SHARE;
    PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
    IF current_generation IS NULL OR current_space_team IS DISTINCT FROM NEW.team_id THEN
        RAISE EXCEPTION 'memory space does not belong to row team';
    END IF;
    IF current_state<>'active' THEN RAISE EXCEPTION 'memory space is not writable'; END IF;
    IF NEW.space_generation IS NULL OR NEW.space_generation=0 THEN NEW.space_generation:=current_generation;
    ELSIF NEW.space_generation IS DISTINCT FROM current_generation THEN
        RAISE EXCEPTION 'memory space generation is stale';
    END IF;
    RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION public.validate_synchronous_write_space_generation() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'public'
    AS $$
DECLARE tx_mode text:=COALESCE(current_setting('app.tx_mode',true),'');
    current_team text:=COALESCE(current_setting('app.current_team_id',true),''); active_generation bigint;
BEGIN
    IF NEW.space_id IS NULL THEN
        IF NEW.space_generation IS NOT NULL THEN RAISE EXCEPTION 'space_generation requires space_id'; END IF;
        RETURN NEW;
    END IF;
    IF tx_mode IN ('team','profile') AND
       (NEW.team_id IS NULL OR NULLIF(current_team,'')::uuid IS DISTINCT FROM NEW.team_id) THEN
        RAISE EXCEPTION 'memory space write is outside the authenticated team';
    ELSIF tx_mode NOT IN ('team','profile','system','migration') THEN
        RAISE EXCEPTION 'memory space write requires an authenticated transaction';
    END IF;
    active_generation:=dense_mem_active_space_generation(NEW.team_id,NEW.space_id);
    IF active_generation IS NULL THEN RAISE EXCEPTION 'memory space is not active'; END IF;
    IF NEW.space_generation IS NULL OR NEW.space_generation=0 THEN NEW.space_generation:=active_generation;
    ELSIF NEW.space_generation IS DISTINCT FROM active_generation THEN
        RAISE EXCEPTION 'memory space generation is stale';
    END IF;
    RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION public.dense_mem_validate_topic_outcome() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE topic_ids uuid[]; evidence_scope boolean;
BEGIN
    IF TG_TABLE_NAME='topic_assignment_outcomes' THEN
        SELECT EXISTS(SELECT 1 FROM evidence_fragments WHERE team_id=NEW.team_id AND fragment_id=NEW.evidence_id
            AND space_id=NEW.shared_space_id AND space_generation=NEW.space_generation) INTO evidence_scope;
        IF NOT evidence_scope THEN RAISE EXCEPTION 'assignment Evidence is outside its publication scope' USING ERRCODE='23514'; END IF;
        topic_ids:=NEW.topic_ids;
    ELSE
        topic_ids:=array_remove(ARRAY[NEW.topic_id,NEW.parent_topic_id],NULL);
    END IF;
    IF cardinality(topic_ids)<>(SELECT count(*) FROM topic_record_heads h
        WHERE h.team_id=NEW.team_id AND h.shared_space_id=NEW.shared_space_id AND h.space_generation=NEW.space_generation
          AND h.kind='topic' AND NOT h.retired AND h.record_id=ANY(topic_ids)) THEN
        RAISE EXCEPTION 'outcome requires distinct Topics in its active scope' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END $$;

CREATE OR REPLACE FUNCTION public.dense_mem_audit_retention_ready(event_id uuid, team uuid, space uuid)
RETURNS boolean LANGUAGE plpgsql SET search_path = pg_catalog, public AS $$
DECLARE
    affected uuid[];
BEGIN
    -- A transaction-wide snapshot could miss an erasure committed before the locks.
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

    -- Do not wait behind an erasure or team removal. Live claims acquire
    -- FOR UPDATE when switching out of queued, before taking the team lock.
    PERFORM id FROM memory_spaces WHERE id=ANY(affected) ORDER BY id FOR KEY SHARE NOWAIT;
    PERFORM id FROM private_memory_erasure_operations
    WHERE team_id=team AND space_id=ANY(affected) AND status IN ('queued','processing')
    ORDER BY id FOR KEY SHARE NOWAIT;

    -- A fresh statement sees protections committed before the locks. Historical
    -- scope membership and an unclaimed queue record alone do not prevent expiry.
    RETURN EXISTS(SELECT FROM memory_spaces WHERE id=space AND team_id=team)
       AND NOT EXISTS(SELECT FROM private_memory_erasure_operations
                      WHERE team_id=team AND space_id=ANY(affected) AND status='processing');
EXCEPTION WHEN lock_not_available THEN RETURN false;
END;
$$;

DROP FUNCTION dense_mem_transfer_staging_team(uuid), dense_mem_transfer_copy_key(text,jsonb),
 dense_mem_team_transfer_available(uuid), dense_mem_team_transfer_revocation_allowed(uuid);
DROP TABLE
 team_transfer_choices,
 team_transfer_comparison_progress,
 team_transfer_comparisons,
 team_transfer_copies,
 team_transfer_embedding_mappings,
 team_transfer_fences,
 team_transfer_fragments,
 team_transfer_group_comparisons,
 team_transfer_identity,
 team_transfer_identity_mappings,
 team_transfer_jobs,
 team_transfer_mapping_snapshots,
 team_transfer_nonces,
 team_transfer_pairings,
 team_transfer_parts,
 team_transfer_privacy_hold_spaces,
 team_transfer_privacy_operations,
 team_transfer_privacy_peer_polls,
 team_transfer_privacy_targets,
 team_transfer_rebuild_consents,
 team_transfer_rebuild_documents,
 team_transfer_rebuild_history,
 team_transfer_record_copies,
 team_transfer_reviews,
 team_transfer_snapshot_cursors,
 team_transfer_start_receipts,
 team_transfer_validated_rows;

-- Only the new installer may publish this receipt after validating both
-- the historical origin set and the original conversion proof.
CREATE OR REPLACE FUNCTION public.dense_mem_v3_ready() RETURNS boolean
 LANGUAGE sql STABLE AS $$
 SELECT EXISTS (SELECT FROM public.v2_compatibility_markers
    WHERE marker_kind='v3_integrity' AND version='dense-mem.v3.integrity.v1' AND status='compatible')
    AND EXISTS (SELECT FROM public.v2_compatibility_markers
    WHERE marker_kind='v3_local_history' AND version='dense-mem.v3.local-history.v1' AND status='compatible');
$$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'team transfer retirement is irreversible'; END $$;
-- +goose StatementEnd
