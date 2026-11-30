-- Lock/rewrite impact: CREATE OR REPLACE FUNCTION on two existing functions; same signatures and OIDs,
--   so every trigger stays bound. No table lock beyond the catalog update, no rewrite.
-- RLS impact: none. Volatility, SECURITY DEFINER, search_path, error messages and the
--   $generation_guards$ rebase prefix of dense_mem_memory_space_defaults are unchanged.
--   The removed EXCEPTION blocks only restored app.tx_mode before re-raising. PostgreSQL already
--   reverts transaction-local set_config changes when the transaction or savepoint aborts, so the
--   blocks only opened a subtransaction on every call (per row for the trigger and RLS callers).
-- Backfill: none.
-- Backward compatibility: older binaries refuse this newer schema; deploy with ADR 0021's
--   offline upgrade procedure.
-- Rollback: goose down with this binary restores both original bodies verbatim before writes
--   reopen; otherwise restore the verified backup.

-- +goose Up

-- +goose StatementBegin
DO $check$
DECLARE live RECORD;
BEGIN
    SELECT p.prosrc, p.provolatile, p.prosecdef, p.proconfig, p.prorettype, p.prolang INTO live
    FROM pg_proc p WHERE p.oid = 'dense_mem_active_space_generation(uuid,uuid)'::regprocedure;
    IF live.prosrc IS DISTINCT FROM $expected$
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
EXCEPTION WHEN OTHERS THEN
    PERFORM set_config('app.tx_mode', COALESCE(previous_mode, ''), true);
    RAISE;
END;
$expected$
       OR live.provolatile IS DISTINCT FROM 'v'
       OR live.prosecdef IS DISTINCT FROM true
       OR live.proconfig IS DISTINCT FROM ARRAY['search_path=public']::text[]
       OR live.prorettype IS DISTINCT FROM 'bigint'::regtype
       OR live.prolang IS DISTINCT FROM (SELECT oid FROM pg_language WHERE lanname = 'plpgsql') THEN
        RAISE EXCEPTION 'space helpers without subtransactions: pre-migration definition of dense_mem_active_space_generation is not the expected one';
    END IF;
END
$check$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $check$
DECLARE live RECORD;
BEGIN
    SELECT p.prosrc, p.provolatile, p.prosecdef, p.proconfig, p.prorettype, p.prolang INTO live
    FROM pg_proc p WHERE p.oid = 'dense_mem_memory_space_defaults()'::regprocedure;
    IF live.prosrc IS DISTINCT FROM $expected$
DECLARE
    current_generation BIGINT;
    current_state TEXT;
    current_space_team UUID;
    previous_mode TEXT;
    previous_team TEXT;
BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
    IF NEW.space_id IS NULL AND NEW.team_id IS NOT NULL THEN
        NEW.space_id := dense_mem_team_shared_space(NEW.team_id);
    END IF;
    IF NEW.space_id IS NULL THEN
        NEW.space_generation := NULL;
        RETURN NEW;
    END IF;
    previous_mode := current_setting('app.tx_mode', true);
    previous_team := current_setting('app.current_team_id', true);
    IF previous_mode IN ('team', 'profile')
       AND (NEW.team_id IS NULL OR NULLIF(previous_team, '')::uuid IS DISTINCT FROM NEW.team_id) THEN
        RAISE EXCEPTION 'memory space write is outside the authenticated team';
    ELSIF previous_mode NOT IN ('team', 'profile', 'system', 'migration') THEN
        RAISE EXCEPTION 'memory space write requires an authenticated transaction';
    END IF;
    PERFORM set_config('app.tx_mode', 'system', true);
    SELECT generation, lifecycle_state, team_id
    INTO current_generation, current_state, current_space_team
    FROM memory_spaces
    WHERE id = NEW.space_id
    FOR KEY SHARE;
    PERFORM set_config('app.tx_mode', COALESCE(previous_mode, ''), true);
    IF current_generation IS NULL OR current_space_team IS DISTINCT FROM NEW.team_id THEN
        RAISE EXCEPTION 'memory space does not belong to row team';
    END IF;
    IF current_state <> 'active' THEN
        RAISE EXCEPTION 'memory space is not writable';
    END IF;
    IF NEW.space_generation IS NULL OR NEW.space_generation = 0 THEN
        NEW.space_generation := current_generation;
    ELSIF NEW.space_generation IS DISTINCT FROM current_generation THEN
        RAISE EXCEPTION 'memory space generation is stale';
    END IF;
    RETURN NEW;
EXCEPTION WHEN OTHERS THEN
    PERFORM set_config('app.tx_mode', COALESCE(previous_mode, ''), true);
    RAISE;
