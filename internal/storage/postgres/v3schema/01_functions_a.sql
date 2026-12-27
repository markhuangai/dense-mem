SET LOCAL check_function_bodies = off;
SET LOCAL search_path = pg_catalog;
CREATE EXTENSION IF NOT EXISTS pgcrypto WITH SCHEMA public;

CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public;

CREATE FUNCTION public.assign_audit_insertion_xid() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    NEW.insertion_xid := pg_current_xact_id();
    RETURN NEW;
END;
$$;

CREATE FUNCTION public.dense_mem_active_space_generation(p_team_id uuid, p_space_id uuid) RETURNS bigint
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'public'
    AS $$
DECLARE
    previous_mode TEXT;
    result_generation BIGINT;
BEGIN
    previous_mode := current_setting('app.tx_mode', true);
    PERFORM set_config('app.tx_mode', 'system', true);
    SELECT generation
    INTO result_generation
    FROM memory_spaces
    WHERE team_id = p_team_id
      AND id = p_space_id
      AND lifecycle_state = 'active';
    PERFORM set_config('app.tx_mode', COALESCE(previous_mode, ''), true);
    RETURN result_generation;
END;
$$;

CREATE FUNCTION public.dense_mem_check_feature_draft() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    PERFORM dense_mem_feature_draft_body(NEW.team_id,NEW.shared_space_id,NEW.space_generation,NEW.owner_profile_id,NEW.draft_id,NEW.version);
    RETURN NULL;
END $$;

CREATE FUNCTION public.dense_mem_check_feature_payload() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE expected TEXT; n INTEGER;
BEGIN
    SELECT kind INTO expected FROM topic_record_revisions WHERE (team_id,shared_space_id,space_generation,record_id,version)=(NEW.team_id,NEW.shared_space_id,NEW.space_generation,NEW.record_id,NEW.version);
    SELECT count(*) INTO n FROM topic_all_revision_payloads WHERE (team_id,shared_space_id,space_generation,record_id,version)=(NEW.team_id,NEW.shared_space_id,NEW.space_generation,NEW.record_id,NEW.version)
        AND kind=expected AND body->>'id'=NEW.record_id::text AND (body->>'version')::bigint=NEW.version;
    IF n<>1 OR (SELECT count(*) FROM topic_all_revision_payloads WHERE (team_id,shared_space_id,space_generation,record_id,version)=(NEW.team_id,NEW.shared_space_id,NEW.space_generation,NEW.record_id,NEW.version))<>1 THEN
        RAISE EXCEPTION 'feature_storage_blocked: missing or mismatched revision payload';
    END IF;
    RETURN NULL;
END $$;

CREATE FUNCTION public.dense_mem_create_operation_log_partition(p_parent regclass, p_day date) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $_$
DECLARE
    part text := CASE WHEN p_day IS NULL THEN 'operation_logs_pdefault'
                      ELSE 'operation_logs_p' || to_char(p_day, 'YYYYMMDD') END;
    bounds text := 'DEFAULT';
