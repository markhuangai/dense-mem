package middleware

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/settings"
)

type stubCredentialVerifier struct {
	valid bool
	err   error
}

func (s stubCredentialVerifier) Verify(context.Context, string, string) (bool, error) {
	return s.valid, s.err
}

type stubOAuthBearerAuthenticator struct {
	actor    *domain.AuthenticatedActor
	err      error
	rawToken string
	calls    int
}

func (s *stubOAuthBearerAuthenticator) AuthenticateOAuthBearer(_ context.Context, rawToken string) (*domain.AuthenticatedActor, error) {
	s.calls++
	s.rawToken = rawToken
	return s.actor, s.err
}

func TestAuthMiddlewareRejectsCredentialVerificationAndEntitlementFailures(t *testing.T) {
	rawKey := "testprefix12345678901234567890"
	teamID := uuid.New()
	credentialID := uuid.New()
	baseCredential := testCredential(credentialID, teamID)
	baseCredential.Name = "Canonical credential"
	baseCredential.KeyHash = "encoded-hash"
	baseCredential.KeyPrefix = crypto.GetKeyPrefix(rawKey)
	baseCredential.Scopes = []string{"read"}
	baseCredential.Role = accessservice.CredentialRoleMember

	tests := []struct {
		name      string
		verifier  stubCredentialVerifier
		validator SSOEntitlementValidator
		want      int
	}{
		{
			name:     "verifier unavailable",
			verifier: stubCredentialVerifier{err: context.DeadlineExceeded},
			want:     http.StatusServiceUnavailable,
		},
		{
			name:     "credential material does not verify",
			verifier: stubCredentialVerifier{},
			want:     http.StatusUnauthorized,
		},
		{
			name:     "entitlement no longer resolves a credential",
			verifier: stubCredentialVerifier{valid: true},
			validator: mockSSOEntitlementValidator{validateFunc: func(context.Context, *domain.Credential) (*domain.Credential, error) {
				return nil, nil
			}},
			want: http.StatusForbidden,
		},
		{
			name:     "entitlement returns an unbound credential",
			verifier: stubCredentialVerifier{valid: true},
			validator: mockSSOEntitlementValidator{validateFunc: func(_ context.Context, credential *domain.Credential) (*domain.Credential, error) {
				validated := *credential
				validated.TeamID = uuid.Nil
				return &validated, nil
			}},
			want: http.StatusUnauthorized,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newTestEcho()
			var observed context.Context
			e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
				return func(c *echo.Context) error {
					err := next(c)
					observed = c.Request().Context()
					return err
				}
			})
			repo := &mockCredentialRepository{getActiveByPrefixFunc: func(context.Context, string) (*domain.Credential, error) {
				credential := *baseCredential
				return &credential, nil
			}}
			e.Use(AuthMiddlewareWithOptions(repo, nil, nil, AuthOptions{
				CredentialVerifier:       tt.verifier,
				CredentialLookupPrefixes: crypto.GetLookupPrefixes,
				SSOEntitlementValidator:  tt.validator,
			}))
			handlerCalled := false
			e.GET("/test", func(c *echo.Context) error {
				handlerCalled = true
				return c.NoContent(http.StatusOK)
			})

			req := httptest.NewRequest(http.MethodGet, "/test", nil)
			req.Header.Set("Authorization", "Bearer "+rawKey)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			assert.False(t, handlerCalled)
			assert.Equal(t, tt.want, rec.Code)
			require.NotNil(t, observed)
			assert.Equal(t, []string{rawKey}, requestctx.AuthenticationSecretsFromContext(observed))
		})
	}
}