END;
$expected$
       OR live.provolatile IS DISTINCT FROM 'v'
       OR live.prosecdef IS DISTINCT FROM true
       OR live.proconfig IS DISTINCT FROM ARRAY['search_path=public']::text[]
       OR live.prorettype IS DISTINCT FROM 'trigger'::regtype
       OR live.prolang IS DISTINCT FROM (SELECT oid FROM pg_language WHERE lanname = 'plpgsql') THEN
        RAISE EXCEPTION 'space helpers without subtransactions: pre-migration definition of dense_mem_memory_space_defaults is not the expected one';
    END IF;
END
$check$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.dense_mem_active_space_generation(p_team_id uuid, p_space_id uuid)
 RETURNS bigint
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $body$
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
$body$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.dense_mem_memory_space_defaults()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $body$
DECLARE
    current_generation BIGINT;
    current_state TEXT;
    current_space_team UUID;
    previous_mode TEXT;
    previous_team TEXT;
BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
    IF NEW.space_id IS NULL AND NEW.team_id IS NOT NULL THEN
        NEW.space_id := dense_mem_team_shared_space(NEW.team_id);
    END IF;
    IF NEW.space_id IS NULL THEN
        NEW.space_generation := NULL;
        RETURN NEW;
    END IF;
    previous_mode := current_setting('app.tx_mode', true);
    previous_team := current_setting('app.current_team_id', true);
    IF previous_mode IN ('team', 'profile')
       AND (NEW.team_id IS NULL OR NULLIF(previous_team, '')::uuid IS DISTINCT FROM NEW.team_id) THEN
        RAISE EXCEPTION 'memory space write is outside the authenticated team';
    ELSIF previous_mode NOT IN ('team', 'profile', 'system', 'migration') THEN
        RAISE EXCEPTION 'memory space write requires an authenticated transaction';
    END IF;
    PERFORM set_config('app.tx_mode', 'system', true);
    SELECT generation, lifecycle_state, team_id
    INTO current_generation, current_state, current_space_team
    FROM memory_spaces
    WHERE id = NEW.space_id
    FOR KEY SHARE;
    PERFORM set_config('app.tx_mode', COALESCE(previous_mode, ''), true);
    IF current_generation IS NULL OR current_space_team IS DISTINCT FROM NEW.team_id THEN
        RAISE EXCEPTION 'memory space does not belong to row team';
    END IF;
    IF current_state <> 'active' THEN
        RAISE EXCEPTION 'memory space is not writable';
    END IF;
    IF NEW.space_generation IS NULL OR NEW.space_generation = 0 THEN
        NEW.space_generation := current_generation;
    ELSIF NEW.space_generation IS DISTINCT FROM current_generation THEN
        RAISE EXCEPTION 'memory space generation is stale';
    END IF;
    RETURN NEW;
END;
$body$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $check$
BEGIN
    IF position('dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW))' IN
       (SELECT prosrc FROM pg_proc WHERE oid = 'dense_mem_memory_space_defaults()'::regprocedure)) = 0 THEN
        RAISE EXCEPTION 'space helpers without subtransactions: dense_mem_memory_space_defaults lost its generation rebase guard';
    END IF;
END
$check$;
-- +goose StatementEnd

-- +goose Down

-- +goose StatementBegin
DO $check$
DECLARE live RECORD;
BEGIN
    SELECT p.prosrc, p.provolatile, p.prosecdef, p.proconfig, p.prorettype, p.prolang INTO live
    FROM pg_proc p WHERE p.oid = 'dense_mem_active_space_generation(uuid,uuid)'::regprocedure;
    IF live.prosrc IS DISTINCT FROM $expected$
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
$expected$
       OR live.provolatile IS DISTINCT FROM 'v'
       OR live.prosecdef IS DISTINCT FROM true
       OR live.proconfig IS DISTINCT FROM ARRAY['search_path=public']::text[]
       OR live.prorettype IS DISTINCT FROM 'bigint'::regtype
       OR live.prolang IS DISTINCT FROM (SELECT oid FROM pg_language WHERE lanname = 'plpgsql') THEN
        RAISE EXCEPTION 'space helpers without subtransactions: post-migration definition of dense_mem_active_space_generation is not the expected one';
    END IF;
END
$check$;
-- +goose StatementEnd

-- +goose StatementBegin
DO $check$
DECLARE live RECORD;
BEGIN
    SELECT p.prosrc, p.provolatile, p.prosecdef, p.proconfig, p.prorettype, p.prolang INTO live
    FROM pg_proc p WHERE p.oid = 'dense_mem_memory_space_defaults()'::regprocedure;
    IF live.prosrc IS DISTINCT FROM $expected$
DECLARE
    current_generation BIGINT;
    current_state TEXT;
    current_space_team UUID;
    previous_mode TEXT;
    previous_team TEXT;
BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
    IF NEW.space_id IS NULL AND NEW.team_id IS NOT NULL THEN
        NEW.space_id := dense_mem_team_shared_space(NEW.team_id);
    END IF;
    IF NEW.space_id IS NULL THEN
        NEW.space_generation := NULL;
        RETURN NEW;
    END IF;
    previous_mode := current_setting('app.tx_mode', true);
    previous_team := current_setting('app.current_team_id', true);
    IF previous_mode IN ('team', 'profile')
       AND (NEW.team_id IS NULL OR NULLIF(previous_team, '')::uuid IS DISTINCT FROM NEW.team_id) THEN
        RAISE EXCEPTION 'memory space write is outside the authenticated team';
    ELSIF previous_mode NOT IN ('team', 'profile', 'system', 'migration') THEN
        RAISE EXCEPTION 'memory space write requires an authenticated transaction';
    END IF;
    PERFORM set_config('app.tx_mode', 'system', true);
    SELECT generation, lifecycle_state, team_id
    INTO current_generation, current_state, current_space_team
    FROM memory_spaces
    WHERE id = NEW.space_id
    FOR KEY SHARE;
    PERFORM set_config('app.tx_mode', COALESCE(previous_mode, ''), true);
    IF current_generation IS NULL OR current_space_team IS DISTINCT FROM NEW.team_id THEN
        RAISE EXCEPTION 'memory space does not belong to row team';
    END IF;
    IF current_state <> 'active' THEN
        RAISE EXCEPTION 'memory space is not writable';
    END IF;
    IF NEW.space_generation IS NULL OR NEW.space_generation = 0 THEN
        NEW.space_generation := current_generation;
    ELSIF NEW.space_generation IS DISTINCT FROM current_generation THEN
        RAISE EXCEPTION 'memory space generation is stale';
    END IF;
    RETURN NEW;
END;
$expected$
       OR live.provolatile IS DISTINCT FROM 'v'
       OR live.prosecdef IS DISTINCT FROM true
       OR live.proconfig IS DISTINCT FROM ARRAY['search_path=public']::text[]
       OR live.prorettype IS DISTINCT FROM 'trigger'::regtype
       OR live.prolang IS DISTINCT FROM (SELECT oid FROM pg_language WHERE lanname = 'plpgsql') THEN
        RAISE EXCEPTION 'space helpers without subtransactions: post-migration definition of dense_mem_memory_space_defaults is not the expected one';
    END IF;
END
$check$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.dense_mem_active_space_generation(p_team_id uuid, p_space_id uuid)
 RETURNS bigint
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $body$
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
EXCEPTION WHEN OTHERS THEN
    PERFORM set_config('app.tx_mode', COALESCE(previous_mode, ''), true);
    RAISE;
END;
$body$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.dense_mem_memory_space_defaults()
 RETURNS trigger
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'public'
AS $body$
DECLARE
    current_generation BIGINT;
    current_state TEXT;
    current_space_team UUID;
    previous_mode TEXT;
    previous_team TEXT;
BEGIN
 IF TG_OP = 'UPDATE' AND current_setting('app.tx_mode',true) = 'system' THEN
  IF dense_mem_private_generation_rebase(to_jsonb(OLD),to_jsonb(NEW)) THEN RETURN NEW; END IF;
 END IF;
    IF NEW.space_id IS NULL AND NEW.team_id IS NOT NULL THEN
        NEW.space_id := dense_mem_team_shared_space(NEW.team_id);
    END IF;
    IF NEW.space_id IS NULL THEN
        NEW.space_generation := NULL;
        RETURN NEW;
    END IF;
    previous_mode := current_setting('app.tx_mode', true);
    previous_team := current_setting('app.current_team_id', true);
    IF previous_mode IN ('team', 'profile')
       AND (NEW.team_id IS NULL OR NULLIF(previous_team, '')::uuid IS DISTINCT FROM NEW.team_id) THEN
        RAISE EXCEPTION 'memory space write is outside the authenticated team';
    ELSIF previous_mode NOT IN ('team', 'profile', 'system', 'migration') THEN
        RAISE EXCEPTION 'memory space write requires an authenticated transaction';
    END IF;
    PERFORM set_config('app.tx_mode', 'system', true);
    SELECT generation, lifecycle_state, team_id
    INTO current_generation, current_state, current_space_team
    FROM memory_spaces
    WHERE id = NEW.space_id
    FOR KEY SHARE;
    PERFORM set_config('app.tx_mode', COALESCE(previous_mode, ''), true);
    IF current_generation IS NULL OR current_space_team IS DISTINCT FROM NEW.team_id THEN
        RAISE EXCEPTION 'memory space does not belong to row team';
    END IF;
    IF current_state <> 'active' THEN
        RAISE EXCEPTION 'memory space is not writable';
    END IF;
    IF NEW.space_generation IS NULL OR NEW.space_generation = 0 THEN
        NEW.space_generation := current_generation;
    ELSIF NEW.space_generation IS DISTINCT FROM current_generation THEN
        RAISE EXCEPTION 'memory space generation is stale';
    END IF;
    RETURN NEW;
EXCEPTION WHEN OTHERS THEN
    PERFORM set_config('app.tx_mode', COALESCE(previous_mode, ''), true);
    RAISE;
END;
$body$;
-- +goose StatementEnd
