//go:build integration

package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/audit"
	auditpostgres "github.com/markhuangai/dense-mem/internal/audit/postgres"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	privacypostgres "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

const (
	oauthASTestRedirectURI = "http://127.0.0.1:43123/callback"
	oauthASTestResource    = "https://memory.example.test/mcp/c/team-a"
	oauthASTestMaxClients  = 1 << 30
)

func acceptOAuthASCode(domain.OAuthAuthorizationCode) error { return nil }

func acceptOAuthASRefresh(domain.OAuthGrant, domain.OAuthRefreshToken) error { return nil }

func oauthASTestHash() string {
	sum := sha256.Sum256([]byte(uuid.NewString()))
	return hex.EncodeToString(sum[:])
}

func oauthASTestClient(name string) *domain.OAuthClient {
	return &domain.OAuthClient{
		ClientID:                "dmc_" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		ClientName:              name,
		RedirectURIs:            []string{oauthASTestRedirectURI},
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		TokenEndpointAuthMethod: domain.OAuthTokenEndpointAuthNone,
	}
}

func createOAuthASTestClient(t *testing.T, ctx context.Context, repo *oauthASRepository) string {
	t.Helper()
	client := oauthASTestClient("OAuth test client")
	require.NoError(t, repo.CreateDCRClient(ctx, client, oauthASTestMaxClients))
	return client.ClientID
}

func oauthASTeamKeySubject(t *testing.T, ctx context.Context, adminDB *gorm.DB, rls *storagepostgres.RLS, teamID, credentialID string) domain.OAuthGrantSubject {
	t.Helper()
	team := uuid.MustParse(teamID)
	credential := uuid.MustParse(credentialID)
	var membershipID uuid.UUID
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`
			SELECT id FROM team_memberships WHERE team_id = $1 AND actor_identity_id = $2
		`, team, credential).Row().Scan(&membershipID)
	}))
	return domain.OAuthGrantSubject{
		AuthSource: domain.OAuthAuthSourceTeamKey, TeamID: team, IdentityID: credential,
		MembershipID: membershipID, OwnerID: credential, CredentialID: &credential,
		CredentialKeyFingerprint: oauthASTestHash(),
	}
}

func oauthASSSOSubject(t *testing.T, ctx context.Context, ssoRepo *sSORepository, teamID, label string) (domain.OAuthGrantSubject, *domain.SSOProvider) {
	t.Helper()
	suffix := label + "-" + uuid.NewString()[:8]
	provider := &domain.SSOProvider{
		Name: "oauth as " + suffix, Kind: domain.SSOProviderKindGenericOIDC,
		IssuerURL: "https://" + suffix + ".idp.example.test", ClientID: "client",
		Scopes: []string{"openid"}, GroupClaims: []string{"groups"}, GroupsScopes: []string{}, Enabled: true,
	}
	require.NoError(t, ssoRepo.CreateProvider(ctx, provider))
	mapping := domain.SSOGroupMapping{
		ID: uuid.New(), ProviderID: provider.ID, TeamID: uuid.MustParse(teamID), GroupID: "group-" + suffix,
		GroupName: "Group " + suffix, Scopes: []string{"read", "write"}, Role: "member", Enabled: true,
	}
	require.NoError(t, ssoRepo.CreateMapping(ctx, &mapping))
	identity := domain.SSOIdentity{
		ProviderID: provider.ID, Subject: "subject-" + suffix, Email: suffix + "@example.test", DisplayName: "SSO " + label,
	}
	require.NoError(t, ssoRepo.UpsertIdentity(ctx, &identity))
	membership, err := ssoRepo.UpsertTeamMembershipForMapping(ctx, identity, mapping, "sso-"+suffix)
	require.NoError(t, err)
	providerID := provider.ID
	return domain.OAuthGrantSubject{
		AuthSource: domain.OAuthAuthSourceSSO, TeamID: mapping.TeamID, IdentityID: identity.ID,
		MembershipID: membership.ID, OwnerID: membership.OwnerID, SSOProviderID: &providerID,
	}, provider
}

func newOAuthASTestIssue(grantID uuid.UUID, now time.Time) accessservice.OAuthTokenIssue {
	return accessservice.OAuthTokenIssue{
		GrantID:        grantID,
		AccessToken:    domain.OAuthAccessToken{TokenHash: oauthASTestHash(), ExpiresAt: now.Add(domain.OAuthAccessTokenTTL)},
		RefreshToken:   domain.OAuthRefreshToken{ID: uuid.New(), TokenHash: oauthASTestHash(), ExpiresAt: now.Add(domain.OAuthRefreshTokenTTL)},
		GrantExpiresAt: now.Add(domain.OAuthRefreshTokenTTL),
	}
}

func newOAuthASTestRequest(clientID, resource string, now time.Time) *domain.OAuthAuthRequest {
	return &domain.OAuthAuthRequest{
		RequestHash: oauthASTestHash(), BrowserBindingHash: oauthASTestHash(), ClientID: clientID,
		RedirectURI: oauthASTestRedirectURI, State: "opaque-state", CodeChallenge: oauthASTestHash(),
		CodeChallengeMethod: domain.OAuthCodeChallengeS256, Resource: resource,
		RequestedScopes: []string{"read", "write"}, ExpiresAt: now.Add(domain.OAuthAuthRequestTTL),
	}
}

func newOAuthASTestCode(request *domain.OAuthAuthRequest, subject domain.OAuthGrantSubject, now time.Time) *domain.OAuthAuthorizationCode {
	return &domain.OAuthAuthorizationCode{
		CodeHash: oauthASTestHash(), ClientID: request.ClientID, RedirectURI: request.RedirectURI,
		CodeChallenge: request.CodeChallenge, CodeChallengeMethod: domain.OAuthCodeChallengeS256,
		Subject: subject, Resource: request.Resource, Scopes: []string{"read", "write"},
		ExpiresAt: now.Add(domain.OAuthAuthorizationCodeTTL),
	}
}

// createOAuthASTestCode runs the browser path: pending request, CSRF mint,
// and atomic consumption into a single-use authorization code.
func createOAuthASTestCode(t *testing.T, ctx context.Context, repo *oauthASRepository, clientID string, subject domain.OAuthGrantSubject, now time.Time) *domain.OAuthAuthorizationCode {
	t.Helper()
	request := newOAuthASTestRequest(clientID, oauthASTestResource, now)
	require.NoError(t, repo.CreateAuthRequest(ctx, request))
	csrf := oauthASTestHash()
	require.NoError(t, repo.SetAuthRequestCSRF(ctx, request.RequestHash, request.BrowserBindingHash, csrf, now))
	code := newOAuthASTestCode(request, subject, now)
	if subject.CredentialID != nil {
		var legacy bool
		require.NoError(t, repo.db.Raw("SELECT to_regclass('public.private_cleanup_inventory') IS NULL").Row().Scan(&legacy))
		if legacy {
			// This fixture builds a code under the v2 schema, before the
			// preview column and credential binding existed.
			require.NoError(t, repo.rls.WithSystemTx(ctx, repo.db, func(tx *gorm.DB) error {
				if _, err := deleteOAuthAuthRequestTx(tx, request.RequestHash, request.BrowserBindingHash, csrf, now); err != nil {
					return err
				}
				return tx.Exec(`INSERT INTO oauth_authorization_codes (`+oauthCodeColumns+`)
                VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,NULL,$13,ARRAY['read','write'],NULL,NULL,$14,$15)`,
					code.CodeHash, code.ClientID, code.RedirectURI, code.CodeChallenge, code.CodeChallengeMethod,
					subject.AuthSource, subject.TeamID, subject.IdentityID, subject.MembershipID, subject.OwnerID,
					subject.CredentialID, subject.CredentialKeyFingerprint, code.Resource, code.ExpiresAt, now).Error
			}))
			return code
		}
		prepareTestKeyPreview(t, ctx, repo, request, csrf, code, now)
	}
	require.NoError(t, repo.ConsumeAuthRequestForCode(ctx, request.RequestHash, request.BrowserBindingHash, csrf, code, now))
	return code
}

func issueOAuthASTestGrant(t *testing.T, ctx context.Context, repo *oauthASRepository, clientID string, subject domain.OAuthGrantSubject) (*domain.OAuthGrant, accessservice.OAuthTokenIssue) {
	t.Helper()
	now := time.Now().UTC()
	code := createOAuthASTestCode(t, ctx, repo, clientID, subject, now)
	issue := newOAuthASTestIssue(uuid.New(), now)
	grant, err := repo.RedeemAuthorizationCode(ctx, code.CodeHash, now, acceptOAuthASCode, issue)
	require.NoError(t, err)
	return grant, issue
}

type oauthASFamilyState struct {
	Revoked       bool
	Reason        string
	ActiveAccess  int64
	ActiveRefresh int64
	Access        int64
	Refresh       int64
}

