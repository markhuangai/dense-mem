package http

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/markhuangai/dense-mem/internal/requestctx"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
)

type recordingSecurity struct {
	calls   int
	surface string
	reason  string
	request *domain.SecurityAuthFailureRequest
	secrets []string
}

func (r *recordingSecurity) CheckBan(context.Context, string) (*domain.SecurityIPBan, error) {
	return nil, nil
}

func (r *recordingSecurity) RecordAuthFailure(ctx context.Context, _, surface, reason string, request *domain.SecurityAuthFailureRequest) (*domain.SecurityIPBan, error) {
	r.calls++
	r.surface, r.reason, r.request = surface, reason, request
	r.secrets = requestctx.AuthenticationSecretsFromContext(ctx)
	return nil, nil
}

func oauthConsentRequest(method, target, body string) *nethttp.Request {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.AddCookie(&nethttp.Cookie{Name: OAuthBrowserCookieName, Value: "binding-secret"})
	req.Header.Set(OAuthConsentCSRFHeader, "consent-csrf")
	if body != "" {
		req.Header.Set(echo.HeaderContentType, "application/json")
	}
	return req
}

func decodeConsentData(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var envelope map[string]map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &envelope), rec.Body.String())
	require.Contains(t, envelope, "data")
	return envelope["data"]
}

