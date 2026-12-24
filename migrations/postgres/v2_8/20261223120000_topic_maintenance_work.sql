-- Lock/rewrite impact: ALTER TABLE takes exclusive locks with a 5s lock timeout.
-- Nullable columns and constant defaults avoid rewriting existing rows.
-- RLS impact: forced RLS scopes reads by team, active generation and allowed
-- shared space. Only system and migration transactions can write work rows.
-- Backfill: install write fences and a checkpoint here. The next migration
-- validates the batch constraint and populates historical holds in pages.
-- Backward compatibility: drain workers and keep writers offline throughout.
-- Rollback: restore the verified backup before reopening writes. Repair forward
-- after writes resume.
-- +goose Up
-- +goose StatementBegin
SET LOCAL lock_timeout='5s';
ALTER TABLE topic_assignment_outcomes ADD COLUMN source_fingerprint text;
-- Snapshot only the sources supporting linked definitions. Membership
-- visibility is intentionally independent of their reassessment policy.
CREATE FUNCTION topic_assignment_support(uuid,uuid,bigint,uuid,boolean DEFAULT true) RETURNS jsonb
 LANGUAGE sql STABLE SECURITY INVOKER AS $support$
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
 $support$;
ALTER TABLE topic_maintenance_sources ADD COLUMN assignment_support jsonb, ADD COLUMN failure_dependencies jsonb, ADD COLUMN equivalence_reason text;
ALTER TABLE topic_maintenance_sources ADD COLUMN assignment_batch_id uuid, ADD COLUMN equivalence_batch_id uuid;
ALTER TABLE topic_maintenance_batches DROP CONSTRAINT topic_maintenance_batches_batch_kind_check,
 ADD CONSTRAINT topic_maintenance_batches_batch_kind_check CHECK(batch_kind IN
 ('assignment','equivalence','topic_embedding','consolidation','community')) NOT VALID;


ALTER TABLE topic_maintenance_attempts ADD COLUMN participants text[], ADD COLUMN call_kind text,
 ADD COLUMN canceled_before_dispatch boolean NOT NULL DEFAULT false, ADD COLUMN request_identity jsonb;
ALTER TABLE topic_maintenance_batches ADD COLUMN limit_failure jsonb,
 ADD COLUMN equivalence_fingerprints jsonb,
 ADD COLUMN assignment_inputs jsonb,
 ADD COLUMN vector_exchanges jsonb NOT NULL DEFAULT '[]',
 ADD COLUMN logical_count integer, ADD COLUMN skipped_count integer,
 ADD COLUMN held_count integer, ADD COLUMN failed_count integer;
ALTER TABLE topic_maintenance_batches ADD COLUMN vector_calls integer NOT NULL DEFAULT 0,
 ADD COLUMN vector_reports integer NOT NULL DEFAULT 0, ADD COLUMN vector_input bigint NOT NULL DEFAULT 0;
