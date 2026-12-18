//go:build integration

package postgres

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/embedding"
	"github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	privacypostgres "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

type recallTestOAuthAuthority struct{}

func (recallTestOAuthAuthority) PublicBaseURL(context.Context) (string, error) {
	return "https://memory.example.test", nil
}
func (recallTestOAuthAuthority) PortalBaseMatches(base string) bool {
	return base == "https://memory.example.test"
}

func (recallTestOAuthAuthority) ResolveOAuthAuthority(context.Context) domain.OAuthAuthority {
	return domain.OAuthAuthority{Mode: domain.OAuthAuthorityBuiltin, BaseURL: "https://memory.example.test"}
}

// checkRecallReadOAuthWithdrawal exercises the original authenticated request,
// not a second HTTP request authenticated after the revocation.
func checkRecallReadOAuthWithdrawal(t *testing.T, adminDB, appDB *gorm.DB, rls *storagepostgres.RLS, teamID, credentialID, clientID string, repo *oauthASRepository) {
	t.Helper()
	ctx := t.Context()
	credentials := NewCredentialRepository(appDB, rls, privacypostgres.NewCredentialDeletionRepository(appDB, rls))
	key, err := credentials.GetActiveByID(ctx, uuid.MustParse(credentialID))
	require.NoError(t, err)
	require.NotNil(t, key)
	subject := oauthASTeamKeySubject(t, ctx, adminDB, rls, teamID, credentialID)
	subject.CredentialKeyFingerprint = accessservice.HashSSOToken(key.KeyHash)
	now := time.Now().UTC()
	code := createOAuthASTestCode(t, ctx, repo, clientID, subject, now)
	var bytes [32]byte
	_, err = rand.Read(bytes[:])
	require.NoError(t, err)
	raw := domain.OAuthAccessTokenPrefix + base64.RawURLEncoding.EncodeToString(bytes[:])
	issue := newOAuthASTestIssue(uuid.New(), now)
	issue.AccessToken.TokenHash = accessservice.HashSSOToken(raw)
	grant, err := repo.RedeemAuthorizationCode(ctx, code.CodeHash, now, acceptOAuthASCode, issue)
	require.NoError(t, err)
	require.NotNil(t, grant)

	authority := accessservice.NewOAuthASService(accessservice.OAuthASDeps{Store: repo, Credentials: credentials, Authority: recallTestOAuthAuthority{}})
	router := echo.New()
	router.Use(middleware.AuthMiddlewareWithOptions(credentials, nil, nil, middleware.AuthOptions{BuiltinOAuthAuthenticator: authority}))
	router.POST(middleware.MCPAliasRoute, func(c *echo.Context) error {
		call := c.Request().Context()
		actor, ok := requestctx.ActorFromContext(call)
		require.True(t, ok)
		require.Equal(t, uuid.MustParse(teamID), actor.TeamID)
		require.Len(t, actor.AllowedSpaces, 2)
		for _, space := range actor.AllowedSpaces {
			require.NoError(t, requestctx.RecheckRecallRead(call, space))
		}

		// Pause an actual admitted provider exchange while an independent
		// connection checks the transaction boundary and withdraws the token.
		waiting, release := make(chan struct{}), make(chan struct{})
		fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(waiting)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"index":0,"embedding":[1]}]}`)
		}))
		defer fixture.Close()
		defer func() {
			select {
			case <-release:
			default:
				close(release)
			}
		}()
		provider := embedding.NewOpenAIEmbeddingProvider(&config.Config{AIAPIURL: fixture.URL, AIAPIKey: "synthetic", AIEmbeddingModel: "fixture", AIEmbeddingDimensions: 1}, fixture.Client())
		call, cancel := context.WithTimeout(call, 10*time.Second)
		defer cancel()
		outcome := make(chan error, 1)
		go func() {
			call := modelprovider.WithAdmissionCallback(call, func(ctx context.Context) error { return requestctx.RecheckRecallRead(ctx, actor.AllowedSpaces[0]) })
			_, _, err := provider.Embed(call, "synthetic grounded clue")
			outcome <- err
		}()
		select {
		case <-waiting:
		case err := <-outcome:
			t.Fatalf("provider did not receive authorized request: %v", err)
		case <-call.Done():
			t.Fatal("provider did not enter fixture")
		}

		var open int64
		require.NoError(t, adminDB.WithContext(ctx).Raw(`SELECT count(*) FROM pg_stat_activity
			WHERE datname=current_database() AND usename=? AND pid<>pg_backend_pid() AND state LIKE 'idle in transaction%'`, ledgerTestRole).Scan(&open).Error)
		require.Zero(t, open)

		// Revoke just this access token, leaving its backing team key and the
		// original grant live: rechecking only those would return a false pass.
		require.NoError(t, authority.RevokeToken(ctx, raw, "access_token", clientID, "127.0.0.1"))
		state := readOAuthASFamily(t, ctx, adminDB, rls, grant.ID)
		require.False(t, state.Revoked)
		require.Zero(t, state.ActiveAccess)
		require.Positive(t, state.ActiveRefresh)
		close(release)
		select {
		case err := <-outcome:
			require.NoError(t, err)
		case <-call.Done():
			t.Fatal("provider did not finish")
		}
		for _, space := range actor.AllowedSpaces {
			require.ErrorIs(t, requestctx.RecheckRecallRead(call, space), requestctx.ErrRecallReadDenied)
		}
		return c.NoContent(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodPost, "/mcp/c/team-a", nil)
	req.Header.Set("Authorization", "Bearer "+raw)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	require.Equal(t, http.StatusNoContent, response.Code)
	_, err = repo.RevokeGrant(ctx, grant.ID, domain.OAuthRevokedByClient, time.Now().UTC())
	require.NoError(t, err)
}

// checkRecallReadCredentialFreshness uses the same team-scoped credential and
// RLS repositories as the supported HTTP authentication path.
func checkRecallReadCredentialFreshness(t *testing.T, adminDB *gorm.DB, rls *storagepostgres.RLS, repo *credentialRepository, svc accessservice.CredentialService, team uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	newKey := func(team uuid.UUID, name string) (*domain.Credential, string) {
		k, raw, err := svc.CreateCredential(ctx, team, accessservice.CreateCredentialRequest{Name: name, Role: "member", Scopes: []string{"read", "write"}}, nil, "control", "127.0.0.1", "recall-grants")
		require.NoError(t, err)
		return k, raw
	}
	first, raw := newKey(team, "recall-reader")
	second, _ := newKey(team, "recall-second-owner")
	foreign, _ := newKey(uuid.MustParse(createLedgerTeam(t, adminDB, rls, "other-recall-team")), "recall-foreign-reader")
	router := echo.New()
	router.Use(middleware.AuthMiddlewareWithOptions(repo, nil, nil, middleware.AuthOptions{CredentialVerifier: crypto.NewArgon2Verifier(0), CredentialLookupPrefixes: crypto.GetLookupPrefixes}))
	router.POST("/mcp", func(c *echo.Context) error {
		call := c.Request().Context()
		priv := domain.MemorySpaceAccess{ID: first.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: first.MemorySpaceGeneration}
		shared := domain.MemorySpaceAccess{ID: first.TeamSharedSpaceID, Kind: domain.MemorySpaceTeamShared, Generation: first.TeamSharedSpaceGeneration}
		require.NoError(t, requestctx.RecheckRecallRead(call, priv))
		require.NoError(t, requestctx.RecheckRecallRead(call, shared))
		for _, disallowed := range []domain.MemorySpaceAccess{
			{ID: second.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: second.MemorySpaceGeneration},
			{ID: foreign.TeamSharedSpaceID, Kind: domain.MemorySpaceTeamShared, Generation: foreign.TeamSharedSpaceGeneration},
		} {
			require.ErrorIs(t, requestctx.RecheckRecallRead(call, disallowed), requestctx.ErrRecallReadDenied)
		}
		require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
			change := tx.Exec("UPDATE memory_spaces SET generation = generation + 1 WHERE team_id = ? AND id = ? AND generation = ?", team, priv.ID, priv.Generation)
			require.EqualValues(t, 1, change.RowsAffected)
			return change.Error
		}))
		require.ErrorIs(t, requestctx.RecheckRecallRead(call, priv), requestctx.ErrRecallReadDenied)
		priv.Generation++
		require.ErrorIs(t, requestctx.RecheckRecallRead(call, priv), requestctx.ErrRecallReadDenied)
		require.NoError(t, requestctx.RecheckRecallRead(call, shared))
		// Withdraw only the current membership read grant. The same API key
		// and shared space remain active; checking just those must not pass.
		require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
			change := tx.Exec("DELETE FROM membership_grants WHERE membership_id = ? AND grant_name = 'read'", first.MembershipID)
			require.EqualValues(t, 1, change.RowsAffected)
			return change.Error
		}))
		active, err := repo.GetActiveByID(ctx, first.ID)
		require.NoError(t, err)
		require.NotNil(t, active)
		require.Nil(t, active.RevokedAt)
		require.NotContains(t, active.Scopes, "read")
		require.ErrorIs(t, requestctx.RecheckRecallRead(call, shared), requestctx.ErrRecallReadDenied)
		require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
			return tx.Exec("INSERT INTO membership_grants(membership_id, grant_name, source) VALUES (?, 'read', 'legacy_scope')", first.MembershipID).Error
		}))
		require.NoError(t, requestctx.RecheckRecallRead(call, shared))
		n, err := repo.RevokeForTeam(ctx, team, first.ID)
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		require.ErrorIs(t, requestctx.RecheckRecallRead(call, shared), requestctx.ErrRecallReadDenied)
		return c.NoContent(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+raw)
	result := httptest.NewRecorder()
	router.ServeHTTP(result, req)
	require.Equal(t, http.StatusNoContent, result.Code)
}