func TestAuthMiddleware_SSOSessionFailureIsAuditedAndRecorded(t *testing.T) {
	e := newTestEcho()
	mockAudit := &mockAuditService{}
	mockSecurity := &mockSecurityService{}
	var observed context.Context
	authenticator := mockSSOSessionAuthenticator{
		authenticateFunc: func(ctx context.Context, sessionToken, csrfToken string, requireCSRF bool) (*domain.AuthenticatedActor, error) {
			return nil, accessservice.ErrSSOAccessDenied
		},
	}
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			err := next(c)
			observed = c.Request().Context()
			return err
		}
	})
	e.Use(AuthMiddlewareWithOptions(&mockCredentialRepository{}, mockAudit, mockSecurity, AuthOptions{
		SSOSessionAuthenticator: authenticator,
		AllowMissingCredentials: true,
	}))

	req := httptest.NewRequest(http.MethodGet, "/ui/api/session", nil)
	req.RemoteAddr = "198.51.100.10:12345"
	req.AddCookie(&http.Cookie{Name: accessservice.SSOSessionCookieName, Value: "session-token"})
	rec := httptest.NewRecorder()
	handlerCalled := false
	e.GET("/ui/api/session", func(c *echo.Context) error {
		handlerCalled = true
		return c.String(http.StatusOK, "ok")
	})

	e.ServeHTTP(rec, req)

	assert.False(t, handlerCalled)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.True(t, mockAudit.authFailureCalled)
	assert.True(t, mockSecurity.recordAuthFailureCalled)
	assert.Equal(t, "SSO_AUTH_INVALID", mockSecurity.recordAuthFailureReason)
	assert.Equal(t, "api", mockSecurity.recordAuthFailureSurface)
	assert.Equal(t, "198.51.100.10", mockSecurity.recordAuthFailureIP)
	require.NotNil(t, observed)
	assert.ElementsMatch(t, []string{"session-token", req.Header.Get("Cookie")}, requestctx.AuthenticationSecretsFromContext(observed))
}

func TestAuthMiddleware_OptionalMissingCredentialsHasNoFailureSideEffects(t *testing.T) {
	e := newTestEcho()
	mockAudit := &mockAuditService{}
	mockSecurity := &mockSecurityService{}
	handlerCalled := false

	e.Use(AuthMiddlewareWithOptions(&mockCredentialRepository{}, mockAudit, mockSecurity, AuthOptions{
		AllowMissingCredentials: true,
	}))
	e.GET("/ui/api/session", func(c *echo.Context) error {
		handlerCalled = true
		return c.NoContent(http.StatusUnauthorized)
	})

	req := httptest.NewRequest(http.MethodGet, "/ui/api/session", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.True(t, handlerCalled)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.False(t, mockAudit.authFailureCalled)
	assert.False(t, mockSecurity.recordAuthFailureCalled)
}

func TestAuthMiddlewareOAuthBearerSetsImmutablePrincipal(t *testing.T) {
	teamID := uuid.New()
	identityID := uuid.New()
	membershipID := uuid.New()
	ownerID := uuid.New()
	providerID := uuid.New()
	actor := testSSOActor(teamID, identityID, membershipID, ownerID, &providerID, []string{"read"})
	actor.Membership.MemorySpaceID = uuid.New()
	actor.Membership.TeamSharedSpaceID = uuid.New()
	authenticator := &stubOAuthBearerAuthenticator{actor: actor}
	rawToken := "header.payload.signature"
	e := newTestEcho()
	e.Use(AuthMiddlewareWithOptions(&mockCredentialRepository{}, nil, nil, AuthOptions{
		OAuthBearerAuthenticator: authenticator,
	}))
	e.GET("/mcp", func(c *echo.Context) error {
		principal := GetPrincipal(c.Request().Context())
		assert.NotNil(t, principal)
		assert.Equal(t, teamID, principal.TeamID)
		assert.Equal(t, identityID, principal.IdentityID)
		assert.Equal(t, membershipID, principal.MembershipID)
		assert.Equal(t, ownerID, principal.OwnerID)
		assert.Equal(t, "oauth", principal.AuthMethod)
		assert.Nil(t, principal.CredentialID)
		assert.Equal(t, []string{"read"}, principal.Grants)
		assert.Equal(t, []domain.MemorySpaceAccess{
			{ID: actor.Membership.TeamSharedSpaceID, Kind: domain.MemorySpaceTeamShared},
			{ID: actor.Membership.MemorySpaceID, Kind: domain.MemorySpacePrivate},
		}, principal.AllowedSpaces)
		assert.Empty(t, c.Request().Header.Get("Authorization"))
		assert.Equal(t, []string{rawToken}, requestctx.AuthenticationSecretsFromContext(c.Request().Context()))
		return c.NoContent(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+rawToken)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, 1, authenticator.calls)
	assert.Equal(t, rawToken, authenticator.rawToken)
}

func TestAuthMiddlewareOAuthBearerMapsBoundedErrors(t *testing.T) {
	tests := []struct {
		name                string
		err                 error
		wantStatus          int
		wantCode            string
		wantSecurityFailure bool
	}{
		{name: "expired", err: accessservice.ErrOAuthTokenExpired, wantStatus: http.StatusUnauthorized, wantCode: "AUTH_EXPIRED", wantSecurityFailure: true},
		{name: "invalid", err: accessservice.ErrOAuthTokenInvalid, wantStatus: http.StatusUnauthorized, wantCode: "AUTH_INVALID", wantSecurityFailure: true},
		{name: "ambiguous team", err: accessservice.ErrOAuthTeamRequired, wantStatus: http.StatusBadRequest, wantCode: "team_required"},
		{name: "membership denied", err: accessservice.ErrOAuthAccessDenied, wantStatus: http.StatusForbidden, wantCode: "FORBIDDEN", wantSecurityFailure: true},
		{name: "provider unavailable", err: accessservice.ErrOAuthProviderUnavailable, wantStatus: http.StatusServiceUnavailable, wantCode: "SERVICE_UNAVAILABLE"},
		{name: "unknown", err: errors.New("backend details"), wantStatus: http.StatusInternalServerError, wantCode: "INTERNAL_ERROR"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			audit := &mockAuditService{}
			security := &mockSecurityService{}
			var observed context.Context
			e := newTestEcho()
			e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
				return func(c *echo.Context) error {
					err := next(c)
					observed = c.Request().Context()
					return err
				}
			})
			e.Use(AuthMiddlewareWithOptions(&mockCredentialRepository{}, audit, security, AuthOptions{
				OAuthBearerAuthenticator: &stubOAuthBearerAuthenticator{err: test.err},
			}))
			e.GET("/mcp", func(c *echo.Context) error { return c.NoContent(http.StatusOK) })
			req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
			req.Header.Set("Authorization", "Bearer header.payload.signature")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			assert.Equal(t, test.wantStatus, rec.Code)
			assert.Contains(t, rec.Body.String(), `"code":"`+test.wantCode+`"`)
			assert.NotContains(t, rec.Body.String(), "backend details")
			assert.True(t, audit.authFailureCalled)
			assert.Equal(t, "oauth", audit.authFailureParams.entityType)
			assert.Equal(t, test.wantSecurityFailure, security.recordAuthFailureCalled)
			require.NotNil(t, observed)
			wantSecrets := []string{"header.payload.signature"}
			if test.wantSecurityFailure {
				wantSecrets = append(wantSecrets, req.Header.Get("Authorization"))
			}
			assert.ElementsMatch(t, wantSecrets, requestctx.AuthenticationSecretsFromContext(observed))
		})
	}
}