func readOAuthASFamily(t *testing.T, ctx context.Context, adminDB *gorm.DB, rls *storagepostgres.RLS, grantID uuid.UUID) oauthASFamilyState {
	t.Helper()
	var state oauthASFamilyState
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`
			SELECT g.revoked_at IS NOT NULL, g.revoked_reason,
			       (SELECT count(*) FROM oauth_access_tokens a WHERE a.grant_id = g.id AND a.revoked_at IS NULL),
			       (SELECT count(*) FROM oauth_refresh_tokens r WHERE r.grant_id = g.id AND r.revoked_at IS NULL),
			       (SELECT count(*) FROM oauth_access_tokens a WHERE a.grant_id = g.id),
			       (SELECT count(*) FROM oauth_refresh_tokens r WHERE r.grant_id = g.id)
			FROM oauth_grants g
			WHERE g.id = $1
		`, grantID).Row().Scan(&state.Revoked, &state.Reason, &state.ActiveAccess, &state.ActiveRefresh, &state.Access, &state.Refresh)
	}))
	return state
}

func requireOAuthASFamilyRevoked(t *testing.T, ctx context.Context, adminDB *gorm.DB, rls *storagepostgres.RLS, grantID uuid.UUID, reason string) {
	t.Helper()
	state := readOAuthASFamily(t, ctx, adminDB, rls, grantID)
	require.True(t, state.Revoked)
	require.Equal(t, reason, state.Reason)
	require.Zero(t, state.ActiveAccess)
	require.Zero(t, state.ActiveRefresh)
	require.Positive(t, state.Access)
	require.Positive(t, state.Refresh)
}

func requireOAuthASFamilyActive(t *testing.T, ctx context.Context, adminDB *gorm.DB, rls *storagepostgres.RLS, grantID uuid.UUID) {
	t.Helper()
	state := readOAuthASFamily(t, ctx, adminDB, rls, grantID)
	require.False(t, state.Revoked)
	require.Empty(t, state.Reason)
	require.Equal(t, state.Access, state.ActiveAccess)
	require.Equal(t, state.Refresh, state.ActiveRefresh)
	require.Positive(t, state.ActiveAccess)
}

func countOAuthASRows(t *testing.T, ctx context.Context, adminDB *gorm.DB, rls *storagepostgres.RLS, query string, args ...any) int64 {
	t.Helper()
	var count int64
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(query, args...).Row().Scan(&count)
	}))
	return count
}

func TestOAuthASAuthRequestBindingWithoutTeamForeignKey(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	repo := NewOAuthASRepository(appDB, rls)
	clientID := createOAuthASTestClient(t, ctx, repo)
	teamID := createLedgerTeam(t, adminDB, rls, "oauth-request-team")
	subject := oauthASTeamKeySubject(t, ctx, adminDB, rls, teamID, createLedgerProfile(t, adminDB, rls, teamID, "oauth-request-key"))
	now := time.Now().UTC()

	// A pre-scoped request may name any UUID; no foreign key reveals team existence.
	unknownTeam := uuid.New()
	request := newOAuthASTestRequest(clientID, "https://memory.example.test/teams/"+unknownTeam.String()+"/mcp", now)
	request.RequestedTeamID = &unknownTeam
	require.NoError(t, repo.CreateAuthRequest(ctx, request))

	missing, err := repo.GetAuthRequest(ctx, oauthASTestHash(), request.BrowserBindingHash, now)
	require.NoError(t, err)
	require.Nil(t, missing)
	_, err = repo.GetAuthRequest(ctx, request.RequestHash, oauthASTestHash(), now)
	require.ErrorIs(t, err, domain.ErrOAuthBrowserMismatch)
	_, err = repo.GetAuthRequest(ctx, request.RequestHash, request.BrowserBindingHash, request.ExpiresAt)
	require.ErrorIs(t, err, domain.ErrOAuthRecordExpired)
	found, err := repo.GetAuthRequest(ctx, request.RequestHash, request.BrowserBindingHash, now)
	require.NoError(t, err)
	require.NotNil(t, found)
	require.Equal(t, unknownTeam, *found.RequestedTeamID)
	require.Equal(t, request.RequestedScopes, found.RequestedScopes)
	require.Empty(t, found.CSRFHash)

	csrf := oauthASTestHash()
	require.ErrorIs(t, repo.SetAuthRequestCSRF(ctx, oauthASTestHash(), request.BrowserBindingHash, csrf, now), domain.ErrOAuthRecordNotFound)
	require.ErrorIs(t, repo.SetAuthRequestCSRF(ctx, request.RequestHash, oauthASTestHash(), csrf, now), domain.ErrOAuthBrowserMismatch)
	require.ErrorIs(t, repo.SetAuthRequestCSRF(ctx, request.RequestHash, request.BrowserBindingHash, csrf, request.ExpiresAt), domain.ErrOAuthRecordExpired)
	require.NoError(t, repo.SetAuthRequestCSRF(ctx, request.RequestHash, request.BrowserBindingHash, csrf, now))
	_, err = repo.DeleteAuthRequest(ctx, request.RequestHash, request.BrowserBindingHash, oauthASTestHash(), now)
	require.ErrorIs(t, err, domain.ErrOAuthRecordNotFound)

	// A code that differs from the approved request rolls back and keeps the request.
	code := newOAuthASTestCode(request, subject, now)
	require.ErrorIs(t, repo.ConsumeAuthRequestForCode(ctx, request.RequestHash, request.BrowserBindingHash, csrf, code, now), domain.ErrOAuthRecordNotFound)
	prepareTestKeyPreview(t, ctx, repo, request, csrf, code, now)
	code.RedirectURI = "http://127.0.0.1:43124/other"
	require.ErrorIs(t, repo.ConsumeAuthRequestForCode(ctx, request.RequestHash, request.BrowserBindingHash, csrf, code, now), domain.ErrOAuthRecordNotFound)
	stillPending, err := repo.GetAuthRequest(ctx, request.RequestHash, request.BrowserBindingHash, now)
	require.NoError(t, err)
	require.NotNil(t, stillPending)

	code.RedirectURI = request.RedirectURI
	require.NoError(t, repo.ConsumeAuthRequestForCode(ctx, request.RequestHash, request.BrowserBindingHash, csrf, code, now))
	consumed, err := repo.GetAuthRequest(ctx, request.RequestHash, request.BrowserBindingHash, now)
	require.NoError(t, err)
	require.Nil(t, consumed)
	require.ErrorIs(t, repo.ConsumeAuthRequestForCode(ctx, request.RequestHash, request.BrowserBindingHash, csrf, newOAuthASTestCode(request, subject, now), now), domain.ErrOAuthRecordNotFound)

	denied := newOAuthASTestRequest(clientID, oauthASTestResource, now)
	require.NoError(t, repo.CreateAuthRequest(ctx, denied))
	deniedCSRF := oauthASTestHash()
	require.NoError(t, repo.SetAuthRequestCSRF(ctx, denied.RequestHash, denied.BrowserBindingHash, deniedCSRF, now))
	deleted, err := repo.DeleteAuthRequest(ctx, denied.RequestHash, denied.BrowserBindingHash, deniedCSRF, now)
	require.NoError(t, err)
	require.Equal(t, denied.State, deleted.State)
	require.Equal(t, denied.RedirectURI, deleted.RedirectURI)

	// Forced system-only RLS hides every oauth row from a team transaction.
	var visible int64
	require.NoError(t, rls.WithTeamTx(ctx, appDB, teamID, func(tx *gorm.DB) error {
		return tx.Raw(`
			SELECT (SELECT count(*) FROM oauth_clients) + (SELECT count(*) FROM oauth_auth_requests)
			     + (SELECT count(*) FROM oauth_authorization_codes)
		`).Row().Scan(&visible)
	}))
	require.Zero(t, visible)
	require.Equal(t, int64(1), countOAuthASRows(t, ctx, adminDB, rls, `SELECT count(*) FROM oauth_authorization_codes WHERE code_hash = $1`, code.CodeHash))
}

