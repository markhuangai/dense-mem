CREATE FUNCTION public.dense_mem_measure_operation_log_storage() RETURNS TABLE(total_bytes bigint, active_day_bytes bigint, default_bytes bigint, default_nonempty boolean)
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public', 'pg_temp'
    AS $$
    SELECT COALESCE(sum(bytes), 0)::bigint,
        COALESCE(sum(bytes) FILTER (WHERE relname = 'operation_logs_p' || to_char(statement_timestamp() AT TIME ZONE 'UTC', 'YYYYMMDD')), 0)::bigint,
        COALESCE(sum(bytes) FILTER (WHERE relname = 'operation_logs_pdefault'), 0)::bigint,
        EXISTS (SELECT FROM public.operation_logs_pdefault)
    FROM (
        SELECT c.relname, pg_total_relation_size(c.oid) AS bytes
        FROM pg_inherits i JOIN pg_class c ON i.inhrelid = c.oid
        WHERE i.inhparent = 'public.operation_logs'::regclass
    ) AS partitions
    HAVING current_setting('app.tx_mode', true) = 'system';
$$;

CREATE FUNCTION public.dense_mem_memory_space_defaults() RETURNS trigger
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
    IF TG_OP='INSERT' AND dense_mem_transfer_staging_team(NEW.team_id)
       AND NEW.space_generation>0 AND NEW.space_generation<=current_generation THEN RETURN NEW; END IF;
    IF current_state<>'active' THEN RAISE EXCEPTION 'memory space is not writable'; END IF;
    IF NEW.space_generation IS NULL OR NEW.space_generation=0 THEN NEW.space_generation:=current_generation;
    ELSIF NEW.space_generation IS DISTINCT FROM current_generation THEN
        RAISE EXCEPTION 'memory space generation is stale';
    END IF;
    RETURN NEW;
END $$;

CREATE FUNCTION public.dense_mem_note_private_content() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'public'
    AS $$
DECLARE previous_mode TEXT;
BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
 previous_mode:=current_setting('app.tx_mode',true);
 PERFORM set_config('app.tx_mode','system',true);
 UPDATE memory_spaces SET private_content_at=GREATEST(COALESCE(private_content_at,NEW.created_at),NEW.created_at),updated_at=GREATEST(updated_at,NEW.created_at) WHERE id=NEW.space_id AND kind='private';
 PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
 RETURN NEW;
EXCEPTION WHEN OTHERS THEN PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true); RAISE;
END $$;

CREATE FUNCTION public.dense_mem_persist_topic_draft(team uuid, space uuid, generation bigint, owner_id uuid, operation text, request_fingerprint text, previous bigint, payload jsonb) RETURNS boolean
    LANGUAGE plpgsql
    AS $$
