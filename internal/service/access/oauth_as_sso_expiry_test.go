package access

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
)

const oauthTestGroupsSecretEnv = "DENSE_MEM_TEST_OAUTH_GROUPS_CLIENT_SECRET"

// connectSSO completes an SSO single-team authorization and token exchange.
func (f *oauthTestFixture) connectSSO(resource string, teamID uuid.UUID) *OAuthTokenResponse {
	f.t.Helper()
	if f.clientID == "" {
		f.registerClient()
	}
	pending := f.begin(resource)
	redirectURL, err := f.service.Approve(f.t.Context(), pending.requestID, pending.binding, pending.csrf, OAuthApproval{
		Method: OAuthApprovalSSO, SSOSessionToken: f.ssoSession, SSOCSRFToken: f.ssoCSRF, TeamID: &teamID,
	}, "")
	require.NoError(f.t, err)
	tokens, err := f.exchange(f.codeFrom(redirectURL))
	require.NoError(f.t, err)
	return tokens
}

type oauthIssuedExpiries struct {
	access, refresh, grant time.Time
}

// issuedExpiries reads the stored expiry of a token pair and its grant.
func (f *oauthTestFixture) issuedExpiries(tokens *OAuthTokenResponse) oauthIssuedExpiries {
	f.t.Helper()
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	access := f.store.access[HashSSOToken(tokens.AccessToken)]
	refresh := f.store.refresh[HashSSOToken(tokens.RefreshToken)]
	require.NotNil(f.t, access)
	require.NotNil(f.t, refresh)
	grant := f.store.grants[access.GrantID]
	require.NotNil(f.t, grant)
	return oauthIssuedExpiries{access: access.ExpiresAt, refresh: refresh.ExpiresAt, grant: grant.ExpiresAt}
}

func (f *oauthTestFixture) setEntitlementExpiry(at time.Time) {
	f.ssoRepo.cache.Status = "active"
	f.ssoRepo.cache.ExpiresAt = at
}

// The fixture provider has no groups endpoint, so its entitlement comes from
// login claims and only an interactive login can renew it.
func TestOAuthClaimsOnlySSOGrantIsCappedToEntitlementExpiry(t *testing.T) {
	f := newOAuthTestFixture(t)
	base := f.clock.Now()
	f.setEntitlementExpiry(base.Add(20 * time.Minute))
	aliasA := f.aliasResource("team-a")

	tokens := f.connectSSO(aliasA, f.teamA)
	require.Equal(t, int64(20*60), tokens.ExpiresIn)
	require.Equal(t, oauthIssuedExpiries{access: base.Add(20 * time.Minute), refresh: base.Add(20 * time.Minute), grant: base.Add(20 * time.Minute)}, f.issuedExpiries(tokens))
	issued := f.requireLog(oauthStageTokenExchange, "")
	require.Equal(t, base.Add(20*time.Minute).Format(time.RFC3339), issued["entitlement_expires_at"])

	// A later interactive login renews the entitlement; refresh then caps the
	// refresh token and grant to the new window and the access token to 1h.
	f.clock.Advance(10 * time.Minute)
	f.setEntitlementExpiry(base.Add(2 * time.Hour))
	refreshed, err := f.refresh(tokens.RefreshToken)
	require.NoError(t, err)
	require.Equal(t, int64(3600), refreshed.ExpiresIn)
	require.Equal(t, oauthIssuedExpiries{access: base.Add(70 * time.Minute), refresh: base.Add(2 * time.Hour), grant: base.Add(2 * time.Hour)}, f.issuedExpiries(refreshed))

	// At the entitlement expiry every credential of the grant has expired.
	f.clock.Advance(110 * time.Minute)
	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), refreshed.AccessToken, aliasTarget("team-a"))
	require.ErrorIs(t, err, ErrOAuthTokenExpired)
	_, err = f.refresh(refreshed.RefreshToken)
	requireProtocolError(t, err, "invalid_grant", "refresh_expired")
	f.requireNoSecretsLogged()
}

func TestDemoOAuthGrantCannotOutliveItsCredential(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.service.boundCredentialExpiry = true
	deadline := f.clock.Now().Add(10 * time.Minute)
	f.credentials.byID[f.credA].ExpiresAt = &deadline
	tokens := f.connect("", f.keyA)
	require.Equal(t, oauthIssuedExpiries{access: deadline, refresh: deadline, grant: deadline}, f.issuedExpiries(tokens))
}

