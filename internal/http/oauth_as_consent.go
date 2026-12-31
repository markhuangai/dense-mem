package http

import (
	"context"
	"errors"
	nethttp "net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	httpcontract "github.com/markhuangai/dense-mem/internal/http/contract"
	httpmw "github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/http/response"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/tools"
)

const (
	oauthConsentBodyMaxBytes = 8 << 10
	// Keep the existence of other teams private when consent fails.
	oauthConsentDeniedMessage = "This sign-in cannot authorize the requested connection."
)

// registerConsentRoutes registers the browser-bound consent JSON APIs. They
// require the dense_mem_oauth_browser cookie, reject cross-site fetches, and
// never emit CORS headers.
func (h *oauthASHandler) registerConsentRoutes(e *echo.Echo, limit, gate echo.MiddlewareFunc) {
	middleware := []echo.MiddlewareFunc{oauthSecurityHeaders, gate, h.rejectCrossSite, limit}
	e.GET("/oauth/requests/:requestId", h.loadConsent, middleware...)
	e.GET("/oauth/requests/:requestId/sso", h.ssoConsent, middleware...)
	e.POST("/oauth/requests/:requestId/preview-key", h.previewKey, middleware...)
	e.POST("/oauth/requests/:requestId/approve", h.approve, middleware...)
	e.POST("/oauth/requests/:requestId/deny", h.deny, middleware...)
}

func (h *oauthASHandler) rejectCrossSite(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		if strings.EqualFold(strings.TrimSpace(c.Request().Header.Get("Sec-Fetch-Site")), "cross-site") {
			h.consentWarn(c, oauthConsentBinding{}, "", "cross_site_blocked")
			return httperr.New(httperr.FORBIDDEN, "cross-site oauth consent requests are not allowed")
		}
		return next(c)
	}
}

// oauthConsentBinding is the browser-bound identity of one pending request.
type oauthConsentBinding struct {
	requestID string
	binding   string
	csrf      string
}

// consentBinding reads and registers the request ID, browser binding, and
// consent CSRF token before any service call or log.
func (h *oauthASHandler) consentBinding(c *echo.Context) (oauthConsentBinding, error) {
	request := oauthConsentBinding{
		requestID: c.Param("requestId"),
		csrf:      c.Request().Header.Get(OAuthConsentCSRFHeader),
	}
	if cookie, err := c.Request().Cookie(OAuthBrowserCookieName); err == nil {
		request.binding = cookie.Value
	}
	httpmw.AddAuthenticationSecrets(c, request.requestID, request.binding, request.csrf)
	if strings.TrimSpace(request.requestID) == "" || strings.TrimSpace(request.binding) == "" {
		h.consentWarn(c, request, "", "request_expired")
		return request, oauthRequestInvalid()
	}
	return request, nil
}

// oauthRequestInvalid is the contract's 400 VALIDATION_ERROR for unknown,
// expired, or foreign-browser requests.
func oauthRequestInvalid() error {
	return echo.NewHTTPError(nethttp.StatusBadRequest, "authorization request is invalid or expired")
}

type oauthConsentClientResponse struct {
	ClientID         string `json:"client_id"`
	ClientName       string `json:"client_name"`
	RegistrationKind string `json:"registration_kind"`
	RedirectURI      string `json:"redirect_uri"`
}

type oauthConsentSSOProviderResponse struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type oauthConsentResponse struct {
	RequestID       string                            `json:"request_id"`
	Client          oauthConsentClientResponse        `json:"client"`
	Resource        string                            `json:"resource"`
	ResourceKind    string                            `json:"resource_kind"`
	ConnectionAlias *string                           `json:"connection_alias"`
	RequestedScopes []string                          `json:"requested_scopes"`
	ExpiresAt       string                            `json:"expires_at"`
	CSRFToken       string                            `json:"csrf_token"`
	SSOUnavailable  bool                              `json:"sso_unavailable,omitempty"`
	SSOProviders    []oauthConsentSSOProviderResponse `json:"sso_providers"`
}

