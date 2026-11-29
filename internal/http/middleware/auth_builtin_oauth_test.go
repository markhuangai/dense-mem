package middleware

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
)

type stubBuiltinOAuthAuthenticator struct {
	actor   *domain.AuthenticatedActor
	grantID uuid.UUID
	err     error
	target  domain.OAuthResourceTarget
	raw     string
	calls   int
}

func (s *stubBuiltinOAuthAuthenticator) AuthenticateBuiltinOAuthBearer(_ context.Context, raw string, target domain.OAuthResourceTarget) (*domain.AuthenticatedActor, uuid.UUID, error) {
	s.calls++
	s.raw, s.target = raw, target
	return s.actor, s.grantID, s.err
}

// lookupForbiddenRepository fails the test if a bearer reaches API-key lookup.
func lookupForbiddenRepository(t *testing.T) *mockCredentialRepository {
	return &mockCredentialRepository{getActiveByPrefixFunc: func(context.Context, string) (*domain.Credential, error) {
		t.Fatal("bearer must not reach api key lookup")
		return nil, nil
	}}
}

func builtinOAuthTeamKeyActor(teamID uuid.UUID) *domain.AuthenticatedActor {
	credential := testCredential(uuid.New(), teamID)
	credential.Name = "laptop"
	credential.RateLimit = 42
	credential.Scopes = []string{"read"}
	credential.Role = accessservice.CredentialRoleMember
	return domain.AuthenticatedActorFromCredential(credential)
}

func serveBuiltinOAuth(t *testing.T, opts AuthOptions, security SecurityBanService, route, path, bearer string, handler echo.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	e := newTestEcho()
	e.Use(AuthMiddlewareWithOptions(lookupForbiddenRepository(t), nil, security, opts))
	if handler == nil {
		handler = func(c *echo.Context) error { return c.NoContent(http.StatusOK) }
	}
	e.POST(route, handler)
	req := httptest.NewRequest(http.MethodPost, path, nil)
	req.RemoteAddr = "198.51.100.7:4444"
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func TestBuiltinOAuthBearerAdmitsAliasTarget(t *testing.T) {
	teamID := uuid.New()
	grantID := uuid.New()
	authenticator := &stubBuiltinOAuthAuthenticator{actor: builtinOAuthTeamKeyActor(teamID), grantID: grantID}
	var principal *Principal
	rec := serveBuiltinOAuth(t, AuthOptions{BuiltinOAuthAuthenticator: authenticator}, nil, MCPAliasRoute, "/mcp/c/team-a", "dmoa_access-token", func(c *echo.Context) error {
		principal = GetPrincipal(c.Request().Context())
		require.Empty(t, c.Request().Header.Get("Authorization"))
		require.Contains(t, requestctx.AuthenticationSecretsFromContext(c.Request().Context()), "dmoa_access-token")
		return c.NoContent(http.StatusOK)
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, domain.OAuthResourceTarget{Kind: domain.OAuthResourceAlias, Alias: "team-a"}, authenticator.target)
	require.Equal(t, "dmoa_access-token", authenticator.raw)
	require.NotNil(t, principal)
	require.Equal(t, "oauth", principal.AuthMethod)
	require.Equal(t, teamID, principal.TeamID)
	require.NotNil(t, principal.CredentialID)
	require.Equal(t, 42, principal.RateLimit)
	require.Equal(t, &grantID, principal.OAuthGrantID)
	require.Empty(t, principal.KeyPrefix)
}

func TestBuiltinOAuthBearerTargetsAndTeamPathGuard(t *testing.T) {
	teamID := uuid.New()
	authenticator := &stubBuiltinOAuthAuthenticator{actor: builtinOAuthTeamKeyActor(teamID), grantID: uuid.New()}
	rec := serveBuiltinOAuth(t, AuthOptions{BuiltinOAuthAuthenticator: authenticator}, nil, "/teams/:teamId/mcp", "/teams/"+teamID.String()+"/mcp", "dmoa_access", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, domain.OAuthResourceTeam, authenticator.target.Kind)
	require.Equal(t, teamID, *authenticator.target.TeamID)

	rec = serveBuiltinOAuth(t, AuthOptions{BuiltinOAuthAuthenticator: authenticator}, nil, "/mcp", "/mcp", "dmoa_access", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault}, authenticator.target)

	other := uuid.New()
	rec = serveBuiltinOAuth(t, AuthOptions{BuiltinOAuthAuthenticator: authenticator}, nil, "/teams/:teamId/mcp", "/teams/"+other.String()+"/mcp", "dmoa_access", nil)
	require.Equal(t, http.StatusForbidden, rec.Code)
}

func TestBuiltinOAuthAliasIsValidatedBeforeAuthentication(t *testing.T) {
	for _, alias := range []string{"-leading", "has.dot", strings.Repeat("a", 65)} {
		authenticator := &stubBuiltinOAuthAuthenticator{actor: builtinOAuthTeamKeyActor(uuid.New())}
		security := &mockSecurityService{}
		rec := serveBuiltinOAuth(t, AuthOptions{BuiltinOAuthAuthenticator: authenticator}, security, MCPAliasRoute, "/mcp/c/"+alias, "dmoa_access", nil)
		require.Equal(t, http.StatusNotFound, rec.Code, alias)
		require.Zero(t, authenticator.calls)
		require.Equal(t, "MCP_ALIAS_INVALID", security.recordAuthFailureReason)
	}
}

func TestBuiltinOAuthRefreshTokenIsNeverABearer(t *testing.T) {
	authenticator := &stubBuiltinOAuthAuthenticator{actor: builtinOAuthTeamKeyActor(uuid.New())}
	security := &mockSecurityService{}
	rec := serveBuiltinOAuth(t, AuthOptions{BuiltinOAuthAuthenticator: authenticator, CredentialVerifier: stubCredentialVerifier{valid: true}, CredentialLookupPrefixes: func(string) []string { return []string{"dmor_refresh"} }}, security, "/mcp", "/mcp", "dmor_refresh-token", nil)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), `"code":"AUTH_INVALID"`)
	require.Zero(t, authenticator.calls)
	require.True(t, security.recordAuthFailureCalled)
	require.Equal(t, "OAUTH_REFRESH_AS_BEARER", security.recordAuthFailureReason)
	require.Contains(t, security.secrets, "dmor_refresh-token")
}

