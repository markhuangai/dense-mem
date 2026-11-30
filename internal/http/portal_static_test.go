package http

import (
	"bytes"
	"compress/gzip"
	"io"
	nethttp "net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/httperr"
)

var portalBundle = []byte(strings.Repeat("export const value = 'portal bundle';\n", 200))

func writePortalFixture(t *testing.T, index string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "assets"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, index), []byte("<!doctype html><div id=root></div>"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "assets", "index-Ab12Cd34.js"), portalBundle, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "assets", "font-Ef56Gh78.woff2"), portalBundle, 0o644))
	return dir
}

func newPortalStaticServers(t *testing.T) (control *echo.Echo, user *echo.Echo) {
	t.Helper()
	bigAPI := func(c *echo.Context) error {
		return c.JSON(nethttp.StatusOK, map[string]string{"data": strings.Repeat("x", 4096)})
	}
	control = echo.New()
	control.HTTPErrorHandler = httperr.ErrorHandler
	registerControlPortalStatic(control, writePortalFixture(t, "index.html"))
	control.GET("/control/api/big", bigAPI)
	user = echo.New()
	user.HTTPErrorHandler = httperr.ErrorHandler
	registerUserPortalStatic(user, writePortalFixture(t, "user.html"))
	user.GET("/ui/api/big", bigAPI)
	return control, user
}

func getPortal(e *echo.Echo, target string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(nethttp.MethodGet, target, nil)
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func TestPortalStaticCachesHashedAssetsAndCompresses(t *testing.T) {
	control, user := newPortalStaticServers(t)
	gzipped := map[string]string{"Accept-Encoding": "gzip"}
	for _, test := range []struct {
		server *echo.Echo
		path   string
	}{
		{control, "/assets/index-Ab12Cd34.js"},
		{user, "/ui/assets/index-Ab12Cd34.js"},
	} {
		rec := getPortal(test.server, test.path, gzipped)
		require.Equal(t, nethttp.StatusOK, rec.Code, test.path)
		require.Equal(t, "gzip", rec.Header().Get("Content-Encoding"), test.path)
		require.Equal(t, portalImmutableCacheControl, rec.Header().Get("Cache-Control"), test.path)
		require.Contains(t, rec.Header().Values("Vary"), "Accept-Encoding", test.path)
		reader, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
		require.NoError(t, err)
		body, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.Equal(t, portalBundle, body, test.path)
		require.Less(t, rec.Body.Len(), len(portalBundle)/4, test.path)

		plain := getPortal(test.server, test.path, nil)
		require.Empty(t, plain.Header().Get("Content-Encoding"), test.path)
		require.Equal(t, portalBundle, plain.Body.Bytes(), test.path)
	}

	font := getPortal(control, "/assets/font-Ef56Gh78.woff2", gzipped)
	require.Equal(t, nethttp.StatusOK, font.Code)
	require.Empty(t, font.Header().Get("Content-Encoding"), "already compressed fonts are not gzipped again")
	require.Equal(t, portalImmutableCacheControl, font.Header().Get("Cache-Control"))

	ranged := getPortal(control, "/assets/index-Ab12Cd34.js", map[string]string{"Accept-Encoding": "gzip", "Range": "bytes=0-9"})
	require.Equal(t, nethttp.StatusPartialContent, ranged.Code)
	require.Empty(t, ranged.Header().Get("Content-Encoding"), "range requests are served uncompressed")
	require.Equal(t, portalBundle[:10], ranged.Body.Bytes())
}

func TestPortalStaticMissingAssetIsNotCached(t *testing.T) {
	control, user := newPortalStaticServers(t)
	for _, test := range []struct {
		server *echo.Echo
		path   string
	}{
		{control, "/assets/index-Missing0.js"},
		{user, "/ui/assets/index-Missing0.js"},
	} {
		rec := getPortal(test.server, test.path, map[string]string{"Accept-Encoding": "gzip"})
		require.Equal(t, nethttp.StatusNotFound, rec.Code, test.path)
		require.NotContains(t, rec.Header().Get("Cache-Control"), "immutable", test.path)
		require.Empty(t, rec.Header().Get("Content-Encoding"), test.path)
	}
}

func TestPortalStaticLeavesAPIResponsesUncompressed(t *testing.T) {
	control, user := newPortalStaticServers(t)
	for _, test := range []struct {
		server *echo.Echo
		path   string
	}{
		{control, "/control/api/big"},
		{user, "/ui/api/big"},
	} {
		rec := getPortal(test.server, test.path, map[string]string{"Accept-Encoding": "gzip"})
		require.Equal(t, nethttp.StatusOK, rec.Code, test.path)
		require.Greater(t, rec.Body.Len(), 1024, test.path)
		require.Empty(t, rec.Header().Get("Content-Encoding"), test.path)
		require.Empty(t, rec.Header().Get("Cache-Control"), test.path)
	}
}

func TestPortalStaticIndexHeaders(t *testing.T) {
	control, user := newPortalStaticServers(t)
	for _, test := range []struct {
		server *echo.Echo
		path   string
	}{
		{control, "/"},
		{user, "/ui"},
		{user, "/ui/"},
		{user, "/ui/oauth/authorize?request=example"},
	} {
		rec := getPortal(test.server, test.path, map[string]string{"Accept-Encoding": "gzip"})
		require.Equal(t, nethttp.StatusOK, rec.Code, test.path)
		require.Contains(t, rec.Body.String(), "<div id=root>", test.path)
		require.Equal(t, "no-cache", rec.Header().Get("Cache-Control"), test.path)
		require.Equal(t, "DENY", rec.Header().Get("X-Frame-Options"), test.path)
		require.Equal(t, "frame-ancestors 'none'", rec.Header().Get("Content-Security-Policy"), test.path)
	}
}
