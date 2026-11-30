-- Lock/rewrite impact: CREATE OR REPLACE FUNCTION on one trigger function; same OID, so every
--   private_memory_held_deletion trigger stays bound. No table lock or rewrite.
-- RLS impact: none. The function is not SECURITY DEFINER; its new lookups run under the caller's RLS.
-- Behavior: the per-row lineage lock and legal-hold check are skipped only when app.tx_mode is
--   'system', the deleted row's space equals app.private_erasure_space_id, and
--   app.private_erasure_operation_id names a 'processing' erasure operation in the space's team.
--   ExecuteClaim sets both markers and, before purging, locks the lineage of every affected space
--   and checks its legal holds once under those locks. Every other delete keeps the full check.
-- Scope note: a system transaction that names some processing operation of the same team for a
--   different space would also get the skip. That is accepted: system mode is server-only and
--   never request-selectable, and only ExecuteClaim sets these markers.
-- Backfill: none.
-- Backward compatibility: older binaries refuse this newer schema; deploy with ADR 0021's
--   offline upgrade procedure.
-- Rollback: goose down with this binary restores the v2_6 body verbatim before writes reopen;
--   otherwise restore the verified backup.

-- +goose Up

-- +goose StatementBegin
DO $check$
DECLARE live RECORD;
BEGIN
    SELECT p.prosrc, p.provolatile, p.prosecdef, p.proconfig, p.prorettype, p.prolang INTO live
    FROM pg_proc p WHERE p.oid = 'dense_mem_guard_private_hold()'::regprocedure;
    IF live.prosrc IS DISTINCT FROM $expected$
BEGIN
 IF OLD.space_id IS NOT NULL AND current_setting('app.tx_mode',true)<>'migration' THEN
  PERFORM 1 FROM memory_spaces WHERE id IN (SELECT space_id FROM dense_mem_private_lineage_spaces(OLD.space_id)) ORDER BY id FOR KEY SHARE;
  IF dense_mem_private_space_held(OLD.space_id) THEN RAISE EXCEPTION 'private memory legal hold blocks deletion'; END IF;
 END IF;
 RETURN OLD;
END $expected$
       OR live.provolatile IS DISTINCT FROM 'v'
       OR live.prosecdef IS DISTINCT FROM false
       OR live.proconfig IS DISTINCT FROM NULL
       OR live.prorettype IS DISTINCT FROM 'trigger'::regtype
       OR live.prolang IS DISTINCT FROM (SELECT oid FROM pg_language WHERE lanname = 'plpgsql') THEN
        RAISE EXCEPTION 'private erasure checked hold guard: pre-migration definition is not the expected one';
    END IF;
END
$check$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.dense_mem_guard_private_hold()
 RETURNS trigger
 LANGUAGE plpgsql
AS $body$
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
END $body$;
-- +goose StatementEnd

-- +goose Down

-- +goose StatementBegin
DO $check$
DECLARE live RECORD;
BEGIN
    SELECT p.prosrc, p.provolatile, p.prosecdef, p.proconfig, p.prorettype, p.prolang INTO live
    FROM pg_proc p WHERE p.oid = 'dense_mem_guard_private_hold()'::regprocedure;
    IF live.prosrc IS DISTINCT FROM $expected$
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
END $expected$
       OR live.provolatile IS DISTINCT FROM 'v'
       OR live.prosecdef IS DISTINCT FROM false
       OR live.proconfig IS DISTINCT FROM NULL
       OR live.prorettype IS DISTINCT FROM 'trigger'::regtype
       OR live.prolang IS DISTINCT FROM (SELECT oid FROM pg_language WHERE lanname = 'plpgsql') THEN
        RAISE EXCEPTION 'private erasure checked hold guard: post-migration definition is not the expected one';
    END IF;
END
$check$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.dense_mem_guard_private_hold()
 RETURNS trigger
 LANGUAGE plpgsql
AS $body$
BEGIN
 IF OLD.space_id IS NOT NULL AND current_setting('app.tx_mode',true)<>'migration' THEN
  PERFORM 1 FROM memory_spaces WHERE id IN (SELECT space_id FROM dense_mem_private_lineage_spaces(OLD.space_id)) ORDER BY id FOR KEY SHARE;
  IF dense_mem_private_space_held(OLD.space_id) THEN RAISE EXCEPTION 'private memory legal hold blocks deletion'; END IF;
 END IF;
 RETURN OLD;
END $body$;
-- +goose StatementEnd
