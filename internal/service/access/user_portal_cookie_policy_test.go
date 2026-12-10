package access

import (
	"bytes"
	"encoding/json"
	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestUserPortalCookiePolicyIsolatesMountsAndPreservesRoot(t *testing.T) {
	root := NewUserPortalCookiePolicy("")
	require.Equal(t, root, NewUserPortalCookiePolicy("/"))
	require.Equal(t, SSOSessionCookieName, root.SSOSessionName)
	require.Equal(t, "/", root.SSOPath)
	require.Equal(t, "/ui", root.SessionPath)
	lab := NewUserPortalCookiePolicy("/lab")
	require.Equal(t, "/lab", lab.SSOPath)
	require.Equal(t, "/lab/ui", lab.SessionPath)
	require.NotEqual(t, root.SSOSessionName, lab.SSOSessionName)
	require.NotEqual(t, NewUserPortalCookiePolicy("/sibling").SessionName, lab.SessionName)
	require.Equal(t, lab, NewUserPortalCookiePolicy("/lab"))
	for _, name := range []string{root.SessionName, root.SSOSessionName, lab.SessionName, lab.SSOSessionName} {
		require.True(t, IsUserPortalSessionCookieName(name))
	}
	require.False(t, IsUserPortalSessionCookieName(lab.CSRFName))
	require.False(t, IsUserPortalSessionCookieName(SSOSessionCookieName+"_not-a-suffix"))
}

func TestSharedPortalSSOBasesAndRedirects(t *testing.T) {
	svc := NewSSOService(nil, SSOConfig{UserPortalBasePath: "/lab"})
	cfg := SSORuntimeConfig{PublicBaseURL: "https://memory.example/lab"}
	require.NoError(t, svc.validatePortalBases(t.Context(), cfg, false))
	for _, base := range []string{"", "https://memory.example", "https://memory.example/other", "https://memory.example/lab?x=1"} {
		cfg.PublicBaseURL = base
		require.Error(t, svc.validatePortalBases(t.Context(), cfg, false))
	}
	require.Equal(t, "/lab/ui", svc.portalRedirectPath(""))
	require.Equal(t, "/lab/ui", svc.portalRedirectPath("/ui"))
	require.Equal(t, "/lab/ui", svc.portalRedirectPath("//evil.test"))
	require.Equal(t, "/lab/ui", svc.portalRedirectPath("/lab/ui/../../../sibling"))
	require.Equal(t, "/lab/ui/oauth/authorize?request=test", svc.portalRedirectPath("/lab/ui/oauth/authorize?request=test"))
	legacy := NewSSOService(nil, SSOConfig{})
	require.Equal(t, "/ui", legacy.portalRedirectPath(""))
	require.NoError(t, legacy.validatePortalBases(t.Context(), SSORuntimeConfig{}, true))
}

func TestSharedPortalOAuthMismatchDoesNotDisableKeyAuthority(t *testing.T) {
	svc := NewSSOService(&ssoRepositoryStub{t: t}, SSOConfig{UserPortalBasePath: "/lab", RuntimeConfig: ssoRuntimeConfigStub{cfg: SSORuntimeConfig{PublicBaseURL: "https://memory.example/lab", MCPPublicBaseURL: "https://memory.example/other"}}})
	require.Error(t, svc.ValidateOAuthSSOPortal(t.Context()))
	require.Equal(t, "builtin", string(svc.ResolveOAuthAuthority(t.Context()).Mode))
	require.Equal(t, "https://memory.example/other", svc.ResolveOAuthAuthority(t.Context()).BaseURL)
	require.NoError(t, svc.validatePortalBases(t.Context(), SSORuntimeConfig{PublicBaseURL: "https://memory.example/lab"}, false))
}

func TestPortalSSOBaseCompatibilityUsesRuntimeOwner(t *testing.T) {
	for _, tc := range []struct {
		name, mount, sso, issuer string
		compatible               bool
	}{
		{"legacy stripped issuer root portal", "", "https://memory.example", "https://memory.example/issuer", true},
		{"normalized shared base", "/lab", "https://MEMORY.example:443/lab", "https://memory.example/lab", true},
		{"equal root bases", "/lab", "https://memory.example", "https://memory.example", false},
		{"equal wrong mount bases", "/lab", "https://memory.example/other", "https://memory.example/other", false},
		{"sibling base", "/lab", "https://memory.example/lab", "https://memory.example/other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewSSOService(&ssoRepositoryStub{t: t}, SSOConfig{UserPortalBasePath: tc.mount, RuntimeConfig: ssoRuntimeConfigStub{cfg: SSORuntimeConfig{PublicBaseURL: tc.sso, MCPPublicBaseURL: tc.issuer}}})
			base, err := svc.PublicBaseURL(t.Context())
			require.NoError(t, err)
			require.NotEmpty(t, base)
			err = svc.ValidateOAuthSSOPortal(t.Context())
			if tc.compatible {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrSSOPortalBaseMismatch)
			}
			require.Equal(t, tc.compatible, svc.OAuthSSOBasesMatch(tc.issuer, tc.sso))
		})
	}
}