func (h *oauthASHandler) loadConsent(c *echo.Context) error {
	request, err := h.consentBinding(c)
	if err != nil {
		return err
	}
	view, err := h.service.LoadConsent(c.Request().Context(), request.requestID, request.binding)
	if err != nil {
		return h.consentFailure(c, request, "", err)
	}
	if view == nil {
		return h.consentFailure(c, request, "", errors.New("oauth consent view is missing"))
	}
	httpmw.AddAuthenticationSecrets(c, view.CSRFToken)
	providers := []oauthConsentSSOProviderResponse{}
	var ssoUnavailable bool
	if h.browser != nil {
		ctx := c.Request().Context()
		enabled, err := h.browser.ListOAuthSSOProviders(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return h.consentFailure(c, request, "", ctx.Err())
			}
			// The browser may still approve with an independently verified team key.
			ssoUnavailable = true
			enabled = nil
			h.warn(c, "oauth consent SSO options unavailable",
				httpcontract.String("stage", "oauth_consent_auth"),
				httpcontract.String("reason_code", "provider_list_unavailable"),
				httpcontract.String("auth_request_id", accessservice.HashSSOToken(request.requestID)))
		}
		for _, provider := range enabled {
			if provider == nil {
				continue
			}
			providers = append(providers, oauthConsentSSOProviderResponse{ID: provider.ID.String(), Name: provider.Name})
		}
	}
	body := oauthConsentResponse{
		RequestID: view.RequestID,
		Client: oauthConsentClientResponse{
			ClientID:         view.Client.ClientID,
			ClientName:       view.Client.ClientName,
			RegistrationKind: view.Client.RegistrationKind,
			RedirectURI:      view.Client.RedirectURI,
		},
		Resource:        view.Resource,
		ResourceKind:    string(view.ResourceKind),
		RequestedScopes: nonNilStrings(view.RequestedScopes),
		ExpiresAt:       view.ExpiresAt.UTC().Format(time.RFC3339),
		CSRFToken:       view.CSRFToken,
		SSOProviders:    providers,
		SSOUnavailable:  ssoUnavailable,
	}
	if view.ConnectionAlias != "" {
		alias := view.ConnectionAlias
		body.ConnectionAlias = &alias
	}
	return response.SuccessOK(c, body)
}

type oauthConsentSSOTeamResponse struct {
	TeamID           string   `json:"team_id"`
	TeamName         string   `json:"team_name"`
	Role             string   `json:"role"`
	Scopes           []string `json:"scopes"`
	TeamSharedAccess string   `json:"team_shared_access"`
}

type oauthConsentSSOResponse struct {
	ProviderID  string                        `json:"provider_id"`
	DisplayName string                        `json:"display_name"`
	Email       string                        `json:"email"`
	Teams       []oauthConsentSSOTeamResponse `json:"teams"`
}

func (h *oauthASHandler) ssoConsent(c *echo.Context) error {
	request, err := h.consentBinding(c)
	if err != nil {
		return err
	}
	sessionToken, err := h.ssoSessionToken(c, request)
	if err != nil {
		return err
	}
	view, err := h.service.SSOConsentOptions(c.Request().Context(), request.requestID, request.binding, request.csrf, sessionToken)
	if err != nil {
		return h.consentFailure(c, request, accessservice.OAuthApprovalSSO, err)
	}
	if view == nil {
		return h.consentFailure(c, request, accessservice.OAuthApprovalSSO, errors.New("oauth sso consent view is missing"))
	}
	teams := make([]oauthConsentSSOTeamResponse, 0, len(view.Teams))
	for _, team := range view.Teams {
		teams = append(teams, oauthConsentSSOTeamResponse{
			TeamID:           team.TeamID.String(),
			TeamName:         team.TeamName,
			Role:             team.Role,
			Scopes:           nonNilStrings(team.Scopes),
			TeamSharedAccess: team.TeamSharedAccess,
		})
	}
	return response.SuccessOK(c, oauthConsentSSOResponse{
		ProviderID:  view.ProviderID.String(),
		DisplayName: view.DisplayName,
		Email:       view.Email,
		Teams:       teams,
	})
}

