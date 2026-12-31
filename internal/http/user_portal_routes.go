package http

import (
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/markhuangai/dense-mem/internal/http/dto"
	"github.com/markhuangai/dense-mem/internal/http/handler"
	httpmw "github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/httperr"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
)

// RegisterUserPortal registers the API-key user portal under /ui on the main API server.
func RegisterUserPortal(e *echo.Echo, deps UserPortalDeps) {
	portal := &userPortalHandler{
		basePath:      strings.TrimSuffix(deps.UserPortalBasePath, "/"),
		teams:         deps.TeamSvc,
		credentials:   deps.CredentialSvc,
		recall:        handler.NewRecallHandler(deps.RecallSvc),
		audit:         handler.NewAuditHandler(deps.AuditSvc),
		sso:           deps.SSOService,
		portal:        deps.PortalSession,
		appConfig:     deps.AppConfig,
		privateMemory: deps.PrivateMemory,
		oauthGrants:   deps.OAuthGrants,
	}

	if deps.SSOService != nil {
		ssoAPI := e.Group("/ui/api/sso")
		ssoAPI.Use(publicSSORateLimitMiddleware(deps.RateLimitSvc, deps.Config))
		ssoAPI.GET("/providers", portal.ssoProviders)
		ssoAPI.GET("/start/:providerId", portal.startSSO)
		ssoAPI.GET("/callback", portal.completeSSO)
		ssoAPI.POST("/logout", portal.logoutSSO)
	}
	portalSessionAPI := e.Group("/ui/api/session")
	portalSessionAPI.Use(publicIPRateLimitMiddleware("public-user-session", deps.RateLimitSvc, deps.Config))
	portalSessionAPI.POST("/logout", portal.logoutPortalSession)

	authOpts := httpmw.AuthOptions{UserPortalBasePath: portal.basePath, CredentialVerifier: deps.CredentialVerifier, CredentialLookupPrefixes: deps.CredentialLookupPrefixes}
	if deps.SSOService != nil {
		authOpts.SSOEntitlementValidator = deps.SSOService
		authOpts.SSOSessionAuthenticator = deps.SSOService
	}
	if deps.PortalSession != nil {
		authOpts.UserPortalSessionAuthenticator = deps.PortalSession
	}

	sessionAPI := e.Group("/ui/api")
	sessionAuthOpts := authOpts
	sessionAuthOpts.AllowMissingCredentials = true
	useUserPortalMiddleware(sessionAPI, deps, sessionAuthOpts)
	sessionAPI.GET("/session", portal.session)

	api := e.Group("/ui/api")
	useUserPortalMiddleware(api, deps, authOpts)
	registerUserOnboarding(api, deps.Onboarding)
	registerTopicManagementRoutes(api, deps.TopicManagement)
	api.POST("/session", portal.createPortalSession, httpmw.BindAndValidateStrict[dto.CreateUserPortalSessionRequest](userPortalCreateSessionBodyKey))

	teamHandler := handler.NewTeamHandler(deps.TeamSvc)
	credentialHandler := handler.NewCredentialHandler(deps.CredentialSvc)
	teamResolutionMW := httpmw.TeamResolutionMiddleware(deps.TeamSvc)
	teamSvcMW := userPortalServiceAvailable(deps.TeamSvc != nil, "team service unavailable")
	credentialSvcMW := userPortalServiceAvailable(deps.CredentialSvc != nil, "credential service unavailable")

	api.GET("/team/audit-log", portal.audit.Get, httpmw.RequireScopes("read"))
	api.POST("/credential/rotate", portal.rotateCurrentCredential, httpmw.RequireScopes("write"), credentialSvcMW)
	if deps.PrivateMemory != nil {
		api.DELETE("/credential/private-memory", portal.eraseCredentialPrivateMemory, httpmw.RequireScopes("read"), httpmw.BindAndValidateStrict[dto.PrivateMemoryErasureRequest](privateMemoryErasureBodyKey))
		api.GET("/private-memory/erasures", portal.listPersonalCleanup, httpmw.RequireScopes("read"))
		api.POST("/private-memory/erasures/:operationId/retry", portal.retryPersonalCleanup, httpmw.RequireScopes("read"), httpmw.BindAndValidateStrict[dto.PrivateMemoryErasureRequest](privateMemoryErasureBodyKey))
		api.GET("/private-memory/erasures/:operationId", portal.getOwnerPrivateMemoryErasure, httpmw.RequireScopes("read"))
	}
	api.GET("/team", teamHandler.Get, httpmw.RequireRole(accessservice.CredentialRoleManager), teamSvcMW)
	api.PATCH("/team", teamHandler.Patch, httpmw.RequireRole(accessservice.CredentialRoleManager), teamSvcMW, httpmw.BindAndValidate[dto.UpdateTeamRequest](httpmw.UpdateTeamBodyKey))
	api.DELETE("/team", teamHandler.Delete, httpmw.RequireRole(accessservice.CredentialRoleManager), teamSvcMW)
	api.GET("/team/credentials", credentialHandler.List, httpmw.RequireRole(accessservice.CredentialRoleManager), credentialSvcMW)
	api.POST("/team/credentials", credentialHandler.Create, httpmw.RequireRole(accessservice.CredentialRoleManager), credentialSvcMW, httpmw.BindAndValidateStrict[dto.CreateCredentialRequest](httpmw.CreateCredentialBodyKey))
	api.GET("/team/credentials/:credentialId", credentialHandler.Get, httpmw.RequireRole(accessservice.CredentialRoleManager), credentialSvcMW)
	api.PATCH("/team/credentials/:credentialId", credentialHandler.Update, httpmw.RequireRole(accessservice.CredentialRoleManager), credentialSvcMW, httpmw.BindAndValidateStrict[dto.UpdateCredentialRequest](httpmw.UpdateCredentialBodyKey))
	api.POST("/team/credentials/:credentialId/rotate", credentialHandler.Rotate, httpmw.RequireRole(accessservice.CredentialRoleManager), credentialSvcMW, httpmw.BindAndValidateStrict[dto.CreateCredentialRequest](httpmw.CreateCredentialBodyKey))
	api.DELETE("/team/credentials/:credentialId", credentialHandler.Delete, httpmw.RequireRole(accessservice.CredentialRoleManager), credentialSvcMW)
	api.GET("/recall", portal.recall.Handle, teamSvcMW, teamResolutionMW, httpmw.RequireScopes("read"))
	if deps.OAuthGrants != nil {
		// Read-only members may inspect and revoke their own grants.
		api.GET("/oauth/grants", portal.listOAuthGrants, httpmw.RequireScopes("read"))
		api.DELETE("/oauth/grants/:grantId", portal.revokeOAuthGrant, httpmw.RequireScopes("read"))
	}
	if deps.SSOService != nil {
		api.POST("/sso/team", portal.switchSSOTeam, httpmw.RequireScopes("read"))
		api.GET("/sso/credentials", portal.listSSOCredentials, httpmw.RequireScopes("read"))
		api.POST("/sso/credentials", portal.createSSOCredential, httpmw.RequireScopes("read"), httpmw.BindAndValidateStrict[userPortalCreateSSOCredentialRequest](personalCreateBody))
		api.PATCH("/sso/credentials/:credentialId/private-memory", portal.changePersonalReading, httpmw.RequireScopes("read"), httpmw.BindAndValidateStrict[personalReadingRequest](personalReadingBody))
		api.GET("/sso/credentials/:credentialId", portal.getSSOCredential, httpmw.RequireScopes("read"))
		api.POST("/sso/credentials/:credentialId/rotate", portal.rotateSSOCredential, httpmw.RequireScopes("read"))
		if deps.PrivateMemory != nil {
			api.DELETE("/sso/private-memory", portal.eraseSSOPrivateMemory, httpmw.RequireScopes("read"), httpmw.BindAndValidateStrict[dto.PrivateMemoryErasureRequest](privateMemoryErasureBodyKey))
			api.DELETE("/sso/credentials/:credentialId", portal.deleteSSOCredential, httpmw.RequireScopes("read"), httpmw.BindAndValidateStrict[dto.PrivateMemoryErasureRequest](privateMemoryErasureBodyKey))
		}
	}

	staticDir := strings.TrimSpace(deps.UserStaticDir)
	if staticDir == "" {
		staticDir = defaultUserPortalStaticDir()
	}
	registerUserPortalStatic(e, staticDir, portal.basePath)
}

func useUserPortalMiddleware(api *echo.Group, deps UserPortalDeps, authOpts httpmw.AuthOptions) {
	api.Use(httpmw.AuthMiddlewareWithOptions(deps.CredentialRepo, deps.AuditSvc, deps.SecuritySvc, authOpts))
	api.Use(deps.ExtraMiddleware...)
	api.Use(httpmw.UsageMetricsMiddleware(deps.UsageMetrics))
	api.Use(httpmw.RateLimitMiddleware(deps.RateLimitSvc, deps.Config, deps.AuditSvc))
	api.Use(httpmw.LastUsedMiddleware(deps.LastUsedRecorder))
}

func userPortalServiceAvailable(available bool, message string) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if !available {
				return httperr.New(httperr.SERVICE_UNAVAILABLE, message)
			}
			return next(c)
		}
	}
}