BEGIN
    IF (p_parent IS DISTINCT FROM 'public.operation_logs'::regclass
        AND p_parent IS DISTINCT FROM to_regclass('public.operation_logs_partitioned_new'))
        OR (p_day IS NOT NULL AND part !~ '^operation_logs_p[0-9]{8}$') THEN
        RAISE EXCEPTION 'invalid operation log partition';
    END IF;
    IF p_day IS NOT NULL THEN
        bounds := format('FOR VALUES FROM (%L) TO (%L)', p_day::timestamp AT TIME ZONE 'UTC',
            (p_day + 1)::timestamp AT TIME ZONE 'UTC');
    END IF;
    EXECUTE format('CREATE TABLE public.%I PARTITION OF %s %s', part, p_parent, bounds);
    EXECUTE format('ALTER TABLE public.%I ENABLE ROW LEVEL SECURITY', part);
    EXECUTE format('ALTER TABLE public.%I FORCE ROW LEVEL SECURITY', part);
    EXECUTE format('CREATE POLICY operation_logs_system_access ON public.%I
        USING (current_setting(''app.tx_mode'', true) = ''system'')
        WITH CHECK (current_setting(''app.tx_mode'', true) = ''system'')', part);
END
$_$;

CREATE FUNCTION public.dense_mem_enqueue_topic_marker(p_team uuid, p_space uuid, p_generation bigint, p_anchor text, p_id text, p_kind text, p_target text) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE shared_id UUID; active_generation BIGINT;
    scoped_writer BOOLEAN:=COALESCE(p_space IS NOT NULL AND p_generation IS NOT NULL AND current_setting('app.tx_mode',true) IN ('team','profile'),false);
BEGIN
    -- Scoped RLS already fences the shared generation of queued work.
    IF scoped_writer THEN
        PERFORM 1 FROM topic_maintenance_markers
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
        PERFORM 1 FROM topic_maintenance_markers
            WHERE team_id=p_team AND shared_space_id=shared_id AND space_generation=active_generation
            AND anchor_kind=p_anchor AND anchor_id=p_id AND cursor=''
            AND target_kind IS NOT DISTINCT FROM p_kind AND target_id IS NOT DISTINCT FROM p_target
            FOR UPDATE;
        IF FOUND THEN RETURN; END IF;
    END IF;
    INSERT INTO topic_maintenance_markers(team_id,shared_space_id,space_generation,anchor_kind,anchor_id,target_kind,target_id)
        VALUES(p_team,shared_id,active_generation,p_anchor,p_id,p_kind,p_target)
        ON CONFLICT(team_id,shared_space_id,space_generation,anchor_kind,anchor_id) DO UPDATE
        SET marker_sequence=nextval('topic_maintenance_marker_seq'),cursor='',target_kind=EXCLUDED.target_kind,target_id=EXCLUDED.target_id
        WHERE topic_maintenance_markers.cursor<>'' OR topic_maintenance_markers.target_kind IS DISTINCT FROM EXCLUDED.target_kind
        OR topic_maintenance_markers.target_id IS DISTINCT FROM EXCLUDED.target_id;
END $$;

CREATE FUNCTION public.dense_mem_ensure_private_space(p_team uuid, p_membership uuid) RETURNS uuid
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'public'
    AS $$
DECLARE previous_mode TEXT; result UUID; membership_active BOOLEAN;
BEGIN
 previous_mode:=current_setting('app.tx_mode',true);
 IF previous_mode NOT IN ('team','profile','system','migration') OR
  (previous_mode IN ('team','profile') AND NULLIF(current_setting('app.current_team_id',true),'')::uuid IS DISTINCT FROM p_team) THEN
  RAISE EXCEPTION 'private space provisioning is outside the authenticated team';
 END IF;
 PERFORM set_config('app.tx_mode','system',true);
 SELECT membership.status='active' AND actor.active INTO membership_active
 FROM team_memberships membership JOIN actor_identities actor ON actor.id=membership.actor_identity_id
 WHERE membership.id=p_membership AND membership.team_id=p_team FOR SHARE OF membership,actor;
 IF membership_active IS DISTINCT FROM true THEN RAISE EXCEPTION 'private space membership is inactive'; END IF;
 SELECT id INTO result FROM memory_spaces WHERE team_id=p_team AND owner_membership_id=p_membership AND kind='private' AND NOT migration_archive AND lifecycle_state <> 'retired';
 IF result IS NULL THEN
  IF EXISTS(SELECT 1 FROM memory_spaces WHERE team_id=p_team AND owner_membership_id=p_membership AND kind='private' AND NOT migration_archive) THEN
   RAISE EXCEPTION 'retired private space cannot be provisioned again';
  END IF;
  INSERT INTO memory_spaces(team_id,kind,owner_membership_id) VALUES(p_team,'private',p_membership)
  ON CONFLICT(team_id,owner_membership_id) WHERE kind='private' AND NOT migration_archive AND lifecycle_state<>'retired' DO UPDATE SET owner_membership_id=EXCLUDED.owner_membership_id RETURNING id INTO result;
 END IF;
 PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
 RETURN result;
EXCEPTION WHEN OTHERS THEN PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true); RAISE;
END $$;

