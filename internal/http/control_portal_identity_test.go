package http

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"math/big"
	nethttp "net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"

	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"

	"github.com/markhuangai/dense-mem/internal/domain"
	httpmw "github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/httperr"
)

func TestControlIdentityHTTPHandlersAndAdminGroupLifecycle(t *testing.T) {
	now := time.Now().UTC()
	providerID := uuid.New()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	var nonce string
	var oidcServer *httptest.Server
	oidcServer = httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, request *nethttp.Request) {
		switch request.URL.Path {
		case "/.well-known/openid-configuration":
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 oidcServer.URL,
				"authorization_endpoint": oidcServer.URL + "/authorize",
				"token_endpoint":         oidcServer.URL + "/token",
				"jwks_uri":               oidcServer.URL + "/jwks",
				"userinfo_endpoint":      oidcServer.URL + "/userinfo",
			}))
		case "/jwks":
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{controlHTTPRSAJWK(&privateKey.PublicKey, "control-http-key")}}))
		case "/token":
			idToken := controlHTTPSignedOIDCToken(t, privateKey, "control-http-key", map[string]any{
				"iss":    oidcServer.URL,
				"sub":    "entra-http-admin",
				"tid":    "tenant-id",
				"aud":    "control-http-client",
				"exp":    now.Add(time.Hour).Unix(),
				"iat":    now.Add(-time.Minute).Unix(),
				"nonce":  nonce,
				"email":  "admin@example.test",
				"name":   "HTTP Admin",
				"groups": []string{"entra-control-admins"},
			})
			w.Header().Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"access_token": "control-http-access-token",
				"token_type":   "Bearer",
				"expires_in":   3600,
				"id_token":     idToken,
			}))
		case "/userinfo":
			w.Header().Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"sub": "entra-http-admin"}))
		default:
			nethttp.NotFound(w, request)
		}
	}))
	defer oidcServer.Close()

	provider := &domain.SSOProvider{
		ID:        providerID,
		Name:      "Microsoft Entra ID",
		Kind:      domain.SSOProviderKindAzureAD,
		IssuerURL: oidcServer.URL,
		TenantID:  "tenant-id",
		ClientID:  "control-http-client",
		Enabled:   true,
	}
	repo := newControlIdentityHTTPRepository()
	repo.groups = []*domain.ControlAdminGroup{{
		ID:         uuid.New(),
		ProviderID: providerID,
		GroupID:    "entra-control-admins",
		GroupName:  "Control administrators",
		Enabled:    true,
	}}
	ssoRepo := &controlIdentityHTTPSSORepository{providers: map[uuid.UUID]*domain.SSOProvider{providerID: provider}}
	identity := accessservice.NewControlIdentityService(repo, ssoRepo, accessservice.ControlIdentityConfig{
		HTTPClient: oidcServer.Client(),
		RuntimeConfig: controlIdentityHTTPRuntime{config: accessservice.SSORuntimeConfig{
			ControlPublicBaseURL: "https://control.example.test",
			StateTTL:             time.Minute,
			SessionTTL:           time.Hour,
		}},
		Now: func() time.Time { return now },
	})
	handler := &controlIdentityHandler{controlIdentity: identity}
	e := echo.New()
	e.HTTPErrorHandler = httperr.ErrorHandler
	registerControlIdentityRoutes(e, handler)

	request := httptest.NewRequest(nethttp.MethodGet, "/control/auth/providers", nil)
	response := httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), providerID.String())

	request = httptest.NewRequest(nethttp.MethodGet, "/control/auth/start/"+providerID.String(), nil)
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusFound, response.Code, response.Body.String())
	startURL, err := url.Parse(response.Header().Get(echo.HeaderLocation))
	require.NoError(t, err)
	stateToken := startURL.Query().Get("state")
	require.NotEmpty(t, stateToken)
	nonce = repo.states[accessservice.HashSSOToken(stateToken)].Nonce

	request = httptest.NewRequest(nethttp.MethodGet, "/control/auth/callback?state="+url.QueryEscape(stateToken)+"&code=control-http-code", nil)
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusFound, response.Code, response.Body.String())
	require.Equal(t, "/", response.Header().Get(echo.HeaderLocation))
	cookies := response.Result().Cookies()
	require.Len(t, cookies, 6)
	var sessionToken string
	var csrfToken string
	for _, cookie := range cookies {
		if cookie.Name == accessservice.ControlSessionCookieName && cookie.Value != "" {
			sessionToken = cookie.Value
			require.True(t, cookie.Secure)
			require.Equal(t, "/control", cookie.Path)
		}
		if cookie.Name == accessservice.ControlCSRFCookieName && cookie.Value != "" {
			csrfToken = cookie.Value
			require.True(t, cookie.Secure)
			require.Equal(t, "/", cookie.Path)
		}
	}
	require.NotEmpty(t, sessionToken)
	require.NotEmpty(t, csrfToken)

	c, rec := controlDirectoryContext(nethttp.MethodGet, "", map[string]string{"providerId": providerID.String()})
	handler.controlIdentity = identity
	require.NoError(t, handler.listControlAdminGroups(c))
	require.Equal(t, nethttp.StatusOK, rec.Code)

	c, rec = controlDirectoryContext(nethttp.MethodPost, `{"group_id":"entra-observers","group_name":"Observers","enabled":true}`, map[string]string{"providerId": providerID.String()})
	require.NoError(t, handler.createControlAdminGroup(c))
	require.Equal(t, nethttp.StatusCreated, rec.Code, rec.Body.String())
	var created struct {
		Data controlAdminGroupResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	require.NotEqual(t, uuid.Nil, created.Data.ID)

	c, rec = controlDirectoryContext(nethttp.MethodPatch, `{"group_id":"entra-observers","group_name":"Read-only observers","enabled":false}`, map[string]string{"providerId": providerID.String(), "groupId": created.Data.ID.String()})
	require.NoError(t, handler.updateControlAdminGroup(c))
	require.Equal(t, nethttp.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"enabled":false`)

	c, rec = controlDirectoryContext(nethttp.MethodDelete, "", map[string]string{"providerId": providerID.String(), "groupId": created.Data.ID.String()})
	require.NoError(t, handler.deleteControlAdminGroup(c))
	require.Equal(t, nethttp.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"status":"retired"`)

	repo.groups[0].Enabled = false
	request = httptest.NewRequest(nethttp.MethodPost, "/control/auth/logout", nil)
	request.AddCookie(&nethttp.Cookie{Name: accessservice.ControlSessionCookieName, Value: sessionToken})
	request.AddCookie(&nethttp.Cookie{Name: accessservice.ControlCSRFCookieName, Value: csrfToken})
	request.Header.Set(accessservice.ControlCSRFHeaderName, "wrong-csrf")
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusForbidden, response.Code)
	require.Empty(t, repo.deletedSession)
	require.Empty(t, response.Result().Cookies())
	request.Header.Set(accessservice.ControlCSRFHeaderName, csrfToken)
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusNoContent, response.Code, response.Body.String())
	require.Equal(t, accessservice.HashSSOToken(sessionToken), repo.deletedSession)
	requireControlIdentityCookiesCleared(t, response.Result().Cookies())

	request = httptest.NewRequest(nethttp.MethodGet, "/control/auth/callback?error=access_denied", nil)
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusUnauthorized, response.Code)
}

