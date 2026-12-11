package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	nethttp "net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
	httpcontract "github.com/markhuangai/dense-mem/internal/http/contract"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/storage/inmem"
)

const oauthTestIssuer = "https://memory.example.test/base"

// fakeOAuthAS records transport inputs and returns canned service results.
type fakeOAuthAS struct {
	authority domain.OAuthAuthority

	registerBody []byte
	registerErr  error
	authorizeIn  accessservice.OAuthAuthorizeInput
	authorizeErr error
	authorizeOK  *accessservice.OAuthAuthorizeStart
	tokenIn      accessservice.OAuthTokenRequest
	tokenErr     error
	revokeArgs   []string
	revokeErr    error
	calls        int

	consentArgs []string
	consentErr  error
	consentView *accessservice.OAuthConsentView
	approval    accessservice.OAuthApproval
	redirectURL string
	previewKey  string
}

func (f *fakeOAuthAS) Authority(context.Context) domain.OAuthAuthority { return f.authority }

func (f *fakeOAuthAS) RegisterClient(_ context.Context, body []byte, _ string) (*domain.OAuthClient, error) {
	f.calls++
	f.registerBody = append([]byte(nil), body...)
	if f.registerErr != nil {
		return nil, f.registerErr
	}
	return &domain.OAuthClient{
		ClientID: "dmc_AAAAAAAAAAAAAAAAAAAAAA", RegistrationKind: domain.OAuthRegistrationDCR, ClientName: "Claude",
		RedirectURIs: []string{"http://127.0.0.1:33418/callback"}, GrantTypes: []string{"authorization_code", "refresh_token"},
		ResponseTypes: []string{"code"}, TokenEndpointAuthMethod: domain.OAuthTokenEndpointAuthNone, CreatedAt: time.Unix(1_800_000_000, 0),
	}, nil
}

func (f *fakeOAuthAS) BeginAuthorization(_ context.Context, in accessservice.OAuthAuthorizeInput) (*accessservice.OAuthAuthorizeStart, error) {
	f.calls++
	f.authorizeIn = in
	if f.authorizeErr != nil {
		return nil, f.authorizeErr
	}
	return f.authorizeOK, nil
}

func (f *fakeOAuthAS) ExchangeToken(_ context.Context, req accessservice.OAuthTokenRequest) (*accessservice.OAuthTokenResponse, error) {
	f.calls++
	f.tokenIn = req
	if f.tokenErr != nil {
		return nil, f.tokenErr
	}
	return &accessservice.OAuthTokenResponse{AccessToken: "dmoa_minted-access", TokenType: "Bearer", ExpiresIn: 3600, RefreshToken: "dmor_minted-refresh", Scope: "read write"}, nil
}

func (f *fakeOAuthAS) RevokeToken(_ context.Context, token, hint, clientID, clientIP string) error {
	f.calls++
	f.revokeArgs = []string{token, hint, clientID, clientIP}
	return f.revokeErr
}

func (f *fakeOAuthAS) LoadConsent(_ context.Context, requestID, binding string) (*accessservice.OAuthConsentView, error) {
	f.calls++
	f.consentArgs = []string{requestID, binding}
	return f.consentView, f.consentErr
}

func (f *fakeOAuthAS) PreviewTeamKey(_ context.Context, requestID, binding, csrf, teamKey, _ string) (*accessservice.OAuthKeyPreview, error) {
	f.calls++
	f.consentArgs = []string{requestID, binding, csrf}
	f.previewKey = teamKey
	if f.consentErr != nil {
		return nil, f.consentErr
	}
	return &accessservice.OAuthKeyPreview{TeamID: uuid.MustParse("11111111-1111-4111-8111-111111111111"), TeamName: "Team A", CredentialName: "laptop", Role: "member", Scopes: []string{"read"}, PrivateMemory: true, TeamSharedAccess: "read"}, nil
}

func (f *fakeOAuthAS) SSOConsentOptions(_ context.Context, requestID, binding, csrf, ssoToken string) (*accessservice.OAuthSSOConsentView, error) {
	f.calls++
	f.consentArgs = []string{requestID, binding, csrf, ssoToken}
	if f.consentErr != nil {
		return nil, f.consentErr
	}
	return &accessservice.OAuthSSOConsentView{ProviderID: uuid.MustParse("22222222-2222-4222-8222-222222222222"), DisplayName: "Ada", Email: "ada@example.test",
		Teams: []accessservice.OAuthSSOTeamOption{{TeamID: uuid.MustParse("33333333-3333-4333-8333-333333333333"), TeamName: "Team B", Role: "manager", Scopes: []string{"read", "write"}, TeamSharedAccess: "write"}}}, nil
}

func (f *fakeOAuthAS) Approve(_ context.Context, requestID, binding, csrf string, approval accessservice.OAuthApproval, _ string) (string, error) {
	f.calls++
	f.consentArgs = []string{requestID, binding, csrf}
	f.approval = approval
	return f.redirectURL, f.consentErr
}

