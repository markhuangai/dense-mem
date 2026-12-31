package postgres

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	"gorm.io/gorm"
)

func (r *Store) LockTransferPrivacyTx(ctx context.Context, tx *gorm.DB, scope privacycontract.TransferPrivacyScope) error {
	if scope.ID == uuid.Nil || scope.JobID == uuid.Nil || scope.TeamID == uuid.Nil {
		return ErrPrivateMemoryManifest
	}
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?::text,573))", scope.TeamID.String()).Error; err != nil {
		return err
	}
	if scope.SpaceID != nil {
		if _, err := lockPrivateMemoryLineageTx(ctx, tx, scope.TeamID, *scope.SpaceID, scope.LegacySourceSpaceID, r.erasureLockTimeout); err != nil {
			return err
		}
		return nil
	}
	return tx.Exec(`SELECT 1 FROM memory_spaces WHERE team_id=? AND id IN (
		SELECT space_id FROM team_transfer_copies WHERE job_id=?) ORDER BY id FOR UPDATE`, scope.TeamID, scope.JobID).Error
}

func (r *Store) QueueTransferPrivacyTx(ctx context.Context, tx *gorm.DB, scope privacycontract.TransferPrivacyScope) (*uuid.UUID, error) {
	if scope.Kind == privacycontract.TransferStagingDisposal {
		return nil, nil
	}
	if scope.Kind != privacycontract.TransferErasure || scope.SpaceID == nil {
		return nil, ErrPrivateMemoryManifest
	}
	var approved bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM team_transfer_privacy_operations intent JOIN team_transfer_jobs job ON job.id=intent.job_id
		WHERE intent.id=? AND intent.job_id=? AND job.team_id=? AND intent.space_id=? AND intent.body->>'local_approved'='true'
		AND intent.phase<>'completed')`, scope.ID, scope.JobID, scope.TeamID, *scope.SpaceID).Row().Scan(&approved); err != nil {
		return nil, err
	}
	if !approved {
		return nil, ErrPrivateMemoryOperationConflict
	}
	space, err := privateMemorySpaceByIDTx(ctx, tx, *scope.SpaceID)
	if errors.Is(err, ErrPrivateMemoryNotFound) {
		var archived bool
		if err := tx.Raw("SELECT EXISTS(SELECT FROM memory_spaces WHERE team_id=? AND id=? AND migration_archive)", scope.TeamID, *scope.SpaceID).Row().Scan(&archived); err != nil {
			return nil, err
		}
		deleted, err := deletedTeamTx(tx, scope.TeamID)
		if err != nil {
			return nil, err
		}
		if deleted {
			var retired bool
			if err := tx.Raw("SELECT EXISTS(SELECT FROM retired_memory_spaces WHERE team_id=? AND space_id=? AND NOT migration_archive AND owner_membership_id=?)", scope.TeamID, *scope.SpaceID, scope.OwnerMembershipID).Row().Scan(&retired); err != nil {
				return nil, err
			}
			if !retired {
				return nil, ErrPrivateMemoryOperationConflict
			}
		}
		if archived {
			return nil, ErrPrivateMemoryOperationConflict
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if space.TeamID != scope.TeamID || !sameTransferOwner(space.OwnerMembershipID, scope.OwnerMembershipID) {
		return nil, ErrPrivateMemoryNotFound
	}
	if scope.LocalOperationID != nil {
		operation, err := scanPrivateMemoryOperation(tx.Raw(privateMemoryOperationSelect+" WHERE id=?", *scope.LocalOperationID).Row())
		if err != nil {
			return nil, err
		}
		if operation.SpaceID == nil || *operation.SpaceID != space.ID || operation.TeamID != scope.TeamID || operation.TargetGeneration == nil ||
			!sameTransferOwner(operation.LegacySourceSpaceID, scope.LegacySourceSpaceID) {
			return nil, ErrPrivateMemoryManifest
		}
		if !scope.RetireSpace || operation.RetireSpace {
			return scope.LocalOperationID, nil
		}
	}
	if space.LifecycleState == domain.MemorySpaceRetired {
		var content bool
		if err := tx.Raw("SELECT EXISTS(SELECT 1 FROM team_transfer_privacy_targets WHERE operation_id=? AND origin='local' AND kind='canonical')", scope.ID).Row().Scan(&content); err != nil {
			return nil, err
		}
		if content {
			return nil, ErrPrivateMemoryManifest
		}
		return nil, nil
	}
	if err := tx.Exec(`SELECT set_config('app.transfer_privacy_intent_id',?,true),set_config('app.transfer_job_id',?,true),
		set_config('app.private_memory_requested_space_id',?,true),set_config('app.private_memory_action','request',true)`, scope.ID.String(), scope.JobID.String(), space.ID.String()).Error; err != nil {
		return nil, err
	}
	released, err := releasedRetirementTx(tx, space, &scope)
	if err != nil {
		return nil, err
	}
	if scope.RetireSpace && !released && scope.TargetCredentialID == nil {
		if err = verifyRetirementTx(tx, space, nil, domain.PrivateMemoryRetireMembership); err != nil {
			return nil, err
		}
	}
	if scope.RetireSpace && !released && scope.TargetCredentialID != nil {
		var owns bool
		if err := tx.Raw(`SELECT EXISTS(SELECT FROM memory_spaces s WHERE s.id=$1 AND s.team_id=$2
            AND s.owner_membership_id=$3 AND s.private_key_id=$4 AND NOT EXISTS(SELECT FROM credentials c
            WHERE c.id=$4 AND (c.team_id<>s.team_id OR NOT EXISTS(SELECT FROM team_memberships m
            WHERE m.id=s.owner_membership_id AND m.actor_identity_id=c.actor_identity_id))))`,
			space.ID, scope.TeamID, scope.OwnerMembershipID, *scope.TargetCredentialID).Row().Scan(&owns); err != nil {
			return nil, err
		}
		if !owns {
			return nil, ErrPrivateMemoryNotFound
		}
		if _, _, err := retireCredentialTx(ctx, tx, scope.TeamID, *scope.TargetCredentialID, r.currentTime(), &privacycontract.CredentialDeletionAuditInput{ActorRole: "control"}, false); err != nil {
			return nil, err
		}
		var attached *uuid.UUID
		if err := tx.Raw("SELECT local_operation_id FROM team_transfer_privacy_operations WHERE id=?", scope.ID).Row().Scan(&attached); err != nil {
			return nil, err
		}
		if attached != nil {
			var retiring bool
			if err := tx.Raw("SELECT retire_space FROM private_memory_erasure_operations WHERE id=?", *attached).Row().Scan(&retiring); err != nil {
				return nil, err
			}
			if retiring {
				return attached, nil
			}
		}
	}
	action := domain.PrivateMemoryErase
	if scope.RetireSpace {
		action = domain.PrivateMemoryRetireCredential
		if scope.TargetCredentialID == nil {
			action = domain.PrivateMemoryRetireMembership
		}
	}
	operation, err := queuePrivateMemorySpaceTx(ctx, tx, space, queuePrivateMemoryInput{Action: action, ActorClass: domain.PrivateMemoryActorControl,
		TransferScope: &scope, ReasonCode: "transfer_copy_privacy", TargetCredentialID: scope.TargetCredentialID, LegacySourceSpaceID: scope.LegacySourceSpaceID, RetireSpace: scope.RetireSpace,
		IdempotencyScopeHash: privacycontract.Hash("transfer-privacy", scope.ID.String()), RequestHash: scope.RequestHash})
	if err != nil {
		return nil, err
	}
	return &operation.ID, nil
}

// A released source cannot observe a later departure on the destination.
// Authenticate the precise approved copy and its original local custody
// without changing the source credential or its frozen membership.
func releasedRetirementTx(tx *gorm.DB, space *domain.MemorySpace, scope *privacycontract.TransferPrivacyScope) (bool, error) {
	if scope == nil || !scope.RetireSpace {
		return false, nil
	}
	if scope.SpaceID == nil || *scope.SpaceID != space.ID || space.TeamID != scope.TeamID ||
		space.OwnerMembershipID == nil || !sameTransferOwner(scope.OwnerMembershipID, space.OwnerMembershipID) {
		return false, ErrPrivateMemoryManifest
	}
	var released, authorized bool
	err := tx.Raw(`SELECT EXISTS(SELECT FROM team_transfer_fences WHERE team_id=$1 AND direction='source' AND state='released'),
 EXISTS(SELECT FROM team_transfer_fences f JOIN team_transfer_privacy_operations p ON p.job_id=f.job_id
 JOIN team_memberships m ON m.team_id=f.team_id AND m.id=$4
 JOIN memory_spaces s ON s.team_id=m.team_id AND s.owner_membership_id=m.id AND s.id=$3
 WHERE f.team_id=$1 AND f.direction='source' AND f.state='released' AND f.job_id=$2
 AND p.id=$5 AND p.space_id=s.id AND NOT s.migration_archive AND s.kind='private'
 AND p.body->>'local_approved'='true' AND p.body#>>'{scope,retire_space}'='true'
 AND p.body#>>'{scope,owner_membership_id}'=m.id::text
 AND (p.body#>>'{scope,generation}')::bigint=$7
 AND (p.body#>>'{scope,target_credential_id}')::uuid IS NOT DISTINCT FROM $6::uuid
 AND ((m.sso_provider_id IS NOT NULL AND $6::uuid IS NULL AND s.private_key_id IS NULL)
 OR (m.sso_provider_id IS NULL AND $6::uuid IS NOT NULL AND
 (s.private_key_id=$6 OR (s.private_key_id IS NULL AND EXISTS(
 SELECT FROM credentials k JOIN ownership_aliases a ON a.team_id=k.team_id AND a.credential_id=k.id
 WHERE k.team_id=m.team_id AND k.id=$6 AND k.actor_identity_id=m.actor_identity_id
 AND a.canonical_identity_id=m.actor_identity_id AND k.kind='api_key'))))))`,
		space.TeamID, scope.JobID, space.ID, *space.OwnerMembershipID, scope.ID, scope.TargetCredentialID, scope.Generation).Row().Scan(&released, &authorized)
	if err != nil {
		return false, err
	}
	if released && !authorized {
		return false, ErrPrivateMemoryManifest
	}
	return released, nil
}