type tokenSessionHTTPRepository struct {
	*controlIdentityHTTPRepository
	sessions map[string]struct {
		csrfHash string
		expires  time.Time
	}
}

func (r *tokenSessionHTTPRepository) CreateControlTokenSession(_ context.Context, hash, csrf string, expires time.Time) error {
	r.sessions[hash] = struct {
		csrfHash string
		expires  time.Time
	}{csrf, expires}
	return nil
}

func (r *tokenSessionHTTPRepository) GetControlTokenSession(_ context.Context, hash string) (string, time.Time, error) {
	session := r.sessions[hash]
	return session.csrfHash, session.expires, nil
}

func (r *tokenSessionHTTPRepository) DeleteControlTokenSession(_ context.Context, hash string) error {
	delete(r.sessions, hash)
	return nil
}

func TestControlTokenSessionHTTPExchangeAndCSRF(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			repo := &tokenSessionHTTPRepository{controlIdentityHTTPRepository: newControlIdentityHTTPRepository(), sessions: make(map[string]struct {
				csrfHash string
				expires  time.Time
			})}
			identity := accessservice.NewControlIdentityService(repo, nil, accessservice.ControlIdentityConfig{})
			handler := &controlIdentityHandler{controlIdentity: identity, controlToken: "operator-secret"}
			server := echo.New()
			server.HTTPErrorHandler = httperr.ErrorHandler
			registerControlIdentityRoutes(server, handler)
			api := server.Group("/control/api", controlPortalMiddleware("operator-secret", nil, identity))
			api.POST("/change", func(c *echo.Context) error { return c.NoContent(nethttp.StatusNoContent) })
			login := httptest.NewRequest(nethttp.MethodPost, "http://control.example/control/auth/session", nil)
			login.Header.Set("Origin", scheme+"://control.example")
			login.Header.Set("X-Control-Portal-Token", "operator-secret")
			response := httptest.NewRecorder()
			server.ServeHTTP(response, login)
			require.Equal(t, nethttp.StatusNoContent, response.Code)
			var session, csrf *nethttp.Cookie
			for _, cookie := range response.Result().Cookies() {
				if cookie.Name == accessservice.ControlSessionCookieName && cookie.Value != "" {
					session = cookie
				}
				if cookie.Name == accessservice.ControlCSRFCookieName && cookie.Value != "" {
					csrf = cookie
				}
			}
			require.NotNil(t, session)
			require.NotNil(t, csrf)
			require.True(t, session.HttpOnly)
			require.Equal(t, scheme == "https", session.Secure)
			require.Equal(t, "/control", session.Path)
			cookieOnly := httptest.NewRequest(nethttp.MethodPost, "/control/auth/session", nil)
			cookieOnly.AddCookie(session)
			response = httptest.NewRecorder()
			server.ServeHTTP(response, cookieOnly)
			require.Equal(t, nethttp.StatusUnauthorized, response.Code)
			change := httptest.NewRequest(nethttp.MethodPost, "/control/api/change", nil)
			change.AddCookie(session)
			response = httptest.NewRecorder()
			server.ServeHTTP(response, change)
			require.Equal(t, nethttp.StatusUnauthorized, response.Code)
			change = httptest.NewRequest(nethttp.MethodPost, "/control/api/change", nil)
			change.AddCookie(session)
			change.Header.Set(accessservice.ControlCSRFHeaderName, csrf.Value)
			response = httptest.NewRecorder()
			server.ServeHTTP(response, change)
			require.Equal(t, nethttp.StatusNoContent, response.Code)
			logout := httptest.NewRequest(nethttp.MethodPost, "/control/auth/logout", nil)
			logout.Host = "control.example"
			logout.Header.Set("Origin", scheme+"://control.example")
			logout.AddCookie(session)
			logout.AddCookie(csrf)
			logout.Header.Set(accessservice.ControlCSRFHeaderName, csrf.Value)
			response = httptest.NewRecorder()
			server.ServeHTTP(response, logout)
			require.Equal(t, nethttp.StatusNoContent, response.Code)
			for _, cookie := range response.Result().Cookies() {
				require.Equal(t, scheme == "https", cookie.Secure)
			}
			response = httptest.NewRecorder()
			server.ServeHTTP(response, logout)
			require.Equal(t, nethttp.StatusNoContent, response.Code)
			requireControlIdentityCookiesCleared(t, response.Result().Cookies())
			response = httptest.NewRecorder()
			server.ServeHTTP(response, change)
			require.Equal(t, nethttp.StatusUnauthorized, response.Code)
		})
	}
	request := httptest.NewRequest(nethttp.MethodPost, "https://control.example/control/auth/session", nil)
	request.TLS = &tls.ConnectionState{}
	secure, err := controlCookieSecure(request, nil)
	require.NoError(t, err)
	require.True(t, secure)
	request = httptest.NewRequest(nethttp.MethodPost, "http://control.example/control/auth/session", nil)
	request.Header.Set("X-Forwarded-Proto", "https")
	request.Header.Set("Forwarded", "proto=https")
	secure, err = controlCookieSecure(request, nil)
	require.NoError(t, err)
	require.False(t, secure)
	identity := accessservice.NewControlIdentityService(nil, nil, accessservice.ControlIdentityConfig{
		RuntimeConfig: controlIdentityHTTPRuntime{config: accessservice.SSORuntimeConfig{ControlPublicBaseURL: "https://control.example"}},
	})
	secure, err = controlCookieSecure(request, identity)
	require.NoError(t, err)
	require.True(t, secure)
	request.Host = "other.example"
	secure, err = controlCookieSecure(request, identity)
	require.NoError(t, err)
	require.False(t, secure)
}

