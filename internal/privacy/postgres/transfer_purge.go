package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	audit "github.com/markhuangai/dense-mem/internal/audit/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"gorm.io/gorm"
)

func transferCanonicalClaimTx(tx *gorm.DB, operation *domain.PrivateMemoryErasureOperation) (*privacycontract.TransferPrivacyScope, error) {
	var id uuid.UUID
	err := tx.Raw(`SELECT id FROM team_transfer_privacy_operations WHERE local_operation_id=?`, operation.ID).Row().Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	scope, _, purged, err := transferPrivacyScopeTx(tx, id)
	if err != nil {
		return nil, err
	}
	var valid bool
	if err := tx.Raw(`SELECT phase='purging' AND local_receipt='' AND
		COALESCE((body->>'claim_fence')::bigint,0)=? AND (body->>'claim_authorized_until')::timestamptz>clock_timestamp()
		FROM team_transfer_privacy_operations WHERE id=?`, operation.Fence, id).Row().Scan(&valid); err != nil {
		return nil, err
	}
	if !valid || purged || scope.TeamID != operation.TeamID || scope.SpaceID == nil || operation.SpaceID == nil || *scope.SpaceID != *operation.SpaceID {
		return nil, ErrPrivateMemoryClaimLost
	}
	if err := tx.Exec(`UPDATE team_transfer_privacy_operations SET body=jsonb_set(body,'{claim_authorized_until}','null'::jsonb),
		revision=revision+1 WHERE id=?`, id).Error; err != nil {
		return nil, err
	}
	if err := tx.Exec(`SELECT set_config('app.transfer_job_id',?,true),set_config('app.transfer_privacy_intent_id',?,true),
		set_config('app.private_memory_requested_space_id',?,true),set_config('app.private_memory_action','execute',true)`, scope.JobID.String(), scope.ID.String(), scope.SpaceID.String()).Error; err != nil {
		return nil, err
	}
	return scope, nil
}

func transferPrivacyScopeTx(tx *gorm.DB, id uuid.UUID) (*privacycontract.TransferPrivacyScope, *privacycontract.TransferPrivacyInventory, bool, error) {
	var scopeJSON, inventoryJSON []byte
	var approved, purged bool
	var phase, decision string
	if err := tx.Raw(`SELECT body->'scope',body->'local_inventory',COALESCE((body->>'local_approved')::boolean,false),
		COALESCE((body->>'local_purged')::boolean,false),phase,COALESCE(body->>'decision','')
		FROM team_transfer_privacy_operations WHERE id=? FOR KEY SHARE`, id).Row().Scan(&scopeJSON, &inventoryJSON, &approved, &purged, &phase, &decision); err != nil {
		return nil, nil, false, err
	}
	var scope privacycontract.TransferPrivacyScope
	var inventory privacycontract.TransferPrivacyInventory
	if json.Unmarshal(scopeJSON, &scope) != nil || json.Unmarshal(inventoryJSON, &inventory) != nil || scope.ID != id || !approved || decision == "" ||
		(phase != "purging" && phase != "pending_peer" && phase != "completed") {
		return nil, nil, false, ErrPrivateMemoryOperationConflict
	}
	return &scope, &inventory, purged, nil
}

