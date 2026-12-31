package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

// Every path verifies the same physical target even if the bearer row has
// been removed. A rejoined employee's membership cannot satisfy this proof.
func verifyRetirementTx(tx *gorm.DB, space *domain.MemorySpace, key *uuid.UUID, action domain.PrivateMemoryErasureAction) error {
	if space.OwnerMembershipID == nil {
		return ErrPrivateMemoryManifest
	}
	var valid bool
	switch action {
	case domain.PrivateMemoryRetireMembership:
		if key != nil {
			return ErrPrivateMemoryManifest
		}
		if err := tx.Raw(`SELECT EXISTS(SELECT FROM team_memberships h JOIN memory_spaces s
          ON s.owner_membership_id=h.id AND s.team_id=h.team_id
          WHERE h.team_id=$1 AND h.id=$2 AND h.sso_provider_id IS NOT NULL AND h.status='revoked'
            AND h.ended_at IS NOT NULL AND s.id=$3 AND s.private_key_id IS NULL)`,
			space.TeamID, *space.OwnerMembershipID, space.ID).Row().Scan(&valid); err != nil {
			return err
		}
	case domain.PrivateMemoryRetireCredential:
		if key == nil {
			return ErrPrivateMemoryManifest
		}
		if err := tx.Raw(`SELECT EXISTS(SELECT FROM memory_spaces s
           JOIN team_memberships m ON m.id=s.owner_membership_id AND m.team_id=s.team_id
           LEFT JOIN credentials c ON c.id=$1
           WHERE s.id=$2 AND s.team_id=$3 AND m.id=$4 AND s.private_key_id=$1 AND NOT s.migration_archive
             AND (c.id IS NULL OR (c.team_id=m.team_id AND c.actor_identity_id=m.actor_identity_id
               AND c.status='disabled' AND c.revoked_at IS NOT NULL)))`,
			*key, space.ID, space.TeamID, *space.OwnerMembershipID).Row().Scan(&valid); err != nil {
			return err
		}
	default:
		return ErrPrivateMemoryManifest
	}
	if !valid {
		return ErrPrivateMemoryClaimLost
	}
	return nil
}

func checkCleanupOwnerTx(ctx context.Context, tx *gorm.DB, team, identity uuid.UUID) error {
	actor, ok := requestctx.ActorFromContext(ctx)
	if !ok || actor.AuthMethod != "sso_session" || actor.CredentialID != nil || actor.TeamID != team ||
		actor.IdentityID != identity || !requestctx.AuthenticationVerifiedFromContext(ctx) {
		return ErrPrivateMemoryNotFound
	}
	var current uuid.UUID
	err := tx.Raw(`SELECT h.id FROM team_memberships h JOIN sso_sessions session
          ON session.team_id=h.team_id AND session.membership_id=h.id AND session.identity_id=h.actor_identity_id
        WHERE h.team_id=$1 AND h.id=$2 AND h.actor_identity_id=$3 AND h.status='active'
          AND h.ended_at IS NULL AND NOT h.transfer_access_denied AND session.session_hash=$4
          AND session.expires_at>clock_timestamp() AND 'read'=ANY(dense_mem_sso_memory_grants(h.team_id,h.actor_identity_id))
        FOR SHARE OF h,session`, team, actor.MembershipID, identity, accesscontract.EmployeeSession(ctx)).Row().Scan(&current)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPrivateMemoryNotFound
	}
	return err
}

func recoverMissingKeyTx(ctx context.Context, tx *gorm.DB, input PrivateMemoryErasureRequest) (*domain.PrivateMemoryErasureOperation, error) {
	actor, _ := requestctx.ActorFromContext(ctx)
	var id uuid.UUID
	err := tx.Raw(`SELECT s.id FROM memory_spaces s WHERE s.team_id=$1 AND s.private_key_id=$2
        AND s.private_employee_membership_id=$3 AND NOT EXISTS(SELECT FROM credentials WHERE id=$2)
        AND lifecycle_state<>'retired' FOR UPDATE`, input.TeamID, input.CredentialID, actor.MembershipID).Row().Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrPrivateMemoryNotFound
	}
	if err != nil {
		return nil, err
	}
	space, err := privateMemorySpaceByIDTx(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if err = verifyRetirementTx(tx, space, &input.CredentialID, domain.PrivateMemoryRetireCredential); err != nil {
		return nil, err
	}
	if err = appendPrivateMemoryCredentialRevocationAuditTx(ctx, tx, input, sql.NullString{String: id.String(), Valid: true}, time.Now().UTC()); err != nil {
		return nil, err
	}
	return queuePrivateMemorySpaceTx(ctx, tx, space, queuePrivateMemoryInput{
		Action: domain.PrivateMemoryRetireCredential, ActorClass: domain.PrivateMemoryActorOwnerSSO, ReasonCode: input.ReasonCode,
		TargetCredentialID: &input.CredentialID, RetireSpace: true, IdempotencyScopeHash: input.IdempotencyScopeHash, RequestHash: input.RequestHash,
	})
}

