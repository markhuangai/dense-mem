package access

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/domain"
)

func TestRegisterClientRegistersPublicClientAndOverridesSecretMethods(t *testing.T) {
	f := newOAuthTestFixture(t)
	for _, method := range []string{``, `"token_endpoint_auth_method":"none",`, `"token_endpoint_auth_method":"client_secret_post",`, `"token_endpoint_auth_method":"client_secret_basic",`} {
		body := `{` + method + `"client_name":"Claude","redirect_uris":["https://claude.ai/api/mcp/auth_callback","https://claude.ai/api/mcp/auth_callback"],"scope":"openid read write","software_statement_extension":{"x":1}}`
		client, err := f.service.RegisterClient(t.Context(), []byte(body), "198.51.100.7")
		require.NoError(t, err, method)
		require.Equal(t, domain.OAuthTokenEndpointAuthNone, client.TokenEndpointAuthMethod)
		require.Equal(t, domain.OAuthRegistrationDCR, client.RegistrationKind)
		require.True(t, strings.HasPrefix(client.ClientID, "dmc_"))
		require.Len(t, client.ClientID, len("dmc_")+22)
		require.Equal(t, []string{"https://claude.ai/api/mcp/auth_callback"}, client.RedirectURIs, "duplicate redirect URIs collapse")
		require.Equal(t, []string{oauthGrantAuthorizationCode, oauthGrantRefreshToken}, client.GrantTypes)
		require.Equal(t, []string{oauthResponseTypeCode}, client.ResponseTypes)
		require.Equal(t, "read write", client.Scope, "unsupported scopes are not registered")
		require.NotContains(t, client.Metadata, "software_statement_extension", "raw request fields are never persisted")
		stored, err := f.store.GetClient(t.Context(), client.ClientID)
		require.NoError(t, err)
		require.NotNil(t, stored)
	}
	record := f.logRecords()[0]
	require.Equal(t, oauthStageDCR, record["stage"])
	require.Equal(t, "INFO", record["level"])
	require.NotEmpty(t, record["oauth_client_id"])
}

func TestRegisterClientRejectsUnsupportedMetadata(t *testing.T) {
	nineURIs := make([]string, 9)
	for i := range nineURIs {
		nineURIs[i] = fmt.Sprintf(`"https://app.example/cb%d"`, i)
	}
	cases := []struct {
		name, body, code, reason string
	}{
		{"private_key_jwt", `{"redirect_uris":["https://a.example/cb"],"token_endpoint_auth_method":"private_key_jwt"}`, "invalid_client_metadata", "invalid_client_metadata"},
		{"CIMD methods do not override registration", `{"redirect_uris":["https://a.example/cb"],"token_endpoint_auth_method":"private_key_jwt","token_endpoint_auth_methods_supported":["none"]}`, "invalid_client_metadata", "invalid_client_metadata"},
		{"additional grant", `{"redirect_uris":["https://a.example/cb"],"grant_types":["authorization_code","urn:ietf:params:oauth:grant-type:jwt-bearer"]}`, "invalid_client_metadata", "invalid_client_metadata"},
		{"duplicate field", `{"redirect_uris":["https://a.example/cb"],"redirect_uris":["https://evil.example/cb"]}`, "invalid_client_metadata", "invalid_client_metadata"},
		{"not an object", `["https://a.example/cb"]`, "invalid_client_metadata", "invalid_client_metadata"},
		{"wrong type", `{"redirect_uris":"https://a.example/cb"}`, "invalid_client_metadata", "invalid_client_metadata"},
		{"no redirect uri", `{"redirect_uris":[]}`, "invalid_redirect_uri", "invalid_redirect_uri"},
		{"too many redirect uris", `{"redirect_uris":[` + strings.Join(nineURIs, ",") + `]}`, "invalid_redirect_uri", "invalid_redirect_uri"},
		{"javascript redirect", `{"redirect_uris":["javascript:alert(1)"]}`, "invalid_redirect_uri", "invalid_redirect_uri"},
		{"non-loopback http", `{"redirect_uris":["http://attacker.example/cb"]}`, "invalid_redirect_uri", "invalid_redirect_uri"},
		{"out-of-range port", `{"redirect_uris":["http://127.0.0.1:65536/callback"]}`, "invalid_redirect_uri", "invalid_redirect_uri"},
		{"implicit grant", `{"redirect_uris":["https://a.example/cb"],"grant_types":["implicit"]}`, "invalid_client_metadata", "invalid_client_metadata"},
		{"refresh only", `{"redirect_uris":["https://a.example/cb"],"grant_types":["refresh_token"]}`, "invalid_client_metadata", "invalid_client_metadata"},
		{"token response", `{"redirect_uris":["https://a.example/cb"],"response_types":["token"]}`, "invalid_client_metadata", "invalid_client_metadata"},
		{"control character name", `{"redirect_uris":["https://a.example/cb"],"client_name":"a\u0007b"}`, "invalid_client_metadata", "invalid_client_metadata"},
		{"oversized", `{"client_name":"` + strings.Repeat("a", oauthDCRMaxBodyBytes) + `"}`, "invalid_client_metadata", "body_too_large"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newOAuthTestFixture(t)
			correlationID := uuid.NewString()
			ctx := correlation.WithID(t.Context(), correlationID)
			_, err := f.service.RegisterClient(ctx, []byte(tc.body), "198.51.100.7")
			var protocolErr *OAuthProtocolError
			require.ErrorAs(t, err, &protocolErr)
			require.Equal(t, 400, protocolErr.Status)
			require.Equal(t, tc.code, protocolErr.Code)
			require.Equal(t, tc.reason, protocolErr.ReasonCode)
			require.Empty(t, f.store.clients)
			record := f.requireLog(oauthStageDCR, tc.reason)
			require.Equal(t, "WARN", record["level"])
			require.Equal(t, correlationID, record["correlation_id"], "log-only diagnosis correlates by request")
		})
	}
}

