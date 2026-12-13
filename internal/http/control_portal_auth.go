package http

import (
	"context"
	"errors"
	nethttp "net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	httpmw "github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	settings "github.com/markhuangai/dense-mem/internal/settings"
)

type controlPortalActorContextKey struct{}
type controlPortalActorIdentityContextKey struct{}

func controlPortalActorFromContext(ctx context.Context) string {
	actor, ok := ctx.Value(controlPortalActorContextKey{}).(string)
	if !ok || strings.TrimSpace(actor) == "" {
		return "control_portal"
	}
	return actor
}

func controlPortalActorIdentityFromContext(ctx context.Context) string {
	identity, ok := ctx.Value(controlPortalActorIdentityContextKey{}).(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(identity)
}

func controlPortalActorFromRequest(req *nethttp.Request) string {
	if strings.TrimSpace(req.Header.Get("X-Control-Portal-Token")) != "" {
		return "control_portal:x-control-portal-token"
	}
	if strings.HasPrefix(strings.TrimSpace(req.Header.Get(echo.HeaderAuthorization)), "Bearer ") {
		return "control_portal:authorization-bearer"
	}
	return "control_portal"
}

func controlPortalMiddleware(token string, securitySvc settings.SecurityService, controlIdentity ...*accessservice.ControlIdentityService) echo.MiddlewareFunc {
	var identityService *accessservice.ControlIdentityService
	if len(controlIdentity) > 0 {
		identityService = controlIdentity[0]
	}
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			actor := ""
			actorIdentity := ""
			authSecrets := controlPortalPresentedSecrets(c.Request())
			if len(authSecrets) > 0 {
				ctx := requestctx.WithAuthenticationSecrets(c.Request().Context(), authSecrets...)
				c.SetRequest(c.Request().WithContext(ctx))
			}
			if controlTokenMatches(c.Request(), token) {
				actor = controlPortalActorFromRequest(c.Request())
			} else if identityService != nil {
				cookie, err := c.Cookie(accessservice.ControlSessionCookieName)
				if err == nil {
					csrf := c.Request().Header.Get(accessservice.ControlCSRFHeaderName)
					requireCSRF := c.Request().Method != nethttp.MethodGet && c.Request().Method != nethttp.MethodHead
					if strings.HasPrefix(cookie.Value, "token.") {
						authErr := identityService.AuthenticateTokenSession(c.Request().Context(), cookie.Value, token, csrf, requireCSRF)
						if authErr == nil {
							actor = "control_portal:token_session"
						} else if errors.Is(authErr, accessservice.ErrControlCSRFInvalid) {
							markTransferCSRFRejection(c)
						} else if !errors.Is(authErr, accessservice.ErrControlSessionInvalid) {
							return httperr.New(httperr.SERVICE_UNAVAILABLE, "control session unavailable")
						}
					} else if identity, authErr := identityService.AuthenticateSession(c.Request().Context(), cookie.Value, csrf, requireCSRF); authErr == nil {
						actor = "control_portal:sso"
						if identity != nil && identity.ID != uuid.Nil {
							actorIdentity = identity.ID.String()
						}
					} else if errors.Is(authErr, accessservice.ErrControlCSRFInvalid) {
						markTransferCSRFRejection(c)
					}
				}
			}
			if actor == "" {
				probe := c.Request().Method == nethttp.MethodGet && c.Request().URL.Path == "/control/api/session"
				explicit := strings.TrimSpace(c.Request().Header.Get("X-Control-Portal-Token")) != "" ||
					strings.TrimSpace(c.Request().Header.Get(echo.HeaderAuthorization)) != "" ||
					strings.TrimSpace(c.Request().Header.Get(accessservice.ControlCSRFHeaderName)) != ""
				if !probe || explicit {
					recordControlAuthFailure(c, securitySvc)
				}
				return httperr.New(httperr.AUTH_INVALID, "invalid control portal credentials")
			}
			ctx := requestctx.WithAuthenticationSecrets(c.Request().Context(), authSecrets...)
			ctx = context.WithValue(ctx, controlPortalActorContextKey{}, actor)
			if actorIdentity != "" {
				ctx = context.WithValue(ctx, controlPortalActorIdentityContextKey{}, actorIdentity)
			}
			ctx = requestctx.WithAuthenticationVerified(ctx)
			c.SetRequest(c.Request().WithContext(ctx))
			return next(c)
		}
	}
}

func controlPortalPresentedSecrets(req *nethttp.Request) []string {
	if req == nil {
		return nil
	}
	secrets := make([]string, 0, 4)
	appendSecret := func(value string) {
		if strings.TrimSpace(value) == "" {
			return
		}
		for _, existing := range secrets {
			if existing == value {
				return
			}
		}
		secrets = append(secrets, value)
	}
	appendSecret(req.Header.Get("X-Control-Portal-Token"))
	auth := strings.TrimSpace(req.Header.Get(echo.HeaderAuthorization))
	if strings.HasPrefix(auth, "Bearer ") {
		appendSecret(strings.TrimSpace(strings.TrimPrefix(auth, "Bearer ")))
	}
	if cookie, err := req.Cookie(accessservice.ControlSessionCookieName); err == nil {
		appendSecret(cookie.Value)
	}
	appendSecret(req.Header.Get(accessservice.ControlCSRFHeaderName))
	return secrets
}

func recordControlAuthFailure(c *echo.Context, securitySvc settings.SecurityService) {
	if securitySvc == nil {
		return
	}
	request := httpmw.CaptureAuthFailureRequest(c, "invalid control portal credentials")
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request().Context()), 5*time.Second)
	defer cancel()
	if _, err := securitySvc.RecordAuthFailure(ctx, c.RealIP(), "control", "AUTH_INVALID", request); err != nil {
		c.Logger().ErrorContext(c.Request().Context(), "control security auth failure record failed", "error", err)
	}
}
