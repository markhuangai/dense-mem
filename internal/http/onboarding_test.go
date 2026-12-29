package http

import (
	"context"
	"encoding/json"
	nethttp "net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/httperr"
	access "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/service/onboarding"
	"github.com/markhuangai/dense-mem/internal/storage/inmem"
)

type countingOnboardingProbe struct{ calls int }

func (p *countingOnboardingProbe) Run(context.Context) onboarding.ProbeResult {
	p.calls++
	return onboarding.ProbeResult{RunID: "verified-fixture"}
}

func TestOnboardingProviderTestRequiresExplicitAuthorizedEmptyObject(t *testing.T) {
	const token = "fixture-onboarding-control"
	sessions := &tokenSessionHTTPRepository{controlIdentityHTTPRepository: newControlIdentityHTTPRepository(), sessions: make(map[string]struct {
		csrfHash string
		expires  time.Time
	})}
	identity := access.NewControlIdentityService(sessions, nil, access.ControlIdentityConfig{ControlToken: token})
	session, err := identity.CreateTokenSession(t.Context(), token)
	require.NoError(t, err)
	e := echo.New()
	e.HTTPErrorHandler = httperr.ErrorHandler
	api := e.Group("/control/api", controlPortalMiddleware(token, nil, identity))
	probe := &countingOnboardingProbe{}
	registerControlOnboarding(api, &access.OnboardingService{}, probe)
	for _, tc := range []struct {
		method, path, body, auth string
		cookie, csrf             bool
		code, wantCalls          int
	}{
		{"GET", "/onboarding", "", "", false, false, 401, 0},
		{"GET", "/onboarding", "", "Bearer " + token, false, false, 503, 0},
		{"POST", "/onboarding/provider-test", "{}", "", false, false, 401, 0},
		{"POST", "/onboarding/provider-test", "{}", "", true, false, 401, 0},
		{"POST", "/onboarding/provider-test", "null", "Bearer " + token, false, false, 422, 0},
		{"POST", "/onboarding/provider-test", "[]", "Bearer " + token, false, false, 422, 0},
		{"POST", "/onboarding/provider-test", "{} {}", "Bearer " + token, false, false, 422, 0},
		{"POST", "/onboarding/provider-test", "{\"url\":\"http://example.invalid\"}", "Bearer " + token, false, false, 422, 0},
		{"POST", "/onboarding/provider-test?team_id=" + uuid.NewString(), "{}", "Bearer " + token, false, false, 422, 0},
		{"POST", "/onboarding/provider-test", "{ }", "", true, true, 200, 1},
		{"POST", "/onboarding/provider-test", "{}", "Bearer " + token, false, false, 200, 2},
	} {
		req := httptest.NewRequest(tc.method, "/control/api"+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		if tc.cookie {
			req.Header.Set("Cookie", access.ControlSessionCookieName+"="+session.SessionToken)
		}
		if tc.csrf {
			req.Header.Set(access.ControlCSRFHeaderName, session.CSRFToken)
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, tc.code, rec.Code)
		require.Equal(t, tc.wantCalls, probe.calls)
		require.False(t, strings.Contains(rec.Body.String(), token))
		if tc.code == 200 {
			require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			require.Contains(t, rec.Body.String(), "verified-fixture")
		}
	}
}

func TestOnboardingSelectionRejectsAmbiguousOrUnknownSelectors(t *testing.T) {
	id := uuid.New()
	e := echo.New()
	for _, tc := range []struct {
		query    string
		allow    bool
		validity bool
		want     uuid.UUID
	}{
		{"", false, true, uuid.Nil},
		{"team_id=" + id.String(), true, true, id},
		{"team_id=" + id.String(), false, false, uuid.Nil},
		{"team_id=" + id.String() + "&team_id=" + id.String(), true, false, uuid.Nil},
		{"team_id=&scope=read", true, false, uuid.Nil},
		{"team_id=%", true, false, uuid.Nil},
		{"team_id=" + uuid.Nil.String(), true, false, uuid.Nil},
		{"profile_id=" + id.String(), true, false, uuid.Nil},
	} {
		c := e.NewContext(httptest.NewRequest("GET", "/onboarding?"+tc.query, nil), httptest.NewRecorder())
		out, err := onboardingSelection(c, tc.allow)
		require.Equal(t, tc.validity, err == nil)
		require.Equal(t, tc.want, out)
	}
}

type onboardingReadFixture struct {
	settings access.OnboardingSettings
	keyReads []uuid.UUID
}

func (f *onboardingReadFixture) ReadOnboardingSettings(context.Context) (access.OnboardingSettings, error) {
	return f.settings, nil
}

func (f *onboardingReadFixture) CountActiveKeys(_ context.Context, teamID uuid.UUID) (int64, error) {
	f.keyReads = append(f.keyReads, teamID)
	return 1, nil
}

func TestOnboardingAuthenticatedReadsAreNoStoreAndDoNotProbe(t *testing.T) {
	const controlToken = "fixture-onboarding-read"
	teamID := uuid.New()
	teams := &controlProfileSvc{profiles: []*domain.Team{{ID: teamID, Status: "active"}}}
	inputs := &onboardingReadFixture{settings: access.OnboardingSettings{
		PublicBaseURL: "https://memory.example.test",
		VerifiedAt:    time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
	}}
	status := &access.OnboardingService{Teams: teams, Keys: inputs, Settings: inputs}
	cfg := &config.Config{HTTPMaxBodyBytes: 1048576, RateLimitPerMinute: 100}
	e := NewServer(*cfg, nil, HealthConfig{})
	probe := &countingOnboardingProbe{}
	registerControlOnboarding(e.Group("/control/api", controlPortalMiddleware(controlToken, nil)), status, probe)

	key, rawKey := userPortalTestKey(t, teamID, uuid.New(), "Portal fixture", []string{"read"})
	key.Role = access.CredentialRoleMember
	RegisterUserPortal(e, UserPortalDeps{
		CredentialRepo: &userPortalAuthRepo{key: key},
		TeamSvc:        teams,
		CredentialSvc:  &userPortalKeySvc{keys: []*domain.Credential{key}},
		RateLimitSvc:   access.NewRateLimitService(inmem.NewInMemoryRateLimitStore()),
		Config:         cfg, CredentialVerifier: crypto.NewArgon2Verifier(0), CredentialLookupPrefixes: crypto.GetLookupPrefixes,
		Onboarding: status,
	})

	read := func(path, credential string) []byte {
		req := httptest.NewRequest(nethttp.MethodGet, path, nil)
		req.Header.Set(echo.HeaderAuthorization, "Bearer "+credential)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, nethttp.StatusOK, rec.Code, path)
		require.Equal(t, "no-store", rec.Header().Get(echo.HeaderCacheControl))
		require.Zero(t, probe.calls)
		require.False(t, strings.Contains(rec.Body.String(), credential), "onboarding response echoed the request credential")
		var envelope map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &envelope))
		require.Contains(t, envelope, "data")
		return envelope["data"]
	}
	var control access.ControlOnboarding
	require.NoError(t, json.Unmarshal(read("/control/api/onboarding?team_id="+teamID.String(), controlToken), &control))
	require.Equal(t, "control_token", control.Viewer)
	require.Equal(t, "active", control.Selection)
	require.GreaterOrEqual(t, len(control.Steps), 3)
	require.Equal(t, "active_key_present", control.Steps[1].Reason)
	require.Equal(t, "provider_not_tested", control.Steps[2].Reason)

	var user access.UserOnboarding
	body := read("/ui/api/onboarding", rawKey)
	require.NoError(t, json.Unmarshal(body, &user))
	// Older browsers check contract before dereferencing requests. Retire both together.
	var wire struct{ Connection map[string]json.RawMessage }
	require.NoError(t, json.Unmarshal(body, &wire))
	require.Contains(t, wire.Connection, "resource")
	require.NotContains(t, wire.Connection, "contract")
	require.NotContains(t, wire.Connection, "requests")
	require.Equal(t, "key", user.Viewer)
	require.Equal(t, "https://memory.example.test/mcp", user.Connection.Resource)
	require.False(t, user.CanRotateKey)
	require.Equal(t, []uuid.UUID{teamID}, inputs.keyReads)
}