DECLARE id UUID; revision BIGINT; draft_state TEXT; updated TIMESTAMPTZ; changed INTEGER;
BEGIN
    id := (payload#>>'{draft,id}')::uuid;
    revision := (payload#>>'{draft,version}')::bigint;
    draft_state := payload#>>'{draft,state}';
    updated := (payload#>>'{draft,updated_at}')::timestamptz;
    IF previous=0 THEN
        INSERT INTO topic_draft_heads(team_id,shared_space_id,space_generation,owner_profile_id,draft_id,version,state,updated_at)
            VALUES(team,space,generation,owner_id,id,revision,draft_state,updated);
    ELSE
        UPDATE topic_draft_heads SET version=revision,state=draft_state,updated_at=updated
            WHERE (team_id,shared_space_id,space_generation,owner_profile_id,draft_id,version)=(team,space,generation,owner_id,id,previous) AND state='open';
        GET DIAGNOSTICS changed=ROW_COUNT;
        IF changed<>1 THEN RETURN false; END IF;
    END IF;
    INSERT INTO topic_draft_revisions(team_id,shared_space_id,space_generation,owner_profile_id,draft_id,version,operation_key,request_hash)
        VALUES(team,space,generation,owner_id,id,revision,operation,request_fingerprint);
    PERFORM dense_mem_store_feature_draft(team,space,generation,owner_id,id,revision,payload);
    RETURN true;
END $$;

CREATE FUNCTION public.dense_mem_private_generation_rebase(old_row jsonb, new_row jsonb) RETURNS boolean
    LANGUAGE sql STABLE
    AS $$
 SELECT current_setting('app.tx_mode',true)='system'
 AND NULLIF(current_setting('app.private_erasure_rebase_space_id',true),'')::uuid=(old_row->>'space_id')::uuid
 -- PostgreSQL computes generated search_tsv after BEFORE triggers; document_text remains immutable here.
 AND (old_row-ARRAY['space_generation','search_tsv'])=(new_row-ARRAY['space_generation','search_tsv'])
 AND (new_row->>'space_generation')::bigint=(old_row->>'space_generation')::bigint+1
 AND EXISTS(SELECT 1 FROM memory_spaces space WHERE space.id=(new_row->>'space_id')::uuid AND space.team_id=(new_row->>'team_id')::uuid AND space.kind='private' AND space.lifecycle_state='active' AND space.generation=(new_row->>'space_generation')::bigint)
 AND EXISTS(SELECT 1 FROM private_memory_erasure_operations WHERE id=NULLIF(current_setting('app.private_erasure_operation_id',true),'')::uuid AND status='processing' AND team_id=(old_row->>'team_id')::uuid)
 AND EXISTS(SELECT 1 FROM private_memory_migration_state WHERE singleton AND phase='complete');
$$;

CREATE FUNCTION public.dense_mem_private_lineage_spaces(p_space uuid, p_legacy uuid DEFAULT NULL::uuid) RETURNS TABLE(space_id uuid, legacy_source boolean)
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'public'
    AS $$
DECLARE previous_mode TEXT;
BEGIN
 previous_mode:=current_setting('app.tx_mode',true);
 PERFORM set_config('app.tx_mode','system',true);
 RETURN QUERY WITH target AS (SELECT id,team_id,CASE WHEN migration_archive THEN NULL ELSE owner_membership_id END owner_membership_id FROM memory_spaces WHERE id=p_space AND kind='private'),
 roots AS (SELECT mapping.* FROM private_memory_migration_records mapping,target
  WHERE mapping.team_id=target.team_id AND mapping.purged_at IS NULL AND (mapping.destination_space_id=target.id OR mapping.original_membership_ids @> ARRAY[target.owner_membership_id] OR mapping.source_space_id=p_legacy)),
 records AS (SELECT mapping.* FROM private_memory_migration_records mapping JOIN roots ON mapping.team_id=roots.team_id AND mapping.source_table=roots.source_table AND mapping.source_key=roots.source_key AND mapping.source_space_id=roots.source_space_id AND mapping.source_generation=roots.source_generation WHERE mapping.purged_at IS NULL)
 SELECT p_space,false UNION SELECT destination_space_id,false FROM records UNION SELECT source_space_id,true FROM records
 UNION SELECT owner_space.id,false FROM memory_spaces owner_space JOIN roots
  ON owner_space.team_id=roots.team_id AND owner_space.owner_membership_id=ANY(roots.original_membership_ids)
  WHERE owner_space.kind='private' AND NOT owner_space.migration_archive;
 PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
EXCEPTION WHEN OTHERS THEN PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true); RAISE;
END $$;

CREATE FUNCTION public.dense_mem_private_migration_write_gate() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'public'
    AS $$
DECLARE previous_mode TEXT; migration_phase TEXT;
BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
 previous_mode:=current_setting('app.tx_mode',true);
 PERFORM set_config('app.tx_mode','system',true);
 SELECT phase INTO migration_phase FROM private_memory_migration_state WHERE singleton;
 PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
 IF migration_phase <> 'complete' AND previous_mode IS DISTINCT FROM 'migration' THEN
  RAISE EXCEPTION 'private memory maintenance is incomplete';
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END $$;

CREATE FUNCTION public.dense_mem_private_space_held(p_space uuid, p_legacy uuid DEFAULT NULL::uuid) RETURNS boolean
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'public'
    AS $$
DECLARE previous_mode TEXT; held BOOLEAN;
BEGIN
 previous_mode:=current_setting('app.tx_mode',true);
 PERFORM set_config('app.tx_mode','system',true);
 SELECT EXISTS(SELECT 1 FROM private_memory_legal_holds hold
 JOIN dense_mem_private_lineage_spaces(p_space,p_legacy) lineage ON lineage.space_id=hold.space_id
 WHERE hold.released_at IS NULL) INTO held;
 PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
 RETURN held;
EXCEPTION WHEN OTHERS THEN PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true); RAISE;
END $$;

CREATE FUNCTION public.dense_mem_project_membership_pair() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.kind='assignment' THEN
        SELECT (body#>>'{assignment,source,id}')::uuid,(body#>>'{assignment,definition_id}')::uuid
          INTO STRICT NEW.evidence_id,NEW.topic_id FROM topic_membership_revision_payloads
          WHERE (team_id,shared_space_id,space_generation,record_id,version)=
                (NEW.team_id,NEW.shared_space_id,NEW.space_generation,NEW.record_id,NEW.version);
    ELSE
        NEW.evidence_id:=NULL; NEW.topic_id:=NULL;
    END IF;
    RETURN NEW;
END $$;

CREATE FUNCTION public.dense_mem_project_operation_log_attrs() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
	NEW.invocation_id := NULLIF(NEW.attrs ->> 'invocation_id', '');
	NEW.reference_type := NULLIF(NEW.attrs ->> 'reference_type', '');
	NEW.reference_id := NULLIF(NEW.attrs ->> 'reference_id', '');
	RETURN NEW;
END;
$$;

CREATE FUNCTION public.dense_mem_reject_topic_allowance() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF NEW.kind='allowance' THEN RAISE EXCEPTION 'ontology allowance grants are retired'; END IF;
 RETURN NEW;
END $$;

CREATE FUNCTION public.dense_mem_resolve_memory_handle(p_team uuid, p_table text, p_id uuid, p_space uuid DEFAULT NULL::uuid) RETURNS uuid
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'public'
    AS $$
DECLARE previous_mode TEXT; allowed_spaces UUID[]; owner UUID; destination UUID;
BEGIN
 previous_mode:=current_setting('app.tx_mode',true);
 IF p_table <> 'evidence_fragments' OR
  previous_mode NOT IN ('team','profile') OR
  p_team IS DISTINCT FROM NULLIF(current_setting('app.current_team_id',true),'')::uuid THEN RETURN p_id; END IF;
 owner:=NULLIF(current_setting('app.memory_owner_id',true),'')::uuid;
 allowed_spaces:=string_to_array(NULLIF(current_setting('app.allowed_space_ids',true),''),',')::uuid[];
 PERFORM set_config('app.tx_mode','system',true);
 SELECT (mapping.destination_key->>1)::uuid INTO destination
 FROM private_memory_migration_records mapping
 JOIN memory_spaces space ON space.team_id=mapping.team_id AND space.id=mapping.destination_space_id
  AND space.generation=mapping.destination_generation AND space.lifecycle_state='active' AND space.kind='private'
 JOIN team_memberships membership ON membership.team_id=space.team_id AND membership.id=space.owner_membership_id AND membership.status='active'
 JOIN actor_identities actor ON actor.id=membership.actor_identity_id AND actor.active
 JOIN ownership_aliases alias ON alias.team_id=membership.team_id AND alias.canonical_identity_id=membership.actor_identity_id AND alias.legacy_owner_id=owner
 WHERE mapping.team_id=p_team AND mapping.source_table=p_table AND mapping.source_key->>1=p_id::text
  AND mapping.destination_membership_id=membership.id AND mapping.destination_space_id=ANY(allowed_spaces)
  AND (p_space IS NULL OR p_space=mapping.destination_space_id)
  AND mapping.completed AND NOT mapping.sealed AND mapping.purged_at IS NULL;
 PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
 RETURN COALESCE(destination,p_id);
EXCEPTION WHEN OTHERS THEN PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true); RAISE;
END $$;

CREATE FUNCTION public.dense_mem_schedule_community_placement() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE due timestamptz:=statement_timestamp(); material_version bigint;
BEGIN
    IF TG_OP='UPDATE' AND NOT NEW.retired AND NOT OLD.retired THEN
        SELECT material_definition_version INTO material_version FROM topics
          WHERE (team_id,shared_space_id,space_generation,topic_id)=
                (NEW.team_id,NEW.shared_space_id,NEW.space_generation,NEW.record_id);
        IF material_version<>NEW.version THEN
            UPDATE topic_maintenance_community_work SET topic_version=NEW.version,work_id=gen_random_uuid(),
                lease_batch_id=NULL,lease_until=NULL
            WHERE (team_id,shared_space_id,space_generation,topic_id)=
                  (NEW.team_id,NEW.shared_space_id,NEW.space_generation,NEW.record_id);
            UPDATE topic_maintenance_community_work SET parent_topic_version=NEW.version
            WHERE (team_id,shared_space_id,space_generation,parent_topic_id,parent_topic_version)=
                  (OLD.team_id,OLD.shared_space_id,OLD.space_generation,OLD.record_id,OLD.version);
            RETURN NEW;
        END IF;
    END IF;
    IF NEW.retired THEN
        DELETE FROM topic_maintenance_community_work w WHERE
            (w.team_id,w.shared_space_id,w.space_generation,w.topic_id)=
            (NEW.team_id,NEW.shared_space_id,NEW.space_generation,NEW.record_id);
    ELSE
        INSERT INTO topic_maintenance_community_work(team_id,shared_space_id,space_generation,topic_id,topic_version,ready_at)
            VALUES(NEW.team_id,NEW.shared_space_id,NEW.space_generation,NEW.record_id,NEW.version,due)
            ON CONFLICT(team_id,shared_space_id,space_generation,topic_id) DO UPDATE
            SET topic_version=EXCLUDED.topic_version,work_id=EXCLUDED.work_id,ready_at=EXCLUDED.ready_at,
                lease_batch_id=NULL,lease_until=NULL;
    END IF;
    IF TG_OP='UPDATE' AND (OLD.version,OLD.retired) IS DISTINCT FROM (NEW.version,NEW.retired) THEN
        UPDATE topic_maintenance_community_work w SET work_id=gen_random_uuid(),ready_at=due,lease_batch_id=NULL,lease_until=NULL
        WHERE (w.team_id,w.shared_space_id,w.space_generation,w.parent_topic_id,w.parent_topic_version)=
              (OLD.team_id,OLD.shared_space_id,OLD.space_generation,OLD.record_id,OLD.version);
    END IF;
    RETURN NEW;
END $$;

CREATE FUNCTION public.dense_mem_space_allowed(candidate uuid) RETURNS boolean
    LANGUAGE sql STABLE
    AS $$
    SELECT current_setting('app.tx_mode', true) IN ('system', 'migration')
       OR candidate::text = ANY(string_to_array(COALESCE(current_setting('app.allowed_space_ids', true), ''), ','));
$$;

CREATE FUNCTION public.dense_mem_sso_authority_revision() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF (NEW.issuer_url IS DISTINCT FROM OLD.issuer_url OR
  COALESCE(NULLIF(NEW.identity_claim,''),CASE WHEN NEW.kind='azure_ad' THEN 'oid' ELSE 'sub' END)
  IS DISTINCT FROM COALESCE(NULLIF(OLD.identity_claim,''),CASE WHEN OLD.kind='azure_ad' THEN 'oid' ELSE 'sub' END))
  AND EXISTS(SELECT 1 FROM sso_identities WHERE provider_id=OLD.id) THEN
  RAISE EXCEPTION 'sso identity authority cannot change after identities exist';
 END IF;
 IF (NEW.issuer_url,NEW.identity_claim,NEW.tenant_id,NEW.kind,NEW.client_id,NEW.client_secret_env,NEW.scopes,NEW.group_claims,NEW.groups_endpoint,NEW.groups_scopes,NEW.entitlement_lookup,NEW.enabled,NEW.retired_at)
  IS DISTINCT FROM (OLD.issuer_url,OLD.identity_claim,OLD.tenant_id,OLD.kind,OLD.client_id,OLD.client_secret_env,OLD.scopes,OLD.group_claims,OLD.groups_endpoint,OLD.groups_scopes,OLD.entitlement_lookup,OLD.enabled,OLD.retired_at) THEN
  NEW.authority_revision := OLD.authority_revision+1;
 END IF;
 RETURN NEW;
END $$;

CREATE FUNCTION public.dense_mem_sso_directory_authority_changed() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE authority UUID; was_active BOOLEAN:=false; is_active BOOLEAN:=false;
BEGIN
 IF TG_OP<>'INSERT' THEN was_active:=OLD.status='active';authority:=OLD.provider_id; END IF;
 IF TG_OP<>'DELETE' THEN is_active:=NEW.status='active';authority:=NEW.provider_id; END IF;
 IF was_active IS DISTINCT FROM is_active THEN
  UPDATE sso_providers SET authority_revision=authority_revision+1 WHERE id=authority;
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END $$;

CREATE FUNCTION public.dense_mem_sso_invalidate_cache() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 UPDATE sso_entitlement_cache SET expires_at=LEAST(expires_at,clock_timestamp()) WHERE provider_id=NEW.id;
 RETURN NEW;
END $$;

CREATE FUNCTION public.dense_mem_sso_memory_grants(p_team uuid, p_identity uuid) RETURNS text[]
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
   AND membership.status='active' AND NOT membership.transfer_access_denied AND membership.sso_entitlement_status='active' AND membership.sso_provider_id=provider FOR SHARE;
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

CREATE FUNCTION public.dense_mem_store_feature_draft(team uuid, space uuid, generation bigint, owner_id uuid, id uuid, revision bigint, payload jsonb) RETURNS void
    LANGUAGE plpgsql
    AS $_$
DECLARE edits TEXT; changes TEXT; header JSONB; item RECORD; record_kind TEXT; relation TEXT; existing JSONB;
BEGIN
    edits := COALESCE(jsonb_typeof(payload#>'{draft,edits}'),'missing');
    changes := COALESCE(jsonb_typeof(payload#>'{prepared,changes}'),'missing');
    IF edits NOT IN ('missing','null','array') OR changes NOT IN ('missing','null','array') THEN
        RAISE EXCEPTION 'feature_storage_blocked: unsupported draft shape';
    END IF;
    header := payload #- '{draft,edits}' #- '{prepared,changes}';
    INSERT INTO topic_draft_envelopes(team_id,shared_space_id,space_generation,owner_profile_id,draft_id,version,envelope,edits_shape,changes_shape,edit_count,change_count)
        VALUES(team,space,generation,owner_id,id,revision,header,edits,changes,
            CASE WHEN edits='array' THEN jsonb_array_length(payload#>'{draft,edits}') ELSE 0 END,
            CASE WHEN changes='array' THEN jsonb_array_length(payload#>'{prepared,changes}') ELSE 0 END) ON CONFLICT DO NOTHING;
    FOR item IN
        SELECT 'edit' AS container,value AS body,ordinality-1 AS ordinal FROM jsonb_array_elements(CASE WHEN edits='array' THEN payload#>'{draft,edits}' ELSE '[]'::jsonb END) WITH ORDINALITY
        UNION ALL SELECT 'change',value,ordinality-1 FROM jsonb_array_elements(CASE WHEN changes='array' THEN payload#>'{prepared,changes}' ELSE '[]'::jsonb END) WITH ORDINALITY
    LOOP
        record_kind := CASE WHEN item.container='change' THEN item.body#>>'{record,kind}'
            WHEN item.body->>'action'='define' THEN item.body->>'kind'
            WHEN item.body->>'action' IN ('classify','group_together','keep_separate','pin_definition','remove_override') THEN 'override' END;
        relation := dense_mem_feature_payload_table(record_kind,true);
        IF relation IS NULL THEN RAISE EXCEPTION 'feature_storage_blocked: draft feature is unavailable'; END IF;
        EXECUTE format('INSERT INTO %I(team_id,shared_space_id,space_generation,owner_profile_id,draft_id,version,container,ordinal,body) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT DO NOTHING',relation)
            USING team,space,generation,owner_id,id,revision,item.container,item.ordinal,item.body;
    END LOOP;
    existing := dense_mem_feature_draft_body(team,space,generation,owner_id,id,revision);
    IF existing IS DISTINCT FROM payload THEN
        RAISE EXCEPTION 'feature_storage_blocked: destination draft mismatch' USING DETAIL=
            'expected='||encode(sha256(convert_to(payload::text,'UTF8')),'hex')||';observed='||COALESCE(encode(sha256(convert_to(existing::text,'UTF8')),'hex'),'missing');
    END IF;
END $_$;

CREATE FUNCTION public.dense_mem_store_feature_revision(team uuid, space uuid, generation bigint, id uuid, revision bigint, record_kind text, payload jsonb) RETURNS void
    LANGUAGE plpgsql
    AS $_$
DECLARE relation TEXT; existing JSONB;
BEGIN
    relation := dense_mem_feature_payload_table(record_kind,false);
    EXECUTE format('INSERT INTO %I(team_id,shared_space_id,space_generation,record_id,version,body) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING',relation)
        USING team,space,generation,id,revision,payload;
    EXECUTE format('SELECT body FROM %I WHERE (team_id,shared_space_id,space_generation,record_id,version)=($1,$2,$3,$4,$5)',relation)
        INTO existing USING team,space,generation,id,revision;
    IF existing IS DISTINCT FROM payload THEN
        RAISE EXCEPTION 'feature_storage_blocked: destination payload mismatch' USING DETAIL=
            'expected='||encode(sha256(convert_to(payload::text,'UTF8')),'hex')||';observed='||COALESCE(encode(sha256(convert_to(existing::text,'UTF8')),'hex'),'missing');
    END IF;
END $_$;

CREATE FUNCTION public.dense_mem_team_shared_generation(p_team_id uuid) RETURNS bigint
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'public'
    AS $$
    SELECT generation
    FROM memory_spaces
    WHERE id = dense_mem_team_shared_space(p_team_id)
$$;

CREATE FUNCTION public.dense_mem_team_shared_space(p_team_id uuid) RETURNS uuid
    LANGUAGE plpgsql STABLE SECURITY DEFINER
    SET search_path TO 'public'
    AS $$
DECLARE
    space_id UUID;
BEGIN
    SELECT id INTO space_id FROM memory_spaces
    WHERE team_id = p_team_id AND kind = 'team_shared'
    LIMIT 1;
    IF space_id IS NULL THEN
        RAISE EXCEPTION 'team shared memory space is not initialized for team %', p_team_id;
    END IF;
    RETURN space_id;
END;
$$;

CREATE FUNCTION public.dense_mem_team_transfer_available(p_team uuid) RETURNS boolean
    LANGUAGE plpgsql
    AS $$
DECLARE previous_mode text:=current_setting('app.tx_mode',true); available boolean;
BEGIN
    PERFORM set_config('app.tx_mode','system',true);
    SELECT NOT EXISTS(SELECT 1 FROM team_transfer_fences WHERE team_id=p_team AND state IN ('paused','staging','released')) INTO available;
    PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
    RETURN available;
END $$;

CREATE FUNCTION public.dense_mem_team_transfer_revocation_allowed(p_team uuid) RETURNS boolean
    LANGUAGE plpgsql
    AS $$
DECLARE previous_mode text:=current_setting('app.tx_mode',true); allowed boolean;
BEGIN
    IF previous_mode NOT IN ('team','profile','system','migration') OR
       (previous_mode IN ('team','profile') AND p_team IS DISTINCT FROM NULLIF(current_setting('app.current_team_id',true),'')::uuid) THEN RETURN false; END IF;
    PERFORM set_config('app.tx_mode','system',true);
    SELECT EXISTS(SELECT 1 FROM team_transfer_fences WHERE team_id=p_team AND direction='source' AND state='paused') INTO allowed;
    PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
    RETURN allowed;
EXCEPTION WHEN OTHERS THEN PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true); RAISE;
END $$;

CREATE FUNCTION public.dense_mem_topic_dirty_evidence_fragments() RETURNS trigger
    LANGUAGE plpgsql
    AS E'DECLARE row_value evidence_fragments%ROWTYPE; BEGIN
 IF TG_OP = ''UPDATE'' AND current_setting(''app.tx_mode'',true) = ''system'' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
            IF TG_OP=''UPDATE'' AND ROW(NEW.content_hash,NEW.content,NEW.authority,NEW.labels,NEW.metadata,NEW.source_revision_id) IS NOT DISTINCT FROM ROW(OLD.content_hash,OLD.content,OLD.authority,OLD.labels,OLD.metadata,OLD.source_revision_id) THEN RETURN NEW; END IF;
            IF TG_OP=''DELETE'' THEN row_value:=OLD; ELSE row_value:=NEW; END IF;
            \n            PERFORM dense_mem_enqueue_topic_marker(row_value.team_id,row_value.space_id,row_value.space_generation,''evidence_fragments'',row_value.fragment_id::text,''evidence'',row_value.fragment_id::text);
            RETURN row_value; END';

CREATE FUNCTION public.dense_mem_topic_dirty_evidence_lifecycle_events() RETURNS trigger
    LANGUAGE plpgsql
    AS E'DECLARE row_value evidence_lifecycle_events%ROWTYPE; BEGIN
 IF TG_OP = ''UPDATE'' AND current_setting(''app.tx_mode'',true) = ''system'' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
            IF TG_OP=''UPDATE'' AND ROW(NEW.target_fragment_id) IS NOT DISTINCT FROM ROW(OLD.target_fragment_id) THEN RETURN NEW; END IF;
            IF TG_OP=''DELETE'' THEN row_value:=OLD; ELSE row_value:=NEW; END IF;
            \n            PERFORM dense_mem_enqueue_topic_marker(row_value.team_id,row_value.space_id,row_value.space_generation,''evidence_lifecycle_events'',row_value.lifecycle_event_id::text,''evidence'',row_value.target_fragment_id::text);
            RETURN row_value; END';

CREATE FUNCTION public.dense_mem_topic_dirty_evidence_occurrences() RETURNS trigger
    LANGUAGE plpgsql
    AS E'DECLARE row_value evidence_occurrences%ROWTYPE; BEGIN
 IF TG_OP = ''UPDATE'' AND current_setting(''app.tx_mode'',true) = ''system'' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
            IF TG_OP=''UPDATE'' AND ROW(NEW.canonical_fragment_id,NEW.owner_profile_id,NEW.content_hash) IS NOT DISTINCT FROM ROW(OLD.canonical_fragment_id,OLD.owner_profile_id,OLD.content_hash) THEN RETURN NEW; END IF;
            IF TG_OP=''DELETE'' THEN row_value:=OLD; ELSE row_value:=NEW; END IF;
            \n            PERFORM dense_mem_enqueue_topic_marker(row_value.team_id,row_value.space_id,row_value.space_generation,''evidence_occurrences'',row_value.occurrence_id::text,''evidence'',row_value.canonical_fragment_id::text);
            RETURN row_value; END';

CREATE FUNCTION public.dense_mem_topic_dirty_evidence_quarantines() RETURNS trigger
    LANGUAGE plpgsql
    AS E'DECLARE row_value evidence_quarantines%ROWTYPE; BEGIN
 IF TG_OP = ''UPDATE'' AND current_setting(''app.tx_mode'',true) = ''system'' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
            IF TG_OP=''UPDATE'' AND ROW(NEW.status,NEW.fragment_id) IS NOT DISTINCT FROM ROW(OLD.status,OLD.fragment_id) THEN RETURN NEW; END IF;
            IF TG_OP=''DELETE'' THEN row_value:=OLD; ELSE row_value:=NEW; END IF;
            \n            PERFORM dense_mem_enqueue_topic_marker(row_value.team_id,row_value.space_id,row_value.space_generation,''evidence_quarantines'',row_value.quarantine_id::text,''evidence'',row_value.fragment_id::text);
            RETURN row_value; END';

CREATE FUNCTION public.dense_mem_topic_dirty_evidence_sources() RETURNS trigger
    LANGUAGE plpgsql
    AS E'DECLARE row_value evidence_sources%ROWTYPE; BEGIN
 IF TG_OP = ''UPDATE'' AND current_setting(''app.tx_mode'',true) = ''system'' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
            IF TG_OP=''UPDATE'' AND ROW(NEW.current_revision_id) IS NOT DISTINCT FROM ROW(OLD.current_revision_id) THEN RETURN NEW; END IF;
            IF TG_OP=''DELETE'' THEN row_value:=OLD; ELSE row_value:=NEW; END IF;
            \n            PERFORM dense_mem_enqueue_topic_marker(row_value.team_id,row_value.space_id,row_value.space_generation,''evidence_sources'',row_value.source_id::text,''source'',row_value.source_id::text);
            RETURN row_value; END';

CREATE FUNCTION public.dense_mem_topic_dirty_knowledge_ingests() RETURNS trigger
    LANGUAGE plpgsql
    AS E'DECLARE row_value knowledge_ingests%ROWTYPE; BEGIN
 IF TG_OP = ''UPDATE'' AND current_setting(''app.tx_mode'',true) = ''system'' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
            IF TG_OP=''UPDATE'' AND ROW(NEW.status,NEW.source_summary,NEW.metadata) IS NOT DISTINCT FROM ROW(OLD.status,OLD.source_summary,OLD.metadata) THEN RETURN NEW; END IF;
            IF TG_OP=''DELETE'' THEN row_value:=OLD; ELSE row_value:=NEW; END IF;
            \n            PERFORM dense_mem_enqueue_topic_marker(row_value.team_id,row_value.space_id,row_value.space_generation,''knowledge_ingests'',row_value.ingest_id::text,''ingest'',row_value.ingest_id::text);
            RETURN row_value; END';

CREATE FUNCTION public.dense_mem_topic_dirty_memory_spaces() RETURNS trigger
    LANGUAGE plpgsql
    AS $$DECLARE row_value memory_spaces%ROWTYPE; BEGIN
            IF TG_OP='UPDATE' AND ROW(NEW.generation,NEW.lifecycle_state) IS NOT DISTINCT FROM ROW(OLD.generation,OLD.lifecycle_state) THEN RETURN NEW; END IF;
            IF TG_OP='DELETE' THEN row_value:=OLD; ELSE row_value:=NEW; END IF;
            IF TG_OP='DELETE' THEN RETURN row_value; END IF;
            PERFORM dense_mem_enqueue_topic_marker(row_value.team_id,row_value.id,row_value.generation,'memory_spaces',row_value.id::text,'space',row_value.id::text);
            RETURN row_value; END$$;

CREATE FUNCTION public.dense_mem_topic_dirty_teams() RETURNS trigger
    LANGUAGE plpgsql
    AS $$DECLARE row_value teams%ROWTYPE; BEGIN
            IF TG_OP='UPDATE' AND ROW(NEW.status,NEW.deleted_at) IS NOT DISTINCT FROM ROW(OLD.status,OLD.deleted_at) THEN RETURN NEW; END IF;
            IF TG_OP='DELETE' THEN row_value:=OLD; ELSE row_value:=NEW; END IF;
            IF TG_OP='DELETE' THEN RETURN row_value; END IF;
            PERFORM dense_mem_enqueue_topic_marker(row_value.id,NULL::uuid,NULL::bigint,'teams',row_value.id::text,'team',row_value.id::text);
            RETURN row_value; END$$;

CREATE FUNCTION public.dense_mem_topic_dirty_topic_record_heads() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE material_version bigint;
BEGIN
    IF TG_OP='INSERT' THEN RETURN NEW; END IF;
    IF TG_OP='DELETE' THEN RETURN OLD; END IF;
    IF NEW.kind<>'topic' OR NEW.version=OLD.version THEN RETURN NEW; END IF;
    SELECT material_definition_version INTO material_version FROM topics
      WHERE (team_id,shared_space_id,space_generation,topic_id)=
            (NEW.team_id,NEW.shared_space_id,NEW.space_generation,NEW.record_id);
    IF material_version=NEW.version OR NEW.retired IS DISTINCT FROM OLD.retired THEN
        PERFORM dense_mem_enqueue_topic_marker(NEW.team_id,NEW.shared_space_id,NEW.space_generation,
            'topic_record_heads',NEW.record_id::text,'definition',NEW.record_id::text);
    END IF;
    RETURN NEW;
END $$;

CREATE FUNCTION public.dense_mem_topic_search_vector() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    NEW.search_tsv := to_tsvector('simple',concat_ws(' ',NEW.topic_key,NEW.label,NEW.description,array_to_string(NEW.aliases,' ')));
    RETURN NEW;
END $$;

CREATE FUNCTION public.dense_mem_transfer_copy_key(p_table text, p_key jsonb) RETURNS text
    LANGUAGE sql IMMUTABLE
    AS $$
    SELECT encode(sha256(convert_to(p_table||':'||p_key::text,'UTF8')),'hex')
$$;

CREATE FUNCTION public.dense_mem_transfer_guard() RETURNS trigger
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
    IF team IS NULL AND TG_TABLE_NAME IN ('recall_outcomes','recall_rerank_outcomes') THEN
        SELECT team_id INTO team FROM recall_feedback_events WHERE recall_id=COALESCE(after_row->>'recall_id',before_row->>'recall_id');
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
        IF actual_space IS NULL AND TG_TABLE_NAME IN ('recall_outcomes','recall_rerank_outcomes') THEN
            SELECT space_id INTO actual_space FROM recall_feedback_events WHERE recall_id=COALESCE(after_row->>'recall_id',before_row->>'recall_id');
        END IF;
        IF TG_TABLE_NAME<>'private_memory_erasure_operations' AND EXISTS(
            SELECT 1 FROM team_transfer_privacy_operations intent JOIN team_transfer_privacy_hold_spaces affected ON affected.operation_id=intent.id
            WHERE intent.kind='erasure' AND intent.phase IN ('prepared','purging','pending_peer')
                AND affected.space_id=actual_space AND intent.id IS DISTINCT FROM own_intent) THEN
            RAISE EXCEPTION 'transfer privacy preparation freezes this lineage' USING ERRCODE='55000';
        END IF;
        IF fence.job_id IS NOT NULL AND fence.state IN ('paused','staging','released') AND own_job IS DISTINCT FROM fence.job_id THEN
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
            ELSIF privacy_space IS NOT NULL AND privacy_action IN ('hold','release_hold') THEN
                privacy_allowed:=actual_space IN (SELECT space_id FROM dense_mem_private_lineage_spaces(privacy_space));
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
