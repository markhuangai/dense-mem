package http

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/markhuangai/dense-mem/internal/domain"
	httpmw "github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/observability"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/stretchr/testify/require"
)

func TestUserPortalDocumentUsesTrustedMountAtEveryEntry(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "user.html"), []byte(`<html><head></head><body><script src="./assets/app.js"></script></body></html>`), 0600))
	e := echo.New()
	e.HTTPErrorHandler = httperr.ErrorHandler
	registerUserPortalStatic(e, dir, "/lab")
	for _, entry := range []string{"/ui", "/ui/", "/ui/oauth/authorize?request=example", "/ui/deep/link"} {
		req := httptest.NewRequest(http.MethodGet, entry, nil)
		req.Header.Set("X-Forwarded-Prefix", "/evil")
		res := httptest.NewRecorder()
		e.ServeHTTP(res, req)
		require.Equal(t, 200, res.Code)
		require.Contains(t, res.Body.String(), `<base href="/lab/ui/">`)
		require.Contains(t, res.Body.String(), `name="dense-mem-portal-base" content="/lab"`)
		require.Contains(t, res.Body.String(), accessservice.NewUserPortalCookiePolicy("/lab").CSRFName)
		require.NotContains(t, res.Body.String(), "/evil")
	}
	res := httptest.NewRecorder()
	e.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/ui/api/unknown", nil))
	require.Equal(t, 404, res.Code)
}

func TestUserPortalScopedCookieSetAndClearMatch(t *testing.T) {
	policy := accessservice.NewUserPortalCookiePolicy("/lab")
	e := echo.New()
	res := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/ui", nil), res)
	setUserPortalCookie(c, policy.SessionName, "opaque", true, true, time.Now().Add(time.Hour), true, policy.SessionPath)
	setSSOCookie(c, policy.SSOSessionName, "sso", true, time.Now().Add(time.Hour), true, policy.SSOPath)
	clearUserPortalCookie(c, policy.SessionName, true, true, policy.SessionPath)
	clearSSOCookie(c, policy.SSOSessionName, true, policy.SSOPath)
	cookies := res.Result().Cookies()
	require.Len(t, cookies, 4)
	require.Equal(t, cookies[0].Name, cookies[2].Name)
	require.Equal(t, cookies[0].Path, cookies[2].Path)
	require.Equal(t, cookies[1].Name, cookies[3].Name)
	require.Equal(t, cookies[1].Path, cookies[3].Path)
	require.True(t, cookies[0].Secure)
	require.True(t, cookies[1].HttpOnly)
	require.True(t, cookies[3].HttpOnly)
	require.Equal(t, -1, cookies[2].MaxAge)
	require.Equal(t, -1, cookies[3].MaxAge)
}

func TestUserPortalRootDocumentCanonicalBase(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "user.html"), []byte("<html><head></head></html>"), 0600))
	for _, base := range []string{"", "/"} {
		e := echo.New()
		registerUserPortalStatic(e, dir, base)
		res := httptest.NewRecorder()
		e.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/ui/deep/link", nil))
		require.Equal(t, 200, res.Code)
		require.Contains(t, res.Body.String(), `<base href="/ui/">`)
		require.Contains(t, res.Body.String(), `name="dense-mem-portal-base" content=""`)
		require.NotContains(t, res.Body.String(), `href="//`)
	}
}

func TestPrefixedAnonymousProbeIgnoresLegacyCookieDiagnostics(t *testing.T) {
	for _, name := range []string{accessservice.NewUserPortalCookiePolicy("").SSOSessionName, accessservice.NewUserPortalCookiePolicy("/other").SessionName, accessservice.NewUserPortalCookiePolicy("/lab").SessionName} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			e := NewServer(nil, observability.NewConsoleWithProtector(slog.LevelInfo, nil, &logs), HealthConfig{})
			e.GET("/ui/api/session", func(c *echo.Context) error {
				captured := httpmw.CaptureAuthFailureRequest(c, "missing")
				want := "missing"
				if name == accessservice.NewUserPortalCookiePolicy("/lab").SessionName {
					want = "cookie"
				}
				require.Equal(t, want, captured.AuthScheme)
				payload, err := json.Marshal(captured)
				require.NoError(t, err)
				require.NotContains(t, string(payload), "legacy-cookie-sensitive")
				return httperr.New(httperr.AUTH_MISSING, "missing")
			}, httpmw.AuthMiddlewareWithOptions(nil, nil, nil, httpmw.AuthOptions{UserPortalBasePath: "/lab", AllowMissingCredentials: true}))
			req := httptest.NewRequest(http.MethodGet, "/ui/api/session", nil)
			req.AddCookie(&http.Cookie{Name: name, Value: "legacy-cookie-sensitive"})
			res := httptest.NewRecorder()
			e.ServeHTTP(res, req)
			require.Equal(t, 401, res.Code)
			var record map[string]any
			require.NoError(t, json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &record))
			want := "INFO"
			if name == accessservice.NewUserPortalCookiePolicy("/lab").SessionName {
				want = "ERROR"
			}
			require.Equal(t, want, record["level"])
			require.NotContains(t, logs.String(), "legacy-cookie-sensitive")
		})
	}
}

type portalPrefixRuntime struct {
	cfg accessservice.SSORuntimeConfig
}

func (f portalPrefixRuntime) SSORuntimeConfig(context.Context) (accessservice.SSORuntimeConfig, error) {
	return f.cfg, nil
}

type portalPrefixSSOStore struct {
	accessservice.SSOStore
	providers []*domain.SSOProvider
}