func TestMCPConnectionCutoverExternalBearerRequiresTeamClaim(t *testing.T) {
	for _, test := range []struct {
		route, path, kind string
	}{
		{"/mcp", "/mcp", "default"},
		{MCPAliasRoute, "/mcp/c/second", "alias"},
	} {
		t.Run(test.kind, func(t *testing.T) {
			var logs bytes.Buffer
			e := newTestEcho()
			e.Logger = observability.NewConsoleWithProtector(slog.LevelWarn, observability.NewCredentialProtector(), &logs).ContextSlog()
			e.Use(AuthMiddlewareWithOptions(lookupForbiddenRepository(t), nil, nil, AuthOptions{
				OAuthBearerAuthenticator: &stubOAuthBearerAuthenticator{err: accessservice.ErrOAuthTeamRequired},
			}))
			e.POST(test.route, func(c *echo.Context) error { return c.NoContent(http.StatusOK) })
			req := httptest.NewRequest(http.MethodPost, test.path, nil)
			req.Header.Set("Authorization", "Bearer header.payload.signature")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			require.Equal(t, http.StatusBadRequest, rec.Code)
			var response httperr.APIError
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &response))
			require.Equal(t, "team_required", string(response.Code))
			require.Equal(t, "obtain a new access token with the configured team claim for an entitled team", response.Message)
			var record map[string]any
			require.NoError(t, json.Unmarshal(logs.Bytes(), &record))
			require.Subset(t, record, map[string]any{
				"level": "WARN", "stage": "mcp_oauth_auth", "reason_code": "team_required",
				"auth_source": "external_oauth_idp", "resource_kind": test.kind, "route": test.route,
			})
		})
	}
}

