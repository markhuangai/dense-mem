package http

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"mime"
	nethttp "net/http"
	"net/url"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/markhuangai/dense-mem/internal/domain"
	httpcontract "github.com/markhuangai/dense-mem/internal/http/contract"
	httpmw "github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/httperr"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/tools"
)

const (
	oauthASMetadataPrefix   = "/.well-known/oauth-authorization-server"
	oauthASMetadataWildcard = oauthASMetadataPrefix + "/*"
	// OAuthBrowserCookieName binds a pending authorization to one browser.
	OAuthBrowserCookieName = "dense_mem_oauth_browser"
	// OAuthConsentCSRFHeader carries the per-request consent CSRF token.
	OAuthConsentCSRFHeader = "X-Dense-Mem-OAuth-CSRF"

	oauthRegisterMaxBytes  = 16 << 10
	oauthFormMaxBytes      = 16 << 10
	oauthAuthorityKey      = "dense-mem.oauth.authority"
	oauthProtocolNamespace = "public-oauth"
	oauthConsentNamespace  = "public-oauth-consent"
)

// OAuthASProtocolService is the public-protocol subset of
// accessservice.OAuthAuthorizationServer.
type OAuthASProtocolService interface {
	Authority(context.Context) domain.OAuthAuthority
	RegisterClient(ctx context.Context, body []byte, clientIP string) (*domain.OAuthClient, error)
	BeginAuthorization(ctx context.Context, in accessservice.OAuthAuthorizeInput) (*accessservice.OAuthAuthorizeStart, error)
	ExchangeToken(ctx context.Context, req accessservice.OAuthTokenRequest) (*accessservice.OAuthTokenResponse, error)
	RevokeToken(ctx context.Context, token, tokenTypeHint, clientID, clientIP string) error
}

// OAuthASConsentService is the browser-consent subset of
// accessservice.OAuthAuthorizationServer.
type OAuthASConsentService interface {
	Authority(context.Context) domain.OAuthAuthority
	LoadConsent(ctx context.Context, requestID, browserBinding string) (*accessservice.OAuthConsentView, error)
	PreviewTeamKey(ctx context.Context, requestID, browserBinding, csrfToken, teamKey, clientIP string) (*accessservice.OAuthKeyPreview, error)
	SSOConsentOptions(ctx context.Context, requestID, browserBinding, csrfToken, ssoSessionToken string) (*accessservice.OAuthSSOConsentView, error)
	Approve(ctx context.Context, requestID, browserBinding, csrfToken string, approval accessservice.OAuthApproval, clientIP string) (string, error)
	Deny(ctx context.Context, requestID, browserBinding, csrfToken string) (string, error)
}

// OAuthASTransportService is every built-in authorization server method the
// public /oauth surfaces use.
type OAuthASTransportService interface {
	OAuthASProtocolService
	OAuthASConsentService
}

// OAuthASBrowserSupport supplies browser cookie policy and the SSO providers
// offered on the consent page (implemented by SSOService).
type OAuthASBrowserSupport interface {
	CookieSecure(context.Context) bool
	ListOAuthSSOProviders(context.Context) ([]*domain.SSOProvider, error)
}

// OAuthASRouteDeps wires the built-in authorization server routes.
type OAuthASRouteDeps struct {
	UserPortalBasePath string
	Service            OAuthASTransportService
	Browser            OAuthASBrowserSupport
	Security           httpmw.SecurityBanService
	RateLimitSvc       accessservice.RateLimitServiceInterface
	Config             httpcontract.ConfigProvider
	Logger             httpcontract.LogProvider
}

type oauthASHandler struct {
	basePath string
	service  OAuthASTransportService
	browser  OAuthASBrowserSupport
	security httpmw.SecurityBanService
	logger   httpcontract.LogProvider
}

type oauthErrorStyle int

const (
	oauthEnvelopeErrors oauthErrorStyle = iota
	oauthProtocolErrors
)

