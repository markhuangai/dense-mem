CREATE FUNCTION public.dense_mem_transfer_invalidate_access() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE before_row jsonb; after_row jsonb; own_job uuid;
    previous_mode text:=current_setting('app.tx_mode',true);
BEGIN
    before_row:=CASE WHEN TG_OP='INSERT' THEN '{}'::jsonb ELSE to_jsonb(OLD) END;
    after_row:=CASE WHEN TG_OP='DELETE' THEN '{}'::jsonb ELSE to_jsonb(NEW) END;
    own_job:=NULLIF(current_setting('app.transfer_job_id',true),'')::uuid;
    PERFORM set_config('app.tx_mode','system',true);
    IF own_job IS NULL AND TG_TABLE_NAME IN ('actor_identities','sso_identities','sso_providers','identity_external_links','sso_group_mappings','team_memberships',
        'sso_directory_connectors','sso_directory_groups','sso_directory_group_bindings','sso_directory_users','sso_directory_group_memberships') AND
        ((before_row-'updated_at'-'last_login_at'-'last_entitlement_check_at'-'display_name'-'email'
            -'sso_last_login_at'-'sso_last_entitlement_checked_at'-'sso_profile_name') IS DISTINCT FROM
         (after_row-'updated_at'-'last_login_at'-'last_entitlement_check_at'-'display_name'-'email'
            -'sso_last_login_at'-'sso_last_entitlement_checked_at'-'sso_profile_name')) THEN
        UPDATE team_transfer_fences destination SET invalidated=true,invalidation_reason='destination_access_changed',updated_at=clock_timestamp()
        FROM team_transfer_jobs job WHERE job.id=destination.job_id AND destination.direction='destination' AND destination.state='staging' AND
          ((TG_TABLE_NAME='team_memberships' AND EXISTS(SELECT 1 FROM team_transfer_mapping_snapshots mapping
              WHERE mapping.job_id=job.id AND mapping.review_id=(job.body->'review'->>'id')::uuid AND mapping.kind='identity'
                AND mapping.body->>'destination_id'=COALESCE(after_row->>'actor_identity_id',before_row->>'actor_identity_id'))) OR
           EXISTS(SELECT 1 FROM jsonb_array_elements(job.body->'review'->'mappings') mapping
              WHERE COALESCE(NULLIF(mapping->>'destination_id','00000000-0000-0000-0000-000000000000'),mapping->>'source_id')=
                CASE WHEN TG_TABLE_NAME='sso_providers' THEN COALESCE(after_row->>'id',before_row->>'id')
                     WHEN TG_TABLE_NAME IN ('actor_identities','identity_external_links') THEN COALESCE(after_row->>'provider',before_row->>'provider')
                     WHEN TG_TABLE_NAME IN ('sso_identities','sso_group_mappings','sso_directory_connectors') THEN COALESCE(after_row->>'provider_id',before_row->>'provider_id')
                     ELSE (SELECT provider_id::text FROM sso_directory_connectors WHERE id=COALESCE(after_row->>'connector_id',before_row->>'connector_id')::uuid) END));
    END IF;
    PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
    RETURN NULL;
END $$;

CREATE FUNCTION public.dense_mem_transfer_staging_team(p_team uuid) RETURNS boolean
    LANGUAGE sql STABLE
    AS $$
    SELECT current_setting('app.tx_mode',true)='system' AND EXISTS(
        SELECT 1 FROM team_transfer_fences fence JOIN team_transfer_jobs job ON job.id=fence.job_id
        WHERE fence.team_id=p_team AND fence.job_id=NULLIF(current_setting('app.transfer_job_id',true),'')::uuid
          AND fence.direction='destination' AND fence.state='staging' AND NOT fence.invalidated
          AND job.team_id=p_team AND job.direction='destination' AND job.phase NOT IN ('aborted','completed'))
$$;