func TestOAuthASCodeRedemptionReplayRevokesFamily(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	repo := NewOAuthASRepository(appDB, rls)
	clientID := createOAuthASTestClient(t, ctx, repo)
	teamID := createLedgerTeam(t, adminDB, rls, "oauth-code-team")
	subject := oauthASTeamKeySubject(t, ctx, adminDB, rls, teamID, createLedgerProfile(t, adminDB, rls, teamID, "oauth-code-key"))
	now := time.Now().UTC()
	code := createOAuthASTestCode(t, ctx, repo, clientID, subject, now)

	_, err := repo.RedeemAuthorizationCode(ctx, oauthASTestHash(), now, acceptOAuthASCode, newOAuthASTestIssue(uuid.New(), now))
	require.ErrorIs(t, err, domain.ErrOAuthRecordNotFound)
	_, err = repo.RedeemAuthorizationCode(ctx, code.CodeHash, code.ExpiresAt, acceptOAuthASCode, newOAuthASTestIssue(uuid.New(), now))
	require.ErrorIs(t, err, domain.ErrOAuthRecordExpired)
	rejected := errors.New("pkce verifier mismatch")
	_, err = repo.RedeemAuthorizationCode(ctx, code.CodeHash, now, func(domain.OAuthAuthorizationCode) error { return rejected }, newOAuthASTestIssue(uuid.New(), now))
	require.Equal(t, rejected, err, "validation errors pass through unchanged")

	issue := newOAuthASTestIssue(uuid.New(), now)
	var validated domain.OAuthAuthorizationCode
	grant, err := repo.RedeemAuthorizationCode(ctx, code.CodeHash, now, func(value domain.OAuthAuthorizationCode) error {
		validated = value
		return nil
	}, issue)
	require.NoError(t, err)
	require.Nil(t, validated.UsedAt, "rejected validation must not consume the code")
	require.Equal(t, subject, validated.Subject)
	require.Equal(t, issue.GrantID, grant.ID)
	require.Equal(t, clientID, grant.ClientID)
	require.Equal(t, "OAuth test client", grant.ClientName)
	require.Equal(t, subject, grant.Subject)
	require.Equal(t, oauthASTestResource, grant.Resource)
	require.Equal(t, []string{"read", "write"}, grant.Scopes)
	require.Nil(t, grant.RevokedAt)
	require.WithinDuration(t, issue.GrantExpiresAt, grant.ExpiresAt, time.Millisecond)

	token, tokenGrant, err := repo.GetAccessTokenGrant(ctx, issue.AccessToken.TokenHash)
	require.NoError(t, err)
	require.Equal(t, grant.ID, token.GrantID)
	require.Nil(t, token.RevokedAt)
	require.Equal(t, grant.ID, tokenGrant.ID)
	require.Equal(t, "OAuth test client", tokenGrant.ClientName)
	missingToken, missingGrant, err := repo.GetAccessTokenGrant(ctx, oauthASTestHash())
	require.NoError(t, err)
	require.Nil(t, missingToken)
	require.Nil(t, missingGrant)

	replayed, err := repo.RedeemAuthorizationCode(ctx, code.CodeHash, now.Add(time.Second), acceptOAuthASCode, newOAuthASTestIssue(uuid.New(), now))
	require.ErrorIs(t, err, domain.ErrOAuthCodeReplayed)
	require.Equal(t, grant.ID, replayed.ID)
	require.NotNil(t, replayed.RevokedAt)
	require.Equal(t, domain.OAuthRevokedCodeReplay, replayed.RevokedReason)
	// The replay revocation committed even though the call reported an error.
	requireOAuthASFamilyRevoked(t, ctx, adminDB, rls, grant.ID, domain.OAuthRevokedCodeReplay)
}

func TestOAuthASConcurrentCodeRedemptionSucceedsOnce(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	repo := NewOAuthASRepository(appDB, rls)
	clientID := createOAuthASTestClient(t, ctx, repo)
	teamID := createLedgerTeam(t, adminDB, rls, "oauth-concurrent-team")
	subject := oauthASTeamKeySubject(t, ctx, adminDB, rls, teamID, createLedgerProfile(t, adminDB, rls, teamID, "oauth-concurrent-key"))
	now := time.Now().UTC()
	code := createOAuthASTestCode(t, ctx, repo, clientID, subject, now)

	const attempts = 8
	start := make(chan struct{})
	results := make([]error, attempts)
	grantIDs := make([]uuid.UUID, attempts)
	var wg sync.WaitGroup
	for i := range attempts {
		issue := newOAuthASTestIssue(uuid.New(), now)
		grantIDs[i] = issue.GrantID
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, results[i] = repo.RedeemAuthorizationCode(ctx, code.CodeHash, now, acceptOAuthASCode, issue)
		}()
	}
	close(start)
	wg.Wait()

	var winner uuid.UUID
	for i, err := range results {
		if err == nil {
			require.Equal(t, uuid.Nil, winner, "only one concurrent redemption may succeed")
			winner = grantIDs[i]
			continue
		}
		require.ErrorIs(t, err, domain.ErrOAuthCodeReplayed)
	}
	require.NotEqual(t, uuid.Nil, winner)
	require.Equal(t, int64(1), countOAuthASRows(t, ctx, adminDB, rls, `SELECT count(*) FROM oauth_grants WHERE client_id = $1`, clientID))
	// Every losing attempt is a replay of a consumed code, so the family is revoked.
	requireOAuthASFamilyRevoked(t, ctx, adminDB, rls, winner, domain.OAuthRevokedCodeReplay)
}

func TestOAuthASRefreshRotationReplayRevokesFamily(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	repo := NewOAuthASRepository(appDB, rls)
	clientID := createOAuthASTestClient(t, ctx, repo)
	teamID := createLedgerTeam(t, adminDB, rls, "oauth-refresh-team")
	subject := oauthASTeamKeySubject(t, ctx, adminDB, rls, teamID, createLedgerProfile(t, adminDB, rls, teamID, "oauth-refresh-key"))
	grant, issued := issueOAuthASTestGrant(t, ctx, repo, clientID, subject)
	now := time.Now().UTC().Add(time.Minute)

	_, err := repo.RotateRefreshToken(ctx, oauthASTestHash(), now, acceptOAuthASRefresh, newOAuthASTestIssue(uuid.Nil, now))
	require.ErrorIs(t, err, domain.ErrOAuthRecordNotFound)
	rejected := errors.New("backing key fingerprint changed")
	_, err = repo.RotateRefreshToken(ctx, issued.RefreshToken.TokenHash, now, func(domain.OAuthGrant, domain.OAuthRefreshToken) error { return rejected }, newOAuthASTestIssue(uuid.Nil, now))
	require.Equal(t, rejected, err, "validation errors pass through unchanged")

	first := newOAuthASTestIssue(uuid.Nil, now)
	first.Scopes = []string{"read"}
	var seen domain.OAuthRefreshToken
	rotated, err := repo.RotateRefreshToken(ctx, issued.RefreshToken.TokenHash, now, func(_ domain.OAuthGrant, refresh domain.OAuthRefreshToken) error {
		seen = refresh
		return nil
	}, first)
	require.NoError(t, err)
	require.Equal(t, issued.RefreshToken.ID, seen.ID)
	require.Nil(t, seen.UsedAt, "rejected validation must not consume the refresh token")
	require.Equal(t, grant.ID, rotated.ID)
	require.Equal(t, []string{"read"}, rotated.Scopes)
	require.WithinDuration(t, first.GrantExpiresAt, rotated.ExpiresAt, time.Millisecond)
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		var used bool
		var replacedBy, parent uuid.UUID
		if err := tx.Raw(`SELECT used_at IS NOT NULL, replaced_by_token_id FROM oauth_refresh_tokens WHERE id = $1`, issued.RefreshToken.ID).Row().Scan(&used, &replacedBy); err != nil {
			return err
		}
		if err := tx.Raw(`SELECT parent_token_id FROM oauth_refresh_tokens WHERE id = $1`, first.RefreshToken.ID).Row().Scan(&parent); err != nil {
			return err
		}
		require.True(t, used)
		require.Equal(t, first.RefreshToken.ID, replacedBy)
		require.Equal(t, issued.RefreshToken.ID, parent)
		return nil
	}))

	second := newOAuthASTestIssue(uuid.Nil, now)
	rotatedAgain, err := repo.RotateRefreshToken(ctx, first.RefreshToken.TokenHash, now.Add(time.Second), acceptOAuthASRefresh, second)
	require.NoError(t, err)
	require.Equal(t, []string{"read"}, rotatedAgain.Scopes, "omitted scopes keep the narrowed grant")
	_, err = repo.RotateRefreshToken(ctx, second.RefreshToken.TokenHash, second.RefreshToken.ExpiresAt, acceptOAuthASRefresh, newOAuthASTestIssue(uuid.Nil, now))
	require.ErrorIs(t, err, domain.ErrOAuthRecordExpired)
	requireOAuthASFamilyActive(t, ctx, adminDB, rls, grant.ID)

	replayed, err := repo.RotateRefreshToken(ctx, issued.RefreshToken.TokenHash, now.Add(2*time.Second), acceptOAuthASRefresh, newOAuthASTestIssue(uuid.Nil, now))
	require.ErrorIs(t, err, domain.ErrOAuthRefreshReplayed)
	require.Equal(t, grant.ID, replayed.ID)
	require.Equal(t, domain.OAuthRevokedRefreshReplay, replayed.RevokedReason)
	requireOAuthASFamilyRevoked(t, ctx, adminDB, rls, grant.ID, domain.OAuthRevokedRefreshReplay)
	state := readOAuthASFamily(t, ctx, adminDB, rls, grant.ID)
	require.Equal(t, int64(3), state.Access)
	require.Equal(t, int64(3), state.Refresh)

	revoked, err := repo.RotateRefreshToken(ctx, second.RefreshToken.TokenHash, now.Add(3*time.Second), acceptOAuthASRefresh, newOAuthASTestIssue(uuid.Nil, now))
	require.ErrorIs(t, err, domain.ErrOAuthGrantRevoked)
	require.Equal(t, grant.ID, revoked.ID)
}