// RegisterOAuthAuthorizationServerRoutes registers RFC 8414 discovery, the
// OAuth protocol endpoints, and browser consent APIs at the root path. A proxy
// exposing MCP_PUBLIC_BASE_URL under a path prefix strips that prefix, exactly
// like the MCP routes. Every route is 404 unless built-in mode is active; the
// authority gate runs before the per-IP limiter and the cross-site check so
// dormant and external modes never answer 429 or 403.
func RegisterOAuthAuthorizationServerRoutes(e *echo.Echo, deps OAuthASRouteDeps) {
	if e == nil || deps.Service == nil {
		return
	}
	h := &oauthASHandler{basePath: deps.UserPortalBasePath, service: deps.Service, browser: deps.Browser, security: deps.Security, logger: deps.Logger}
	envelopeGate := h.authorityGate(oauthEnvelopeErrors)
	protocolGate := h.authorityGate(oauthProtocolErrors)
	protocolLimit := oauthProtocolRateLimit(h.loggedRateLimit(publicIPRateLimitMiddleware(oauthProtocolNamespace, deps.RateLimitSvc, deps.Config)))
	browserLimit := h.loggedRateLimit(publicIPRateLimitMiddleware(oauthProtocolNamespace, deps.RateLimitSvc, deps.Config))

	for _, route := range []string{oauthASMetadataPrefix, oauthASMetadataWildcard} {
		e.GET(route, h.metadata, oauthPublicCORS, envelopeGate)
		e.OPTIONS(route, oauthPublicPreflight("GET, OPTIONS"), envelopeGate)
	}
	for route, handler := range map[string]echo.HandlerFunc{
		"/oauth/register": h.register,
		"/oauth/token":    h.token,
		"/oauth/revoke":   h.revoke,
	} {
		e.POST(route, handler, oauthPublicCORS, oauthSecurityHeaders, protocolGate, protocolLimit)
		e.OPTIONS(route, oauthPublicPreflight("POST, OPTIONS"), protocolGate)
	}
	e.GET("/oauth/authorize", h.authorize, oauthSecurityHeaders, envelopeGate, browserLimit)
	h.registerConsentRoutes(e, h.loggedRateLimit(publicIPRateLimitMiddleware(oauthConsentNamespace, deps.RateLimitSvc, deps.Config)), envelopeGate)
}

// loggedRateLimit records each per-IP budget rejection as a WARN with
// reason_code=rate_limited so a 429 is diagnosable from logs alone. The stage
// comes from the route because request parameters are not parsed yet.
func (h *oauthASHandler) loggedRateLimit(limiter echo.MiddlewareFunc) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		limited := limiter(next)
		return func(c *echo.Context) error {
			err := limited(c)
			var apiErr *httperr.APIError
			if errors.As(err, &apiErr) && apiErr.Code == httperr.RATE_LIMITED {
				h.warn(c, "oauth request rate limited",
					httpcontract.String("stage", oauthRateLimitStage(c.Path())),
					httpcontract.String("route", c.Path()),
					httpcontract.String("reason_code", "rate_limited"))
			}
			return err
		}
	}
}

func oauthRateLimitStage(route string) string {
	switch {
	case route == "/oauth/register":
		return "oauth_dcr"
	case route == "/oauth/authorize":
		return "oauth_authorize_init"
	case route == "/oauth/revoke":
		return "oauth_revoke"
	case strings.HasPrefix(route, "/oauth/requests/"):
		return "oauth_consent_auth"
	default:
		return "oauth_protocol"
	}
}

// authorityGate admits only built-in mode and stores the resolved authority.
func (h *oauthASHandler) authorityGate(style oauthErrorStyle) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			authority := h.service.Authority(c.Request().Context())
			switch authority.Mode {
			case domain.OAuthAuthorityBuiltin:
				c.Set(oauthAuthorityKey, authority)
				return next(c)
			case domain.OAuthAuthorityUnavailable:
				reason := strings.TrimSpace(authority.ReasonCode)
				if reason == "" {
					reason = "authority_unavailable"
				}
				h.warn(c, "oauth authorization server unavailable",
					httpcontract.String("stage", "oauth_discovery"),
					httpcontract.String("route", c.Path()),
					httpcontract.String("authority_mode", string(authority.Mode)),
					httpcontract.String("reason_code", reason))
				if style == oauthProtocolErrors {
					return writeOAuthError(c, nethttp.StatusServiceUnavailable, "temporarily_unavailable", "authorization server unavailable")
				}
				return httperr.New(httperr.SERVICE_UNAVAILABLE, "oauth authorization server unavailable")
			default:
				return httperr.New(httperr.NOT_FOUND, "oauth authorization server is not active")
			}
		}
	}
}

func oauthAuthorityFromContext(c *echo.Context) domain.OAuthAuthority {
	authority, _ := c.Get(oauthAuthorityKey).(domain.OAuthAuthority)
	return authority
}

