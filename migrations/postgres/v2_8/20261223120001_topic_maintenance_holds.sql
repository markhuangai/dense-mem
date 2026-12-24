-- Lock/rewrite impact: constraint validation and committed 100-item pages.
-- RLS impact: migration authority is transaction-local on every page.
-- Backfill: the singleton checkpoint advances atomically with the page.
-- Backward compatibility: offline only. Rollback uses the verified backup.
-- +goose NO TRANSACTION
-- +goose Up
ALTER TABLE topic_maintenance_batches VALIDATE CONSTRAINT topic_maintenance_batches_batch_kind_check;
-- +goose StatementBegin
-- Only the last matching item result can establish historical failure. A
-- missing operation or pruned batch leaves the run and attempt count unknown.
DO $backfill$
DECLARE cursor_id uuid; last_id uuid;
BEGIN
 -- A committed page is its own checkpoint. No failure is reactivated.
 LOOP
  PERFORM set_config('app.tx_mode','migration',true);
  PERFORM set_config('lock_timeout','5s',true);
  IF EXISTS(SELECT FROM topic_maintenance_batches WHERE status='running' AND lease_until>clock_timestamp())
    OR EXISTS(SELECT FROM topic_maintenance_teams WHERE lease_until>clock_timestamp())
    OR EXISTS(SELECT FROM topic_maintenance_attempts WHERE reconciled_at IS NULL)
    THEN RAISE EXCEPTION 'Quiesce Topic maintenance and drain attempts before resuming'; END IF;
  WITH page AS (SELECT ctid FROM topic_maintenance_sources WHERE source_kind='evidence' AND status='failed' AND failure_dependencies IS NULL
   ORDER BY team_id,shared_space_id,space_generation,source_id LIMIT 100 FOR UPDATE)
  UPDATE topic_maintenance_sources s SET assignment_support=topic_assignment_support(s.team_id,s.shared_space_id,s.space_generation,s.source_id::uuid),failure_dependencies=(
   SELECT COALESCE(jsonb_object_agg(m.topic_id::text,jsonb_build_array(t.material_definition_version,t.retired,m.source_fingerprint,m.topic_version)),'{}'::jsonb)
   FROM topic_memberships m JOIN topics t USING(team_id,shared_space_id,space_generation,topic_id)
   WHERE NOT m.retired AND (m.team_id,m.shared_space_id,m.space_generation,m.evidence_id)=(s.team_id,s.shared_space_id,s.space_generation,s.source_id::uuid))
  FROM page WHERE s.ctid=page.ctid;
  EXIT WHEN NOT FOUND;
  COMMIT;
 END LOOP;
 LOOP
  PERFORM set_config('app.tx_mode','migration',true);
  PERFORM set_config('lock_timeout','5s',true);
  IF EXISTS(SELECT FROM topic_maintenance_batches WHERE status='running' AND lease_until>clock_timestamp())
    OR EXISTS(SELECT FROM topic_maintenance_teams WHERE lease_until>clock_timestamp())
    OR EXISTS(SELECT FROM topic_maintenance_attempts WHERE reconciled_at IS NULL)
    THEN RAISE EXCEPTION 'Quiesce Topic maintenance and drain attempts before resuming'; END IF;
  SELECT placement_checkpoint INTO cursor_id FROM topic_maintenance_state WHERE singleton FOR UPDATE;
  -- Failure preserves the last accepted parent version. A stale version
  -- can therefore predate a newer failure against the edited parent.
  WITH page AS MATERIALIZED (
   SELECT w.* FROM topic_maintenance_community_work w
   WHERE cursor_id IS NULL OR w.work_id>cursor_id ORDER BY w.work_id LIMIT 100
  ), copied AS (
   INSERT INTO topic_maintenance_work(team_id,shared_space_id,space_generation,stage,topic_id,topic_version,state,historical,parent_identity,run_id,batch_id,updated_at)
   SELECT p.team_id,p.shared_space_id,p.space_generation,'community',p.topic_id,t.material_definition_version,'failed',true,
   (SELECT concat_ws(':',parent.topic_id,parent.material_definition_version,parent.retired) FROM topics parent
   WHERE (parent.team_id,parent.shared_space_id,parent.space_generation,parent.topic_id)=(p.team_id,p.shared_space_id,p.space_generation,t.parent_topic_id)),b.run_id,b.batch_id,o.created_at
   FROM page p JOIN topics t USING(team_id,shared_space_id,space_generation,topic_id)
   JOIN LATERAL (SELECT status,operation_id,created_at FROM community_placement_outcomes o
    WHERE (o.team_id,o.shared_space_id,o.space_generation,o.topic_id)=
          (p.team_id,p.shared_space_id,p.space_generation,p.topic_id) AND o.topic_version BETWEEN t.material_definition_version AND t.definition_version
    ORDER BY created_at DESC,outcome_id LIMIT 1) o ON true
   LEFT JOIN topic_maintenance_batches b ON (b.team_id,b.shared_space_id,b.space_generation,b.batch_id)=
    (p.team_id,p.shared_space_id,p.space_generation,o.operation_id) AND b.batch_kind='community'
   WHERE p.ready_at IS NOT NULL AND EXISTS (SELECT 1 FROM memory_spaces sp WHERE sp.team_id=p.team_id AND sp.id=p.shared_space_id AND sp.generation=p.space_generation AND sp.lifecycle_state='active' AND sp.kind='team_shared') AND NOT t.retired AND t.definition_version=p.topic_version AND o.status IN ('failed','ambiguous')
   AND (t.parent_topic_id IS NULL OR EXISTS (
     SELECT FROM topics parent WHERE (parent.team_id,parent.shared_space_id,parent.space_generation,parent.topic_id)=
       (p.team_id,p.shared_space_id,p.space_generation,t.parent_topic_id)
     AND ((p.parent_topic_id=t.parent_topic_id AND p.parent_topic_version BETWEEN parent.material_definition_version AND parent.definition_version) OR EXISTS (
       SELECT FROM topic_record_revisions rev
       WHERE (rev.team_id,rev.shared_space_id,rev.space_generation,rev.record_id,rev.version)=
         (parent.team_id,parent.shared_space_id,parent.space_generation,parent.topic_id,parent.material_definition_version)
       AND rev.created_at<=COALESCE(b.created_at,o.created_at)))))
   ON CONFLICT DO NOTHING
  ) SELECT work_id INTO last_id FROM page ORDER BY work_id DESC LIMIT 1;
  EXIT WHEN last_id IS NULL;
  UPDATE topic_maintenance_state SET placement_checkpoint=last_id WHERE singleton;
  IF NOT FOUND THEN RAISE EXCEPTION 'Missing maintenance checkpoint'; END IF;
  COMMIT;
 END LOOP;