func TestOAuthASLifecycleRevocationUnderForcedRLS(t *testing.T) {
	t.Run("retire legacy grants", testRetireLegacyGrants)
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	repo := NewOAuthASRepository(appDB, rls)
	clientID := createOAuthASTestClient(t, ctx, repo)
	teamID := createLedgerTeam(t, adminDB, rls, "oauth-lifecycle-team")
	otherTeamID := createLedgerTeam(t, adminDB, rls, "oauth-lifecycle-other-team")
	rotateKey := createLedgerProfile(t, adminDB, rls, teamID, "oauth-rotate-key")
	revokeKey := createLedgerProfile(t, adminDB, rls, teamID, "oauth-revoke-key")
	retireKey := createLedgerProfile(t, adminDB, rls, teamID, "oauth-retire-key")
	controlKey := createLedgerProfile(t, adminDB, rls, teamID, "oauth-control-key")
	otherKey := createLedgerProfile(t, adminDB, rls, otherTeamID, "oauth-other-team-key")
	t.Run("recall_rechecks_original_access_token", func(t *testing.T) {
		credential := createLedgerProfile(t, adminDB, rls, teamID, "recall-original-token")
		checkRecallReadOAuthWithdrawal(t, adminDB, appDB, rls, teamID, credential, clientID, repo)
	})
	t.Run("owner reading changed after preview", func(t *testing.T) {
		team := uuid.MustParse(teamID)
		issuer := createLedgerSSOIdentity(t, adminDB, rls, team)
		keys := NewCredentialRepository(appDB, rls, nil)
		key := createOwnedCredential(t, keys, team, issuer, "preview-drift")
		subject := oauthASTeamKeySubject(t, ctx, adminDB, rls, teamID, key.ID.String())
		now := time.Now().UTC()
		request := newOAuthASTestRequest(clientID, oauthASTestResource, now)
		require.NoError(t, repo.CreateAuthRequest(ctx, request))
		csrf := oauthASTestHash()
		require.NoError(t, repo.SetAuthRequestCSRF(ctx, request.RequestHash, request.BrowserBindingHash, csrf, now))
		code := newOAuthASTestCode(request, subject, now)
		prepareTestKeyPreview(t, ctx, repo, request, csrf, code, now)
		svc := accessservice.NewCredentialService(keys, nil, audit.New(auditpostgres.NewStore(appDB, rls)), nil)
		enabled, err := svc.SetOwnerReading(employeeTestContext(t, keys, team, issuer), team, key.ID, key.ReadRevision, true, "", "")
		require.NoError(t, err)
		consume := func() error {
			return repo.ConsumeAuthRequestForCode(ctx, request.RequestHash, request.BrowserBindingHash, csrf, code, now)
		}
		require.ErrorIs(t, consume(), domain.ErrOAuthRecordNotFound)
		prepareTestKeyPreview(t, ctx, repo, request, csrf, code, now)
		require.Equal(t, enabled.ReadRevision, code.KeyPreview.ReadRevision)
		require.True(t, code.KeyPreview.ReadOwnerNotes)
		require.NoError(t, consume())
	})
	t.Run("erasure invalidates a reviewed private generation", func(t *testing.T) {
		id := createLedgerProfile(t, adminDB, rls, teamID, "oauth-reviewed-generation")
		subject := oauthASTeamKeySubject(t, ctx, adminDB, rls, teamID, id)
		now := time.Now().UTC()
		request := newOAuthASTestRequest(clientID, oauthASTestResource, now)
		require.NoError(t, repo.CreateAuthRequest(ctx, request))
		csrf := oauthASTestHash()
		require.NoError(t, repo.SetAuthRequestCSRF(ctx, request.RequestHash, request.BrowserBindingHash, csrf, now))
		code := newOAuthASTestCode(request, subject, now)
		prepareTestKeyPreview(t, ctx, repo, request, csrf, code, now)
		store := privacypostgres.NewStore(appDB, rls)
		require.NoError(t, store.Prepare(ctx))
		_, created, err := store.RequestControlErasure(ctx, code.KeyPreview.PrivateSpace, strings.Repeat("c", 64), strings.Repeat("d", 64), "consent_drift")
		require.NoError(t, err)
		require.True(t, created)
		op, err := store.ClaimNext(ctx, "consent-drift", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, op)
		_, err = store.ExecuteClaim(ctx, op.ID, op.WorkerID, op.Fence, nil)
		require.NoError(t, err)
		consume := func() error {
			return repo.ConsumeAuthRequestForCode(ctx, request.RequestHash, request.BrowserBindingHash, csrf, code, now)
		}
		require.ErrorIs(t, consume(), domain.ErrOAuthRecordNotFound)
		old := code.KeyPreview.PrivateGeneration
		prepareTestKeyPreview(t, ctx, repo, request, csrf, code, now)
		require.Greater(t, code.KeyPreview.PrivateGeneration, old)
		require.NoError(t, consume())
	})
	rotateGrant, rotatingTokens := issueOAuthASTestGrant(t, ctx, repo, clientID, oauthASTeamKeySubject(t, ctx, adminDB, rls, teamID, rotateKey))
	revokeGrant, _ := issueOAuthASTestGrant(t, ctx, repo, clientID, oauthASTeamKeySubject(t, ctx, adminDB, rls, teamID, revokeKey))
	retireGrant, _ := issueOAuthASTestGrant(t, ctx, repo, clientID, oauthASTeamKeySubject(t, ctx, adminDB, rls, teamID, retireKey))
	controlGrant, _ := issueOAuthASTestGrant(t, ctx, repo, clientID, oauthASTeamKeySubject(t, ctx, adminDB, rls, teamID, controlKey))
	otherGrant, _ := issueOAuthASTestGrant(t, ctx, repo, clientID, oauthASTeamKeySubject(t, ctx, adminDB, rls, otherTeamID, otherKey))
	team := uuid.MustParse(teamID)
	other := uuid.MustParse(otherTeamID)
	reported := &oauthASRevocationRecorder{}
	credentials := NewCredentialRepository(appDB, rls, privacypostgres.NewCredentialDeletionRepository(appDB, rls).WithOAuthGrantRevocationObserver(reported)).
		WithOAuthGrantRevocationObserver(reported)
	teams := NewTeamRepository(appDB, rls).WithOAuthGrantRevocationObserver(reported)

	prefix := strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
	// Queue rotation at the grant lock before a refresh using the old key.
	race, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rotation, refresh := make(chan error, 1), make(chan error, 1)
	require.NoError(t, rls.WithSystemTx(race, adminDB, func(tx *gorm.DB) error {
		var pid int64
		if err := tx.Raw("SELECT pg_backend_pid() FROM oauth_grants WHERE id=? FOR UPDATE", rotateGrant.ID).Row().Scan(&pid); err != nil {
			return err
		}
		go func() {
			rotated, err := credentials.RotateForTeam(race, team, uuid.MustParse(rotateKey), "rotated-hash-"+prefix, prefix, prefix[:6], nil, accesscontract.Rotation{Revision: 1})
			if err == nil && rotated == nil {
				err = errors.New("rotation did not update the key")
			}
			rotation <- err
		}()
		blocked := waitForOAuthASBlockedBackend(t, race, adminDB, pid, rotation, "rotation")
		now := time.Now().UTC()
		go func() {
			_, err := repo.RotateRefreshToken(race, rotatingTokens.RefreshToken.TokenHash, now, acceptOAuthASRefresh, newOAuthASTestIssue(uuid.Nil, now))
			refresh <- err
		}()
		waitForOAuthASBlockedBackend(t, race, adminDB, blocked, refresh, "refresh behind rotation")
		return nil
	}))
	require.NoError(t, <-rotation)
	require.ErrorIs(t, <-refresh, domain.ErrOAuthGrantRevoked)
	requireOAuthASFamilyRevoked(t, ctx, adminDB, rls, rotateGrant.ID, domain.OAuthRevokedKeyRotated)
	reported.requireOnly(t, domain.OAuthGrantRevocation{GrantID: rotateGrant.ID, ClientID: clientID, TeamID: team, Reason: domain.OAuthRevokedKeyRotated})

	rows, err := credentials.RevokeForTeam(ctx, team, uuid.MustParse(revokeKey))
	require.NoError(t, err)
	require.Equal(t, int64(1), rows)
	requireOAuthASFamilyRevoked(t, ctx, adminDB, rls, revokeGrant.ID, domain.OAuthRevokedKeyRevoked)
	reported.requireOnly(t, domain.OAuthGrantRevocation{GrantID: revokeGrant.ID, ClientID: clientID, TeamID: team, Reason: domain.OAuthRevokedKeyRevoked})

	rows, err = credentials.DeleteForTeamWithAudit(ctx, team, uuid.MustParse(retireKey), accessservice.CredentialDeletionAuditInput{ActorRole: "control"})
	require.NoError(t, err)
	require.Equal(t, int64(1), rows)
	requireOAuthASFamilyRevoked(t, ctx, adminDB, rls, retireGrant.ID, domain.OAuthRevokedKeyRetired)
	reported.requireOnly(t, domain.OAuthGrantRevocation{GrantID: retireGrant.ID, ClientID: clientID, TeamID: team, Reason: domain.OAuthRevokedKeyRetired})

	requireOAuthASFamilyActive(t, ctx, adminDB, rls, controlGrant.ID)
	requireOAuthASFamilyActive(t, ctx, adminDB, rls, otherGrant.ID)

	require.NoError(t, deleteFixtureTeam(ctx, teams, other))
	require.Zero(t, countOAuthASRows(t, ctx, adminDB, rls, "SELECT count(*) FROM oauth_grants WHERE team_id=$1", other))
	requireOAuthASFamilyActive(t, ctx, adminDB, rls, controlGrant.ID)
	reported.requireOnly(t, domain.OAuthGrantRevocation{GrantID: otherGrant.ID, ClientID: clientID, TeamID: other, Reason: domain.OAuthRevokedTeamDeleted})

	require.NoError(t, deleteFixtureTeam(ctx, teams, team))
	require.Zero(t, countOAuthASRows(t, ctx, adminDB, rls, "SELECT count(*) FROM oauth_grants WHERE team_id=$1", team))
	// Only the still-active grant is reported; already-revoked families are not repeated.
	reported.requireOnly(t, domain.OAuthGrantRevocation{GrantID: controlGrant.ID, ClientID: clientID, TeamID: team, Reason: domain.OAuthRevokedTeamDeleted})

}