CREATE FUNCTION public.dense_mem_evidence_fragment_occurrence_defaults() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF dense_mem_transfer_staging_team(NEW.team_id) THEN RETURN NEW; END IF;
    INSERT INTO evidence_occurrences(team_id,occurrence_id,canonical_fragment_id,canonical_owner_profile_id,
        ingest_id,owner_profile_id,space_id,space_generation,evidence_index,content,content_hash,source_type,
        authority,source_ref,source_id,source_revision_id,labels,metadata,force_insert,created_at)
    VALUES(NEW.team_id,NEW.fragment_id,NEW.fragment_id,NEW.owner_profile_id,NEW.ingest_id,NEW.owner_profile_id,
        NEW.space_id,NEW.space_generation,NEW.evidence_index,NEW.content,NEW.content_hash,NEW.source_type,
        NEW.authority,NEW.source_ref,NEW.source_id,NEW.source_revision_id,NEW.labels,NEW.metadata,NEW.force_insert,NEW.created_at)
    ON CONFLICT(team_id,occurrence_id) DO NOTHING;
    RETURN NEW;
END $$;

CREATE FUNCTION public.dense_mem_evidence_lifecycle_occurrence_defaults() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
    IF NEW.target_occurrence_id IS NULL THEN
        NEW.target_occurrence_id := NEW.target_fragment_id;
    END IF;
    IF NEW.replacement_occurrence_id IS NULL AND NEW.replacement_fragment_id IS NOT NULL THEN
        NEW.replacement_occurrence_id := NEW.replacement_fragment_id;
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION public.dense_mem_evidence_security_lineage_defaults() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
    IF NEW.occurrence_id IS NULL THEN
        NEW.occurrence_id := NEW.fragment_id;
    END IF;
    IF NEW.evidence_owner_profile_id IS NULL THEN
        NEW.evidence_owner_profile_id := NEW.owner_profile_id;
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION public.dense_mem_feature_catalog_fingerprint() RETURNS text
    LANGUAGE sql STABLE
    AS $$
    SELECT 'sha256:'||encode(sha256(convert_to(COALESCE(jsonb_agg(jsonb_build_object(
        'name',c.relname,'rls',c.relrowsecurity,'force_rls',c.relforcerowsecurity,
        'columns',(SELECT jsonb_agg(jsonb_build_array(a.attname,format_type(a.atttypid,a.atttypmod),a.attnotnull) ORDER BY a.attnum)
            FROM pg_attribute a WHERE a.attrelid=c.oid AND a.attnum>0 AND NOT a.attisdropped),
        'constraints',(SELECT jsonb_agg(jsonb_build_array(f.conname,pg_get_constraintdef(f.oid,true),f.convalidated) ORDER BY f.conname)
            FROM pg_constraint f WHERE f.conrelid=c.oid),
        'policies',(SELECT jsonb_agg(jsonb_build_array(p.polname,p.polcmd,p.polpermissive,p.polroles,pg_get_expr(p.polqual,p.polrelid),pg_get_expr(p.polwithcheck,p.polrelid)) ORDER BY p.polname)
            FROM pg_policy p WHERE p.polrelid=c.oid),
        'triggers',(SELECT jsonb_agg(jsonb_build_array(t.tgname,pg_get_triggerdef(t.oid,true),t.tgenabled,pg_get_functiondef(t.tgfoid)) ORDER BY t.tgname)
            FROM pg_trigger t WHERE t.tgrelid=c.oid AND NOT t.tgisinternal
            AND (c.relname NOT LIKE 'ontology_%_payloads' OR t.tgname IN ('feature_append_only','feature_storage_write_gate'))),
        'view',CASE WHEN c.relkind='v' THEN pg_get_viewdef(c.oid,true) END
    ) ORDER BY c.relname)::text,'[]'),'UTF8')),'hex')
    FROM pg_class c WHERE c.relnamespace='public'::regnamespace AND c.relkind IN ('r','p','v') AND c.relname<>'goose_db_version';
$$;

CREATE FUNCTION public.dense_mem_feature_draft_body(team uuid, space uuid, generation bigint, owner_id uuid, id uuid, revision bigint) RETURNS jsonb
    LANGUAGE plpgsql STABLE
    AS $$
