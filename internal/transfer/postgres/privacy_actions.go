package postgres

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"gorm.io/gorm"
)

var _ transfer.PrivacyRepository = (*store)(nil)

func (r *store) privacyTx(ctx context.Context, id uuid.UUID, claim *transfer.PrivacyRecord, action func(*gorm.DB, *transfer.PrivacyRecord) error) error {
	if r.privacyOwner == nil {
		return transfer.ErrBlocked
	}
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		initial, err := privacyRecordTx(tx, id, false)
		if err != nil {
			return err
		}
		if err := r.privacyOwner.LockTransferPrivacyTx(ctx, tx, initial.Scope); err != nil {
			return err
		}
		record, err := scanPrivacy(tx.Raw(privacySelect+" WHERE id=? FOR KEY SHARE", id).Row())
		if err != nil {
			return err
		}
		if claim != nil {
			var live bool
			if err := tx.Raw(`SELECT worker_id=? AND fence=? AND lease_until>clock_timestamp() FROM team_transfer_privacy_operations WHERE id=?`, claim.WorkerID, claim.Fence, id).Row().Scan(&live); err != nil {
				return err
			}
			if !live {
				return transfer.ErrLeaseLost
			}
		}
		if err := action(tx, record); err != nil {
			return err
		}
		if claim != nil {
			var live bool
			if err := tx.Raw(`SELECT worker_id=? AND fence=? AND lease_until>clock_timestamp() FROM team_transfer_privacy_operations WHERE id=?`, claim.WorkerID, claim.Fence, id).Row().Scan(&live); err != nil {
				return err
			}
			if !live {
				return transfer.ErrLeaseLost
			}
		}
		return nil
	}))
}

func resetPrivacyApproval(record *transfer.PrivacyRecord) {
	record.LocalApproved = false
	record.PeerApproved = false
	record.LocalPrepared = ""
	record.PeerPrepared = ""
	record.Version = ""
	record.ClaimFence = 0
	record.ClaimAuthorizedUntil = nil
	record.Phase = "approval_required"
}

func (r *store) inspectPrivacyTx(ctx context.Context, tx *gorm.DB, record *transfer.PrivacyRecord) error {
	if record.LocalPrepared != "" || record.Decision != "" || record.LocalPurged || record.Phase == "completed" {
		return nil
	}
	inventory, err := r.privacyOwner.InspectTransferPrivacyTx(ctx, tx, record.Scope)
	if err != nil {
		return err
	}
	if record.LocalInventory == nil || record.LocalInventory.Fingerprint != inventory.Fingerprint {
		resetPrivacyApproval(record)
	}
	record.LocalInventory = inventory
	if inventory.Held || record.PeerInventory != nil && record.PeerInventory.Held {
		record.Phase = "held"
	}
	return savePrivacyTx(tx, record)
}

func (r *store) InspectPrivacy(ctx context.Context, id uuid.UUID) (*transfer.PrivacyRecord, error) {
	var result *transfer.PrivacyRecord
	err := r.privacyTx(ctx, id, nil, func(tx *gorm.DB, record *transfer.PrivacyRecord) error {
		if err := r.inspectPrivacyTx(ctx, tx, record); err != nil {
			return err
		}
		result = record
		return nil
	})
	return result, err
}

func (r *store) ApprovePrivacyRecord(ctx context.Context, actor transfer.Actor, id uuid.UUID, version string) (*transfer.PrivacyRecord, error) {
	var result *transfer.PrivacyRecord
	err := r.privacyTx(ctx, id, nil, func(tx *gorm.DB, record *transfer.PrivacyRecord) error {
		if err := r.inspectPrivacyTx(ctx, tx, record); err != nil {
			return err
		}
		if err := transfer.ValidatePrivacyApproval(actor, *record, version); err != nil {
			return err
		}
		record.LocalActor = actor
		record.LocalApproved = true
		record.LastReason = ""
		if record.Decision == "" && record.LocalPrepared == "" {
			record.Version = version
			record.Phase = "checking_holds"
		}
		if err := savePrivacyTx(tx, record); err != nil {
			return err
		}
		if record.Scope.Kind == privacycontract.TransferErasure && record.Decision == "" {
			original := record.LocalInventory.Fingerprint
			operation, err := r.privacyOwner.QueueTransferPrivacyTx(ctx, tx, record.Scope)
			if err != nil {
				return err
			}
			record, err = privacyRecordTx(tx, id, false)
			if err != nil {
				return err
			}
			record.Scope.LocalOperationID = operation
			inventory, err := r.privacyOwner.InspectTransferPrivacyTx(ctx, tx, record.Scope)
			if err != nil {
				return err
			}
			if inventory.Fingerprint != original {
				return transfer.ErrStale
			}
			record.LocalInventory = inventory
			if err := savePrivacyTx(tx, record); err != nil {
				return err
			}
		}
		result = record
		return auditPrivacyTx(ctx, tx, "transfer_privacy_approved", *record)
	})
	return result, err
}