func TestBuiltinOAuthAccessTokenRejectedWithoutAuthenticator(t *testing.T) {
	// /ui/api/* never configures the built-in authenticator.
	security := &mockSecurityService{}
	rec := serveBuiltinOAuth(t, AuthOptions{CredentialVerifier: stubCredentialVerifier{valid: true}, CredentialLookupPrefixes: func(string) []string { return []string{"dmoa_access"} }}, security, "/ui/api/session", "/ui/api/session", "dmoa_access-token", nil)
	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), `"code":"AUTH_INVALID"`)
	require.Equal(t, "OAUTH_INVALID", security.recordAuthFailureReason)
	require.Equal(t, "api", security.recordAuthFailureSurface)
}

func TestBuiltinOAuthFailureClassification(t *testing.T) {
	for _, test := range []struct {
		name         string
		err          error
		status       int
		code         string
		countsForBan bool
	}{
		{name: "expired", err: accessservice.ErrOAuthTokenExpired, status: http.StatusUnauthorized, code: "AUTH_EXPIRED"},
		{name: "invalid", err: accessservice.ErrOAuthTokenInvalid, status: http.StatusUnauthorized, code: "AUTH_INVALID", countsForBan: true},
		{name: "denied", err: accessservice.ErrOAuthAccessDenied, status: http.StatusForbidden, code: "FORBIDDEN", countsForBan: true},
		{name: "unavailable", err: accessservice.ErrOAuthProviderUnavailable, status: http.StatusServiceUnavailable, code: "SERVICE_UNAVAILABLE"},
		{name: "storage", err: errors.New("storage failed"), status: http.StatusInternalServerError, code: "INTERNAL_ERROR"},
	} {
		t.Run(test.name, func(t *testing.T) {
			security := &mockSecurityService{}
			audit := &mockAuditService{}
			e := newTestEcho()
			e.Use(AuthMiddlewareWithOptions(lookupForbiddenRepository(t), audit, security, AuthOptions{BuiltinOAuthAuthenticator: &stubBuiltinOAuthAuthenticator{err: test.err}}))
			e.POST(MCPAliasRoute, func(c *echo.Context) error { return c.NoContent(http.StatusOK) })
			req := httptest.NewRequest(http.MethodPost, "/mcp/c/team-a", nil)
			req.Header.Set("Authorization", "Bearer dmoa_token")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			require.Equal(t, test.status, rec.Code)
			require.Contains(t, rec.Body.String(), `"code":"`+test.code+`"`)
			require.Equal(t, test.countsForBan, security.recordAuthFailureCalled)
			if test.countsForBan {
				require.Equal(t, "mcp", security.recordAuthFailureSurface)
			}
			require.True(t, audit.authFailureCalled)
			require.Equal(t, "oauth", audit.authFailureParams.entityType)
		})
	}
}

type recordingGrantActivity struct {
	grants []uuid.UUID
}

func (r *recordingGrantActivity) RecordGrantUsed(grantID uuid.UUID, _ time.Time) {
	r.grants = append(r.grants, grantID)
}

type recordingLastUsed struct {
	credentials []uuid.UUID
}

func (r *recordingLastUsed) RecordLastUsed(id uuid.UUID, _ time.Time) {
	r.credentials = append(r.credentials, id)
}