func (f *fakeOAuthAS) Deny(_ context.Context, requestID, binding, csrf string) (string, error) {
	f.calls++
	f.consentArgs = []string{requestID, binding, csrf}
	return f.redirectURL, f.consentErr
}

type fakeOAuthBrowser struct {
	secure       bool
	providers    []*domain.SSOProvider
	providersErr error
}

func (f fakeOAuthBrowser) CookieSecure(context.Context) bool { return f.secure }

func (f fakeOAuthBrowser) ListOAuthSSOProviders(context.Context) ([]*domain.SSOProvider, error) {
	return f.providers, f.providersErr
}

type fakeOAuthRateLimit struct{ allowed bool }

func (f fakeOAuthRateLimit) Check(context.Context, string, string, int) (bool, int, time.Time, error) {
	return f.allowed, 0, time.Now().Add(30 * time.Second), nil
}

type oauthTestConfig struct{ limit int }

func (c oauthTestConfig) GetHTTPMaxBodyBytes() int      { return 1 << 20 }
func (c oauthTestConfig) GetRateLimitPerMinute() int    { return c.limit }
func (c oauthTestConfig) GetControlPortalToken() string { return "" }
func (c oauthTestConfig) GetAIVerifierModel() string    { return "" }
func (c oauthTestConfig) GetAIEmbeddingModel() string   { return "" }

// oauthLogRecorder keeps every context log record for adverse-path assertions.
type oauthLogRecorder struct {
	mu      sync.Mutex
	records []oauthLogRecord
}

type oauthLogRecord struct {
	level   string
	message string
	attrs   map[string]string
	secrets []string
}

func (l *oauthLogRecorder) record(ctx context.Context, level, message string, attrs []httpcontract.LogAttr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	values := map[string]string{}
	for _, attr := range attrs {
		values[attr.Key] = fmt.Sprint(attr.Value)
	}
	l.records = append(l.records, oauthLogRecord{level: level, message: message, attrs: values, secrets: requestctx.AuthenticationSecretsFromContext(ctx)})
}

func (l *oauthLogRecorder) find(level, key, value string) *oauthLogRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.records {
		if l.records[i].level == level && l.records[i].attrs[key] == value {
			return &l.records[i]
		}
	}
	return nil
}

func (l *oauthLogRecorder) dump() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return fmt.Sprintf("%+v", l.records)
}

func (l *oauthLogRecorder) Info(string, ...httpcontract.LogAttr)         {}
func (l *oauthLogRecorder) Error(string, error, ...httpcontract.LogAttr) {}
func (l *oauthLogRecorder) Warn(string, ...httpcontract.LogAttr)         {}
func (l *oauthLogRecorder) Debug(string, ...httpcontract.LogAttr)        {}
func (l *oauthLogRecorder) With(...httpcontract.LogAttr) httpcontract.LogProvider {
	return l
}
func (l *oauthLogRecorder) InfoContext(ctx context.Context, msg string, attrs ...httpcontract.LogAttr) {
	l.record(ctx, "info", msg, attrs)
}
func (l *oauthLogRecorder) WarnContext(ctx context.Context, msg string, attrs ...httpcontract.LogAttr) {
	l.record(ctx, "warn", msg, attrs)
}
func (l *oauthLogRecorder) ErrorContext(ctx context.Context, msg string, _ error, attrs ...httpcontract.LogAttr) {
	l.record(ctx, "error", msg, attrs)
}
func (l *oauthLogRecorder) DebugContext(ctx context.Context, msg string, attrs ...httpcontract.LogAttr) {
	l.record(ctx, "debug", msg, attrs)
}

type oauthASTestServer struct {
	e        *echo.Echo
	service  *fakeOAuthAS
	logs     *oauthLogRecorder
	security *recordingSecurity
}

func newOAuthASTestServer(t *testing.T, mode domain.OAuthAuthorityMode) *oauthASTestServer {
	t.Helper()
	service := &fakeOAuthAS{authority: domain.OAuthAuthority{Mode: mode, BaseURL: oauthTestIssuer}}
	if mode == domain.OAuthAuthorityUnavailable {
		service.authority = domain.OAuthAuthority{Mode: mode, ReasonCode: "external_provider_unavailable"}
	}
	logs := &oauthLogRecorder{}
	security := &recordingSecurity{}
	e := echo.New()
	e.HTTPErrorHandler = httperr.ErrorHandler
	RegisterOAuthAuthorizationServerRoutes(e, OAuthASRouteDeps{
		Service:  service,
		Browser:  fakeOAuthBrowser{secure: true, providers: []*domain.SSOProvider{{ID: uuid.MustParse("44444444-4444-4444-8444-444444444444"), Name: "Entra"}}},
		Security: security,
		Logger:   logs,
	})
	return &oauthASTestServer{e: e, service: service, logs: logs, security: security}
}

