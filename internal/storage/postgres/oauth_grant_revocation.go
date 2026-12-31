package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
)

// OAuthGrantSelector chooses built-in OAuth grant families for revocation. At
// least one field must be set so a caller can never revoke every grant.
type OAuthGrantSelector struct {
	GrantID       *uuid.UUID
	TeamID        *uuid.UUID
	CredentialID  *uuid.UUID
	MembershipID  *uuid.UUID
	SSOProviderID *uuid.UUID
}

// OAuthGrantRevocationObserver receives grant families revoked by a lifecycle
// change after its transaction commits. The OAuth authorization service
// implements it to emit the stage=oauth_revoke diagnostic.
type OAuthGrantRevocationObserver interface {
	ObserveOAuthGrantsRevoked(context.Context, []domain.OAuthGrantRevocation)
}

const oauthFamilyTokenRevocationsSQL = `, revoked_access AS (
	UPDATE oauth_access_tokens t SET revoked_at = g.revoked_at
	FROM revoked g WHERE t.grant_id = g.id AND t.revoked_at IS NULL
), revoked_refresh AS (
	UPDATE oauth_refresh_tokens t SET revoked_at = g.revoked_at
	FROM revoked g WHERE t.grant_id = g.id AND t.revoked_at IS NULL
)`

// RevokeOAuthGrantFamiliesTx revokes matching active grants and every access
// and refresh token in those families, returning the revoked grants. The
// transaction must be in system mode because oauth_* tables are system-only
// under forced row-level security.
func RevokeOAuthGrantFamiliesTx(tx *gorm.DB, selector OAuthGrantSelector, reason string, now time.Time) ([]domain.OAuthGrantRevocation, error) {
	if selector.GrantID == nil && selector.TeamID == nil && selector.CredentialID == nil && selector.SSOProviderID == nil && selector.MembershipID == nil {
		return nil, errors.New("oauth grant revocation requires a selector")
	}
	if reason == "" {
		return nil, errors.New("oauth grant revocation requires a reason")
	}
	rows, err := tx.Raw(`
		WITH revoked AS (
			UPDATE oauth_grants
			SET revoked_at = $1, revoked_reason = $2
			WHERE revoked_at IS NULL
			  AND ($3::uuid IS NULL OR id = $3)
			  AND ($4::uuid IS NULL OR team_id = $4)
			  AND ($5::uuid IS NULL OR credential_id = $5)
			  AND ($6::uuid IS NULL OR sso_provider_id = $6)
              AND ($7::uuid IS NULL OR membership_id=$7)
			RETURNING id, client_id, team_id, revoked_at
		)`+oauthFamilyTokenRevocationsSQL+`
		SELECT id, client_id, team_id FROM revoked
	`, now, reason, selector.GrantID, selector.TeamID, selector.CredentialID, selector.SSOProviderID, selector.MembershipID).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var revoked []domain.OAuthGrantRevocation
	for rows.Next() {
		item := domain.OAuthGrantRevocation{Reason: reason}
		if err := rows.Scan(&item.GrantID, &item.ClientID, &item.TeamID); err != nil {
			return nil, err
		}
		revoked = append(revoked, item)
	}
	return revoked, rows.Err()
}

// RevokeOAuthGrantFamiliesInTeamTx revokes grant families from a team-mode
// lifecycle transaction by switching to system mode locally and restoring
// team mode afterwards.
func RevokeOAuthGrantFamiliesInTeamTx(tx *gorm.DB, selector OAuthGrantSelector, reason string, now time.Time) ([]domain.OAuthGrantRevocation, error) {
	if err := tx.Exec("SELECT set_config('app.tx_mode', 'system', true)").Error; err != nil {
		return nil, err
	}
	if selector.CredentialID != nil && selector.TeamID != nil {
		if err := EndCredentialLoginsTx(tx, *selector.TeamID, *selector.CredentialID); err != nil {
			return nil, err
		}
	}
	revoked, err := RevokeOAuthGrantFamiliesTx(tx, selector, reason, now)
	if err != nil {
		return nil, err
	}
	if err := tx.Exec("SELECT set_config('app.tx_mode', 'team', true)").Error; err != nil {
		return nil, err
	}
	return revoked, nil
}

// NotifyOAuthGrantsRevoked reports revocations from a committed transaction.
// It does nothing without an observer or revoked grants.
func NotifyOAuthGrantsRevoked(ctx context.Context, observer OAuthGrantRevocationObserver, revoked []domain.OAuthGrantRevocation) {
	if observer == nil || len(revoked) == 0 {
		return
	}
	observer.ObserveOAuthGrantsRevoked(ctx, revoked)
}

// EndCredentialLoginsTx runs in system mode after the credential row is
// locked for rotation or retirement. Never invalidate another key's login.
func EndCredentialLoginsTx(tx *gorm.DB, teamID, keyID uuid.UUID) error {
	if err := tx.Exec(`DELETE FROM user_portal_sessions s USING credentials c
        WHERE c.id=s.key_id AND c.team_id=$1 AND c.id=$2`, teamID, keyID).Error; err != nil {
		return err
	}
	// The transfer fence freezes authorization codes. During a pause the
	// credential itself is permanently denied and code exchange checks it.
	return tx.Exec(`UPDATE oauth_authorization_codes SET expires_at=clock_timestamp()
        WHERE team_id=$1 AND credential_id=$2 AND used_at IS NULL AND expires_at>clock_timestamp() AND NOT dense_mem_team_transfer_revocation_allowed($1)`, teamID, keyID).Error
}