// Move one durable intent into the existing queue. A paused transfer keeps
// its intent local until the source can lawfully process it again.
func (r *Store) admitRetirement(ctx context.Context) error {
	return r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		var team, member, id uuid.UUID
		var key *uuid.UUID
		var generation int64
		err := tx.Raw(`SELECT i.team_id,i.membership_id,i.space_id,i.credential_id,i.generation
          FROM private_retirement_intents i JOIN teams t ON t.id=i.team_id AND t.deleted_at IS NULL
          AND (t.status='active' OR (t.status='archived' AND t.directory_managed AND i.reason='directory_removal'))
          WHERE NOT EXISTS(SELECT FROM team_transfer_fences f WHERE f.team_id=i.team_id AND f.state IN ('paused','staging','released'))
          ORDER BY i.requested_at,i.team_id,i.space_id LIMIT 1 FOR UPDATE OF i SKIP LOCKED`).Row().Scan(&team, &member, &id, &key, &generation)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Completion holds the team lock before consuming an intent. Never
		// wait for that lock while holding the intent row in the reverse order.
		var acquired bool
		if err = tx.Raw("SELECT pg_try_advisory_xact_lock(hashtextextended(?::text,573))", team.String()).Row().Scan(&acquired); err != nil || !acquired {
			return err
		}
		if teams, err := storage.LockSystemWriteTeams(tx, []string{team.String()}, storage.TeamWriteOptions{}); err != nil || len(teams) == 0 {
			return err
		}
		// Recheck after waiting on the team lock. Archive is never a
		// departure signal. Only an existing directory-removal obligation
		// can be admitted on an archived directory team.
		var eligible bool
		if err := tx.Raw(`SELECT EXISTS(SELECT FROM teams t JOIN private_retirement_intents i ON i.team_id=t.id
 WHERE t.id=$1 AND i.space_id=$2 AND t.deleted_at IS NULL
 AND (t.status='active' OR (t.status='archived' AND t.directory_managed AND i.reason='directory_removal'))
 AND NOT EXISTS(SELECT FROM team_transfer_fences f WHERE f.team_id=t.id AND f.state IN ('paused','staging','released')))`, team, id).Row().Scan(&eligible); err != nil || !eligible {
			return err
		}
		space, err := privateMemorySpaceByIDTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if space.TeamID != team || space.OwnerMembershipID == nil || *space.OwnerMembershipID != member {
			return ErrPrivateMemoryManifest
		}
		action := domain.PrivateMemoryRetireMembership
		if key != nil {
			action = domain.PrivateMemoryRetireCredential
		}
		if err := verifyRetirementTx(tx, space, key, action); err != nil {
			return err
		}
		if space.LifecycleState != domain.MemorySpaceRetired {
			if !(space.LifecycleState == domain.MemorySpaceActive && space.Generation == generation ||
				space.LifecycleState == domain.MemorySpaceSealed && space.Generation == generation+1) {
				return ErrPrivateMemoryManifest
			}
			hash := privacycontract.Hash("membership-retirement", team.String(), member.String(), id.String())
			if _, err = queuePrivateMemorySpaceTx(ctx, tx, space, queuePrivateMemoryInput{
				Action: action, ActorClass: domain.PrivateMemoryActorControl, TargetCredentialID: key, ReasonCode: "membership_or_key_retired",
				RetireSpace: true, IdempotencyScopeHash: hash, RequestHash: privacycontract.Hash(string(action), hash),
			}); err != nil {
				return err
			}
		}
		return tx.Exec("DELETE FROM private_retirement_intents WHERE team_id=? AND space_id=?", team, id).Error
	})
}

func (r *Store) ListPersonalCleanup(ctx context.Context, team, identity uuid.UUID, limit, offset int) ([]domain.PersonalCleanup, error) {
	limit, offset = privateMemoryPage(limit, offset)
	result := []domain.PersonalCleanup{}
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := checkCleanupOwnerTx(ctx, tx, team, identity); err != nil {
			return err
		}
		actor, _ := requestctx.ActorFromContext(ctx)
		return tx.Raw(`SELECT s.private_key_id AS credential_id,o.id AS operation_id,
            CASE WHEN o.id IS NULL THEN 'missing_key'
                 WHEN p.id IS NOT NULL AND coalesce((p.body->>'local_copy_hold')::boolean,false) THEN 'held'
                 WHEN p.id IS NOT NULL THEN 'peer_pending' ELSE o.status END AS status,
            coalesce(o.status='failed' AND s.lifecycle_state='sealed' AND s.generation=o.target_generation+1
                AND p.id IS NULL,false) AS can_retry
            FROM memory_spaces s LEFT JOIN credentials k ON k.id=s.private_key_id
            LEFT JOIN LATERAL (SELECT op.* FROM private_memory_erasure_operations op
                WHERE op.team_id=s.team_id AND op.space_id=s.id AND op.target_credential_id=s.private_key_id
                  AND op.retire_space ORDER BY op.requested_at DESC,op.id DESC LIMIT 1) o ON true
            LEFT JOIN LATERAL (SELECT id,body FROM team_transfer_privacy_operations
                WHERE local_operation_id=o.id AND phase<>'completed' ORDER BY id LIMIT 1) p ON true
            WHERE s.team_id=$1 AND s.private_employee_membership_id=$2 AND s.private_key_id IS NOT NULL
              AND (k.id IS NULL OR k.status='disabled' AND k.team_id=s.team_id AND k.owner_membership_id=$2)
              AND (o.id IS NOT NULL OR k.id IS NULL AND s.lifecycle_state<>'retired')
            ORDER BY (o.status='completed') NULLS FIRST, o.requested_at DESC,s.private_key_id LIMIT $3 OFFSET $4`,
			team, actor.MembershipID, limit, offset).Scan(&result).Error
	})
	if err != nil {
		return nil, wrapPrivateMemoryError("list personal cleanup", err)
	}
	return result, nil
}

