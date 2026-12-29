package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	nethttp "net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/observability"
)

func TestOAuthProtectedResourceMetadataRoutes(t *testing.T) {
	e := echo.New()
	e.HTTPErrorHandler = httperr.ErrorHandler
	provider := &oauthMetadataStub{
		baseURL: "https://memory.example.test/",
	}
	RegisterOAuthProtectedResourceRoutes(e, provider, nil)

	t.Run("unscoped", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, httptest.NewRequest(nethttp.MethodGet, "/.well-known/oauth-protected-resource/mcp", nil))
		require.Equal(t, nethttp.StatusOK, recorder.Code)
		var body oauthProtectedResourceDocument
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
		require.Equal(t, "https://memory.example.test/mcp", body.Resource)
		require.Equal(t, []string{"https://memory.example.test"}, body.AuthorizationServers)
		require.Equal(t, []string{"feedback:read", "read", "write"}, body.ScopesSupported)
		require.Equal(t, []string{"header"}, body.BearerMethods)
		require.Equal(t, "no-store", recorder.Header().Get(echo.HeaderCacheControl))
	})

	t.Run("configured base path", func(t *testing.T) {
		provider.baseURL = "https://memory.example.test/base/"
		for _, test := range []struct {
			path     string
			resource string
		}{
			{path: "/.well-known/oauth-protected-resource/base/mcp", resource: "https://memory.example.test/base/mcp"},
			{path: "/.well-known/oauth-protected-resource/base/mcp/c/work", resource: "https://memory.example.test/base/mcp/c/work"},
		} {
			recorder := httptest.NewRecorder()
			e.ServeHTTP(recorder, httptest.NewRequest(nethttp.MethodGet, test.path, nil))
			require.Equal(t, nethttp.StatusOK, recorder.Code)
			var body oauthProtectedResourceDocument
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
			require.Equal(t, test.resource, body.Resource)
		}

		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, httptest.NewRequest(nethttp.MethodGet, "/.well-known/oauth-protected-resource/wrong/mcp", nil))
		require.Equal(t, nethttp.StatusNotFound, recorder.Code)
	})
}

func TestMCPConnectionCutoverDiscoveryRetiresScopedResource(t *testing.T) {
	const origin = "https://memory.example.test"
	teamPath := "/teams/" + uuid.NewString()
	for _, mount := range []string{"", "/base", teamPath} {
		t.Run("mounted_at_"+mount, func(t *testing.T) {
			provider := &oauthMetadataStub{baseURL: origin + mount}
			e := echo.New()
			e.HTTPErrorHandler = httperr.ErrorHandler
			RegisterOAuthProtectedResourceRoutes(e, provider, nil)
			protected := func(c *echo.Context) error { return c.NoContent(nethttp.StatusOK) }
			RegisterProtectedRoutesWithHandlers(e, ProtectedDeps{OAuthMetadata: provider}, ProtectedHandlers{MCPGet: protected, MCPPost: protected})
			for _, mode := range []domain.OAuthAuthorityMode{domain.OAuthAuthorityBuiltin, domain.OAuthAuthorityUnavailable} {
				provider.authority = domain.OAuthAuthority{Mode: mode, BaseURL: origin + mount}
				if mode == domain.OAuthAuthorityUnavailable {
					provider.authority.BaseURL = ""
				}
				for _, method := range []string{nethttp.MethodGet, nethttp.MethodOptions} {
					retired := oauthProtectedResourceMetadataPrefix + mount + teamPath + "/mcp"
					rec := httptest.NewRecorder()
					e.ServeHTTP(rec, httptest.NewRequest(method, retired, nil))
					require.Equal(t, nethttp.StatusNotFound, rec.Code, method+" "+retired)
					require.Empty(t, rec.Header().Get(echo.HeaderWWWAuthenticate))
					require.Empty(t, rec.Header().Get(echo.HeaderLocation))
				}
				root := oauthProtectedResourceMetadataPrefix + mount + "/mcp"
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, httptest.NewRequest(nethttp.MethodGet, root, nil))
				if mode == domain.OAuthAuthorityUnavailable {
					require.Equal(t, nethttp.StatusServiceUnavailable, rec.Code)
				} else {
					require.Equal(t, nethttp.StatusOK, rec.Code)
					var document oauthProtectedResourceDocument
					require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &document))
					require.Equal(t, origin+mount+"/mcp", document.Resource)
				}
			}
			for _, method := range []string{nethttp.MethodGet, nethttp.MethodPost} {
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, httptest.NewRequest(method, teamPath+"/mcp", nil))
				require.Equal(t, nethttp.StatusNotFound, rec.Code)
				require.Empty(t, rec.Header().Get(echo.HeaderWWWAuthenticate))
			}
		})
	}
}

