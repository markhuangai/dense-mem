package http

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	access "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/stretchr/testify/require"
)

type recallControlFixture struct {
	controlAppConfigSvc
	written []string
	roles   []string
}

func (f *recallControlFixture) GetRecallSettings(context.Context) (*domain.RecallConfigSettings, error) {
	return &domain.RecallConfigSettings{}, f.getErr
}
func (f *recallControlFixture) UpdateRecallSettings(_ context.Context, v, role, _, _ string) (*domain.RecallConfigSettings, error) {
	f.written = append(f.written, v)
	f.roles = append(f.roles, role)
	return &domain.RecallConfigSettings{Effective: domain.RecallRuntimeConfig{MultiHopEnabled: v == "true"}}, f.updateErr
}

func (f *recallControlFixture) GetPromptCacheSettings(context.Context) (*domain.PromptCacheSettings, error) {
	return &domain.PromptCacheSettings{}, f.getErr
}
func (f *recallControlFixture) UpdatePromptCacheSettings(_ context.Context, v, role, _, _ string) (*domain.PromptCacheSettings, error) {
	f.written = append(f.written, v)
	f.roles = append(f.roles, role)
	return &domain.PromptCacheSettings{}, f.updateErr
}

func (f *recallControlFixture) GetAuditLogSettings(context.Context) (*domain.AuditLogSettings, error) {
	return &domain.AuditLogSettings{}, f.getErr
}
func (f *recallControlFixture) UpdateAuditLogSettings(_ context.Context, v, role, _, _ string) (*domain.AuditLogSettings, error) {
	f.written = append(f.written, v)
	f.roles = append(f.roles, role)
	return &domain.AuditLogSettings{}, f.updateErr
}

