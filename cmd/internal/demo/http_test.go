package demo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/markhuangai/dense-mem/cmd/internal/demo/service"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/stretchr/testify/require"
)

type demoProvisionerStub struct {
	response *service.ProvisionResponse
	err      error
	options  service.ProvisionOptions
}

func (s *demoProvisionerStub) Provision(_ context.Context, options service.ProvisionOptions) (*service.ProvisionResponse, error) {
	s.options = options
	return s.response, s.err
}

func TestRegisterRoutesUsesUserPortalAPIPrefix(t *testing.T) {
	e := echo.New()
	RegisterRoutes(e, nil, "", "")

	paths := map[string]struct{}{}
	for _, route := range e.Router().Routes() {
		if route.Method == http.MethodPost {
			paths[route.Path] = struct{}{}
		}
	}
	require.Contains(t, paths, "/ui/api/demo/session")
	require.NotContains(t, paths, "/demo/api/session")
}

func TestDemoRequestBaseURLAndHeaderHelpers(t *testing.T) {
	if got := firstHeader(" first, second "); got != "first" {
		t.Fatalf("firstHeader = %q", got)
	}
	req := httptest.NewRequest(http.MethodGet, "http://internal.test/", nil)
	req.Header.Set("X-Forwarded-Proto", "https, http")
	req.Header.Set("X-Forwarded-Host", "public.test, internal.test")
	ctx := echo.New().NewContext(req, httptest.NewRecorder())
	if got := requestBaseURL(ctx, ""); got != "https://public.test" {
		t.Fatalf("forwarded base URL = %q", got)
	}
	if got := requestBaseURL(ctx, " https://configured.test/ "); got != "https://configured.test" {
		t.Fatalf("configured base URL = %q", got)
	}
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Host = "fallback.test"
	ctx = echo.New().NewContext(req, httptest.NewRecorder())
	if got := requestBaseURL(ctx, ""); got != "http://fallback.test" {
		t.Fatalf("fallback base URL = %q", got)
	}
}

func TestDemoRoutesServeLandingAndProvisionResponse(t *testing.T) {
	provisioner := &demoProvisionerStub{response: &service.ProvisionResponse{APIKey: "key", ExpiresAt: time.Now().UTC()}}
	e := echo.New()
	RegisterRoutes(e, provisioner, "https://demo.test", "")
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	response := httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), "Dense-Mem Demo")
	require.Contains(t, response.Body.String(), "disposable test information")
	require.Contains(t, response.Body.String(), "Database cleanup runs separately")
	require.NotContains(t, response.Body.String(), "deletes expired teams")
	request = httptest.NewRequest(http.MethodPost, "/ui/api/demo/session", strings.NewReader(""))
	request.Header.Set("X-Forwarded-Proto", "https")
	request.Header.Set("X-Forwarded-Host", "public.test")
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, http.StatusCreated, response.Code)
	require.Equal(t, "https://demo.test", provisioner.options.BaseURL)
	var body service.ProvisionResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	require.Equal(t, "key", body.APIKey)
}

func TestDemoRoutesUseTrustedPortalMount(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mount      string
		publicBase string
		wantBase   string
	}{
		{name: "root", publicBase: "https://demo.test", wantBase: "https://demo.test"},
		{name: "root configured path", publicBase: "https://demo.test/existing", wantBase: "https://demo.test/existing"},
		{name: "prefix", mount: "/lab", publicBase: "https://demo.test", wantBase: "https://demo.test/lab"},
		{name: "already prefixed", mount: "/lab", publicBase: "https://demo.test/lab/", wantBase: "https://demo.test/lab"},
		{name: "host resembles prefix", mount: "/lab", publicBase: "https://lab", wantBase: "https://lab/lab"},
		{name: "nested prefix", mount: "/lab/demo", publicBase: "https://demo.test", wantBase: "https://demo.test/lab/demo"},
		{name: "already nested prefix", mount: "/lab/demo", publicBase: "https://demo.test/lab/demo/", wantBase: "https://demo.test/lab/demo"},
		{name: "forwarded origin", mount: "/lab", wantBase: "https://public.test/lab"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DEMO_PUBLIC_BASE_URL", "")
			provisioner := &demoProvisionerStub{response: &service.ProvisionResponse{APIKey: "key"}}
			e := echo.New()
			RegisterRoutes(e, provisioner, tc.publicBase, tc.mount)

			response := httptest.NewRecorder()
			e.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
			require.Equal(t, http.StatusOK, response.Code)
			document := response.Body.String()
			mountJSON, err := json.Marshal(tc.mount)
			require.NoError(t, err)
			require.Contains(t, document, "const BASE_PATH = "+string(mountJSON)+";")
			require.Contains(t, document, `href="`+tc.mount+`/ui"`)
			require.Contains(t, document, `fetch(BASE_PATH + '/ui/api/demo/session'`)
			require.Contains(t, document, `window.location.origin + BASE_PATH + '/mcp'`)
			require.Contains(t, document, `window.location.origin + BASE_PATH + '/ui'`)
			require.Contains(t, document, `const META_KEY = 'denseMem.demoSession' + (BASE_PATH ? ':' + BASE_PATH : '');`)
			require.Contains(t, document, `if (!BASE_PATH) sessionStorage.setItem(USER_KEY, session.api_key);`)
			require.Contains(t, document, `BASE_PATH ? ' Copy the demo key, open UI, and paste it into the API key field.' : ''`)
			require.NotContains(t, document, `fetch('/ui/api/demo/session'`)

			request := httptest.NewRequest(http.MethodPost, "/ui/api/demo/session", nil)
			request.Header.Set("X-Forwarded-Proto", "https")
			request.Header.Set("X-Forwarded-Host", "public.test")
			request.Header.Set("X-Forwarded-Prefix", "/untrusted")
			response = httptest.NewRecorder()
			e.ServeHTTP(response, request)
			require.Equal(t, http.StatusCreated, response.Code)
			require.Equal(t, tc.wantBase, provisioner.options.BaseURL)
		})
	}
}

func TestDemoRoutesRejectConflictingOrDecoratedMountedBase(t *testing.T) {
	for _, publicBase := range []string{
		"https://demo.test/other",
		"https://demo.test/other/lab",
		"https://demo.test/lab/child",
		"https://demo.test/%invalid",
		"https://user:password@demo.test/lab",
		"https://demo.test/lab?key=value",
		"https://demo.test/lab?",
		"https://demo.test/lab#fragment",
		"https://demo.test/lab#",
		"ftp://demo.test/lab",
		"/lab",
		"https:///lab",
	} {
		t.Run(publicBase, func(t *testing.T) {
			base, err := mountedBaseURL(publicBase, "/lab")
			require.Empty(t, base)
			var apiErr *httperr.APIError
			require.ErrorAs(t, err, &apiErr)
			require.Equal(t, httperr.SERVICE_UNAVAILABLE, apiErr.Code)
			require.Equal(t, "demo public base must be an absolute HTTP(S) origin or match the configured portal mount, without credentials, query, or fragment", apiErr.Message)

			e := echo.New()
			e.HTTPErrorHandler = httperr.ErrorHandler
			RegisterRoutes(e, nil, publicBase, "/lab")
			response := httptest.NewRecorder()
			e.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/ui/api/demo/session", nil))
			require.Equal(t, http.StatusServiceUnavailable, response.Code)
			require.NotContains(t, response.Body.String(), publicBase)
		})
	}
}