func (r *Store) RetryPersonalCleanup(ctx context.Context, team, identity, operation uuid.UUID, scope, request string) (*domain.PrivateMemoryErasureOperation, error) {
	var result *domain.PrivateMemoryErasureOperation
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := checkCleanupOwnerTx(ctx, tx, team, identity); err != nil {
			return err
		}
		actor, _ := requestctx.ActorFromContext(ctx)
		if err := lockPrivateMemoryIdempotencyScopeTx(ctx, tx, scope); err != nil {
			return err
		}
		if err := lockPrivacyTeam(tx, team); err != nil {
			return err
		}
		var id, key uuid.UUID
		var generation int64
		err := tx.Raw(`SELECT o.space_id,o.target_credential_id,o.target_generation
            FROM private_memory_erasure_operations o JOIN memory_spaces s
             ON s.team_id=o.team_id AND s.id=o.space_id AND s.private_key_id=o.target_credential_id
            WHERE o.team_id=$1 AND o.id=$2 AND o.retire_space AND o.status='failed'
              AND o.action='retire_credential' AND s.private_employee_membership_id=$3
              AND NOT EXISTS(SELECT FROM team_transfer_privacy_operations p WHERE p.local_operation_id=o.id AND p.phase<>'completed')
            FOR UPDATE OF s,o`, team, operation, actor.MembershipID).Row().Scan(&id, &key, &generation)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPrivateMemoryNotFound
		}
		if err != nil {
			return err
		}
		result, err = existingPrivateMemoryOperationTx(ctx, tx, scope, request)
		if err != nil || result != nil {
			return err
		}
		space, err := privateMemorySpaceByIDTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if space.LifecycleState != domain.MemorySpaceSealed || space.Generation != generation+1 {
			return ErrPrivateMemoryOperationConflict
		}
		if err = verifyRetirementTx(tx, space, &key, domain.PrivateMemoryRetireCredential); err != nil {
			return err
		}
		result, err = queuePrivateMemorySpaceTx(ctx, tx, space, queuePrivateMemoryInput{Action: domain.PrivateMemoryRetireCredential,
			TargetCredentialID: &key, ActorClass: domain.PrivateMemoryActorOwnerSSO, RetireSpace: true, ReasonCode: "retry_erasure",
			IdempotencyScopeHash: scope, RequestHash: request})
		return err
	})
	if err != nil {
		return nil, wrapPrivateMemoryError("retry personal cleanup", err)
	}
	return result, nil
}

// finishRetirementTx runs while the worker owns the team and sealed space.
// A departure during an ordinary claim uses that same completed purge.
// The original operation and any signed transfer scope remain immutable.
func finishRetirementTx(tx *gorm.DB, op *domain.PrivateMemoryErasureOperation) (bool, error) {
	if op.SpaceID == nil || op.TargetGeneration == nil {
		return false, ErrPrivateMemoryManifest
	}
	var member uuid.UUID
	var key *uuid.UUID
	var generation int64
	err := tx.Raw(`SELECT membership_id,credential_id,generation FROM private_retirement_intents
 WHERE team_id=? AND space_id=? FOR UPDATE`, op.TeamID, *op.SpaceID).Row().Scan(&member, &key, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return op.RetireSpace, nil
	}
	if err != nil {
		return false, err
	}
	if generation != *op.TargetGeneration {
		return false, ErrPrivateMemoryClaimLost
	}
	action := domain.PrivateMemoryRetireMembership
	if key != nil {
		action = domain.PrivateMemoryRetireCredential
	}
	space := domain.MemorySpace{ID: *op.SpaceID, TeamID: op.TeamID, OwnerMembershipID: &member}
	if err := verifyRetirementTx(tx, &space, key, action); err != nil {
		return false, err
	}
	deleted := tx.Exec("DELETE FROM private_retirement_intents WHERE team_id=? AND space_id=? AND generation=?", op.TeamID, *op.SpaceID, generation)
	if deleted.Error != nil {
		return false, deleted.Error
	}
	if deleted.RowsAffected != 1 {
		return false, ErrPrivateMemoryClaimLost
	}
	return true, nil
}
