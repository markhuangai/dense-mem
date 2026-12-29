package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
)

type stubCredentialVerifier struct {
	valid bool
	err   error
}

func (s stubCredentialVerifier) Verify(context.Context, string, string) (bool, error) {
	return s.valid, s.err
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

func TestAuthMiddlewareRejectsCorporateBearerBeforeKeyLookup(t *testing.T) {
	const raw = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJlbXBsb3llZSJ9.signature"
	for _, path := range []string{"/mcp", "/mcp/c/work"} {
		e := newTestEcho()
		e.Use(AuthMiddlewareWithOptions(lookupForbiddenRepository(t), nil, nil, AuthOptions{
			CredentialVerifier: stubCredentialVerifier{valid: true}, CredentialLookupPrefixes: crypto.GetLookupPrefixes,
		}))
		route := "/mcp"
		if path != "/mcp" {
			route = MCPAliasRoute
		}
		e.GET(route, func(c *echo.Context) error { return c.NoContent(http.StatusOK) })
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, http.StatusUnauthorized, rec.Code)
		require.Contains(t, rec.Body.String(), "AUTH_INVALID")
		require.NotContains(t, rec.Body.String(), raw)
	}
}

func TestAuthMiddlewareOAuthOnlyRejectsBrowserCookies(t *testing.T) {
	e := newTestEcho()
	e.Use(AuthMiddlewareWithOptions(&mockCredentialRepository{}, nil, nil, AuthOptions{}))
	e.GET("/mcp", func(c *echo.Context) error { return c.NoContent(http.StatusOK) })
	req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	req.AddCookie(&http.Cookie{Name: accessservice.SSOSessionCookieName, Value: "sso-session"})
	req.AddCookie(&http.Cookie{Name: accessservice.UserPortalSessionCookieName, Value: "portal-session"})
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}
