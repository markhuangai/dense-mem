package http

import (
	"errors"
	"html"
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

func ssoSessionTokenFromRequest(c *echo.Context, names ...string) (string, error) {
	cookie, err := c.Request().Cookie(portalCookiePath(accessservice.SSOSessionCookieName, names))
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return "", httperr.New(httperr.AUTH_MISSING, "authentication required")
	}
	return cookie.Value, nil
}

func setSSOCookie(c *echo.Context, name, value string, httpOnly bool, expires time.Time, secure bool, paths ...string) {
	c.SetCookie(&http.Cookie{
		Name:     name,
		Value:    value,
		Path:     portalCookiePath("/", paths),
		Expires:  expires,
		MaxAge:   int(time.Until(expires).Seconds()),
		HttpOnly: httpOnly,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
	})
}

func clearSSOCookie(c *echo.Context, name string, secure bool, paths ...string) {
	c.SetCookie(&http.Cookie{
		Name:     name,
		Value:    "",
		Path:     portalCookiePath("/", paths),
		Expires:  time.Unix(0, 0).UTC(),
		MaxAge:   -1,
		HttpOnly: accessservice.IsUserPortalSessionCookieName(name),
		Secure:   secure,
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
	case errors.Is(err, accessservice.ErrSSOPortalBaseMismatch):
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "SSO public base does not match the configured portal mount; ask an administrator to align the public base settings")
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

func registerUserPortalStatic(e *echo.Echo, staticDir string, paths ...string) {
	if strings.TrimSpace(staticDir) == "" {
		return
	}
	indexPath := userPortalIndexPath(staticDir)
	if indexPath == "" {
		return
	}

	basePath := strings.TrimSuffix(portalCookiePath("", paths), "/")
	cookies := accessservice.NewUserPortalCookiePolicy(basePath)
	serveIndex := func(c *echo.Context) error {
		setPortalDocumentHeaders(c.Response().Header())
		document, err := os.ReadFile(indexPath)
		if err != nil {
			return err
		}
		base := `<base href="` + html.EscapeString(basePath+"/ui/") + `"><meta name="dense-mem-portal-base" content="` + html.EscapeString(basePath) + `"><meta name="dense-mem-portal-csrf" content="` + html.EscapeString(cookies.CSRFName) + `"><meta name="dense-mem-sso-csrf" content="` + html.EscapeString(cookies.SSOCSRFName) + `">`
		return c.HTML(http.StatusOK, strings.Replace(string(document), "<head>", "<head>"+base, 1))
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

func portalCookiePath(fallback string, paths []string) string {
	if len(paths) > 0 {
		return paths[0]
	}
	return fallback
}