func (r *store) SetPrivacyCopyHold(ctx context.Context, actor transfer.Actor, id uuid.UUID, place bool, version string) (*transfer.PrivacyRecord, error) {
	var result *transfer.PrivacyRecord
	err := r.privacyTx(ctx, id, nil, func(tx *gorm.DB, record *transfer.PrivacyRecord) error {
		if record.LocalPrepared != "" || record.Decision != "" || record.LocalPurged || record.Phase == "completed" {
			return transfer.ErrConflict
		}
		if err := r.inspectPrivacyTx(ctx, tx, record); err != nil {
			return err
		}
		expected, err := transfer.PrivacyReviewVersion(actor, *record)
		if err != nil {
			return err
		}
		if version == "" || version != expected {
			return transfer.ErrStale
		}
		var frozen bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM team_transfer_privacy_operations other
			JOIN team_transfer_privacy_targets target ON target.operation_id=other.id AND target.origin='local' AND target.kind='copy'
			JOIN team_transfer_privacy_targets selected ON selected.operation_id=? AND selected.origin='local' AND selected.kind='copy' AND selected.key_hash=target.key_hash
			WHERE other.job_id=? AND other.phase IN ('prepared','purging','pending_peer'))`, id, record.Scope.JobID).Row().Scan(&frozen); err != nil {
			return err
		}
		if frozen {
			return transfer.ErrConflict
		}
		record.LocalCopyHold = place
		if err := tx.Exec(`UPDATE team_transfer_copies copy SET local_hold=?,privacy_version=privacy_version+1
			WHERE copy.job_id=? AND copy.state<>'disposed' AND copy.space_id IN (
				SELECT space_id FROM team_transfer_privacy_targets WHERE operation_id=? AND origin='local' AND kind='copy')`, place, record.Scope.JobID, id).Error; err != nil {
			return err
		}
		resetPrivacyApproval(record)
		if err := savePrivacyTx(tx, record); err != nil {
			return err
		}
		if err := r.inspectPrivacyTx(ctx, tx, record); err != nil {
			return err
		}
		result = record
		return auditPrivacyTx(ctx, tx, "transfer_privacy_copy_hold_changed", *record)
	})
	return result, err
}

func (r *store) RenewPrivacy(ctx context.Context, claim transfer.PrivacyRecord, lease time.Duration) error {
	if lease <= 0 || lease > 5*time.Minute {
		return transfer.ErrInvalid
	}
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('lock_timeout','5s',true)").Error; err != nil {
			return err
		}
		updated := tx.Exec(`UPDATE team_transfer_privacy_operations SET lease_until=clock_timestamp()+?::interval
			WHERE id=? AND worker_id=? AND fence=? AND lease_until>clock_timestamp()`, lease.String(), claim.Scope.ID, claim.WorkerID, claim.Fence)
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return transfer.ErrLeaseLost
		}
		return nil
	}))
}

func (r *store) ReceivePrivacyState(ctx context.Context, job transfer.Job, state transfer.PrivacyPeerState) (*transfer.PrivacyRecord, error) {
	scope := state.Scope
	if scope.ID == uuid.Nil || scope.JobID != job.ID || scope.TeamID != job.Review.Inventory.TeamID || scope.LocalOperationID != nil || !privacyHash(scope.RequestHash) ||
		(scope.Kind != privacycontract.TransferErasure && scope.Kind != privacycontract.TransferStagingDisposal) {
		return nil, transfer.ErrDenied
	}
	if scope.Kind == privacycontract.TransferStagingDisposal && (scope.SpaceID != nil || scope.OwnerMembershipID != nil || scope.Generation != 0 || scope.RetireSpace || scope.TargetCredentialID != nil || scope.LegacySourceSpaceID != nil) {
		return nil, transfer.ErrDenied
	}
	if scope.Kind == privacycontract.TransferErasure && (scope.SpaceID == nil || *scope.SpaceID == uuid.Nil || scope.Generation < 1 || scope.RetireSpace && (scope.TargetCredentialID != nil && *scope.TargetCredentialID == uuid.Nil || scope.OwnerMembershipID == nil || *scope.OwnerMembershipID == uuid.Nil)) {
		return nil, transfer.ErrDenied
	}
	if state.CopyAfter != "" && !privacyHash(state.CopyAfter) || state.CopyInventory != "" && !privacyHash(state.CopyInventory) || state.CopyDone && state.CopyInventory == "" {
		return nil, transfer.ErrIntegrity
	}
	if state.Inventory != nil {
		inventory := state.Inventory
		if inventory.LocalOperationID != nil || inventory.CanonicalRows < 0 || inventory.Copies < 0 || inventory.Copies > 500000 ||
			inventory.HoldSpaces < 0 || inventory.Generation < 0 || !privacyHash(inventory.CopyFingerprint) || !privacyHash(inventory.CanonicalFingerprint) || !privacyHash(inventory.HoldFingerprint) ||
			inventory.Fingerprint != privacycontract.TransferPrivacyInventoryFingerprint(scope, *inventory) {
			return nil, transfer.ErrIntegrity
		}
	}
	if r.privacyOwner == nil {
		return nil, transfer.ErrBlocked
	}
	var stagedIdentity *transfer.PrivateIdentity
	if scope.Kind == privacycontract.TransferErasure && job.Direction == "destination" && !job.Activated && job.Phase == transfer.Aborted {
		var err error
		stagedIdentity, err = r.Identity(ctx)
		if err != nil {
			return nil, err
		}
	}
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := r.privacyOwner.LockTransferPrivacyTx(ctx, tx, scope); err != nil {
			return err
		}
		record, err := privacyRecordTx(tx, scope.ID, false)
		if errors.Is(err, sql.ErrNoRows) {
			if job.Direction == "source" && scope.Kind == privacycontract.TransferErasure && job.Phase != transfer.Released && job.Phase != transfer.Completed {
				return transfer.ErrDenied
			}
			if scope.Kind == privacycontract.TransferStagingDisposal && job.Phase != transfer.Aborted && job.Phase != transfer.Completed {
				return transfer.ErrDenied
			}
			if scope.Kind == privacycontract.TransferErasure {
				if scope.SpaceID == nil {
					return transfer.ErrDenied
				}
				if stagedIdentity != nil {
					fields, err := stagedSourceFieldsTx(tx, stagedIdentity, job.ID, "memory_spaces", *scope.SpaceID)
					if err != nil || string(fields["migration_archive"]) != "false" {
						return transfer.ErrDenied
					}
				} else {
					var valid bool
					if err := tx.Raw(`SELECT EXISTS(SELECT FROM memory_spaces WHERE team_id=$1 AND id=$2 AND NOT migration_archive AND owner_membership_id=$3)
   OR EXISTS(SELECT FROM retired_memory_spaces WHERE team_id=$1 AND space_id=$2 AND NOT migration_archive AND owner_membership_id=$3)`,
						scope.TeamID, *scope.SpaceID, scope.OwnerMembershipID).Row().Scan(&valid); err != nil {
						return err
					}
					if !valid {
						return transfer.ErrDenied
					}
				}
				// The team privacy lock serializes admission across peer requests and local erasure creation.
				var pending bool
				if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM team_transfer_privacy_operations
					WHERE job_id=? AND space_id=? AND kind='erasure' AND phase<>'completed')`,
					job.ID, *scope.SpaceID).Row().Scan(&pending); err != nil {
					return err
				}
				if pending {
					return transfer.ErrConflict
				}
				var covered bool
				if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM team_transfer_copies WHERE job_id=? AND space_id=?
					AND owner_membership_id IS NOT DISTINCT FROM ?::uuid
    AND (state<>'disposed' OR (team_id=? AND disposal_receipt LIKE 'local-deletion:%')))`, job.ID, *scope.SpaceID, scope.OwnerMembershipID, job.Review.Inventory.TeamID).Row().Scan(&covered); err != nil {
					return err
				}
				if !covered && !(job.Direction == "destination" && !job.Activated && job.Phase == transfer.Aborted) {
					return transfer.ErrDenied
				}
			}
			record = &transfer.PrivacyRecord{Scope: scope, Phase: "approval_required"}
			encoded, err := json.Marshal(record)
			if err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO team_transfer_privacy_operations(id,job_id,kind,owner_membership_id,space_id,generation,request_hash,phase,body)
				VALUES(?,?,?,?,?,?,?,'approval_required',?::jsonb)`, scope.ID, job.ID, scope.Kind, scope.OwnerMembershipID, scope.SpaceID, scope.Generation, scope.RequestHash, string(encoded)).Error; err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		localScope, err := transfer.PrivacyScopeFingerprint(record.Scope)
		if err != nil {
			return err
		}
		peerScope, err := transfer.PrivacyScopeFingerprint(scope)
		if err != nil {
			return err
		}
		if localScope != peerScope {
			if record.LocalPrepared != "" || record.Decision != "" || record.LocalPurged {
				return transfer.ErrConflict
			}
			original, next := record.Scope, scope
			original.LocalOperationID = nil
			next.LocalOperationID = nil
			original.RequestHash = ""
			next.RequestHash = ""
			if !original.RetireSpace && next.RetireSpace {
				original.RetireSpace = true
				original.TargetCredentialID = next.TargetCredentialID
			}
			originalRaw, _ := json.Marshal(original)
			nextRaw, _ := json.Marshal(next)
			if string(originalRaw) != string(nextRaw) {
				return transfer.ErrConflict
			}
			scope.LocalOperationID = record.Scope.LocalOperationID
			record.Scope = scope
			resetPrivacyApproval(record)
			record.PeerPageDone = false
			record.PeerPageCursor = ""
			if err := tx.Exec("UPDATE team_transfer_privacy_operations SET request_hash=? WHERE id=?", scope.RequestHash, scope.ID).Error; err != nil {
				return err
			}
			if err := tx.Exec("DELETE FROM team_transfer_privacy_targets WHERE operation_id=? AND origin='peer'", scope.ID).Error; err != nil {
				return err
			}
		}
		changed := record.PeerInventory == nil && state.Inventory != nil || record.PeerInventory != nil && (state.Inventory == nil || record.PeerInventory.Fingerprint != state.Inventory.Fingerprint)
		if changed {
			if record.LocalPrepared != "" || record.Decision != "" {
				return transfer.ErrStale
			}
			resetPrivacyApproval(record)
			record.PeerPageCursor = ""
			record.PeerPageDone = false
			if err := tx.Exec("DELETE FROM team_transfer_privacy_targets WHERE operation_id=? AND origin='peer'", scope.ID).Error; err != nil {
				return err
			}
		}
		record.PeerInventory = state.Inventory
		record.PeerApproved = state.Approved
		record.PeerNeedsAfter = state.CopyAfter
		record.PeerNeedsInventory = state.CopyInventory
		record.PeerHasCopies = state.CopyDone
		if state.Prepared != "" {
			if !state.Approved || state.Inventory == nil {
				return transfer.ErrDenied
			}
			if err := transfer.ValidatePrivacyPeerPrepared(job, *record, state.Prepared); err != nil {
				return err
			}
			record.PeerPrepared = state.Prepared
		}
		if err := savePrivacyTx(tx, record); err != nil {
			return err
		}
		return r.inspectPrivacyTx(ctx, tx, record)
	})
	if err != nil {
		return nil, storageError(err)
	}
	return r.GetPrivacyRecord(ctx, scope.ID)
}

