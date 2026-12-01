//go:build integration

package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
)

func TestControlTokenSessionsEnforceRLSRotationAndLogout(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	team := createLedgerTeam(t, admin, rls, "control-token-session")
	profile := createLedgerProfile(t, admin, rls, team, "control-token-owner")
	first := accessservice.NewControlIdentityService(NewControlIdentityRepository(app, rls), nil, accessservice.ControlIdentityConfig{})
	second := accessservice.NewControlIdentityService(NewControlIdentityRepository(app, rls), nil, accessservice.ControlIdentityConfig{})
	session, err := first.CreateTokenSession(ctx, "original-operator-token")
	require.NoError(t, err)
	other, err := second.CreateTokenSession(ctx, "original-operator-token")
	require.NoError(t, err)
	require.NoError(t, second.AuthenticateTokenSession(ctx, session.SessionToken, "original-operator-token", session.CSRFToken, true))
	require.ErrorIs(t, second.AuthenticateTokenSession(ctx, session.SessionToken, "rotated-operator-token", session.CSRFToken, true), accessservice.ErrControlSessionInvalid)
	require.ErrorIs(t, second.AuthenticateTokenSession(ctx, session.SessionToken, "original-operator-token", "wrong-csrf", true), accessservice.ErrControlCSRFInvalid)
	require.NoError(t, rls.WithTeamProfileTx(ctx, app, team, profile, func(tx *gorm.DB) error {
		var visible int64
		require.NoError(t, tx.Raw("SELECT count(*) FROM control_token_sessions").Scan(&visible).Error)
		require.Zero(t, visible)
		update := tx.Exec("UPDATE control_token_sessions SET csrf_hash = ?", strings.Repeat("a", 64))
		require.NoError(t, update.Error)
		require.Zero(t, update.RowsAffected)
		return nil
	}))
	require.NoError(t, first.LogoutTokenSession(ctx, session.SessionToken, "original-operator-token"))
	require.ErrorIs(t, second.AuthenticateTokenSession(ctx, session.SessionToken, "original-operator-token", "", false), accessservice.ErrControlSessionInvalid)
	require.NoError(t, second.AuthenticateTokenSession(ctx, other.SessionToken, "original-operator-token", other.CSRFToken, true))
	later := accessservice.NewControlIdentityService(NewControlIdentityRepository(app, rls), nil, accessservice.ControlIdentityConfig{
		Now: func() time.Time { return session.ExpiresAt.Add(time.Second) },
	})
	require.ErrorIs(t, later.AuthenticateTokenSession(ctx, other.SessionToken, "original-operator-token", "", false), accessservice.ErrControlSessionInvalid)
}

