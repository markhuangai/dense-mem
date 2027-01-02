package access

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type ssoRoleReaderFunc func(context.Context, domain.SSOProvider, string) ([]string, error)

func (f ssoRoleReaderFunc) ResolveGroups(ctx context.Context, provider domain.SSOProvider, subject string) ([]string, error) {
	return f(ctx, provider, subject)
}

func TestSSORenewalCapabilityIsPerProvider(t *testing.T) {
	t.Setenv("SSO_TEST_SECRET", "value")
	for _, test := range []struct {
		name      string
		provider  domain.SSOProvider
		renewable bool
	}{
		{"claims", domain.SSOProvider{}, false},
		{"static service groups", domain.SSOProvider{GroupsEndpoint: "https://id.test/groups", ClientSecretEnv: "SSO_TEST_SECRET", GroupsScopes: []string{"read"}}, false},
		{"per user", domain.SSOProvider{GroupsEndpoint: "https://id.test/users/{subject}/groups", ClientSecretEnv: "SSO_TEST_SECRET", GroupsScopes: []string{"read"}}, true},
		{"query", domain.SSOProvider{GroupsEndpoint: "https://id.test/groups?user={subject}", ClientSecretEnv: "SSO_TEST_SECRET", GroupsScopes: []string{"read"}}, true},
		{"explicit reader", domain.SSOProvider{EntitlementLookup: &domain.SSOEntitlementLookup{Mode: "zitadel_project_roles"}}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.renewable, ssoBackgroundGroupRefreshConfigured(test.provider))
		})
	}
	require.Equal(t, "https://id.test/users/a%2Fb/groups?user=a%2Fb", substituteSSOSubject("https://id.test/users/{subject}/groups?user={subject}", "a/b"))
}

func TestSSOGroupResponseDistinguishesEmptyFromIncomplete(t *testing.T) {
	groups, err := parseSSOGroups(map[string]any{"groups": []any{}})
	require.NoError(t, err)
	require.Empty(t, groups)
	for _, body := range []any{nil, map[string]any{}, map[string]any{"groups": []any{"read"}, "next": "/more"}, map[string]any{"groups": []any{map[string]any{"name": "read"}}}} {
		_, err := parseSSOGroups(body)
		require.Error(t, err)
	}
}

func TestSSOSubjectBindingRequiresAnActualRequestPlaceholder(t *testing.T) {
	for _, test := range []struct {
		endpoint string
		bound    bool
	}{
		{"https://id.test/users/{subject}/groups", true},
		{"https://id.test/users/{{subject}}/groups", true},
		{"https://id.test/groups?user={subject}", true},
		{"https://id.test/groups?user={{subject}}", true},
		{"https://id.test/users/prefix-{subject}/groups", false},
		{"https://id.test/groups#{subject}", false},
		{"https://id.test/groups/SSOSUBJECT#{subject}", false},
		{"https://id.test/groups/SSOSUBJECTX?user=SSOSUBJECT#{subject}", false},
		{"https://id.test/groups/%53SOSUBJECT#{subject}", false},
		{"https://id.test/groups?user=%53SOSUBJECT#{subject}", false},
		{"https://id.test/groups/%7Bsubject%7D#{subject}", false},
		{"https://id.test/SSOSUBJECT/users/{subject}/groups", true},
	} {
		t.Run(test.endpoint, func(t *testing.T) {
			require.Equal(t, test.bound, ssoSubjectBoundEndpoint(test.endpoint))
			request, err := http.NewRequest(http.MethodGet, substituteSSOSubject(test.endpoint, "employee"), nil)
			require.NoError(t, err)
			transmitsSubject := test.bound || test.endpoint == "https://id.test/users/prefix-{subject}/groups"
			require.Equal(t, transmitsSubject, bytes.Contains([]byte(request.URL.RequestURI()), []byte("employee")))
		})
	}
}

