package http

import (
	"errors"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	httpcontract "github.com/markhuangai/dense-mem/internal/http/contract"
	"github.com/markhuangai/dense-mem/internal/httperr"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
)

func publicSSORateLimitMiddleware(svc accessservice.RateLimitServiceInterface, cfg httpcontract.ConfigProvider) echo.MiddlewareFunc {
	return publicIPRateLimitMiddleware("public-sso", svc, cfg)
}

func publicIPRateLimitMiddleware(subjectNamespace string, svc accessservice.RateLimitServiceInterface, cfg httpcontract.ConfigProvider) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if svc == nil || cfg == nil {
				return next(c)
			}
			limit := cfg.GetRateLimitPerMinute()
			if limit <= 0 {
				return next(c)
			}
			routePath := c.Path()
			if routePath == "" {
				routePath = c.Request().URL.Path
			}
			subject := subjectNamespace + ":ip:" + c.RealIP()
			allowed, remaining, resetAt, err := svc.Check(c.Request().Context(), subject, routePath, limit)
			if err != nil {
				c.Logger().Error("public ip rate limit check failed")
				return httperr.New(httperr.SERVICE_UNAVAILABLE, "rate limit service unavailable")
			}
			c.Response().Header().Set("X-RateLimit-Limit", strconv.Itoa(limit))
			c.Response().Header().Set("X-RateLimit-Remaining", strconv.Itoa(remaining))
			c.Response().Header().Set("X-RateLimit-Reset", strconv.FormatInt(resetAt.Unix(), 10))
			if !allowed {
				retryAfter := int(time.Until(resetAt).Seconds())
				if retryAfter < 0 {
					retryAfter = 0
				}
				c.Response().Header().Set("Retry-After", strconv.Itoa(retryAfter))
				return httperr.New(httperr.RATE_LIMITED, "rate limit exceeded")
			}
			return next(c)
		}
	}
}

func ssoSessionTokenFromRequest(c *echo.Context) (string, error) {
	cookie, err := c.Request().Cookie(accessservice.SSOSessionCookieName)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return "", httperr.New(httperr.AUTH_MISSING, "authentication required")
	}
	return cookie.Value, nil
}

func setSSOCookie(c *echo.Context, name, value string, httpOnly bool, expires time.Time, secure bool) {
	c.SetCookie(&http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		Expires:  expires,
		MaxAge:   int(time.Until(expires).Seconds()),
		HttpOnly: httpOnly,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

func clearSSOCookie(c *echo.Context, name string) {
	c.SetCookie(&http.Cookie{
		Name:     name,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0).UTC(),
		MaxAge:   -1,
		HttpOnly: name == accessservice.SSOSessionCookieName,
		SameSite: http.SameSiteLaxMode,
	})
}

func userPortalSSOCallbackURL(baseURL string) string {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") ||
		parsed.User != nil || parsed.ForceQuery || parsed.RawQuery != "" || strings.Contains(baseURL, "#") {
		return ""
	}
	return baseURL + "/ui/api/sso/callback"
}

func userPortalSSOCallbackError(c *echo.Context, err error) error {
	publicErr := userPortalSSOError(err)
	var apiErr httperr.APIErrorProvider
	if !errors.As(publicErr, &apiErr) || apiErr.GetCode() != httperr.FORBIDDEN {
		return publicErr
	}
	c.Response().Header().Add("Vary", "Accept")
	c.Response().Header().Set("Cache-Control", "no-store")
	for _, item := range strings.Split(c.Request().Header.Get("Accept"), ",") {
		media, params, parseErr := mime.ParseMediaType(strings.TrimSpace(item))
		if parseErr == nil && media == "text/html" {
			if quality, ok := params["q"]; ok {
				value, _ := strconv.ParseFloat(quality, 64)
				if value <= 0 {
					continue
				}
			}
			return c.String(http.StatusForbidden, apiErr.GetMessage())
		}
	}
	return publicErr
}

func userPortalSSOError(err error) error {
	if message, ok := accessservice.SSOSetupErrorMessage(err); ok {
		return httperr.New(httperr.FORBIDDEN, message)
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, accessservice.ErrSSOSessionInvalid):
		return httperr.New(httperr.AUTH_INVALID, "invalid sso session")
	case errors.Is(err, accessservice.ErrSSOCSRFInvalid):
		return httperr.New(httperr.FORBIDDEN, "invalid sso csrf token")
	case errors.Is(err, accessservice.ErrSSOAccessDenied), errors.Is(err, accessservice.ErrSSOProviderDisabled), errors.Is(err, accessservice.ErrSSOEntitlementRefreshStale):
		return httperr.New(httperr.FORBIDDEN, "sso access denied")
	default:
		return httperr.New(httperr.INTERNAL_ERROR, "sso authentication failed")
	}
}

func registerUserPortalStatic(e *echo.Echo, staticDir string) {
	if strings.TrimSpace(staticDir) == "" {
		return
	}
	indexPath := userPortalIndexPath(staticDir)
	if indexPath == "" {
		return
	}

	indexFS := os.DirFS(staticDir)
	indexFile := filepath.Base(indexPath)
	serveIndex := func(c *echo.Context) error {
		setPortalDocumentHeaders(c.Response().Header())
		return c.FileFS(indexFile, indexFS)
	}
	e.GET("/ui", serveIndex)
	e.GET("/ui/", serveIndex)

	if assetsDir := filepath.Join(staticDir, "assets"); dirExists(assetsDir) {
		e.Static("/ui/assets", assetsDir, portalStaticMiddleware("/ui/assets/")...)
	}

	e.GET("/ui/*", func(c *echo.Context) error {
		if strings.HasPrefix(c.Request().URL.Path, "/ui/api/") {
			return httperr.New(httperr.NOT_FOUND, "not found")
		}
		return serveIndex(c)
	})
}

func defaultUserPortalStaticDir() string {
	candidates := []string{
		filepath.Join("web", "user-dist"),
		filepath.Join("/app", "dense-mem", "web", "user-dist"),
	}
	for _, candidate := range candidates {
		if dirExists(candidate) {
			return candidate
		}
	}
	return ""
}

func userPortalIndexPath(staticDir string) string {
	for _, name := range []string{"index.html", "user.html"} {
		candidate := filepath.Join(staticDir, name)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