func TestControlTokenCookieOriginValidation(t *testing.T) {
	for _, test := range []struct {
		origin string
		secure bool
		valid  bool
	}{
		{"http://control.example", false, true},
		{"https://control.example", true, true},
		{"https://attacker.example", false, false},
		{"null", false, false},
	} {
		request := httptest.NewRequest(nethttp.MethodPost, "http://control.example/control/auth/session", nil)
		request.Header.Set("Origin", test.origin)
		secure, err := controlCookieSecure(request, nil)
		if test.valid {
			require.NoError(t, err, test.origin)
			require.Equal(t, test.secure, secure, test.origin)
		} else {
			require.Error(t, err, test.origin)
		}
	}
}

type bannedControlSecurity struct {
	*controlSecuritySvc
}

func (s bannedControlSecurity) CheckBan(context.Context, string) (*domain.SecurityIPBan, error) {
	return &domain.SecurityIPBan{}, nil
}

func TestControlSessionProbeAndExchangeRespectSecurityBans(t *testing.T) {
	const fixtureToken = "test-operator-token"
	security := newControlSecuritySvc(time.Now())
	repo := &tokenSessionHTTPRepository{controlIdentityHTTPRepository: newControlIdentityHTTPRepository(), sessions: make(map[string]struct {
		csrfHash string
		expires  time.Time
	})}
	identity := accessservice.NewControlIdentityService(repo, nil, accessservice.ControlIdentityConfig{})
	handler := &controlIdentityHandler{controlIdentity: identity, controlToken: fixtureToken, security: security}
	server := echo.New()
	server.HTTPErrorHandler = httperr.ErrorHandler
	registerControlIdentityRoutes(server, handler)
	api := server.Group("/control/api", controlPortalMiddleware(fixtureToken, security, identity))
	api.GET("/session", func(c *echo.Context) error { return c.NoContent(nethttp.StatusNoContent) })
	api.GET("/other", func(c *echo.Context) error { return c.NoContent(nethttp.StatusNoContent) })
	response := httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(nethttp.MethodGet, "/control/api/session", nil))
	require.Equal(t, nethttp.StatusUnauthorized, response.Code)
	require.Zero(t, security.authFailures)
	previousSession, err := identity.CreateTokenSession(context.Background(), "previous-operator-token")
	require.NoError(t, err)
	stale := httptest.NewRequest(nethttp.MethodGet, "/control/api/session", nil)
	stale.AddCookie(&nethttp.Cookie{Name: accessservice.ControlSessionCookieName, Value: previousSession.SessionToken})
	for range 12 {
		response = httptest.NewRecorder()
		server.ServeHTTP(response, stale)
		require.Equal(t, nethttp.StatusUnauthorized, response.Code)
	}
	require.Zero(t, security.authFailures)
	explicit := httptest.NewRequest(nethttp.MethodGet, "/control/api/session", nil)
	explicit.AddCookie(&nethttp.Cookie{Name: accessservice.ControlSessionCookieName, Value: previousSession.SessionToken})
	explicit.Header.Set("X-Control-Portal-Token", "invalid")
	response = httptest.NewRecorder()
	server.ServeHTTP(response, explicit)
	require.Equal(t, nethttp.StatusUnauthorized, response.Code)
	require.Equal(t, 1, security.authFailures)
	explicit = httptest.NewRequest(nethttp.MethodGet, "/control/api/session", nil)
	explicit.Header.Set(accessservice.ControlCSRFHeaderName, "invalid")
	response = httptest.NewRecorder()
	server.ServeHTTP(response, explicit)
	require.Equal(t, nethttp.StatusUnauthorized, response.Code)
	require.Equal(t, 2, security.authFailures)
	explicit = httptest.NewRequest(nethttp.MethodGet, "/control/api/session", nil)
	explicit.Header.Set("Authorization", "Bearer invalid")
	response = httptest.NewRecorder()
	server.ServeHTTP(response, explicit)
	require.Equal(t, nethttp.StatusUnauthorized, response.Code)
	require.Equal(t, 3, security.authFailures)
	other := httptest.NewRequest(nethttp.MethodGet, "/control/api/other", nil)
	other.AddCookie(&nethttp.Cookie{Name: accessservice.ControlSessionCookieName, Value: previousSession.SessionToken})
	response = httptest.NewRecorder()
	server.ServeHTTP(response, other)
	require.Equal(t, nethttp.StatusUnauthorized, response.Code)
	require.Equal(t, 4, security.authFailures)
	request := httptest.NewRequest(nethttp.MethodPost, "/control/auth/session", nil)
	request.Header.Set("X-Control-Portal-Token", "invalid")
	response = httptest.NewRecorder()
	server.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusUnauthorized, response.Code)
	require.Equal(t, 5, security.authFailures)

	banned := echo.New()
	banned.HTTPErrorHandler = httperr.ErrorHandler
	banned.Use(httpmw.SecurityBanMiddleware(bannedControlSecurity{security}))
	registerControlIdentityRoutes(banned, handler)
	request = httptest.NewRequest(nethttp.MethodPost, "/control/auth/session", nil)
	request.Header.Set("X-Control-Portal-Token", fixtureToken)
	response = httptest.NewRecorder()
	banned.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusForbidden, response.Code)
	require.Equal(t, 5, security.authFailures)
}