// oauthAuthorizationServerDocument is the exact RFC 8414 document. It has no
// jwks_uri: built-in tokens are opaque, and an empty jwks_uri breaks strict
// client URL validators.
type oauthAuthorizationServerDocument struct {
	Issuer                                     string   `json:"issuer"`
	AuthorizationEndpoint                      string   `json:"authorization_endpoint"`
	TokenEndpoint                              string   `json:"token_endpoint"`
	RegistrationEndpoint                       string   `json:"registration_endpoint"`
	RevocationEndpoint                         string   `json:"revocation_endpoint"`
	ResponseTypesSupported                     []string `json:"response_types_supported"`
	GrantTypesSupported                        []string `json:"grant_types_supported"`
	CodeChallengeMethodsSupported              []string `json:"code_challenge_methods_supported"`
	TokenEndpointAuthMethodsSupported          []string `json:"token_endpoint_auth_methods_supported"`
	RevocationEndpointAuthMethodsSupported     []string `json:"revocation_endpoint_auth_methods_supported"`
	ScopesSupported                            []string `json:"scopes_supported"`
	ClientIDMetadataDocumentSupported          bool     `json:"client_id_metadata_document_supported"`
	AuthorizationResponseIssParameterSupported bool     `json:"authorization_response_iss_parameter_supported"`
}

func (h *oauthASHandler) metadata(c *echo.Context) error {
	authority := oauthAuthorityFromContext(c)
	base := parseOAuthPublicBaseURL(authority.BaseURL)
	if base == nil {
		h.warn(c, "oauth authorization server metadata unavailable",
			httpcontract.String("stage", "oauth_discovery"),
			httpcontract.String("route", c.Path()),
			httpcontract.String("authority_mode", string(authority.Mode)),
			httpcontract.String("reason_code", "public_base_url_invalid"))
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "oauth authorization server metadata unavailable")
	}
	// The wildcard serves only the RFC 8414 path-inserted form of the
	// configured issuer path; the root route also serves proxies that strip it.
	if c.Path() == oauthASMetadataWildcard && (base.Path == "" || c.Request().URL.Path != oauthASMetadataPrefix+base.Path) {
		return httperr.New(httperr.NOT_FOUND, "oauth authorization server metadata not found")
	}
	issuer := authority.BaseURL
	c.Response().Header().Set(echo.HeaderCacheControl, "no-store")
	return c.JSON(nethttp.StatusOK, oauthAuthorizationServerDocument{
		Issuer:                                     issuer,
		AuthorizationEndpoint:                      issuer + "/oauth/authorize",
		TokenEndpoint:                              issuer + "/oauth/token",
		RegistrationEndpoint:                       issuer + "/oauth/register",
		RevocationEndpoint:                         issuer + "/oauth/revoke",
		ResponseTypesSupported:                     []string{"code"},
		GrantTypesSupported:                        []string{"authorization_code", "refresh_token"},
		CodeChallengeMethodsSupported:              []string{domain.OAuthCodeChallengeS256},
		TokenEndpointAuthMethodsSupported:          []string{domain.OAuthTokenEndpointAuthNone},
		RevocationEndpointAuthMethodsSupported:     []string{domain.OAuthTokenEndpointAuthNone},
		ScopesSupported:                            builtinOAuthScopes(),
		ClientIDMetadataDocumentSupported:          true,
		AuthorizationResponseIssParameterSupported: true,
	})
}