CREATE FUNCTION public.dense_mem_validate_remember_reconstruction() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE original remember_submitted_items; part RECORD; expected_start INTEGER:=0; expected_index INTEGER:=0;
BEGIN
 SELECT * INTO original FROM remember_submitted_items WHERE team_id=NEW.team_id AND source_item_id=NEW.source_item_id;
 IF NOT FOUND THEN RETURN NULL; END IF;
 -- Validate each item once: only the event for its highest partition index,
 -- or the item row when it has no partitions, reconstructs the final state.
 IF TG_TABLE_NAME='remember_item_partitions' THEN
  IF NEW.partition_index<(SELECT max(partition_index) FROM remember_item_partitions
      WHERE team_id=NEW.team_id AND source_item_id=NEW.source_item_id) THEN RETURN NULL; END IF;
 ELSIF EXISTS(SELECT 1 FROM remember_item_partitions WHERE team_id=NEW.team_id AND source_item_id=NEW.source_item_id) THEN
  RETURN NULL;
 END IF;
 FOR part IN SELECT mapping.*, occurrence.content, occurrence.space_id AS occurrence_space, occurrence.space_generation AS occurrence_generation,
   occurrence.source_id AS occurrence_source, occurrence.source_revision_id AS occurrence_revision
   FROM remember_item_partitions mapping JOIN evidence_occurrences occurrence ON occurrence.team_id=mapping.team_id AND occurrence.occurrence_id=mapping.occurrence_id AND occurrence.owner_profile_id=mapping.owner_profile_id
   WHERE mapping.team_id=original.team_id AND mapping.source_item_id=original.source_item_id ORDER BY mapping.partition_index
 LOOP
   IF part.partition_index<>expected_index OR part.span_start<>expected_start OR part.occurrence_space<>original.space_id OR part.occurrence_generation<>original.space_generation
      OR part.occurrence_source IS DISTINCT FROM original.source_id OR part.occurrence_revision IS DISTINCT FROM original.source_revision_id
      OR substring(original.content FROM part.span_start+1 FOR part.span_end-part.span_start)<>part.content
   THEN RAISE EXCEPTION 'Remember partitions do not reconstruct their immutable source' USING ERRCODE='23514'; END IF;
   expected_start:=part.span_end; expected_index:=expected_index+1;
 END LOOP;
 IF expected_start<>char_length(original.content) OR expected_index=0 THEN RAISE EXCEPTION 'Remember partition coverage is incomplete' USING ERRCODE='23514'; END IF;
 RETURN NULL;
END $$;

CREATE FUNCTION public.dense_mem_validate_topic_outcome() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE topic_ids uuid[]; evidence_scope boolean;
    importing boolean:=TG_OP='INSERT' AND dense_mem_transfer_staging_team(NEW.team_id);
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
          AND h.kind='topic' AND (importing OR NOT h.retired) AND h.record_id=ANY(topic_ids)) THEN
        RAISE EXCEPTION 'outcome requires distinct Topics in its active scope' USING ERRCODE='23514';
    END IF;
    RETURN NEW;
END $$;

