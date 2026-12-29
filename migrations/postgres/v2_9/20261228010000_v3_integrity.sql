-- Lock/rewrite impact: stopped writers and DDL, bounded exclusive locks on
-- marker and index targets. No heap rewrite or new index build.
-- RLS impact: preserve FORCE RLS, trigger ownership, grants and transaction mode.
-- Backfill: the fenced Go executor verifies and publishes local lineage.
-- Backward compatibility: earlier images refuse this new journal prefix.
-- Rollback: restore the verified offline backup before reopening, then repair forward.

-- +goose Up
-- +goose StatementBegin
-- Use the unique marker_kind/version key even when a host has many hold pages.
CREATE FUNCTION public.dense_mem_v3_ready() RETURNS boolean
    LANGUAGE sql STABLE
    AS $$
 SELECT EXISTS (SELECT FROM public.v2_compatibility_markers
    WHERE marker_kind='v3_integrity' AND version='dense-mem.v3.integrity.v1'
      AND status='compatible');
$$;

CREATE OR REPLACE FUNCTION public.dense_mem_private_generation_rebase(old_row jsonb, new_row jsonb) RETURNS boolean
    LANGUAGE sql STABLE
    AS $$
 SELECT current_setting('app.tx_mode',true)='system'
 AND NULLIF(current_setting('app.private_erasure_rebase_space_id',true),'')::uuid=(old_row->>'space_id')::uuid
 AND (old_row-ARRAY['space_generation','search_tsv'])=(new_row-ARRAY['space_generation','search_tsv'])
 AND (new_row->>'space_generation')::bigint=(old_row->>'space_generation')::bigint+1
 AND EXISTS(SELECT 1 FROM public.memory_spaces space WHERE space.id=(new_row->>'space_id')::uuid AND space.team_id=(old_row->>'team_id')::uuid AND space.kind='private' AND space.lifecycle_state='active' AND space.generation=(new_row->>'space_generation')::bigint)
 AND EXISTS(SELECT 1 FROM public.private_memory_erasure_operations WHERE id=NULLIF(current_setting('app.private_erasure_operation_id',true),'')::uuid AND status='processing' AND team_id=(old_row->>'team_id')::uuid)
 AND public.dense_mem_v3_ready();
$$;

CREATE OR REPLACE FUNCTION public.dense_mem_private_migration_write_gate() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'public'
    AS $$
DECLARE previous_mode text; ready boolean;
BEGIN
 previous_mode:=current_setting('app.tx_mode',true);
 PERFORM set_config('app.tx_mode','system',true);
 ready:=public.dense_mem_v3_ready();
 PERFORM set_config('app.tx_mode',COALESCE(previous_mode,''),true);
 IF ready IS NOT TRUE THEN
  RAISE EXCEPTION 'v3 integrity migration is incomplete';
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END $$;

DROP INDEX public.evidence_fragments_ingest_idx;
DROP INDEX public.idx_sso_identities_provider_subject;
DROP INDEX public.private_memory_migration_remaining;
DROP INDEX public.remember_attempt_diagnostics_attempt_idx;
DROP INDEX public.remember_attempt_events_attempt_idx;
DROP INDEX public.topic_drafts_page_idx;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'v3 integrity transition is irreversible'; END $$;
-- +goose StatementEnd
