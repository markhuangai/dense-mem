-- Lock/rewrite impact: the offline installer acquires all locks in catalog
-- order with a five-second wait, exclusively on the dropped relations and
-- their FK parent. Drops do not rewrite heaps. Only matching grants, settings and
-- copy dispositions change, under the migration deadline, with no row-copy backfill.
-- RLS impact: forced RLS stays on. The installer rechecks ownership, holds
-- and transfer clearance in the same system transaction before this step.
-- Backward compatibility: stop all writers. Older binaries reject the journal.
-- Rollback: irreversible. Restore a verified backup only before reopening,
-- then repair forward. An interrupted transaction restarts as one unit.

-- +goose Up
-- +goose StatementBegin
DELETE FROM app_config WHERE key IN ('RECALL_FEEDBACK_ENABLED','RECALL_FEEDBACK_RETENTION_DAYS');

-- Do not touch the inactive source of a completed transfer. Existing directory
-- policies retain their original scope count for group selection only.
UPDATE credentials c SET scopes=array_remove(scopes,'feedback:read')
 WHERE 'feedback:read'=ANY(scopes) AND NOT EXISTS (
   SELECT FROM team_transfer_fences f WHERE f.team_id=c.team_id AND f.state='released');
UPDATE team_memberships m SET maximum_grants=array_remove(maximum_grants,'feedback:read')
 WHERE 'feedback:read'=ANY(maximum_grants) AND NOT EXISTS (
   SELECT FROM team_transfer_fences f WHERE f.team_id=m.team_id AND f.state='released');
DELETE FROM membership_grants g USING team_memberships m
 WHERE g.membership_id=m.id AND g.grant_name='feedback:read' AND NOT EXISTS (
   SELECT FROM team_transfer_fences f WHERE f.team_id=m.team_id AND f.state='released');

UPDATE oauth_auth_requests r SET requested_scopes=array_remove(requested_scopes,'feedback:read')
 WHERE 'feedback:read'=ANY(requested_scopes) AND NOT EXISTS (
   SELECT FROM team_transfer_fences f WHERE f.team_id=r.requested_team_id AND f.state='released');
UPDATE oauth_authorization_codes c SET scopes=array_remove(scopes,'feedback:read')
 WHERE 'feedback:read'=ANY(scopes) AND NOT EXISTS (
   SELECT FROM team_transfer_fences f WHERE f.team_id=c.team_id AND f.state='released');
UPDATE oauth_grants g SET scopes=array_remove(scopes,'feedback:read')
 WHERE 'feedback:read'=ANY(scopes) AND NOT EXISTS (
   SELECT FROM team_transfer_fences f WHERE f.team_id=g.team_id AND f.state='released');
UPDATE oauth_clients SET
 scope=array_to_string(array_remove(string_to_array(scope,' '),'feedback:read'),' '),
 metadata=CASE WHEN metadata ? 'scope' THEN jsonb_set(metadata,'{scope}',
   to_jsonb(array_to_string(array_remove(string_to_array(metadata->>'scope',' '),'feedback:read'),' ')))
   ELSE metadata END
 WHERE 'feedback:read'=ANY(string_to_array(scope,' '))
    OR 'feedback:read'=ANY(string_to_array(metadata->>'scope',' '));

-- External scope names belong to the issuer. Remove only retired internal
-- grants and discard mappings with nothing left to grant.
UPDATE sso_providers p SET protected_resource_config=jsonb_set(
 p.protected_resource_config,'{scope_mappings}', (
   SELECT COALESCE(jsonb_agg(jsonb_set(item,'{internal_scopes}',kept) ORDER BY ordinal),'[]'::jsonb)
   FROM jsonb_array_elements(p.protected_resource_config->'scope_mappings') WITH ORDINALITY AS m(item,ordinal)
   CROSS JOIN LATERAL (SELECT (item->'internal_scopes')-'feedback:read' AS kept) filtered
   WHERE kept <> '[]'::jsonb))
 WHERE protected_resource_config @> '{"scope_mappings":[{"internal_scopes":["feedback:read"]}]}'::jsonb;

-- Preserve every non-feedback reservation, release and privacy guard.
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

-- The saved section order belongs to the completed transfer. Keep its IDs,
-- fences and signed receipts. Retire the local copy obligations atomically
-- with the payloads, including IDs for events already removed by retention.
UPDATE team_transfer_record_copies c SET state='disposed'
 FROM team_transfer_jobs j
 WHERE j.id=c.job_id AND j.phase='completed' AND c.state<>'disposed'
   AND j.body#>'{review,inventory,categories}'->c.section->>'name'
       IN ('recall_feedback_events','recall_outcomes','recall_rerank_outcomes');

DROP TABLE recall_rerank_outcomes RESTRICT;
DROP TABLE recall_outcomes RESTRICT;
DROP TABLE recall_feedback_events RESTRICT;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'Recall feedback retirement is irreversible'; END $$;
-- +goose StatementEnd
