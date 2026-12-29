-- Lock/rewrite impact: offline DDL, bounded locks on guarded tables. No heap rewrite.
-- RLS impact: system-only scheduling. Only an expired, revoked, unheld trial
-- locked by this transaction can use the additional deletion policies.
-- Backfill: none. Old teams require separate audited operator enrollment.
-- Backward compatibility: older servers refuse this journal prefix.
-- Rollback: restore the verified offline backup before reopening. Repair forward
-- thereafter. Dropping registrations would lose the only disposal authority.

-- +goose Up
-- +goose StatementBegin
SET LOCAL lock_timeout = '5s';
SET LOCAL app.tx_mode = 'system';
SET LOCAL search_path = public;

CREATE TABLE demo_trials (
    team_id uuid PRIMARY KEY REFERENCES teams(id) ON DELETE RESTRICT,
    expires_at timestamptz NOT NULL CHECK (isfinite(expires_at)),
    next_check_at timestamptz,
    status text NOT NULL DEFAULT 'pending'
        CHECK (status IN ('pending','held','failed','erasing','completed')),
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    reason text NOT NULL DEFAULT '' CHECK (length(reason) <= 64),
    purge_xid xid8,
    completed_at timestamptz,
    CHECK ((status='erasing') = (purge_xid IS NOT NULL)),
    CHECK ((status='completed') = (completed_at IS NOT NULL)),
    CHECK ((status='completed') = (next_check_at IS NULL))
);
CREATE INDEX demo_trials_due ON demo_trials(next_check_at,team_id) WHERE completed_at IS NULL;
ALTER TABLE demo_trials ENABLE ROW LEVEL SECURITY;
ALTER TABLE demo_trials FORCE ROW LEVEL SECURITY;
CREATE POLICY demo_trials_read ON demo_trials FOR SELECT USING (current_setting('app.tx_mode',true)='system');
CREATE POLICY demo_trials_register ON demo_trials FOR INSERT WITH CHECK
    (current_setting('app.tx_mode',true)='system' AND status='pending' AND next_check_at=expires_at);
CREATE POLICY demo_trials_progress ON demo_trials FOR UPDATE USING
    (current_setting('app.tx_mode',true)='system')
    WITH CHECK (current_setting('app.tx_mode',true)='system');

-- Preserve split runtime roles on upgrades. Do not grant to readers or PUBLIC.
DO $$
DECLARE login name;
BEGIN
    FOR login IN SELECT r.rolname FROM pg_roles r JOIN pg_class c ON c.oid='memory_spaces'::regclass
        WHERE r.oid<>c.relowner AND NOT r.rolsuper AND NOT r.rolbypassrls
          AND has_table_privilege(r.oid,c.oid,'INSERT') AND has_table_privilege(r.oid,c.oid,'UPDATE')
          AND EXISTS (SELECT FROM aclexplode(c.relacl) a WHERE a.grantee=r.oid AND a.privilege_type='UPDATE')
    LOOP
        EXECUTE format('GRANT SELECT,INSERT,UPDATE ON demo_trials TO %I',login);
    END LOOP;
END $$;

CREATE FUNCTION dense_mem_guard_trial() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.completed_at IS NOT NULL OR (NEW.team_id,NEW.expires_at) IS DISTINCT FROM (OLD.team_id,OLD.expires_at) THEN
        RAISE EXCEPTION 'immutable demo trial identity or completion';
    END IF;
    IF NEW.status='erasing' AND (NEW.purge_xid IS DISTINCT FROM pg_current_xact_id()
        OR NEW.expires_at>clock_timestamp()
        OR NOT EXISTS(SELECT FROM teams WHERE id=NEW.team_id AND status='deleted' AND deleted_at IS NOT NULL)
        OR EXISTS(SELECT FROM credentials WHERE team_id=NEW.team_id AND status='active')
        OR EXISTS(SELECT FROM team_memberships WHERE team_id=NEW.team_id AND status='active')
        OR EXISTS(SELECT FROM private_memory_legal_holds WHERE team_id=NEW.team_id AND released_at IS NULL)
        OR EXISTS(SELECT FROM team_transfer_fences WHERE team_id=NEW.team_id AND state<>'aborted')) THEN
        RAISE EXCEPTION 'demo disposal is not eligible';
    END IF;
    IF NEW.status='completed' AND OLD.purge_xid IS DISTINCT FROM pg_current_xact_id() THEN
        RAISE EXCEPTION 'demo completion requires an active disposal';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER demo_trial_guard BEFORE UPDATE ON demo_trials FOR EACH ROW EXECUTE FUNCTION dense_mem_guard_trial();