func TestOAuthTeamKeyAndRefreshableSSOGrantsKeepStandardTTLs(t *testing.T) {
	standard := func(t *testing.T, f *oauthTestFixture, tokens *OAuthTokenResponse) {
		t.Helper()
		now := f.clock.Now()
		require.Equal(t, int64(3600), tokens.ExpiresIn)
		require.Equal(t, oauthIssuedExpiries{
			access:  now.Add(domain.OAuthAccessTokenTTL),
			refresh: now.Add(domain.OAuthRefreshTokenTTL),
			grant:   now.Add(domain.OAuthRefreshTokenTTL),
		}, f.issuedExpiries(tokens))
	}
	t.Run("team key", func(t *testing.T) {
		f := newOAuthTestFixture(t)
		f.setEntitlementExpiry(f.clock.Now().Add(5 * time.Minute))
		standard(t, f, f.connect("", f.keyA))
	})
	t.Run("sso groups endpoint with client credentials", func(t *testing.T) {
		f := newOAuthTestFixture(t)
		t.Setenv(oauthTestGroupsSecretEnv, "groups-client-secret")
		provider := f.ssoRepo.providers[f.providerID]
		provider.GroupsEndpoint = "https://idp.example.test/users/{subject}/groups"
		provider.ClientSecretEnv = oauthTestGroupsSecretEnv
		provider.GroupsScopes = []string{"groups.read"}
		f.setEntitlementExpiry(f.clock.Now().Add(5 * time.Minute))
		tokens := f.connectSSO("", f.teamA)
		standard(t, f, tokens)
		refreshed, err := f.refresh(tokens.RefreshToken)
		require.NoError(t, err)
		standard(t, f, refreshed)
	})
	t.Run("sso directory authority", func(t *testing.T) {
		f := newOAuthTestFixture(t)
		f.ssoRepo.directoryAuthorityActive = true
		f.ssoRepo.directoryProfileEntitled = map[uuid.UUID]bool{f.identity.ID: true}
		f.ssoRepo.cache = nil
		standard(t, f, f.connectSSO("", f.teamA))
	})
}

// The entitlement window can end before a capped token when a later login
// stores a shorter cache; the live check then reports the stale entitlement.
func TestOAuthSSOStaleEntitlementOnRefreshIsInvalidGrant(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.setEntitlementExpiry(f.clock.Now().Add(2 * time.Hour))
	tokens := f.connectSSO("", f.teamA)
	f.setEntitlementExpiry(f.clock.Now().Add(10 * time.Minute))
	f.clock.Advance(11 * time.Minute)

	_, err := f.refresh(tokens.RefreshToken)
	protocolErr := requireProtocolError(t, err, "invalid_grant", "sso_entitlement_stale")
	require.Equal(t, http.StatusBadRequest, protocolErr.Status)
	record := f.requireLog(oauthStageTokenRefresh, "sso_entitlement_stale")
	require.Equal(t, "WARN", record["level"])
	require.Equal(t, f.teamA.String(), record["team_id"])

	// Expiry preserves the last evidence while denying further use.
	require.Equal(t, "active", f.ssoRepo.cache.Status)
	_, err = f.refresh(tokens.RefreshToken)
	requireProtocolError(t, err, "invalid_grant", "sso_entitlement_stale")
	f.requireNoSecretsLogged()
}

func TestOAuthSSOStaleEntitlementOnBearerIsExpired(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.setEntitlementExpiry(f.clock.Now().Add(2 * time.Hour))
	target := aliasTarget("team-b")
	tokens := f.connectSSO(f.aliasResource("team-b"), f.teamB)
	_, _, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, target)
	require.NoError(t, err)

	f.setEntitlementExpiry(f.clock.Now().Add(10 * time.Minute))
	f.clock.Advance(11 * time.Minute)
	for range 2 {
		_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, target)
		require.ErrorIs(t, err, ErrOAuthTokenExpired)
		require.NotErrorIs(t, err, ErrOAuthAccessDenied)
		require.NotErrorIs(t, err, ErrOAuthProviderUnavailable)
		require.Equal(t, "sso_entitlement_stale", OAuthErrorReasonCode(err))
	}
	record := f.requireLog(oauthStageBearer, "sso_entitlement_stale")
	require.Equal(t, "WARN", record["level"])
	f.requireNoSecretsLogged()
}