type oauthConsentPreviewKeyRequest struct {
	TeamKey string `json:"team_key"`
}

type oauthConsentPreviewKeyResponse struct {
	PreviewID        uuid.UUID `json:"preview_id"`
	Personal         bool      `json:"personal"`
	ReadOwnerNotes   bool      `json:"read_owner_notes"`
	TeamID           string    `json:"team_id"`
	TeamName         string    `json:"team_name"`
	CredentialName   string    `json:"credential_name"`
	Role             string    `json:"role"`
	Scopes           []string  `json:"scopes"`
	PrivateMemory    bool      `json:"private_memory"`
	TeamSharedAccess string    `json:"team_shared_access"`
}

func (h *oauthASHandler) previewKey(c *echo.Context) error {
	request, err := h.consentBinding(c)
	if err != nil {
		return err
	}
	var body oauthConsentPreviewKeyRequest
	if err := decodeOAuthConsentBody(c, &body); err != nil {
		return err
	}
	httpmw.AddAuthenticationSecrets(c, body.TeamKey)
	preview, err := h.service.PreviewTeamKey(c.Request().Context(), request.requestID, request.binding, request.csrf, body.TeamKey, c.RealIP())
	if err != nil {
		return h.consentFailure(c, request, accessservice.OAuthApprovalTeamKey, err)
	}
	if preview == nil {
		return h.consentFailure(c, request, accessservice.OAuthApprovalTeamKey, errors.New("oauth key preview is missing"))
	}
	return response.SuccessOK(c, oauthConsentPreviewKeyResponse{
		PreviewID: preview.PreviewID, Personal: preview.Personal, ReadOwnerNotes: preview.ReadOwnerNotes,
		TeamID:           preview.TeamID.String(),
		TeamName:         preview.TeamName,
		CredentialName:   preview.CredentialName,
		Role:             preview.Role,
		Scopes:           nonNilStrings(preview.Scopes),
		PrivateMemory:    preview.PrivateMemory,
		TeamSharedAccess: preview.TeamSharedAccess,
	})
}

type oauthConsentApproveRequest struct {
	PreviewID uuid.UUID `json:"preview_id"`
	Method    string    `json:"method"`
	TeamKey   string    `json:"team_key"`
	TeamID    string    `json:"team_id"`
}

type oauthConsentRedirectResponse struct {
	RedirectURL string `json:"redirect_url"`
}

