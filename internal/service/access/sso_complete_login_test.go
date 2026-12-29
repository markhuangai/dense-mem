package access

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
)

func TestSSOCompleteLoginCreatesSession(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	providerID := uuid.New()
	archivedTeamID := uuid.New()
	teamID := uuid.New()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	var oidcServer *httptest.Server
	oidcServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 oidcServer.URL,
				"authorization_endpoint": oidcServer.URL + "/authorize",
				"token_endpoint":         oidcServer.URL + "/token",
				"jwks_uri":               oidcServer.URL + "/jwks",
				"userinfo_endpoint":      oidcServer.URL + "/userinfo",
			}))
		case "/jwks":
			w.Header().Set("Content-Type", "application/json")
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{rsaJWK(&privateKey.PublicKey, "test-key")}}))
		case "/token":
			require.NoError(t, r.ParseForm())
			assert.Equal(t, "authorization_code", r.Form.Get("grant_type"))
			code := r.Form.Get("code")
			assert.Contains(t, []string{"auth-code", "wrong-tenant-code", "rejected-client-code", "expired-token-code"}, code)
			assert.Equal(t, "pkce-verifier", r.Form.Get("code_verifier"))
			if code == "rejected-client-code" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				require.NoError(t, json.NewEncoder(w).Encode(map[string]string{
					"error":             "invalid_client",
					"error_description": "fixture-provider-sensitive-response",
				}))
				return
			}
			expiry := now.Add(time.Hour)
			if code == "expired-token-code" {
				expiry = now.Add(-time.Minute)
			}
			tenantID := "tenant-id"
			if code == "wrong-tenant-code" {
				tenantID = "other-tenant"
			}
			idToken := signedOIDCToken(t, privateKey, "test-key", map[string]any{
				"iss":    oidcServer.URL,
				"sub":    "subject-123",
				"oid":    "subject-123",
				"tid":    tenantID,
				"aud":    "client-id",
				"exp":    expiry.Unix(),
				"iat":    now.Add(-time.Minute).Unix(),
				"nonce":  "nonce-123",
				"email":  "ada@example.com",
				"name":   "Ada Lovelace",
				"groups": []string{"group-a"},
			})
			w.Header().Set("Content-Type", "application/json")
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"access_token": "access-token",
				"token_type":   "Bearer",
				"expires_in":   3600,
				"id_token":     idToken,
			}))
		case "/userinfo":
			w.Header().Set("Content-Type", "application/json")
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"sub": "subject-123"}))
		default:
			http.NotFound(w, r)
		}
	}))
	defer oidcServer.Close()

	repo := &ssoRepositoryStub{
		t: t,
		providers: map[uuid.UUID]*domain.SSOProvider{
			providerID: {
				ID:        providerID,
				Name:      "Enterprise",
				Kind:      domain.SSOProviderKindAzureAD,
				IssuerURL: oidcServer.URL,
				TenantID:  "tenant-id",
				ClientID:  "client-id",
				Scopes:    []string{"openid", "profile", "email"},
				Enabled:   true,
			},
		},
		consumableState: &domain.SSOOAuthState{
			StateHash:    HashSSOToken("state-token"),
			ProviderID:   providerID,
			PKCEVerifier: "pkce-verifier",
			Nonce:        "nonce-123",
			RedirectPath: "/ui/after-login",
			ExpiresAt:    now.Add(time.Minute),
		},
		mappings: []*domain.SSOGroupMapping{
			{
				ProviderID: providerID,
				TeamID:     archivedTeamID,
				TeamName:   "Archived Team",
				GroupID:    "group-a",
				Scopes:     []string{CredentialScopeRead},
				Role:       CredentialRoleMember,
				Enabled:    true,
			},
			{
				ProviderID: providerID,
				TeamID:     teamID,
				TeamName:   "Enterprise Team",
				GroupID:    "group-a",
				Scopes:     []string{CredentialScopeRead, CredentialScopeWrite, legacyDirectoryScope},
				Role:       CredentialRoleManager,
				Enabled:    true,
			},
		},
		upsertProfileErrors: map[uuid.UUID]error{archivedTeamID: accesscontract.ErrTeamInactive},
	}
	var logs bytes.Buffer
	svc := NewSSOService(repo, SSOConfig{
		HTTPClient:   oidcServer.Client(),
		Logger:       observability.NewConsoleWithProtector(observability.LevelTrace, observability.NewCredentialProtector(), &logs),
		SessionTTL:   time.Hour,
		Now:          func() time.Time { return now },
		CookieSecure: true,
	})

	result, err := svc.CompleteLogin(ctx, "state-token", "auth-code", "https://app.example.com/ui/api/sso/callback")

	require.NoError(t, err)
	assert.Equal(t, "/ui/after-login", result.RedirectPath)
	assert.NotEmpty(t, result.SessionToken)
	assert.NotEmpty(t, result.CSRFToken)
	assert.Equal(t, "ada@example.com", result.Session.Identity.Email)
	assert.Equal(t, "Ada Lovelace", result.Session.Identity.DisplayName)
	assert.Equal(t, teamID, result.Session.Selected.Team.ID)
	assert.Equal(t, CredentialRoleManager, result.Session.Selected.Membership.Role)
	assert.Equal(t, StandardCredentialScopes(), result.Session.Selected.Membership.Grants)
	require.NotNil(t, repo.savedCache)
	assert.Equal(t, []string{"group-a"}, repo.savedCache.Groups)
	assert.Equal(t, now.Add(time.Hour), repo.savedCache.ExpiresAt)
	assert.Equal(t, "source=claims", repo.savedCache.Error)
	require.NotNil(t, repo.createdSession)
	assert.Equal(t, now.Add(time.Hour), repo.createdSession.ExpiresAt)
	require.Equal(t, 1, repo.mappingLookupCalls)

	// Reuse a signed callback, but start each failure with fresh state. No
	// failed step may publish a session or make the consumed state reusable.
	failed := errors.New("repository unavailable")
	for _, tc := range []struct {
		name    string
		arrange func(*ssoRepositoryStub)
		want    error
	}{
		{"directory", func(r *ssoRepositoryStub) { r.directoryAuthorityErr = failed }, failed},
		{"mapping read", func(r *ssoRepositoryStub) { r.mappingsForGroupsErr = failed }, failed},
		{"missing mappings", func(r *ssoRepositoryStub) { r.mappings = nil }, ErrSSOAccessDenied},
		{"cache write", func(r *ssoRepositoryStub) { r.setCacheErr = failed }, ErrSSOEntitlementRefreshStale},
		{"identity", func(r *ssoRepositoryStub) { r.upsertIdentityErr = failed }, failed},
		{"unprovisioned identity", func(r *ssoRepositoryStub) { r.upsertIdentityErr = accesscontract.ErrDirectoryIdentityNotProvisioned }, ErrSSOAccessDenied},
		{"membership write", func(r *ssoRepositoryStub) { r.upsertProfileErrors[teamID] = failed }, failed},
		{"imported membership", func(r *ssoRepositoryStub) { r.upsertProfileErrors[teamID] = accesscontract.ErrImportedMembershipDenied }, ErrSSOAccessDenied},
		{"membership read", func(r *ssoRepositoryStub) { r.listTeamProfilesErr = failed }, failed},
		{"session write", func(r *ssoRepositoryStub) { r.createSessionErr = failed }, failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &ssoRepositoryStub{t: t, providers: repo.providers, mappings: repo.mappings, upsertProfileErrors: map[uuid.UUID]error{archivedTeamID: accesscontract.ErrTeamInactive},
				consumableState: &domain.SSOOAuthState{StateHash: HashSSOToken("callback"), ProviderID: providerID, PKCEVerifier: "pkce-verifier", Nonce: "nonce-123", ExpiresAt: now.Add(time.Minute)}}
			tc.arrange(r)
			service := NewSSOService(r, SSOConfig{HTTPClient: oidcServer.Client(), Now: func() time.Time { return now }})
			denied, err := service.CompleteLogin(ctx, "callback", "auth-code", "https://app.example.com/ui/api/sso/callback")
			require.ErrorIs(t, err, tc.want)
			require.Nil(t, denied)
			require.Nil(t, r.createdSession)
			require.Nil(t, r.consumableState)
		})
	}

	t.Run("wrong tenant with matching group", func(t *testing.T) {
		repo.createdSession = nil
		repo.mappingLookupCalls = 0
		repo.consumableState = &domain.SSOOAuthState{
			StateHash:    HashSSOToken("wrong-tenant-state"),
			ProviderID:   providerID,
			PKCEVerifier: "pkce-verifier",
			Nonce:        "nonce-123",
			ExpiresAt:    now.Add(time.Minute),
		}
		denied, err := svc.CompleteLogin(ctx, "wrong-tenant-state", "wrong-tenant-code", "https://app.example.com/ui/api/sso/callback")
		require.ErrorIs(t, err, ErrSSOAccessDenied)
		require.ErrorIs(t, err, errSSOTenantMismatch)
		require.Nil(t, denied)
		require.Nil(t, repo.createdSession)
		require.Zero(t, repo.mappingLookupCalls)
	})

	for _, tc := range []struct{ code, reason string }{
		{"rejected-client-code", "token_exchange_invalid_client"},
		{"expired-token-code", "id_token_expired"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			logs.Reset()
			repo.consumableState = &domain.SSOOAuthState{
				StateHash:    HashSSOToken("failure-state"),
				ProviderID:   providerID,
				PKCEVerifier: "pkce-verifier",
				Nonce:        "nonce-123",
				ExpiresAt:    now.Add(time.Minute),
			}
			result, err := svc.CompleteLogin(ctx, "failure-state", tc.code, "https://app.example.com/ui/api/sso/callback")
			require.Error(t, err)
			require.Nil(t, result)
			require.Nil(t, repo.createdSession)
			require.Contains(t, logs.String(), `"msg":"sso_login_outcome"`)
			require.Contains(t, logs.String(), `"reason":"`+tc.reason+`"`)
			require.Contains(t, logs.String(), `"outcome":"failed"`)
			require.NotContains(t, logs.String(), "fixture-provider-sensitive-response")
			require.NotContains(t, logs.String(), tc.code)
		})
	}
}