func TestControlRecallRequiresControlAuthenticationAndExactCanonicalBody(t *testing.T) {
	fixture := &recallControlFixture{}
	sessions := &tokenSessionHTTPRepository{controlIdentityHTTPRepository: newControlIdentityHTTPRepository(), sessions: make(map[string]struct {
		csrfHash string
		expires  time.Time
	})}
	authority := access.NewControlIdentityService(sessions, nil, access.ControlIdentityConfig{})
	e, err := NewControlPortalServerWithServices(&config.Config{ControlPortalToken: "control-fixture"}, nil, nil, nil,
		ControlPortalServices{Config: fixture, ControlIdentity: authority}, HealthConfig{}, nil, nil)
	require.NoError(t, err)
	endpoint := "http://control.example/control/api/config/recall"
	const patch = `{"items":[{"key":"RECALL_MULTI_HOP_ENABLED","value":"false"}]}`
	request := func(method, body, token string, cookie *http.Cookie, csrf string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, endpoint, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		if csrf != "" {
			req.Header.Set(access.ControlCSRFHeaderName, csrf)
		}
		r := httptest.NewRecorder()
		e.ServeHTTP(r, req)
		return r
	}
	for _, method := range []string{"GET", "PATCH"} {
		for _, credential := range []string{"", "ordinary-team-fixture"} {
			require.Equal(t, http.StatusUnauthorized, request(method, patch, credential, nil, "").Code)
		}
	}
	for _, bad := range []string{
		"", "null", "{}", `{"items":[]}`, `{"items":null}`,
		`{"items":[{"key":"RECALL_MULTI_HOP_ENABLED","value":"false"},{"key":"RECALL_MULTI_HOP_ENABLED","value":"true"}]}`,
		`{"items":[],"items":[{"key":"RECALL_MULTI_HOP_ENABLED","value":"true"}]}`,
		strings.Replace(patch, `"items"`, `"ITEMS"`, 1), strings.Replace(patch, `"key"`, `"Key"`, 1), strings.Replace(patch, `"value"`, `"Value"`, 1),
		strings.Replace(patch, `"value"`, `"value":"true","value"`, 1), strings.Replace(patch, `"key"`, `"key":"x","Key"`, 1),
		strings.Replace(patch, `"false"`, `true`, 1), strings.Replace(patch, `"false"`, `null`, 1), strings.Replace(patch, `"false"`, `1`, 1),
		strings.Replace(patch, `"false"`, `"FALSE"`, 1), strings.Replace(patch, `"false"`, `" false "`, 1),
		strings.Replace(patch, `"false"`, `""`, 1), strings.Replace(patch, `"false"`, `"false","extra":"do-not-echo"`, 1),
		strings.Replace(patch, "RECALL_MULTI_HOP_ENABLED", "recall_multi_hop_enabled", 1), strings.Replace(patch, "RECALL_MULTI_HOP_ENABLED", "update_time", 1), patch + " {}",
	} {
		r := request("PATCH", bad, "control-fixture", nil, "")
		require.Equal(t, http.StatusUnprocessableEntity, r.Code, bad)
		require.NotContains(t, r.Body.String(), "do-not-echo")
	}
	require.Empty(t, fixture.written)
	login := httptest.NewRequest("POST", "http://control.example/control/auth/session", nil)
	login.Header.Set("Origin", "http://control.example")
	login.Header.Set("X-Control-Portal-Token", "control-fixture")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, login)
	require.Equal(t, http.StatusNoContent, rec.Code)
	var session *http.Cookie
	var csrf string
	for _, c := range rec.Result().Cookies() {
		if c.Value != "" {
			switch c.Name {
			case access.ControlSessionCookieName:
				session = c
			case access.ControlCSRFCookieName:
				csrf = c.Value
			}
		}
	}
	require.NotNil(t, session)
	require.NotEmpty(t, csrf)
	require.Equal(t, http.StatusOK, request("GET", "", "", session, "").Code)
	require.Equal(t, http.StatusUnauthorized, request("PATCH", patch, "", session, "").Code)
	require.Equal(t, http.StatusUnauthorized, request("PATCH", patch, "", session, "bad").Code)
	require.Empty(t, fixture.written)
	require.Equal(t, http.StatusOK, request("PATCH", patch, "", session, csrf).Code)
	require.Equal(t, http.StatusOK, request("PATCH", strings.Replace(patch, `"false"`, `"true"`, 1), "control-fixture", nil, "").Code)
	require.Equal(t, []string{"false", "true"}, fixture.written)
	require.Equal(t, []string{"control", "control"}, fixture.roles)
	endpoint = "http://control.example/control/api/config/prompt-cache"
	cachePatch := strings.ReplaceAll(patch, "RECALL_MULTI_HOP_ENABLED", "PROMPT_CACHE_ENABLED")
	for _, bad := range []string{patch, cachePatch + " {}", strings.Replace(cachePatch, `"key"`, `"key":"x","key"`, 1), strings.Replace(cachePatch, `"false"`, `null`, 1)} {
		require.Equal(t, http.StatusUnprocessableEntity, request("PATCH", bad, "control-fixture", nil, "").Code)
	}
	require.Equal(t, http.StatusUnauthorized, request("GET", "", "", nil, "").Code)
	require.Equal(t, http.StatusUnauthorized, request("PATCH", cachePatch, "", session, "").Code)
	require.Equal(t, http.StatusUnauthorized, request("PATCH", cachePatch, "", session, "bad").Code)
	require.Equal(t, http.StatusOK, request("GET", "", "", session, "").Code)
	require.Equal(t, http.StatusOK, request("PATCH", cachePatch, "", session, csrf).Code)
	require.Equal(t, []string{"false", "true", "false"}, fixture.written)
	require.Equal(t, "control", fixture.roles[2])
	endpoint = "http://control.example/control/api/config/audit-logs"
	const reset = `{"items":[{"key":"AUDIT_LOG_RETENTION_DAYS","value":""}]}`
	for _, bad := range []string{
		strings.Replace(reset, `"value":""`, `"value":null`, 1),
		strings.Replace(reset, `,"value":""`, "", 1),
		strings.Replace(reset, `"value"`, `"Value"`, 1),
		strings.Replace(reset, `"value"`, `"value":"90","value"`, 1),
		strings.Replace(reset, `"key"`, `"unknown":"private-canary","key"`, 1),
		strings.Replace(reset, "AUDIT_LOG", "OPERATION_LOG", 1),
		reset + " {}",
	} {
		r := request("PATCH", bad, "control-fixture", nil, "")
		require.Equal(t, http.StatusUnprocessableEntity, r.Code, bad)
		require.NotContains(t, r.Body.String(), "private-canary")
	}
	require.Equal(t, http.StatusUnauthorized, request("GET", "", "ordinary-team-fixture", nil, "").Code)
	require.Equal(t, http.StatusUnauthorized, request("PATCH", reset, "", session, "bad").Code)
	require.Equal(t, http.StatusOK, request("GET", "", "", session, "").Code)
	require.Equal(t, http.StatusOK, request("PATCH", reset, "", session, csrf).Code)
	require.Equal(t, []string{"false", "true", "false", ""}, fixture.written)
	endpoint = "http://control.example/control/api/config/recall"
	fixture.getErr = errors.New("synthetic-db-detail")
	fixture.updateErr = fixture.getErr
	for _, method := range []string{"GET", "PATCH"} {
		r := request(method, patch, "control-fixture", nil, "")
		require.Equal(t, http.StatusServiceUnavailable, r.Code)
		require.NotContains(t, r.Body.String(), "synthetic-db-detail")
	}
}
