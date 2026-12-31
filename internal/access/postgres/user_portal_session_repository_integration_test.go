//go:build integration

package postgres

import (
	"context"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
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
		Now: func() time.Time { return other.ExpiresAt.Add(time.Second) },
	})
	require.ErrorIs(t, later.AuthenticateTokenSession(ctx, other.SessionToken, "original-operator-token", "", false), accessservice.ErrControlSessionInvalid)
}

type pausedPortalHydration struct {
	accessservice.ActiveCredentialRepository
	started, resume chan struct{}
}

func (p pausedPortalHydration) GetActiveByID(ctx context.Context, id uuid.UUID) (*domain.Credential, error) {
	close(p.started)
	select {
	case <-p.resume:
		return p.ActiveCredentialRepository.GetActiveByID(ctx, id)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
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
		KeyRevision:  1,
		CSRFHash:     "portal-csrf-hash-a",
		ExpiresAt:    createdAt.Add(time.Hour),
		CreatedAt:    createdAt,
	}
	sessionB := &domain.UserPortalSession{
		SessionHash:  "portal-session-hash-b-" + uuid.NewString(),
		CredentialID: uuid.MustParse(profileB),
		KeyRevision:  1,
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
		KeyRevision:  1,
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
		KeyRevision:  1,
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

	// Both sessions disappear atomically. A browser that already passed
	// bearer verification cannot finish inserting a stale session afterward.
	other := *sessionA
	other.SessionHash = uuid.NewString()
	require.NoError(t, repo.CreateSession(ctx, &other))
	keys := NewCredentialRepository(appDB, rls, nil)
	// A browser has already verified the old bearer. Hold back its
	// session insert on the same credential row used by rotation.
	delayed := other
	delayed.SessionHash = uuid.NewString()
	inserted := make(chan error, 1)
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		var blocker int64
		if err := tx.Raw("SELECT pg_backend_pid() FROM credentials WHERE id=? FOR UPDATE", sessionA.CredentialID).Row().Scan(&blocker); err != nil {
			return err
		}
		go func() { inserted <- repo.CreateSession(ctx, &delayed) }()
		waitForOAuthASBlockedBackend(t, ctx, adminDB, blocker, inserted, "stale login")
		// The same live update and session cleanup used by rotation win the race.
		if err := tx.Exec("UPDATE credentials SET key_revision=key_revision+1 WHERE id=?", sessionA.CredentialID).Error; err != nil {
			return err
		}
		return storagepostgres.EndCredentialLoginsTx(tx, uuid.MustParse(teamA), sessionA.CredentialID)
	}))
	require.ErrorIs(t, <-inserted, accesscontract.ErrPortalSessionStale)
	sessionA.KeyRevision++
	other.KeyRevision++
	require.NoError(t, repo.CreateSession(ctx, sessionA))
	require.NoError(t, repo.CreateSession(ctx, &other))
	portal := accessservice.NewUserPortalSessionService(repo, keys, nil)
	login, err := portal.CreateSession(ctx, sessionA.CredentialID)
	require.NoError(t, err)
	pause := pausedPortalHydration{keys, make(chan struct{}), make(chan struct{})}
	pending := accessservice.NewUserPortalSessionService(repo, pause, nil)
	result := make(chan error, 1)
	go func() {
		_, err := pending.AuthenticateSession(t.Context(), login.SessionToken, login.CSRFToken, true)
		result <- err
	}()
	select {
	case <-pause.started:
	case err := <-result:
		t.Fatalf("authentication failed before hydration: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("authentication never reached hydration")
	}
	updated, err := keys.RotateForTeam(ctx, uuid.MustParse(teamA), sessionA.CredentialID, "test-rotated", "dm_"+uuid.NewString()[:18], "new", nil, accesscontract.Rotation{Revision: sessionA.KeyRevision})
	require.NoError(t, err)
	require.NotNil(t, updated)
	close(pause.resume)
	require.ErrorIs(t, <-result, accessservice.ErrUserPortalSessionInvalid)
	stale, err := keys.RotateForTeam(ctx, uuid.MustParse(teamA), sessionA.CredentialID, "stale", "dm_"+uuid.NewString()[:18], "old", nil, accesscontract.Rotation{Revision: sessionA.KeyRevision})
	require.NoError(t, err)
	require.Nil(t, stale)
	require.EqualValues(t, 3, updated.KeyRevision)
	for _, old := range []*domain.UserPortalSession{sessionA, &other} {
		revoked, err := repo.GetSession(ctx, old.SessionHash)
		require.NoError(t, err)
		require.Nil(t, revoked)
	}
	other.SessionHash = uuid.NewString()
	require.ErrorIs(t, repo.CreateSession(ctx, &other), accesscontract.ErrPortalSessionStale)
	other.KeyRevision = updated.KeyRevision
	require.NoError(t, repo.CreateSession(ctx, &other))
	require.NoError(t, repo.DeleteSession(ctx, other.SessionHash))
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