func (s *oauthASTestServer) serve(req *nethttp.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.e.ServeHTTP(rec, req)
	return rec
}

func oauthFormRequest(target string, form url.Values) *nethttp.Request {
	req := httptest.NewRequest(nethttp.MethodPost, target, strings.NewReader(form.Encode()))
	req.Header.Set(echo.HeaderContentType, "application/x-www-form-urlencoded")
	return req
}

func requireRawOAuthError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	require.Equal(t, status, rec.Code, rec.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, code, body["error"])
	require.NotContains(t, body, "data")
	require.Equal(t, "no-store", rec.Header().Get(echo.HeaderCacheControl))
	require.Equal(t, "no-cache", rec.Header().Get("Pragma"))
}

func TestOAuthASRoutesAreNotFoundUnlessBuiltin(t *testing.T) {
	for _, mode := range []domain.OAuthAuthorityMode{domain.OAuthAuthorityDormant, domain.OAuthAuthorityExternal} {
		t.Run(string(mode), func(t *testing.T) {
			server := newOAuthASTestServer(t, mode)
			requests := []*nethttp.Request{
				httptest.NewRequest(nethttp.MethodGet, "/.well-known/oauth-authorization-server", nil),
				httptest.NewRequest(nethttp.MethodGet, "/.well-known/oauth-authorization-server/base", nil),
				httptest.NewRequest(nethttp.MethodOptions, "/oauth/token", nil),
				httptest.NewRequest(nethttp.MethodPost, "/oauth/register", strings.NewReader(`{}`)),
				oauthFormRequest("/oauth/token", url.Values{"grant_type": {"authorization_code"}}),
				oauthFormRequest("/oauth/revoke", url.Values{"token": {"dmor_x"}}),
				httptest.NewRequest(nethttp.MethodGet, "/oauth/authorize?client_id=x", nil),
				httptest.NewRequest(nethttp.MethodGet, "/oauth/requests/request-id", nil),
			}
			for _, req := range requests {
				rec := server.serve(req)
				require.Equal(t, nethttp.StatusNotFound, rec.Code, req.URL.Path)
			}
			require.Zero(t, server.service.calls)
		})
	}
}

func TestOAuthASUnavailableFailsClosed(t *testing.T) {
	server := newOAuthASTestServer(t, domain.OAuthAuthorityUnavailable)
	rec := server.serve(oauthFormRequest("/oauth/token", url.Values{"grant_type": {"refresh_token"}}))
	requireRawOAuthError(t, rec, nethttp.StatusServiceUnavailable, "temporarily_unavailable")

	rec = server.serve(httptest.NewRequest(nethttp.MethodGet, "/.well-known/oauth-authorization-server", nil))
	require.Equal(t, nethttp.StatusServiceUnavailable, rec.Code)
	require.Contains(t, rec.Body.String(), `"code":"SERVICE_UNAVAILABLE"`)
	record := server.logs.find("warn", "stage", "oauth_discovery")
	require.NotNil(t, record, server.logs.dump())
	require.Equal(t, "external_provider_unavailable", record.attrs["reason_code"])
	require.Zero(t, server.service.calls)
}