CREATE FUNCTION public.guard_search_index_generation_lifecycle() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF COALESCE(current_setting('app.tx_mode', true), '') NOT IN ('system', 'migration') THEN
        RAISE EXCEPTION '% is reference data: % requires system or migration mode', TG_TABLE_NAME, TG_OP;
    END IF;
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION '% is versioned reference data: % operations are not allowed', TG_TABLE_NAME, TG_OP;
    END IF;
    IF TG_OP = 'UPDATE' AND (
        OLD.search_index_generation_id IS DISTINCT FROM NEW.search_index_generation_id
        OR OLD.generation IS DISTINCT FROM NEW.generation
        OR OLD.embedding_contract_id IS DISTINCT FROM NEW.embedding_contract_id
        OR OLD.embedding_dimensions IS DISTINCT FROM NEW.embedding_dimensions
        OR OLD.ann_strategy IS DISTINCT FROM NEW.ann_strategy
        OR OLD.operator_class IS DISTINCT FROM NEW.operator_class
        OR OLD.indexed_expression IS DISTINCT FROM NEW.indexed_expression
        OR OLD.physical_index_name IS DISTINCT FROM NEW.physical_index_name
        OR OLD.hnsw_m IS DISTINCT FROM NEW.hnsw_m
        OR OLD.hnsw_ef_construction IS DISTINCT FROM NEW.hnsw_ef_construction
        OR OLD.query_ef_search IS DISTINCT FROM NEW.query_ef_search
        OR OLD.exact_max_rows IS DISTINCT FROM NEW.exact_max_rows
        OR OLD.candidate_limit IS DISTINCT FROM NEW.candidate_limit
        OR OLD.allow_exact_fallback IS DISTINCT FROM NEW.allow_exact_fallback
        OR OLD.metadata IS DISTINCT FROM NEW.metadata
        OR OLD.created_at IS DISTINCT FROM NEW.created_at
    ) THEN
        RAISE EXCEPTION '% immutable fields cannot be changed after insertion', TG_TABLE_NAME;
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION public.prevent_append_only_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode', true) = 'system' THEN
        IF dense_mem_private_generation_rebase(to_jsonb(OLD), to_jsonb(NEW)) THEN RETURN NEW; END IF;
    END IF;
    IF TG_OP = 'UPDATE' AND TG_TABLE_NAME = 'remember_failure_artifacts' THEN
        IF current_setting('app.tx_mode', true) = 'system'
           AND NULLIF(current_setting('app.remember_failure_artifact_retention_space_id', true), '')::uuid IS NOT NULL
           AND COALESCE((to_jsonb(NEW)->>'retained_by_legal_hold')::boolean, false) =
               (current_setting('app.remember_failure_artifact_retention_value', true) = 'true')
           AND (to_jsonb(NEW) - ARRAY['retained_by_legal_hold']) = (to_jsonb(OLD) - ARRAY['retained_by_legal_hold'])
           AND EXISTS (
               SELECT 1
               FROM remember_attempts AS attempt
               WHERE attempt.team_id = NEW.team_id
                 AND attempt.attempt_id = NEW.attempt_id
                 AND attempt.owner_profile_id = NEW.owner_profile_id
                 AND attempt.space_id = NULLIF(current_setting('app.remember_failure_artifact_retention_space_id', true), '')::uuid
           )
           AND (
               (COALESCE((to_jsonb(NEW)->>'retained_by_legal_hold')::boolean, false) AND EXISTS (
                   SELECT 1
                   FROM private_memory_legal_holds AS hold
                   WHERE hold.space_id = NULLIF(current_setting('app.remember_failure_artifact_retention_space_id', true), '')::uuid
                     AND hold.released_at IS NULL
               ))
               OR
               (NOT COALESCE((to_jsonb(NEW)->>'retained_by_legal_hold')::boolean, false) AND NOT EXISTS (
                   SELECT 1
                   FROM private_memory_legal_holds AS hold
                   WHERE hold.space_id = NULLIF(current_setting('app.remember_failure_artifact_retention_space_id', true), '')::uuid
                     AND hold.released_at IS NULL
               ))
           ) THEN
            RETURN NEW;
        END IF;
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

CREATE FUNCTION public.prevent_audit_log_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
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
       AND NULLIF(current_setting('app.private_erasure_space_id', true), '')::uuid = OLD.memory_space_id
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

CREATE FUNCTION public.prevent_evidence_conflict_case_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
    IF TG_OP = 'DELETE'
       AND current_setting('app.tx_mode', true) = 'system'
       AND NULLIF(current_setting('app.private_erasure_space_id', true), '')::uuid = OLD.space_id
    THEN
        RETURN OLD;
    END IF;
    IF TG_OP = 'UPDATE'
       AND (
           (
               current_setting('app.tx_mode', true) = 'profile'
               AND OLD.status = 'open'
               AND NEW.status = 'open'
               AND NEW.version = OLD.version + 1
               AND NEW.team_id = OLD.team_id
               AND NEW.space_id = OLD.space_id
               AND NEW.space_generation = OLD.space_generation
               AND NEW.case_key = OLD.case_key
               AND NEW.preferred_position_id IS NOT DISTINCT FROM OLD.preferred_position_id
               AND NEW.resolved_at IS NOT DISTINCT FROM OLD.resolved_at
               AND NEW.resolution_reason = OLD.resolution_reason
               AND NEW.created_at = OLD.created_at
           )
           OR (
               current_setting('app.tx_mode', true) = 'system'
               AND OLD.status = 'open'
               AND NEW.status IN ('resolved', 'dismissed')
               AND NEW.version = OLD.version + 1
               AND NEW.team_id = OLD.team_id
               AND NEW.space_id = OLD.space_id
               AND NEW.space_generation = OLD.space_generation
               AND NEW.case_key = OLD.case_key
               AND NEW.created_at = OLD.created_at
           )
           -- A terminal recitation refreshes activity without reopening or versioning the case.
           OR (
               current_setting('app.tx_mode', true) = 'profile'
               AND OLD.status IN ('resolved', 'dismissed')
               AND NEW.status = OLD.status
               AND NEW.version = OLD.version
               AND NEW.team_id = OLD.team_id
               AND NEW.space_id = OLD.space_id
               AND NEW.space_generation = OLD.space_generation
               AND NEW.case_key = OLD.case_key
               AND NEW.preferred_position_id IS NOT DISTINCT FROM OLD.preferred_position_id
               AND NEW.resolved_at IS NOT DISTINCT FROM OLD.resolved_at
               AND NEW.resolution_reason = OLD.resolution_reason
               AND NEW.created_at = OLD.created_at
               AND NEW.updated_at > OLD.updated_at
           )
       )
    THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% is append-only except for the bounded state transition', TG_TABLE_NAME;