func (r *store) PrivacyCopyPage(ctx context.Context, id uuid.UUID, fingerprint, after string) (*transfer.PrivacyCopyPage, error) {
	if after != "" && !privacyHash(after) {
		return nil, transfer.ErrInvalid
	}
	result := &transfer.PrivacyCopyPage{ID: id, Fingerprint: fingerprint, After: after, Keys: []string{}}
	err := r.rls.WithSystemReadOnlyRepeatableTx(ctx, r.db, func(tx *gorm.DB) error {
		record, err := privacyRecordTx(tx, id, false)
		if err != nil {
			return err
		}
		if record.LocalInventory == nil || record.LocalInventory.Fingerprint != fingerprint {
			return transfer.ErrStale
		}
		if err := tx.Raw(`SELECT key_hash FROM team_transfer_privacy_targets WHERE operation_id=? AND origin='local' AND kind='copy' AND key_hash>? ORDER BY key_hash LIMIT 257`, id, after).Scan(&result.Keys).Error; err != nil {
			return err
		}
		if len(result.Keys) > 256 {
			result.Keys = result.Keys[:256]
			result.Next = result.Keys[255]
		}
		return nil
	})
	return result, storageError(err)
}

func privacyHash(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 32 && len(value) == 64
}

func (r *store) SavePrivacyCopyPage(ctx context.Context, claim transfer.PrivacyRecord, page transfer.PrivacyCopyPage) error {
	if page.ID != claim.Scope.ID || len(page.Keys) > 256 {
		return transfer.ErrIntegrity
	}
	previous := page.After
	for _, key := range page.Keys {
		if !privacyHash(key) || key <= previous {
			return transfer.ErrIntegrity
		}
		previous = key
	}
	if page.Next != "" && (len(page.Keys) != 256 || page.Next != previous) {
		return transfer.ErrIntegrity
	}
	var lease *transfer.PrivacyRecord
	if claim.WorkerID != "" {
		lease = &claim
	}
	return r.privacyTx(ctx, claim.Scope.ID, lease, func(tx *gorm.DB, record *transfer.PrivacyRecord) error {
		if record.PeerInventory == nil || record.PeerInventory.Fingerprint != page.Fingerprint {
			return transfer.ErrStale
		}
		if record.PeerPageCursor != page.After || record.PeerPageDone {
			for _, key := range page.Keys {
				var exists bool
				if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM team_transfer_privacy_targets WHERE operation_id=? AND origin='peer' AND kind='copy' AND key_hash=?)`, record.Scope.ID, key).Row().Scan(&exists); err != nil {
					return err
				}
				if !exists {
					return transfer.ErrStale
				}
			}
			return nil
		}
		if record.LocalPrepared != "" || record.Decision != "" {
			return transfer.ErrConflict
		}
		for _, key := range page.Keys {
			if err := tx.Exec(`INSERT INTO team_transfer_privacy_targets(operation_id,origin,kind,key_hash)
			VALUES(?,'peer','copy',?) ON CONFLICT DO NOTHING`, record.Scope.ID, key).Error; err != nil {
				return err
			}
		}
		record.PeerPageCursor = page.Next
		if page.Next == "" {
			var count int64
			var fingerprint string
			if err := tx.Raw(`SELECT count(*),encode(sha256(convert_to(COALESCE(string_agg(key_hash,E'\n' ORDER BY key_hash),''),'UTF8')),'hex')
				FROM team_transfer_privacy_targets WHERE operation_id=? AND origin='peer' AND kind='copy'`, record.Scope.ID).Row().Scan(&count, &fingerprint); err != nil {
				return err
			}
			if count != record.PeerInventory.Copies || fingerprint != record.PeerInventory.CopyFingerprint {
				return transfer.ErrIntegrity
			}
			record.PeerPageDone = true
		}
		if err := savePrivacyTx(tx, record); err != nil {
			return err
		}
		return r.inspectPrivacyTx(ctx, tx, record)
	})
}

func samePrivacyInventories(current, expected transfer.PrivacyRecord) bool {
	return current.LocalInventory != nil && current.PeerInventory != nil && expected.LocalInventory != nil && expected.PeerInventory != nil &&
		current.LocalInventory.Fingerprint == expected.LocalInventory.Fingerprint && current.PeerInventory.Fingerprint == expected.PeerInventory.Fingerprint
}

func (r *store) PreparePrivacy(ctx context.Context, claim transfer.PrivacyRecord, proof string) error {
	return r.privacyTx(ctx, claim.Scope.ID, &claim, func(tx *gorm.DB, record *transfer.PrivacyRecord) error {
		if err := r.inspectPrivacyTx(ctx, tx, record); err != nil {
			return err
		}
		if !samePrivacyInventories(*record, claim) || !record.PeerPageDone || !record.LocalApproved || !record.PeerApproved ||
			record.LocalInventory.Held || record.PeerInventory.Held || record.Version != claim.Version {
			return transfer.ErrStale
		}
		if record.LocalPrepared != "" {
			return nil
		}
		if record.Decision != "" {
			return transfer.ErrConflict
		}
		var overlapping bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM team_transfer_privacy_operations other
			JOIN team_transfer_privacy_targets target ON target.operation_id=other.id AND target.origin='local'
			JOIN team_transfer_privacy_targets selected ON selected.operation_id=? AND selected.origin='local' AND selected.kind=target.kind AND selected.key_hash=target.key_hash
			WHERE other.id<>? AND other.job_id=? AND other.phase IN ('prepared','purging','pending_peer'))`, record.Scope.ID, record.Scope.ID, record.Scope.JobID).Row().Scan(&overlapping); err != nil {
			return err
		}
		if overlapping {
			return transfer.ErrConflict
		}
		record.LocalPrepared = proof
		record.Phase = "prepared"
		if err := savePrivacyTx(tx, record); err != nil {
			return err
		}
		return auditPrivacyTx(ctx, tx, "transfer_privacy_prepared", *record)
	})
}

