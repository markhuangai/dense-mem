package postgres

import (
	"fmt"

	"github.com/google/uuid"
	"github.com/lib/pq"
	access "github.com/markhuangai/dense-mem/internal/access/contract"
	"gorm.io/gorm"
)

// A team delete is local. Never create a peer receipt, sign a privacy decision,
// or advance an already prepared operation. Retain per-space identities for
// future independently approved peer requests, even after all payloads are gone.
func inventoryLocalTransferCopies(tx *gorm.DB, team uuid.UUID) error {
	if err := validateTransferPrivacyStorageTx(tx); err != nil {
		return err
	}
	// Feedback and diagnostics can expire after the snapshot. Their
	// immutable mapping remains authoritative even after the row is gone.
	// The outcome sections have the same recall key as their feedback.
	if err := tx.Exec(`CREATE TEMP TABLE local_purge_copies ON COMMIT DROP AS
 WITH mapped AS (
 SELECT m.destination_space_id AS space_id, section.name,
 dense_mem_transfer_copy_key(section.name,m.destination_key) AS key_hash
 FROM private_memory_migration_records m
 LEFT JOIN archive_rows a ON a.record_id=m.record_id
 LEFT JOIN archive_rows parent ON a.disposition='child' AND parent.unit=a.unit
  AND parent.destination=a.destination AND parent.relation_name='evidence_conflict_cases'
 CROSS JOIN LATERAL unnest(CASE WHEN m.source_table='recall_feedback_events'
 THEN ARRAY['recall_feedback_events','recall_outcomes','recall_rerank_outcomes']
 ELSE ARRAY[m.source_table] END) section(name)
 WHERE m.team_id=$1 AND m.completed AND (
 (m.sealed AND coalesce(parent.disposition,a.disposition) IS DISTINCT FROM 'human')
 OR (m.supporting_copy AND EXISTS(SELECT FROM deletion_writers w WHERE NOT w.human AND w.member=ANY(m.original_membership_ids))))
 ), copies AS (
 SELECT c.*,j.body#>'{review,inventory,categories}'->c.section->>'name' AS relation_name
 FROM team_transfer_record_copies c JOIN team_transfer_jobs j ON c.job_id=j.id
 WHERE j.team_id=$1 AND c.state<>'disposed')
 SELECT c.job_id,c.copy_id,c.space_id FROM copies c
 WHERE c.space_id IS NULL OR c.relation_name='private_memory_legal_holds'
 OR EXISTS (SELECT FROM retiring_spaces r WHERE r.space_id=c.space_id)
 OR EXISTS (SELECT FROM mapped m WHERE m.space_id=c.space_id AND m.name=c.relation_name AND m.key_hash=c.current_key_hash)
 OR EXISTS (SELECT FROM private_memory_purge_rows p WHERE dense_mem_transfer_copy_key(p.table_name,p.row_key)=c.current_key_hash)`, team).Error; err != nil {
		return err
	}
	var unresolved bool
	if err := tx.Raw(`SELECT EXISTS(SELECT FROM team_transfer_record_copies c JOIN team_transfer_jobs j ON j.id=c.job_id
 WHERE j.team_id=? AND c.state<>'disposed' AND (
 (j.body#>'{review,inventory,categories}'->c.section->>'name') IS NULL
 OR (c.space_id IS NOT NULL AND NOT EXISTS(SELECT FROM memory_spaces s WHERE s.id=c.space_id AND s.team_id=j.team_id))))`, team).Row().Scan(&unresolved); err != nil {
		return err
	}
	if unresolved {
		return ErrPrivateMemoryManifest
	}
	if err := tx.Exec("CREATE UNIQUE INDEX ON local_purge_copies(job_id,copy_id)").Error; err != nil {
		return err
	}
	return checkDeletionOverlap(tx, team)
}

