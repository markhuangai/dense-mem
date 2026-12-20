package http

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/markhuangai/dense-mem/internal/httperr"
	access "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/service/onboarding"
	"github.com/stretchr/testify/require"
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