func TestPortalBaseMismatchProtectedDiagnostics(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn} {
		t.Run(level.String(), func(t *testing.T) {
			var logs bytes.Buffer
			secret := "portal-test-sensitive-value"
			svc := NewSSOService(&ssoRepositoryStub{t: t, consumableState: &domain.SSOOAuthState{StateHash: HashSSOToken(secret), RedirectPath: "/lab/ui", ExpiresAt: time.Now().Add(time.Minute)}}, SSOConfig{UserPortalBasePath: "/lab", PublicBaseURL: "https://memory.example/other", Logger: observability.NewConsoleWithProtector(level, observability.NewCredentialProtector(secret), &logs)})
			ctx := correlation.WithID(t.Context(), "corr-portal-mismatch")
			_, err := svc.CompleteLogin(ctx, secret, "provider-code-sensitive", "https://memory.example/lab/ui/api/sso/callback")
			require.ErrorIs(t, err, ErrSSOPortalBaseMismatch)
			warnings, outcomes := 0, 0
			for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
				var record map[string]any
				require.NoError(t, json.Unmarshal([]byte(line), &record))
				require.Equal(t, "corr-portal-mismatch", record["correlation_id"])
				if record["msg"] == "user portal public base mismatch" {
					warnings++
					require.Equal(t, "WARN", record["level"])
					require.Equal(t, "portal_base_mismatch", record["reason"])
					require.NotEmpty(t, record["corrective_action"])
					require.NotEmpty(t, record["settings"])
				}
				if record["msg"] == "sso_login_outcome" {
					outcomes++
					require.Equal(t, "portal_base_mismatch", record["reason"])
					require.Equal(t, "denied", record["outcome"])
				}
			}
			require.Equal(t, 1, warnings, logs.String())
			if level <= slog.LevelInfo {
				require.Equal(t, 1, outcomes)
			} else {
				require.Zero(t, outcomes)
			}
			require.NotContains(t, logs.String(), secret)
		})
	}
}

func TestPortalOAuthRedirectRecognitionUsesOnlyNavigationPath(t *testing.T) {
	svc := NewSSOService(nil, SSOConfig{UserPortalBasePath: "/lab"})
	for _, path := range []string{"/lab/ui/oauth/authorize?request=id", "/lab/ui/oauth/authorize/?request=id", "/other/ui/oauth/authorize?request=id", "/ui/oauth/authorize"} {
		require.True(t, svc.isPortalOAuthRedirect(path), path)
	}
	for _, path := range []string{"/lab/ui?redirect=/ui/oauth/authorize", "/lab/ui# /ui/oauth/authorize", "https://evil.example/ui/oauth/authorize", "//evil.example/ui/oauth/authorize", "/lab/../ui/oauth/authorize", "/lab/ui/oauth/authorize//"} {
		require.False(t, svc.isPortalOAuthRedirect(path), path)
	}
}

func TestPortalOAuthRedirectVariantsRejectBeforeLoginStateOrSession(t *testing.T) {
	for _, path := range []string{"/lab/ui/oauth/authorize/?request=id", "/other/ui/oauth/authorize?request=id"} {
		t.Run(path, func(t *testing.T) {
			repo := &ssoRepositoryStub{t: t, consumableState: &domain.SSOOAuthState{StateHash: HashSSOToken("state"), RedirectPath: path, ExpiresAt: time.Now().Add(time.Minute)}}
			svc := NewSSOService(repo, SSOConfig{UserPortalBasePath: "/lab", RuntimeConfig: ssoRuntimeConfigStub{cfg: SSORuntimeConfig{PublicBaseURL: "https://memory.example/lab", MCPPublicBaseURL: "https://memory.example/other"}}})
			_, err := svc.BeginLogin(t.Context(), uuid.New(), "https://memory.example/lab/ui/api/sso/callback", path)
			require.ErrorIs(t, err, ErrSSOPortalBaseMismatch)
			_, err = svc.CompleteLogin(t.Context(), "state", "code", "https://memory.example/lab/ui/api/sso/callback")
			require.ErrorIs(t, err, ErrSSOPortalBaseMismatch)
		})
	}
}