func purgeLocalTransferCopies(tx *gorm.DB, team uuid.UUID) error {
	for _, name := range []string{"team_transfer_fragments", "team_transfer_validated_rows", "team_transfer_rebuild_documents", "team_transfer_rebuild_history"} {
		table := pq.QuoteIdentifier(name)
		if err := tx.Exec("DELETE FROM " + table + " c USING local_purge_copies p WHERE c.job_id=p.job_id AND c.copy_id=p.copy_id").Error; err != nil {
			return fmt.Errorf("remove %s: %w", name, err)
		}
		var retained bool
		if err := tx.Raw("SELECT EXISTS(SELECT FROM " + table + " JOIN local_purge_copies USING(job_id,copy_id))").Row().Scan(&retained); err != nil {
			return err
		}
		if retained {
			return ErrPrivateMemoryManifest
		}
	}
	if err := tx.Exec(`UPDATE team_transfer_record_copies c SET state='disposed' FROM local_purge_copies p
    WHERE c.job_id=p.job_id AND c.copy_id=p.copy_id`).Error; err != nil {
		return err
	}
	if err := tx.Exec(`UPDATE team_transfer_copies c SET state='disposed',privacy_version=privacy_version+1,
    disposal_receipt='local-deletion:'||d.deletion_id::text
    FROM team_deletions d JOIN retiring_spaces r USING(team_id)
    WHERE c.team_id=d.team_id AND d.team_id=$1 AND c.space_id=r.space_id AND c.state<>'disposed'`, team).Error; err != nil {
		return err
	}
	// Mutable reviews cannot approve a stale inventory. In particular discard
	// an obsolete local claim ID so later approval can follow the copy-only path.
	for _, table := range []string{"team_transfer_privacy_targets", "team_transfer_privacy_hold_spaces"} {
		if err := tx.Exec("DELETE FROM " + pq.QuoteIdentifier(table) + " WHERE operation_id IN (SELECT id FROM changed_reviews)").Error; err != nil {
			return err
		}
	}
	if err := tx.Exec(`UPDATE team_transfer_privacy_operations p SET phase='approval_required',revision=revision+1,
   worker_id='',lease_until=NULL,fence=fence+1,updated_at=now(),
   local_operation_id=CASE WHEN r.retired THEN NULL ELSE p.local_operation_id END,
   body=(CASE WHEN r.retired THEN p.body #- '{scope,local_operation_id}' ELSE p.body END)
     - ARRAY['local_inventory','peer_inventory','local_approved','peer_approved','version',
     'peer_page_cursor','peer_page_done','peer_has_copies','peer_needs_inventory','claim_fence','claim_authorized_until']
   FROM changed_reviews r WHERE p.id=r.id`).Error; err != nil {
		return err
	}
	return validateTransferPrivacyStorageTx(tx)
}

// Provisioning and ongoing handoffs gate the whole team. A copy hold gates
// only the local data in that review, including a space-less staged record.
func checkDeletionOverlap(tx *gorm.DB, team uuid.UUID) error {
	if err := tx.Exec(`CREATE TEMP TABLE changed_spaces ON COMMIT DROP AS
 SELECT space_id FROM retiring_spaces WHERE team_id=?
 UNION SELECT space_id FROM private_memory_purge_rows
 UNION SELECT space_id FROM local_purge_copies WHERE space_id IS NOT NULL`, team).Error; err != nil {
		return err
	}
	if err := tx.Exec(`CREATE TEMP TABLE changed_reviews ON COMMIT DROP AS
 SELECT p.id,p.local_operation_id,r.space_id IS NOT NULL AS retired,
 coalesce((p.body->>'local_copy_hold')::boolean,false) held,
 (p.phase IN ('prepared','purging','pending_peer') OR coalesce((p.body->>'local_approved')::boolean,false)
  OR coalesce(p.body->>'peer_prepared','')<>'' OR coalesce(p.body->>'local_prepared','')<>'') frozen
 FROM team_transfer_privacy_operations p JOIN team_transfer_jobs j ON j.id=p.job_id
 LEFT JOIN retiring_spaces r ON r.team_id=j.team_id AND r.space_id=p.space_id
 WHERE j.team_id=? AND p.phase<>'completed' AND (
 p.space_id IN (SELECT space_id FROM changed_spaces)
 OR (p.kind='staging_disposal' AND EXISTS(SELECT FROM local_purge_copies c WHERE c.job_id=p.job_id))
 OR EXISTS(SELECT FROM team_transfer_privacy_hold_spaces h JOIN changed_spaces s USING(space_id) WHERE h.operation_id=p.id)
 OR EXISTS(SELECT FROM team_transfer_privacy_targets t JOIN local_purge_copies c ON c.job_id=p.job_id AND c.copy_id=t.key_hash
  WHERE t.operation_id=p.id AND t.origin='local' AND t.kind='copy'))`, team).Error; err != nil {
		return err
	}
	var held, frozen bool
	if err := tx.Raw(`SELECT EXISTS(SELECT FROM changed_reviews WHERE held) OR EXISTS(
 SELECT FROM team_transfer_copies c JOIN changed_spaces s USING(space_id)
 WHERE c.team_id=? AND (c.local_hold OR c.state='held')),EXISTS(SELECT FROM changed_reviews WHERE frozen)`, team).Row().Scan(&held, &frozen); err != nil {
		return err
	}
	if held {
		return access.ErrTeamCopyHeld
	}
	if frozen {
		return access.ErrTeamTransferBusy
	}
	return nil
}