DECLARE stored topic_draft_envelopes%ROWTYPE; result JSONB; items JSONB; n INTEGER; distinct_n INTEGER;
BEGIN
    SELECT * INTO stored FROM topic_draft_envelopes WHERE (team_id,shared_space_id,space_generation,owner_profile_id,draft_id,version)=(team,space,generation,owner_id,id,revision);
    IF NOT FOUND THEN RAISE EXCEPTION 'feature_storage_blocked: missing draft envelope'; END IF;
    result := stored.envelope;
    SELECT count(*),count(DISTINCT (container,ordinal)) INTO n,distinct_n FROM topic_all_draft_payloads
        WHERE (team_id,shared_space_id,space_generation,owner_profile_id,draft_id,version)=(team,space,generation,owner_id,id,revision);
    IF n<>stored.edit_count+stored.change_count OR n<>distinct_n THEN RAISE EXCEPTION 'feature_storage_blocked: draft payload count mismatch'; END IF;
    IF stored.edits_shape<>'missing' THEN
        SELECT COALESCE(jsonb_agg(body ORDER BY ordinal),'[]'::jsonb) INTO items FROM topic_all_draft_payloads
            WHERE (team_id,shared_space_id,space_generation,owner_profile_id,draft_id,version)=(team,space,generation,owner_id,id,revision) AND container='edit';
        result := jsonb_set(result,'{draft,edits}',CASE WHEN stored.edits_shape='null' THEN 'null'::jsonb ELSE items END);
    END IF;
    IF stored.changes_shape<>'missing' THEN
        SELECT COALESCE(jsonb_agg(body ORDER BY ordinal),'[]'::jsonb) INTO items FROM topic_all_draft_payloads
            WHERE (team_id,shared_space_id,space_generation,owner_profile_id,draft_id,version)=(team,space,generation,owner_id,id,revision) AND container='change';
        result := jsonb_set(result,'{prepared,changes}',CASE WHEN stored.changes_shape='null' THEN 'null'::jsonb ELSE items END);
    END IF;
    RETURN result;
END $$;

CREATE FUNCTION public.dense_mem_feature_payload_table(record_kind text, draft boolean) RETURNS text
    LANGUAGE plpgsql IMMUTABLE STRICT
    AS $$
DECLARE prefix text;
BEGIN
    prefix:=CASE record_kind WHEN 'topic' THEN 'topic' WHEN 'assignment' THEN 'topic_membership'
        WHEN 'evidence_group' THEN 'evidence_equivalence' WHEN 'override' THEN 'historical_topic_override' END;
    IF prefix IS NULL THEN RAISE EXCEPTION 'unsupported topic payload kind'; END IF;
    RETURN prefix || CASE WHEN draft THEN '_draft_payloads' ELSE '_revision_payloads' END;
END $$;

CREATE FUNCTION public.dense_mem_guard_private_generation_rebase() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF current_setting('app.tx_mode',true)='system'
  AND OLD.space_id=NULLIF(current_setting('app.private_erasure_rebase_space_id',true),'')::uuid
  AND NOT dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN
  RAISE EXCEPTION 'private erasure rebase can change only the placement generation';
 END IF;
 RETURN NEW;
END $$;

CREATE FUNCTION public.dense_mem_guard_private_hold() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF OLD.space_id IS NOT NULL AND current_setting('app.tx_mode',true)<>'migration' THEN
  -- ExecuteClaim locked this space's lineage and checked its holds once,
  -- under locks, before the purge; skip the per-row lineage work for its rows.
  IF current_setting('app.tx_mode',true)='system'
     AND OLD.space_id=NULLIF(current_setting('app.private_erasure_space_id',true),'')::uuid THEN
   IF EXISTS(SELECT 1 FROM private_memory_erasure_operations operation
      JOIN memory_spaces space ON space.id=OLD.space_id AND space.team_id=operation.team_id
      WHERE operation.id=NULLIF(current_setting('app.private_erasure_operation_id',true),'')::uuid
        AND operation.status='processing') THEN
    RETURN OLD;
   END IF;
  END IF;
  PERFORM 1 FROM memory_spaces WHERE id IN (SELECT space_id FROM dense_mem_private_lineage_spaces(OLD.space_id)) ORDER BY id FOR KEY SHARE;
  IF dense_mem_private_space_held(OLD.space_id) THEN RAISE EXCEPTION 'private memory legal hold blocks deletion'; END IF;
 END IF;
 RETURN OLD;
END $$;

CREATE FUNCTION public.dense_mem_guard_session_diagnostic() RETURNS trigger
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
           AND NOT EXISTS (SELECT 1 FROM private_memory_legal_holds
               WHERE space_id = OLD.space_id AND released_at IS NULL) THEN
            RETURN OLD;
        END IF;
    END IF;
    RAISE EXCEPTION 'session diagnostics are immutable except for expired unheld retention or private erasure';
END $$;