func TestOAuthASMetadataDocument(t *testing.T) {
	server := newOAuthASTestServer(t, domain.OAuthAuthorityBuiltin)
	for _, path := range []string{"/.well-known/oauth-authorization-server", "/.well-known/oauth-authorization-server/base"} {
		rec := server.serve(httptest.NewRequest(nethttp.MethodGet, path, nil))
		require.Equal(t, nethttp.StatusOK, rec.Code, path)
		require.Equal(t, "*", rec.Header().Get(echo.HeaderAccessControlAllowOrigin))
		require.Equal(t, "no-store", rec.Header().Get(echo.HeaderCacheControl))
		var body map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		require.Equal(t, map[string]any{
			"issuer":                                         oauthTestIssuer,
			"authorization_endpoint":                         oauthTestIssuer + "/oauth/authorize",
			"token_endpoint":                                 oauthTestIssuer + "/oauth/token",
			"registration_endpoint":                          oauthTestIssuer + "/oauth/register",
			"revocation_endpoint":                            oauthTestIssuer + "/oauth/revoke",
			"response_types_supported":                       []any{"code"},
			"grant_types_supported":                          []any{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported":               []any{"S256"},
			"token_endpoint_auth_methods_supported":          []any{"none"},
			"revocation_endpoint_auth_methods_supported":     []any{"none"},
			"scopes_supported":                               []any{"feedback:read", "read", "write"},
			"client_id_metadata_document_supported":          true,
			"authorization_response_iss_parameter_supported": true,
		}, body)
	}
	for _, path := range []string{"/.well-known/oauth-authorization-server/other", "/.well-known/oauth-authorization-server/base/extra", "/.well-known/oauth-authorization-server/"} {
		rec := server.serve(httptest.NewRequest(nethttp.MethodGet, path, nil))
		require.Equal(t, nethttp.StatusNotFound, rec.Code, path)
	}
	rec := server.serve(httptest.NewRequest(nethttp.MethodOptions, "/oauth/register", nil))
	require.Equal(t, nethttp.StatusNoContent, rec.Code)
	require.Equal(t, "*", rec.Header().Get(echo.HeaderAccessControlAllowOrigin))
	require.Contains(t, rec.Header().Get(echo.HeaderAccessControlAllowMethods), "POST")
}

// TestOAuthASInteroperatesWithMCPClientDiscovery drives the go-sdk client
// helpers for a root and a path-prefixed MCP_PUBLIC_BASE_URL. For the prefixed
// base, the injected transport emulates a reverse proxy that strips the prefix
// from protocol paths. The real registration path is covered by
// TestOAuthASDiscoveryAndAuthorizationCodeFlowIntegration.
func TestOAuthASInteroperatesWithMCPClientDiscovery(t *testing.T) {
	const origin = "https://memory.example.test"
	for _, test := range []struct {
		name     string
		basePath string
	}{
		{name: "root", basePath: ""},
		{name: "base path", basePath: "/base"},
	} {
		t.Run(test.name, func(t *testing.T) {
			issuer := origin + test.basePath
			authority := domain.OAuthAuthority{Mode: domain.OAuthAuthorityBuiltin, BaseURL: issuer}
			server := newOAuthASTestServer(t, domain.OAuthAuthorityBuiltin)
			server.service.authority = authority
			RegisterOAuthProtectedResourceRoutes(server.e, &oauthMetadataStub{authority: authority}, nil)
			client := &nethttp.Client{Transport: oauthTestTransport(func(req *nethttp.Request) *httptest.ResponseRecorder {
				if test.basePath != "" {
					if rest, ok := strings.CutPrefix(req.URL.Path, test.basePath+"/"); ok {
						req.URL.Path = "/" + rest
					}
				}
				return server.serve(req)
			})}
			ctx := context.Background()

			resource, err := oauthex.GetProtectedResourceMetadata(ctx, origin+"/.well-known/oauth-protected-resource"+test.basePath+"/mcp/c/team-a", issuer+"/mcp/c/team-a", client)
			require.NoError(t, err)
			require.Equal(t, []string{issuer}, resource.AuthorizationServers)

			metadata, err := oauthex.GetAuthServerMeta(ctx, origin+"/.well-known/oauth-authorization-server"+test.basePath, resource.AuthorizationServers[0], client)
			require.NoError(t, err)
			require.NotNil(t, metadata)
			require.Equal(t, issuer, metadata.Issuer)
			require.Equal(t, issuer+"/oauth/authorize", metadata.AuthorizationEndpoint)
			require.Equal(t, issuer+"/oauth/token", metadata.TokenEndpoint)
			require.Equal(t, issuer+"/oauth/register", metadata.RegistrationEndpoint)
			require.Empty(t, metadata.JWKSURI)
			require.True(t, metadata.ClientIDMetadataDocumentSupported)

			registered, err := oauthex.RegisterClient(ctx, metadata.RegistrationEndpoint, &oauthex.ClientRegistrationMetadata{
				RedirectURIs: []string{"http://127.0.0.1:33418/callback"}, TokenEndpointAuthMethod: "client_secret_post", ClientName: "Claude",
			}, client)
			require.NoError(t, err)
			require.Equal(t, "dmc_AAAAAAAAAAAAAAAAAAAAAA", registered.ClientID)
			require.Equal(t, "none", registered.TokenEndpointAuthMethod)
			require.Empty(t, registered.ClientSecret)
			require.Contains(t, string(server.service.registerBody), "client_secret_post")
		})
	}
}

type oauthTestTransport func(*nethttp.Request) *httptest.ResponseRecorder

func (f oauthTestTransport) RoundTrip(req *nethttp.Request) (*nethttp.Response, error) {
	return f(req).Result(), nil
}

func TestOAuthASRegisterWritesRawRFCJSON(t *testing.T) {
	server := newOAuthASTestServer(t, domain.OAuthAuthorityBuiltin)
	req := httptest.NewRequest(nethttp.MethodPost, "/oauth/register", strings.NewReader(`{"redirect_uris":["http://127.0.0.1/cb"]}`))
	req.Header.Set(echo.HeaderContentType, "application/json")
	rec := server.serve(req)
	require.Equal(t, nethttp.StatusCreated, rec.Code)
	require.Equal(t, "*", rec.Header().Get(echo.HeaderAccessControlAllowOrigin))
	require.Equal(t, "no-store", rec.Header().Get(echo.HeaderCacheControl))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.NotContains(t, body, "data")
	require.NotContains(t, body, "client_secret")
	require.Equal(t, "none", body["token_endpoint_auth_method"])
	require.EqualValues(t, 1_800_000_000, body["client_id_issued_at"])

	plain := httptest.NewRequest(nethttp.MethodPost, "/oauth/register", strings.NewReader(`{}`))
	plain.Header.Set(echo.HeaderContentType, "text/plain")
	requireRawOAuthError(t, server.serve(plain), nethttp.StatusBadRequest, "invalid_client_metadata")

	oversized := httptest.NewRequest(nethttp.MethodPost, "/oauth/register", strings.NewReader(`{"client_name":"`+strings.Repeat("a", oauthRegisterMaxBytes)+`"}`))
	oversized.Header.Set(echo.HeaderContentType, "application/json")
	requireRawOAuthError(t, server.serve(oversized), nethttp.StatusBadRequest, "invalid_client_metadata")

	server.service.registerErr = &accessservice.OAuthProtocolError{Status: nethttp.StatusBadRequest, Code: "invalid_redirect_uri", Description: "redirect_uris[0] is not allowed", ReasonCode: "invalid_redirect_uri"}
	invalid := httptest.NewRequest(nethttp.MethodPost, "/oauth/register", strings.NewReader(`{"redirect_uris":["javascript:alert(1)"]}`))
	invalid.Header.Set(echo.HeaderContentType, "application/json")
	rec = server.serve(invalid)
	requireRawOAuthError(t, rec, nethttp.StatusBadRequest, "invalid_redirect_uri")
	require.Contains(t, rec.Body.String(), "redirect_uris[0] is not allowed")
}

func TestOAuthASTokenEndpoint(t *testing.T) {
	server := newOAuthASTestServer(t, domain.OAuthAuthorityBuiltin)
	form := url.Values{
		"grant_type": {"authorization_code"}, "code": {"code-secret"}, "code_verifier": {"verifier-secret"},
		"client_id": {"dmc_client"}, "redirect_uri": {""}, "resource": {oauthTestIssuer + "/mcp/c/a", oauthTestIssuer + "/mcp/c/b"},
	}
	rec := server.serve(oauthFormRequest("/oauth/token", form))
	require.Equal(t, nethttp.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "no-store", rec.Header().Get(echo.HeaderCacheControl))
	require.Equal(t, "no-cache", rec.Header().Get("Pragma"))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, "dmoa_minted-access", body["access_token"])
	require.NotContains(t, body, "data")
	in := server.service.tokenIn
	require.Equal(t, "code-secret", in.Code)
	require.True(t, in.RedirectURIPresent)
	require.Equal(t, []string{oauthTestIssuer + "/mcp/c/a", oauthTestIssuer + "/mcp/c/b"}, in.Resources)

	delete(form, "redirect_uri")
	server.serve(oauthFormRequest("/oauth/token", form))
	require.False(t, server.service.tokenIn.RedirectURIPresent)

	calls := server.service.calls
	repeated := url.Values{"grant_type": {"authorization_code"}, "code": {"one", "two"}}
	requireRawOAuthError(t, server.serve(oauthFormRequest("/oauth/token", repeated)), nethttp.StatusBadRequest, "invalid_request")
	jsonBody := httptest.NewRequest(nethttp.MethodPost, "/oauth/token", strings.NewReader(`{"grant_type":"refresh_token"}`))
	jsonBody.Header.Set(echo.HeaderContentType, "application/json")
	requireRawOAuthError(t, server.serve(jsonBody), nethttp.StatusBadRequest, "invalid_request")
	require.Equal(t, calls, server.service.calls)

	server.service.tokenErr = &accessservice.OAuthProtocolError{Status: nethttp.StatusBadRequest, Code: "invalid_grant", Description: "authorization code is invalid", ReasonCode: "code_replayed"}
	requireRawOAuthError(t, server.serve(oauthFormRequest("/oauth/token", url.Values{"grant_type": {"authorization_code"}, "code": {"replayed"}})), nethttp.StatusBadRequest, "invalid_grant")

	server.service.tokenErr = errors.New("database unavailable")
	requireRawOAuthError(t, server.serve(oauthFormRequest("/oauth/token", url.Values{"grant_type": {"refresh_token"}})), nethttp.StatusInternalServerError, "server_error")
	require.NotNil(t, server.logs.find("error", "stage", "oauth_protocol"))
}