func TestAuthMiddlewareOAuthTeamRequiredDoesNotCountTowardAutomaticBan(t *testing.T) {
	securityRepo := newOAuthAuthSecurityRepository(2)
	security := settings.NewSecurityService(securityRepo, nil)
	audit := &mockAuditService{}
	authenticator := &stubOAuthBearerAuthenticator{err: accessservice.ErrOAuthTeamRequired}
	e := newTestEcho()
	e.Use(AuthMiddlewareWithOptions(&mockCredentialRepository{}, audit, security, AuthOptions{
		OAuthBearerAuthenticator: authenticator,
	}))
	e.GET("/mcp", func(c *echo.Context) error { return c.NoContent(http.StatusOK) })

	request := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		req.RemoteAddr = "192.0.2.10:12345"
		req.Header.Set("Authorization", "Bearer header.payload.signature")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}

	for range 2 {
		rec := request()
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Body.String(), `"code":"team_required"`)
		assert.True(t, audit.authFailureCalled)
		audit.authFailureCalled = false
	}
	assert.Empty(t, securityRepo.failures)
	assert.Empty(t, securityRepo.bans)

	authenticator.err = errors.New("repository unavailable")
	for range 2 {
		rec := request()
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Contains(t, rec.Body.String(), `"code":"INTERNAL_ERROR"`)
		assert.True(t, audit.authFailureCalled)
		audit.authFailureCalled = false
	}
	assert.Empty(t, securityRepo.failures)
	assert.Empty(t, securityRepo.bans)

	authenticator.err = accessservice.ErrOAuthTokenInvalid
	for range 2 {
		rec := request()
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Contains(t, rec.Body.String(), `"code":"AUTH_INVALID"`)
		assert.True(t, audit.authFailureCalled)
		audit.authFailureCalled = false
	}
	assert.Equal(t, 2, securityRepo.failures["192.0.2.10"])
	assert.Contains(t, securityRepo.bans, "192.0.2.10")
}

func TestAuthMiddlewareOAuthOnlyRejectsBrowserCookies(t *testing.T) {
	authenticator := &stubOAuthBearerAuthenticator{}
	e := newTestEcho()
	e.Use(AuthMiddlewareWithOptions(&mockCredentialRepository{}, nil, nil, AuthOptions{
		OAuthBearerAuthenticator: authenticator,
	}))
	e.GET("/mcp", func(c *echo.Context) error { return c.NoContent(http.StatusOK) })
	req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	req.AddCookie(&http.Cookie{Name: accessservice.SSOSessionCookieName, Value: "sso-session"})
	req.AddCookie(&http.Cookie{Name: accessservice.UserPortalSessionCookieName, Value: "portal-session"})
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Zero(t, authenticator.calls)
}

type oauthAuthSecurityRepository struct {
	settings domain.SecuritySettings
	failures map[string]int
	bans     map[string]*domain.SecurityIPBan
}

func newOAuthAuthSecurityRepository(failureThreshold int) *oauthAuthSecurityRepository {
	return &oauthAuthSecurityRepository{
		settings: domain.SecuritySettings{
			Enabled:              true,
			FailureThreshold:     failureThreshold,
			FailureWindowSeconds: 600,
		},
		failures: map[string]int{},
		bans:     map[string]*domain.SecurityIPBan{},
	}
}

func (r *oauthAuthSecurityRepository) GetSettings(context.Context) (*domain.SecuritySettings, error) {
	settings := r.settings
	return &settings, nil
}

func (r *oauthAuthSecurityRepository) UpdateSettings(_ context.Context, settings domain.SecuritySettings) (*domain.SecuritySettings, error) {
	r.settings = settings
	return &settings, nil
}

func (r *oauthAuthSecurityRepository) GetActiveBan(_ context.Context, ip string, now time.Time) (*domain.SecurityIPBan, error) {
	ban := r.bans[ip]
	if ban == nil || !ban.ActiveAt(now) {
		return nil, nil
	}
	copy := *ban
	return &copy, nil
}

func (r *oauthAuthSecurityRepository) RecordFailure(_ context.Context, ip, surface, reason string, _ int, now time.Time) (*domain.SecurityIPFailure, error) {
	r.failures[ip]++
	return &domain.SecurityIPFailure{
		IP:            ip,
		FailureCount:  r.failures[ip],
		FirstFailedAt: now,
		LastFailedAt:  now,
		LastReason:    reason,
		LastSurface:   surface,
		UpdatedAt:     now,
	}, nil
}

func (r *oauthAuthSecurityRepository) UpsertBan(_ context.Context, ban *domain.SecurityIPBan) (bool, error) {
	copy := *ban
	r.bans[ban.IP] = &copy
	return true, nil
}

func (r *oauthAuthSecurityRepository) ListBans(context.Context, bool, int, int) ([]domain.SecurityIPBan, int64, error) {
	return nil, int64(len(r.bans)), nil
}

func (r *oauthAuthSecurityRepository) DeleteBan(_ context.Context, ip string, _ time.Time) error {
	delete(r.bans, ip)
	delete(r.failures, ip)
	return nil
}