// A provider that renews entitlements in the background reports a failed
// renewal as an outage, on first failure and while the failure is cached.
func TestOAuthSSOBackgroundRefreshOutageStaysUnavailable(t *testing.T) {
	f := newOAuthTestFixture(t)
	configureOAuthFixtureBackgroundLookup(t, f)
	resolver := &ssoGroupResolverStub{t: t, err: errors.New("groups endpoint unavailable")}
	f.sso.groupResolver = resolver
	f.setEntitlementExpiry(f.clock.Now().Add(2 * time.Hour))
	target := domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault}
	tokens := f.connectSSO("", f.teamA)
	require.Equal(t, f.clock.Now().Add(domain.OAuthRefreshTokenTTL), f.issuedExpiries(tokens).refresh)

	f.setEntitlementExpiry(f.clock.Now().Add(10 * time.Minute))
	f.clock.Advance(11 * time.Minute)
	for range 2 {
		_, _, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, target)
		require.ErrorIs(t, err, ErrOAuthProviderUnavailable)
		require.Equal(t, "sso_entitlement_refresh_failed", OAuthErrorReasonCode(err))
	}
	require.Equal(t, 1, resolver.calls, "the cached failure is not retried immediately")
	_, err := f.refresh(tokens.RefreshToken)
	protocolErr := requireProtocolError(t, err, "temporarily_unavailable", "sso_entitlement_refresh_failed")
	require.Equal(t, http.StatusServiceUnavailable, protocolErr.Status)
}

// A team key owned by a claims-only SSO user keeps standard TTLs but reports
// the owner's expired entitlement as stale, like an SSO grant.
func TestOAuthSSOOwnedTeamKeyStaleOwnerEntitlement(t *testing.T) {
	f := newOAuthTestFixture(t)
	owned := f.credentials.byID[f.credA]
	ownerID, providerID := f.identity.ID, f.providerID
	owned.OwnerIdentityID, owned.SSOProviderID = &ownerID, &providerID
	owned.SSOSubject, owned.SSOGroupID = f.identity.Subject, "memory-users"
	stored := *owned
	f.ssoRepo.ownedCredentials = map[uuid.UUID]*domain.Credential{owned.ID: &stored}
	f.setEntitlementExpiry(f.clock.Now().Add(10 * time.Minute))

	target := domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault}
	tokens := f.connect("", f.keyA)
	require.Equal(t, f.clock.Now().Add(domain.OAuthRefreshTokenTTL), f.issuedExpiries(tokens).refresh)
	f.clock.Advance(11 * time.Minute)
	_, _, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, target)
	require.ErrorIs(t, err, ErrOAuthTokenExpired)
	require.Equal(t, "sso_entitlement_stale", OAuthErrorReasonCode(err))
	_, err = f.refresh(tokens.RefreshToken)
	requireProtocolError(t, err, "invalid_grant", "sso_entitlement_stale")
}

