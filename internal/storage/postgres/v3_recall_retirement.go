package postgres

import (
	"context"
	"database/sql"
)

const (
	transferGuardName          = "function:dense_mem_transfer_guard()"
	retiredTransferGuardDigest = "b86cbebc1439fab88cfe48c79728beb834dc5df64d308e00b84226b76027098b"
)

// DROP bypasses row triggers. Keep the ordinary ownership and erasure
// checks. An archive is never a valid direct purge target. An authorized
// order sealed for a former peer continues locally after this upgrade.
func checkRecallRetirement(ctx context.Context, tx *sql.Tx) error {
	var reason string
	err := tx.QueryRowContext(ctx, `WITH affected AS (
 SELECT team_id,space_id FROM recall_feedback_events
), lineage AS (
 SELECT DISTINCT a.team_id,l.space_id FROM affected a
 CROSS JOIN LATERAL dense_mem_private_lineage_spaces(a.space_id) l
)
SELECT CASE
 WHEN EXISTS (SELECT FROM recall_feedback_events e LEFT JOIN memory_spaces s
              ON s.id=e.space_id AND s.team_id=e.team_id
              WHERE s.id IS NULL OR e.space_generation IS NULL OR e.space_generation < 1 OR e.space_generation>s.generation)
 THEN 'reconcile unowned Recall records and generation history'
 WHEN EXISTS (SELECT FROM lineage l JOIN private_memory_erasure_operations op USING(team_id,space_id)
              JOIN memory_spaces s ON s.team_id=op.team_id AND s.id=op.space_id
              WHERE op.status <> 'completed' AND NOT s.migration_archive
                AND NOT (s.lifecycle_state='sealed' AND s.generation=op.target_generation+1 AND EXISTS (
                  SELECT FROM team_transfer_privacy_operations p
                  JOIN team_transfer_jobs j ON j.id=p.job_id
                  JOIN private_memory_erasure_operations current_op ON current_op.id=p.local_operation_id
                  WHERE j.team_id=op.team_id AND p.kind='erasure' AND p.space_id=op.space_id
                    AND p.owner_membership_id IS NOT DISTINCT FROM s.owner_membership_id
                    -- The initial request can precede the local inventory. After inspection
                    -- its originating generation can differ from the local sealed target.
                    AND CASE WHEN p.body ? 'local_inventory'
                        THEN p.body#>'{local_inventory,generation}'=to_jsonb(op.target_generation)
                        ELSE p.generation=op.target_generation END
                    AND current_op.team_id=op.team_id
                    AND current_op.space_id=op.space_id AND current_op.target_generation=op.target_generation
                    AND (op.id=current_op.id OR op.status='failed')))
                -- Recovery creates a new operation for the same sealed generation.
                AND NOT (op.status='failed' AND EXISTS (
                  SELECT FROM private_memory_erasure_operations done
                  WHERE done.team_id=op.team_id AND done.space_id=op.space_id
                    AND done.target_generation=op.target_generation AND done.status='completed')))
 THEN 'complete affected erasures before retirement'
 WHEN EXISTS (SELECT FROM oauth_auth_requests WHERE 'feedback:read'=ANY(requested_scopes) AND NOT ('read'=ANY(requested_scopes)))
   OR EXISTS (SELECT FROM oauth_authorization_codes WHERE 'feedback:read'=ANY(scopes) AND NOT ('read'=ANY(scopes)))
   OR EXISTS (SELECT FROM oauth_grants WHERE 'feedback:read'=ANY(scopes) AND NOT ('read'=ANY(scopes)))
 THEN 'reconcile malformed OAuth scopes before retirement'
 ELSE '' END`).Scan(&reason)
	if err != nil {
		return err
	}
	if reason != "" {
		return refused("v3_recall_retirement", reason)
	}
	return nil
}