// oauthClientRegistrationResponse is the RFC 7591 §3.2.1 body. No client
// secret is issued: every client is public and uses PKCE.
type oauthClientRegistrationResponse struct {
	ClientID                string   `json:"client_id"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at,omitempty"`
	ClientName              string   `json:"client_name,omitempty"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	Scope                   string   `json:"scope,omitempty"`
}

func (h *oauthASHandler) register(c *echo.Context) error {
	httpmw.PreserveAuthFailureBody(c)
	mediaType, _, err := mime.ParseMediaType(c.Request().Header.Get(echo.HeaderContentType))
	if err != nil || mediaType != "application/json" {
		return writeOAuthError(c, nethttp.StatusBadRequest, "invalid_client_metadata", "client metadata must be application/json")
	}
	body, err := io.ReadAll(io.LimitReader(c.Request().Body, oauthRegisterMaxBytes+1))
	if err != nil {
		return writeOAuthError(c, nethttp.StatusBadRequest, "invalid_client_metadata", "client metadata could not be read")
	}
	if len(body) > oauthRegisterMaxBytes {
		return writeOAuthError(c, nethttp.StatusBadRequest, "invalid_client_metadata", "client metadata exceeds 16 KiB")
	}
	httpmw.AddAuthenticationSecrets(c, httpmw.OAuthSecretBodyValues(string(body))...)
	client, err := h.service.RegisterClient(c.Request().Context(), body, c.RealIP())
	if err != nil {
		return h.writeProtocolFailure(c, err)
	}
	if client == nil {
		return h.writeProtocolFailure(c, errors.New("oauth client registration returned no client"))
	}
	response := oauthClientRegistrationResponse{
		ClientID:                client.ClientID,
		ClientName:              client.ClientName,
		RedirectURIs:            nonNilStrings(client.RedirectURIs),
		GrantTypes:              nonNilStrings(client.GrantTypes),
		ResponseTypes:           nonNilStrings(client.ResponseTypes),
		TokenEndpointAuthMethod: client.TokenEndpointAuthMethod,
		Scope:                   client.Scope,
	}
	if !client.CreatedAt.IsZero() {
		response.ClientIDIssuedAt = client.CreatedAt.Unix()
	}
	setOAuthNoStore(c)
	return c.JSON(nethttp.StatusCreated, response)
}

// oauthAuthorizeSingleParameters must appear at most once (RFC 6749 §3.1).
// "resource" is passed through as a raw slice so the service can reject
// multiple distinct RFC 8707 targets.
var oauthAuthorizeSingleParameters = []string{"client_id", "redirect_uri", "response_type", "state", "code_challenge", "code_challenge_method", "scope"}

func (h *oauthASHandler) authorize(c *echo.Context) error {
	// URL.Query drops a malformed pair silently, which would change the
	// requested resource, scope, redirect_uri, or state.
	query, parseErr := url.ParseQuery(c.Request().URL.RawQuery)
	httpmw.AddAuthenticationSecrets(c, httpmw.OAuthSecretValues(query)...)
	if parseErr != nil {
		h.warn(c, "oauth authorize request rejected",
			httpcontract.String("stage", "oauth_authorize_init"),
			httpcontract.String("oauth_error", "invalid_request"),
			httpcontract.String("reason_code", "malformed_query"))
		return oauthAuthorizeErrorPage(c, "invalid_request", "The authorization request query is malformed.")
	}
	for _, name := range oauthAuthorizeSingleParameters {
		if len(query[name]) > 1 {
			// The client and redirect URI are not verified yet, so the error
			// must not redirect.
			h.warn(c, "oauth authorize request rejected",
				httpcontract.String("stage", "oauth_authorize_init"),
				httpcontract.String("oauth_error", "invalid_request"),
				httpcontract.String("reason_code", "duplicate_parameter"),
				httpcontract.String("parameter", name))
			return oauthAuthorizeErrorPage(c, "invalid_request", "The "+name+" parameter must not be repeated.")
		}
	}
	input := accessservice.OAuthAuthorizeInput{
		ClientID:            query.Get("client_id"),
		RedirectURI:         query.Get("redirect_uri"),
		ResponseType:        query.Get("response_type"),
		State:               query.Get("state"),
		CodeChallenge:       query.Get("code_challenge"),
		CodeChallengeMethod: query.Get("code_challenge_method"),
		Scope:               query.Get("scope"),
		Resources:           append([]string(nil), query["resource"]...),
		ClientIP:            c.RealIP(),
	}
	start, err := h.service.BeginAuthorization(c.Request().Context(), input)
	if err != nil {
		return h.authorizeFailure(c, input, err)
	}
	if start == nil || start.RequestID == "" || start.BrowserBinding == "" {
		return h.authorizeFailure(c, input, errors.New("oauth authorization start is incomplete"))
	}
	httpmw.AddAuthenticationSecrets(c, start.RequestID, start.BrowserBinding)
	maxAge := int(time.Until(start.ExpiresAt).Seconds())
	if maxAge < 1 {
		maxAge = 1
	}
	c.SetCookie(&nethttp.Cookie{
		Name:     OAuthBrowserCookieName,
		Value:    start.BrowserBinding,
		Path:     oauthCookiePath(start.BasePath, start.RequestID),
		Expires:  start.ExpiresAt,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   h.cookieSecure(c.Request().Context()),
		SameSite: nethttp.SameSiteLaxMode,
	})
	httpcontract.LogDebugContext(c.Request().Context(), h.logger, "oauth authorize request accepted",
		httpcontract.String("stage", "oauth_authorize_init"),
		httpcontract.String("auth_request_id", accessservice.HashSSOToken(start.RequestID)),
		httpcontract.String("oauth_client_id", input.ClientID),
		httpcontract.String("pkce_method", input.CodeChallengeMethod))
	location := strings.TrimSuffix(start.BasePath, "/") + "/ui/oauth/authorize?request=" + url.QueryEscape(start.RequestID)
	return c.Redirect(nethttp.StatusFound, location)
}

func (h *oauthASHandler) authorizeFailure(c *echo.Context, input accessservice.OAuthAuthorizeInput, err error) error {
	var authorizeErr *accessservice.OAuthAuthorizeError
	switch {
	case errors.As(err, &authorizeErr):
		h.warn(c, "oauth authorize request rejected",
			httpcontract.String("stage", "oauth_authorize_init"),
			httpcontract.String("oauth_client_id", input.ClientID),
			httpcontract.String("pkce_method", input.CodeChallengeMethod),
			httpcontract.String("oauth_error", authorizeErr.Code),
			httpcontract.String("reason_code", authorizeErr.ReasonCode),
			httpcontract.String("error_redirect", fmt.Sprint(authorizeErr.Redirect)))
		if authorizeErr.Redirect {
			if location, ok := oauthAuthorizeErrorRedirect(authorizeErr); ok {
				setOAuthNoStore(c)
				return c.Redirect(nethttp.StatusFound, location)
			}
		}
		return oauthAuthorizeErrorPage(c, authorizeErr.Code, authorizeErr.Description)
	case errors.Is(err, accessservice.ErrOAuthASInactive):
		return httperr.New(httperr.NOT_FOUND, "oauth authorization server is not active")
	case errors.Is(err, accessservice.ErrOAuthASUnavailable):
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "oauth authorization server unavailable")
	case errors.Is(err, accessservice.ErrOAuthRateLimited):
		return httperr.New(httperr.RATE_LIMITED, "rate limit exceeded")
	default:
		h.logInternalError(c, "oauth_authorize_init", err)
		return httperr.New(httperr.INTERNAL_ERROR, "oauth authorization failed")
	}
}

// oauthAuthorizeErrorRedirect builds the RFC 6749 §4.1.2.1 error response
// with the RFC 9207 iss parameter, preserving any registered query.
func oauthAuthorizeErrorRedirect(authorizeErr *accessservice.OAuthAuthorizeError) (string, bool) {
	target, err := url.Parse(authorizeErr.RedirectURI)
	if err != nil || authorizeErr.RedirectURI == "" || target.Fragment != "" || authorizeErr.Code == "" {
		return "", false
	}
	query := target.Query()
	query.Set("error", authorizeErr.Code)
	if authorizeErr.Description != "" {
		query.Set("error_description", authorizeErr.Description)
	}
	if authorizeErr.State != "" {
		query.Set("state", authorizeErr.State)
	}
	if authorizeErr.Issuer != "" {
		query.Set("iss", authorizeErr.Issuer)
	}
	target.RawQuery = query.Encode()
	return target.String(), true
}

const oauthAuthorizeErrorHTML = `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="robots" content="noindex"><title>Authorization request rejected</title></head>
<body>
<h1>Authorization request rejected</h1>
<p>%s</p>
<p>Error code: <code>%s</code></p>
<p>Return to the application and start the connection again.</p>
</body>
</html>
`

// oauthAuthorizeErrorPage renders the non-redirecting HTML 400 used whenever
// the client or redirect URI is unverified.
func oauthAuthorizeErrorPage(c *echo.Context, code, description string) error {
	if strings.TrimSpace(description) == "" {
		description = "The authorization request is invalid."
	}
	if strings.TrimSpace(code) == "" {
		code = "invalid_request"
	}
	setOAuthNoStore(c)
	return c.HTML(nethttp.StatusBadRequest, fmt.Sprintf(oauthAuthorizeErrorHTML, html.EscapeString(description), html.EscapeString(code)))
}

var oauthTokenSingleParameters = []string{"grant_type", "code", "code_verifier", "client_id", "redirect_uri", "refresh_token", "scope", "client_secret"}

func (h *oauthASHandler) token(c *echo.Context) error {
	form, ok, err := readOAuthForm(c)
	if !ok {
		return err
	}
	if name, repeated := repeatedOAuthParameter(form, oauthTokenSingleParameters); repeated {
		return writeOAuthError(c, nethttp.StatusBadRequest, "invalid_request", "parameter "+name+" must not be repeated")
	}
	_, redirectPresent := form["redirect_uri"]
	response, err := h.service.ExchangeToken(c.Request().Context(), accessservice.OAuthTokenRequest{
		GrantType:          form.Get("grant_type"),
		Code:               form.Get("code"),
		CodeVerifier:       form.Get("code_verifier"),
		ClientID:           form.Get("client_id"),
		RedirectURI:        form.Get("redirect_uri"),
		RedirectURIPresent: redirectPresent,
		RefreshToken:       form.Get("refresh_token"),
		Scope:              form.Get("scope"),
		Resources:          append([]string(nil), form["resource"]...),
		ClientIP:           c.RealIP(),
	})
	if err != nil {
		return h.writeProtocolFailure(c, err)
	}
	if response == nil {
		return h.writeProtocolFailure(c, errors.New("oauth token exchange returned no response"))
	}
	httpmw.AddAuthenticationSecrets(c, response.AccessToken, response.RefreshToken)
	setOAuthNoStore(c)
	return c.JSON(nethttp.StatusOK, response)
}

var oauthRevokeSingleParameters = []string{"token", "token_type_hint", "client_id"}

func (h *oauthASHandler) revoke(c *echo.Context) error {
	form, ok, err := readOAuthForm(c)
	if !ok {
		return err
	}
	if name, repeated := repeatedOAuthParameter(form, oauthRevokeSingleParameters); repeated {
		return writeOAuthError(c, nethttp.StatusBadRequest, "invalid_request", "parameter "+name+" must not be repeated")
	}
	if err := h.service.RevokeToken(c.Request().Context(), form.Get("token"), form.Get("token_type_hint"), form.Get("client_id"), c.RealIP()); err != nil {
		return h.writeProtocolFailure(c, err)
	}
	setOAuthNoStore(c)
	return c.NoContent(nethttp.StatusOK)
}

// readOAuthForm reads a bounded application/x-www-form-urlencoded body and
// registers every presented secret before validation or logging. When ok is
// false the RFC 6749 §5.2 response has been written and err is its write
// result.
func readOAuthForm(c *echo.Context) (form url.Values, ok bool, err error) {
	httpmw.PreserveAuthFailureBody(c)
	req := c.Request()
	presented := httpmw.OAuthSecretValues(req.URL.Query())
	if authorization := req.Header.Get(echo.HeaderAuthorization); authorization != "" {
		presented = append(presented, authorization)
		if username, password, basic := req.BasicAuth(); basic {
			presented = append(presented, username, password)
		}
	}
	httpmw.AddAuthenticationSecrets(c, presented...)
	invalid := func(description string) (url.Values, bool, error) {
		return nil, false, writeOAuthError(c, nethttp.StatusBadRequest, "invalid_request", description)
	}
	mediaType, _, err := mime.ParseMediaType(req.Header.Get(echo.HeaderContentType))
	if err != nil || mediaType != "application/x-www-form-urlencoded" {
		return invalid("request body must be application/x-www-form-urlencoded")
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, oauthFormMaxBytes+1))
	if err != nil {
		return invalid("request body could not be read")
	}
	if len(body) > oauthFormMaxBytes {
		return invalid("request body exceeds 16 KiB")
	}
	form, err = url.ParseQuery(string(body))
	httpmw.AddAuthenticationSecrets(c, httpmw.OAuthSecretValues(form)...)
	if err != nil {
		return invalid("malformed form body")
	}
	c.Request().PostForm = form
	return form, true, nil
}

func repeatedOAuthParameter(form url.Values, names []string) (string, bool) {
	for _, name := range names {
		if len(form[name]) > 1 {
			return name, true
		}
	}
	return "", false
}

// writeProtocolFailure maps service failures to raw RFC OAuth JSON. Detailed
// reason codes are logged by the service that classified the failure.
func (h *oauthASHandler) writeProtocolFailure(c *echo.Context, err error) error {
	var protocolErr *accessservice.OAuthProtocolError
	switch {
	case errors.As(err, &protocolErr):
		status := protocolErr.Status
		if status < 400 || status > 599 {
			status = nethttp.StatusBadRequest
		}
		return writeOAuthError(c, status, protocolErr.Code, protocolErr.Description)
	case errors.Is(err, accessservice.ErrOAuthASInactive):
		return httperr.New(httperr.NOT_FOUND, "oauth authorization server is not active")
	case errors.Is(err, accessservice.ErrOAuthASUnavailable):
		return writeOAuthError(c, nethttp.StatusServiceUnavailable, "temporarily_unavailable", "authorization server unavailable")
	case errors.Is(err, accessservice.ErrOAuthRateLimited):
		return writeOAuthError(c, nethttp.StatusTooManyRequests, "temporarily_unavailable", "rate limit exceeded")
	default:
		h.logInternalError(c, "oauth_protocol", err)
		return writeOAuthError(c, nethttp.StatusInternalServerError, "server_error", "internal server error")
	}
}

type oauthErrorResponse struct {
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description,omitempty"`
}