CREATE FUNCTION public.dense_mem_guard_session_projection() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
    IF TG_OP = 'DELETE' THEN
        IF current_setting('app.tx_mode', true) = 'system'
           AND NULLIF(current_setting('app.private_erasure_space_id', true), '')::uuid = OLD.space_id THEN
            RETURN OLD;
        END IF;
        RAISE EXCEPTION 'session intake can be deleted only by private erasure';
    END IF;
    IF (to_jsonb(NEW) - 'result') <> (to_jsonb(OLD) - 'result') THEN
        RAISE EXCEPTION 'session intake is immutable';
    END IF;
    IF OLD.result IS NOT NULL
       AND (TG_TABLE_NAME = 'session_events' OR OLD.result->>'processing_state' = 'completed') THEN
        RAISE EXCEPTION 'completed session result is immutable';
    END IF;
    RETURN NEW;
END $$;

CREATE FUNCTION public.dense_mem_guard_topic_allowance() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF OLD.kind='allowance' OR (TG_OP='UPDATE' AND NEW.kind='allowance') THEN
  RAISE EXCEPTION 'ontology allowance history is immutable';
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END $$;

CREATE FUNCTION public.dense_mem_guard_topic_attempt() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF NEW.estimated_input_tokens IS NULL OR NEW.max_output_tokens IS NULL
     OR NEW.reserved_input<>0 OR NEW.reserved_output<>0 OR NEW.reconciled_at IS NOT NULL
     OR NEW.reported_input IS NOT NULL OR NEW.reported_output IS NOT NULL OR NEW.reported_total IS NOT NULL THEN
   RAISE EXCEPTION 'ontology spending reservations are retired; record per-call admission';
  END IF;
 ELSIF TG_OP='DELETE' OR OLD.reconciled_at IS NOT NULL OR NEW.reconciled_at IS NULL
    OR ROW(NEW.batch_id,NEW.assessment_id,NEW.attempt,NEW.window_id,NEW.reserved_input,NEW.reserved_output,NEW.admitted_at,NEW.estimated_input_tokens,NEW.max_output_tokens)
       IS DISTINCT FROM ROW(OLD.batch_id,OLD.assessment_id,OLD.attempt,OLD.window_id,OLD.reserved_input,OLD.reserved_output,OLD.admitted_at,OLD.estimated_input_tokens,OLD.max_output_tokens) THEN
  RAISE EXCEPTION 'ontology admission identity is immutable and terminal usage records once';
 END IF;
 RETURN NEW;
END $$;

CREATE FUNCTION public.dense_mem_guard_topic_draft() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN RAISE EXCEPTION 'ontology drafts cannot be deleted'; END IF;
    IF NEW.team_id <> OLD.team_id OR NEW.shared_space_id <> OLD.shared_space_id
       OR NEW.space_generation <> OLD.space_generation OR NEW.owner_profile_id <> OLD.owner_profile_id
       OR NEW.draft_id <> OLD.draft_id OR NEW.version <> OLD.version + 1 OR OLD.state <> 'open' THEN
        RAISE EXCEPTION 'ontology draft identity is immutable and only open drafts can advance';
    END IF;
    RETURN NEW;
END $$;

CREATE FUNCTION public.dense_mem_guard_topic_head() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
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

CREATE FUNCTION public.dense_mem_guard_topic_window() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  IF COALESCE((NEW.policy->>'context_window_tokens')::bigint,0) NOT BETWEEN 1 AND 1000000000
     OR NEW.policy ? 'input_tokens' OR NEW.policy ? 'output_tokens'
     OR ROW(NEW.charged_input,NEW.charged_output,NEW.reported_input,NEW.reported_output,NEW.reserved_input,NEW.reserved_output,NEW.additional_input,NEW.additional_output,NEW.overrun)
        IS DISTINCT FROM ROW(0::bigint,0::bigint,0::bigint,0::bigint,0::bigint,0::bigint,0::bigint,0::bigint,false) THEN
   RAISE EXCEPTION 'ontology spending budgets are retired; configure per-call context capacity';
  END IF;
 ELSIF TG_OP='DELETE' OR NEW IS DISTINCT FROM OLD THEN
  RAISE EXCEPTION 'ontology window identity, policy and historical accounting are immutable';
 END IF;
 RETURN NEW;
END $$;