func TestSSOEntitlementRenewalIdentifiesClaimsOnlyProviders(t *testing.T) {
	providerID, subject := uuid.New(), "subject-1"
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	newRepo := func(provider domain.SSOProvider, status string) *ssoRepositoryStub {
		provider.ID, provider.Enabled = providerID, true
		return &ssoRepositoryStub{
			t:         t,
			providers: map[uuid.UUID]*domain.SSOProvider{providerID: &provider},
			cache:     &domain.SSOEntitlementCache{ProviderID: providerID, Subject: subject, Status: status, ExpiresAt: now.Add(time.Hour)},
		}
	}
	renewal := func(repo *ssoRepositoryStub, resolver SSOGroupResolver) (SSOEntitlementRenewal, error) {
		return NewSSOService(repo, SSOConfig{GroupResolver: resolver}).EntitlementRenewal(t.Context(), providerID, subject)
	}
	endpoint := domain.SSOProvider{GroupsEndpoint: "https://idp.example.test/users/{subject}/groups", ClientSecretEnv: oauthTestGroupsSecretEnv, GroupsScopes: []string{"groups.read"}}

	got, err := renewal(newRepo(domain.SSOProvider{}, "active"), nil)
	require.NoError(t, err)
	require.Equal(t, SSOEntitlementRenewal{InteractiveOnly: true, ExpiresAt: now.Add(time.Hour)}, got, "no groups endpoint: claims only")

	t.Setenv(oauthTestGroupsSecretEnv, "")
	got, err = renewal(newRepo(endpoint, "active"), nil)
	require.NoError(t, err)
	require.False(t, got.InteractiveOnly, "configured independent verification remains renewable when a secret is temporarily unavailable")

	t.Setenv(oauthTestGroupsSecretEnv, "groups-client-secret")
	got, err = renewal(newRepo(endpoint, "active"), nil)
	require.NoError(t, err)
	require.False(t, got.InteractiveOnly)
	noScopes := endpoint
	noScopes.GroupsScopes = nil
	got, err = renewal(newRepo(noScopes, "active"), nil)
	require.NoError(t, err)
	require.True(t, got.InteractiveOnly)

	got, err = renewal(newRepo(domain.SSOProvider{}, "active"), &ssoGroupResolverStub{t: t, unexpected: true})
	require.NoError(t, err)
	require.True(t, got.InteractiveOnly, "a resolver for another provider cannot uncap this provider")

	directory := newRepo(domain.SSOProvider{}, "active")
	directory.directoryAuthorityActive = true
	got, err = renewal(directory, nil)
	require.NoError(t, err)
	require.Equal(t, SSOEntitlementRenewal{}, got)

	got, err = renewal(newRepo(domain.SSOProvider{}, "error"), nil)
	require.NoError(t, err)
	require.Equal(t, SSOEntitlementRenewal{InteractiveOnly: true, RefreshFailed: true}, got)
	missing := newRepo(domain.SSOProvider{}, "active")
	missing.cache = nil
	got, err = renewal(missing, nil)
	require.NoError(t, err)
	require.Equal(t, SSOEntitlementRenewal{InteractiveOnly: true}, got)

	_, err = renewal(newRepo(domain.SSOProvider{}, "denied"), nil)
	require.ErrorIs(t, err, ErrSSOAccessDenied)
	disabled := newRepo(domain.SSOProvider{}, "active")
	disabled.providers[providerID].Enabled = false
	_, err = renewal(disabled, nil)
	require.ErrorIs(t, err, ErrSSOProviderDisabled)
	storeErr := errors.New("cache unavailable")
	broken := newRepo(domain.SSOProvider{}, "active")
	broken.cacheErr = storeErr
	_, err = renewal(broken, nil)
	require.ErrorIs(t, err, storeErr)
}

func TestOAuthMintTokensRejectsReachedEntitlementCap(t *testing.T) {
	f := newOAuthTestFixture(t)
	now := f.clock.Now()
	for _, expiryCap := range []time.Time{now, now.Add(999 * time.Millisecond)} {
		_, err := f.service.mintTokens(now, uuid.New(), nil, expiryCap)
		require.ErrorIs(t, err, ErrOAuthTokenExpired, expiryCap.String())
		require.Equal(t, "sso_entitlement_stale", OAuthErrorReasonCode(err))
	}
	tokens, err := f.service.mintTokens(now, uuid.New(), nil, now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, int64(1), tokens.expiresIn)
	tokens, err = f.service.mintTokens(now, uuid.New(), nil, time.Time{})
	require.NoError(t, err)
	require.Equal(t, int64(3600), tokens.expiresIn)
}