func (h *oauthASHandler) approve(c *echo.Context) error {
	request, err := h.consentBinding(c)
	if err != nil {
		return err
	}
	var body oauthConsentApproveRequest
	if err := decodeOAuthConsentBody(c, &body); err != nil {
		return err
	}
	httpmw.AddAuthenticationSecrets(c, body.TeamKey)
	approval := accessservice.OAuthApproval{Method: body.Method}
	switch body.Method {
	case accessservice.OAuthApprovalTeamKey:
		if body.TeamID != "" {
			return httperr.New(httperr.VALIDATION_ERROR, "team_id is not accepted for team_key approval")
		}
		approval.TeamKey = body.TeamKey
		approval.PreviewID = body.PreviewID
	case accessservice.OAuthApprovalSSO:
		if body.TeamKey != "" || body.PreviewID != uuid.Nil {
			return httperr.New(httperr.VALIDATION_ERROR, "team_key is not accepted for sso approval")
		}
		teamID, err := uuid.Parse(strings.TrimSpace(body.TeamID))
		if err != nil || teamID == uuid.Nil {
			return httperr.New(httperr.INVALID_UUID, "invalid team ID format")
		}
		sessionToken, err := h.ssoSessionToken(c, request)
		if err != nil {
			return err
		}
		approval.SSOSessionToken = sessionToken
		approval.SSOCSRFToken = c.Request().Header.Get(accessservice.SSOCSRFHeaderName)
		approval.TeamID = &teamID
		httpmw.AddAuthenticationSecrets(c, approval.SSOCSRFToken)
	default:
		return httperr.New(httperr.VALIDATION_ERROR, "method must be team_key or sso")
	}
	redirectURL, err := h.service.Approve(c.Request().Context(), request.requestID, request.binding, request.csrf, approval, c.RealIP())
	if err != nil {
		return h.consentFailure(c, request, body.Method, err)
	}
	registerOAuthRedirectSecrets(c, redirectURL)
	httpcontract.LogInfoContext(c.Request().Context(), h.logger, "oauth consent approved",
		httpcontract.String("stage", "oauth_consent_approve"),
		httpcontract.String("auth_request_id", accessservice.HashSSOToken(request.requestID)),
		httpcontract.String("auth_method", body.Method))
	return response.SuccessOK(c, oauthConsentRedirectResponse{RedirectURL: redirectURL})
}

func (h *oauthASHandler) deny(c *echo.Context) error {
	request, err := h.consentBinding(c)
	if err != nil {
		return err
	}
	redirectURL, err := h.service.Deny(c.Request().Context(), request.requestID, request.binding, request.csrf)
	if err != nil {
		return h.consentFailure(c, request, "", err)
	}
	registerOAuthRedirectSecrets(c, redirectURL)
	httpcontract.LogInfoContext(c.Request().Context(), h.logger, "oauth consent denied",
		httpcontract.String("stage", "oauth_consent_deny"),
		httpcontract.String("auth_request_id", accessservice.HashSSOToken(request.requestID)))
	return response.SuccessOK(c, oauthConsentRedirectResponse{RedirectURL: redirectURL})
}

// registerOAuthRedirectSecrets protects the client redirect, which carries a
// single-use authorization code after approval.
func registerOAuthRedirectSecrets(c *echo.Context, redirectURL string) {
	secrets := []string{redirectURL}
	if parsed, err := url.Parse(redirectURL); err == nil {
		secrets = append(secrets, parsed.Query()["code"]...)
	}
	httpmw.AddAuthenticationSecrets(c, secrets...)
}

func (h *oauthASHandler) ssoSessionToken(c *echo.Context, request oauthConsentBinding) (string, error) {
	cookie, err := c.Request().Cookie(accessservice.NewUserPortalCookiePolicy(h.basePath).SSOSessionName)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		h.consentWarn(c, request, accessservice.OAuthApprovalSSO, "sso_session_invalid")
		return "", httperr.New(httperr.AUTH_MISSING, "sso sign-in required")
	}
	httpmw.AddAuthenticationSecrets(c, cookie.Value)
	return cookie.Value, nil
}

// decodeOAuthConsentBody strictly decodes a bounded JSON body. The body
// wrapper is preserved first so a later auth-failure capture can include it.
func decodeOAuthConsentBody(c *echo.Context, destination any) error {
	httpmw.PreserveAuthFailureBody(c)
	if err := jsonstrict.Decode(c.Request().Body, destination, oauthConsentBodyMaxBytes); err != nil {
		return httperr.New(httperr.VALIDATION_ERROR, "malformed JSON body")
	}
	return nil
}