CREATE FUNCTION public.dense_mem_heading_input_hash(title text, body text) RETURNS text
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
    AS $$
 SELECT encode(sha256(convert_to(title || chr(10) || btrim(body,ws),'UTF8')),'hex')
 FROM (VALUES (U&'\0009\000A\000B\000C\000D\0020\0085\00A0\1680\2000\2001\2002\2003\2004\2005\2006\2007\2008\2009\200A\2028\2029\202F\205F\3000')) AS spaces(ws)
$$;

CREATE FUNCTION public.dense_mem_inherited_private_scope() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
 IF TG_TABLE_NAME='semantic_assessments' THEN
  SELECT space_id,space_generation INTO NEW.space_id,NEW.space_generation FROM knowledge_ingests
  WHERE team_id=NEW.team_id AND ingest_id=NEW.attempt_id AND owner_profile_id=NEW.owner_profile_id;
 ELSE
  SELECT space_id,space_generation INTO NEW.space_id,NEW.space_generation FROM remember_attempts
  WHERE team_id=NEW.team_id AND attempt_id=NEW.attempt_id AND owner_profile_id=NEW.owner_profile_id;
 END IF;
 IF NOT FOUND THEN RAISE EXCEPTION 'private history has no authoritative submission'; END IF;
 RETURN NEW;
END $$;

CREATE FUNCTION public.dense_mem_initialize_membership_private_space() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'public'
    AS $$
DECLARE previous_mode text:=current_setting('app.tx_mode',true);
BEGIN
    IF NEW.status='active' AND NOT NEW.transfer_access_denied THEN
        PERFORM set_config('app.tx_mode','system',true);
        IF EXISTS(SELECT 1 FROM actor_identities WHERE id=NEW.actor_identity_id AND active) THEN
            PERFORM dense_mem_ensure_private_space(NEW.team_id,NEW.id);
        END IF;
        PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
    END IF;
    RETURN NEW;
END $$;

CREATE FUNCTION public.dense_mem_initialize_team_shared_space() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'public'
    AS $$
DECLARE
    previous_mode TEXT;
    space_matches BOOLEAN;
BEGIN
    INSERT INTO memory_spaces (team_id, kind)
    VALUES (NEW.id, 'team_shared')
    ON CONFLICT DO NOTHING;
    RETURN NEW;
END;
$$;

CREATE FUNCTION public.dense_mem_insert_topic_revision(team uuid, space uuid, generation bigint, publication uuid, payload jsonb) RETURNS void
    LANGUAGE plpgsql
    AS $$
BEGIN
    INSERT INTO topic_record_revisions(team_id,shared_space_id,space_generation,record_id,version,kind,publication_id,retired,fingerprint)
        VALUES(team,space,generation,(payload->>'id')::uuid,(payload->>'version')::bigint,payload->>'kind',publication,(payload->>'retired')::boolean,payload->>'fingerprint');
    PERFORM dense_mem_store_feature_revision(team,space,generation,(payload->>'id')::uuid,(payload->>'version')::bigint,payload->>'kind',payload);
END $$;

CREATE FUNCTION public.dense_mem_lock_memory_space(p_team_id uuid, p_space_id uuid) RETURNS boolean
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'public'
    AS $$
DECLARE
    previous_mode TEXT;
    locked_space_id UUID;
BEGIN
    previous_mode := current_setting('app.tx_mode', true);
    PERFORM set_config('app.tx_mode', 'system', true);
    SELECT id
    INTO locked_space_id
    FROM memory_spaces
    WHERE team_id = p_team_id
      AND id = p_space_id
    FOR SHARE NOWAIT;
    PERFORM set_config('app.tx_mode', COALESCE(previous_mode, ''), true);
    RETURN locked_space_id IS NOT NULL;
EXCEPTION WHEN OTHERS THEN
    PERFORM set_config('app.tx_mode', COALESCE(previous_mode, ''), true);
    RAISE;
END;
$$;