func TestRegisterClientAlwaysRegistersBothGrantTypes(t *testing.T) {
	f := newOAuthTestFixture(t)
	client, err := f.service.RegisterClient(t.Context(), []byte(`{"redirect_uris":["https://a.example/cb"],"grant_types":["authorization_code"]}`), "198.51.100.7")
	require.NoError(t, err)
	both := []string{oauthGrantAuthorizationCode, oauthGrantRefreshToken}
	require.Equal(t, both, client.GrantTypes)
	stored, err := f.store.GetClient(t.Context(), client.ClientID)
	require.NoError(t, err)
	require.Equal(t, both, stored.GrantTypes)

	for _, grantTypes := range []string{`["implicit"]`, `["refresh_token"]`} {
		_, err := f.service.RegisterClient(t.Context(), []byte(`{"redirect_uris":["https://a.example/cb"],"grant_types":`+grantTypes+`}`), "198.51.100.7")
		requireProtocolError(t, err, "invalid_client_metadata", "invalid_client_metadata")
	}
}

func TestRegisterClientEnforcesCapacityAndAuthority(t *testing.T) {
	f := newOAuthTestFixture(t)
	for i := 0; i < domain.OAuthMaxDCRClients; i++ {
		id := fmt.Sprintf("dmc_%d", i)
		f.store.clients[id] = &domain.OAuthClient{ClientID: id, RegistrationKind: domain.OAuthRegistrationDCR}
	}
	_, err := f.service.RegisterClient(t.Context(), []byte(`{"redirect_uris":["https://a.example/cb"]}`), "198.51.100.7")
	var protocolErr *OAuthProtocolError
	require.ErrorAs(t, err, &protocolErr)
	require.Equal(t, 503, protocolErr.Status)
	f.requireLog(oauthStageDCR, "client_limit_reached")

	dormant := NewOAuthASService(OAuthASDeps{Store: f.store, Authority: NewSSOService(nil, SSOConfig{})})
	_, err = dormant.RegisterClient(t.Context(), []byte(`{"redirect_uris":["https://a.example/cb"]}`), "")
	require.ErrorIs(t, err, ErrOAuthASInactive)
	_, err = NewOAuthASService(OAuthASDeps{Store: f.store}).RegisterClient(t.Context(), nil, "")
	require.ErrorIs(t, err, ErrOAuthASUnavailable)
}

func TestOAuthRedirectURIGrammar(t *testing.T) {
	valid := []string{
		"https://claude.ai/api/mcp/auth_callback",
		"https://app.example/cb?tenant=a",
		"http://127.0.0.1:33418/callback",
		"http://127.0.0.1:1/callback",
		"http://127.0.0.1:65535/callback",
		"http://[::1]:8080/cb",
		"http://localhost/cb",
		"cursor://anysphere.cursor-retrieval/oauth/callback",
		"com.example.app:/oauth2redirect",
	}
	for _, uri := range valid {
		require.NoError(t, validateOAuthRedirectURI(uri), uri)
	}
	invalid := []string{
		"",
		"http://example.com/cb",
		"http://127.0.0.2.example/cb",
		"https://app.example/cb#fragment",
		"https://app.example/cb#",
		"https://user@app.example/cb",
		"HTTPS://app.example/cb",
		"https://app.example/c b",
		"https://app.example/cb\\evil",
		"https://app.example/\ncb",
		"https://app.example/\tcb",
		"javascript:alert(1)",
		"data:text/html,hello",
		"vbscript:msgbox",
		"file:///etc/hosts",
		"blob:https://app.example/id",
		"about:blank",
		"mailto:user@example.test",
		"ftp://files.example/cb",
		"x:/cb",
		"myapp:",
		"https:///no-host",
		"http://127.0.0.1:0/callback",
		"http://127.0.0.1:65536/callback",
		"https://app.example:99999/cb",
		"https://app.example/" + strings.Repeat("a", domain.OAuthMaxRedirectURILength),
	}
	for _, uri := range invalid {
		require.Error(t, validateOAuthRedirectURI(uri), uri)
	}
}