// consentFailure maps service errors to the consent httperr contract. The
// service already logs each consent rejection once under
// stage=oauth_consent_auth with its specific reason_code, so mapped errors are
// not logged again here; only failures the service did not report are.
func (h *oauthASHandler) consentFailure(c *echo.Context, request oauthConsentBinding, authMethod string, err error) error {
	switch {
	case errors.Is(err, accessservice.ErrOAuthASInactive):
		return httperr.New(httperr.NOT_FOUND, "oauth authorization server is not active")
	case errors.Is(err, accessservice.ErrOAuthASUnavailable):
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "oauth authorization server unavailable")
	case errors.Is(err, accessservice.ErrOAuthRequestInvalid):
		return oauthRequestInvalid()
	case errors.Is(err, accessservice.ErrOAuthCSRFInvalid):
		return httperr.New(httperr.FORBIDDEN, "invalid oauth consent csrf token")
	case errors.Is(err, accessservice.ErrSSOCSRFInvalid):
		return httperr.New(httperr.FORBIDDEN, "invalid sso csrf token")
	case errors.Is(err, accessservice.ErrOAuthKeyInvalid):
		h.recordConsentKeyFailure(c)
		return httperr.New(httperr.AUTH_INVALID, "invalid team key")
	case errors.Is(err, accessservice.ErrOAuthSSOSessionRequired), errors.Is(err, accessservice.ErrSSOSessionInvalid):
		return httperr.New(httperr.AUTH_MISSING, "sso sign-in required")
	case errors.Is(err, accessservice.ErrOAuthConsentDenied),
		errors.Is(err, accessservice.ErrSSOAccessDenied),
		errors.Is(err, accessservice.ErrSSOProviderDisabled),
		errors.Is(err, accessservice.ErrSSOEntitlementRefreshStale):
		return httperr.New(httperr.FORBIDDEN, oauthConsentDeniedMessage)
	case errors.Is(err, accessservice.ErrOAuthRateLimited):
		return httperr.New(httperr.RATE_LIMITED, "rate limit exceeded")
	default:
		attrs := []httpcontract.LogAttr{
			httpcontract.String("stage", "oauth_consent_auth"),
			httpcontract.String("route", c.Path()),
			httpcontract.String("auth_request_id", accessservice.HashSSOToken(request.requestID)),
			httpcontract.String("reason_code", "internal_error"),
		}
		if authMethod != "" {
			attrs = append(attrs, httpcontract.String("auth_method", authMethod))
		}
		httpcontract.LogErrorContext(c.Request().Context(), h.logger, "oauth consent request failed", errors.New(tools.SanitizeError(err)), attrs...)
		return httperr.New(httperr.INTERNAL_ERROR, "oauth consent failed")
	}
}

// recordConsentKeyFailure counts an invalid team_key toward automatic IP bans
// through the shared security path. The capture registers every presented
// secret, including the JSON team_key, before persistence.
func (h *oauthASHandler) recordConsentKeyFailure(c *echo.Context) {
	if h.security == nil {
		return
	}
	captured := httpmw.CaptureAuthFailureRequest(c, "invalid oauth consent team key")
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request().Context()), 5*time.Second)
	defer cancel()
	if _, err := h.security.RecordAuthFailure(ctx, c.RealIP(), "oauth", "OAUTH_CONSENT_KEY_INVALID", captured); err != nil {
		httpcontract.LogErrorContext(c.Request().Context(), h.logger, "oauth consent auth failure record failed", errors.New(tools.SanitizeError(err)),
			httpcontract.String("stage", "oauth_consent_auth"))
	}
}

func (h *oauthASHandler) consentWarn(c *echo.Context, request oauthConsentBinding, authMethod, reasonCode string) {
	attrs := []httpcontract.LogAttr{
		httpcontract.String("stage", "oauth_consent_auth"),
		httpcontract.String("route", c.Path()),
		httpcontract.String("reason_code", reasonCode),
	}
	if authMethod != "" {
		attrs = append(attrs, httpcontract.String("auth_method", authMethod))
	}
	if request.requestID != "" {
		attrs = append(attrs, httpcontract.String("auth_request_id", accessservice.HashSSOToken(request.requestID)))
	}
	h.warn(c, "oauth consent request rejected", attrs...)
}