func (r *store) DecidePrivacy(ctx context.Context, claim transfer.PrivacyRecord, proof string) error {
	return r.setPrivacyDecision(ctx, claim, proof, true)
}

func (r *store) AcceptPrivacyDecision(ctx context.Context, claim transfer.PrivacyRecord, proof string) error {
	return r.setPrivacyDecision(ctx, claim, proof, false)
}

func (r *store) setPrivacyDecision(ctx context.Context, expected transfer.PrivacyRecord, proof string, destination bool) error {
	var claim *transfer.PrivacyRecord
	if expected.WorkerID != "" {
		claim = &expected
	}
	return r.privacyTx(ctx, expected.Scope.ID, claim, func(tx *gorm.DB, record *transfer.PrivacyRecord) error {
		job, err := jobTx(tx, record.Scope.JobID, false)
		if err != nil {
			return err
		}
		if (job.Direction == "destination") != destination || !samePrivacyInventories(*record, expected) {
			return transfer.ErrDenied
		}
		if record.Decision != "" {
			if record.Decision != proof {
				return transfer.ErrConflict
			}
			return nil
		}
		if !record.LocalApproved || !record.PeerApproved || record.LocalPrepared == "" || record.PeerPrepared == "" ||
			record.LocalInventory.Held || record.PeerInventory.Held {
			return transfer.ErrBlocked
		}
		if err := transfer.ValidatePrivacyDecision(*job, *record, proof); err != nil {
			return err
		}
		record.Decision = proof
		record.Phase = "purging"
		if err := savePrivacyTx(tx, record); err != nil {
			return err
		}
		return auditPrivacyTx(ctx, tx, "transfer_privacy_purge_decided", *record)
	})
}