func TestOAuthASRevokeEndpoint(t *testing.T) {
	server := newOAuthASTestServer(t, domain.OAuthAuthorityBuiltin)
	req := oauthFormRequest("/oauth/revoke", url.Values{"token": {"dmor_secret"}, "token_type_hint": {"refresh_token"}, "client_id": {"dmc_client"}})
	req.RemoteAddr = "203.0.113.5:1234"
	rec := server.serve(req)
	require.Equal(t, nethttp.StatusOK, rec.Code)
	require.Empty(t, rec.Body.String())
	require.Equal(t, []string{"dmor_secret", "refresh_token", "dmc_client", "203.0.113.5"}, server.service.revokeArgs)

	server.service.revokeErr = &accessservice.OAuthProtocolError{Status: nethttp.StatusBadRequest, Code: "unsupported_token_type", Description: "token type is not supported"}
	requireRawOAuthError(t, server.serve(oauthFormRequest("/oauth/revoke", url.Values{"token": {"x"}})), nethttp.StatusBadRequest, "unsupported_token_type")
}

func TestOAuthASProtocolRateLimitIsOAuthFormatted(t *testing.T) {
	e := echo.New()
	e.HTTPErrorHandler = httperr.ErrorHandler
	service := &fakeOAuthAS{authority: domain.OAuthAuthority{Mode: domain.OAuthAuthorityBuiltin, BaseURL: oauthTestIssuer}}
	logs := &oauthLogRecorder{}
	RegisterOAuthAuthorizationServerRoutes(e, OAuthASRouteDeps{Service: service, RateLimitSvc: fakeOAuthRateLimit{allowed: false}, Config: oauthTestConfig{limit: 5}, Logger: logs})

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, oauthFormRequest("/oauth/token", url.Values{"grant_type": {"refresh_token"}}))
	requireRawOAuthError(t, rec, nethttp.StatusTooManyRequests, "temporarily_unavailable")
	require.NotEmpty(t, rec.Header().Get("Retry-After"))

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, oauthFormRequest("/oauth/register", url.Values{}))
	requireRawOAuthError(t, rec, nethttp.StatusTooManyRequests, "temporarily_unavailable")

	rec = httptest.NewRecorder()
	consent := httptest.NewRequest(nethttp.MethodGet, "/oauth/requests/request-id", nil)
	consent.AddCookie(&nethttp.Cookie{Name: OAuthBrowserCookieName, Value: "binding"})
	e.ServeHTTP(rec, consent)
	require.Equal(t, nethttp.StatusTooManyRequests, rec.Code)
	require.Contains(t, rec.Body.String(), `"code":"RATE_LIMITED"`)
	require.Zero(t, service.calls)

	// Every rejection is diagnosable from logs alone.
	for stage, route := range map[string]string{
		"oauth_protocol":     "/oauth/token",
		"oauth_dcr":          "/oauth/register",
		"oauth_consent_auth": "/oauth/requests/:requestId",
	} {
		record := logs.find("warn", "stage", stage)
		require.NotNil(t, record, "%s: %s", stage, logs.dump())
		require.Equal(t, "rate_limited", record.attrs["reason_code"])
		require.Equal(t, route, record.attrs["route"])
	}
}

