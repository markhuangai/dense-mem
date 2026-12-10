package http

import (
	"context"
	"crypto/subtle"
	"errors"
	nethttp "net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/markhuangai/dense-mem/internal/http/dto"
	httpmw "github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/http/response"
	"github.com/markhuangai/dense-mem/internal/httperr"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
)

const userPortalCreateSessionBodyKey = "user_portal_create_session"

func (h *userPortalHandler) createPortalSession(c *echo.Context) error {
	principal := httpmw.GetPrincipal(c.Request().Context())
	if principal == nil || principal.AuthMethod != "api_key" {
		return httperr.New(httperr.FORBIDDEN, "direct API key authentication required")
	}
	if h.portal == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "user portal session service unavailable")
	}

	body := httpmw.MustGetValidatedBody[dto.CreateUserPortalSessionRequest](c.Request().Context(), userPortalCreateSessionBodyKey)

	credentialID := principal.GetCredentialID()
	if credentialID == nil {
		return httperr.New(httperr.FORBIDDEN, "direct API credential authentication required")
	}
	result, err := h.portal.CreateSession(c.Request().Context(), *credentialID)
	if err != nil {
		return userPortalSessionError(err)
	}
	secure := h.portalCookieSecure(c.Request().Context())
	setUserPortalCookie(c, h.cookies().SessionName, result.SessionToken, true, *body.Remember, result.ExpiresAt, secure, h.cookies().SessionPath)
	setUserPortalCookie(c, h.cookies().CSRFName, result.CSRFToken, false, *body.Remember, result.ExpiresAt, secure, h.cookies().SessionPath)
	clearSSOCookie(c, h.cookies().SSOSessionName, secure, h.cookies().SSOPath)
	clearSSOCookie(c, h.cookies().SSOCSRFName, secure, h.cookies().SSOPath)
	return response.SuccessOK(c, map[string]string{"status": "signed_in"})
}

func (h *userPortalHandler) logoutPortalSession(c *echo.Context) error {
	if cookie, err := c.Request().Cookie(h.cookies().SessionName); err == nil && strings.TrimSpace(cookie.Value) != "" {
		if err := validateUserPortalLogoutCSRF(c, h.cookies().CSRFName); err != nil {
			return err
		}
		if h.portal != nil {
			if err := h.portal.Logout(c.Request().Context(), cookie.Value); err != nil {
				return userPortalSessionError(err)
			}
		}
	}
	secure := h.portalCookieSecure(c.Request().Context())
	clearUserPortalCookie(c, h.cookies().SessionName, true, secure, h.cookies().SessionPath)
	clearUserPortalCookie(c, h.cookies().CSRFName, false, secure, h.cookies().SessionPath)
	return response.SuccessOK(c, map[string]string{"status": "signed_out"})
}

func validateUserPortalLogoutCSRF(c *echo.Context, names ...string) error {
	headerToken := strings.TrimSpace(c.Request().Header.Get(accessservice.SSOCSRFHeaderName))
	cookie, err := c.Request().Cookie(portalCookiePath(accessservice.UserPortalCSRFCookieName, names))
	if err != nil || headerToken == "" || strings.TrimSpace(cookie.Value) == "" {
		return httperr.New(httperr.FORBIDDEN, "invalid user portal csrf token")
	}
	if subtle.ConstantTimeCompare([]byte(headerToken), []byte(cookie.Value)) != 1 {
		return httperr.New(httperr.FORBIDDEN, "invalid user portal csrf token")
	}
	return nil
}

func (h *userPortalHandler) portalCookieSecure(ctx context.Context) bool {
	if h.sso == nil {
		return false
	}
	return h.sso.CookieSecure(ctx)
}

func setUserPortalCookie(c *echo.Context, name, value string, httpOnly, remember bool, expires time.Time, secure bool, paths ...string) {
	cookie := &nethttp.Cookie{
		Name:     name,
		Value:    value,
		Path:     portalCookiePath("/ui", paths),
		HttpOnly: httpOnly,
		Secure:   secure,
		SameSite: nethttp.SameSiteLaxMode,
	}
	if remember {
		cookie.Expires = expires
		cookie.MaxAge = int(time.Until(expires).Seconds())
	}
	c.SetCookie(cookie)
}

func clearUserPortalCookie(c *echo.Context, name string, httpOnly, secure bool, paths ...string) {
	c.SetCookie(&nethttp.Cookie{
		Name:     name,
		Value:    "",
		Path:     portalCookiePath("/ui", paths),
		Expires:  time.Unix(0, 0).UTC(),
		MaxAge:   -1,
		HttpOnly: httpOnly,
		Secure:   secure,
		SameSite: nethttp.SameSiteLaxMode,
	})
}

func userPortalSessionError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, accessservice.ErrUserPortalSessionInvalid):
		return httperr.New(httperr.AUTH_INVALID, "invalid user portal session")
	case errors.Is(err, accessservice.ErrUserPortalCSRFInvalid):
		return httperr.New(httperr.FORBIDDEN, "invalid user portal csrf token")
	default:
		return httperr.New(httperr.INTERNAL_ERROR, "user portal session failed")
	}
}