func (r *store) GrantPrivacyClaim(ctx context.Context, claim transfer.PrivacyRecord) error {
	return r.privacyTx(ctx, claim.Scope.ID, &claim, func(tx *gorm.DB, record *transfer.PrivacyRecord) error {
		if record.Decision == "" || !record.LocalApproved || record.LocalPurged || record.Phase != "purging" || record.Scope.LocalOperationID == nil ||
			!transfer.SameActor(record.LocalActor, claim.LocalActor) {
			return transfer.ErrDenied
		}
		var nextFence int64
		if err := tx.Raw(`SELECT fence+1 FROM private_memory_erasure_operations WHERE id=? AND (status='queued' OR status='processing' AND lease_until<clock_timestamp())`, *record.Scope.LocalOperationID).Row().Scan(&nextFence); err != nil {
			return err
		}
		var until time.Time
		if err := tx.Raw("SELECT clock_timestamp()+interval '15 seconds'").Row().Scan(&until); err != nil {
			return err
		}
		record.ClaimFence = nextFence
		record.ClaimAuthorizedUntil = &until
		return savePrivacyTx(tx, record)
	})
}

func (r *store) SavePrivacyReceipt(ctx context.Context, expected transfer.PrivacyRecord, proof string, peer bool) error {
	var claim *transfer.PrivacyRecord
	if expected.WorkerID != "" {
		claim = &expected
	}
	return r.privacyTx(ctx, expected.Scope.ID, claim, func(tx *gorm.DB, record *transfer.PrivacyRecord) error {
		job, err := jobTx(tx, record.Scope.JobID, false)
		if err != nil {
			return err
		}
		if record.Decision == "" || record.Decision != expected.Decision {
			return transfer.ErrStale
		}
		if err := transfer.ValidatePrivacyReceipt(*job, *record, proof, peer); err != nil {
			return err
		}
		if peer {
			if record.PeerReceipt != "" && record.PeerReceipt != proof {
				return transfer.ErrConflict
			}
			if record.PeerReceipt == proof {
				return nil
			}
			record.PeerReceipt = proof
			record.PeerPurged = true
		} else {
			if !record.LocalPurged {
				return transfer.ErrBlocked
			}
			if record.LocalReceipt != "" && record.LocalReceipt != proof {
				return transfer.ErrConflict
			}
			if record.LocalReceipt == proof {
				return nil
			}
			record.LocalReceipt = proof
		}
		if record.LocalPurged {
			record.Phase = "pending_peer"
		} else {
			record.Phase = "purging"
		}
		if err := savePrivacyTx(tx, record); err != nil {
			return err
		}
		return auditPrivacyTx(ctx, tx, "transfer_privacy_receipt_recorded", *record)
	})
}