// The OAuth clock runs ahead of the SSO clock, so the live entitlement check
// passes while issuance happens at the cap. Nothing may be consumed.
func TestOAuthSSOEntitlementCapReachedAtIssuanceKeepsCodeAndRefreshToken(t *testing.T) {
	t.Run("code exchange", func(t *testing.T) {
		f := newOAuthTestFixture(t)
		base := f.clock.Now()
		f.setEntitlementExpiry(base.Add(30 * time.Second))
		f.registerClient()
		pending := f.begin("")
		redirectURL, err := f.service.Approve(t.Context(), pending.requestID, pending.binding, pending.csrf, OAuthApproval{
			Method: OAuthApprovalSSO, SSOSessionToken: f.ssoSession, SSOCSRFToken: f.ssoCSRF, TeamID: &f.teamA,
		}, "")
		require.NoError(t, err)
		code := f.codeFrom(redirectURL)

		f.service.now = func() time.Time { return base.Add(30 * time.Second) }
		_, err = f.exchange(code)
		requireProtocolError(t, err, "invalid_grant", "sso_entitlement_stale")
		f.store.mu.Lock()
		require.Nil(t, f.store.codes[HashSSOToken(code)].UsedAt, "the code is not consumed")
		f.store.mu.Unlock()

		f.setEntitlementExpiry(base.Add(2 * time.Hour))
		_, err = f.exchange(code)
		require.NoError(t, err)
	})
	t.Run("refresh", func(t *testing.T) {
		f := newOAuthTestFixture(t)
		base := f.clock.Now()
		f.setEntitlementExpiry(base.Add(20 * time.Minute))
		tokens := f.connectSSO("", f.teamA)

		f.setEntitlementExpiry(base.Add(5 * time.Minute))
		f.service.now = func() time.Time { return base.Add(5 * time.Minute) }
		_, err := f.refresh(tokens.RefreshToken)
		requireProtocolError(t, err, "invalid_grant", "sso_entitlement_stale")
		f.requireLog(oauthStageTokenRefresh, "sso_entitlement_stale")

		f.setEntitlementExpiry(base.Add(2 * time.Hour))
		_, err = f.refresh(tokens.RefreshToken)
		require.NoError(t, err, "the refresh token was not rotated by the rejected attempt")
	})
}

func configureOAuthFixtureBackgroundLookup(t *testing.T, f *oauthTestFixture) {
	t.Helper()
	t.Setenv(oauthTestGroupsSecretEnv, "fixture-service-credential")
	provider := f.ssoRepo.providers[f.providerID]
	provider.GroupsEndpoint = "https://idp.example.test/users/{subject}/groups"
	provider.ClientSecretEnv = oauthTestGroupsSecretEnv
	provider.GroupsScopes = []string{"groups.read"}
}

func TestOAuthConsentPreservesUnavailableSSOVerification(t *testing.T) {
	for _, operation := range []string{"options", "approval", "owned key preview"} {
		t.Run(operation, func(t *testing.T) {
			f := newOAuthTestFixture(t)
			configureOAuthFixtureBackgroundLookup(t, f)
			f.sso.groupResolver = &ssoGroupResolverStub{groups: append([]string(nil), f.ssoRepo.cache.Groups...)}
			f.setEntitlementExpiry(f.clock.Now())
			f.ssoRepo.setCacheErr = errors.New("cache store unavailable")
			f.registerClient()
			pending := f.begin("")
			var err error
			switch operation {
			case "options":
				_, err = f.service.SSOConsentOptions(t.Context(), pending.requestID, pending.binding, pending.csrf, f.ssoSession)
			case "approval":
				_, err = f.service.Approve(t.Context(), pending.requestID, pending.binding, pending.csrf, OAuthApproval{Method: OAuthApprovalSSO, SSOSessionToken: f.ssoSession, SSOCSRFToken: f.ssoCSRF, TeamID: &f.teamA}, "")
			case "owned key preview":
				owned := f.credentials.byID[f.credA]
				owned.OwnerIdentityID = &f.identity.ID
				owned.SSOProviderID = &f.providerID
				owned.SSOSubject = f.identity.Subject
				_, err = f.service.PreviewTeamKey(t.Context(), pending.requestID, pending.binding, pending.csrf, f.keyA, "")
			}
			require.ErrorIs(t, err, ErrOAuthASUnavailable)
			require.NotErrorIs(t, err, ErrOAuthConsentDenied)
			require.Empty(t, f.store.codes)
			require.Contains(t, f.store.requests, HashSSOToken(pending.requestID))
		})
	}
}
func TestOAuthSSOAuthorityRevisionInvalidationRequiresNewEvidence(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.setEntitlementExpiry(f.clock.Now().Add(2 * time.Hour))
	tokens := f.connectSSO("", f.teamA)
	f.ssoRepo.providers[f.providerID].AuthorityRevision = 2
	_, _, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault})
	require.ErrorIs(t, err, ErrOAuthTokenExpired)
	_, err = f.refresh(tokens.RefreshToken)
	requireProtocolError(t, err, "invalid_grant", "sso_entitlement_stale")
}
