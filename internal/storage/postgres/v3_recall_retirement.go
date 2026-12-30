package postgres

import (
	"context"
	"database/sql"
)

const (
	transferGuardName          = "function:dense_mem_transfer_guard()"
	retiredTransferGuardDigest = "b86cbebc1439fab88cfe48c79728beb834dc5df64d308e00b84226b76027098b"
)

// DROP does not run the row-level hold and transfer guards. Admission uses
// system mode even on the read-only pass: migration mode cannot see the parent.
// Check jobs independently of row counts because their section numbers refer
// to the old sorted inventory, including sections that happen to be empty.
func checkRecallRetirement(ctx context.Context, tx *sql.Tx) error {
	var reason string
	err := tx.QueryRowContext(ctx, `WITH copies AS (
 SELECT c.job_id,c.copy_id,c.current_key_hash,c.space_id,c.space_generation,c.state,j.team_id,j.phase,
        j.body#>'{review,inventory,categories}'->c.section->>'name' AS relation
 FROM team_transfer_record_copies c LEFT JOIN team_transfer_jobs j ON j.id=c.job_id
 WHERE c.state<>'disposed'
), feedback_copies AS (
 SELECT * FROM copies WHERE relation IN ('recall_feedback_events','recall_outcomes','recall_rerank_outcomes')
), affected AS (
 SELECT team_id,space_id FROM recall_feedback_events
 UNION SELECT team_id,space_id FROM feedback_copies
), lineage AS (
 SELECT DISTINCT a.team_id,l.space_id FROM affected a
 CROSS JOIN LATERAL dense_mem_private_lineage_spaces(a.space_id) l
)
SELECT CASE
 WHEN EXISTS (SELECT FROM team_transfer_jobs WHERE phase NOT IN ('completed','aborted'))
   OR EXISTS (SELECT FROM team_transfer_fences WHERE state IN ('paused','staging'))
   OR EXISTS (SELECT FROM team_transfer_fragments)
   OR EXISTS (SELECT FROM team_transfer_validated_rows)
 THEN 'finish transfer recovery and staging disposal on compatible peers'
 -- Staging depends on section ordinals. Erasures instead bind to
 -- lineage and stable keys, including peer targets before reconciliation.
 WHEN EXISTS (
   SELECT FROM team_transfer_privacy_operations p WHERE p.phase <> 'completed' AND (
     p.kind='staging_disposal'
     OR EXISTS (SELECT FROM lineage WHERE space_id=p.space_id)
     OR EXISTS (SELECT FROM team_transfer_privacy_hold_spaces h JOIN lineage USING(space_id)
                WHERE h.operation_id=p.id)
     OR EXISTS (SELECT FROM team_transfer_privacy_targets t
                JOIN feedback_copies c ON c.job_id=p.job_id AND (
                  (t.kind='copy' AND t.key_hash=c.copy_id)
                  OR (t.kind='canonical' AND t.key_hash=c.current_key_hash))
                WHERE t.operation_id=p.id)))
 THEN 'complete pending staging disposal and affected transfer erasures on both peers'
 WHEN EXISTS (SELECT FROM recall_feedback_events e LEFT JOIN memory_spaces s
              ON s.id=e.space_id AND s.team_id=e.team_id
              WHERE s.id IS NULL OR e.space_generation IS NULL OR e.space_generation < 1 OR e.space_generation>s.generation)
 THEN 'reconcile unowned Recall records and generation history'
 -- Completed snapshots retain every copy ID, even after erasure. Compare
 -- JSON numbers directly so malformed counts cannot be coerced or overflow.
 WHEN EXISTS (
   SELECT FROM team_transfer_jobs j
   CROSS JOIN LATERAL (SELECT j.body#>'{review,inventory,categories}' AS categories) saved
   WHERE j.phase='completed' AND CASE
     WHEN jsonb_typeof(saved.categories) IS DISTINCT FROM 'array' THEN true
     ELSE EXISTS (
       SELECT FROM jsonb_array_elements(saved.categories) WITH ORDINALITY cat(item,ordinal)
       WHERE cat.item->>'name' IN ('recall_feedback_events','recall_outcomes','recall_rerank_outcomes')
         AND cat.item->'rows' IS DISTINCT FROM (
           SELECT to_jsonb(count(*)) FROM team_transfer_record_copies c
           WHERE c.job_id=j.id AND c.section=cat.ordinal-1))
     END)
   OR EXISTS (SELECT FROM copies WHERE COALESCE(relation,'')='')
   OR EXISTS (SELECT FROM feedback_copies c
              WHERE c.phase<>'completed' OR c.state IN ('held','disposal_pending')
                 OR NOT EXISTS (SELECT FROM team_transfer_copies root
                     WHERE root.job_id=c.job_id AND root.team_id=c.team_id AND root.space_id=c.space_id
                       AND root.generation=c.space_generation AND root.state IN ('retained','active'))
                 OR NOT EXISTS (SELECT FROM team_transfer_privacy_operations p
                     WHERE p.job_id=c.job_id AND p.kind='staging_disposal' AND p.phase='completed'
                       AND p.local_receipt<>'' AND p.peer_receipt<>''))
   OR EXISTS (SELECT FROM lineage l JOIN team_transfer_copies c USING(team_id,space_id)
              WHERE c.local_hold OR c.state='held')
 THEN 'reconcile retained or unaccounted Recall copies on both peers'
 -- Private holds retire automatically on this upgrade. Transfer copy
 -- holds above remain independent and continue to block disposal.
 WHEN EXISTS (SELECT FROM lineage l JOIN private_memory_erasure_operations op USING(space_id)
              WHERE op.status <> 'completed'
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