func TestControlIdentityHTTPHelpersMapSafeResponses(t *testing.T) {
	t.Parallel()

	group := controlAdminGroupRequest{GroupID: "admins", GroupName: "Admins"}.toDomain(uuid.New(), uuid.New())
	require.True(t, group.Enabled)
	disabled := false
	group = (controlAdminGroupRequest{GroupID: "admins", GroupName: "Admins", Enabled: &disabled}).toDomain(uuid.New(), uuid.New())
	require.False(t, group.Enabled)

	retiredAt := time.Date(2026, time.July, 31, 12, 0, 0, 0, time.UTC)
	response := toControlAdminGroup(&domain.ControlAdminGroup{ID: uuid.New(), ProviderID: uuid.New(), GroupID: "admins", GroupName: "Admins", Enabled: false, RetiredAt: &retiredAt, CreatedAt: retiredAt, UpdatedAt: retiredAt})
	require.NotNil(t, response.RetiredAt)
	require.Equal(t, controlAdminGroupResponse{}, toControlAdminGroup(nil))
	_, err := controlIdentityCallbackURL(echo.New().NewContext(httptest.NewRequest(nethttp.MethodGet, "/", nil), httptest.NewRecorder()), nil)
	require.ErrorIs(t, err, accessservice.ErrControlSSOUnavailable)

	for _, testCase := range []struct {
		err  error
		code httperr.ErrorCode
	}{
		{accessservice.ErrControlAccessDenied, httperr.AUTH_INVALID},
		{accessservice.ErrControlSessionInvalid, httperr.AUTH_INVALID},
		{accessservice.ErrControlSSOUnavailable, httperr.SERVICE_UNAVAILABLE},
		{accesscontract.ErrControlIdentityNotFound, httperr.NOT_FOUND},
		{accesscontract.ErrControlIdentityInvalid, httperr.VALIDATION_ERROR},
		{assertError("storage unavailable"), httperr.INTERNAL_ERROR},
	} {
		mapped := controlIdentityHTTPError(testCase.err)
		httpError, ok := mapped.(*httperr.APIError)
		require.True(t, ok)
		require.Equal(t, testCase.code, httpError.GetCode())
	}
}

