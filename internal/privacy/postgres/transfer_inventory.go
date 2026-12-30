package postgres

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	"gorm.io/gorm"
)

func (r *Store) InspectTransferPrivacyTx(ctx context.Context, tx *gorm.DB, scope privacycontract.TransferPrivacyScope) (*privacycontract.TransferPrivacyInventory, error) {
	if scope.ID == uuid.Nil || scope.JobID == uuid.Nil || scope.TeamID == uuid.Nil || (scope.Kind != privacycontract.TransferErasure && scope.Kind != privacycontract.TransferStagingDisposal) {
		return nil, ErrPrivateMemoryManifest
	}
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?::text,573))", scope.TeamID.String()).Error; err != nil {
		return nil, err
	}
	if err := tx.Exec("DELETE FROM team_transfer_privacy_targets WHERE operation_id=? AND origin='local'", scope.ID).Error; err != nil {
		return nil, err
	}
	if err := tx.Exec("DELETE FROM team_transfer_privacy_hold_spaces WHERE operation_id=?", scope.ID).Error; err != nil {
		return nil, err
	}
	result := &privacycontract.TransferPrivacyInventory{Generation: scope.Generation, LocalOperationID: scope.LocalOperationID}
	if scope.Kind == privacycontract.TransferErasure {
		if scope.SpaceID == nil || *scope.SpaceID == uuid.Nil {
			return nil, ErrPrivateMemoryManifest
		}
		space, err := privateMemorySpaceByIDTx(ctx, tx, *scope.SpaceID)
		if err != nil && !errors.Is(err, ErrPrivateMemoryNotFound) {
			return nil, err
		}
		deleted, checkErr := deletedTeamTx(tx, scope.TeamID)
		if checkErr != nil {
			return nil, checkErr
		}
		if deleted && errors.Is(err, ErrPrivateMemoryNotFound) {
			var retired bool
			if e := tx.Raw(`SELECT EXISTS(SELECT FROM retired_memory_spaces r JOIN team_transfer_copies c
 ON c.team_id=r.team_id AND c.space_id=r.space_id AND c.owner_membership_id=r.owner_membership_id
 WHERE r.team_id=? AND r.space_id=? AND r.owner_membership_id=? AND NOT r.migration_archive AND c.job_id=?)`, scope.TeamID, *scope.SpaceID, scope.OwnerMembershipID, scope.JobID).Row().Scan(&retired); e != nil {
				return nil, e
			}
			if !retired {
				return nil, ErrPrivateMemoryManifest
			}
		}
		if err == nil {
			if space.TeamID != scope.TeamID || space.Kind != domain.MemorySpacePrivate || !sameTransferOwner(space.OwnerMembershipID, scope.OwnerMembershipID) {
				return nil, ErrPrivateMemoryNotFound
			}
			if scope.LegacySourceSpaceID != nil {
				var related bool
				legacySpaces := "memory_spaces"
				if deleted {
					legacySpaces = "(SELECT team_id,id FROM memory_spaces UNION ALL SELECT team_id,space_id FROM retired_memory_spaces)"
				}
				if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM `+legacySpaces+` legacy WHERE legacy.id=? AND legacy.team_id=? AND
					(legacy.id=? OR EXISTS(SELECT 1 FROM private_memory_migration_records mapping WHERE mapping.team_id=?
					AND mapping.source_space_id=legacy.id AND mapping.completed AND
					(mapping.destination_space_id=? OR mapping.original_membership_ids @> ARRAY[?::uuid]))))`,
					*scope.LegacySourceSpaceID, scope.TeamID, space.ID, scope.TeamID, space.ID, space.OwnerMembershipID).Row().Scan(&related); err != nil {
					return nil, err
				}
				if !related {
					return nil, ErrPrivateMemoryManifest
				}
			}
			if _, err := lockPrivateMemoryLineageTx(ctx, tx, scope.TeamID, space.ID, scope.LegacySourceSpaceID, r.erasureLockTimeout); err != nil {
				return nil, err
			}
			r.manifestMu.RLock()
			ordered, lineage := append([]string(nil), r.ordered...), r.lineage
			r.manifestMu.RUnlock()
			if len(ordered) == 0 || len(lineage) == 0 {
				return nil, ErrPrivateMemoryManifest
			}
			if _, _, err := preparePrivateMemoryPurgeRowsTx(ctx, tx, space, scope.LegacySourceSpaceID, ordered, lineage); err != nil {
				return nil, err
			}
			if err := tx.Exec(`INSERT INTO team_transfer_privacy_targets(operation_id,origin,kind,key_hash,space_id)
				SELECT ?,'local','canonical',dense_mem_transfer_copy_key(table_name,row_key),space_id FROM private_memory_purge_rows`, scope.ID).Error; err != nil {
				return nil, err
			}
			if err := tx.Exec("DROP TABLE private_memory_purge_rows").Error; err != nil {
				return nil, err
			}
			result.Generation = space.Generation
			if scope.LocalOperationID == nil && space.LifecycleState == domain.MemorySpaceSealed {
				failed, err := failedPrivateMemoryOperationForRecoveryTx(ctx, tx, space)
				if err != nil {
					return nil, err
				}
				if failed.TargetGeneration == nil || !sameTransferOwner(scope.LegacySourceSpaceID, failed.LegacySourceSpaceID) {
					return nil, ErrPrivateMemoryManifest
				}
				result.Generation = *failed.TargetGeneration
			}
			if scope.LocalOperationID != nil {
				operation, err := scanPrivateMemoryOperation(tx.Raw(privateMemoryOperationSelect+" WHERE id=?", *scope.LocalOperationID).Row())
				if err != nil {
					return nil, err
				}
				if operation.SpaceID == nil || *operation.SpaceID != space.ID || operation.TeamID != scope.TeamID || operation.TargetGeneration == nil {
					return nil, ErrPrivateMemoryManifest
				}
				result.Generation = *operation.TargetGeneration
			}
		}
		if err := tx.Exec(`INSERT INTO team_transfer_privacy_hold_spaces(operation_id,space_id) VALUES(?,?) ON CONFLICT DO NOTHING`, scope.ID, *scope.SpaceID).Error; err != nil {
			return nil, err
		}
		if err := tx.Exec(`INSERT INTO team_transfer_privacy_targets(operation_id,origin,kind,key_hash,space_id)
			SELECT ?,'local','copy',copy.copy_id,copy.space_id FROM team_transfer_record_copies copy
			WHERE copy.job_id=? AND copy.state<>'disposed' AND (copy.space_id=? OR EXISTS(
				SELECT 1 FROM team_transfer_privacy_targets target WHERE target.operation_id=? AND
				((target.origin='local' AND target.kind='canonical' AND target.key_hash=copy.current_key_hash)
				OR (NOT ? AND target.origin='peer' AND target.kind='copy' AND target.key_hash=copy.copy_id)))) ON CONFLICT DO NOTHING`, scope.ID, scope.JobID, *scope.SpaceID, scope.ID, deleted).Error; err != nil {
			return nil, err
		}
	} else {
		if err := tx.Exec(`INSERT INTO team_transfer_privacy_targets(operation_id,origin,kind,key_hash,space_id)
			SELECT ?,'local','copy',copy.copy_id,copy.space_id FROM team_transfer_record_copies copy
			WHERE copy.job_id=? AND (EXISTS(SELECT 1 FROM team_transfer_fragments fragment WHERE fragment.job_id=copy.job_id AND fragment.copy_id=copy.copy_id)
			OR EXISTS(SELECT 1 FROM team_transfer_rebuild_documents document WHERE document.job_id=copy.job_id AND document.copy_id=copy.copy_id)
			OR EXISTS(SELECT 1 FROM team_transfer_rebuild_history history WHERE history.job_id=copy.job_id AND history.copy_id=copy.copy_id))`, scope.ID, scope.JobID).Error; err != nil {
			return nil, err
		}
	}
	if err := tx.Exec(`INSERT INTO team_transfer_privacy_hold_spaces(operation_id,space_id)
		SELECT DISTINCT ?::uuid,target.space_id FROM team_transfer_privacy_targets target WHERE target.operation_id=? AND target.origin='local' AND target.space_id IS NOT NULL ON CONFLICT DO NOTHING`, scope.ID, scope.ID).Error; err != nil {
		return nil, err
	}
	if err := tx.Exec(`INSERT INTO team_transfer_privacy_hold_spaces(operation_id,space_id)
		SELECT DISTINCT ?::uuid,lineage.space_id FROM team_transfer_privacy_hold_spaces affected
		JOIN memory_spaces space ON space.id=affected.space_id AND space.team_id=?
		CROSS JOIN LATERAL dense_mem_private_lineage_spaces(space.id) lineage WHERE affected.operation_id=? ON CONFLICT DO NOTHING`, scope.ID, scope.TeamID, scope.ID).Error; err != nil {
		return nil, err
	}
	if err := tx.Exec(`SELECT 1 FROM memory_spaces WHERE id IN (SELECT space_id FROM team_transfer_privacy_hold_spaces WHERE operation_id=?) ORDER BY id FOR UPDATE`, scope.ID).Error; err != nil {
		return nil, err
	}
	if err := tx.Raw(`SELECT count(*),encode(sha256(convert_to(COALESCE(string_agg(key_hash,E'\n' ORDER BY key_hash),''),'UTF8')),'hex')
		FROM team_transfer_privacy_targets WHERE operation_id=? AND origin='local' AND kind='canonical'`, scope.ID).Row().Scan(&result.CanonicalRows, &result.CanonicalFingerprint); err != nil {
		return nil, err
	}
	if err := tx.Raw(`SELECT count(*),encode(sha256(convert_to(COALESCE(string_agg(key_hash,E'\n' ORDER BY key_hash),''),'UTF8')),'hex')
		FROM team_transfer_privacy_targets WHERE operation_id=? AND origin='local' AND kind='copy'`, scope.ID).Row().Scan(&result.Copies, &result.CopyFingerprint); err != nil {
		return nil, err
	}
	if result.Copies > 500000 {
		return nil, ErrPrivateMemoryManifest
	}
	if err := tx.Raw(`SELECT count(*),EXISTS(SELECT 1 FROM team_transfer_copies copy JOIN team_transfer_privacy_hold_spaces held ON held.space_id=copy.space_id
			WHERE held.operation_id=? AND copy.job_id=? AND (copy.state='held' OR copy.local_hold))
		FROM team_transfer_privacy_hold_spaces affected WHERE affected.operation_id=?`, scope.ID, scope.JobID, scope.ID).Row().Scan(&result.HoldSpaces, &result.Held); err != nil {
		return nil, err
	}
	if err := tx.Raw(`SELECT COALESCE((body->>'local_copy_hold')::boolean,false) OR EXISTS(
		SELECT 1 FROM team_transfer_copies copy JOIN team_transfer_privacy_hold_spaces affected USING(space_id)
		WHERE affected.operation_id=? AND copy.job_id=? AND copy.local_hold) OR EXISTS(
		SELECT 1 FROM team_transfer_privacy_operations other JOIN team_transfer_privacy_targets held ON held.operation_id=other.id
		JOIN team_transfer_privacy_targets selected ON selected.operation_id=? AND selected.origin='local' AND selected.kind='copy' AND selected.key_hash=held.key_hash
		WHERE other.job_id=? AND COALESCE((other.body->>'local_copy_hold')::boolean,false) AND held.origin='local' AND held.kind='copy')
		FROM team_transfer_privacy_operations WHERE id=?`, scope.ID, scope.JobID, scope.ID, scope.JobID, scope.ID).Row().Scan(&result.LocalCopyHeld); err != nil {
		return nil, err
	}
	result.Held = result.Held || result.LocalCopyHeld
	if err := tx.Raw(`SELECT encode(sha256(convert_to(COALESCE(string_agg(item,E'\n' ORDER BY item),''),'UTF8')),'hex') FROM (
		SELECT affected.space_id::text||'::' AS item
		FROM team_transfer_privacy_hold_spaces affected WHERE affected.operation_id=?
		UNION ALL SELECT copy.space_id::text||':'||copy.generation::text||':'||copy.privacy_version::text||':'||copy.local_hold::text
		FROM team_transfer_copies copy JOIN team_transfer_privacy_hold_spaces affected USING(space_id) WHERE affected.operation_id=? AND copy.job_id=?) items`, scope.ID, scope.ID, scope.JobID).Row().Scan(&result.HoldFingerprint); err != nil {
		return nil, err
	}
	result.Fingerprint = privacycontract.TransferPrivacyInventoryFingerprint(scope, *result)
	return result, nil
}

func sameTransferOwner(a, b *uuid.UUID) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}