CREATE TABLE topic_maintenance_work (
 team_id uuid NOT NULL, shared_space_id uuid NOT NULL, space_generation bigint NOT NULL CHECK(space_generation>0),
 stage text NOT NULL CHECK(stage IN ('topic_embedding','consolidation','community')),
 topic_id uuid NOT NULL, topic_version bigint NOT NULL CHECK(topic_version>0),
 conflict_parent uuid, conflict_version bigint, conflict_path uuid[], parent_identity text, peer_id uuid, peer_version bigint, contract_id uuid,
 state text NOT NULL CHECK(state IN ('active','failed','waiting')),
 historical boolean NOT NULL DEFAULT false, previous jsonb,
 attempts smallint CHECK(attempts BETWEEN 0 AND 3),
 reason text CHECK(length(reason) BETWEEN 1 AND 96),
 dispatch text NOT NULL DEFAULT 'unknown' CHECK(dispatch IN ('unknown','uncertain','attempted','none')),
 next_at timestamptz, dependencies uuid[] NOT NULL DEFAULT '{}',
 run_id uuid REFERENCES topic_maintenance_runs(run_id) ON DELETE SET NULL,
 batch_id uuid REFERENCES topic_maintenance_batches(batch_id) ON DELETE SET NULL,
 updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 FOREIGN KEY(team_id,shared_space_id) REFERENCES memory_spaces(team_id,id) ON DELETE CASCADE,
 CHECK((stage='consolidation')=(peer_id IS NOT NULL) AND (peer_id IS NULL)=(peer_version IS NULL)),
 CHECK(peer_id>topic_id AND peer_version>0),
 CHECK((stage='community')=(contract_id IS NULL)),
 UNIQUE NULLS NOT DISTINCT(team_id,shared_space_id,space_generation,stage,topic_id,peer_id)
);
CREATE INDEX topic_work_due ON topic_maintenance_work(next_at) WHERE next_at IS NOT NULL;
CREATE INDEX topic_work_run ON topic_maintenance_work(run_id,stage,topic_id) WHERE state='failed';
CREATE INDEX topic_work_batch ON topic_maintenance_work(batch_id) WHERE state='active';
CREATE INDEX topic_work_dependencies ON topic_maintenance_work USING gin(dependencies) WHERE state='waiting';
ALTER TABLE topic_maintenance_work ENABLE ROW LEVEL SECURITY;
ALTER TABLE topic_maintenance_work FORCE ROW LEVEL SECURITY;
CREATE POLICY topic_work_system ON topic_maintenance_work FOR ALL USING
 ((SELECT current_setting('app.tx_mode',true)) IN ('system','migration'));
CREATE POLICY topic_work_scope ON topic_maintenance_work FOR SELECT USING
 ((SELECT current_setting('app.tx_mode',true)) IN ('team','profile')
 AND team_id=(SELECT NULLIF(current_setting('app.current_team_id',true),'')::uuid)
 AND shared_space_id=dense_mem_team_shared_space(team_id)
 AND space_generation=dense_mem_active_space_generation(team_id,shared_space_id)
 AND ((SELECT current_setting('app.tx_mode',true))='team' OR dense_mem_space_allowed(shared_space_id)));

ALTER TABLE topic_maintenance_state ADD COLUMN placement_checkpoint uuid;
-- Protect the paged input across commits and interrupted upgrades. A failed
-- upgrade keeps the fence in place until the checkpoint has been verified.
CREATE FUNCTION topic_hold_upgrade_fence() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF current_setting('app.tx_mode',true)='migration' THEN RETURN NULL; END IF;
 RAISE EXCEPTION 'Topic maintenance upgrade in progress';
END $$;
DO $drain$
BEGIN
 PERFORM set_config('app.tx_mode','migration',true);
  IF EXISTS(SELECT FROM topic_maintenance_batches WHERE status='running' AND lease_until>clock_timestamp())
    OR EXISTS(SELECT FROM topic_maintenance_teams WHERE lease_until>clock_timestamp())
    OR EXISTS(SELECT FROM topic_maintenance_attempts WHERE reconciled_at IS NULL)
    THEN RAISE EXCEPTION 'Quiesce Topic maintenance and drain attempts before resuming'; END IF;
END $drain$;
CREATE TRIGGER topic_hold_source_fence BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON topic_maintenance_sources
 FOR EACH STATEMENT EXECUTE FUNCTION topic_hold_upgrade_fence();
CREATE TRIGGER topic_hold_queue_fence BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON topic_maintenance_community_work
 FOR EACH STATEMENT EXECUTE FUNCTION topic_hold_upgrade_fence();
CREATE TRIGGER topic_hold_outcome_fence BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON community_placement_outcomes
 FOR EACH STATEMENT EXECUTE FUNCTION topic_hold_upgrade_fence();
CREATE TRIGGER topic_hold_batch_fence BEFORE INSERT OR UPDATE OR DELETE OR TRUNCATE ON topic_maintenance_batches
 FOR EACH STATEMENT EXECUTE FUNCTION topic_hold_upgrade_fence();
-- +goose StatementEnd
-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'Restore the offline backup or repair forward before reopening writes. Once writes resume, this migration requires forward recovery.'; END $$;
-- +goose StatementEnd