END;
$$;

CREATE FUNCTION public.prevent_evidence_fragment_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
    IF TG_OP = 'DELETE'
       AND current_setting('app.tx_mode', true) = 'system'
       AND NULLIF(current_setting('app.private_erasure_space_id', true), '')::uuid = OLD.space_id THEN
        RETURN OLD;
    END IF;
    IF TG_OP = 'UPDATE'
       AND current_setting('app.tx_mode', true) = 'profile'
       AND OLD.source_id IS NULL
       AND OLD.source_revision_id IS NULL
       AND NEW.source_id IS NOT NULL
       AND NEW.source_revision_id IS NOT NULL
       AND (to_jsonb(NEW) - ARRAY['source_id', 'source_revision_id']::TEXT[])
           = (to_jsonb(OLD) - ARRAY['source_id', 'source_revision_id']::TEXT[])
       AND EXISTS (
           SELECT 1
           FROM remember_source_revision_intents AS intent
           WHERE intent.team_id = OLD.team_id
             AND intent.ingest_id = OLD.ingest_id
             AND intent.owner_profile_id = OLD.owner_profile_id
             AND intent.fragment_id = OLD.fragment_id
             AND intent.source_id = NEW.source_id
             AND intent.source_revision_id = NEW.source_revision_id
       ) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'evidence_fragments is append-only: % operations are not allowed', TG_OP;
END;
$$;

CREATE FUNCTION public.prevent_evidence_occurrence_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
    IF TG_OP = 'DELETE'
       AND current_setting('app.tx_mode', true) = 'system'
       AND NULLIF(current_setting('app.private_erasure_space_id', true), '')::uuid = OLD.space_id
    THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION '% is append-only: % operations are not allowed', TG_TABLE_NAME, TG_OP;
END;
$$;

CREATE FUNCTION public.prevent_reference_definition_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF COALESCE(current_setting('app.tx_mode', true), '') NOT IN ('system', 'migration') THEN
        RAISE EXCEPTION '% is reference data: % requires system or migration mode', TG_TABLE_NAME, TG_OP;
    END IF;
    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        RAISE EXCEPTION '% is versioned reference data: % operations are not allowed', TG_TABLE_NAME, TG_OP;
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION public.prevent_remember_attempt_diagnostics_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
 IF TG_OP='UPDATE' AND current_setting('app.tx_mode',true)='system'
  AND NEW.space_id=NULLIF(current_setting('app.remember_attempt_diagnostic_retention_space_id',true),'')::uuid
  AND (to_jsonb(NEW)-ARRAY['retained_by_legal_hold'])=(to_jsonb(OLD)-ARRAY['retained_by_legal_hold'])
  AND NEW.retained_by_legal_hold=EXISTS(SELECT 1 FROM private_memory_legal_holds WHERE space_id=NEW.space_id AND released_at IS NULL) THEN RETURN NEW; END IF;
 IF TG_OP='DELETE' AND current_setting('app.tx_mode',true)='system'
  AND ((current_setting('app.remember_attempt_diagnostic_purge',true)='true' AND OLD.expires_at<=clock_timestamp())
   OR OLD.space_id=NULLIF(current_setting('app.private_erasure_space_id',true),'')::uuid) THEN RETURN OLD; END IF;
 RAISE EXCEPTION '% is append-only: % operations are not allowed',TG_TABLE_NAME,TG_OP;