func TestControlIdentityHTTPHandlersValidateInputAndFailSafely(t *testing.T) {
	t.Parallel()

	providerID := uuid.New()
	providerIDText := providerID.String()
	runtimeFailure := accessservice.NewControlIdentityService(newControlIdentityHTTPRepository(), &controlIdentityHTTPSSORepository{providers: map[uuid.UUID]*domain.SSOProvider{}}, accessservice.ControlIdentityConfig{
		RuntimeConfig: controlIdentityHTTPRuntime{err: errors.New("runtime unavailable")},
	})
	handler := &controlIdentityHandler{controlIdentity: runtimeFailure}
	c, _ := controlDirectoryContext(nethttp.MethodGet, "", nil)
	require.Error(t, handler.controlIdentityProviders(c))

	registerControlIdentityRoutes(nil, handler)
	registerControlIdentityRoutes(echo.New(), nil)
	registerControlIdentityRoutes(echo.New(), &controlIdentityHandler{})

	readyUnavailable := accessservice.NewControlIdentityService(nil, nil, accessservice.ControlIdentityConfig{
		RuntimeConfig: controlIdentityHTTPRuntime{config: accessservice.SSORuntimeConfig{ControlPublicBaseURL: "https://control.example.test"}},
	})
	handler.controlIdentity = readyUnavailable
	c, _ = controlDirectoryContext(nethttp.MethodGet, "", map[string]string{"providerId": "not-a-uuid"})
	require.Error(t, handler.startControlIdentityLogin(c))
	c, _ = controlDirectoryContext(nethttp.MethodGet, "", map[string]string{"providerId": providerIDText})
	require.Error(t, handler.startControlIdentityLogin(c))
	c, _ = controlDirectoryContext(nethttp.MethodGet, "", nil)
	require.Error(t, handler.completeControlIdentityLogin(c))

	c, _ = controlDirectoryContext(nethttp.MethodGet, "", map[string]string{"providerId": "not-a-uuid"})
	require.Error(t, handler.listControlAdminGroups(c))
	c, _ = controlDirectoryContext(nethttp.MethodGet, "", map[string]string{"providerId": providerIDText})
	require.Error(t, handler.listControlAdminGroups(c))
	c, _ = controlDirectoryContext(nethttp.MethodPost, "", map[string]string{"providerId": "not-a-uuid"})
	require.Error(t, handler.createControlAdminGroup(c))
	c, _ = controlDirectoryContext(nethttp.MethodPost, "{", map[string]string{"providerId": providerIDText})
	require.Error(t, handler.createControlAdminGroup(c))
	c, _ = controlDirectoryContext(nethttp.MethodPost, `{"group_id":"admins"}`, map[string]string{"providerId": providerIDText})
	require.Error(t, handler.createControlAdminGroup(c))
	c, _ = controlDirectoryContext(nethttp.MethodPatch, "{}", map[string]string{"providerId": "not-a-uuid", "groupId": uuid.NewString()})
	require.Error(t, handler.updateControlAdminGroup(c))
	c, _ = controlDirectoryContext(nethttp.MethodPatch, "{}", map[string]string{"providerId": providerIDText, "groupId": "not-a-uuid"})
	require.Error(t, handler.updateControlAdminGroup(c))
	c, _ = controlDirectoryContext(nethttp.MethodPatch, "{", map[string]string{"providerId": providerIDText, "groupId": uuid.NewString()})
	require.Error(t, handler.updateControlAdminGroup(c))
	c, _ = controlDirectoryContext(nethttp.MethodPatch, `{"group_id":"admins"}`, map[string]string{"providerId": providerIDText, "groupId": uuid.NewString()})
	require.Error(t, handler.updateControlAdminGroup(c))
	c, _ = controlDirectoryContext(nethttp.MethodDelete, "", map[string]string{"providerId": "not-a-uuid", "groupId": uuid.NewString()})
	require.Error(t, handler.deleteControlAdminGroup(c))
	c, _ = controlDirectoryContext(nethttp.MethodDelete, "", map[string]string{"providerId": providerIDText, "groupId": "not-a-uuid"})
	require.Error(t, handler.deleteControlAdminGroup(c))
	c, _ = controlDirectoryContext(nethttp.MethodDelete, "", map[string]string{"providerId": providerIDText, "groupId": uuid.NewString()})
	require.Error(t, handler.deleteControlAdminGroup(c))

	emptyOrigin := accessservice.NewControlIdentityService(nil, nil, accessservice.ControlIdentityConfig{RuntimeConfig: controlIdentityHTTPRuntime{}})
	_, err := controlIdentityCallbackURL(echo.New().NewContext(httptest.NewRequest(nethttp.MethodGet, "/", nil), httptest.NewRecorder()), emptyOrigin)
	require.ErrorIs(t, err, accessservice.ErrControlSSOUnavailable)
	_, err = controlIdentityCallbackURL(echo.New().NewContext(httptest.NewRequest(nethttp.MethodGet, "/", nil), httptest.NewRecorder()), runtimeFailure)
	require.ErrorContains(t, err, "runtime unavailable")

	logoutFailure := accessservice.NewControlIdentityService(controlIdentityLogoutFailureRepository{}, nil, accessservice.ControlIdentityConfig{})
	handler.controlIdentity = logoutFailure
	c, logoutFailureRec := controlDirectoryContext(nethttp.MethodPost, "", nil)
	c.Request().AddCookie(&nethttp.Cookie{Name: accessservice.ControlSessionCookieName, Value: "session"})
	require.Error(t, handler.logoutControlIdentity(c))
	require.Empty(t, logoutFailureRec.Result().Cookies())
	handler.controlIdentity = readyUnavailable
	c, rec := controlDirectoryContext(nethttp.MethodPost, "", nil)
	require.NoError(t, handler.logoutControlIdentity(c))
	require.Equal(t, nethttp.StatusNoContent, rec.Code)
}