func TestOAuthASTeamHardDeleteRemovesOAuthRowsUnderForcedRLS(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	repo := NewOAuthASRepository(appDB, rls)
	clientID := createOAuthASTestClient(t, ctx, repo)
	teamID := createLedgerTeam(t, adminDB, rls, "oauth-hard-delete-team")
	otherTeamID := createLedgerTeam(t, adminDB, rls, "oauth-hard-delete-other-team")
	subject := oauthASTeamKeySubject(t, ctx, adminDB, rls, teamID, createLedgerProfile(t, adminDB, rls, teamID, "oauth-hard-delete-key"))
	otherSubject := oauthASTeamKeySubject(t, ctx, adminDB, rls, otherTeamID, createLedgerProfile(t, adminDB, rls, otherTeamID, "oauth-hard-delete-other-key"))
	grant, issued := issueOAuthASTestGrant(t, ctx, repo, clientID, subject)
	otherGrant, _ := issueOAuthASTestGrant(t, ctx, repo, clientID, otherSubject)
	now := time.Now().UTC()
	pendingCode := createOAuthASTestCode(t, ctx, repo, clientID, subject, now)
	team := uuid.MustParse(teamID)
	lockedRequest := newOAuthASTestRequest(clientID, "https://memory.example.test/teams/"+teamID+"/mcp", now)
	lockedRequest.RequestedTeamID = &team
	require.NoError(t, repo.CreateAuthRequest(ctx, lockedRequest))

	reported := &oauthASRevocationRecorder{}
	at := now.Add(time.Minute).Truncate(time.Microsecond)
	results := deleteDuringWrites(t, adminDB, NewTeamRepository(appDB, rls).WithOAuthGrantRevocationObserver(reported), team, "%FROM teams%FOR SHARE%", func(ctx context.Context) error {
		return repo.TouchGrantsLastUsed(ctx, []domain.OAuthGrantActivity{
			{GrantID: grant.ID, At: at}, {GrantID: otherGrant.ID, At: at}, {GrantID: uuid.New(), At: at},
		})
	}, func(ctx context.Context) error {
		_, err := repo.RedeemAuthorizationCode(ctx, pendingCode.CodeHash, now, acceptOAuthASCode, newOAuthASTestIssue(uuid.New(), now))
		return err
	}, func(ctx context.Context) error {
		_, err := repo.RotateRefreshToken(ctx, issued.RefreshToken.TokenHash, now, acceptOAuthASRefresh, newOAuthASTestIssue(uuid.Nil, now))
		return err
	}, func(ctx context.Context) error {
		_, err := repo.RevokeGrant(ctx, grant.ID, domain.OAuthRevokedTeamDeleted, now)
		return err
	})
	require.NoError(t, results[0])
	require.ErrorIs(t, results[1], domain.ErrOAuthRecordNotFound)
	require.ErrorIs(t, results[2], domain.ErrOAuthRecordNotFound)
	require.NoError(t, results[3])
	require.EqualValues(t, 1, countOAuthASRows(t, ctx, adminDB, rls, "SELECT count(*) FROM oauth_grants WHERE id=$1 AND last_used_at=$2", otherGrant.ID, at))
	reported.requireOnly(t, domain.OAuthGrantRevocation{GrantID: grant.ID, ClientID: clientID, TeamID: team, Reason: domain.OAuthRevokedTeamDeleted})

	require.Zero(t, countOAuthASRows(t, ctx, adminDB, rls, `SELECT count(*) FROM oauth_grants WHERE team_id = $1`, team))
	require.Zero(t, countOAuthASRows(t, ctx, adminDB, rls, `SELECT count(*) FROM oauth_authorization_codes WHERE team_id = $1 OR code_hash = $2`, team, pendingCode.CodeHash))
	require.Zero(t, countOAuthASRows(t, ctx, adminDB, rls, `SELECT count(*) FROM oauth_auth_requests WHERE requested_team_id = $1`, team))
	require.Zero(t, countOAuthASRows(t, ctx, adminDB, rls, `
		SELECT (SELECT count(*) FROM oauth_access_tokens WHERE grant_id = $1) + (SELECT count(*) FROM oauth_refresh_tokens WHERE grant_id = $1)
	`, grant.ID))
	require.Zero(t, countOAuthASRows(t, ctx, adminDB, rls, `SELECT count(*) FROM teams WHERE id = $1`, team))
	requireOAuthASFamilyActive(t, ctx, adminDB, rls, otherGrant.ID)
}

func TestOAuthASSSOProviderDisableRevokesSSOGrants(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	repo := NewOAuthASRepository(appDB, rls)
	reported := &oauthASRevocationRecorder{}
	ssoRepo := NewSSORepository(appDB, rls).WithOAuthGrantRevocationObserver(reported)
	clientID := createOAuthASTestClient(t, ctx, repo)
	teamID := createLedgerTeam(t, adminDB, rls, "oauth-sso-team")
	disabledSubject, disabledProvider := oauthASSSOSubject(t, ctx, ssoRepo, teamID, "disable")
	retiredSubject, retiredProvider := oauthASSSOSubject(t, ctx, ssoRepo, teamID, "retire")
	disabledGrant, _ := issueOAuthASTestGrant(t, ctx, repo, clientID, disabledSubject)
	retiredGrant, _ := issueOAuthASTestGrant(t, ctx, repo, clientID, retiredSubject)
	keyGrant, _ := issueOAuthASTestGrant(t, ctx, repo, clientID, oauthASTeamKeySubject(t, ctx, adminDB, rls, teamID, createLedgerProfile(t, adminDB, rls, teamID, "oauth-sso-control-key")))

	disabledProvider.Enabled = false
	require.NoError(t, ssoRepo.UpdateProvider(ctx, disabledProvider))
	requireOAuthASFamilyRevoked(t, ctx, adminDB, rls, disabledGrant.ID, domain.OAuthRevokedSSOProvider)
	requireOAuthASFamilyActive(t, ctx, adminDB, rls, retiredGrant.ID)
	requireOAuthASFamilyActive(t, ctx, adminDB, rls, keyGrant.ID)
	team := uuid.MustParse(teamID)
	reported.requireOnly(t, domain.OAuthGrantRevocation{GrantID: disabledGrant.ID, ClientID: clientID, TeamID: team, Reason: domain.OAuthRevokedSSOProvider})

	require.NoError(t, ssoRepo.DeleteProvider(ctx, retiredProvider.ID))
	requireOAuthASFamilyRevoked(t, ctx, adminDB, rls, retiredGrant.ID, domain.OAuthRevokedSSOProvider)
	requireOAuthASFamilyActive(t, ctx, adminDB, rls, keyGrant.ID)
	reported.requireOnly(t, domain.OAuthGrantRevocation{GrantID: retiredGrant.ID, ClientID: clientID, TeamID: team, Reason: domain.OAuthRevokedSSOProvider})

	t.Run("disable committed before grant insert", func(t *testing.T) {
		subject, provider := oauthASSSOSubject(t, ctx, ssoRepo, teamID, "race-committed")
		now := time.Now().UTC()
		code := createOAuthASTestCode(t, ctx, repo, clientID, subject, now)
		// validate runs inside the inserting transaction, after the code row is
		// locked and before the grant insert: exactly the race window.
		_, err := repo.RedeemAuthorizationCode(ctx, code.CodeHash, now, func(domain.OAuthAuthorizationCode) error {
			provider.Enabled = false
			return ssoRepo.UpdateProvider(ctx, provider)
		}, newOAuthASTestIssue(uuid.New(), now))
		require.ErrorIs(t, err, domain.ErrOAuthSSOProviderDisabled)
		require.Zero(t, countOAuthASRows(t, ctx, adminDB, rls, `SELECT count(*) FROM oauth_grants WHERE sso_provider_id = $1`, provider.ID))
		require.Equal(t, int64(1), countOAuthASRows(t, ctx, adminDB, rls, `SELECT count(*) FROM oauth_authorization_codes WHERE code_hash = $1 AND used_at IS NULL`, code.CodeHash), "the code is not consumed")
		reported.requireOnly(t)
	})

	t.Run("grant insert in flight when disable starts", func(t *testing.T) {
		subject, provider := oauthASSSOSubject(t, ctx, ssoRepo, teamID, "race-inflight")
		raceClientID := createOAuthASTestClient(t, ctx, repo)
		now := time.Now().UTC()
		// Created first: its rows reference the client and would park early.
		code := createOAuthASTestCode(t, ctx, repo, raceClientID, subject, now)
		issue := newOAuthASTestIssue(uuid.New(), now)

		raceCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		release := make(chan struct{})
		var releaseOnce sync.Once
		var workers sync.WaitGroup
		// On any failure, unblock and cancel so no parked session outlives the test.
		t.Cleanup(func() {
			releaseOnce.Do(func() { close(release) })
			cancel()
			workers.Wait()
		})

		blockerPID := make(chan int64, 1)
		blockerDone := make(chan error, 1)
		workers.Add(1)
		go func() {
			defer workers.Done()
			blockerDone <- rls.WithSystemTx(raceCtx, adminDB, func(tx *gorm.DB) error {
				var pid int64
				if err := tx.Raw(`SELECT pg_backend_pid() FROM oauth_clients WHERE client_id = $1 FOR UPDATE`, raceClientID).Row().Scan(&pid); err != nil {
					return err
				}
				blockerPID <- pid
				<-release
				return nil
			})
		}()
		var blocker int64
		select {
		case blocker = <-blockerPID:
		case err := <-blockerDone:
			t.Fatalf("client row blocker failed: %v", err)
		}

		redeemDone := make(chan error, 1)
		workers.Add(1)
		go func() {
			defer workers.Done()
			_, err := repo.RedeemAuthorizationCode(raceCtx, code.CodeHash, now, acceptOAuthASCode, issue)
			redeemDone <- err
		}()
		// The redeem holds the provider FOR SHARE and parks on the grant insert's
		// client foreign-key check.
		redeemPID := waitForOAuthASBlockedBackend(t, raceCtx, adminDB, blocker, redeemDone, "grant insert")

		disableDone := make(chan error, 1)
		workers.Add(1)
		go func() {
			defer workers.Done()
			provider.Enabled = false
			disableDone <- ssoRepo.UpdateProvider(raceCtx, provider)
		}()
		// A wrong lock mode or an unlocked re-check would let the disable finish here.
		waitForOAuthASBlockedBackend(t, raceCtx, adminDB, redeemPID, disableDone, "provider disable")

		releaseOnce.Do(func() { close(release) })
		require.NoError(t, <-blockerDone)
		require.NoError(t, <-redeemDone, "the in-flight grant commits; no deadlock")
		require.NoError(t, <-disableDone, "the waiting disable completes; no deadlock")
		requireOAuthASFamilyRevoked(t, ctx, adminDB, rls, issue.GrantID, domain.OAuthRevokedSSOProvider)
		reported.requireOnly(t, domain.OAuthGrantRevocation{GrantID: issue.GrantID, ClientID: raceClientID, TeamID: team, Reason: domain.OAuthRevokedSSOProvider})
	})
}