func TestControlPortalRejectsRetiredProviderField(t *testing.T) {
	now := time.Now().UTC()
	id := uuid.New()
	repo := &httpSSORepoStub{providers: map[uuid.UUID]*domain.SSOProvider{id: httpSSOProvider(id, "Original", now)}, now: now}
	server := controlPortalSSOServer(t, repo, now)
	input := `{"name":"Replacement","kind":"generic_oidc","issuer_url":"https://idp.example.com","client_id":"client","enabled":true,"protected_resource":{"enabled":false}}`
	for method, path := range map[string]string{nethttp.MethodPost: "/control/api/sso/providers", nethttp.MethodPatch: "/control/api/sso/providers/" + id.String()} {
		rec := serveControlSSO(server, method, path, input)
		require.Equal(t, nethttp.StatusUnprocessableEntity, rec.Code)
		require.Len(t, repo.providers, 1)
		require.Equal(t, "Original", repo.providers[id].Name)
	}
}

func TestOAuthProtectedResourceMetadataIsDormantWithoutBase(t *testing.T) {
	e := echo.New()
	e.HTTPErrorHandler = httperr.ErrorHandler
	RegisterOAuthProtectedResourceRoutes(e, &oauthMetadataStub{}, nil)
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, httptest.NewRequest(nethttp.MethodGet, "/.well-known/oauth-protected-resource/mcp", nil))
	require.Equal(t, nethttp.StatusNotFound, recorder.Code)
}

func TestOAuthProtectedResourceChallengeUsesMatchingMetadataDocument(t *testing.T) {
	provider := &oauthMetadataStub{
		baseURL: "https://memory.example.test",
	}
	e := echo.New()
	e.HTTPErrorHandler = httperr.ErrorHandler
	RegisterProtectedRoutesWithHandlers(e, ProtectedDeps{OAuthMetadata: provider}, ProtectedHandlers{
		MCPGet: func(c *echo.Context) error { return c.NoContent(nethttp.StatusOK) },
	})

	tests := []struct {
		name      string
		baseURL   string
		path      string
		challenge string
	}{
		{name: "root unscoped", baseURL: "https://memory.example.test", path: "/mcp", challenge: `Bearer resource_metadata="https://memory.example.test/.well-known/oauth-protected-resource/mcp"`},
		{name: "prefixed unscoped", baseURL: "https://memory.example.test/base", path: "/mcp", challenge: `Bearer resource_metadata="https://memory.example.test/.well-known/oauth-protected-resource/base/mcp"`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			provider.baseURL = test.baseURL
			recorder := httptest.NewRecorder()
			e.ServeHTTP(recorder, httptest.NewRequest(nethttp.MethodGet, test.path, nil))
			require.Equal(t, nethttp.StatusUnauthorized, recorder.Code)
			require.Equal(t, test.challenge, recorder.Header().Get(echo.HeaderWWWAuthenticate))
		})
	}
}

func TestOAuthProtectedResourceMetadataRequiresConfiguredOrigin(t *testing.T) {
	provider := &oauthMetadataStub{}
	RegisterOAuthProtectedResourceRoutes(nil, provider, nil)
	e := echo.New()
	e.HTTPErrorHandler = httperr.ErrorHandler
	RegisterOAuthProtectedResourceRoutes(e, nil, nil)
	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, httptest.NewRequest(nethttp.MethodGet, "/.well-known/oauth-protected-resource/mcp", nil))
	require.Equal(t, nethttp.StatusNotFound, recorder.Code)

	RegisterOAuthProtectedResourceRoutes(e, provider, nil)
	provider.baseErr = errors.New("config unavailable")
	recorder = httptest.NewRecorder()
	e.ServeHTTP(recorder, httptest.NewRequest(nethttp.MethodGet, "https://fallback.example.test/.well-known/oauth-protected-resource/mcp", nil))
	require.Equal(t, nethttp.StatusServiceUnavailable, recorder.Code, recorder.Body.String())
	require.Empty(t, recorder.Header().Get(echo.HeaderCacheControl))

	request := httptest.NewRequest(nethttp.MethodGet, "https://fallback.example.test/.well-known/oauth-protected-resource/mcp", nil)
	request.Host = "attacker.example.test"
	provider.baseErr = nil
	provider.baseURL = "https://memory.example.test/base"
	recorder = httptest.NewRecorder()
	e.ServeHTTP(recorder, request)
	require.Equal(t, nethttp.StatusOK, recorder.Code)
	var body oauthProtectedResourceDocument
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	require.Equal(t, "https://memory.example.test/base/mcp", body.Resource)

	provider.baseURL = "ftp://memory.example.test"
	recorder = httptest.NewRecorder()
	e.ServeHTTP(recorder, httptest.NewRequest(nethttp.MethodGet, "/.well-known/oauth-protected-resource/mcp", nil))
	require.Equal(t, nethttp.StatusServiceUnavailable, recorder.Code)
}