-- Recompute both snapshots after the final committed page. A restart
-- must not accept a stale fingerprint merely because it is non-null.
IF EXISTS (SELECT FROM topic_maintenance_sources s
 WHERE s.source_kind='evidence' AND s.status='failed' AND
 (s.assignment_support IS DISTINCT FROM topic_assignment_support(s.team_id,s.shared_space_id,s.space_generation,s.source_id::uuid) OR s.failure_dependencies IS DISTINCT FROM (
   SELECT COALESCE(jsonb_object_agg(m.topic_id::text,jsonb_build_array(t.material_definition_version,t.retired,m.source_fingerprint,m.topic_version)),'{}'::jsonb)
   FROM topic_memberships m JOIN topics t USING(team_id,shared_space_id,space_generation,topic_id)
   WHERE NOT m.retired AND (m.team_id,m.shared_space_id,m.space_generation,m.evidence_id)=(s.team_id,s.shared_space_id,s.space_generation,s.source_id::uuid))
)) THEN RAISE EXCEPTION 'Incomplete assignment hold migration'; END IF;
-- The scoped keys are unique on both sides. A full join checks counts
-- and identities, including stale rows left behind across a restart.
IF EXISTS(
 WITH expected AS (
 SELECT p.team_id,p.shared_space_id,p.space_generation,p.topic_id,t.material_definition_version AS topic_version,
 b.batch_id,b.run_id,(SELECT concat_ws(':',parent.topic_id,parent.material_definition_version,parent.retired) FROM topics parent
 WHERE (parent.team_id,parent.shared_space_id,parent.space_generation,parent.topic_id)=(p.team_id,p.shared_space_id,p.space_generation,t.parent_topic_id)) AS parent_identity FROM topic_maintenance_community_work p JOIN topics t USING(team_id,shared_space_id,space_generation,topic_id)
 JOIN LATERAL (SELECT status,operation_id,created_at FROM community_placement_outcomes o
 WHERE (o.team_id,o.shared_space_id,o.space_generation,o.topic_id)=(p.team_id,p.shared_space_id,p.space_generation,p.topic_id)
 AND o.topic_version BETWEEN t.material_definition_version AND t.definition_version ORDER BY created_at DESC,outcome_id LIMIT 1) o ON true
 LEFT JOIN topic_maintenance_batches b ON (b.team_id,b.shared_space_id,b.space_generation,b.batch_id)=
 (p.team_id,p.shared_space_id,p.space_generation,o.operation_id) AND b.batch_kind='community'
 WHERE p.ready_at IS NOT NULL AND EXISTS (SELECT 1 FROM memory_spaces sp WHERE sp.team_id=p.team_id AND sp.id=p.shared_space_id AND sp.generation=p.space_generation AND sp.lifecycle_state='active' AND sp.kind='team_shared') AND NOT t.retired AND t.definition_version=p.topic_version AND o.status IN ('failed','ambiguous')
   AND (t.parent_topic_id IS NULL OR EXISTS (
     SELECT FROM topics parent WHERE (parent.team_id,parent.shared_space_id,parent.space_generation,parent.topic_id)=
       (p.team_id,p.shared_space_id,p.space_generation,t.parent_topic_id)
     AND ((p.parent_topic_id=t.parent_topic_id AND p.parent_topic_version BETWEEN parent.material_definition_version AND parent.definition_version) OR EXISTS (
       SELECT FROM topic_record_revisions rev
       WHERE (rev.team_id,rev.shared_space_id,rev.space_generation,rev.record_id,rev.version)=
         (parent.team_id,parent.shared_space_id,parent.space_generation,parent.topic_id,parent.material_definition_version)
       AND rev.created_at<=COALESCE(b.created_at,o.created_at)))))

 ), actual AS (SELECT * FROM topic_maintenance_work WHERE stage='community' AND historical)
 SELECT 1 FROM expected e FULL JOIN actual w USING(team_id,shared_space_id,space_generation,topic_id)
 WHERE e.topic_id IS NULL OR w.topic_id IS NULL OR w.state<>'failed' OR w.attempts IS NOT NULL OR w.next_at IS NOT NULL
 OR (w.topic_version,w.batch_id,w.run_id,w.parent_identity) IS DISTINCT FROM (e.topic_version,e.batch_id,e.run_id,e.parent_identity)
 ) THEN RAISE EXCEPTION 'Incomplete placement hold migration'; END IF;
DROP TRIGGER IF EXISTS topic_hold_source_fence ON topic_maintenance_sources;
DROP TRIGGER IF EXISTS topic_hold_queue_fence ON topic_maintenance_community_work;
DROP TRIGGER IF EXISTS topic_hold_outcome_fence ON community_placement_outcomes;
DROP TRIGGER IF EXISTS topic_hold_batch_fence ON topic_maintenance_batches;
DROP FUNCTION IF EXISTS topic_hold_upgrade_fence();
END $backfill$;
-- +goose StatementEnd
-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'Restore the offline backup or repair forward before reopening writes. Once writes resume, this migration requires forward recovery.'; END $$;
-- +goose StatementEnd
