-- +goose Up
-- +goose StatementBegin
-- Lock/rewrite impact: stopped writers. The installer takes ordered exclusive
-- locks before inspection. Index creation and grant reconciliation scan existing
-- rows. Constant column defaults do not rewrite the heap.
-- RLS impact: system mode on the pinned installer connection, forced RLS on
-- the local report and deletion inventory. Never bypass a released source.
-- Backfill: one atomic access snapshot. Per-team cleanup resumes from receipts.
-- Backward compatibility: non-serving until all cleanup receipts are verified.
-- Rollback: irreversible boundary. Restore only before reopening, repair forward after.
SET LOCAL app.tx_mode = 'system';

DO $$ BEGIN
 IF EXISTS(SELECT FROM private_cleanup_inventory i LEFT JOIN team_deletions d USING(team_id)
    WHERE i.completed_at IS NULL OR d.deletion_id IS DISTINCT FROM i.deletion_id
      OR d.origin IS DISTINCT FROM i.origin OR (i.origin='legacy_upgrade' AND
       (d.deleted_at IS DISTINCT FROM i.deleted_at OR d.deleting_xid IS DISTINCT FROM i.completed_xid)))
 OR EXISTS(SELECT FROM teams WHERE deleted_at IS NOT NULL OR status='deleted')
 OR EXISTS(SELECT FROM memory_spaces s JOIN team_deletions d USING(team_id))
 OR EXISTS(SELECT FROM credentials c JOIN team_deletions d USING(team_id))
 OR EXISTS(SELECT FROM team_memberships m JOIN team_deletions d USING(team_id))
 OR EXISTS(SELECT FROM credentials c WHERE kind='api_key' AND management_class IS NULL
   AND NOT EXISTS(SELECT FROM team_transfer_fences f WHERE f.team_id=c.team_id AND f.direction='source' AND f.state='released')) THEN
   RAISE EXCEPTION 'private cleanup incomplete or unverifiable';
 END IF;
END $$;
DROP POLICY cleanup_complete ON private_cleanup_inventory;
-- +goose StatementEnd
-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN RAISE EXCEPTION 'private access migration is irreversible'; END $$;
-- +goose StatementEnd