func TestOAuthASAuthorityGateRunsBeforeRateLimitAndCrossSite(t *testing.T) {
	for _, mode := range []domain.OAuthAuthorityMode{domain.OAuthAuthorityDormant, domain.OAuthAuthorityExternal} {
		t.Run(string(mode), func(t *testing.T) {
			e := echo.New()
			e.HTTPErrorHandler = httperr.ErrorHandler
			service := &fakeOAuthAS{authority: domain.OAuthAuthority{Mode: mode}}
			logs := &oauthLogRecorder{}
			RegisterOAuthAuthorizationServerRoutes(e, OAuthASRouteDeps{Service: service, RateLimitSvc: fakeOAuthRateLimit{allowed: false}, Config: oauthTestConfig{limit: 5}, Logger: logs})
			crossSite := oauthConsentRequest(nethttp.MethodPost, "/oauth/requests/request-id/deny", "")
			crossSite.Header.Set("Sec-Fetch-Site", "cross-site")
			for _, req := range []*nethttp.Request{
				oauthFormRequest("/oauth/token", url.Values{"grant_type": {"refresh_token"}}),
				oauthFormRequest("/oauth/register", url.Values{}),
				oauthFormRequest("/oauth/revoke", url.Values{"token": {"dmor_x"}}),
				httptest.NewRequest(nethttp.MethodGet, "/oauth/authorize?client_id=x", nil),
				crossSite,
			} {
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, req)
				require.Equal(t, nethttp.StatusNotFound, rec.Code, req.URL.Path)
				require.Empty(t, rec.Header().Get("Retry-After"), req.URL.Path)
			}
			require.Nil(t, logs.find("warn", "reason_code", "rate_limited"), logs.dump())
			require.Nil(t, logs.find("warn", "reason_code", "cross_site_blocked"), logs.dump())
			require.Zero(t, service.calls)
		})
	}
}