func requireConsentErrorCode(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	require.Equal(t, status, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"code":"`+code+`"`)
}

func TestOAuthConsentLoadReturnsContractEnvelope(t *testing.T) {
	server := newOAuthASTestServer(t, domain.OAuthAuthorityBuiltin)
	expires := time.Date(2026, 11, 29, 16, 0, 0, 0, time.UTC)
	server.service.consentView = &accessservice.OAuthConsentView{
		RequestID:       "request-id",
		Client:          accessservice.OAuthConsentClient{ClientID: "dmc_client", ClientName: "Claude", RegistrationKind: "dcr", RedirectURI: "http://127.0.0.1:33418/callback"},
		Resource:        oauthTestIssuer + "/mcp/c/team-a",
		ResourceKind:    domain.OAuthResourceAlias,
		ConnectionAlias: "team-a",
		ExpiresAt:       expires,
		CSRFToken:       "minted-csrf",
	}
	rec := server.serve(oauthConsentRequest(nethttp.MethodGet, "/oauth/requests/request-id", ""))
	require.Equal(t, nethttp.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, "DENY", rec.Header().Get(echo.HeaderXFrameOptions))
	require.Equal(t, "frame-ancestors 'none'; default-src 'self'", rec.Header().Get(echo.HeaderContentSecurityPolicy))
	require.Equal(t, "nosniff", rec.Header().Get(echo.HeaderXContentTypeOptions))
	require.Equal(t, "no-store", rec.Header().Get(echo.HeaderCacheControl))
	require.Empty(t, rec.Header().Get(echo.HeaderAccessControlAllowOrigin))
	require.Equal(t, map[string]any{
		"request_id":       "request-id",
		"client":           map[string]any{"client_id": "dmc_client", "client_name": "Claude", "registration_kind": "dcr", "redirect_uri": "http://127.0.0.1:33418/callback"},
		"resource":         oauthTestIssuer + "/mcp/c/team-a",
		"resource_kind":    "alias",
		"connection_alias": "team-a",
		"requested_scopes": []any{},
		"expires_at":       "2026-11-29T16:00:00Z",
		"csrf_token":       "minted-csrf",
		"sso_providers":    []any{map[string]any{"id": "44444444-4444-4444-8444-444444444444", "name": "Entra"}},
	}, decodeConsentData(t, rec))
	require.Equal(t, []string{"request-id", "binding-secret"}, server.service.consentArgs)

	server.service.consentView.Resource = oauthTestIssuer + "/mcp"
	server.service.consentView.ResourceKind = domain.OAuthResourceDefault
	server.service.consentView.ConnectionAlias = ""
	data := decodeConsentData(t, server.serve(oauthConsentRequest(nethttp.MethodGet, "/oauth/requests/request-id", "")))
	require.Nil(t, data["connection_alias"])
	require.NotContains(t, data, "locked_team_id")

	// The service returns an empty, non-nil slice when no scope was requested.
	// It must still encode as an array: null crashed the consent page.
	server.service.consentView.RequestedScopes = []string{}
	data = decodeConsentData(t, server.serve(oauthConsentRequest(nethttp.MethodGet, "/oauth/requests/request-id", "")))
	require.Equal(t, []any{}, data["requested_scopes"])
}

func TestOAuthConsentRejectsForeignBrowserCrossSiteAndCSRF(t *testing.T) {
	server := newOAuthASTestServer(t, domain.OAuthAuthorityBuiltin)

	missing := httptest.NewRequest(nethttp.MethodGet, "/oauth/requests/request-id", nil)
	requireConsentErrorCode(t, server.serve(missing), nethttp.StatusBadRequest, "VALIDATION_ERROR")

	crossSite := oauthConsentRequest(nethttp.MethodPost, "/oauth/requests/request-id/deny", "")
	crossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	requireConsentErrorCode(t, server.serve(crossSite), nethttp.StatusForbidden, "FORBIDDEN")
	require.NotNil(t, server.logs.find("warn", "reason_code", "cross_site_blocked"))
	require.Zero(t, server.service.calls)

	server.service.consentErr = accessservice.ErrOAuthRequestInvalid
	requireConsentErrorCode(t, server.serve(oauthConsentRequest(nethttp.MethodGet, "/oauth/requests/expired", "")), nethttp.StatusBadRequest, "VALIDATION_ERROR")

	server.service.consentErr = accessservice.ErrOAuthCSRFInvalid
	requireConsentErrorCode(t, server.serve(oauthConsentRequest(nethttp.MethodPost, "/oauth/requests/request-id/deny", "")), nethttp.StatusForbidden, "FORBIDDEN")
	// The service logs mapped consent rejections with their specific reason;
	// the handler must not add a second, conflicting record.
	require.Nil(t, server.logs.find("warn", "reason_code", "csrf_invalid"), server.logs.dump())

	server.service.consentErr = errors.New("unexpected consent failure")
	requireConsentErrorCode(t, server.serve(oauthConsentRequest(nethttp.MethodPost, "/oauth/requests/request-id/deny", "")), nethttp.StatusInternalServerError, "INTERNAL_ERROR")
	record := server.logs.find("error", "reason_code", "internal_error")
	require.NotNil(t, record, server.logs.dump())
	require.Equal(t, "oauth_consent_auth", record.attrs["stage"])
	require.Equal(t, accessservice.HashSSOToken("request-id"), record.attrs["auth_request_id"])
	require.Contains(t, record.secrets, "consent-csrf")
	require.Contains(t, record.secrets, "binding-secret")
}

// encoding/json binds case-variant keys such as "TEAM_KEY" to the team_key
// field, and the case-sensitive duplicate check accepts them as distinct.
// Every bound value must be protected in the captured auth-failure body.
func TestOAuthConsentKeyFailureProtectsCaseVariantKeys(t *testing.T) {
	server := newOAuthASTestServer(t, domain.OAuthAuthorityBuiltin)
	server.service.consentErr = accessservice.ErrOAuthKeyInvalid
	const firstKey, lastKey = "dm_casevariantfirstkeyvalue", "dm_casevariantlastkeyvalue"
	body := `{"TEAM_KEY":"` + firstKey + `","Team_Key":"` + lastKey + `"}`
	req := oauthConsentRequest(nethttp.MethodPost, "/oauth/requests/request-id/preview-key", body)
	req.ContentLength = int64(len(body))
	requireConsentErrorCode(t, server.serve(req), nethttp.StatusUnauthorized, "AUTH_INVALID")
	require.Equal(t, lastKey, server.service.previewKey, "the decoder keeps the last case variant")
	require.Equal(t, 1, server.security.calls)
	encoded, err := json.Marshal(server.security.request)
	require.NoError(t, err)
	protected, state := observability.NewCredentialProtector().ProtectDiagnosticBytes(encoded, 1<<20, server.security.secrets...)
	require.Equal(t, observability.CredentialProtectionAvailable, state)
	require.NotContains(t, string(protected), firstKey)
	require.NotContains(t, string(protected), lastKey)
}

func TestOAuthConsentPreviewKey(t *testing.T) {
	server := newOAuthASTestServer(t, domain.OAuthAuthorityBuiltin)
	const teamKey = "dm_previewkeysecretvalue"
	rec := server.serve(oauthConsentRequest(nethttp.MethodPost, "/oauth/requests/request-id/preview-key", `{"team_key":"`+teamKey+`"}`))
	require.Equal(t, nethttp.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, map[string]any{
		"team_id": "11111111-1111-4111-8111-111111111111", "team_name": "Team A", "credential_name": "laptop", "role": "member", "personal": false, "read_owner_notes": false, "preview_id": "22222222-2222-4222-8222-222222222222",
		"scopes": []any{"read"}, "private_memory": true, "team_shared_access": "read",
	}, decodeConsentData(t, rec))
	require.Equal(t, teamKey, server.service.previewKey)
	require.Equal(t, []string{"request-id", "binding-secret", "consent-csrf"}, server.service.consentArgs)

	server.service.consentErr = accessservice.ErrOAuthKeyInvalid
	req := oauthConsentRequest(nethttp.MethodPost, "/oauth/requests/request-id/preview-key", `{"team_key":"`+teamKey+`"}`)
	req.ContentLength = int64(len(`{"team_key":"` + teamKey + `"}`))
	requireConsentErrorCode(t, server.serve(req), nethttp.StatusUnauthorized, "AUTH_INVALID")
	require.Equal(t, 1, server.security.calls)
	require.Equal(t, "oauth", server.security.surface)
	require.Equal(t, "OAUTH_CONSENT_KEY_INVALID", server.security.reason)
	for _, secret := range []string{teamKey, "binding-secret", "consent-csrf", "request-id"} {
		require.Contains(t, server.security.secrets, secret)
	}
	encoded, err := json.Marshal(server.security.request)
	require.NoError(t, err)
	protected, state := observability.NewCredentialProtector().ProtectDiagnosticBytes(encoded, 1<<20, server.security.secrets...)
	require.Equal(t, observability.CredentialProtectionAvailable, state)
	require.NotContains(t, string(protected), teamKey)
	require.NotContains(t, string(protected), "binding-secret")
	require.Nil(t, server.logs.find("warn", "reason_code", "key_invalid"), "the service owns the key_invalid record")

	server.service.consentErr = accessservice.ErrOAuthConsentDenied
	rec = server.serve(oauthConsentRequest(nethttp.MethodPost, "/oauth/requests/request-id/preview-key", `{"team_key":"`+teamKey+`"}`))
	requireConsentErrorCode(t, rec, nethttp.StatusForbidden, "FORBIDDEN")
	require.Contains(t, rec.Body.String(), oauthConsentDeniedMessage)
	require.Equal(t, 1, server.security.calls, "a valid key for another team is not an authentication failure")

	rec = server.serve(oauthConsentRequest(nethttp.MethodPost, "/oauth/requests/request-id/preview-key", `{"team_key":"x","extra":true}`))
	requireConsentErrorCode(t, rec, nethttp.StatusUnprocessableEntity, "VALIDATION_ERROR")
}

func TestOAuthConsentApproveAndDeny(t *testing.T) {
	server := newOAuthASTestServer(t, domain.OAuthAuthorityBuiltin)
	server.service.redirectURL = "http://127.0.0.1:33418/callback?code=issued-code-secret&state=s1&iss=" + oauthTestIssuer

	rec := server.serve(oauthConsentRequest(nethttp.MethodPost, "/oauth/requests/request-id/approve", `{"method":"team_key","team_key":"dm_approvekey"}`))
	require.Equal(t, nethttp.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, map[string]any{"redirect_url": server.service.redirectURL}, decodeConsentData(t, rec))
	require.Equal(t, accessservice.OAuthApproval{Method: "team_key", TeamKey: "dm_approvekey"}, server.service.approval)
	record := server.logs.find("info", "stage", "oauth_consent_approve")
	require.NotNil(t, record)
	require.Contains(t, record.secrets, "issued-code-secret")
	for _, value := range record.attrs {
		require.NotContains(t, value, "issued-code-secret")
	}

	calls := server.service.calls
	rec = server.serve(oauthConsentRequest(nethttp.MethodPost, "/oauth/requests/request-id/approve", `{"method":"sso","team_id":"33333333-3333-4333-8333-333333333333"}`))
	requireConsentErrorCode(t, rec, nethttp.StatusUnauthorized, "AUTH_MISSING")
	require.Equal(t, calls, server.service.calls)

	req := oauthConsentRequest(nethttp.MethodPost, "/oauth/requests/request-id/approve", `{"method":"sso","team_id":"33333333-3333-4333-8333-333333333333"}`)
	req.AddCookie(&nethttp.Cookie{Name: accessservice.SSOSessionCookieName, Value: "sso-session-secret"})
	req.Header.Set(accessservice.SSOCSRFHeaderName, "sso-csrf-secret")
	rec = server.serve(req)
	require.Equal(t, nethttp.StatusOK, rec.Code, rec.Body.String())
	teamID := uuid.MustParse("33333333-3333-4333-8333-333333333333")
	require.Equal(t, accessservice.OAuthApproval{Method: "sso", SSOSessionToken: "sso-session-secret", SSOCSRFToken: "sso-csrf-secret", TeamID: &teamID}, server.service.approval)

	for _, body := range []string{`{"method":"password"}`, `{"method":"sso","team_id":"33333333-3333-4333-8333-333333333333","team_key":"x"}`} {
		rec = server.serve(oauthConsentRequest(nethttp.MethodPost, "/oauth/requests/request-id/approve", body))
		requireConsentErrorCode(t, rec, nethttp.StatusUnprocessableEntity, "VALIDATION_ERROR")
	}

	server.service.redirectURL = "http://127.0.0.1:33418/callback?error=access_denied&state=s1"
	rec = server.serve(oauthConsentRequest(nethttp.MethodPost, "/oauth/requests/request-id/deny", ""))
	require.Equal(t, nethttp.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, map[string]any{"redirect_url": server.service.redirectURL}, decodeConsentData(t, rec))
	require.NotNil(t, server.logs.find("info", "stage", "oauth_consent_deny"))
}

func TestOAuthConsentSSOOptions(t *testing.T) {
	server := newOAuthASTestServer(t, domain.OAuthAuthorityBuiltin)
	requireConsentErrorCode(t, server.serve(oauthConsentRequest(nethttp.MethodGet, "/oauth/requests/request-id/sso", "")), nethttp.StatusUnauthorized, "AUTH_MISSING")
	require.Zero(t, server.service.calls)

	req := oauthConsentRequest(nethttp.MethodGet, "/oauth/requests/request-id/sso", "")
	req.AddCookie(&nethttp.Cookie{Name: accessservice.SSOSessionCookieName, Value: "sso-session-secret"})
	rec := server.serve(req)
	require.Equal(t, nethttp.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, map[string]any{
		"provider_id": "22222222-2222-4222-8222-222222222222", "display_name": "Ada", "email": "ada@example.test",
		"teams": []any{map[string]any{"team_id": "33333333-3333-4333-8333-333333333333", "team_name": "Team B", "role": "manager", "scopes": []any{"read", "write"}, "team_shared_access": "write"}},
	}, decodeConsentData(t, rec))
	require.Equal(t, []string{"request-id", "binding-secret", "consent-csrf", "sso-session-secret"}, server.service.consentArgs)

	server.service.consentErr = accessservice.ErrOAuthSSOSessionRequired
	req = oauthConsentRequest(nethttp.MethodGet, "/oauth/requests/request-id/sso", "")
	req.AddCookie(&nethttp.Cookie{Name: accessservice.SSOSessionCookieName, Value: "expired-session"})
	requireConsentErrorCode(t, server.serve(req), nethttp.StatusUnauthorized, "AUTH_MISSING")
}

func TestOAuthConsentProviderListFailureLeavesKeyConsentAvailable(t *testing.T) {
	e := echo.New()
	e.HTTPErrorHandler = httperr.ErrorHandler
	service := &fakeOAuthAS{authority: domain.OAuthAuthority{Mode: domain.OAuthAuthorityBuiltin, BaseURL: oauthTestIssuer},
		consentView: &accessservice.OAuthConsentView{RequestID: "request-id", CSRFToken: "csrf", Resource: oauthTestIssuer + "/mcp"}}
	logs := &oauthLogRecorder{}
	RegisterOAuthAuthorizationServerRoutes(e, OAuthASRouteDeps{Service: service, Logger: logs,
		Browser: fakeOAuthBrowser{secure: true, providersErr: errors.New("private fixture failure")}})
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, oauthConsentRequest(nethttp.MethodGet, "/oauth/requests/request-id", ""))
	require.Equal(t, nethttp.StatusOK, rec.Code)
	data := decodeConsentData(t, rec)
	require.Equal(t, true, data["sso_unavailable"])
	require.Empty(t, data["sso_providers"])
	require.Equal(t, "csrf", data["csrf_token"])
	require.NotContains(t, rec.Body.String(), "private fixture failure")
	require.NotNil(t, logs.find("warn", "reason_code", "provider_list_unavailable"))
}
