package http

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	nethttp "net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/markhuangai/dense-mem/internal/domain"
	httpcontract "github.com/markhuangai/dense-mem/internal/http/contract"
	"github.com/markhuangai/dense-mem/internal/http/dto"
	"github.com/markhuangai/dense-mem/internal/http/handler"
	httpmw "github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/httperr"
	operations "github.com/markhuangai/dense-mem/internal/operations"
	"github.com/markhuangai/dense-mem/internal/recall"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	settings "github.com/markhuangai/dense-mem/internal/settings"
	topics "github.com/markhuangai/dense-mem/internal/topics"
)

// UserPortalDeps holds the dependencies for the user portal.
type UserPortalDeps struct {
	UserPortalBasePath       string
	TopicManagement          *topics.ManagementService
	CredentialRepo           accessservice.CredentialStore
	TeamSvc                  handler.TeamServiceInterface
	CredentialSvc            handler.CredentialServiceInterface
	RateLimitSvc             accessservice.RateLimitServiceInterface
	UsageMetrics             operations.UsageMetricsRecorder
	RecallSvc                recall.RecallService
	AuditSvc                 accessservice.AuditService
	SecuritySvc              httpmw.SecurityBanService
	SSOService               *accessservice.SSOService
	PortalSession            accessservice.UserPortalSessionManager
	Onboarding               *accessservice.OnboardingService
	AppConfig                settings.AppConfigService
	PrivateMemory            PrivateMemoryServiceInterface
	Config                   httpcontract.ConfigProvider
	CredentialVerifier       httpcontract.CredentialVerifier
	CredentialLookupPrefixes httpcontract.CredentialLookupPrefixes
	LastUsedRecorder         httpmw.LastUsedRecorder
	// OAuthGrants lists and revokes the caller's own built-in OAuth grants.
	// The /ui authenticator never receives a built-in OAuth bearer
	// authenticator, so dmoa_ tokens cannot reach /ui/api.
	OAuthGrants     UserPortalOAuthGrantService
	UserStaticDir   string
	ExtraMiddleware []echo.MiddlewareFunc
}

// UserPortalOAuthGrantService is the owner-scoped grant subset of
// accessservice.OAuthAuthorizationServer.
type UserPortalOAuthGrantService interface {
	ListOwnedGrants(ctx context.Context, filter domain.OAuthGrantOwnerFilter) ([]*domain.OAuthGrant, error)
	RevokeOwnedGrant(ctx context.Context, filter domain.OAuthGrantOwnerFilter, grantID uuid.UUID, actor accessservice.OAuthAuditActor) error
}

type userPortalHandler struct {
	basePath    string
	teams       handler.TeamServiceInterface
	credentials handler.CredentialServiceInterface
	recall      *handler.RecallHandler

	audit         *handler.AuditHandler
	sso           *accessservice.SSOService
	portal        accessservice.UserPortalSessionManager
	appConfig     settings.AppConfigService
	privateMemory PrivateMemoryServiceInterface
	oauthGrants   UserPortalOAuthGrantService
}

type userPortalSSOCredentialService interface {
	ListSSOOwnedCredentials(ctx context.Context, teamID, identityID uuid.UUID) ([]*domain.Credential, error)
	GetSSOOwnedCredentialByID(ctx context.Context, teamID, identityID, credentialID uuid.UUID) (*domain.Credential, error)
	RotateSSOOwnedCredential(ctx context.Context, teamID, identityID, credentialID uuid.UUID, req accessservice.CreateCredentialRequest, actorCredentialID *string, actorRole, clientIP, correlationID string) (*domain.Credential, string, error)
}

type userPortalSessionResponse struct {
	MemoryAccess        domain.MemoryAccess            `json:"memory_access"`
	Team                userPortalTeamResponse         `json:"team"`
	Membership          userPortalMembershipResponse   `json:"membership"`
	Credential          *userPortalCredentialResponse  `json:"credential"`
	Teams               []userPortalTeamOptionResponse `json:"teams"`
	PersonalCredentials []userPortalCredentialResponse `json:"personal_credentials"`
	PublicBaseURL       string                         `json:"public_base_url"`
}

type userPortalTeamOptionResponse struct {
	Team       userPortalTeamResponse       `json:"team"`
	Membership userPortalMembershipResponse `json:"membership"`
}