func requireControlIdentityCookiesCleared(t *testing.T, cookies []*nethttp.Cookie) {
	t.Helper()
	require.Len(t, cookies, 4)
	cleared := make(map[string]bool, len(cookies))
	for _, cookie := range cookies {
		require.Empty(t, cookie.Value)
		require.Equal(t, -1, cookie.MaxAge)
		cleared[cookie.Name+"|"+cookie.Path] = true
	}
	require.Equal(t, map[string]bool{
		accessservice.ControlSessionCookieName + "|/":        true,
		accessservice.ControlSessionCookieName + "|/control": true,
		accessservice.ControlCSRFCookieName + "|/":           true,
		accessservice.ControlCSRFCookieName + "|/control":    true,
	}, cleared)
}

type controlIdentityHTTPRuntime struct {
	config accessservice.SSORuntimeConfig
	err    error
}

type controlIdentityLogoutFailureRepository struct {
	accessservice.ControlIdentityStore
}

func (controlIdentityLogoutFailureRepository) DeleteControlSession(context.Context, string) error {
	return errors.New("delete control session failed")
}

func (r controlIdentityHTTPRuntime) SSORuntimeConfig(context.Context) (accessservice.SSORuntimeConfig, error) {
	if r.err != nil {
		return accessservice.SSORuntimeConfig{}, r.err
	}
	return r.config, nil
}