CREATE FUNCTION public.dense_mem_maintain_operation_log_partitions(p_retention_days integer, p_max_bytes bigint, p_precreate_days integer DEFAULT 7, p_lock_timeout_ms integer DEFAULT 2000) RETURNS TABLE(lock_acquired boolean, created_partitions integer, dropped_expired_partitions integer, dropped_budget_partitions integer, pruned_default_rows bigint, pruned_boundary_rows bigint, reclaimed_bytes bigint, total_bytes bigint, active_day_bytes bigint, default_bytes bigint, default_nonempty boolean, default_conflict_days integer, retention_pending boolean)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $_$
DECLARE
    utc_today date := (transaction_timestamp() AT TIME ZONE 'UTC')::date;
    cutoff timestamptz := ((transaction_timestamp() AT TIME ZONE 'UTC') - make_interval(days => p_retention_days)) AT TIME ZONE 'UTC';
    cutoff_day date := (cutoff AT TIME ZONE 'UTC')::date;
    parent_oid regclass := 'public.operation_logs'::regclass;
    part record;
    part_day date;
    part_name text;
    day_start timestamptz;
    day_end timestamptz;
    conflicting integer;
    overlap_bytes bigint;
    prior_default_bytes bigint;
    live_row record;
    live_payload jsonb;
    live_rows jsonb[];
    moved_rows public.operation_logs[];
    limit_rows constant integer := 10000;