// writeOAuthError writes an RFC 6749 §5.2 / RFC 7591 §3.2.2 error directly,
// bypassing the httperr envelope.
func writeOAuthError(c *echo.Context, status int, code, description string) error {
	setOAuthNoStore(c)
	return c.JSON(status, oauthErrorResponse{Error: code, ErrorDescription: description})
}

func setOAuthNoStore(c *echo.Context) {
	header := c.Response().Header()
	header.Set(echo.HeaderCacheControl, "no-store")
	header.Set("Pragma", "no-cache")
}

// oauthProtocolRateLimit applies a per-IP limiter to raw-JSON endpoints and
// renders rejections in OAuth error format. Retry-After is set by the limiter.
func oauthProtocolRateLimit(limiter echo.MiddlewareFunc) echo.MiddlewareFunc {
	admitted := func(*echo.Context) error { return nil }
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		check := limiter(admitted)
		return func(c *echo.Context) error {
			if err := check(c); err != nil {
				var apiErr *httperr.APIError
				if errors.As(err, &apiErr) && apiErr.Code == httperr.RATE_LIMITED {
					return writeOAuthError(c, nethttp.StatusTooManyRequests, "temporarily_unavailable", "rate limit exceeded")
				}
				return writeOAuthError(c, nethttp.StatusServiceUnavailable, "temporarily_unavailable", "rate limit service unavailable")
			}
			return next(c)
		}
	}
}