END $$;

CREATE FUNCTION public.prevent_remember_invocation_diagnostic_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
    IF TG_OP = 'UPDATE'
       AND current_setting('app.tx_mode', true) = 'system'
       AND NULLIF(current_setting('app.remember_attempt_diagnostic_retention_space_id', true), '')::uuid = OLD.space_id
       AND (to_jsonb(NEW) - ARRAY['retained_by_legal_hold']) = (to_jsonb(OLD) - ARRAY['retained_by_legal_hold']) THEN
        RETURN NEW;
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

CREATE FUNCTION public.prevent_remember_source_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        IF current_setting('app.tx_mode', true) = 'system'
           AND NULLIF(current_setting('app.private_erasure_space_id', true), '')::uuid = OLD.space_id THEN
            RETURN OLD;
        END IF;
        RAISE EXCEPTION 'remember source revision intents are activation-only';
    END IF;
    IF OLD.source_id IS NOT NULL OR OLD.source_revision_id IS NOT NULL
       OR NEW.team_id IS DISTINCT FROM OLD.team_id
       OR NEW.intent_id IS DISTINCT FROM OLD.intent_id
       OR NEW.ingest_id IS DISTINCT FROM OLD.ingest_id
       OR NEW.owner_profile_id IS DISTINCT FROM OLD.owner_profile_id
       OR NEW.fragment_id IS DISTINCT FROM OLD.fragment_id
       OR NEW.source_key IS DISTINCT FROM OLD.source_key
       OR NEW.source_kind IS DISTINCT FROM OLD.source_kind
       OR NEW.authority IS DISTINCT FROM OLD.authority
       OR NEW.revision_token IS DISTINCT FROM OLD.revision_token
       OR NEW.expected_previous_revision_token IS DISTINCT FROM OLD.expected_previous_revision_token
       OR NEW.content_hash IS DISTINCT FROM OLD.content_hash
       OR NEW.envelope IS DISTINCT FROM OLD.envelope
       OR NEW.space_id IS DISTINCT FROM OLD.space_id
       OR NEW.space_generation IS DISTINCT FROM OLD.space_generation
       OR NEW.created_at IS DISTINCT FROM OLD.created_at
       OR (NEW.source_id IS NULL) <> (NEW.source_revision_id IS NULL) THEN
        RAISE EXCEPTION 'remember source revision intents are activation-only';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION public.prevent_synchronous_write_append_only_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    tx_mode TEXT := current_setting('app.tx_mode', true);
BEGIN
    IF tx_mode = 'migration' AND TG_OP = 'UPDATE' THEN
        RETURN NEW;
    END IF;
    IF tx_mode IN ('system', 'migration') AND TG_TABLE_NAME = 'remember_failure_artifacts' THEN
        IF TG_OP = 'DELETE' THEN
            IF OLD.expires_at <= CURRENT_TIMESTAMP THEN
                RETURN OLD;
            END IF;
            RAISE EXCEPTION 'remember_failure_artifacts cannot be purged before expires_at';
        END IF;
    END IF;
    RAISE EXCEPTION '% is append-only: % operations are not allowed', TG_TABLE_NAME, TG_OP;
END;
$$;

