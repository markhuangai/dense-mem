package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// These relations are present at the final v2 checkpoint. Check the entire
// cohort before changing any prefix, including old deletions without receipts.
func checkCleanupAdmission(ctx context.Context, tx *sql.Tx, a admission) error {
	var conflict bool
	// Local history drops the transfer tables after reconciling published
	// teams. Check unresolved holds on deleted teams before that boundary.
	if !a.localHistory() {
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM teams t WHERE t.deleted_at IS NOT NULL AND (
        EXISTS(SELECT FROM team_transfer_fences f WHERE f.team_id=t.id AND f.state IN ('released','paused','staging'))
     OR EXISTS(SELECT FROM team_transfer_copies c WHERE c.team_id=t.id AND (c.local_hold OR c.state='held'))
     OR EXISTS(SELECT FROM team_transfer_privacy_operations p JOIN team_transfer_jobs j ON j.id=p.job_id
         WHERE j.team_id=t.id AND p.phase<>'completed' AND
            (p.phase IN ('prepared','purging','pending_peer') OR coalesce((p.body->>'local_copy_hold')::boolean,false)
              OR coalesce((p.body->>'local_approved')::boolean,false) OR coalesce(p.body->>'peer_prepared','')<>''
              OR coalesce(p.body->>'local_prepared','')<>''))))`).Scan(&conflict); err != nil {
			return err
		}
		if conflict {
			return refused("private_cleanup_inventory", "resolve protected copies of deleted teams on the original version")
		}
	}
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM teams
       WHERE (status='deleted')<>(deleted_at IS NOT NULL))
    OR EXISTS(SELECT FROM teams t JOIN sso_directory_group_bindings b ON b.team_id=t.id
          JOIN sso_directory_groups g ON g.id=b.group_id AND g.connector_id=b.connector_id
          JOIN sso_directory_connectors dc ON dc.id=g.connector_id
          WHERE t.deleted_at IS NOT NULL AND g.active AND dc.status='active')`).Scan(&conflict); err != nil {
		return err
	}
	if conflict {
		return refused("private_cleanup_inventory", "verify deletion state and resolve active directory bindings")
	}
	if a.applied >= personalStep {
		return verifyCleanupProgress(ctx, tx, a.applied >= cleanupStep)
	}
	return nil
}

func verifyCleanupProgress(ctx context.Context, tx *sql.Tx, final bool) error {
	var invalid bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
        SELECT FROM private_cleanup_inventory i LEFT JOIN teams t ON t.id=i.team_id
        LEFT JOIN team_deletions d ON d.team_id=i.team_id
        WHERE (i.completed_at IS NULL AND ($1 OR t.status IS DISTINCT FROM 'deleted'
         OR t.deleted_at IS DISTINCT FROM i.deleted_at OR (i.origin='legacy_upgrade')<>(d.team_id IS NULL)
         OR (i.origin='control' AND (d.deletion_id IS DISTINCT FROM i.deletion_id OR d.origin<>'control'))
         OR i.space_count<>(SELECT count(*) FROM memory_spaces s WHERE s.team_id=i.team_id)))
        OR (i.completed_at IS NOT NULL AND (t.id IS NOT NULL OR d.deletion_id IS DISTINCT FROM i.deletion_id
         OR d.origin IS DISTINCT FROM i.origin OR (i.origin='legacy_upgrade' AND
          (d.deleted_at IS DISTINCT FROM i.deleted_at OR d.deleting_xid IS DISTINCT FROM i.completed_xid))
         OR EXISTS(SELECT FROM memory_spaces s WHERE s.team_id=i.team_id)
         OR EXISTS(SELECT FROM credentials c WHERE c.team_id=i.team_id)
         OR EXISTS(SELECT FROM team_memberships m WHERE m.team_id=i.team_id))))
    OR EXISTS(SELECT FROM team_deletions d LEFT JOIN private_cleanup_inventory i USING(team_id)
         WHERE d.origin='legacy_upgrade' AND (i.completed_at IS NULL OR i.origin<>'legacy_upgrade'))
    OR EXISTS(SELECT FROM teams t WHERE t.deleted_at IS NOT NULL AND NOT EXISTS(
        SELECT FROM private_cleanup_inventory i WHERE i.team_id=t.id AND i.completed_at IS NULL))
    OR ($1 AND EXISTS(SELECT FROM team_deletions d JOIN memory_spaces s USING(team_id)))`, final).Scan(&invalid)
	if err != nil {
		return err
	}
	if invalid {
		return refused("private_cleanup_inventory", "inconsistent original deletion or cleanup proof")
	}
	return nil
}

// Goose owns the session lock. Do not acquire another pooled connection or
// publish a success on an ambiguous commit. The next starter reads the receipt.
func (l *admissionLock) sweep(ctx context.Context, conn *sql.Conn) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		done, err := l.sweepOne(ctx, conn)
		if err != nil || done {
			return err
		}
	}
}

func (l *admissionLock) sweepOne(ctx context.Context, conn *sql.Conn) (bool, error) {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "SET LOCAL app.tx_mode='system'; SET LOCAL lock_timeout='5s'"); err != nil {
		return false, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		ms := time.Until(deadline).Milliseconds()
		if ms < 1 {
			return false, context.DeadlineExceeded
		}
		if _, err = tx.ExecContext(ctx, "SELECT set_config('statement_timeout',$1,true)", fmt.Sprintf("%dms", min(ms, int64(2147483647)))); err != nil {
			return false, err
		}
	}
	var team, id uuid.UUID
	var origin string
	var count int64
	err = tx.QueryRowContext(ctx, `SELECT team_id,deletion_id,origin,space_count FROM private_cleanup_inventory
          WHERE completed_at IS NULL ORDER BY team_id LIMIT 1 FOR UPDATE`).Scan(&team, &id, &origin, &count)
	if errors.Is(err, sql.ErrNoRows) {
		return true, verifyCleanupProgress(ctx, tx, true)
	}
	if err != nil {
		return false, err
	}
	l.b.event.at("purge_deleted_team", "private_cleanup_inventory")
	if l.purge == nil {
		return false, refused("private_cleanup_inventory", "pending deletion requires the composed offline installer")
	}
	if _, err = tx.ExecContext(ctx, `SELECT set_config('app.current_team_id',$1,true),
       set_config('app.team_deletion_id',$2,true),set_config('app.offline_cleanup_xid',pg_current_xact_id()::text,true)`,
		team.String(), id.String()); err != nil {
		return false, err
	}
	if err = l.purge(ctx, tx, team, id, origin); err != nil {
		if log := l.b.event.logger; log != nil {
			log.Error("private_cleanup_failed", "migration_execution_id", l.b.event.execution, "team_id", team.String(), "space_count", count, "stage", "purge_deleted_team", "recovery_action", "verify original deletion and copy holds before resuming", "database_detail_omitted", true)
		}
		return false, err
	}
	l.b.event.at("record_cleanup_receipt", "private_cleanup_inventory")
	res, err := tx.ExecContext(ctx, `UPDATE private_cleanup_inventory SET completed_at=clock_timestamp(),
       completed_xid=pg_current_xact_id() WHERE team_id=$1 AND deletion_id=$2 AND completed_at IS NULL`, team, id)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false, refused("private_cleanup_inventory", "completion fence changed")
	}
	if err = verifyCleanupProgress(ctx, tx, false); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		l.b.event.outcome = "unknown"
		return false, err
	}
	return false, nil
}