type controlIdentityHTTPRepository struct {
	accessservice.ControlIdentityStore
	groups         []*domain.ControlAdminGroup
	states         map[string]*domain.ControlOAuthState
	sessions       map[string]*domain.ControlSession
	deletedSession string
}

func newControlIdentityHTTPRepository() *controlIdentityHTTPRepository {
	return &controlIdentityHTTPRepository{
		states:   make(map[string]*domain.ControlOAuthState),
		sessions: make(map[string]*domain.ControlSession),
	}
}

func (r *controlIdentityHTTPRepository) ListControlAdminGroups(_ context.Context, providerID uuid.UUID) ([]*domain.ControlAdminGroup, error) {
	items := make([]*domain.ControlAdminGroup, 0)
	for _, group := range r.groups {
		if group != nil && group.ProviderID == providerID {
			copy := *group
			items = append(items, &copy)
		}
	}
	return items, nil
}

func (r *controlIdentityHTTPRepository) CreateControlAdminGroup(_ context.Context, group *domain.ControlAdminGroup) error {
	if group.ID == uuid.Nil {
		group.ID = uuid.New()
	}
	copy := *group
	r.groups = append(r.groups, &copy)
	return nil
}

func (r *controlIdentityHTTPRepository) UpdateControlAdminGroup(_ context.Context, group *domain.ControlAdminGroup) error {
	for index, existing := range r.groups {
		if existing != nil && existing.ID == group.ID && existing.ProviderID == group.ProviderID {
			copy := *group
			r.groups[index] = &copy
		}
	}
	return nil
}

func (r *controlIdentityHTTPRepository) RetireControlAdminGroup(_ context.Context, providerID, groupID uuid.UUID) error {
	for _, group := range r.groups {
		if group != nil && group.ProviderID == providerID && group.ID == groupID {
			group.Enabled = false
			now := time.Now().UTC()
			group.RetiredAt = &now
		}
	}
	return nil
}