func verifyTransferCanonicalTargetsTx(tx *gorm.DB, operation uuid.UUID) error {
	var count int64
	var fingerprint string
	if err := tx.Raw(`SELECT count(*),encode(sha256(convert_to(COALESCE(string_agg(dense_mem_transfer_copy_key(table_name,row_key),E'\n'
		ORDER BY dense_mem_transfer_copy_key(table_name,row_key)),''),'UTF8')),'hex') FROM private_memory_purge_rows`).Row().Scan(&count, &fingerprint); err != nil {
		return err
	}
	var invalid bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM team_transfer_privacy_operations intent WHERE intent.local_operation_id=? AND (
		intent.phase<>'purging' OR COALESCE(intent.body->>'decision','')='' OR COALESCE((intent.body->>'local_purged')::boolean,false)
		OR COALESCE((intent.body->'local_inventory'->>'canonical_rows')::bigint,-1)<>?
		OR COALESCE(intent.body->'local_inventory'->>'canonical_fingerprint','')<>?))`, operation, count, fingerprint).Row().Scan(&invalid); err != nil {
		return err
	}
	if invalid {
		return ErrPrivateMemoryManifest
	}
	return nil
}

func (r *Store) PurgeTransferPrivacyStagingTx(ctx context.Context, tx *gorm.DB, requested privacycontract.TransferPrivacyScope) (*privacycontract.TransferPrivacyPurgeResult, error) {
	scope, inventory, purged, err := transferPrivacyScopeTx(tx, requested.ID)
	if err != nil {
		return nil, err
	}
	if scope.JobID != requested.JobID || scope.TeamID != requested.TeamID {
		return nil, ErrPrivateMemoryManifest
	}
	if purged {
		var encoded []byte
		if err := tx.Raw("SELECT body->'local_result' FROM team_transfer_privacy_operations WHERE id=?", scope.ID).Row().Scan(&encoded); err != nil {
			return nil, err
		}
		var result privacycontract.TransferPrivacyPurgeResult
		if json.Unmarshal(encoded, &result) != nil {
			return nil, ErrPrivateMemoryManifest
		}
		return &result, nil
	}
	if scope.LocalOperationID != nil {
		return nil, ErrPrivateMemoryOperationConflict
	}
	if inventory.CanonicalRows != 0 {
		return nil, ErrPrivateMemoryManifest
	}
	return disposeTransferPrivacyCopiesTx(ctx, tx, *scope, 0)
}

func disposeTransferPrivacyCopiesTx(ctx context.Context, tx *gorm.DB, scope privacycontract.TransferPrivacyScope, canonicalRows int64) (*privacycontract.TransferPrivacyPurgeResult, error) {
	deleted, err := deletedTeamTx(tx, scope.TeamID)
	if err != nil {
		return nil, err
	}
	if deleted {
		var blocked bool
		if err := tx.Raw(`WITH affected AS (
 SELECT space_id FROM team_transfer_privacy_hold_spaces WHERE operation_id=$1
 )
 SELECT EXISTS(SELECT FROM team_transfer_copies c JOIN affected USING(space_id)
 WHERE c.team_id=$2 AND (c.local_hold OR c.state='held'))
 OR EXISTS(SELECT FROM team_transfer_privacy_operations p JOIN team_transfer_jobs j ON j.id=p.job_id
 WHERE j.team_id=$2 AND p.id<>$1 AND p.phase<>'completed'
 AND (coalesce((p.body->>'local_copy_hold')::boolean,false) OR p.phase IN ('prepared','purging','pending_peer'))
 AND (p.space_id IN (SELECT space_id FROM affected)
 OR EXISTS(SELECT FROM team_transfer_privacy_hold_spaces h JOIN affected USING(space_id) WHERE h.operation_id=p.id)
 OR (p.job_id=$3 AND p.kind='staging_disposal' AND EXISTS(SELECT FROM team_transfer_privacy_targets WHERE operation_id=$1 AND origin='local' AND kind='copy'))))`, scope.ID, scope.TeamID, scope.JobID).Row().Scan(&blocked); err != nil {
			return nil, err
		}
		if blocked {
			return nil, ErrPrivateMemoryOperationConflict
		}
	}
	if err := ensureTransferHoldSetClearTx(tx, scope.ID, scope.JobID); err != nil {
		return nil, err
	}
	if err := tx.Exec(`SELECT set_config('app.transfer_job_id',?,true),set_config('app.transfer_privacy_intent_id',?,true),
		set_config('app.private_memory_action','execute',true)`, scope.JobID.String(), scope.ID.String()).Error; err != nil {
		return nil, err
	}
	result := &privacycontract.TransferPrivacyPurgeResult{CanonicalRows: canonicalRows}
	for _, entry := range []struct {
		Table string
		Count *int64
	}{
		{"team_transfer_fragments", &result.Fragments}, {"team_transfer_rebuild_documents", &result.RebuildDocuments},
	} {
		deleted := tx.Exec(`DELETE FROM `+entry.Table+` copy USING team_transfer_privacy_targets target
			WHERE target.operation_id=? AND target.origin='local' AND target.kind='copy' AND copy.job_id=? AND copy.copy_id=target.key_hash`, scope.ID, scope.JobID)
		if deleted.Error != nil {
			return nil, deleted.Error
		}
		*entry.Count = deleted.RowsAffected
		var remaining bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM `+entry.Table+` copy JOIN team_transfer_privacy_targets target
			ON target.operation_id=? AND target.origin='local' AND target.kind='copy' AND target.key_hash=copy.copy_id WHERE copy.job_id=?)`, scope.ID, scope.JobID).Row().Scan(&remaining); err != nil {
			return nil, err
		}
		if remaining {
			return nil, ErrPrivateMemoryManifest
		}
	}
	{
		deleted := tx.Exec(`DELETE FROM team_transfer_rebuild_history copy USING team_transfer_privacy_targets target
			WHERE target.operation_id=? AND target.origin='local' AND target.kind='copy' AND copy.job_id=? AND copy.copy_id=target.key_hash`, scope.ID, scope.JobID)
		if deleted.Error != nil {
			return nil, deleted.Error
		}
		result.RebuildDocuments += deleted.RowsAffected
		var remaining bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM team_transfer_rebuild_history copy JOIN team_transfer_privacy_targets target
			ON target.operation_id=? AND target.origin='local' AND target.kind='copy' AND target.key_hash=copy.copy_id WHERE copy.job_id=?)`, scope.ID, scope.JobID).Row().Scan(&remaining); err != nil {
			return nil, err
		}
		if remaining {
			return nil, ErrPrivateMemoryManifest
		}
	}
	if err := tx.Exec(`DELETE FROM team_transfer_validated_rows copy USING team_transfer_privacy_targets target
		WHERE target.operation_id=? AND target.origin='local' AND target.kind='copy' AND copy.job_id=? AND copy.copy_id=target.key_hash`, scope.ID, scope.JobID).Error; err != nil {
		return nil, err
	}
	if err := tx.Exec(`UPDATE team_transfer_record_copies copy SET state='disposed' FROM team_transfer_privacy_targets target
		WHERE target.operation_id=? AND target.origin='local' AND target.kind='copy' AND copy.job_id=? AND copy.copy_id=target.key_hash
		AND (?='erasure' OR EXISTS(SELECT 1 FROM team_transfer_jobs job WHERE job.id=copy.job_id AND job.phase='aborted'))`, scope.ID, scope.JobID, scope.Kind).Error; err != nil {
		return nil, err
	}
	if scope.SpaceID != nil && scope.Kind == privacycontract.TransferErasure {
		if err := tx.Exec(`UPDATE team_transfer_copies SET state='disposed' WHERE job_id=? AND space_id=?`, scope.JobID, *scope.SpaceID).Error; err != nil {
			return nil, err
		}
	}
	result.Verification = privacycontract.Hash("dense-mem.transfer-copy-purged.v1", scope.ID.String(), scope.JobID.String(), fmt.Sprint(result.CanonicalRows, result.Fragments, result.RebuildDocuments))
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	updated := tx.Exec(`UPDATE team_transfer_privacy_operations SET body=jsonb_set(jsonb_set(body,'{local_purged}','true'::jsonb),'{local_result}',?::jsonb),
		phase='pending_peer',revision=revision+1,updated_at=clock_timestamp() WHERE id=? AND phase='purging'`, string(encoded), scope.ID)
	if updated.Error != nil {
		return nil, updated.Error
	}
	if updated.RowsAffected != 1 {
		return nil, ErrPrivateMemoryOperationConflict
	}
	metadata, err := json.Marshal(map[string]any{"job_id": scope.JobID, "privacy_operation_id": scope.ID, "canonical_rows": result.CanonicalRows, "fragments": result.Fragments, "rebuild_documents": result.RebuildDocuments, "phase": "pending_peer"})
	if err != nil {
		return nil, err
	}
	var team *string
	var exists bool
	if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM teams WHERE id=?)", scope.TeamID).Row().Scan(&exists); err != nil {
		return nil, err
	}
	if exists {
		value := scope.TeamID.String()
		team = &value
	}
	if err := storage.InsertAuditEntryTx(ctx, tx, audit.Entry{ID: uuid.NewString(), ProfileID: team, Timestamp: time.Now().UTC(), Operation: "transfer_privacy_local_purged",
		EntityType: "team_transfer_privacy", EntityID: scope.ID.String(), ActorRole: "transfer_worker", CorrelationID: scope.ID.String(), Metadata: metadata}); err != nil {
		return nil, err
	}
	return result, nil
}

func ensureTransferHoldSetClearTx(tx *gorm.DB, intent, job uuid.UUID) error {
	var held bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM team_transfer_copies copy
		JOIN team_transfer_privacy_hold_spaces affected ON affected.space_id=copy.space_id
		WHERE affected.operation_id=? AND copy.job_id=? AND (copy.state='held' OR copy.local_hold))`, intent, job).Row().Scan(&held); err != nil {
		return err
	}
	if !held {
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM team_transfer_privacy_operations other JOIN team_transfer_privacy_targets held ON held.operation_id=other.id
			JOIN team_transfer_privacy_targets selected ON selected.operation_id=? AND selected.origin='local' AND selected.kind='copy' AND selected.key_hash=held.key_hash
			WHERE other.job_id=? AND COALESCE((other.body->>'local_copy_hold')::boolean,false) AND held.origin='local' AND held.kind='copy')`, intent, job).Row().Scan(&held); err != nil {
			return err
		}
	}
	if held {
		return ErrPrivateMemoryOperationConflict
	}
	return nil
}

func (r *Store) FinalizeTransferPrivacyTx(ctx context.Context, tx *gorm.DB, scope privacycontract.TransferPrivacyScope) error {
	var reconciled bool
	if err := tx.Raw(`SELECT local_receipt<>'' AND peer_receipt<>'' AND COALESCE((body->>'local_purged')::boolean,false)
		AND COALESCE((body->>'peer_purged')::boolean,false) FROM team_transfer_privacy_operations WHERE id=? FOR UPDATE`, scope.ID).Row().Scan(&reconciled); err != nil {
		return err
	}
	if !reconciled {
		return ErrPrivateMemoryOperationConflict
	}
	if scope.LocalOperationID == nil {
		return nil
	}
	operation, err := scanPrivateMemoryOperation(tx.Raw(privateMemoryOperationSelect+" WHERE id=? FOR UPDATE", *scope.LocalOperationID).Row())
	if err != nil {
		return err
	}
	if operation.Status == domain.PrivateMemoryErasureCompleted {
		return nil
	}
	if operation.SpaceID == nil || operation.TargetGeneration == nil || scope.SpaceID == nil || *operation.SpaceID != *scope.SpaceID || operation.TeamID != scope.TeamID {
		return ErrPrivateMemoryManifest
	}
	if err := tx.Exec(`SELECT set_config('app.transfer_job_id',?,true),set_config('app.transfer_privacy_intent_id',?,true),
		set_config('app.private_memory_requested_space_id',?,true),set_config('app.private_memory_action','finalize',true)`, scope.JobID.String(), scope.ID.String(), scope.SpaceID.String()).Error; err != nil {
		return err
	}
	retire, err := finishRetirementTx(tx, operation)
	if err != nil {
		return err
	}
	lifecycle := domain.MemorySpaceActive
	if retire {
		lifecycle = domain.MemorySpaceRetired
	}
	space := tx.Exec(`UPDATE memory_spaces SET lifecycle_state=?,private_content_at=NULL,
		sealed_at=CASE WHEN ?='retired' THEN COALESCE(sealed_at,clock_timestamp()) ELSE NULL END,
		retired_at=CASE WHEN ?='retired' THEN clock_timestamp() ELSE NULL END,updated_at=clock_timestamp()
		WHERE id=? AND team_id=? AND generation=? AND lifecycle_state='sealed'`, lifecycle, lifecycle, lifecycle, *operation.SpaceID, scope.TeamID, *operation.TargetGeneration+1)
	if space.Error != nil {
		return space.Error
	}
	if space.RowsAffected != 1 {
		return ErrPrivateMemoryClaimLost
	}
	completed := tx.Exec(`UPDATE private_memory_erasure_operations SET status='completed',worker_id='',lease_until=NULL,next_attempt_at=NULL,
		last_error_code='',completed_at=clock_timestamp(),updated_at=clock_timestamp() WHERE id=? AND status='queued'`, operation.ID)
	if completed.Error != nil {
		return completed.Error
	}
	if completed.RowsAffected != 1 {
		return ErrPrivateMemoryClaimLost
	}
	return nil
}