BEGIN
    IF current_setting('app.tx_mode', true) IS DISTINCT FROM 'system' THEN
        RAISE EXCEPTION 'operation log partition maintenance requires system transaction mode' USING ERRCODE = '42501';
    END IF;
    IF p_retention_days IS NULL OR p_retention_days NOT BETWEEN 1 AND 365
        OR p_max_bytes IS NULL OR p_max_bytes <= 0
        OR p_precreate_days IS NULL OR p_precreate_days NOT BETWEEN 1 AND 30
        OR p_lock_timeout_ms IS NULL OR p_lock_timeout_ms NOT BETWEEN 100 AND 30000 THEN
        RAISE EXCEPTION 'invalid operation log partition maintenance settings' USING ERRCODE = '22023';
    END IF;

    created_partitions := 0;
    dropped_expired_partitions := 0;
    dropped_budget_partitions := 0;
    pruned_default_rows := 0;
    pruned_boundary_rows := 0;
    reclaimed_bytes := 0;
    default_conflict_days := 0;
    retention_pending := false;
    lock_acquired := pg_try_advisory_xact_lock(hashtextextended('dense_mem:operation_logs:partition_maintenance', 0));
    IF lock_acquired THEN
        PERFORM set_config('lock_timeout', p_lock_timeout_ms::text || 'ms', true);
        FOR part_day IN SELECT utc_today + n FROM generate_series(0, p_precreate_days) n LOOP
            part_name := 'operation_logs_p' || to_char(part_day, 'YYYYMMDD');
            IF EXISTS (SELECT FROM pg_inherits WHERE inhparent = parent_oid AND inhrelid = to_regclass(format('public.%I', part_name))) THEN
                CONTINUE;
            END IF;
            -- Lock before inspecting the default partition so a concurrent insert
            -- cannot make the new partition's bounds invalid.
            LOCK TABLE ONLY public.operation_logs IN ACCESS EXCLUSIVE MODE;
            day_start := part_day::timestamp AT TIME ZONE 'UTC';
            day_end := (part_day + 1)::timestamp AT TIME ZONE 'UTC';
            SELECT count(*), coalesce(sum(bytes), 0) INTO conflicting, overlap_bytes FROM (
                SELECT pg_column_size(ROW(d.*)) AS bytes FROM public.operation_logs_pdefault d
                WHERE "timestamp" >= day_start AND "timestamp" < day_end LIMIT limit_rows + 1
            ) AS overlap;
            IF conflicting > limit_rows OR overlap_bytes > 8388608 THEN
                default_conflict_days := default_conflict_days + 1;
                CONTINUE;
            END IF;
            WITH moved AS (
                DELETE FROM public.operation_logs_pdefault WHERE "timestamp" >= day_start AND "timestamp" < day_end
                RETURNING *
            )
            SELECT array_agg(ROW(moved.*)::public.operation_logs) INTO moved_rows FROM moved;
            PERFORM public.dense_mem_create_operation_log_partition(parent_oid, part_day);
            INSERT INTO public.operation_logs SELECT * FROM unnest(moved_rows);
            created_partitions := created_partitions + 1;
        END LOOP;

        SELECT usage.total_bytes INTO total_bytes FROM public.dense_mem_measure_operation_log_storage() usage;
        FOR part IN
            SELECT c.oid, c.relname, pg_total_relation_size(c.oid) AS bytes
            FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
            JOIN pg_namespace n ON n.oid = c.relnamespace
            WHERE i.inhparent = parent_oid AND n.nspname = 'public' AND c.relispartition
              AND c.relname ~ '^operation_logs_p[0-9]{8}$'
              AND c.relname < 'operation_logs_p' || to_char(utc_today, 'YYYYMMDD')
            ORDER BY c.relname
        LOOP
            part_day := make_date(substr(part.relname, 17, 4)::int, substr(part.relname, 21, 2)::int, substr(part.relname, 23, 2)::int);
            IF part_day >= cutoff_day AND total_bytes < p_max_bytes THEN
                EXIT;
            END IF;
            EXECUTE format('DROP TABLE public.%I', part.relname);
            reclaimed_bytes := reclaimed_bytes + part.bytes;
            total_bytes := total_bytes - part.bytes;
            IF part_day < cutoff_day THEN
                dropped_expired_partitions := dropped_expired_partitions + 1;
            ELSE
                dropped_budget_partitions := dropped_budget_partitions + 1;
            END IF;
        END LOOP;

        DELETE FROM public.operation_logs_pdefault
        WHERE ctid IN (SELECT ctid FROM public.operation_logs_pdefault WHERE "timestamp" < cutoff LIMIT limit_rows);
        GET DIAGNOSTICS pruned_default_rows = ROW_COUNT;
        part_name := 'operation_logs_p' || to_char(cutoff_day, 'YYYYMMDD');
        IF EXISTS (SELECT FROM pg_inherits WHERE inhparent = parent_oid AND inhrelid = to_regclass(format('public.%I', part_name))) THEN
            EXECUTE format('DELETE FROM public.%1$I WHERE ctid IN
                (SELECT ctid FROM public.%1$I WHERE "timestamp" < $1 LIMIT $2)', part_name) USING cutoff, limit_rows;
            GET DIAGNOSTICS pruned_boundary_rows = ROW_COUNT;
        END IF;
        SELECT EXISTS (SELECT FROM public.operation_logs WHERE "timestamp" < cutoff) INTO retention_pending;
    END IF;

    SELECT usage.total_bytes, usage.active_day_bytes, usage.default_bytes, usage.default_nonempty
    INTO total_bytes, active_day_bytes, default_bytes, default_nonempty
    FROM public.dense_mem_measure_operation_log_storage() usage;
    IF lock_acquired AND total_bytes >= p_max_bytes
        AND current_setting('transaction_isolation') = 'read committed'
        AND EXISTS (SELECT FROM pg_class WHERE oid = 'public.operation_logs_pdefault'::regclass
            AND (pg_relation_size(oid) > 0 OR pg_relation_size(reltoastrelid) > 0)) THEN
        LOCK TABLE ONLY public.operation_logs_pdefault IN ACCESS EXCLUSIVE MODE;
        -- The buffer must own its TOAST payloads before TRUNCATE replaces the storage.
        conflicting := 0;
        overlap_bytes := 0;
        FOR live_row IN SELECT d.* FROM public.operation_logs_pdefault d LIMIT limit_rows + 1 LOOP
            conflicting := conflicting + 1;
            EXIT WHEN conflicting > limit_rows;
            live_payload := to_jsonb(live_row);
            overlap_bytes := overlap_bytes + pg_column_size(live_payload);
            EXIT WHEN overlap_bytes > 8388608;
            live_rows := array_append(live_rows, live_payload);
        END LOOP;
        IF conflicting <= limit_rows AND overlap_bytes <= 8388608
            AND (conflicting = 0 OR default_bytes > 2 * overlap_bytes + 1048576) THEN
            prior_default_bytes := pg_total_relation_size('public.operation_logs_pdefault');
            TRUNCATE ONLY public.operation_logs_pdefault;
            INSERT INTO public.operation_logs_pdefault SELECT log.*
            FROM unnest(live_rows) AS entry(payload)
            CROSS JOIN LATERAL jsonb_populate_record(NULL::public.operation_logs, entry.payload) AS log;
            SELECT usage.total_bytes, usage.active_day_bytes, usage.default_bytes, usage.default_nonempty
            INTO total_bytes, active_day_bytes, default_bytes, default_nonempty
            FROM public.dense_mem_measure_operation_log_storage() usage;
            reclaimed_bytes := reclaimed_bytes + greatest(0, prior_default_bytes - default_bytes);
        END IF;
    END IF;
    RETURN NEXT;
END
$_$;