func TestOAuthProtectedResourceChallengeSkipsNonOAuthFailureSurfaces(t *testing.T) {
	provider := &oauthMetadataStub{
		baseURL: "https://memory.example.test",
	}
	tests := []struct {
		name     string
		provider OAuthProtectedResourceProvider
		path     string
		next     echo.HandlerFunc
	}{
		{
			name:     "successful handler",
			provider: provider,
			next:     func(*echo.Context) error { return nil },
		},
		{
			name: "provider absent",
			next: func(*echo.Context) error { return httperr.New(httperr.AUTH_MISSING, "unauthorized") },
		},
		{
			name:     "non unauthorized api error",
			provider: provider,
			next:     func(*echo.Context) error { return httperr.New(httperr.FORBIDDEN, "forbidden") },
		},
		{
			name:     "unregistered resource",
			provider: provider,
			path:     "/teams/:teamId/mcp",
			next:     func(*echo.Context) error { return echo.ErrUnauthorized },
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			e := echo.New()
			req := httptest.NewRequest(nethttp.MethodGet, "/teams/invalid/mcp", nil)
			rec := httptest.NewRecorder()
			c := e.NewContext(req, rec)
			c.SetPath(test.path)
			if test.path != "" {
				c.SetPathValues(echo.PathValues{{Name: "teamId", Value: "invalid"}})
			}
			err := oauthProtectedResourceChallenge(test.provider)(test.next)(c)
			if test.name == "successful handler" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.Empty(t, rec.Header().Get(echo.HeaderWWWAuthenticate))
		})
	}

	provider.authority.Mode = domain.OAuthAuthorityUnavailable
	e := echo.New()
	req := httptest.NewRequest(nethttp.MethodGet, "/mcp", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/mcp")
	err := oauthProtectedResourceChallenge(provider)(func(*echo.Context) error {
		return echo.ErrUnauthorized
	})(c)
	require.Error(t, err)
	require.Empty(t, rec.Header().Get(echo.HeaderWWWAuthenticate))

	provider.authority.Mode = domain.OAuthAuthorityDormant
	err = oauthProtectedResourceChallenge(provider)(func(*echo.Context) error {
		return echo.ErrUnauthorized
	})(c)
	require.Error(t, err)
	require.Empty(t, rec.Header().Get(echo.HeaderWWWAuthenticate))

	provider.authority.Mode = ""
	provider.baseURL = ""
	provider.baseErr = errors.New("base URL unavailable")
	req = httptest.NewRequest(nethttp.MethodGet, "/mcp", nil)
	req.Host = ""
	rec = httptest.NewRecorder()
	c = e.NewContext(req, rec)
	c.SetPath("/mcp")
	err = oauthProtectedResourceChallenge(provider)(func(*echo.Context) error {
		return echo.ErrUnauthorized
	})(c)
	require.Error(t, err)
	require.Empty(t, rec.Header().Get(echo.HeaderWWWAuthenticate))

	require.Equal(t, nethttp.StatusInternalServerError, oauthErrorStatus(errors.New("unknown")))
	require.Equal(t, nethttp.StatusUnauthorized, oauthErrorStatus(echo.ErrUnauthorized))
}