func TestOAuthRedirectURILoopbackMatchIgnoresOnlyThePort(t *testing.T) {
	// The last entry stands for a client registered before ports were range-checked.
	registered := []string{"http://127.0.0.1/callback", "https://app.example/cb", "http://[::1]/cb", "http://127.0.0.1:65536/legacy"}
	for _, uri := range []string{"http://127.0.0.1/callback", "http://127.0.0.1:51234/callback", "http://[::1]:9000/cb", "https://app.example/cb", "http://127.0.0.1:51234/legacy"} {
		require.True(t, oauthRedirectURIRegistered(registered, uri), uri)
	}
	for _, uri := range []string{
		"http://127.0.0.1:51234/other",
		"http://localhost:51234/callback",
		"http://127.0.0.1:51234/callback?x=1",
		"https://app.example:8443/cb",
		"https://app.example/cb/extra",
		"javascript:alert(1)",
		"http://127.0.0.1:65536/callback",
		"http://127.0.0.1:65536/legacy",
	} {
		require.False(t, oauthRedirectURIRegistered(registered, uri), uri)
	}
}

func TestOAuthResourceCanonicalization(t *testing.T) {
	teamID := uuid.New()
	cases := map[string]domain.OAuthResourceTarget{
		oauthTestBase + "/mcp":                              {Kind: domain.OAuthResourceDefault},
		oauthTestBase + "/mcp/c/team-a_1":                   {Kind: domain.OAuthResourceAlias, Alias: "team-a_1"},
		oauthTestBase + "/mcp/c/" + strings.Repeat("a", 64): {Kind: domain.OAuthResourceAlias, Alias: strings.Repeat("a", 64)},
	}
	for raw, want := range cases {
		got, ok := ParseOAuthResource(oauthTestBase+"/", raw)
		require.True(t, ok, raw)
		require.Equal(t, want.Kind, got.Kind)
		require.Equal(t, want.Alias, got.Alias)
		require.Equal(t, raw, OAuthCanonicalResource(oauthTestBase, got))
	}
	for _, raw := range []string{
		oauthTestBase + "/mcp/",
		oauthTestBase + "/teams/" + teamID.String() + "/mcp",
		oauthTestBase + "/teams/" + strings.ToUpper(teamID.String()) + "/mcp",
		oauthTestBase + "/teams/{" + teamID.String() + "}/mcp",
		oauthTestBase + "/teams/" + uuid.Nil.String() + "/mcp",
		oauthTestBase + "/mcp/c/-team",
		oauthTestBase + "/mcp/c/" + strings.Repeat("a", 65),
		oauthTestBase + "/mcp/c/a/b",
		"https://other.example.test/base/mcp",
		"https://memory.example.test/mcp",
		oauthTestBase + "/mcp?x=1",
	} {
		_, ok := ParseOAuthResource(oauthTestBase, raw)
		require.False(t, ok, raw)
	}
	require.Empty(t, OAuthCanonicalResource(oauthTestBase, domain.OAuthResourceTarget{Kind: "unsupported"}))
	require.Empty(t, OAuthCanonicalResource("", domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault}))
	require.True(t, IsBuiltinOAuthAccessToken("dmoa_x"))
	require.False(t, IsBuiltinOAuthAccessToken("dmor_x"))
	require.True(t, IsBuiltinOAuthRefreshToken("dmor_x"))
	require.False(t, IsBuiltinOAuthRefreshToken("dm_live_x"))
	require.True(t, errors.Is(oauthReason(ErrOAuthConsentDenied, "team_mismatch"), ErrOAuthConsentDenied))
	require.Equal(t, "team_mismatch", OAuthErrorReasonCode(oauthReason(ErrOAuthConsentDenied, "team_mismatch")))
}