func TestOAuthASAuthorizeStartsBrowserFlow(t *testing.T) {
	server := newOAuthASTestServer(t, domain.OAuthAuthorityBuiltin)
	server.service.authorizeOK = &accessservice.OAuthAuthorizeStart{RequestID: "request+id/secret", BrowserBinding: "binding-secret", ExpiresAt: time.Now().Add(10 * time.Minute), BasePath: "/base"}
	query := url.Values{
		"client_id": {"dmc_client"}, "redirect_uri": {"http://127.0.0.1:33418/callback"}, "response_type": {"code"}, "state": {"s1"},
		"code_challenge": {"challenge"}, "code_challenge_method": {"S256"}, "resource": {oauthTestIssuer + "/mcp/c/team-a"},
	}
	rec := server.serve(httptest.NewRequest(nethttp.MethodGet, "/oauth/authorize?"+query.Encode(), nil))
	require.Equal(t, nethttp.StatusFound, rec.Code)
	require.Equal(t, "/base/ui/oauth/authorize?request=request%2Bid%2Fsecret", rec.Header().Get(echo.HeaderLocation))
	require.Equal(t, "DENY", rec.Header().Get(echo.HeaderXFrameOptions))
	require.Equal(t, "no-referrer", rec.Header().Get(echo.HeaderReferrerPolicy))
	require.Empty(t, rec.Header().Get(echo.HeaderAccessControlAllowOrigin))
	cookies := rec.Result().Cookies()
	require.Len(t, cookies, 1)
	cookie := cookies[0]
	require.Equal(t, OAuthBrowserCookieName, cookie.Name)
	require.Equal(t, "binding-secret", cookie.Value)
	require.Equal(t, "/base/oauth/requests/request+id%2Fsecret", cookie.Path, "each authorization's binding reaches only its own consent endpoints")
	require.True(t, cookie.HttpOnly)
	require.True(t, cookie.Secure)
	require.Equal(t, nethttp.SameSiteLaxMode, cookie.SameSite)
	require.InDelta(t, 600, cookie.MaxAge, 5)
	require.Equal(t, []string{oauthTestIssuer + "/mcp/c/team-a"}, server.service.authorizeIn.Resources)
	require.Equal(t, "S256", server.service.authorizeIn.CodeChallengeMethod)
}

func TestOAuthASAuthorizeCookieAndLocationFollowBasePath(t *testing.T) {
	for _, tc := range []struct {
		name, basePath string
	}{
		{"root", ""},
		{"ascii segment", "/base"},
		{"escaped segment", "/caf%C3%A9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newOAuthASTestServer(t, domain.OAuthAuthorityBuiltin)
			server.service.authorizeOK = &accessservice.OAuthAuthorizeStart{RequestID: "request-id", BrowserBinding: "binding-secret", ExpiresAt: time.Now().Add(10 * time.Minute), BasePath: tc.basePath}
			rec := server.serve(httptest.NewRequest(nethttp.MethodGet, "/oauth/authorize?client_id=dmc_client", nil))
			require.Equal(t, nethttp.StatusFound, rec.Code)
			require.Equal(t, tc.basePath+"/ui/oauth/authorize?request=request-id", rec.Header().Get(echo.HeaderLocation))
			cookies := rec.Result().Cookies()
			require.Len(t, cookies, 1)
			require.Equal(t, tc.basePath+"/oauth/requests/request-id", cookies[0].Path)
		})
	}
}

func TestOAuthASAuthorizeRejectsMalformedQuery(t *testing.T) {
	for _, tc := range []struct {
		name, rawQuery, value string
	}{
		{"resource escape", "client_id=dmc_client&resource=" + url.QueryEscape(oauthTestIssuer+"/mcp") + "%ZZ", "%ZZ"},
		{"scope escape", "client_id=dmc_client&scope=read%", "read%"},
		{"semicolon", "client_id=dmc_client&state=a;b", "a;b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newOAuthASTestServer(t, domain.OAuthAuthorityBuiltin)
			server.service.authorizeOK = &accessservice.OAuthAuthorizeStart{RequestID: "request-id", BrowserBinding: "binding-secret", ExpiresAt: time.Now().Add(10 * time.Minute)}
			rec := server.serve(httptest.NewRequest(nethttp.MethodGet, "/oauth/authorize?"+tc.rawQuery, nil))
			require.Equal(t, nethttp.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Header().Get(echo.HeaderContentType), "text/html")
			require.Empty(t, rec.Header().Get(echo.HeaderLocation))
			require.Empty(t, rec.Result().Cookies())
			require.Zero(t, server.service.calls)
			record := server.logs.find("warn", "reason_code", "malformed_query")
			require.NotNil(t, record, server.logs.dump())
			require.Equal(t, "oauth_authorize_init", record.attrs["stage"])
			require.Equal(t, "invalid_request", record.attrs["oauth_error"])
			for key, value := range record.attrs {
				require.NotContains(t, value, tc.value, "the rejection log carries no parameter value (%s)", key)
			}
		})
	}
}