func TestSSORenewalCachedOutageRemainsUnavailable(t *testing.T) {
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	provider := uuid.New()
	repo := &ssoRepositoryStub{providers: map[uuid.UUID]*domain.SSOProvider{provider: {ID: provider, Enabled: true}}, cache: &domain.SSOEntitlementCache{ProviderID: provider, Subject: "person", Status: "error", ExpiresAt: now.Add(time.Minute)}}
	svc := NewSSOService(repo, SSOConfig{Now: func() time.Time { return now }})
	for range 2 {
		_, err := svc.validateSSOEntitlement(t.Context(), ssoEntitlementSubject{ProviderID: provider, Subject: "person"}, nil)
		require.ErrorIs(t, err, ErrSSOEntitlementRefreshStale)
	}
}

func TestSSORenewalCacheLifetimeStartsAfterLookup(t *testing.T) {
	started := time.Now().UTC()
	now := started
	provider, team := uuid.New(), uuid.New()
	repo := &ssoRepositoryStub{
		providers: map[uuid.UUID]*domain.SSOProvider{provider: {ID: provider, Enabled: true, EntitlementLookup: &domain.SSOEntitlementLookup{Mode: "zitadel_project_roles"}}},
		mappings:  []*domain.SSOGroupMapping{{ProviderID: provider, TeamID: team, GroupID: "reader", Scopes: []string{"read"}, Enabled: true}},
	}
	calls := 0
	svc := NewSSOService(repo, SSOConfig{
		Now: func() time.Time { return now }, EntitlementCacheTTL: time.Second,
		RoleReader: ssoRoleReaderFunc(func(context.Context, domain.SSOProvider, string) ([]string, error) {
			calls++
			now = now.Add(2 * time.Second)
			return []string{"reader"}, nil
		}),
	})
	for range 2 {
		entitlement, err := svc.validateSSOEntitlement(t.Context(), ssoEntitlementSubject{ProviderID: provider, TeamID: team, Subject: "employee"}, nil)
		require.NoError(t, err)
		require.Equal(t, started, entitlement.Check.StartedAt)
		require.Equal(t, now.Add(time.Second), entitlement.Check.ExpiresAt)
	}
	require.Equal(t, 1, calls)
	t.Run("expiry during publication remains unavailable", func(t *testing.T) {
		repo.cache = nil
		svc.now = func() time.Time {
			current := now
			now = now.Add(2 * time.Second)
			return current
		}
		_, err := svc.validateSSOEntitlement(t.Context(), ssoEntitlementSubject{ProviderID: provider, TeamID: team, Subject: "employee"}, nil)
		var decision *ssoEntitlementFailureDecision
		require.ErrorAs(t, err, &decision)
		require.Equal(t, "unavailable", decision.Outcome)
		require.Equal(t, "entitlement_check_expired", decision.Reason)
	})
}

func TestSSORenewalRetryBoundaryAndRealDiagnostics(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	id, team, identity := uuid.New(), uuid.New(), uuid.New()
	repo := &ssoRepositoryStub{providers: map[uuid.UUID]*domain.SSOProvider{id: {ID: id, Enabled: true, GroupsEndpoint: "https://id.test/users/{subject}/groups", ClientSecretEnv: "TEST_SERVICE", GroupsScopes: []string{"read"}}}, mappings: []*domain.SSOGroupMapping{{ProviderID: id, TeamID: team, GroupID: "allowed", Scopes: []string{"read"}, Role: "member", Enabled: true}}}
	var logs bytes.Buffer
	logger := observability.NewConsoleWithProtector(observability.LevelTrace, observability.NewCredentialProtector("service-secret-canary"), &logs)
	resolver := &ssoGroupResolverStub{err: errors.New("upstream echoed service-secret-canary")}
	svc := NewSSOService(repo, SSOConfig{GroupResolver: resolver, Logger: logger, Now: func() time.Time { return now }})
	ctx := correlation.WithID(t.Context(), "00112233-4455-4677-8899-aabbccddeeff")
	membership := domain.Membership{TeamID: team, ActorIdentityID: identity, SSOProviderID: &id, SSOSubject: "person", Grants: []string{"read", "write"}, Role: "member"}
	_, err := svc.ValidateMembership(ctx, &membership)
	require.ErrorIs(t, err, ErrSSOEntitlementRefreshStale)
	require.Equal(t, 1, resolver.calls)
	require.Equal(t, now.Add(30*time.Second), repo.cache.ExpiresAt)
	now = now.Add(29 * time.Second)
	_, err = svc.ValidateMembership(ctx, &membership)
	require.ErrorIs(t, err, ErrSSOEntitlementRefreshStale)
	require.Equal(t, 1, resolver.calls)
	now = now.Add(time.Second)
	resolver.err = nil
	resolver.groups = []string{"allowed"}
	current, err := svc.ValidateMembership(ctx, &membership)
	require.NoError(t, err)
	require.Equal(t, 2, resolver.calls)
	require.Equal(t, []string{"read"}, current.Grants)
	require.NotContains(t, logs.String(), "service-secret-canary")
	require.Contains(t, logs.String(), "sso_entitlement_degraded")
	require.Contains(t, logs.String(), "sso_entitlement_recovered")
	require.Contains(t, logs.String(), "cache_hit")
	require.Contains(t, logs.String(), "mapping_count")
	require.Contains(t, logs.String(), "00112233-4455-4677-8899-aabbccddeeff")
}