func TestSSOCompleteLoginUsesDurableDirectoryProfilesWhenDirectoryAuthorityIsActive(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	providerID := uuid.New()
	identityID := uuid.New()
	directoryTeamID := uuid.New()
	claimOnlyTeamID := uuid.New()
	directoryProfileID := uuid.New()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	tokenTenantID := "tenant-id"

	var oidcServer *httptest.Server
	oidcServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 oidcServer.URL,
				"authorization_endpoint": oidcServer.URL + "/authorize",
				"token_endpoint":         oidcServer.URL + "/token",
				"jwks_uri":               oidcServer.URL + "/jwks",
				"userinfo_endpoint":      oidcServer.URL + "/userinfo",
			}))
		case "/jwks":
			w.Header().Set("Content-Type", "application/json")
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{rsaJWK(&privateKey.PublicKey, "test-key")}}))
		case "/token":
			idToken := signedOIDCToken(t, privateKey, "test-key", map[string]any{
				"iss":   oidcServer.URL,
				"sub":   "entra-user-1",
				"oid":   "entra-user-1",
				"tid":   tokenTenantID,
				"aud":   "client-id",
				"exp":   now.Add(time.Hour).Unix(),
				"iat":   now.Add(-time.Minute).Unix(),
				"nonce": "nonce-123",
				"email": "alex@example.test",
				"name":  "Alex Entra",
			})
			w.Header().Set("Content-Type", "application/json")
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"access_token": "access-token",
				"token_type":   "Bearer",
				"expires_in":   3600,
				"id_token":     idToken,
			}))
		case "/userinfo":
			w.Header().Set("Content-Type", "application/json")
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"sub": "entra-user-1"}))
		default:
			http.NotFound(w, r)
		}
	}))
	defer oidcServer.Close()

	repo := &ssoRepositoryStub{
		t:                        t,
		directoryAuthorityActive: true,
		upsertIdentityID:         identityID,
		providers: map[uuid.UUID]*domain.SSOProvider{
			providerID: {
				ID:             providerID,
				Name:           "Directory authority",
				Kind:           domain.SSOProviderKindAzureAD,
				IssuerURL:      oidcServer.URL,
				TenantID:       "tenant-id",
				ClientID:       "client-id",
				GroupsEndpoint: "https://graph.example.test/groups",
				Enabled:        true,
			},
		},
		consumableState: &domain.SSOOAuthState{
			StateHash:    HashSSOToken("state-token"),
			ProviderID:   providerID,
			PKCEVerifier: "pkce-verifier",
			Nonce:        "nonce-123",
			RedirectPath: "/ui/knowledge",
			ExpiresAt:    now.Add(time.Minute),
		},
		mappings: []*domain.SSOGroupMapping{{
			ProviderID: providerID,
			TeamID:     claimOnlyTeamID,
			TeamName:   "Claim Only",
			GroupID:    "entra-claim-only-manager",
			Scopes:     []string{CredentialScopeRead, CredentialScopeWrite},
			Role:       CredentialRoleManager,
			Enabled:    true,
		}},
		teamProfiles: []*domain.SSOTeamMembership{{
			Team: domain.Team{ID: directoryTeamID, Name: "Research"},
			Membership: domain.Membership{
				ID:              directoryProfileID,
				ActorIdentityID: identityID,
				TeamID:          directoryTeamID,
				OwnerID:         directoryProfileID,
				SSOProviderID:   &providerID,
				SSOSubject:      "entra-user-1",
				SSOGroupID:      "entra-research-manager",
				Grants:          []string{CredentialScopeRead, CredentialScopeWrite},
				Role:            CredentialRoleManager,
				Status:          "active",
			},
		}},
		directoryProfileEntitled: map[uuid.UUID]bool{identityID: true},
	}
	resolver := &ssoGroupResolverStub{groups: []string{"entra-claim-only-manager"}}
	svc := NewSSOService(repo, SSOConfig{
		HTTPClient:    oidcServer.Client(),
		GroupResolver: resolver,
		SessionTTL:    time.Hour,
		Now:           func() time.Time { return now },
	})

	result, err := svc.CompleteLogin(ctx, "state-token", "auth-code", "https://app.example.com/ui/api/sso/callback")

	require.NoError(t, err)
	require.Len(t, result.Session.Teams, 1)
	assert.Equal(t, directoryTeamID, result.Session.Selected.Team.ID)
	assert.Equal(t, directoryTeamID, result.Session.Teams[0].Team.ID)
	assert.Zero(t, resolver.calls)
	assert.Zero(t, repo.mappingLookupCalls)
	assert.Zero(t, repo.upsertProfileCalls)
	assert.Nil(t, repo.savedCache)
	assert.Equal(t, []uuid.UUID{identityID}, repo.directoryProfileEntitledCalls)

	repo.providers[providerID].TenantID = ""
	repo.consumableState = &domain.SSOOAuthState{
		StateHash:    HashSSOToken("legacy-state-token"),
		ProviderID:   providerID,
		PKCEVerifier: "pkce-verifier",
		Nonce:        "nonce-123",
		RedirectPath: "/ui/knowledge",
		ExpiresAt:    now.Add(time.Minute),
	}
	legacyResult, err := svc.CompleteLogin(ctx, "legacy-state-token", "auth-code", "https://app.example.com/ui/api/sso/callback")
	require.NoError(t, err)
	require.Len(t, legacyResult.Session.Teams, 1)
	assert.Equal(t, directoryTeamID, legacyResult.Session.Selected.Team.ID)

	repo.providers[providerID].TenantID = "tenant-id"
	tokenTenantID = "other-tenant"
	repo.consumableState = &domain.SSOOAuthState{
		StateHash:    HashSSOToken("wrong-tenant-state-token"),
		ProviderID:   providerID,
		PKCEVerifier: "pkce-verifier",
		Nonce:        "nonce-123",
		RedirectPath: "/ui/knowledge",
		ExpiresAt:    now.Add(time.Minute),
	}
	repo.createdSession = nil
	denied, err := svc.CompleteLogin(ctx, "wrong-tenant-state-token", "auth-code", "https://app.example.com/ui/api/sso/callback")
	require.ErrorIs(t, err, ErrSSOAccessDenied)
	require.ErrorIs(t, err, errSSOTenantMismatch)
	require.Nil(t, denied)
	require.Nil(t, repo.createdSession)
}