func (r *controlIdentityHTTPRepository) CreateControlOAuthState(_ context.Context, state domain.ControlOAuthState) error {
	copy := state
	r.states[state.StateHash] = &copy
	return nil
}

func (r *controlIdentityHTTPRepository) ConsumeControlOAuthState(_ context.Context, stateHash string) (*domain.ControlOAuthState, error) {
	state := r.states[stateHash]
	if state == nil {
		return nil, nil
	}
	delete(r.states, stateHash)
	copy := *state
	return &copy, nil
}

func (r *controlIdentityHTTPRepository) DeleteExpiredControlOAuthStates(_ context.Context, now time.Time) error {
	for stateHash, state := range r.states {
		if !state.ExpiresAt.After(now) {
			delete(r.states, stateHash)
		}
	}
	return nil
}

func (r *controlIdentityHTTPRepository) CreateControlSession(_ context.Context, session domain.ControlSession) error {
	copy := session
	copy.GroupIDs = append([]string(nil), session.GroupIDs...)
	r.sessions[session.SessionHash] = &copy
	return nil
}

func (r *controlIdentityHTTPRepository) GetControlSession(_ context.Context, sessionHash string) (*domain.ControlSession, error) {
	session := r.sessions[sessionHash]
	if session == nil {
		return nil, nil
	}
	copy := *session
	copy.GroupIDs = append([]string(nil), session.GroupIDs...)
	return &copy, nil
}

func (r *controlIdentityHTTPRepository) DeleteControlSession(_ context.Context, sessionHash string) error {
	r.deletedSession = sessionHash
	delete(r.sessions, sessionHash)
	return nil
}

func (r *controlIdentityHTTPRepository) DeleteExpiredControlSessions(_ context.Context, now time.Time) error {
	for sessionHash, session := range r.sessions {
		if !session.ExpiresAt.After(now) {
			delete(r.sessions, sessionHash)
		}
	}
	return nil
}

type controlIdentityHTTPSSORepository struct {
	accessservice.SSOStore
	providers  map[uuid.UUID]*domain.SSOProvider
	identities map[uuid.UUID]*domain.SSOIdentity
}

func (r *controlIdentityHTTPSSORepository) ListEnabledProviders(context.Context) ([]*domain.SSOProvider, error) {
	items := make([]*domain.SSOProvider, 0, len(r.providers))
	for _, provider := range r.providers {
		copy := *provider
		items = append(items, &copy)
	}
	return items, nil
}

func (r *controlIdentityHTTPSSORepository) GetProvider(_ context.Context, providerID uuid.UUID) (*domain.SSOProvider, error) {
	provider := r.providers[providerID]
	if provider == nil {
		return nil, nil
	}
	copy := *provider
	return &copy, nil
}

func (r *controlIdentityHTTPSSORepository) UpsertIdentity(_ context.Context, identity *domain.SSOIdentity) error {
	if identity.ID == uuid.Nil {
		identity.ID = uuid.New()
	}
	if r.identities == nil {
		r.identities = make(map[uuid.UUID]*domain.SSOIdentity)
	}
	copy := *identity
	r.identities[identity.ID] = &copy
	return nil
}

func (r *controlIdentityHTTPSSORepository) GetIdentity(_ context.Context, identityID uuid.UUID) (*domain.SSOIdentity, error) {
	identity := r.identities[identityID]
	if identity == nil {
		return nil, nil
	}
	copy := *identity
	return &copy, nil
}

func controlHTTPSignedOIDCToken(t *testing.T, key *rsa.PrivateKey, keyID string, claims map[string]any) string {
	t.Helper()
	headerJSON, err := json.Marshal(map[string]any{"alg": "RS256", "kid": keyID, "typ": "JWT"})
	require.NoError(t, err)
	claimsJSON, err := json.Marshal(claims)
	require.NoError(t, err)
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	sum := sha256.Sum256([]byte(signingInput))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	require.NoError(t, err)
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature)
}

func controlHTTPRSAJWK(key *rsa.PublicKey, keyID string) map[string]string {
	exponent := big.NewInt(int64(key.E)).Bytes()
	return map[string]string{
		"kty": "RSA",
		"use": "sig",
		"alg": "RS256",
		"kid": keyID,
		"n":   base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(exponent),
	}
}