func TestOAuthASAuthorizeErrorSplit(t *testing.T) {
	server := newOAuthASTestServer(t, domain.OAuthAuthorityBuiltin)

	server.service.authorizeErr = &accessservice.OAuthAuthorizeError{Redirect: true, RedirectURI: "https://client.example.test/cb?keep=1", State: "xyz", Issuer: oauthTestIssuer, Code: "invalid_request", Description: "PKCE S256 is required", ReasonCode: "pkce_plain_rejected"}
	rec := server.serve(httptest.NewRequest(nethttp.MethodGet, "/oauth/authorize?client_id=dmc_client&code_challenge_method=plain", nil))
	require.Equal(t, nethttp.StatusFound, rec.Code)
	location, err := url.Parse(rec.Header().Get(echo.HeaderLocation))
	require.NoError(t, err)
	require.Equal(t, "client.example.test", location.Host)
	require.Equal(t, url.Values{"keep": {"1"}, "error": {"invalid_request"}, "error_description": {"PKCE S256 is required"}, "state": {"xyz"}, "iss": {oauthTestIssuer}}, location.Query())
	record := server.logs.find("warn", "reason_code", "pkce_plain_rejected")
	require.NotNil(t, record, server.logs.dump())
	require.Equal(t, "oauth_authorize_init", record.attrs["stage"])

	server.service.authorizeErr = &accessservice.OAuthAuthorizeError{Code: "invalid_request", Description: "redirect_uri <script> is not registered", ReasonCode: "invalid_redirect_uri"}
	rec = server.serve(httptest.NewRequest(nethttp.MethodGet, "/oauth/authorize?client_id=dmc_client&redirect_uri=https://evil.example.test", nil))
	require.Equal(t, nethttp.StatusBadRequest, rec.Code)
	require.Empty(t, rec.Header().Get(echo.HeaderLocation))
	require.Contains(t, rec.Header().Get(echo.HeaderContentType), "text/html")
	require.Contains(t, rec.Body.String(), "redirect_uri &lt;script&gt; is not registered")
	require.NotContains(t, rec.Body.String(), "<script>")
	require.Empty(t, rec.Result().Cookies())

	calls := server.service.calls
	rec = server.serve(httptest.NewRequest(nethttp.MethodGet, "/oauth/authorize?client_id=a&client_id=b", nil))
	require.Equal(t, nethttp.StatusBadRequest, rec.Code)
	require.Empty(t, rec.Header().Get(echo.HeaderLocation))
	require.Equal(t, calls, server.service.calls)
}

func TestOAuthASTokenSecretsAreRegisteredBeforeLogging(t *testing.T) {
	server := newOAuthASTestServer(t, domain.OAuthAuthorityBuiltin)
	server.service.tokenErr = errors.New("storage failed")
	req := oauthFormRequest("/oauth/token?code=query-code", url.Values{"grant_type": {"authorization_code"}, "code": {"form-code"}, "code_verifier": {"form-verifier"}, "client_secret": {"form-client-secret"}})
	req.SetBasicAuth("basic-user", "basic-secret")
	server.serve(req)
	record := server.logs.find("error", "stage", "oauth_protocol")
	require.NotNil(t, record)
	for _, secret := range []string{"query-code", "form-code", "form-verifier", "form-client-secret", "basic-secret"} {
		require.Contains(t, record.secrets, secret)
	}
}

func TestOAuthASRealFixedWindowRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(49200 * time.Millisecond)
		e := echo.New()
		e.HTTPErrorHandler = httperr.ErrorHandler
		service := &fakeOAuthAS{authority: domain.OAuthAuthority{Mode: domain.OAuthAuthorityBuiltin, BaseURL: oauthTestIssuer}}
		logs := &oauthLogRecorder{}
		RegisterOAuthAuthorizationServerRoutes(e, OAuthASRouteDeps{Service: service, RateLimitSvc: accessservice.NewRateLimitService(inmem.NewInMemoryRateLimitStore()), Config: oauthTestConfig{limit: 1}, Logger: logs})
		for i := 0; i < 2; i++ {
			req := httptest.NewRequest(nethttp.MethodPost, "/oauth/register", strings.NewReader(`{}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if i == 0 {
				require.Equal(t, nethttp.StatusCreated, rec.Code)
				require.Empty(t, rec.Header().Get("Retry-After"))
			} else {
				requireRawOAuthError(t, rec, nethttp.StatusTooManyRequests, "temporarily_unavailable")
				require.Equal(t, "11", rec.Header().Get("Retry-After"))
			}
		}
		require.Equal(t, 1, service.calls)
		record := logs.find("warn", "stage", "oauth_dcr")
		require.NotNil(t, record, logs.dump())
		require.Equal(t, "rate_limited", record.attrs["reason_code"])
		require.Equal(t, "/oauth/register", record.attrs["route"])
	})
}
