package access

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
)

func TestResolveOAuthAuthorityFromPublicBase(t *testing.T) {
	cases := []struct {
		name   string
		base   string
		err    error
		mode   domain.OAuthAuthorityMode
		url    string
		reason string
	}{
		{"empty base is dormant", "", nil, domain.OAuthAuthorityDormant, "", OAuthAuthorityReasonPublicBaseURLMissing},
		{"https base is builtin", "https://memory.example.test/base/", nil, domain.OAuthAuthorityBuiltin, "https://memory.example.test/base", ""},
		{"root https base", "https://memory.example.test", nil, domain.OAuthAuthorityBuiltin, "https://memory.example.test", ""},
		{"loopback http base", "http://127.0.0.1:8080", nil, domain.OAuthAuthorityBuiltin, "http://127.0.0.1:8080", ""},
		{"localhost http base", "http://localhost:8080/", nil, domain.OAuthAuthorityBuiltin, "http://localhost:8080", ""},
		{"public http base", "http://memory.example.test", nil, domain.OAuthAuthorityUnavailable, "", OAuthAuthorityReasonPublicBaseURLInvalid},
		{"query in base", "https://memory.example.test/?x=1", nil, domain.OAuthAuthorityUnavailable, "", OAuthAuthorityReasonPublicBaseURLInvalid},
		{"empty query delimiter", "https://memory.example.test/base?", nil, domain.OAuthAuthorityUnavailable, "", OAuthAuthorityReasonPublicBaseURLInvalid},
		{"encoded segment", "https://memory.example.test/te%61ms", nil, domain.OAuthAuthorityUnavailable, "", OAuthAuthorityReasonPublicBaseURLInvalid},
		{"surrounding whitespace", " https://memory.example.test/ ", nil, domain.OAuthAuthorityUnavailable, "", OAuthAuthorityReasonPublicBaseURLInvalid},
		{"userinfo in base", "https://user@memory.example.test", nil, domain.OAuthAuthorityUnavailable, "", OAuthAuthorityReasonPublicBaseURLInvalid},
		{"relative base", "memory.example.test/base", nil, domain.OAuthAuthorityUnavailable, "", OAuthAuthorityReasonPublicBaseURLInvalid},
		{"config read error", "", errors.New("config unavailable"), domain.OAuthAuthorityUnavailable, "", OAuthAuthorityReasonPublicBaseURLInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &ssoRepositoryStub{t: t}
			service := NewSSOService(repo, SSOConfig{RuntimeConfig: ssoRuntimeConfigStub{cfg: SSORuntimeConfig{PublicBaseURL: tc.base}, err: tc.err}})
			authority := service.ResolveOAuthAuthority(t.Context())
			require.Equal(t, tc.mode, authority.Mode)
			require.Equal(t, tc.url, authority.BaseURL)
			require.Equal(t, tc.reason, authority.ReasonCode)
		})
	}

	repo := &ssoRepositoryStub{t: t, listProvidersErr: errors.New("database unavailable")}
	service := NewSSOService(repo, SSOConfig{RuntimeConfig: ssoRuntimeConfigStub{cfg: SSORuntimeConfig{PublicBaseURL: "https://memory.example.test"}}})
	authority := service.ResolveOAuthAuthority(t.Context())
	require.Equal(t, domain.OAuthAuthorityBuiltin, authority.Mode)
	require.Equal(t, "https://memory.example.test", authority.BaseURL)

	authority = (*SSOService)(nil).ResolveOAuthAuthority(t.Context())
	require.Equal(t, domain.OAuthAuthorityUnavailable, authority.Mode)
}

func TestResolveOAuthAuthorityWarnsWhenRuntimeConfigFails(t *testing.T) {
	var logs bytes.Buffer
	cause := errors.New("invalid app config: PUBLIC_BASE_URL path must be canonical, and segments may contain only letters, digits, '.', '_', '~' and '-'")
	service := NewSSOService(&ssoRepositoryStub{t: t}, SSOConfig{
		RuntimeConfig: ssoRuntimeConfigStub{err: cause},
		Logger:        observability.NewConsoleWithProtector(slog.LevelInfo, nil, &logs),
	})
	ctx := correlation.WithID(t.Context(), "corr-authority-config")

	authority := service.ResolveOAuthAuthority(ctx)
	require.Equal(t, domain.OAuthAuthorityUnavailable, authority.Mode)
	require.Equal(t, OAuthAuthorityReasonPublicBaseURLInvalid, authority.ReasonCode)

	var warnings []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record), line)
		if record["msg"] == "oauth authority runtime config failed" {
			warnings = append(warnings, record)
		}
	}
	require.Len(t, warnings, 1, logs.String())
	record := warnings[0]
	require.Equal(t, "WARN", record["level"])
	require.Equal(t, "oauth_discovery", record["stage"])
	require.Equal(t, OAuthAuthorityReasonPublicBaseURLInvalid, record["reason_code"])
	require.Equal(t, cause.Error(), record["error"])
	require.Equal(t, "corr-authority-config", record["correlation_id"])
}