// waitForOAuthASBlockedBackend polls until a backend is waiting on a lock held
// by blockerPID and returns its PID. It fails at once if the watched operation
// finishes instead, and at the context deadline if it never waits.
func waitForOAuthASBlockedBackend(t *testing.T, ctx context.Context, adminDB *gorm.DB, blockerPID int64, done <-chan error, label string) int64 {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		var pids []int64
		require.NoError(t, adminDB.WithContext(ctx).Raw(`
			SELECT pid FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))
		`, blockerPID).Scan(&pids).Error)
		if len(pids) == 1 {
			return pids[0]
		}
		require.LessOrEqual(t, len(pids), 1, "%s: unexpected backends waiting on %d", label, blockerPID)
		select {
		case err := <-done:
			t.Fatalf("%s finished without waiting on backend %d: %v", label, blockerPID, err)
		case <-ctx.Done():
			t.Fatalf("%s never waited on backend %d: %v", label, blockerPID, ctx.Err())
		case <-ticker.C:
		}
	}
}

// oauthASRevocationRecorder captures what lifecycle adapters report after commit.
type oauthASRevocationRecorder struct {
	reported []domain.OAuthGrantRevocation
}

func (r *oauthASRevocationRecorder) ObserveOAuthGrantsRevoked(_ context.Context, revoked []domain.OAuthGrantRevocation) {
	r.reported = append(r.reported, revoked...)
}

// requireOnly asserts the reports since the last check, then clears them.
func (r *oauthASRevocationRecorder) requireOnly(t *testing.T, want ...domain.OAuthGrantRevocation) {
	t.Helper()
	require.ElementsMatch(t, want, r.reported)
	r.reported = nil
}

func TestOAuthASOwnerFilteredGrantsIsolateOwners(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	repo := NewOAuthASRepository(appDB, rls)
	clientID := createOAuthASTestClient(t, ctx, repo)
	teamID := createLedgerTeam(t, adminDB, rls, "oauth-owner-team")
	team := uuid.MustParse(teamID)
	keyA := createLedgerProfile(t, adminDB, rls, teamID, "oauth-owner-a")
	keyB := createLedgerProfile(t, adminDB, rls, teamID, "oauth-owner-b")
	subjectA := oauthASTeamKeySubject(t, ctx, adminDB, rls, teamID, keyA)
	subjectS, _ := oauthASSSOSubject(t, ctx, NewSSORepository(appDB, rls), teamID, "owner")
	grantA, _ := issueOAuthASTestGrant(t, ctx, repo, clientID, subjectA)
	grantA2, _ := issueOAuthASTestGrant(t, ctx, repo, clientID, subjectA)
	grantB, _ := issueOAuthASTestGrant(t, ctx, repo, clientID, oauthASTeamKeySubject(t, ctx, adminDB, rls, teamID, keyB))
	grantS, _ := issueOAuthASTestGrant(t, ctx, repo, clientID, subjectS)
	now := time.Now().UTC()
	credentialA, credentialB := uuid.MustParse(keyA), uuid.MustParse(keyB)
	ownerA := domain.OAuthGrantOwnerFilter{TeamID: team, AuthSource: domain.OAuthAuthSourceTeamKey, CredentialID: &credentialA}
	ownerB := domain.OAuthGrantOwnerFilter{TeamID: team, AuthSource: domain.OAuthAuthSourceTeamKey, CredentialID: &credentialB}
	ownerS := domain.OAuthGrantOwnerFilter{TeamID: team, AuthSource: domain.OAuthAuthSourceSSO, IdentityID: &subjectS.IdentityID}

	listed, err := repo.ListOwnedGrants(ctx, ownerA, now)
	require.NoError(t, err)
	require.Len(t, listed, 2)
	require.ElementsMatch(t, []uuid.UUID{grantA.ID, grantA2.ID}, []uuid.UUID{listed[0].ID, listed[1].ID})
	require.Equal(t, "OAuth test client", listed[0].ClientName)
	listed, err = repo.ListOwnedGrants(ctx, ownerS, now)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, grantS.ID, listed[0].ID)

	// Another owner's grant, another auth source, or another team is a uniform miss.
	for _, filter := range []domain.OAuthGrantOwnerFilter{
		ownerA,
		{TeamID: team, AuthSource: domain.OAuthAuthSourceSSO, IdentityID: &credentialB},
		{TeamID: uuid.New(), AuthSource: domain.OAuthAuthSourceTeamKey, CredentialID: &credentialB},
	} {
		revoked, err := repo.RevokeOwnedGrant(ctx, filter, grantB.ID, domain.OAuthRevokedByUser, now)
		require.NoError(t, err)
		require.Nil(t, revoked)
	}
	requireOAuthASFamilyActive(t, ctx, adminDB, rls, grantB.ID)
	revoked, err := repo.RevokeOwnedGrant(ctx, ownerS, grantA.ID, domain.OAuthRevokedByUser, now)
	require.NoError(t, err)
	require.Nil(t, revoked)

	revoked, err = repo.RevokeOwnedGrant(ctx, ownerA, grantA.ID, domain.OAuthRevokedByUser, now)
	require.NoError(t, err)
	require.Equal(t, grantA.ID, revoked.ID)
	require.Equal(t, domain.OAuthRevokedByUser, revoked.RevokedReason)
	requireOAuthASFamilyRevoked(t, ctx, adminDB, rls, grantA.ID, domain.OAuthRevokedByUser)
	revoked, err = repo.RevokeOwnedGrant(ctx, ownerA, grantA.ID, domain.OAuthRevokedByUser, now)
	require.NoError(t, err)
	require.Nil(t, revoked, "an inactive grant is not revocable again")
	listed, err = repo.ListOwnedGrants(ctx, ownerA, now)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, grantA2.ID, listed[0].ID)
	listed, err = repo.ListOwnedGrants(ctx, ownerB, now)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	_, err = repo.ListOwnedGrants(ctx, domain.OAuthGrantOwnerFilter{TeamID: team, AuthSource: domain.OAuthAuthSourceTeamKey}, now)
	require.Error(t, err, "an owner filter without an owner fails visibly")

	// Operator read model projects team and subject names for active grants only.
	active, total, err := repo.ListActiveGrants(ctx, &team, 10, 0, now)
	require.NoError(t, err)
	require.Equal(t, int64(3), total)
	require.Len(t, active, 3)
	names := map[uuid.UUID]string{}
	for _, grant := range active {
		require.Equal(t, "oauth-owner-team", grant.TeamName)
		names[grant.ID] = grant.SubjectDisplayName
	}
	require.Equal(t, map[uuid.UUID]string{grantA2.ID: "oauth-owner-a", grantB.ID: "oauth-owner-b", grantS.ID: "SSO owner"}, names)
	page, total, err := repo.ListActiveGrants(ctx, nil, 1, 1, now)
	require.NoError(t, err)
	require.Equal(t, int64(3), total)
	require.Len(t, page, 1)
	count, err := repo.CountActiveGrants(ctx, now)
	require.NoError(t, err)
	require.Equal(t, int64(3), count)

	later := now.Add(time.Hour).Truncate(time.Microsecond)
	require.NoError(t, repo.TouchGrantsLastUsed(ctx, []domain.OAuthGrantActivity{
		{GrantID: grantB.ID, At: later},
		{GrantID: grantB.ID, At: now},
	}))
	require.NoError(t, repo.TouchGrantsLastUsed(ctx, []domain.OAuthGrantActivity{{GrantID: grantB.ID, At: now}}))
	listed, err = repo.ListOwnedGrants(ctx, ownerB, now)
	require.NoError(t, err)
	require.NotNil(t, listed[0].LastUsedAt)
	require.True(t, later.Equal(*listed[0].LastUsedAt), "older activity must not move last_used_at backwards")
}