-- A caller-set flag alone never grants disposal. The erasing row is visible
-- only inside the transaction that owns the lock and completes the purge.
CREATE FUNCTION dense_mem_erasing_trial(target uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
    SELECT CASE WHEN current_setting('app.tx_mode',true)='system'
       AND current_setting('app.demo_erasure_team',true)=target::text
       THEN EXISTS (SELECT FROM demo_trials WHERE team_id=target AND status='erasing'
                     AND purge_xid=pg_current_xact_id_if_assigned())
       ELSE false END
$$;

-- Even system writers (e.g. a delayed recall snapshot) must synchronize with
-- FOR UPDATE on the trial. Hold maintenance on existing rows remains possible.
CREATE FUNCTION dense_mem_trial_insert() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public
    AS $$
DECLARE target uuid; deadline timestamptz; disposition text; prior text:=current_setting('app.tx_mode',true);
BEGIN
    PERFORM set_config('app.tx_mode','system',true);
    IF TG_TABLE_NAME='user_portal_sessions' THEN
        SELECT team_id INTO target FROM public.credentials WHERE id=NEW.key_id;
    ELSIF TG_TABLE_NAME='oauth_auth_requests' THEN
        target:=NEW.requested_team_id;
    ELSE
        target:=NEW.team_id;
    END IF;
    SELECT expires_at,status INTO deadline,disposition FROM public.demo_trials
        WHERE team_id=target FOR KEY SHARE;
    PERFORM set_config('app.tx_mode',COALESCE(prior,''),true);
    IF deadline IS NULL THEN RETURN NEW; END IF;
    IF TG_TABLE_NAME='audit_log' THEN
        IF disposition='completed' THEN
            NEW.before_payload:=NULL; NEW.after_payload:=NULL;
            NEW.metadata:='{"private_content_erased":true}';
            NEW.correlation_id:=NULL;
            IF NOT pg_input_is_valid(NEW.entity_id,'uuid') THEN NEW.entity_id:='erased'; END IF;
        END IF;
        RETURN NEW;
    END IF;
    -- An expired lease may still report numeric usage. Only the disposal
    -- can replace retained inputs once the team is being erased.
    IF TG_TABLE_NAME='topic_maintenance_batches' AND TG_OP='UPDATE' THEN
        IF disposition='completed' THEN
            RAISE EXCEPTION 'erased demo batch' USING ERRCODE='42501';
        END IF;
        RETURN NEW;
    END IF;
    IF deadline<=clock_timestamp() OR disposition<>'pending' THEN
        RAISE EXCEPTION 'expired demo trial' USING ERRCODE='42501';
    END IF;
    IF TG_TABLE_NAME='credentials' THEN
        IF NEW.expires_at IS DISTINCT FROM deadline THEN
            RAISE EXCEPTION 'demo credential deadline mismatch';
        END IF;
    END IF;
    RETURN NEW;
END $$;

-- Install the narrower DELETE exception alongside each original UPDATE guard.
-- No trigger is disabled. Hold, transfer, maintenance and FK guards still run.
DO $$
DECLARE rel text; guard record;
BEGIN
    FOREACH rel IN ARRAY ARRAY[
        'remember_submitted_items','remember_item_partitions','remember_headings','recall_heading_vectors',
        'session_submissions','session_events','session_extraction_checkpoints','session_submission_receipts',
        'session_submission_diagnostics','knowledge_ingests','evidence_sources','evidence_source_revisions',
        'evidence_exact_aliases','evidence_occurrences','evidence_fragments','evidence_security_events',
        'evidence_security_signals','evidence_quarantines','evidence_lifecycle_operations','evidence_lifecycle_events',
        'remember_attempts','remember_attempt_events','remember_attempt_diagnostics','remember_failure_artifacts',
        'remember_invocation_diagnostics','semantic_assessments','search_documents','evidence_conflict_cases',
        'evidence_conflict_positions','evidence_conflict_events','recall_feedback_events','search_projection_generations',
        'topics','topic_memberships','evidence_equivalences','topic_embeddings','topic_catalog_heads',
        'topic_publications','topic_record_heads','topic_record_revisions','topic_source_dependencies',
        'topic_revision_dependencies','topic_draft_heads','topic_draft_revisions','topic_draft_envelopes',
        'historical_organization_assessments','topic_revision_payloads','topic_membership_revision_payloads',
        'evidence_equivalence_revision_payloads','historical_topic_override_revision_payloads','topic_draft_payloads',
        'topic_membership_draft_payloads','evidence_equivalence_draft_payloads','historical_topic_override_draft_payloads',
        'topic_assignment_outcomes','community_placement_outcomes','evidence_equivalence_outcomes',
        'topic_consolidation_assessments','topic_maintenance_sources','topic_maintenance_markers',
        'topic_maintenance_work','topic_maintenance_community_work','topic_maintenance_teams'
    ] LOOP
        EXECUTE format('CREATE POLICY demo_trial_delete ON public.%I FOR DELETE USING (public.dense_mem_erasing_trial(team_id))',rel);
        EXECUTE format('CREATE TRIGGER trial_insert BEFORE INSERT ON public.%I FOR EACH ROW EXECUTE FUNCTION public.dense_mem_trial_insert()',rel);
        FOR guard IN SELECT t.tgname,p.proname FROM pg_trigger t JOIN pg_proc p ON p.oid=t.tgfoid
            WHERE t.tgrelid=to_regclass('public.'||rel) AND NOT t.tgisinternal
              AND t.tgtype=27 AND t.tgqual IS NULL AND t.tgnargs=0
              AND p.proname IN ('prevent_append_only_mutation','prevent_evidence_conflict_case_mutation',
                'prevent_evidence_fragment_mutation','prevent_evidence_occurrence_mutation',
                'prevent_remember_attempt_diagnostics_mutation','prevent_remember_invocation_diagnostic_mutation',
                'dense_mem_guard_session_projection','dense_mem_guard_session_diagnostic',
                'dense_mem_guard_topic_draft','dense_mem_guard_topic_head')
        LOOP
            EXECUTE format('CREATE OR REPLACE TRIGGER %I BEFORE UPDATE ON public.%I FOR EACH ROW EXECUTE FUNCTION public.%I()',guard.tgname,rel,guard.proname);
            EXECUTE format('CREATE TRIGGER guarded_delete BEFORE DELETE ON public.%I FOR EACH ROW
               WHEN (NOT public.dense_mem_erasing_trial(OLD.team_id)) EXECUTE FUNCTION public.%I()',rel,guard.proname);
        END LOOP;
    END LOOP;
END $$;

CREATE TRIGGER trial_credentials BEFORE INSERT OR UPDATE OF expires_at,key_hash ON credentials
    FOR EACH ROW EXECUTE FUNCTION dense_mem_trial_insert();
CREATE TRIGGER trial_session BEFORE INSERT ON user_portal_sessions FOR EACH ROW EXECUTE FUNCTION dense_mem_trial_insert();
CREATE TRIGGER trial_oauth_grant BEFORE INSERT ON oauth_grants FOR EACH ROW EXECUTE FUNCTION dense_mem_trial_insert();
CREATE TRIGGER trial_oauth_code BEFORE INSERT ON oauth_authorization_codes FOR EACH ROW EXECUTE FUNCTION dense_mem_trial_insert();
CREATE TRIGGER trial_oauth_request BEFORE INSERT ON oauth_auth_requests FOR EACH ROW EXECUTE FUNCTION dense_mem_trial_insert();
CREATE TRIGGER trial_audit_insert BEFORE INSERT ON audit_log FOR EACH ROW EXECUTE FUNCTION dense_mem_trial_insert();
CREATE TRIGGER trial_topic_batch BEFORE INSERT OR UPDATE OF sources,revisions,assignment_inputs,
    equivalence_fingerprints,limit_failure,vector_exchanges ON topic_maintenance_batches
    FOR EACH ROW EXECUTE FUNCTION dense_mem_trial_insert();
CREATE POLICY demo_marker_scrub ON historical_topic_marker_dispositions FOR UPDATE
    USING (dense_mem_erasing_trial(team_id))
    WITH CHECK (dense_mem_erasing_trial(team_id) AND original_marker='{}'::jsonb);
CREATE POLICY demo_trial_scrub ON audit_log FOR UPDATE USING (dense_mem_erasing_trial(team_id))
    WITH CHECK (dense_mem_erasing_trial(team_id) AND before_payload IS NULL AND after_payload IS NULL
                AND metadata='{"private_content_erased":true}'::jsonb);

-- Keep audit identity and chronology. An erasure may only remove payload,
-- untrusted correlation text and caller-supplied non-UUID entity labels.
CREATE OR REPLACE FUNCTION public.prevent_audit_log_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP='UPDATE' AND public.dense_mem_erasing_trial(OLD.team_id)
       AND NEW.before_payload IS NULL AND NEW.after_payload IS NULL
       AND NEW.metadata='{"private_content_erased":true}'::jsonb AND NEW.correlation_id IS NULL
       AND NEW.entity_id=(CASE WHEN pg_input_is_valid(OLD.entity_id,'uuid') THEN OLD.entity_id ELSE 'erased' END)
       AND (to_jsonb(NEW)-ARRAY['before_payload','after_payload','metadata','correlation_id','entity_id'])
          =(to_jsonb(OLD)-ARRAY['before_payload','after_payload','metadata','correlation_id','entity_id']) THEN
        RETURN NEW;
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
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'demo trial registration is irreversible'; END $$;
-- +goose StatementEnd
