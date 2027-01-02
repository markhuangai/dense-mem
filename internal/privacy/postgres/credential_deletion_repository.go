package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

// CredentialDeletionRepository owns credential disablement, membership
// revocation, credential-linked audit, and private-memory retirement queueing.
// The caller remains responsible for any post-commit actor reconciliation.
type CredentialDeletionRepository struct {
	db               *gorm.DB
	rls              storagepostgres.RLSHelper
	oauthRevocations storagepostgres.OAuthGrantRevocationObserver
}

var _ privacycontract.CredentialDeletionStore = (*CredentialDeletionRepository)(nil)

func NewCredentialDeletionRepository(db *gorm.DB, rls storagepostgres.RLSHelper) *CredentialDeletionRepository {
	return &CredentialDeletionRepository{db: db, rls: rls}
}

// WithOAuthGrantRevocationObserver reports built-in OAuth grants revoked by
// credential retirement after the retirement transaction commits.
func (r *CredentialDeletionRepository) WithOAuthGrantRevocationObserver(observer storagepostgres.OAuthGrantRevocationObserver) *CredentialDeletionRepository {
	r.oauthRevocations = observer
	return r
}

func (r *CredentialDeletionRepository) RetireCredential(ctx context.Context, teamID, id uuid.UUID, operationAt time.Time, auditInput *privacycontract.CredentialDeletionAuditInput) (int64, error) {
	if r == nil || r.db == nil || r.rls == nil {
		return 0, errors.New("credential deletion repository is unavailable")
	}
	now := operationAt
	var rowsAffected int64
	var revokedGrants []domain.OAuthGrantRevocation
	err := r.rls.WithTeamTx(ctx, r.db, teamID.String(), func(tx *gorm.DB) error {
		if err := lockPrivacyTeam(tx, teamID); err != nil {
			return err
		}
		var err error
		if err := storagepostgres.EnsureActiveTeamForMutation(ctx, tx, teamID.String()); err != nil {
			return err
		}
		if err := storagepostgres.LockManagedCredentialTx(ctx, tx, teamID, id, []string{"read"}); err != nil {
			return err
		}
		rowsAffected, revokedGrants, err = retireCredentialTx(ctx, tx, teamID, id, now, auditInput)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("failed to delete api credential for team: %w", err)
	}
	storagepostgres.NotifyOAuthGrantsRevoked(ctx, r.oauthRevocations, revokedGrants)
	return rowsAffected, nil
}

func retireCredentialTx(ctx context.Context, tx *gorm.DB, teamID, id uuid.UUID, now time.Time, auditInput *privacycontract.CredentialDeletionAuditInput) (int64, []domain.OAuthGrantRevocation, error) {
	var actorIdentityID uuid.UUID
	var rateLimit int
	var lastUsedAt, expiresAt, revokedAt sql.NullTime
	var createdAt time.Time
	var memorySpaceID sql.NullString
	if err := tx.WithContext(ctx).Raw(`
			SELECT credential.actor_identity_id,
			       credential.rate_limit, credential.last_used_at, credential.expires_at,
			       credential.created_at, credential.revoked_at,
			       COALESCE((SELECT space.id::text FROM memory_spaces AS space JOIN team_memberships AS membership ON membership.id = space.owner_membership_id AND membership.team_id = space.team_id WHERE space.private_key_id=credential.id AND membership.actor_identity_id = credential.actor_identity_id AND membership.team_id = credential.team_id AND space.kind = 'private' AND space.lifecycle_state <> 'retired'), '')
			FROM credentials AS credential
			WHERE credential.id = $1 AND credential.team_id = $2 AND credential.kind = 'api_key'
			  AND credential.status <> 'disabled'
			FOR UPDATE
		`, id, teamID).Row().Scan(
		&actorIdentityID, &rateLimit, &lastUsedAt, &expiresAt,
		&createdAt, &revokedAt, &memorySpaceID,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil, nil
		}
		return 0, nil, err
	}

	res := tx.WithContext(ctx).Exec(`
			UPDATE credentials
			SET status = 'disabled', revoked_at = COALESCE(revoked_at, $1), updated_at = $1
			WHERE id = $2 AND team_id = $3 AND kind = 'api_key' AND status <> 'disabled'
		`, now, id, teamID)
	if res.Error != nil {
		return 0, nil, res.Error
	}
	rowsAffected := res.RowsAffected
	if rowsAffected == 0 {
		return 0, nil, nil
	}
	if err := tx.WithContext(ctx).Exec(`
			UPDATE team_memberships
			SET status = 'revoked', updated_at = $1
			WHERE team_id = $2
			  AND actor_identity_id = $3
 AND NOT EXISTS (SELECT FROM credentials sibling WHERE sibling.team_id=$2 AND sibling.actor_identity_id=$3 AND sibling.id<>$4 AND sibling.status='active')
 `, now, teamID, actorIdentityID, id).Error; err != nil {
		return 0, nil, err
	}
	revokedGrants, err := storagepostgres.RevokeOAuthGrantFamiliesInTeamTx(tx.WithContext(ctx), storagepostgres.OAuthGrantSelector{TeamID: &teamID, CredentialID: &id}, domain.OAuthRevokedKeyRetired, now)
	if err != nil {
		return 0, nil, err
	}
	if auditInput != nil {
		if err := AppendCredentialDeletionAuditTx(ctx, tx, teamID, id, memorySpaceID, now, rateLimit, lastUsedAt, expiresAt, createdAt, revokedAt, *auditInput); err != nil {
			return 0, nil, err
		}
	}
	if err := QueueCredentialPrivateErasureTx(ctx, tx, teamID, id); err != nil {
		return 0, nil, err
	}
	return rowsAffected, revokedGrants, nil
}