CREATE FUNCTION public.topic_assignment_support(uuid, uuid, bigint, uuid, boolean DEFAULT true) RETURNS jsonb
    LANGUAGE sql STABLE
    AS $_$
 WITH RECURSIVE linked(id) AS (
 SELECT topic_id FROM topic_memberships
 WHERE (team_id,shared_space_id,space_generation,evidence_id)=($1,$2,$3,$4) AND NOT retired
 UNION
 SELECT dep.dependency_id FROM linked l JOIN topic_record_heads h ON h.record_id=l.id
 JOIN topic_revision_dependencies dep ON (dep.team_id,dep.shared_space_id,dep.space_generation,dep.record_id,dep.record_version)=
 (h.team_id,h.shared_space_id,h.space_generation,h.record_id,h.version)
 WHERE (h.team_id,h.shared_space_id,h.space_generation)=($1,$2,$3) AND NOT h.retired
 )
 SELECT COALESCE(jsonb_object_agg(d.source_id,COALESCE(src.fingerprint,d.fingerprint)),'{}'::jsonb)
 FROM linked l JOIN topic_record_heads h ON h.record_id=l.id
 JOIN topic_source_dependencies d ON (d.team_id,d.shared_space_id,d.space_generation,d.record_id,d.record_version)=
 (h.team_id,h.shared_space_id,h.space_generation,h.record_id,h.version)
 LEFT JOIN topic_maintenance_sources src ON $5 AND (src.team_id,src.shared_space_id,src.space_generation,src.source_kind,src.source_id)=
 (d.team_id,d.shared_space_id,d.space_generation,d.source_kind,d.source_id)
 WHERE (h.team_id,h.shared_space_id,h.space_generation)=($1,$2,$3) AND NOT h.retired AND d.source_kind='evidence' AND d.source_id<>$4::text
 $_$;

CREATE FUNCTION public.validate_evidence_conflict_case_positions() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    position_count INTEGER;
    submitted_count INTEGER;
BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
    SELECT count(*)::integer, count(*) FILTER (WHERE submitted)::integer
      INTO position_count, submitted_count
      FROM evidence_conflict_positions
     WHERE team_id = NEW.team_id AND conflict_id = NEW.conflict_id;
    IF position_count < 2 OR position_count > 10 OR submitted_count < 1 THEN
        RAISE EXCEPTION 'evidence conflict case % must have 2-10 positions and a submitted position', NEW.conflict_id;
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION public.validate_evidence_conflict_preferred_position() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
    IF NEW.preferred_position_id IS NOT NULL
       AND NOT EXISTS (
           SELECT 1
           FROM evidence_conflict_positions AS position
           WHERE position.team_id = NEW.team_id
             AND position.conflict_id = NEW.conflict_id
             AND position.position_id = NEW.preferred_position_id
       )
    THEN
        RAISE EXCEPTION 'preferred position % does not belong to evidence conflict %', NEW.preferred_position_id, NEW.conflict_id;
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION public.validate_synchronous_write_replay() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    canonical_attempt remember_attempts%ROWTYPE;
BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
    IF NEW.outcome <> 'replayed' THEN
        RETURN NEW;
    END IF;

    SELECT * INTO canonical_attempt
    FROM remember_attempts
    WHERE team_id = NEW.team_id
      AND attempt_id = NEW.canonical_attempt_id
      AND owner_profile_id = NEW.owner_profile_id;
    IF NOT FOUND OR canonical_attempt.outcome NOT IN ('completed', 'rejected', 'quarantined')
       OR canonical_attempt.idempotency_key IS DISTINCT FROM NEW.idempotency_key
       OR canonical_attempt.request_hash IS DISTINCT FROM NEW.request_hash
       OR canonical_attempt.submission_kind IS DISTINCT FROM NEW.submission_kind
       OR canonical_attempt.space_id IS DISTINCT FROM NEW.space_id
       OR canonical_attempt.space_generation IS DISTINCT FROM NEW.space_generation THEN
        RAISE EXCEPTION 'replayed attempt must reference a matching canonical terminal attempt';
    END IF;
    RETURN NEW;
END;
$$;

CREATE FUNCTION public.validate_synchronous_write_space_generation() RETURNS trigger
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
    IF TG_OP='INSERT' AND dense_mem_transfer_staging_team(NEW.team_id) THEN
        SELECT generation INTO active_generation FROM memory_spaces
            WHERE team_id=NEW.team_id AND id=NEW.space_id FOR KEY SHARE;
        IF NEW.space_generation>0 AND NEW.space_generation<=active_generation THEN RETURN NEW; END IF;
    END IF;
    active_generation:=dense_mem_active_space_generation(NEW.team_id,NEW.space_id);
    IF active_generation IS NULL THEN RAISE EXCEPTION 'memory space is not active'; END IF;
    IF NEW.space_generation IS NULL OR NEW.space_generation=0 THEN NEW.space_generation:=active_generation;
    ELSIF NEW.space_generation IS DISTINCT FROM active_generation THEN
        RAISE EXCEPTION 'memory space generation is stale';
    END IF;
    RETURN NEW;
END $$;