func TestLastUsedMiddlewareRecordsOAuthCredentialAndGrant(t *testing.T) {
	credentialID := uuid.New()
	grantID := uuid.New()
	for _, test := range []struct {
		name        string
		principal   *Principal
		credentials int
		grants      int
	}{
		{name: "team key oauth", principal: &Principal{AuthMethod: "oauth", CredentialID: &credentialID, OAuthGrantID: &grantID}, credentials: 1, grants: 1},
		{name: "sso oauth", principal: &Principal{AuthMethod: "oauth", OAuthGrantID: &grantID}, grants: 1},
		{name: "external oauth", principal: &Principal{AuthMethod: "oauth"}},
		{name: "api key", principal: &Principal{AuthMethod: "api_key", CredentialID: &credentialID}, credentials: 1},
		{name: "portal session", principal: &Principal{AuthMethod: "credential_session", CredentialID: &credentialID}},
	} {
		t.Run(test.name, func(t *testing.T) {
			lastUsed := &recordingLastUsed{}
			grants := &recordingGrantActivity{}
			c := echo.New().NewContext(httptest.NewRequest(http.MethodPost, "/mcp", nil), httptest.NewRecorder())
			c.SetRequest(c.Request().WithContext(SetPrincipalForTest(c.Request().Context(), test.principal)))
			require.NoError(t, LastUsedMiddlewareWithGrantActivity(lastUsed, grants)(func(*echo.Context) error { return nil })(c))
			require.Len(t, lastUsed.credentials, test.credentials)
			require.Len(t, grants.grants, test.grants)
		})
	}
}

func TestMCPAliasRouteNormalization(t *testing.T) {
	require.Equal(t, "/mcp", rateLimitRoutePath(MCPAliasRoute))
	require.True(t, isMCPRoute(MCPAliasRoute))
	c := echo.New().NewContext(httptest.NewRequest(http.MethodPost, "/mcp/c/team-a", nil), httptest.NewRecorder())
	c.SetPath(MCPAliasRoute)
	require.Equal(t, "mcp", authFailureSurface(c))
}

func TestAuthFailureCaptureProtectsOAuthSecrets(t *testing.T) {
	for _, test := range []struct {
		name        string
		contentType string
		body        string
		secrets     []string
	}{
		{
			name:        "form",
			contentType: "application/x-www-form-urlencoded",
			body:        url.Values{"code": {"form-code"}, "code_verifier": {"form-verifier"}, "refresh_token": {"dmor_one", "dmor_two"}, "client_secret": {"form-client-secret"}, "token": {"dmoa_revoke"}}.Encode(),
			secrets:     []string{"form-code", "form-verifier", "dmor_one", "dmor_two", "form-client-secret", "dmoa_revoke", "query-access"},
		},
		{
			name:        "json",
			contentType: "application/json",
			body:        `{"method":"team_key","team_key":"dm_json-team-key","csrf_token":"json-csrf","api_key":"json-api-key"}`,
			secrets:     []string{"dm_json-team-key", "json-csrf", "json-api-key", "query-access"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := echo.New()
			e.POST("/oauth/token", func(c *echo.Context) error {
				// Handlers consume the body before a rejection is captured.
				PreserveAuthFailureBody(c)
				if test.contentType == "application/x-www-form-urlencoded" {
					require.NoError(t, c.Request().ParseForm())
				} else {
					_, err := io.ReadAll(c.Request().Body)
					require.NoError(t, err)
				}
				captured := CaptureAuthFailureRequest(c, "oauth failure")
				secrets := requestctx.AuthenticationSecretsFromContext(c.Request().Context())
				for _, secret := range test.secrets {
					require.Contains(t, secrets, secret)
				}
				encoded, err := json.Marshal(captured)
				require.NoError(t, err)
				protected, state := observability.NewCredentialProtector().ProtectDiagnosticBytes(encoded, 1<<20, secrets...)
				require.Equal(t, observability.CredentialProtectionAvailable, state)
				for _, secret := range test.secrets {
					require.NotContains(t, string(protected), secret)
				}
				return c.NoContent(http.StatusBadRequest)
			})
			req := httptest.NewRequest(http.MethodPost, "/oauth/token?access_token=query-access", strings.NewReader(test.body))
			req.Header.Set("Content-Type", test.contentType)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			require.Equal(t, http.StatusBadRequest, rec.Code)
		})
	}
}

func TestOAuthSecretBodyValuesIgnoresNestedUserContent(t *testing.T) {
	// MCP JSON-RPC arguments named like OAuth fields are user content, not
	// credentials; registering them would over-redact ban diagnostics.
	require.Empty(t, OAuthSecretBodyValues(`{"jsonrpc":"2.0","method":"tools/call","params":{"arguments":{"code":"x = 1","token":"t"}}}`))
	require.Empty(t, OAuthSecretBodyValues(`[{"code":"listed"}]`))
	require.Equal(t, []string{"form-code"}, OAuthSecretBodyValues("code=form-code&state=s"))
	require.ElementsMatch(t, []string{"upper", "mixed"}, OAuthSecretBodyValues(`{"TEAM_KEY":"upper","Team_Key":"mixed","state":"s"}`))
	require.Empty(t, OAuthSecretBodyValues("   "))
}

func TestAddAuthenticationSecretsMerges(t *testing.T) {
	c := echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/", nil), httptest.NewRecorder())
	c.SetRequest(c.Request().WithContext(requestctx.WithAuthenticationSecrets(c.Request().Context(), "first")))
	AddAuthenticationSecrets(c, "second", "", "first")
	require.Equal(t, []string{"first", "second"}, requestctx.AuthenticationSecretsFromContext(c.Request().Context()))
}