func TestOAuthProtectedResourceMetadataBuiltinAuthority(t *testing.T) {
	provider := &oauthMetadataStub{authority: domain.OAuthAuthority{Mode: domain.OAuthAuthorityBuiltin, BaseURL: "https://memory.example.test/base"}}
	logs := &oauthLogRecorder{}
	e := echo.New()
	e.HTTPErrorHandler = httperr.ErrorHandler
	RegisterOAuthProtectedResourceRoutes(e, provider, logs)
	for _, test := range []struct{ path, resource string }{
		{path: "/.well-known/oauth-protected-resource/base/mcp", resource: "https://memory.example.test/base/mcp"},
		{path: "/.well-known/oauth-protected-resource/base/mcp/c/team-a", resource: "https://memory.example.test/base/mcp/c/team-a"},
		{path: "/.well-known/oauth-protected-resource/mcp/c/team_b-2", resource: "https://memory.example.test/base/mcp/c/team_b-2"},
	} {
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, httptest.NewRequest(nethttp.MethodGet, test.path, nil))
		require.Equal(t, nethttp.StatusOK, recorder.Code, test.path)
		require.Equal(t, "*", recorder.Header().Get(echo.HeaderAccessControlAllowOrigin))
		var body oauthProtectedResourceDocument
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
		require.Equal(t, test.resource, body.Resource)
		require.Equal(t, []string{"https://memory.example.test/base"}, body.AuthorizationServers)
		require.Equal(t, []string{"feedback:read", "read", "write"}, body.ScopesSupported)
	}

	for _, path := range []string{
		"/.well-known/oauth-protected-resource/mcp/c/-leading-dash",
		"/.well-known/oauth-protected-resource/base/mcp/c/" + strings.Repeat("a", 65),
		"/.well-known/oauth-protected-resource/base/mcp/c/a.b",
		"/.well-known/oauth-protected-resource/base/mcp/c/a/extra",
	} {
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, httptest.NewRequest(nethttp.MethodGet, path, nil))
		require.Equal(t, nethttp.StatusNotFound, recorder.Code, path)
	}

	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, httptest.NewRequest(nethttp.MethodOptions, "/.well-known/oauth-protected-resource/mcp/c/team-a", nil))
	require.Equal(t, nethttp.StatusNoContent, recorder.Code)
	require.Equal(t, "*", recorder.Header().Get(echo.HeaderAccessControlAllowOrigin))

	provider.authority = domain.OAuthAuthority{Mode: domain.OAuthAuthorityDormant}
	recorder = httptest.NewRecorder()
	e.ServeHTTP(recorder, httptest.NewRequest(nethttp.MethodGet, "/.well-known/oauth-protected-resource/mcp", nil))
	require.Equal(t, nethttp.StatusNotFound, recorder.Code)

	provider.authority = domain.OAuthAuthority{Mode: domain.OAuthAuthorityUnavailable, ReasonCode: "public_base_url_invalid"}
	recorder = httptest.NewRecorder()
	e.ServeHTTP(recorder, httptest.NewRequest(nethttp.MethodGet, "/.well-known/oauth-protected-resource/mcp", nil))
	require.Equal(t, nethttp.StatusServiceUnavailable, recorder.Code)
	record := logs.find("warn", "stage", "oauth_discovery")
	require.NotNil(t, record, logs.dump())
	require.Equal(t, "public_base_url_invalid", record.attrs["reason_code"])
	require.Equal(t, "unavailable", record.attrs["authority_mode"])
}