type userPortalTeamResponse struct {
	ID          uuid.UUID      `json:"id"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Config      map[string]any `json:"config"`

	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
}

type userPortalMembershipResponse struct {
	MembershipID uuid.UUID `json:"membership_id"`
	TeamID       uuid.UUID `json:"team_id"`
	Name         string    `json:"name"`
	Grants       []string  `json:"grants"`
	Role         string    `json:"role"`
}

type userPortalCredentialResponse struct {
	Class          domain.CredentialClass `json:"management"`
	ReadOwnerNotes bool                   `json:"read_owner_notes"`
	ReadRevision   int64                  `json:"read_revision"`
	ID             uuid.UUID              `json:"id"`
	TeamID         uuid.UUID              `json:"team_id"`
	Name           string                 `json:"name"`
	KeySuffix      string                 `json:"key_suffix"`
	Scopes         []string               `json:"scopes"`
	Role           string                 `json:"role"`
	RateLimit      int                    `json:"rate_limit"`
	LastUsedAt     *string                `json:"last_used_at"`
	ExpiresAt      *string                `json:"expires_at"`
	CreatedAt      string                 `json:"created_at"`
	MemoryAccess   domain.MemoryAccess    `json:"memory_access"`
}

type userPortalRotateResponse struct {
	APIKey     string                       `json:"api_key"`
	Credential userPortalCredentialResponse `json:"credential"`
}

type userPortalSSOProviderResponse struct {
	ID   uuid.UUID `json:"id"`
	Name string    `json:"name"`
	Kind string    `json:"kind"`
}

type userPortalSwitchSSOTeamRequest struct {
	TeamID string `json:"team_id"`
}

const (
	personalCreateBody  = "personal_credential_create"
	personalReadingBody = "personal_credential_reading"
)

type personalReadingRequest struct {
	ExpectedTeam   uuid.UUID `json:"expected_team_id" validate:"required"`
	ReadRevision   int64     `json:"read_revision" validate:"gte=1"`
	ReadOwnerNotes *bool     `json:"read_owner_notes" validate:"required"`
}

func (h *userPortalHandler) changePersonalReading(c *echo.Context) error {
	info, _, err := h.ssoRequestSession(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	body := httpmw.MustGetValidatedBody[personalReadingRequest](ctx, personalReadingBody)
	if body.ExpectedTeam != info.Selected.Team.ID {
		return httperr.New(httperr.CONFLICT, "selected team changed")
	}
	id, err := userPortalCredentialParam(c)
	if err != nil {
		return err
	}
	manager, ok := h.credentials.(interface {
		SetOwnerReading(context.Context, uuid.UUID, uuid.UUID, int64, bool, string, string) (*domain.Credential, error)
	})
	if !ok {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "credential service unavailable")
	}
	key, err := manager.SetOwnerReading(ctx, info.Selected.Team.ID, id, body.ReadRevision, *body.ReadOwnerNotes, c.RealIP(), httpmw.GetCorrelationID(ctx))
	if err != nil {
		return err
	}
	return c.JSON(nethttp.StatusOK, map[string]any{"data": toUserPortalCredential(key)})
}

type userPortalCreateSSOCredentialRequest struct {
	ReadOwnerNotes     bool            `json:"read_owner_notes"`
	ExpectedMembership *uuid.UUID      `json:"expected_membership_id,omitempty"`
	ExpectedTeam       *uuid.UUID      `json:"expected_team_id,omitempty"`
	Name               string          `json:"name"`
	Scopes             []string        `json:"scopes"`
	RateLimit          int             `json:"rate_limit"`
	ExpiresAt          *string         `json:"expires_at"`
	MemoryBinding      json.RawMessage `json:"memory_binding"`
}

func (h *userPortalHandler) session(c *echo.Context) error {
	session, err := h.currentSession(c)
	if err != nil {
		return err
	}
	return c.JSON(nethttp.StatusOK, map[string]any{"data": session})
}

func userPortalOptionalIntQuery(c *echo.Context, name string) (int, error) {
	raw := strings.TrimSpace(c.QueryParam(name))
	if raw == "" {
		return 0, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 {
		return 0, httperr.New(httperr.VALIDATION_ERROR, name+" must be a non-negative integer")
	}
	return value, nil
}

func (h *userPortalHandler) rotateCurrentCredential(c *echo.Context) error {
	if err := rejectEditableRotateBody(c); err != nil {
		return err
	}

	ctx := c.Request().Context()
	principal := httpmw.GetPrincipal(ctx)
	if principal == nil {
		return httperr.New(httperr.FORBIDDEN, "authentication required")
	}
	if principal.AuthMethod == "sso_session" {
		return httperr.New(httperr.FORBIDDEN, "sso sessions cannot rotate api keys")
	}

	teamID := principal.GetTeamID()
	credentialID := principal.GetCredentialID()
	if credentialID == nil || *credentialID == uuid.Nil {
		return httperr.New(httperr.FORBIDDEN, "api credential required")
	}
	current, err := h.credentials.GetByIDForTeam(ctx, teamID, *credentialID)
	if err != nil {
		return err
	}
	if current == nil {
		return httperr.New(httperr.NOT_FOUND, "credential not found")
	}

	actorCredentialID := credentialID.String()
	rotated, rawKey, err := h.credentials.RotateForTeam(ctx, teamID, *credentialID, accessservice.CreateCredentialRequest{
		Name:      current.GetName(),
		RateLimit: current.RateLimit,
		ExpiresAt: current.ExpiresAt,
	}, &actorCredentialID, principal.Role, c.RealIP(), httpmw.GetCorrelationID(ctx))
	if err != nil {
		return err
	}

	secure := h.portalCookieSecure(ctx)
	clearUserPortalCookie(c, h.cookies().SessionName, true, secure, h.cookies().SessionPath)
	clearUserPortalCookie(c, h.cookies().CSRFName, false, secure, h.cookies().SessionPath)
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(nethttp.StatusOK, map[string]any{"data": userPortalRotateResponse{
		APIKey:     rawKey,
		Credential: toUserPortalCredential(rotated),
	}})
}

func (h *userPortalHandler) currentSession(c *echo.Context) (userPortalSessionResponse, error) {
	ctx := c.Request().Context()
	principal := httpmw.GetPrincipal(ctx)
	if principal == nil {
		return userPortalSessionResponse{}, httperr.New(httperr.AUTH_MISSING, "authentication required")
	}
	if principal.AuthMethod == "sso_session" {
		return h.currentSSOSession(c)
	}

	if h.teams == nil {
		return userPortalSessionResponse{}, httperr.New(httperr.SERVICE_UNAVAILABLE, "team service unavailable")
	}
	if h.credentials == nil {
		return userPortalSessionResponse{}, httperr.New(httperr.SERVICE_UNAVAILABLE, "credential service unavailable")
	}

	teamID := principal.GetTeamID()
	credentialID := principal.GetCredentialID()
	if credentialID == nil || *credentialID == uuid.Nil {
		return userPortalSessionResponse{}, httperr.New(httperr.AUTH_INVALID, "api credential required")
	}
	team, err := h.teams.Get(ctx, teamID)
	if err != nil {
		return userPortalSessionResponse{}, err
	}
	if team == nil {
		return userPortalSessionResponse{}, httperr.New(httperr.NOT_FOUND, "team not found")
	}
	credential, err := h.credentials.GetByIDForTeam(ctx, teamID, *credentialID)
	if err != nil {
		return userPortalSessionResponse{}, err
	}
	if credential == nil {
		return userPortalSessionResponse{}, httperr.New(httperr.NOT_FOUND, "credential not found")
	}

	teamResponse, err := h.toUserPortalTeam(ctx, team)
	if err != nil {
		return userPortalSessionResponse{}, err
	}
	credentialResponse := toUserPortalCredential(credential)
	publicBaseURL, err := h.publicBaseURL(ctx)
	if err != nil {
		return userPortalSessionResponse{}, err
	}
	return userPortalSessionResponse{
		MemoryAccess:        domain.MemoryCapabilities(principal.Grants, principal.AllowedSpaces),
		Team:                teamResponse,
		Membership:          userPortalMembershipFromPrincipal(principal),
		Credential:          &credentialResponse,
		Teams:               []userPortalTeamOptionResponse{},
		PersonalCredentials: []userPortalCredentialResponse{},
		PublicBaseURL:       publicBaseURL,
	}, nil
}

func (h *userPortalHandler) currentSSOSession(c *echo.Context) (userPortalSessionResponse, error) {
	if h.sso == nil {
		return userPortalSessionResponse{}, httperr.New(httperr.AUTH_MISSING, "authentication required")
	}
	ctx := c.Request().Context()
	token, err := ssoSessionTokenFromRequest(c, h.cookies().SSOSessionName)
	if err != nil {
		return userPortalSessionResponse{}, err
	}
	info, err := h.sso.CurrentSession(ctx, token)
	if err != nil {
		return userPortalSessionResponse{}, userPortalSSOError(err)
	}
	teams := make([]userPortalTeamOptionResponse, 0, len(info.Teams))
	for _, team := range info.Teams {
		option, err := h.toUserPortalTeamOption(ctx, team)
		if err != nil {
			return userPortalSessionResponse{}, err
		}
		teams = append(teams, option)
	}
	selected, err := h.toUserPortalTeamOption(ctx, info.Selected)
	if err != nil {
		return userPortalSessionResponse{}, err
	}
	publicBaseURL, err := h.publicBaseURL(ctx)
	if err != nil {
		return userPortalSessionResponse{}, err
	}
	response := userPortalSessionResponse{
		MemoryAccess:        domain.MemoryCapabilities(info.Selected.Membership.Grants, info.Selected.Membership.MemorySpaces()),
		Team:                selected.Team,
		Membership:          selected.Membership,
		Credential:          nil,
		Teams:               teams,
		PersonalCredentials: []userPortalCredentialResponse{},
		PublicBaseURL:       publicBaseURL,
	}
	if h.credentials != nil {
		personalCredentials, err := h.ssoOwnedCredentials(ctx, info.Selected.Team.ID, info.Identity.ID)
		if err != nil {
			return userPortalSessionResponse{}, err
		}
		for _, personalCredential := range personalCredentials {
			response.PersonalCredentials = append(response.PersonalCredentials, toUserPortalCredential(personalCredential))
		}
	}
	return response, nil
}

func (h *userPortalHandler) publicBaseURL(ctx context.Context) (string, error) {
	if h.appConfig == nil {
		return "", nil
	}
	runtime, err := h.appConfig.SSORuntimeConfig(ctx)
	if err != nil {
		return "", err
	}
	return runtime.PublicBaseURL, nil
}

func (h *userPortalHandler) ssoProviders(c *echo.Context) error {
	if h.sso == nil {
		return c.JSON(nethttp.StatusOK, map[string]any{"data": []userPortalSSOProviderResponse{}})
	}
	providers, err := h.sso.ListEnabledProviders(c.Request().Context())
	if err != nil {
		return err
	}
	items := make([]userPortalSSOProviderResponse, 0, len(providers))
	for _, provider := range providers {
		items = append(items, userPortalSSOProviderResponse{
			ID:   provider.ID,
			Name: provider.Name,
			Kind: string(provider.Kind),
		})
	}
	return c.JSON(nethttp.StatusOK, map[string]any{"data": items})
}

func (h *userPortalHandler) startSSO(c *echo.Context) error {
	if h.sso == nil {
		return httperr.New(httperr.NOT_FOUND, "sso is not configured")
	}
	providerID, err := uuid.Parse(c.Param("providerId"))
	if err != nil {
		return httperr.New(httperr.INVALID_UUID, "invalid sso provider ID format")
	}
	callbackURL, err := h.ssoCallbackURL(c.Request().Context())
	if err != nil {
		return err
	}
	start, err := h.sso.BeginLogin(c.Request().Context(), providerID, callbackURL, c.QueryParam("redirect"))
	if err != nil {
		return userPortalSSOError(err)
	}
	return c.Redirect(nethttp.StatusFound, start.AuthURL)
}

func (h *userPortalHandler) completeSSO(c *echo.Context) error {
	if h.sso == nil {
		return httperr.New(httperr.NOT_FOUND, "sso is not configured")
	}
	if errText := strings.TrimSpace(c.QueryParam("error")); errText != "" {
		return httperr.New(httperr.AUTH_INVALID, "sso login failed")
	}
	callbackURL, err := h.ssoCallbackURL(c.Request().Context())
	if err != nil {
		return err
	}
	result, err := h.sso.CompleteLogin(c.Request().Context(), c.QueryParam("state"), c.QueryParam("code"), callbackURL)
	if err != nil {
		return userPortalSSOCallbackError(c, err)
	}
	cookieSecure := h.sso.CookieSecure(c.Request().Context())
	setSSOCookie(c, h.cookies().SSOSessionName, result.SessionToken, true, result.Session.ExpiresAt, cookieSecure, h.cookies().SSOPath)
	setSSOCookie(c, h.cookies().SSOCSRFName, result.CSRFToken, false, result.Session.ExpiresAt, cookieSecure, h.cookies().SSOPath)
	clearUserPortalCookie(c, h.cookies().SessionName, true, cookieSecure, h.cookies().SessionPath)
	clearUserPortalCookie(c, h.cookies().CSRFName, false, cookieSecure, h.cookies().SessionPath)
	return c.Redirect(nethttp.StatusFound, result.RedirectPath)
}

func (h *userPortalHandler) logoutSSO(c *echo.Context) error {
	if cookie, err := c.Request().Cookie(h.cookies().SSOSessionName); err == nil && strings.TrimSpace(cookie.Value) != "" {
		if err := validateSSOLogoutCSRF(c, h.cookies().SSOCSRFName); err != nil {
			return err
		}
		if h.sso != nil {
			_ = h.sso.Logout(c.Request().Context(), cookie.Value)
		}
	}
	clearSSOCookie(c, h.cookies().SSOSessionName, h.portalCookieSecure(c.Request().Context()), h.cookies().SSOPath)
	clearSSOCookie(c, h.cookies().SSOCSRFName, h.portalCookieSecure(c.Request().Context()), h.cookies().SSOPath)
	return c.JSON(nethttp.StatusOK, map[string]any{"data": map[string]string{"status": "signed_out"}})
}

func (h *userPortalHandler) switchSSOTeam(c *echo.Context) error {
	if h.sso == nil {
		return httperr.New(httperr.NOT_FOUND, "sso is not configured")
	}
	principal := httpmw.GetPrincipal(c.Request().Context())
	if principal == nil {
		return httperr.New(httperr.FORBIDDEN, "authentication required")
	}
	if principal.AuthMethod != "sso_session" {
		return httperr.New(httperr.FORBIDDEN, "sso session required")
	}
	token, err := ssoSessionTokenFromRequest(c, h.cookies().SSOSessionName)
	if err != nil {
		return err
	}
	var body userPortalSwitchSSOTeamRequest
	if err := c.Bind(&body); err != nil {
		return httperr.New(httperr.VALIDATION_ERROR, "malformed JSON body")
	}
	teamID, err := uuid.Parse(strings.TrimSpace(body.TeamID))
	if err != nil {
		return httperr.New(httperr.INVALID_UUID, "invalid team ID format")
	}
	if _, err := h.sso.SwitchSessionTeam(c.Request().Context(), token, teamID); err != nil {
		return userPortalSSOError(err)
	}
	session, err := h.currentSSOSession(c)
	if err != nil {
		return err
	}
	return c.JSON(nethttp.StatusOK, map[string]any{"data": session})
}

func (h *userPortalHandler) createSSOCredential(c *echo.Context) error {
	info, principal, err := h.ssoRequestSession(c)
	if err != nil {
		return err
	}
	if h.credentials == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "credential service unavailable")
	}
	body := httpmw.MustGetValidatedBody[userPortalCreateSSOCredentialRequest](c.Request().Context(), personalCreateBody)
	if body.ExpectedTeam != nil && *body.ExpectedTeam != info.Selected.Team.ID || body.ExpectedMembership != nil && *body.ExpectedMembership != info.Selected.Membership.ID {
		return httperr.New(httperr.FORBIDDEN, "selected team changed, reload My credentials")
	}
	req, err := userPortalSSOCreateCredentialRequest(*body, info.Identity, info.Selected.Membership.Grants)
	if err != nil {
		return err
	}
	if strings.TrimSpace(body.Name) == "" {
		existing, err := h.ssoOwnedCredentials(c.Request().Context(), info.Selected.Team.ID, info.Identity.ID)
		if err != nil {
			return err
		}
		req.Name = nextSSOOwnedCredentialName(req.Name, existing)
	}
	req.OwnerIdentityID = &info.Identity.ID
	req.OwnerMembershipID = info.Selected.Membership.ID
	req.ReadOwnerNotes = body.ReadOwnerNotes

	credential, rawKey, err := h.credentials.CreateCredential(
		c.Request().Context(),
		info.Selected.Team.ID,
		req,
		userPortalPrincipalCredentialID(principal),
		principal.Role,
		c.RealIP(),
		httpmw.GetCorrelationID(c.Request().Context()),
	)
	if err != nil {
		return err
	}
	return c.JSON(nethttp.StatusCreated, map[string]any{"data": userPortalRotateResponse{
		APIKey:     rawKey,
		Credential: toUserPortalCredential(credential),
	}})
}

func (h *userPortalHandler) listSSOCredentials(c *echo.Context) error {
	info, _, err := h.ssoRequestSession(c)
	if err != nil {
		return err
	}
	if h.credentials == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "credential service unavailable")
	}
	credentials, err := h.ssoOwnedCredentials(c.Request().Context(), info.Selected.Team.ID, info.Identity.ID)
	if err != nil {
		return err
	}
	items := make([]userPortalCredentialResponse, 0, len(credentials))
	for _, credential := range credentials {
		items = append(items, toUserPortalCredential(credential))
	}
	return c.JSON(nethttp.StatusOK, map[string]any{"data": items})
}

func (h *userPortalHandler) getSSOCredential(c *echo.Context) error {
	_, _, credential, err := h.ssoOwnedCredentialByID(c)
	if err != nil {
		return err
	}
	return c.JSON(nethttp.StatusOK, map[string]any{"data": toUserPortalCredential(credential)})
}

func (h *userPortalHandler) rotateSSOCredential(c *echo.Context) error {
	if err := rejectEditableRotateBody(c); err != nil {
		return err
	}
	info, principal, err := h.ssoRequestSession(c)
	if err != nil {
		return err
	}
	credentialService, ok := h.credentials.(userPortalSSOCredentialService)
	if !ok {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "credential service unavailable")
	}
	credentialID, err := userPortalCredentialParam(c)
	if err != nil {
		return err
	}
	personalCredential, err := credentialService.GetSSOOwnedCredentialByID(c.Request().Context(), info.Selected.Team.ID, info.Identity.ID, credentialID)
	if err != nil {
		return err
	}
	if personalCredential == nil {
		return httperr.New(httperr.NOT_FOUND, "sso-owned credential not found")
	}
	if !userPortalHasGrant(personalCredential.Scopes, accessservice.CredentialScopeRead) ||
		!userPortalHasGrant(info.Selected.Membership.Grants, accessservice.CredentialScopeRead) {
		return httperr.New(httperr.FORBIDDEN, "sso-owned credential cannot be rotated")
	}

	rotateRequest := accessservice.CreateCredentialRequest{
		Name:      personalCredential.GetName(),
		RateLimit: personalCredential.RateLimit,
		ExpiresAt: personalCredential.ExpiresAt,
	}
	rotated, rawKey, err := credentialService.RotateSSOOwnedCredential(
		c.Request().Context(), info.Selected.Team.ID, info.Identity.ID, personalCredential.ID,
		rotateRequest, userPortalPrincipalCredentialID(principal), principal.Role, c.RealIP(), httpmw.GetCorrelationID(c.Request().Context()),
	)
	if err != nil {
		return err
	}
	return c.JSON(nethttp.StatusOK, map[string]any{"data": userPortalRotateResponse{
		APIKey:     rawKey,
		Credential: toUserPortalCredential(rotated),
	}})
}

func (h *userPortalHandler) ssoRequestSession(c *echo.Context) (*accessservice.SSOSessionInfo, *httpmw.Principal, error) {
	if h.sso == nil {
		return nil, nil, httperr.New(httperr.NOT_FOUND, "sso is not configured")
	}
	principal := httpmw.GetPrincipal(c.Request().Context())
	if principal == nil {
		return nil, nil, httperr.New(httperr.FORBIDDEN, "authentication required")
	}
	if principal.AuthMethod != "sso_session" {
		return nil, nil, httperr.New(httperr.FORBIDDEN, "sso session required")
	}
	token, err := ssoSessionTokenFromRequest(c, h.cookies().SSOSessionName)
	if err != nil {
		return nil, nil, err
	}
	info, err := h.sso.CurrentSession(c.Request().Context(), token)
	if err != nil {
		return nil, nil, userPortalSSOError(err)
	}
	if principal.TeamID != info.Selected.Team.ID || principal.IdentityID != info.Identity.ID ||
		principal.MembershipID != info.Selected.Membership.ID || principal.Role != info.Selected.Membership.Role {
		return nil, nil, httperr.New(httperr.FORBIDDEN, "selected team or membership changed")
	}
	return info, principal, nil
}

func (h *userPortalHandler) ssoOwnedCredentials(ctx context.Context, teamID, identityID uuid.UUID) ([]*domain.Credential, error) {
	credentialService, ok := h.credentials.(userPortalSSOCredentialService)
	if !ok {
		return nil, httperr.New(httperr.SERVICE_UNAVAILABLE, "credential service unavailable")
	}
	return credentialService.ListSSOOwnedCredentials(ctx, teamID, identityID)
}

func (h *userPortalHandler) ssoOwnedCredentialByID(c *echo.Context) (*accessservice.SSOSessionInfo, *httpmw.Principal, *domain.Credential, error) {
	info, principal, err := h.ssoRequestSession(c)
	if err != nil {
		return nil, nil, nil, err
	}
	credentialService, ok := h.credentials.(userPortalSSOCredentialService)
	if !ok {
		return nil, nil, nil, httperr.New(httperr.SERVICE_UNAVAILABLE, "credential service unavailable")
	}
	credentialID, err := userPortalCredentialParam(c)
	if err != nil {
		return nil, nil, nil, err
	}
	credential, err := credentialService.GetSSOOwnedCredentialByID(c.Request().Context(), info.Selected.Team.ID, info.Identity.ID, credentialID)
	if err != nil {
		return nil, nil, nil, err
	}
	if credential == nil {
		return nil, nil, nil, httperr.New(httperr.NOT_FOUND, "sso-owned credential not found")
	}
	return info, principal, credential, nil
}

func userPortalCredentialParam(c *echo.Context) (uuid.UUID, error) {
	credentialID, err := uuid.Parse(strings.TrimSpace(c.Param("credentialId")))
	if err != nil || credentialID == uuid.Nil {
		return uuid.Nil, httperr.New(httperr.INVALID_UUID, "invalid credential ID format")
	}
	return credentialID, nil
}

func userPortalSSOCreateCredentialRequest(body userPortalCreateSSOCredentialRequest, identity domain.SSOIdentity, maxGrants []string) (accessservice.CreateCredentialRequest, error) {
	if err := dto.RejectMemoryBinding(body.MemoryBinding); err != nil {
		return accessservice.CreateCredentialRequest{}, err
	}
	if !userPortalHasGrant(maxGrants, accessservice.CredentialScopeRead) {
		return accessservice.CreateCredentialRequest{}, httperr.New(httperr.FORBIDDEN, "sso access denied")
	}
	scopes := append([]string{}, body.Scopes...)
	if len(scopes) == 0 {
		scopes = []string{accessservice.CredentialScopeRead}
	}
	normalizedScopes, err := accessservice.NormalizeCredentialScopes(scopes)
	if err != nil {
		return accessservice.CreateCredentialRequest{}, err
	}
	for _, scope := range normalizedScopes {
		if scope != accessservice.CredentialScopeRead {
			return accessservice.CreateCredentialRequest{}, httperr.New(httperr.FORBIDDEN, "personal keys can only read team memory")
		}
	}
	if body.RateLimit <= 0 {
		return accessservice.CreateCredentialRequest{}, httperr.New(httperr.VALIDATION_ERROR, "rate_limit must be greater than zero")
	}
	var expiresAt *time.Time
	if body.ExpiresAt != nil && strings.TrimSpace(*body.ExpiresAt) != "" {
		parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(*body.ExpiresAt))
		if err != nil {
			return accessservice.CreateCredentialRequest{}, httperr.New(httperr.VALIDATION_ERROR, "expires_at must be an RFC3339 timestamp")
		}
		expiresAt = &parsed
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = ssoOwnedKeyDefaultName(identity)
	}
	return accessservice.CreateCredentialRequest{
		Name:      name,
		RateLimit: body.RateLimit,
		ExpiresAt: expiresAt,
		Scopes:    normalizedScopes,
		Role:      accessservice.CredentialRoleMember,
	}, nil
}

func ssoOwnedKeyDefaultName(identity domain.SSOIdentity) string {
	if email := strings.TrimSpace(identity.Email); email != "" {
		return "SSO " + email
	}
	if displayName := strings.TrimSpace(identity.DisplayName); displayName != "" {
		return "SSO " + displayName
	}
	subject := strings.TrimSpace(identity.Subject)
	if len(subject) > 12 {
		subject = subject[:12]
	}
	if subject != "" {
		return "SSO " + subject
	}
	return "SSO API key"
}

func nextSSOOwnedCredentialName(base string, existing []*domain.Credential) string {
	used := make(map[string]struct{}, len(existing))
	for _, credential := range existing {
		used[strings.ToLower(strings.TrimSpace(credential.GetName()))] = struct{}{}
	}
	if _, ok := used[strings.ToLower(base)]; !ok {
		return base
	}
	for suffix := 2; ; suffix++ {
		candidate := fmt.Sprintf("%s (%d)", base, suffix)
		if _, ok := used[strings.ToLower(candidate)]; !ok {
			return candidate
		}
	}
}

func validateSSOLogoutCSRF(c *echo.Context, names ...string) error {
	headerToken := strings.TrimSpace(c.Request().Header.Get(accessservice.SSOCSRFHeaderName))
	cookie, err := c.Request().Cookie(portalCookiePath(accessservice.SSOCSRFCookieName, names))
	if err != nil || headerToken == "" || strings.TrimSpace(cookie.Value) == "" {
		return httperr.New(httperr.FORBIDDEN, "invalid sso csrf token")
	}
	if subtle.ConstantTimeCompare([]byte(headerToken), []byte(cookie.Value)) != 1 {
		return httperr.New(httperr.FORBIDDEN, "invalid sso csrf token")
	}
	return nil
}

func rejectEditableRotateBody(c *echo.Context) error {
	if c.Request().Body == nil {
		return nil
	}
	body, err := io.ReadAll(c.Request().Body)
	if err != nil {
		return httperr.New(httperr.VALIDATION_ERROR, "malformed JSON body")
	}
	if strings.TrimSpace(string(body)) == "" {
		return nil
	}

	var fields map[string]any
	if err := json.Unmarshal(body, &fields); err != nil {
		return httperr.New(httperr.VALIDATION_ERROR, "malformed JSON body")
	}
	if len(fields) > 0 {
		return httperr.New(httperr.VALIDATION_ERROR, "rotate request does not accept editable fields")
	}
	return nil
}

func (h *userPortalHandler) toUserPortalTeam(ctx context.Context, team *domain.Team) (userPortalTeamResponse, error) {
	return userPortalTeamResponse{
		ID:          team.ID,
		Name:        team.Name,
		Description: team.Description,
		Config:      team.Config,
		CreatedAt:   team.CreatedAt.Format(time.RFC3339),
		UpdatedAt:   team.UpdatedAt.Format(time.RFC3339),
	}, nil
}

func userPortalMembershipFromPrincipal(principal *httpmw.Principal) userPortalMembershipResponse {
	role := principal.GetRole()
	if role == "" {
		role = accessservice.CredentialRoleMember
	}
	return userPortalMembershipResponse{
		MembershipID: principal.MembershipID, TeamID: principal.GetTeamID(),
		Name:   principal.GetOwnerName(),
		Grants: append([]string{}, principal.GetGrants()...),
		Role:   role,
	}
}

func toUserPortalMembership(membership domain.Membership) userPortalMembershipResponse {
	role := membership.Role
	if role == "" {
		role = accessservice.CredentialRoleMember
	}
	return userPortalMembershipResponse{
		MembershipID: membership.ID, TeamID: membership.TeamID,
		Name:   membership.Name,
		Grants: append([]string{}, membership.Grants...),
		Role:   role,
	}
}

func (h *userPortalHandler) toUserPortalTeamOption(ctx context.Context, item domain.SSOTeamMembership) (userPortalTeamOptionResponse, error) {
	team, err := h.toUserPortalTeam(ctx, &item.Team)
	if err != nil {
		return userPortalTeamOptionResponse{}, err
	}
	return userPortalTeamOptionResponse{
		Team:       team,
		Membership: toUserPortalMembership(item.Membership),
	}, nil
}

func userPortalHasGrant(grants []string, required string) bool {
	for _, grant := range grants {
		if grant == required {
			return true
		}
	}
	return false
}

func userPortalPrincipalCredentialID(principal *httpmw.Principal) *string {
	if principal == nil || principal.CredentialID == nil {
		return nil
	}
	credentialID := principal.CredentialID.String()
	return &credentialID
}

func userPortalPrincipalProfileID(principal *httpmw.Principal) *string {
	if principal == nil || principal.GetOwnerID() == uuid.Nil {
		return nil
	}
	profileID := principal.GetOwnerID().String()
	return &profileID
}

type userPortalOAuthGrantResponse struct {
	ID         string   `json:"id"`
	ClientID   string   `json:"client_id"`
	ClientName string   `json:"client_name"`
	Resource   string   `json:"resource"`
	Scopes     []string `json:"scopes"`
	AuthSource string   `json:"auth_source"`
	CreatedAt  string   `json:"created_at"`
	LastUsedAt *string  `json:"last_used_at"`
	ExpiresAt  string   `json:"expires_at"`
}

type userPortalOAuthGrantsResponse struct {
	Grants []userPortalOAuthGrantResponse `json:"grants"`
}

type userPortalOAuthRevokeResponse struct {
	ID      string `json:"id"`
	Revoked bool   `json:"revoked"`
}

// userPortalOAuthOwnerFilter derives the grant owner only from the
// authenticated principal: a team-key session owns grants minted from its
// credential, and an SSO session owns grants minted for its identity.
func userPortalOAuthOwnerFilter(principal *httpmw.Principal) (domain.OAuthGrantOwnerFilter, error) {
	if principal == nil || principal.TeamID == uuid.Nil {
		return domain.OAuthGrantOwnerFilter{}, httperr.New(httperr.AUTH_MISSING, "authentication required")
	}
	switch principal.AuthMethod {
	case "api_key", "credential_session":
		if principal.CredentialID == nil || *principal.CredentialID == uuid.Nil {
			return domain.OAuthGrantOwnerFilter{}, httperr.New(httperr.FORBIDDEN, "api credential required")
		}
		credentialID := *principal.CredentialID
		return domain.OAuthGrantOwnerFilter{TeamID: principal.TeamID, AuthSource: domain.OAuthAuthSourceTeamKey, CredentialID: &credentialID}, nil
	case "sso_session":
		if principal.IdentityID == uuid.Nil {
			return domain.OAuthGrantOwnerFilter{}, httperr.New(httperr.FORBIDDEN, "sso identity required")
		}
		identityID := principal.IdentityID
		return domain.OAuthGrantOwnerFilter{TeamID: principal.TeamID, AuthSource: domain.OAuthAuthSourceSSO, IdentityID: &identityID}, nil
	default:
		return domain.OAuthGrantOwnerFilter{}, httperr.New(httperr.FORBIDDEN, "oauth grants are unavailable for this sign-in")
	}
}

func (h *userPortalHandler) listOAuthGrants(c *echo.Context) error {
	filter, err := userPortalOAuthOwnerFilter(httpmw.GetPrincipal(c.Request().Context()))
	if err != nil {
		return err
	}
	grants, err := h.oauthGrants.ListOwnedGrants(c.Request().Context(), filter)
	if err != nil {
		return err
	}
	items := make([]userPortalOAuthGrantResponse, 0, len(grants))
	for _, grant := range grants {
		if grant == nil {
			continue
		}
		items = append(items, userPortalOAuthGrantResponse{
			ID:         grant.ID.String(),
			ClientID:   grant.ClientID,
			ClientName: grant.ClientName,
			Resource:   grant.Resource,
			Scopes:     nonNilStrings(grant.Scopes),
			AuthSource: grant.Subject.AuthSource,
			CreatedAt:  grant.CreatedAt.UTC().Format(time.RFC3339),
			LastUsedAt: controlTimePtr(grant.LastUsedAt),
			ExpiresAt:  grant.ExpiresAt.UTC().Format(time.RFC3339),
		})
	}
	return c.JSON(nethttp.StatusOK, map[string]any{"data": userPortalOAuthGrantsResponse{Grants: items}})
}

func (h *userPortalHandler) revokeOAuthGrant(c *echo.Context) error {
	principal := httpmw.GetPrincipal(c.Request().Context())
	filter, err := userPortalOAuthOwnerFilter(principal)
	if err != nil {
		return err
	}
	notFound := httperr.New(httperr.NOT_FOUND, "oauth grant not found")
	grantID, err := uuid.Parse(strings.TrimSpace(c.Param("grantId")))
	if err != nil || grantID == uuid.Nil {
		return notFound
	}
	err = h.oauthGrants.RevokeOwnedGrant(c.Request().Context(), filter, grantID, accessservice.OAuthAuditActor{
		TeamID:        principal.TeamID,
		CredentialID:  principal.CredentialID,
		Role:          principal.Role,
		ClientIP:      c.RealIP(),
		CorrelationID: httpmw.GetCorrelationID(c.Request().Context()),
	})
	if errors.Is(err, accessservice.ErrOAuthGrantNotFound) {
		return notFound
	}
	if err != nil {
		return err
	}
	return c.JSON(nethttp.StatusOK, map[string]any{"data": userPortalOAuthRevokeResponse{ID: grantID.String(), Revoked: true}})
}

func (h *userPortalHandler) ssoCallbackURL(ctx context.Context) (string, error) {
	if h.sso == nil {
		return "", httperr.New(httperr.SERVICE_UNAVAILABLE, "sso is not configured")
	}
	if err := h.sso.ValidateUserPortalSSO(ctx); err != nil {
		return "", userPortalSSOError(err)
	}
	baseURL, err := h.sso.PublicBaseURL(ctx)
	if err != nil {
		return "", userPortalSSOError(err)
	}
	if callback := userPortalSSOCallbackURL(baseURL); callback != "" {
		return callback, nil
	}
	return "", httperr.New(httperr.SERVICE_UNAVAILABLE, "sso public base url is not configured")
}

func (h *userPortalHandler) cookies() accessservice.UserPortalCookiePolicy {
	return accessservice.NewUserPortalCookiePolicy(h.basePath)
}