func (f portalPrefixSSOStore) ListEnabledProviders(context.Context) ([]*domain.SSOProvider, error) {
	return f.providers, nil
}

type portalPrefixOAuthStore struct{ accessservice.OAuthASStore }

func (portalPrefixOAuthStore) CountActiveGrants(context.Context, time.Time) (int64, error) {
	return 0, nil
}

func TestControlOAuthStatusRemainsAvailableWithPortalMismatch(t *testing.T) {
	for _, tc := range []struct {
		name, issuer, sso string
		providers         []*domain.SSOProvider
		mode              string
	}{
		{name: "dormant", mode: "dormant"},
		{name: "equal root bases", issuer: "https://memory.example", sso: "https://memory.example", mode: "builtin"},
		{name: "equal wrong mount bases", issuer: "https://memory.example/other", sso: "https://memory.example/other", mode: "builtin"},
		{name: "external", issuer: "https://memory.example/lab", sso: "https://memory.example/other", mode: "external", providers: []*domain.SSOProvider{{Name: "External", Kind: domain.SSOProviderKindGenericOIDC, IssuerURL: "https://identity.example", ClientID: "portal-client", Enabled: true, ProtectedResource: domain.SSOProtectedResourceConfig{Enabled: true, OAuthProtectedResourceConfig: domain.OAuthProtectedResourceConfig{Audiences: []string{"dense-mem"}, JWKSSource: "discovery", Algorithms: []string{"RS256"}, ScopeClaim: "scope", TeamClaim: "team", ScopeMappings: []domain.OAuthScopeMapping{{ExternalScope: "memory.read", InternalScopes: []string{"read"}}}}}}}},

		{name: "unconfigured SSO", issuer: "https://memory.example/lab", mode: "builtin"},
		{name: "team key only", issuer: "https://memory.example/lab", sso: "https://memory.example/other", mode: "builtin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sso := accessservice.NewSSOService(portalPrefixSSOStore{providers: tc.providers}, accessservice.SSOConfig{UserPortalBasePath: "/lab", RuntimeConfig: portalPrefixRuntime{cfg: accessservice.SSORuntimeConfig{PublicBaseURL: tc.sso, MCPPublicBaseURL: tc.issuer}}})
			oauth := accessservice.NewOAuthASService(accessservice.OAuthASDeps{Authority: sso, SSO: sso, Store: portalPrefixOAuthStore{}})
			e := echo.New()
			h := controlOAuthHandler{oauth: oauth}
			e.GET("/control/api/oauth/status", h.status)
			res := httptest.NewRecorder()
			e.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/control/api/oauth/status", nil))
			require.Equal(t, 200, res.Code, res.Body.String())
			var body struct {
				Data controlOAuthStatusResponse `json:"data"`
			}
			require.NoError(t, json.Unmarshal(res.Body.Bytes(), &body))
			require.Equal(t, tc.mode, body.Data.AuthorityMode)
			require.False(t, body.Data.OriginsMatch)
			require.ErrorIs(t, sso.ValidateUserPortalSSO(t.Context()), accessservice.ErrSSOPortalBaseMismatch)
		})
	}
}

func (portalPrefixOAuthStore) GetAuthRequest(_ context.Context, requestHash, bindingHash string, _ time.Time) (*domain.OAuthAuthRequest, error) {
	if requestHash != accessservice.HashSSOToken(strings.Repeat("r", 43)) || bindingHash != accessservice.HashSSOToken(strings.Repeat("b", 43)) {
		return nil, domain.ErrOAuthRecordNotFound
	}
	return &domain.OAuthAuthRequest{RequestHash: requestHash, BrowserBindingHash: bindingHash, CSRFHash: accessservice.HashSSOToken(strings.Repeat("c", 43)), ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func TestOAuthSSOConsentRejectsMismatchedPortalBeforeSessionLookup(t *testing.T) {
	sso := accessservice.NewSSOService(portalPrefixSSOStore{}, accessservice.SSOConfig{UserPortalBasePath: "/lab", RuntimeConfig: portalPrefixRuntime{cfg: accessservice.SSORuntimeConfig{PublicBaseURL: "https://memory.example/other", MCPPublicBaseURL: "https://memory.example/lab"}}})
	service := accessservice.NewOAuthASService(accessservice.OAuthASDeps{Store: portalPrefixOAuthStore{}, Authority: sso, SSO: sso})
	h := oauthASHandler{basePath: "/lab", service: service}
	e := NewServer(nil, nil, HealthConfig{})
	e.GET("/oauth/requests/:requestId/sso", h.ssoConsent)
	req := httptest.NewRequest(http.MethodGet, "/oauth/requests/"+strings.Repeat("r", 43)+"/sso", nil)
	req.Header.Set(OAuthConsentCSRFHeader, strings.Repeat("c", 43))
	req.AddCookie(&http.Cookie{Name: OAuthBrowserCookieName, Value: strings.Repeat("b", 43)})
	req.AddCookie(&http.Cookie{Name: accessservice.NewUserPortalCookiePolicy("/lab").SSOSessionName, Value: "opaque-sensitive-session"})
	res := httptest.NewRecorder()
	e.ServeHTTP(res, req)
	require.Equal(t, http.StatusServiceUnavailable, res.Code, res.Body.String())
	require.Empty(t, res.Result().Cookies())
	require.Empty(t, res.Header().Get("Location"))
	require.NotContains(t, res.Body.String(), "opaque-sensitive-session")
}