func TestOAuthProtectedResourceDiagnostics(t *testing.T) {
	const base = "https://memory.example.test"
	const metadata = "/.well-known/oauth-protected-resource/mcp"
	provider := &oauthMetadataStub{authority: domain.OAuthAuthority{Mode: domain.OAuthAuthorityBuiltin, BaseURL: base}}
	for _, level := range []slog.Level{observability.LevelTrace, slog.LevelInfo} {
		t.Run(level.String(), func(t *testing.T) {
			var console bytes.Buffer
			logger := observability.NewConsoleWithProtector(level, observability.NewCredentialProtector(), &console)
			e := NewServer(nil, logger, HealthConfig{})
			RegisterOAuthProtectedResourceRoutes(e, provider, logger)
			unexpected := func(*echo.Context) error {
				t.Fatal("an unauthenticated request reached MCP dispatch")
				return nil
			}
			RegisterProtectedRoutesWithHandlers(e, ProtectedDeps{OAuthMetadata: provider}, ProtectedHandlers{
				MCPGet: unexpected, MCPPost: unexpected,
			})
			for _, tc := range []struct {
				method, path, accept, body string
				status                     int
			}{
				{"GET", "/mcp", "text/event-stream", "", 401},
				{"GET", "/mcp", "*/*", "", 401},
				{"POST", "/mcp", "application/json", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"connector","version":"1"}}}`, 401},
				{"POST", "/mcp", "application/json, text/event-stream", `{"jsonrpc":"2.0","id":2,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`, 401},
				{"GET", metadata, "application/json", "", 200},
				{"POST", metadata, "application/json", "", 405},
			} {
				console.Reset()
				req := httptest.NewRequest(tc.method, tc.path+"?state=private-probe-marker", strings.NewReader(tc.body))
				req.Header.Set("Accept", tc.accept)
				if tc.body != "" {
					req.Header.Set("Content-Type", "application/json")
				}
				if strings.Contains(tc.body, "server/discover") {
					req.Header.Set("MCP-Protocol-Version", "2026-07-28")
					req.Header.Set("Mcp-Method", "server/discover")
				}
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, req)
				require.Equal(t, tc.status, rec.Code, tc.method+" "+tc.path)
				if tc.status == 401 {
					require.Equal(t, `Bearer resource_metadata="`+base+metadata+`"`, rec.Header().Get(echo.HeaderWWWAuthenticate))
				}
				var completion map[string]any
				for _, line := range bytes.Split(bytes.TrimSpace(console.Bytes()), []byte("\n")) {
					var record map[string]any
					require.NoError(t, json.Unmarshal(line, &record))
					if record["msg"] == "http_request" {
						require.Nil(t, completion)
						completion = record
					}
				}
				require.NotEmpty(t, completion["correlation_id"])
				require.Equal(t, rec.Header().Get("X-Correlation-ID"), completion["correlation_id"])
				require.Equal(t, tc.method, completion["method"])
				require.NotEmpty(t, completion["uri"])
				require.EqualValues(t, tc.status, completion["status"])
				require.Contains(t, completion, "duration_ms")
				require.NotEmpty(t, completion["delivery_stage"])
				require.NotContains(t, completion, "team_id")
				require.NotContains(t, completion, "profile_id")
				if tc.status != 200 {
					require.Equal(t, tc.status == 401, completion["challenge_present"])
				}
				require.NotContains(t, console.String(), "private-probe-marker")
				require.NotContains(t, console.String(), "resource_metadata=")
			}
		})
	}
}

func TestOAuthProtectedResourceChallengeCoversConnectionAliases(t *testing.T) {
	provider := &oauthMetadataStub{authority: domain.OAuthAuthority{Mode: domain.OAuthAuthorityBuiltin, BaseURL: "https://memory.example.test/base"}}
	e := echo.New()
	e.HTTPErrorHandler = httperr.ErrorHandler
	RegisterProtectedRoutesWithHandlers(e, ProtectedDeps{OAuthMetadata: provider}, ProtectedHandlers{
		MCPPost: func(c *echo.Context) error { return c.NoContent(nethttp.StatusOK) },
	})
	for _, test := range []struct{ path, challenge string }{
		{path: "/mcp", challenge: `Bearer resource_metadata="https://memory.example.test/.well-known/oauth-protected-resource/base/mcp"`},
		{path: "/mcp/c/team-a", challenge: `Bearer resource_metadata="https://memory.example.test/.well-known/oauth-protected-resource/base/mcp/c/team-a"`},
	} {
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, httptest.NewRequest(nethttp.MethodPost, test.path, nil))
		require.Equal(t, nethttp.StatusUnauthorized, recorder.Code, test.path)
		require.Equal(t, test.challenge, recorder.Header().Get(echo.HeaderWWWAuthenticate))
	}

	recorder := httptest.NewRecorder()
	e.ServeHTTP(recorder, httptest.NewRequest(nethttp.MethodPost, "/mcp/c/bad!alias", nil))
	require.Equal(t, nethttp.StatusNotFound, recorder.Code, "an invalid alias fails before the missing-credential challenge")
	require.Empty(t, recorder.Header().Get(echo.HeaderWWWAuthenticate))

	request := httptest.NewRequest(nethttp.MethodPost, "/mcp/c/bad!alias", nil)
	request.Header.Set("Authorization", "Bearer dmoa_token")
	recorder = httptest.NewRecorder()
	e.ServeHTTP(recorder, request)
	require.Equal(t, nethttp.StatusNotFound, recorder.Code)
	require.Empty(t, recorder.Header().Get(echo.HeaderWWWAuthenticate))
}

type oauthMetadataStub struct {
	authority domain.OAuthAuthority
	baseURL   string
	baseErr   error
}

func (s *oauthMetadataStub) ResolveOAuthAuthority(context.Context) domain.OAuthAuthority {
	if s.authority.Mode == "" {
		if s.baseErr != nil {
			return domain.OAuthAuthority{Mode: domain.OAuthAuthorityUnavailable}
		}
		if s.baseURL == "" {
			return domain.OAuthAuthority{Mode: domain.OAuthAuthorityDormant}
		}
		return domain.OAuthAuthority{Mode: domain.OAuthAuthorityBuiltin, BaseURL: s.baseURL}
	}
	return s.authority
}

func (s *oauthMetadataStub) PublicBaseURL(context.Context) (string, error) {
	if s.baseErr != nil {
		return "", s.baseErr
	}
	if s.authority.BaseURL != "" {
		return s.authority.BaseURL, nil
	}
	return s.baseURL, nil
}