func (r *store) PurgePrivacyStaging(ctx context.Context, claim transfer.PrivacyRecord) error {
	return r.privacyTx(ctx, claim.Scope.ID, &claim, func(tx *gorm.DB, record *transfer.PrivacyRecord) error {
		if record.Decision == "" || record.Scope.LocalOperationID != nil || !record.LocalApproved || !transfer.SameActor(record.LocalActor, claim.LocalActor) {
			return transfer.ErrDenied
		}
		_, err := r.privacyOwner.PurgeTransferPrivacyStagingTx(ctx, tx, record.Scope)
		if err != nil {
			return err
		}
		return nil
	})
}

func (r *store) FinalizePrivacy(ctx context.Context, expected transfer.PrivacyRecord) error {
	var claim *transfer.PrivacyRecord
	if expected.WorkerID != "" {
		claim = &expected
	}
	return r.privacyTx(ctx, expected.Scope.ID, claim, func(tx *gorm.DB, record *transfer.PrivacyRecord) error {
		if record.Phase == "completed" {
			return nil
		}
		if !record.LocalPurged || !record.PeerPurged || record.LocalReceipt == "" || record.PeerReceipt == "" {
			return transfer.ErrBlocked
		}
		if err := r.privacyOwner.FinalizeTransferPrivacyTx(ctx, tx, record.Scope); err != nil {
			return err
		}
		if record.Scope.Kind == privacycontract.TransferStagingDisposal {
			if err := tx.Exec(`UPDATE team_transfer_copies copy SET state='disposed',disposal_receipt=?
				FROM team_transfer_jobs job WHERE copy.job_id=? AND job.id=copy.job_id AND job.phase='aborted'
				AND NOT copy.local_hold AND copy.state<>'held'`, record.LocalReceipt, record.Scope.JobID).Error; err != nil {
				return err
			}
		}
		record.Phase = "completed"
		record.LastReason = ""
		if err := savePrivacyTx(tx, record); err != nil {
			return err
		}
		if err := releaseAbortedDestinationFenceTx(tx, record.Scope.JobID); err != nil {
			return err
		}
		return auditPrivacyTx(ctx, tx, "transfer_privacy_completed", *record)
	})
}

func auditPrivacyTx(ctx context.Context, tx *gorm.DB, event string, record transfer.PrivacyRecord) error {
	return auditTransferTx(ctx, tx, event, transferAuditScope{Actor: record.LocalActor, JobID: record.Scope.JobID, TeamID: record.Scope.TeamID,
		OperationID: record.Scope.ID, Phase: transfer.Phase(record.Phase)})
}
