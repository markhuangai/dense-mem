package postgres

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"

	"gorm.io/gorm"
)

func validateTransferPrivacyStorageTx(tx *gorm.DB) error {
	var present bool
	if err := tx.Raw("SELECT to_regclass('public.team_transfer_fragments') IS NOT NULL").Row().Scan(&present); err != nil {
		return err
	}
	if !present {
		return nil
	}
	var invalid bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM pg_class WHERE oid=ANY(ARRAY[
        'team_transfer_fragments'::regclass,'team_transfer_record_copies'::regclass,
        'team_transfer_copies'::regclass,'team_transfer_privacy_operations'::regclass,
        'team_transfer_privacy_targets'::regclass,'team_transfer_privacy_hold_spaces'::regclass,
        'team_transfer_privacy_peer_polls'::regclass,'team_transfer_rebuild_documents'::regclass,
        'team_transfer_rebuild_history'::regclass,'team_transfer_validated_rows'::regclass,'team_transfer_history'::regclass]) AND (NOT relrowsecurity OR NOT relforcerowsecurity))
        OR EXISTS(SELECT 1 FROM team_transfer_fragments fragment LEFT JOIN team_transfer_record_copies copy
            ON copy.job_id=fragment.job_id AND copy.copy_id=fragment.copy_id
            WHERE copy.copy_id IS NULL OR copy.section<>fragment.section OR copy.space_id IS DISTINCT FROM fragment.space_id
                OR copy.space_generation<>fragment.space_generation OR copy.state='disposed')
        OR EXISTS(SELECT 1 FROM team_transfer_validated_rows row LEFT JOIN team_transfer_record_copies copy USING(job_id,copy_id)
            WHERE copy.copy_id IS NULL OR copy.section<>row.section OR copy.state='disposed')
        OR EXISTS(SELECT 1 FROM team_transfer_rebuild_documents row LEFT JOIN team_transfer_record_copies copy USING(job_id,copy_id)
            WHERE copy.copy_id IS NULL OR copy.space_id IS DISTINCT FROM row.space_id OR copy.space_generation<>row.space_generation OR copy.state='disposed')
        OR EXISTS(SELECT 1 FROM team_transfer_rebuild_history row LEFT JOIN team_transfer_record_copies copy USING(job_id,copy_id)
            WHERE copy.copy_id IS NULL OR copy.space_id IS DISTINCT FROM row.space_id OR copy.space_generation<>row.space_generation OR copy.state='disposed')`).Row().Scan(&invalid); err != nil {
		return err
	}
	if invalid {
		return fmt.Errorf("%w: transfer fragment copy governance", ErrPrivateMemoryManifest)
	}
	return nil
}

func registerTransferErasureTx(tx *gorm.DB, space *domain.MemorySpace, operation *domain.PrivateMemoryErasureOperation, requestHash string) error {
	if operation.TargetGeneration == nil {
		return ErrPrivateMemoryManifest
	}
	var receiving string
	if err := tx.Raw("SELECT COALESCE(current_setting('app.transfer_privacy_intent_id',true),'')").Row().Scan(&receiving); err != nil {
		return err
	}
	if receiving != "" {
		id, err := uuid.Parse(receiving)
		if err != nil {
			return ErrPrivateMemoryManifest
		}
		updated := tx.Exec(`UPDATE team_transfer_privacy_operations intent SET local_operation_id=?,
            body=jsonb_set(intent.body,'{scope,local_operation_id}',to_jsonb(?::uuid)),revision=intent.revision+1,updated_at=clock_timestamp()
            FROM team_transfer_jobs job WHERE intent.id=? AND intent.job_id=job.id AND job.team_id=?
                AND intent.space_id=? AND intent.kind='erasure' AND (intent.local_operation_id IS NULL OR intent.local_operation_id=?)`, operation.ID, operation.ID, id, space.TeamID, space.ID, operation.ID)
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return ErrPrivateMemoryManifest
		}
		return nil
	}
	var jobs []uuid.UUID
	if err := tx.Raw(`SELECT job.id FROM team_transfer_jobs job WHERE job.team_id=?
        AND EXISTS(SELECT 1 FROM team_transfer_copies copy WHERE copy.job_id=job.id AND copy.space_id=? AND copy.state<>'disposed')
        ORDER BY job.id`, space.TeamID, space.ID).Scan(&jobs).Error; err != nil {
		return err
	}
	for _, jobID := range jobs {
		var id uuid.UUID
		var encoded []byte
		err := tx.Raw(`SELECT intent.id,intent.body FROM team_transfer_privacy_operations intent WHERE intent.job_id=? AND intent.kind='erasure'
            AND (intent.local_operation_id=? OR (intent.space_id=? AND intent.generation=? AND intent.phase<>'completed'
                AND EXISTS(SELECT 1 FROM private_memory_erasure_operations previous WHERE previous.id=intent.local_operation_id AND previous.status='failed')))
            ORDER BY (intent.local_operation_id=?) DESC,intent.updated_at DESC LIMIT 1 FOR UPDATE OF intent`, jobID, operation.ID, space.ID, *operation.TargetGeneration, operation.ID).Row().Scan(&id, &encoded)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		body := map[string]any{}
		reset := errors.Is(err, sql.ErrNoRows)
		if err == nil {
			if err := json.Unmarshal(encoded, &body); err != nil {
				return ErrPrivateMemoryManifest
			}
		} else {
			id = uuid.New()
		}
		scope := privacycontract.TransferPrivacyScope{ID: id, JobID: jobID, TeamID: space.TeamID, Kind: privacycontract.TransferErasure, SpaceID: &space.ID,
			OwnerMembershipID: space.OwnerMembershipID, Generation: *operation.TargetGeneration, RetireSpace: operation.RetireSpace,
			TargetCredentialID: operation.TargetCredentialID, LegacySourceSpaceID: operation.LegacySourceSpaceID, LocalOperationID: &operation.ID, RequestHash: requestHash}
		if decision, _ := body["decision"].(string); decision != "" || body["local_prepared"] != nil && body["local_prepared"] != "" {
			body["local_retirement_upgrade"] = operation.RetireSpace
			// Keep the local target kind outside the already approved scope.
			body["local_membership_retirement"] = operation.Action == domain.PrivateMemoryRetireMembership
			previous, err := json.Marshal(body["scope"])
			if err != nil {
				return err
			}
			var original privacycontract.TransferPrivacyScope
			if err := json.Unmarshal(previous, &original); err != nil {
				return ErrPrivateMemoryManifest
			}
			if original.JobID != jobID || original.SpaceID == nil || *original.SpaceID != space.ID || original.Generation != *operation.TargetGeneration ||
				!sameTransferOwner(original.LegacySourceSpaceID, operation.LegacySourceSpaceID) {
				return ErrPrivateMemoryManifest
			}
			original.LocalOperationID = &operation.ID
			body["scope"] = original
		} else {
			previous, err := json.Marshal(body["scope"])
			if err != nil {
				return err
			}
			var previousScope privacycontract.TransferPrivacyScope
			if err := json.Unmarshal(previous, &previousScope); err != nil {
				return ErrPrivateMemoryManifest
			}
			previous, err = json.Marshal(previousScope)
			if err != nil {
				return err
			}
			current, err := json.Marshal(scope)
			if err != nil {
				return err
			}
			if !bytes.Equal(previous, current) {
				reset = true
				body["scope"] = scope
				body["local_approved"] = false
				body["peer_approved"] = false
				body["local_prepared"] = ""
				body["peer_prepared"] = ""
				body["version"] = ""
				body["claim_fence"] = 0
				body["claim_authorized_until"] = nil
			}
		}
		encoded, err = json.Marshal(body)
		if err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO team_transfer_privacy_operations(id,job_id,kind,local_operation_id,owner_membership_id,space_id,generation,request_hash,phase,body)
            VALUES(?,?,'erasure',?,?,?,?,?,'approval_required',?::jsonb)
            ON CONFLICT(id) DO UPDATE SET body=EXCLUDED.body,local_operation_id=EXCLUDED.local_operation_id,revision=team_transfer_privacy_operations.revision+1,
                request_hash=CASE WHEN COALESCE(team_transfer_privacy_operations.body->>'decision','')<>'' OR COALESCE(team_transfer_privacy_operations.body->>'local_prepared','')<>'' THEN team_transfer_privacy_operations.request_hash ELSE EXCLUDED.request_hash END,
                phase=CASE WHEN COALESCE(team_transfer_privacy_operations.body->>'decision','')<>'' OR COALESCE(team_transfer_privacy_operations.body->>'local_prepared','')<>'' OR NOT ? THEN team_transfer_privacy_operations.phase ELSE 'approval_required' END,
                updated_at=clock_timestamp()`, id, jobID, operation.ID, space.OwnerMembershipID, space.ID, *operation.TargetGeneration, requestHash, string(encoded), reset).Error; err != nil {
			return err
		}
	}
	return nil
}