func TestOAuthASClientRegistrationRevocationAndPrune(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	repo := NewOAuthASRepository(appDB, rls)

	existing := countOAuthASRows(t, ctx, adminDB, rls, `SELECT count(*) FROM oauth_clients WHERE registration_kind = 'dcr'`)
	dcr := oauthASTestClient("Dynamic client")
	require.NoError(t, repo.CreateDCRClient(ctx, dcr, int(existing)+1))
	require.ErrorIs(t, repo.CreateDCRClient(ctx, oauthASTestClient("Over limit"), int(existing)+1), domain.ErrOAuthClientLimitReach)
	stored, err := repo.GetClient(ctx, dcr.ClientID)
	require.NoError(t, err)
	require.Equal(t, domain.OAuthRegistrationDCR, stored.RegistrationKind)
	require.Equal(t, domain.OAuthTokenEndpointAuthNone, stored.TokenEndpointAuthMethod)
	require.Equal(t, []string{oauthASTestRedirectURI}, stored.RedirectURIs)
	require.Empty(t, stored.Metadata)
	missing, err := repo.GetClient(ctx, "dmc_missing_"+uuid.NewString())
	require.NoError(t, err)
	require.Nil(t, missing)

	now := time.Now().UTC()
	metadataExpiry := now.Add(time.Hour)
	cimd := &domain.OAuthClient{
		ClientID: "https://client.example.test/" + uuid.NewString() + "/metadata.json", ClientName: "CIMD v1",
		RedirectURIs: []string{oauthASTestRedirectURI}, GrantTypes: []string{"authorization_code", "refresh_token"},
		ResponseTypes: []string{"code"}, Metadata: map[string]any{"client_name": "CIMD v1"}, MetadataExpiresAt: &metadataExpiry,
	}
	require.NoError(t, repo.UpsertCIMDClient(ctx, cimd))
	cimd.ClientName = "CIMD v2"
	cimd.Metadata = map[string]any{"client_name": "CIMD v2"}
	require.NoError(t, repo.UpsertCIMDClient(ctx, cimd))
	refreshed, err := repo.GetClient(ctx, cimd.ClientID)
	require.NoError(t, err)
	require.Equal(t, domain.OAuthRegistrationCIMD, refreshed.RegistrationKind)
	require.Equal(t, "CIMD v2", refreshed.ClientName)
	require.Equal(t, map[string]any{"client_name": "CIMD v2"}, refreshed.Metadata)
	require.Error(t, repo.UpsertCIMDClient(ctx, &domain.OAuthClient{ClientID: dcr.ClientID, ClientName: "takeover", RedirectURIs: []string{oauthASTestRedirectURI}}))
	unchanged, err := repo.GetClient(ctx, dcr.ClientID)
	require.NoError(t, err)
	require.Equal(t, domain.OAuthRegistrationDCR, unchanged.RegistrationKind)
	require.Equal(t, "Dynamic client", unchanged.ClientName)

	// RFC 7009 revocation acts only for the issuing client.
	teamID := createLedgerTeam(t, adminDB, rls, "oauth-revocation-team")
	subject := oauthASTeamKeySubject(t, ctx, adminDB, rls, teamID, createLedgerProfile(t, adminDB, rls, teamID, "oauth-revocation-key"))
	grant, issue := issueOAuthASTestGrant(t, ctx, repo, dcr.ClientID, subject)
	for _, clientID := range []string{"", cimd.ClientID} {
		revoked, err := repo.RevokeAccessToken(ctx, issue.AccessToken.TokenHash, clientID, now)
		require.NoError(t, err)
		require.Nil(t, revoked)
		revoked, err = repo.RevokeGrantByRefreshToken(ctx, issue.RefreshToken.TokenHash, clientID, domain.OAuthRevokedByClient, now)
		require.NoError(t, err)
		require.Nil(t, revoked)
	}
	requireOAuthASFamilyActive(t, ctx, adminDB, rls, grant.ID)
	accessGrant, err := repo.RevokeAccessToken(ctx, issue.AccessToken.TokenHash, dcr.ClientID, now)
	require.NoError(t, err)
	require.Equal(t, grant.ID, accessGrant.ID)
	require.Nil(t, accessGrant.RevokedAt, "access-token revocation leaves the grant active")
	token, _, err := repo.GetAccessTokenGrant(ctx, issue.AccessToken.TokenHash)
	require.NoError(t, err)
	require.NotNil(t, token.RevokedAt)
	familyGrant, err := repo.RevokeGrantByRefreshToken(ctx, issue.RefreshToken.TokenHash, dcr.ClientID, domain.OAuthRevokedByClient, now)
	require.NoError(t, err)
	require.Equal(t, domain.OAuthRevokedByClient, familyGrant.RevokedReason)
	requireOAuthASFamilyRevoked(t, ctx, adminDB, rls, grant.ID, domain.OAuthRevokedByClient)

	operatorGrant, _ := issueOAuthASTestGrant(t, ctx, repo, dcr.ClientID, subject)
	revoked, err := repo.RevokeGrant(ctx, operatorGrant.ID, domain.OAuthRevokedByOperator, now)
	require.NoError(t, err)
	require.Equal(t, domain.OAuthRevokedByOperator, revoked.RevokedReason)
	revoked, err = repo.RevokeGrant(ctx, operatorGrant.ID, domain.OAuthRevokedByOperator, now)
	require.NoError(t, err)
	require.Nil(t, revoked)

	// A CIMD client with expired metadata survives only while an active grant uses it.
	keptExpiry := now.Add(-time.Minute)
	kept := &domain.OAuthClient{
		ClientID: "https://client.example.test/" + uuid.NewString() + "/kept.json", ClientName: "Kept CIMD",
		RedirectURIs: []string{oauthASTestRedirectURI}, MetadataExpiresAt: &keptExpiry,
	}
	require.NoError(t, repo.UpsertCIMDClient(ctx, kept))
	longCode := createOAuthASTestCode(t, ctx, repo, kept.ClientID, subject, now)
	longIssue := newOAuthASTestIssue(uuid.New(), now)
	longIssue.RefreshToken.ExpiresAt = now.Add(120 * 24 * time.Hour)
	longIssue.GrantExpiresAt = longIssue.RefreshToken.ExpiresAt
	longGrant, err := repo.RedeemAuthorizationCode(ctx, longCode.CodeHash, now, acceptOAuthASCode, longIssue)
	require.NoError(t, err)
	unused := oauthASTestClient("Unused dynamic client")
	require.NoError(t, repo.CreateDCRClient(ctx, unused, oauthASTestMaxClients))
	pending := newOAuthASTestRequest(dcr.ClientID, oauthASTestResource, now)
	require.NoError(t, repo.CreateAuthRequest(ctx, pending))

	future := now.Add(62 * 24 * time.Hour)
	result, err := repo.Prune(ctx, future)
	require.NoError(t, err)
	require.GreaterOrEqual(t, result.AuthRequests, int64(1))
	require.GreaterOrEqual(t, result.Codes, int64(3))
	require.GreaterOrEqual(t, result.AccessTokens, int64(1))
	require.GreaterOrEqual(t, result.Grants, int64(2))
	require.GreaterOrEqual(t, result.Clients, int64(2))
	require.Zero(t, countOAuthASRows(t, ctx, adminDB, rls, `SELECT count(*) FROM oauth_auth_requests WHERE request_hash = $1`, pending.RequestHash))
	require.Zero(t, countOAuthASRows(t, ctx, adminDB, rls, `SELECT count(*) FROM oauth_grants WHERE id = ANY($1::uuid[])`, "{"+grant.ID.String()+","+operatorGrant.ID.String()+"}"))
	for clientID, want := range map[string]int64{dcr.ClientID: 1, unused.ClientID: 0, cimd.ClientID: 0, kept.ClientID: 1} {
		require.Equal(t, want, countOAuthASRows(t, ctx, adminDB, rls, `SELECT count(*) FROM oauth_clients WHERE client_id = $1`, clientID), clientID)
	}
	state := readOAuthASFamily(t, ctx, adminDB, rls, longGrant.ID)
	require.False(t, state.Revoked)
	require.Zero(t, state.Access, "expired access tokens are pruned")
	require.Equal(t, int64(1), state.ActiveRefresh)

	t.Run("keeps clients with retained grant history", func(t *testing.T) {
		now := time.Now().UTC()
		expired := now.Add(-time.Minute)
		history := &domain.OAuthClient{
			ClientID: "https://client.example.test/" + uuid.NewString() + "/history.json", ClientName: "History CIMD",
			RedirectURIs: []string{oauthASTestRedirectURI}, MetadataExpiresAt: &expired,
		}
		require.NoError(t, repo.UpsertCIMDClient(ctx, history))
		code := createOAuthASTestCode(t, ctx, repo, history.ClientID, subject, now)
		revokedGrant, err := repo.RedeemAuthorizationCode(ctx, code.CodeHash, now, acceptOAuthASCode, newOAuthASTestIssue(uuid.New(), now))
		require.NoError(t, err)
		_, err = repo.RevokeGrant(ctx, revokedGrant.ID, domain.OAuthRevokedByOperator, now)
		require.NoError(t, err)

		// A day later the revoked grant is inside its 30-day retention, so the
		// expired CIMD client must stay and the grant must not be cascaded away.
		result, err := repo.Prune(ctx, now.Add(24*time.Hour))
		require.NoError(t, err)
		require.GreaterOrEqual(t, result.ClientsRetainedForHistory, int64(1))
		require.Equal(t, int64(1), countOAuthASRows(t, ctx, adminDB, rls, `SELECT count(*) FROM oauth_clients WHERE client_id = $1`, history.ClientID))
		require.Equal(t, int64(1), countOAuthASRows(t, ctx, adminDB, rls, `SELECT count(*) FROM oauth_grants WHERE id = $1`, revokedGrant.ID))

		// After retention the grant and then its client go in the same pass.
		result, err = repo.Prune(ctx, now.Add(31*24*time.Hour))
		require.NoError(t, err)
		require.Zero(t, countOAuthASRows(t, ctx, adminDB, rls, `SELECT count(*) FROM oauth_grants WHERE id = $1`, revokedGrant.ID))
		require.Zero(t, countOAuthASRows(t, ctx, adminDB, rls, `SELECT count(*) FROM oauth_clients WHERE client_id = $1`, history.ClientID))
		require.Zero(t, result.ClientsRetainedForHistory)
	})
}