// oauthPublicCORS allows credential-free cross-origin reads of public
// discovery and protocol responses.
func oauthPublicCORS(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		c.Response().Header().Set(echo.HeaderAccessControlAllowOrigin, "*")
		return next(c)
	}
}

// oauthSecurityHeaders applies the browser hardening headers to every /oauth
// response.
func oauthSecurityHeaders(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		header := c.Response().Header()
		header.Set(echo.HeaderXFrameOptions, "DENY")
		header.Set(echo.HeaderContentSecurityPolicy, "frame-ancestors 'none'; default-src 'self'")
		header.Set(echo.HeaderReferrerPolicy, "no-referrer")
		header.Set(echo.HeaderXContentTypeOptions, "nosniff")
		setOAuthNoStore(c)
		return next(c)
	}
}

// oauthCookiePath scopes the browser binding to one authorization request's
// consent endpoints, so concurrent authorizations in one browser never
// overwrite each other's binding.
func oauthCookiePath(basePath, requestID string) string {
	return strings.TrimSuffix(basePath, "/") + "/oauth/requests/" + url.PathEscape(requestID)
}

func (h *oauthASHandler) cookieSecure(ctx context.Context) bool {
	if h.browser == nil {
		return true
	}
	return h.browser.CookieSecure(ctx)
}

func (h *oauthASHandler) warn(c *echo.Context, message string, attrs ...httpcontract.LogAttr) {
	httpcontract.LogWarnContext(c.Request().Context(), h.logger, message, attrs...)
}

func (h *oauthASHandler) logInternalError(c *echo.Context, stage string, err error) {
	httpcontract.LogErrorContext(c.Request().Context(), h.logger, "oauth request failed", errors.New(tools.SanitizeError(err)),
		httpcontract.String("stage", stage),
		httpcontract.String("route", c.Path()),
		httpcontract.String("reason_code", "internal_error"))
}

// nonNilStrings copies values for a JSON response, always as an array: an
// empty input, nil or not, encodes as [] rather than null.
func nonNilStrings(values []string) []string {
	return append([]string{}, values...)
}
