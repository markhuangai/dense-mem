package access

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
)

func TestResolveOAuthAuthorityWithoutExternalProviders(t *testing.T) {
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
		{"userinfo in base", "https://user@memory.example.test", nil, domain.OAuthAuthorityUnavailable, "", OAuthAuthorityReasonPublicBaseURLInvalid},
		{"relative base", "memory.example.test/base", nil, domain.OAuthAuthorityUnavailable, "", OAuthAuthorityReasonPublicBaseURLInvalid},
		{"config read error", "", errors.New("config unavailable"), domain.OAuthAuthorityUnavailable, "", OAuthAuthorityReasonPublicBaseURLInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &ssoRepositoryStub{t: t}
			service := NewSSOService(repo, SSOConfig{RuntimeConfig: ssoRuntimeConfigStub{cfg: SSORuntimeConfig{MCPPublicBaseURL: tc.base}, err: tc.err}})
			authority := service.ResolveOAuthAuthority(t.Context())
			require.Equal(t, tc.mode, authority.Mode)
			require.Equal(t, tc.url, authority.BaseURL)
			require.Equal(t, tc.reason, authority.ReasonCode)
		})
	}

	repo := &ssoRepositoryStub{t: t, listProvidersErr: errors.New("database unavailable")}
	service := NewSSOService(repo, SSOConfig{RuntimeConfig: ssoRuntimeConfigStub{cfg: SSORuntimeConfig{MCPPublicBaseURL: "https://memory.example.test"}}})
	authority := service.ResolveOAuthAuthority(t.Context())
	require.Equal(t, domain.OAuthAuthorityUnavailable, authority.Mode)
	require.Equal(t, OAuthAuthorityReasonProviderListUnavailable, authority.ReasonCode)

	authority = (*SSOService)(nil).ResolveOAuthAuthority(t.Context())
	require.Equal(t, domain.OAuthAuthorityUnavailable, authority.Mode)
}

func TestResolveOAuthAuthorityPrefersExternalAndNeverFallsBackFromCorruption(t *testing.T) {
	fixture := newSSOOAuthFixture(t)
	fixture.service.runtimeConfigSource = ssoRuntimeConfigStub{cfg: SSORuntimeConfig{MCPPublicBaseURL: "https://memory.example.test/"}}

	authority := fixture.service.ResolveOAuthAuthority(t.Context())
	require.Equal(t, domain.OAuthAuthorityExternal, authority.Mode)
	require.Equal(t, "https://memory.example.test", authority.BaseURL)
	metadata, err := fixture.service.OAuthProtectedResourceMetadata(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{fixture.provider.IssuerURL}, metadata.AuthorizationServers)

	// A corrupted protected-resource provider with a blank issuer cannot be
	// keyed by issuer, but it still blocks discovery instead of enabling the
	// built-in server.
	blankIssuer := &domain.SSOProvider{
		ID: uuid.New(), Name: "Corrupt", Kind: domain.SSOProviderKindGenericOIDC, ClientID: "corrupt", Enabled: true,
		ProtectedResource: domain.SSOProtectedResourceConfig{Enabled: true},
	}
	fixture.repo.providerList = []*domain.SSOProvider{blankIssuer}
	authority = fixture.service.ResolveOAuthAuthority(t.Context())
	require.Equal(t, domain.OAuthAuthorityUnavailable, authority.Mode)
	require.Equal(t, OAuthAuthorityReasonExternalUnavailable, authority.ReasonCode)
	_, err = fixture.service.OAuthProtectedResourceMetadata(t.Context())
	require.ErrorIs(t, err, ErrOAuthProviderUnavailable)

	// A valid provider still owns authority beside a corrupted one, but
	// metadata fails closed because the advertised issuer set is incomplete.
	fixture.repo.providerList = []*domain.SSOProvider{blankIssuer, fixture.provider}
	authority = fixture.service.ResolveOAuthAuthority(t.Context())
	require.Equal(t, domain.OAuthAuthorityExternal, authority.Mode)
	_, err = fixture.service.OAuthProtectedResourceMetadata(t.Context())
	require.ErrorIs(t, err, ErrOAuthProviderUnavailable)

	// Disabled, retired, and non-protected-resource providers do not count.
	retiredAt := fixture.compatibility.currentTime()
	disabled := *blankIssuer
	disabled.Enabled = false
	retired := *blankIssuer
	retired.RetiredAt = &retiredAt
	loginOnly := *blankIssuer
	loginOnly.ProtectedResource.Enabled = false
	fixture.repo.providerList = []*domain.SSOProvider{&disabled, &retired, &loginOnly}
	authority = fixture.service.ResolveOAuthAuthority(t.Context())
	require.Equal(t, domain.OAuthAuthorityBuiltin, authority.Mode)
	require.Equal(t, "https://memory.example.test", authority.BaseURL)
	metadata, err = fixture.service.OAuthProtectedResourceMetadata(t.Context())
	require.NoError(t, err)
	require.Empty(t, metadata.AuthorizationServers)
}
