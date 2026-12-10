package http

import (
	nethttp "net/http"
	"path"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"
)

// Vite names every file under assets/ by content hash, so those files never
// change under the same URL.
const portalImmutableCacheControl = "public, max-age=31536000, immutable"

// portalStaticMiddleware applies portal asset caching and compression to a
// static route. Paths under immutablePrefix are cached for a year; every
// other file, such as index.html, is revalidated and may not be framed.
func portalStaticMiddleware(immutablePrefix string) []echo.MiddlewareFunc {
	return []echo.MiddlewareFunc{
		portalCacheHeaders(immutablePrefix),
		middleware.GzipWithConfig(middleware.GzipConfig{MinLength: 1024, Skipper: skipPortalCompression}),
	}
}

func portalCacheHeaders(immutablePrefix string) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			header := c.Response().Header()
			if strings.HasPrefix(c.Request().URL.Path, immutablePrefix) {
				header.Set(echo.HeaderCacheControl, portalImmutableCacheControl)
			} else {
				setPortalDocumentHeaders(header)
			}
			err := next(c)
			if err != nil {
				// The error handler writes the response later; never let a 404
				// for a missing chunk be cached as immutable.
				header.Del(echo.HeaderCacheControl)
			}
			return err
		}
	}
}

// setPortalDocumentHeaders makes browsers revalidate portal HTML and refuse to
// render it in a frame.
func setPortalDocumentHeaders(header nethttp.Header) {
	header.Set(echo.HeaderCacheControl, "no-cache")
	header.Set(echo.HeaderXFrameOptions, "DENY")
	header.Set(echo.HeaderContentSecurityPolicy, "frame-ancestors 'none'")
}

func skipPortalCompression(c *echo.Context) bool {
	request := c.Request()
	if request.Method != nethttp.MethodGet || request.Header.Get("Range") != "" {
		return true
	}
	switch strings.ToLower(path.Ext(request.URL.Path)) {
	case ".woff2", ".woff", ".png", ".jpg", ".jpeg", ".gif", ".webp", ".ico":
		return true
	default:
		return false
	}
}

func registerControlPortalStatic(e *echo.Echo, staticDir string) {
	if staticDir == "" {
		return
	}
	e.Static("/", staticDir, portalStaticMiddleware("/assets/")...)
}