func TestUserPortalSessionsEnforceSystemRLSAndProfileLifecycle(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx := context.Background()
	teamA := createLedgerTeam(t, adminDB, rls, "portal-session-rls-team-a")
	profileA := createLedgerProfile(t, adminDB, rls, teamA, "portal-session-rls-profile-a")
	teamB := createLedgerTeam(t, adminDB, rls, "portal-session-rls-team-b")
	profileB := createLedgerProfile(t, adminDB, rls, teamB, "portal-session-rls-profile-b")

	repo := NewUserPortalSessionRepository(appDB, rls)
	createdAt := time.Now().UTC()
	sessionA := &domain.UserPortalSession{
		SessionHash:  "portal-session-hash-a-" + uuid.NewString(),
		CredentialID: uuid.MustParse(profileA),
		CSRFHash:     "portal-csrf-hash-a",
		ExpiresAt:    createdAt.Add(time.Hour),
		CreatedAt:    createdAt,
	}
	sessionB := &domain.UserPortalSession{
		SessionHash:  "portal-session-hash-b-" + uuid.NewString(),
		CredentialID: uuid.MustParse(profileB),
		CSRFHash:     "portal-csrf-hash-b",
		ExpiresAt:    createdAt.Add(time.Hour),
		CreatedAt:    createdAt,
	}
	require.NoError(t, repo.CreateSession(ctx, sessionA))
	require.NoError(t, repo.CreateSession(ctx, sessionB))

	loadedA, err := repo.GetSession(ctx, sessionA.SessionHash)
	require.NoError(t, err)
	require.NotNil(t, loadedA)
	require.Equal(t, sessionA.CredentialID, loadedA.CredentialID)

	loadedB, err := repo.GetSession(ctx, sessionB.SessionHash)
	require.NoError(t, err)
	require.NotNil(t, loadedB)
	require.Equal(t, sessionB.CredentialID, loadedB.CredentialID)

	for _, actor := range []struct {
		teamID    string
		profileID string
	}{
		{teamID: teamA, profileID: profileA},
		{teamID: teamB, profileID: profileB},
	} {
		require.NoError(t, rls.WithTeamProfileTx(ctx, appDB, actor.teamID, actor.profileID, func(tx *gorm.DB) error {
			var visible int64
			if err := tx.Raw(`
				SELECT count(*)
				FROM user_portal_sessions
				WHERE session_hash IN (?, ?)
			`, sessionA.SessionHash, sessionB.SessionHash).Scan(&visible).Error; err != nil {
				return err
			}
			require.Zero(t, visible, "non-system contexts must not read portal sessions")

			updated := tx.Exec(`
				UPDATE user_portal_sessions
				SET csrf_hash = 'cross-context-update'
				WHERE session_hash IN (?, ?)
			`, sessionA.SessionHash, sessionB.SessionHash)
			require.NoError(t, updated.Error)
			require.Zero(t, updated.RowsAffected, "non-system contexts must not update portal sessions")

			deleted := tx.Exec(`
				DELETE FROM user_portal_sessions
				WHERE session_hash IN (?, ?)
			`, sessionA.SessionHash, sessionB.SessionHash)
			require.NoError(t, deleted.Error)
			require.Zero(t, deleted.RowsAffected, "non-system contexts must not delete portal sessions")
			return nil
		}))
	}

	var systemContextVisible int64
	require.NoError(t, rls.WithSystemTx(ctx, appDB, func(tx *gorm.DB) error {
		return tx.Raw(`
			SELECT count(*)
			FROM user_portal_sessions
			WHERE session_hash IN (?, ?)
		`, sessionA.SessionHash, sessionB.SessionHash).Scan(&systemContextVisible).Error
	}))
	require.Equal(t, int64(2), systemContextVisible, "system contexts must access portal sessions through RLS")

	deniedSession := &domain.UserPortalSession{
		SessionHash:  "portal-session-hash-denied-" + uuid.NewString(),
		CredentialID: uuid.MustParse(profileA),
		CSRFHash:     "portal-csrf-hash-denied",
		ExpiresAt:    createdAt.Add(2 * time.Hour),
		CreatedAt:    createdAt,
	}
	createErr := rls.WithTeamProfileTx(ctx, appDB, teamA, profileA, func(tx *gorm.DB) error {
		return tx.Exec(`
			INSERT INTO user_portal_sessions (
				session_hash, key_id, csrf_hash, expires_at, created_at
			) VALUES (?, ?, ?, ?, ?)
		`, deniedSession.SessionHash, deniedSession.CredentialID, deniedSession.CSRFHash, deniedSession.ExpiresAt, deniedSession.CreatedAt).Error
	})
	require.Error(t, createErr, "non-system contexts must not create portal sessions")
	deniedLoaded, err := repo.GetSession(ctx, deniedSession.SessionHash)
	require.NoError(t, err)
	require.Nil(t, deniedLoaded)

	expiredSession := &domain.UserPortalSession{
		SessionHash:  "portal-session-hash-expired-" + uuid.NewString(),
		CredentialID: uuid.MustParse(profileA),
		CSRFHash:     "portal-csrf-hash-expired",
		ExpiresAt:    createdAt.Add(-time.Minute),
		CreatedAt:    createdAt.Add(-time.Hour),
	}
	require.NoError(t, repo.CreateSession(ctx, expiredSession))
	expiredLoaded, err := repo.GetSession(ctx, expiredSession.SessionHash)
	require.NoError(t, err)
	require.Nil(t, expiredLoaded)
	require.NoError(t, repo.DeleteExpiredSessions(ctx, createdAt))
	var expiredCount int64
	require.NoError(t, rls.WithSystemTx(ctx, appDB, func(tx *gorm.DB) error {
		return tx.Raw(`
			SELECT count(*)
			FROM user_portal_sessions
			WHERE session_hash = ?
		`, expiredSession.SessionHash).Scan(&expiredCount).Error
	}))
	require.Zero(t, expiredCount)

	require.NoError(t, repo.DeleteSession(ctx, sessionA.SessionHash))
	deletedA, err := repo.GetSession(ctx, sessionA.SessionHash)
	require.NoError(t, err)
	require.Nil(t, deletedA)
	remainingB, err := repo.GetSession(ctx, sessionB.SessionHash)
	require.NoError(t, err)
	require.NotNil(t, remainingB)

	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Exec(`DELETE FROM credentials WHERE id = ?::uuid`, profileB).Error
	}))
	cascadedB, err := repo.GetSession(ctx, sessionB.SessionHash)
	require.NoError(t, err)
	require.Nil(t, cascadedB)
}
