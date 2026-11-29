-- Lock/rewrite impact: CREATE OR REPLACE FUNCTION on one trigger function; same OID, so both
--   deferred constraint triggers stay bound. No table lock or rewrite.
-- RLS impact: none. The function is not SECURITY DEFINER and runs under the caller's RLS, as before.
--   If RLS hides partitions, max() is NULL and the event validates, as it does today.
-- Behavior: each Remember item is reconstructed once at commit (by the event of its highest
--   partition index, or the item row when it has no partitions) instead of once per row, turning
--   O(P^2) validation into O(P). Gaps, wrong slices, missing tails, empty coverage and later
--   appends are still rejected with SQLSTATE 23514.
-- Backfill: none.
-- Backward compatibility: older binaries refuse this newer schema; deploy with ADR 0021's
--   offline upgrade procedure.
-- Rollback: goose down with this binary restores the original body verbatim before writes
--   reopen; otherwise restore the verified backup.

-- +goose Up

-- +goose StatementBegin
DO $check$
DECLARE live RECORD;
BEGIN
    SELECT p.prosrc, p.provolatile, p.prosecdef, p.proconfig, p.prorettype, p.prolang INTO live
    FROM pg_proc p WHERE p.oid = 'dense_mem_validate_remember_reconstruction()'::regprocedure;
    IF live.prosrc IS DISTINCT FROM $expected$
DECLARE original remember_submitted_items; part RECORD; expected_start INTEGER:=0; expected_index INTEGER:=0;
BEGIN
 SELECT * INTO original FROM remember_submitted_items WHERE team_id=NEW.team_id AND source_item_id=NEW.source_item_id;
 IF NOT FOUND THEN RETURN NULL; END IF;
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
END $expected$
       OR live.provolatile IS DISTINCT FROM 'v'
       OR live.prosecdef IS DISTINCT FROM false
       OR live.proconfig IS DISTINCT FROM NULL
       OR live.prorettype IS DISTINCT FROM 'trigger'::regtype
       OR live.prolang IS DISTINCT FROM (SELECT oid FROM pg_language WHERE lanname = 'plpgsql') THEN
        RAISE EXCEPTION 'remember partition validation once: pre-migration definition is not the expected one';
    END IF;
END
$check$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.dense_mem_validate_remember_reconstruction()
 RETURNS trigger
 LANGUAGE plpgsql
AS $body$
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
END $body$;
-- +goose StatementEnd

-- +goose Down

-- +goose StatementBegin
DO $check$
DECLARE live RECORD;
BEGIN
    SELECT p.prosrc, p.provolatile, p.prosecdef, p.proconfig, p.prorettype, p.prolang INTO live
    FROM pg_proc p WHERE p.oid = 'dense_mem_validate_remember_reconstruction()'::regprocedure;
    IF live.prosrc IS DISTINCT FROM $expected$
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
END $expected$
       OR live.provolatile IS DISTINCT FROM 'v'
       OR live.prosecdef IS DISTINCT FROM false
       OR live.proconfig IS DISTINCT FROM NULL
       OR live.prorettype IS DISTINCT FROM 'trigger'::regtype
       OR live.prolang IS DISTINCT FROM (SELECT oid FROM pg_language WHERE lanname = 'plpgsql') THEN
        RAISE EXCEPTION 'remember partition validation once: post-migration definition is not the expected one';
    END IF;
END
$check$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION public.dense_mem_validate_remember_reconstruction()
 RETURNS trigger
 LANGUAGE plpgsql
AS $body$
DECLARE original remember_submitted_items; part RECORD; expected_start INTEGER:=0; expected_index INTEGER:=0;
BEGIN
 SELECT * INTO original FROM remember_submitted_items WHERE team_id=NEW.team_id AND source_item_id=NEW.source_item_id;
 IF NOT FOUND THEN RETURN NULL; END IF;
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
END $body$;
-- +goose StatementEnd