func TestSSOExistingProviderCannotUseReservedBrowserCredential(t *testing.T) {
	svc := NewSSOService(nil, SSOConfig{})
	_, _, err := svc.oauthConfig(t.Context(), domain.SSOProvider{ClientSecretEnv: "DENSE_MEM_ZITADEL_TEST_CLIENT_SECRET"}, "")
	require.Error(t, err)
	var configErr *domain.SSOConfigurationError
	require.ErrorAs(t, err, &configErr)
}

func TestSSOUserInfoMustMatchVerifiedIDTokenSubject(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	var issuer string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			json.NewEncoder(w).Encode(map[string]any{"issuer": issuer, "jwks_uri": issuer + "/keys", "userinfo_endpoint": issuer + "/userinfo"})
		case "/keys":
			json.NewEncoder(w).Encode(map[string]any{"keys": []any{rsaJWK(&key.PublicKey, "key")}})
		case "/userinfo":
			switch r.Header.Get("Authorization") {
			case "Bearer available":
				json.NewEncoder(w).Encode(map[string]any{"sub": "person", "groups": []string{"finance"}})
				return
			case "Bearer empty":
				json.NewEncoder(w).Encode(map[string]any{"sub": "person", "groups": []string{}})
				return
			case "Bearer unavailable":
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"sub": "other-person", "email": "other@example.test", "groups": []string{"writer"}})
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	issuer = server.URL
	ctx := oidc.ClientContext(t.Context(), server.Client())
	upstream, err := oidc.NewProvider(ctx, issuer)
	require.NoError(t, err)
	raw := signedOIDCToken(t, key, "key", map[string]any{"iss": issuer, "sub": "person", "aud": "browser", "exp": time.Now().Add(time.Hour).Unix()})
	verified, err := upstream.Verifier(&oidc.Config{ClientID: "browser"}).Verify(ctx, raw)
	require.NoError(t, err)
	_, err = readOIDCClaims(ctx, upstream, &oauth2.Token{AccessToken: "userinfo-access-canary"}, verified, domain.SSOProvider{Kind: domain.SSOProviderKindGenericOIDC, IdentityClaim: "sub", GroupClaims: []string{"groups"}})
	require.ErrorContains(t, err, "userinfo subject mismatch")
	raw = signedOIDCToken(t, key, "key", map[string]any{"iss": issuer, "sub": "person", "aud": "browser", "exp": time.Now().Add(time.Hour).Unix(), "groups": []string{}})
	verified, err = upstream.Verifier(&oidc.Config{ClientID: "browser"}).Verify(ctx, raw)
	require.NoError(t, err)
	for _, token := range []string{"available", "empty", "unavailable"} {
		claims, err := readOIDCClaims(ctx, upstream, &oauth2.Token{AccessToken: token}, verified, domain.SSOProvider{Kind: domain.SSOProviderKindGenericOIDC, IdentityClaim: "sub", GroupClaims: []string{"groups"}})
		require.NoError(t, err)
		require.Equal(t, token == "empty", claims.CompleteGroups, token)
		if token == "available" {
			require.Equal(t, []string{"finance"}, claims.Groups)
		}
	}

}