func testRetireLegacyGrants(t *testing.T) {
	// Use an independent disposable server because this case starts on v2.
	admin, app, rls, cleanup := setupLedgerWithInstaller(t, "", storagepostgres.RunV2Checkpoint)
	defer cleanup()
	ctx := t.Context()
	repo := NewOAuthASRepository(app, rls)
	client := createOAuthASTestClient(t, ctx, repo)
	team := createLedgerTeam(t, admin, rls, "legacy-grants")
	subject := oauthASTeamKeySubject(t, ctx, admin, rls, team, createLegacyKey(t, admin, rls, uuid.MustParse(team), nil, "legacy-key").ID.String())
	active, tokens := issueOAuthASTestGrant(t, ctx, repo, client, subject)
	revoked, _ := issueOAuthASTestGrant(t, ctx, repo, client, subject)
	now := time.Now().UTC().Truncate(time.Microsecond)
	_, err := repo.RevokeGrant(ctx, revoked.ID, "legacy_revocation", now)
	require.NoError(t, err)
	code := createOAuthASTestCode(t, ctx, repo, client, subject, now)
	request := newOAuthASTestRequest(client, oauthASTestResource, now)
	require.NoError(t, repo.CreateAuthRequest(ctx, request))
	execute := func(sql string) {
		t.Helper()
		require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error { return tx.Exec(sql).Error }))
	}
	execute(`UPDATE credentials SET scopes=ARRAY['read','feedback:read'];
 UPDATE team_memberships SET maximum_grants=ARRAY['read','feedback:read'];
 DELETE FROM membership_grants WHERE grant_name='write';
 INSERT INTO membership_grants(membership_id,grant_name) SELECT id,'feedback:read' FROM team_memberships;
 UPDATE oauth_clients SET scope='read feedback:read',metadata='{"scope":"read feedback:read","client_name":"legacy"}';
 UPDATE oauth_auth_requests SET requested_scopes=ARRAY['feedback:read'];
 UPDATE oauth_authorization_codes SET scopes=ARRAY['read','feedback:read'];
 UPDATE oauth_grants SET scopes=ARRAY['read','feedback:read']`)
	require.ErrorContains(t, storagepostgres.RunUp(ctx, admin), "reconcile malformed OAuth scopes")
	requireOAuthASFamilyRevoked(t, ctx, admin, rls, revoked.ID, "legacy_revocation")
	execute("UPDATE oauth_auth_requests SET requested_scopes=ARRAY['read','feedback:read']")
	require.NoError(t, storagepostgres.RunUp(ctx, admin))
	require.NoError(t, rls.WithSystemReadOnlyRepeatableTx(ctx, app, func(tx *gorm.DB) error {
		var ok bool
		if err := tx.Raw(`SELECT (SELECT maximum_grants=ARRAY['read'] AND NOT team_admin FROM team_memberships WHERE id=?)
 AND (SELECT array_agg(grant_name)=ARRAY['read'] FROM membership_grants WHERE membership_id=?)
 AND (SELECT scope='read' AND metadata='{"scope":"read","client_name":"legacy"}'::jsonb FROM oauth_clients WHERE client_id=?)
 AND (SELECT scopes=ARRAY['read'] AND revoked_at=? FROM oauth_grants WHERE id=?)`, subject.MembershipID, subject.MembershipID, client, now, revoked.ID).Row().Scan(&ok); err != nil {
			return err
		}
		require.True(t, ok)
		return nil
	}))
	requireOAuthASFamilyRevoked(t, ctx, admin, rls, revoked.ID, "legacy_revocation")
	key, err := NewCredentialRepository(app, rls, nil).GetActiveByID(ctx, *subject.CredentialID)
	require.NoError(t, err)
	require.NotNil(t, key)
	require.Equal(t, []string{"read"}, key.Scopes)
	require.False(t, key.MemoryCapabilities().TeamShared.Write)
	pending, err := repo.GetAuthRequest(ctx, request.RequestHash, request.BrowserBindingHash, now)
	require.NoError(t, err)
	require.Equal(t, []string{"read"}, pending.RequestedScopes)
	require.True(t, pending.ExpiresAt.Equal(request.ExpiresAt))
	issued, err := repo.RedeemAuthorizationCode(ctx, code.CodeHash, now, acceptOAuthASCode, newOAuthASTestIssue(uuid.New(), now))
	require.NoError(t, err)
	require.Equal(t, []string{"read"}, issued.Scopes)
	_, current, err := repo.GetAccessTokenGrant(ctx, tokens.AccessToken.TokenHash)
	require.NoError(t, err)
	require.Equal(t, active.ID, current.ID)
	require.Equal(t, active.Subject, current.Subject)
	require.WithinDuration(t, active.ExpiresAt, current.ExpiresAt, time.Microsecond)
	require.Equal(t, []string{"read"}, current.Scopes)
	rotated, err := repo.RotateRefreshToken(ctx, tokens.RefreshToken.TokenHash, now, acceptOAuthASRefresh, newOAuthASTestIssue(uuid.Nil, now))
	require.NoError(t, err)
	require.Equal(t, []string{"read"}, rotated.Scopes)
}

func prepareTestKeyPreview(t *testing.T, ctx context.Context, repo *oauthASRepository, request *domain.OAuthAuthRequest, csrf string, code *domain.OAuthAuthorizationCode, now time.Time) {
	t.Helper()
	key, err := NewCredentialRepository(repo.db, repo.rls, nil).GetActiveByID(ctx, *code.Subject.CredentialID)
	require.NoError(t, err)
	require.NotNil(t, key)
	code.Scopes = key.Scopes
	preview := key.Consent(uuid.New(), code.Scopes)
	require.NoError(t, repo.SaveKeyPreview(ctx, request.RequestHash, request.BrowserBindingHash, csrf, preview, now))
	code.KeyPreview = &preview
}
