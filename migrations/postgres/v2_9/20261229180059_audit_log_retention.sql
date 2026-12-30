-- Lock/rewrite impact: offline transactional policy and routine DDL on audit_log.
-- Bound lock waits. No heap rewrite, index build or row deletion during upgrade.
-- RLS impact: retain FORCE RLS. Only system retention can remove expired events.
-- Backfill: none. The managed worker drains existing history after startup.
-- Backward compatibility: previous installers reject the new catalog and journal.
-- Rollback: local Down restores the preceding schema, never purged data.
-- Restore a verified backup before reopening writes only. Repair forward afterwards.

-- +goose Up
-- +goose StatementBegin
SET LOCAL lock_timeout = '1s';

-- Invoker rights. The worker checks eligibility before taking audit row locks.
-- The trigger repeats the check against OLD, including when the login bypasses RLS.
CREATE FUNCTION public.dense_mem_audit_retention_ready(event_id uuid, team uuid, space uuid)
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
       AND NOT EXISTS(SELECT FROM private_memory_legal_holds
                      WHERE space_id=ANY(affected) AND released_at IS NULL)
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

CREATE POLICY audit_log_retention ON public.audit_log FOR DELETE USING (
    current_setting('app.tx_mode',true)='system'
    AND current_setting('app.audit_retention',true)='on'
);

-- PostgreSQL applies UPDATE visibility to SELECT FOR UPDATE. Permit the
-- worker to skip a busy audit row without authorizing any new row version.
CREATE POLICY audit_log_retention_lock ON public.audit_log FOR UPDATE USING (
    current_setting('app.tx_mode',true)='system'
    AND current_setting('app.audit_retention',true)='on'
) WITH CHECK (false);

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
SET LOCAL lock_timeout = '1s';
DROP POLICY audit_log_retention_lock ON public.audit_log;
DROP POLICY audit_log_retention ON public.audit_log;
CREATE OR REPLACE FUNCTION public.prevent_audit_log_mutation() RETURNS trigger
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
DROP FUNCTION public.dense_mem_audit_retention_ready(uuid,uuid,uuid);
-- +goose StatementEnd
