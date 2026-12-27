//go:build integration

package postgres

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
)

// A storage failure during authorization or rotation must not consume the
// sole usable credential. A successful owner revocation closes the family.
func TestOAuthFamilyRecovery(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	team := createLedgerTeam(t, admin, rls, "authorization-recovery")
	key := createLedgerProfile(t, admin, rls, team, "key")
	subject := oauthASTeamKeySubject(t, ctx, admin, rls, team, key)
	repo := func(d *gorm.DB) *oauthASRepository { return NewOAuthASRepository(d, rls) }
	write := func(op func(*oauthASRepository) error) {
		t.Helper()
		testfixture.AfterInterruptions(t, app, func(d *gorm.DB) error { return op(repo(d)) })
	}
	client := oauthASTestClient("retry")
	write(func(r *oauthASRepository) error {
		copy := *client
		return r.CreateDCRClient(ctx, &copy, oauthASTestMaxClients)
	})
	stored := testfixture.RetriedResult(t, app, func(d *gorm.DB) (*domain.OAuthClient, error) { return repo(d).GetClient(ctx, client.ClientID) })
	require.Equal(t, client.RedirectURIs, stored.RedirectURIs)
	now := time.Now().UTC()
	request := newOAuthASTestRequest(client.ClientID, oauthASTestResource, now)
	write(func(r *oauthASRepository) error { copy := *request; return r.CreateAuthRequest(ctx, &copy) })
	csrf := oauthASTestHash()
	write(func(r *oauthASRepository) error {
		return r.SetAuthRequestCSRF(ctx, request.RequestHash, request.BrowserBindingHash, csrf, now)
	})
	pending := testfixture.RetriedResult(t, app, func(d *gorm.DB) (*domain.OAuthAuthRequest, error) {
		return repo(d).GetAuthRequest(ctx, request.RequestHash, request.BrowserBindingHash, now)
	})
	require.Equal(t, request.CodeChallenge, pending.CodeChallenge)
	code := newOAuthASTestCode(request, subject, now)
	write(func(r *oauthASRepository) error {
		copy := *code
		return r.ConsumeAuthRequestForCode(ctx, request.RequestHash, request.BrowserBindingHash, csrf, &copy, now)
	})
	issue := newOAuthASTestIssue(uuid.New(), now)
	grant := testfixture.RetriedResult(t, app, func(d *gorm.DB) (*domain.OAuthGrant, error) {
		return repo(d).RedeemAuthorizationCode(ctx, code.CodeHash, now, acceptOAuthASCode, issue)
	})
	requireOAuthASFamilyActive(t, ctx, admin, rls, grant.ID)
	rotated := newOAuthASTestIssue(uuid.Nil, now)
	renewed := testfixture.RetriedResult(t, app, func(d *gorm.DB) (*domain.OAuthGrant, error) {
		return repo(d).RotateRefreshToken(ctx, issue.RefreshToken.TokenHash, now, acceptOAuthASRefresh, rotated)
	})
	require.Equal(t, grant.ID, renewed.ID)
	family := readOAuthASFamily(t, ctx, admin, rls, grant.ID)
	require.EqualValues(t, 2, family.Refresh)
	require.EqualValues(t, 1, countOAuthASRows(t, ctx, admin, rls, "SELECT count(*) FROM oauth_refresh_tokens WHERE grant_id=? AND revoked_at IS NULL AND used_at IS NULL", grant.ID))
	token := testfixture.RetriedResult(t, app, func(d *gorm.DB) (*domain.OAuthAccessToken, error) {
		access, _, err := repo(d).GetAccessTokenGrant(ctx, rotated.AccessToken.TokenHash)
		return access, err
	})
	require.Equal(t, grant.ID, token.GrantID)
	write(func(r *oauthASRepository) error {
		return r.TouchGrantsLastUsed(ctx, []domain.OAuthGrantActivity{{GrantID: grant.ID, At: now.Add(time.Second)}})
	})
	owner := domain.OAuthGrantOwnerFilter{TeamID: subject.TeamID, AuthSource: subject.AuthSource, CredentialID: subject.CredentialID}
	owned := testfixture.RetriedResult(t, app, func(d *gorm.DB) ([]*domain.OAuthGrant, error) { return repo(d).ListOwnedGrants(ctx, owner, now) })
	require.Len(t, owned, 1)
	require.Equal(t, grant.ID, owned[0].ID)
	active := testfixture.RetriedResult(t, app, func(d *gorm.DB) ([]*domain.OAuthGrant, error) {
		rows, _, err := repo(d).ListActiveGrants(ctx, &owner.TeamID, 10, 0, now)
		return rows, err
	})
	require.Len(t, active, 1)
	revoked := testfixture.RetriedResult(t, app, func(d *gorm.DB) (*domain.OAuthGrant, error) {
		return repo(d).RevokeOwnedGrant(ctx, owner, grant.ID, domain.OAuthRevokedByUser, now)
	})
	require.Equal(t, grant.ID, revoked.ID)
	requireOAuthASFamilyRevoked(t, ctx, admin, rls, grant.ID, domain.OAuthRevokedByUser)
	next := newOAuthASTestRequest(client.ClientID, oauthASTestResource, now)
	require.NoError(t, repo(app).CreateAuthRequest(ctx, next))
	pruned := testfixture.RetriedResult(t, app, func(d *gorm.DB) (domain.OAuthPruneResult, error) {
		return repo(d).Prune(ctx, next.ExpiresAt.Add(time.Second))
	})
	require.EqualValues(t, 1, pruned.AuthRequests)
}
