//go:build integration

package http

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	nethttp "net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	accesspostgres "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/domain"
	httpmw "github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/httperr"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/storage/inmem"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
)

const oauthIntegrationRedirectURI = "http://127.0.0.1:33418/callback"

// TestOAuthASDiscoveryAndAuthorizationCodeFlowIntegration wires the built-in
// authorization server, MCP protected routes, and PostgreSQL repositories the
// way the server composition does, then drives go-sdk discovery, real dynamic
// registration, browser consent, token exchange, MCP bearer use, refresh
// rotation, and replay handling over HTTP for a root and a path-prefixed
// PUBLIC_BASE_URL. The container connects as a superuser, so this proves
// wiring and the service/repository contract; RLS is covered by
// internal/access/postgres.
func TestOAuthASDiscoveryAndAuthorizationCodeFlowIntegration(t *testing.T) {
	db := setupSSOHTTPIntegrationDB(t)
	const clientID = "https://connector.example.test/oauth/client.json"
	const incompatibleID = "https://private.example.test/oauth/client.json"
	const callback = "https://connector.example.test/oauth/callback"
	env := newOAuthIntegrationEnv(t, db, oauthTestTransport(func(req *nethttp.Request) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		methods := []string{"private_key_jwt"}
		switch req.URL.String() {
		case clientID:
			methods = append(methods, "none")
		case incompatibleID:
		default:
			rec.WriteHeader(nethttp.StatusNotFound)
			return rec
		}
		rec.Header().Set(echo.HeaderContentType, "application/json")
		if err := json.NewEncoder(rec).Encode(map[string]any{
			"client_id": req.URL.String(), "redirect_uris": []string{callback},
			"token_endpoint_auth_method": "private_key_jwt", "token_endpoint_auth_methods_supported": methods,
			"grant_types":    []string{"authorization_code", "refresh_token", "urn:ietf:params:oauth:grant-type:jwt-bearer"},
			"response_types": []string{"code"},
		}); err != nil {
			t.Error(err)
		}
		return rec
	}))

	t.Run("client metadata", func(t *testing.T) {
		issuer := env.server.URL
		env.runtime.setPublicBaseURL(issuer)
		client := newOAuthIntegrationClient(t, env.server, "")
		client.redirectURI = callback
		resource := issuer + "/mcp"
		endpoint := issuer + "/oauth/token"
		_, challenge := oauthIntegrationPKCE(t)
		for _, tc := range []struct{ id, redirect string }{
			{incompatibleID, callback},
			{clientID, callback + "/other"},
		} {
			query := url.Values{
				"client_id": {tc.id}, "redirect_uri": {tc.redirect}, "resource": {resource},
				"response_type": {"code"}, "code_challenge_method": {"S256"}, "code_challenge": {challenge},
			}
			rejected := client.do(t, nethttp.MethodGet, issuer+"/oauth/authorize?"+query.Encode(), nil, nil)
			require.Equal(t, nethttp.StatusBadRequest, rejected.status)
			require.Empty(t, rejected.header.Get(echo.HeaderLocation))
			require.Empty(t, rejected.cookies)
		}
		invalid, err := env.oauthStore.GetClient(t.Context(), incompatibleID)
		require.NoError(t, err)
		require.Nil(t, invalid)

		teamID, key := env.createTeamKey(t, t.Context())
		code, verifier := client.authorizeWithTeamKey(t, oauthIntegrationAuthorization{
			issuer: issuer, clientID: clientID, resource: resource, teamID: teamID, teamKey: key, preview: true,
		})
		stored, err := env.oauthStore.GetClient(t.Context(), clientID)
		require.NoError(t, err)
		require.NotNil(t, stored)
		require.Equal(t, domain.OAuthRegistrationCIMD, stored.RegistrationKind)
		require.Equal(t, "none", stored.TokenEndpointAuthMethod)
		require.Equal(t, []string{"authorization_code", "refresh_token"}, stored.GrantTypes)
		require.NotContains(t, stored.Metadata, "token_endpoint_auth_methods_supported")
		tokens := client.exchangeCode(t, endpoint, clientID, code, verifier)
		require.Equal(t, teamID.String(), client.mcpTeam(t, resource, tokens.accessToken))
		require.Equal(t, nethttp.StatusUnauthorized, client.mcp(t, resource+"/c/other", tokens.accessToken).status)
		rotated := client.refresh(t, endpoint, clientID, tokens.refreshToken)
		require.True(t, tokens.refreshToken != rotated.refreshToken)
		require.Equal(t, teamID.String(), client.mcpTeam(t, resource, rotated.accessToken))
		client.requireInvalidGrant(t, endpoint, url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {tokens.refreshToken}, "client_id": {clientID},
		})
		require.Equal(t, nethttp.StatusUnauthorized, client.mcp(t, resource, rotated.accessToken).status)
	})

	for _, test := range []struct {
		name     string
		basePath string
	}{
		{name: "root", basePath: ""},
		{name: "base path", basePath: "/base"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			issuer := env.server.URL + test.basePath
			env.runtime.setPublicBaseURL(issuer)
			teamID, teamKey := env.createTeamKey(t, ctx)
			client := newOAuthIntegrationClient(t, env.server, test.basePath)
			const alias = "team-a"
			resource := issuer + "/mcp/c/" + alias

			// Discovery starts from the unauthenticated MCP challenge.
			challenge := client.do(t, nethttp.MethodPost, resource, strings.NewReader(`{}`), nil)
			require.Equal(t, nethttp.StatusUnauthorized, challenge.status, string(challenge.body))
			challenges, err := oauthex.ParseWWWAuthenticate(challenge.header.Values(echo.HeaderWWWAuthenticate))
			require.NoError(t, err)
			require.Len(t, challenges, 1)
			metadataURL := challenges[0].Params["resource_metadata"]
			require.Equal(t, env.server.URL+"/.well-known/oauth-protected-resource"+test.basePath+"/mcp/c/"+alias, metadataURL)

			protected, err := oauthex.GetProtectedResourceMetadata(ctx, metadataURL, resource, client.discovery)
			require.NoError(t, err)
			require.Equal(t, []string{issuer}, protected.AuthorizationServers)
			require.Equal(t, []string{"read", "write"}, protected.ScopesSupported)

			metadata, err := oauthex.GetAuthServerMeta(ctx, env.server.URL+"/.well-known/oauth-authorization-server"+test.basePath, protected.AuthorizationServers[0], client.discovery)
			require.NoError(t, err)
			require.NotNil(t, metadata)
			require.Equal(t, issuer, metadata.Issuer)
			require.Equal(t, []string{"read", "write"}, metadata.ScopesSupported)
			require.Equal(t, issuer+"/oauth/authorize", metadata.AuthorizationEndpoint)
			require.Equal(t, issuer+"/oauth/token", metadata.TokenEndpoint)
			require.Equal(t, issuer+"/oauth/register", metadata.RegistrationEndpoint)
			require.Equal(t, issuer+"/oauth/revoke", metadata.RevocationEndpoint)
			require.Equal(t, []string{"S256"}, metadata.CodeChallengeMethodsSupported)
			require.Equal(t, []string{"none"}, metadata.TokenEndpointAuthMethodsSupported)
			require.True(t, metadata.ClientIDMetadataDocumentSupported)
			require.True(t, metadata.AuthorizationResponseIssParameterSupported)
			require.Empty(t, metadata.JWKSURI)
			rawMetadata := client.do(t, nethttp.MethodGet, env.server.URL+"/.well-known/oauth-authorization-server"+test.basePath, nil, nil)
			require.Equal(t, nethttp.StatusOK, rawMetadata.status)
			rawDocument := rawMetadata.jsonObject(t)
			require.NotContains(t, rawDocument, "jwks_uri")
			require.NotContains(t, rawDocument, "data")

			// Real RFC 7591 registration through the go-sdk client helper.
			registered, err := oauthex.RegisterClient(ctx, metadata.RegistrationEndpoint, &oauthex.ClientRegistrationMetadata{
				RedirectURIs:            []string{oauthIntegrationRedirectURI},
				TokenEndpointAuthMethod: "client_secret_post",
				GrantTypes:              []string{"authorization_code", "refresh_token"},
				ResponseTypes:           []string{"code"},
				ClientName:              "Dense-Mem integration client",
			}, client.discovery)
			require.NoError(t, err)
			require.True(t, strings.HasPrefix(registered.ClientID, "dmc_"), registered.ClientID)
			require.Equal(t, "none", registered.TokenEndpointAuthMethod)
			require.Empty(t, registered.ClientSecret)
			require.Empty(t, registered.JWKSURI)
			require.Equal(t, []string{oauthIntegrationRedirectURI}, registered.RedirectURIs)
			stored, err := env.oauthStore.GetClient(ctx, registered.ClientID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			require.Equal(t, domain.OAuthRegistrationDCR, stored.RegistrationKind)
			require.Equal(t, domain.OAuthTokenEndpointAuthNone, stored.TokenEndpointAuthMethod)

			_, pkce := oauthIntegrationPKCE(t)
			stale := url.Values{
				"client_id": {registered.ClientID}, "redirect_uri": {oauthIntegrationRedirectURI}, "resource": {resource},
				"response_type": {"code"}, "code_challenge_method": {"S256"}, "code_challenge": {pkce}, "scope": {"read feedback:read"},
			}
			denied := client.do(t, nethttp.MethodGet, metadata.AuthorizationEndpoint+"?"+stale.Encode(), nil, nil)
			require.Equal(t, nethttp.StatusFound, denied.status)
			require.Equal(t, "invalid_scope", mustParseOAuthIntegrationURL(t, denied.header.Get(echo.HeaderLocation)).Query().Get("error"))

			// Authorization code flow with browser consent and PKCE S256.
			code, verifier := client.authorizeWithTeamKey(t, oauthIntegrationAuthorization{
				issuer: issuer, basePath: test.basePath, clientID: registered.ClientID, resource: resource,
				teamID: teamID, teamKey: teamKey, preview: true,
			})
			tokens := client.exchangeCode(t, metadata.TokenEndpoint, registered.ClientID, code, verifier)

			require.Equal(t, teamID.String(), client.mcpTeam(t, resource, tokens.accessToken))
			for _, other := range []string{issuer + "/mcp/c/" + alias + "-other", issuer + "/mcp"} {
				rejected := client.mcp(t, other, tokens.accessToken)
				require.Equalf(t, nethttp.StatusUnauthorized, rejected.status, "%s: %s", other, rejected.body)
			}
			retired := client.mcp(t, issuer+"/teams/"+teamID.String()+"/mcp", tokens.accessToken)
			require.Equal(t, nethttp.StatusNotFound, retired.status)
			require.Empty(t, retired.header.Get(echo.HeaderWWWAuthenticate))
			refreshAsBearer := client.mcp(t, resource, tokens.refreshToken)
			require.Equal(t, nethttp.StatusUnauthorized, refreshAsBearer.status, string(refreshAsBearer.body))

			// Refresh rotation issues a new family member; replaying the rotated
			// refresh token revokes the entire family.
			rotated := client.refresh(t, metadata.TokenEndpoint, registered.ClientID, tokens.refreshToken)
			require.NotEqual(t, tokens.accessToken, rotated.accessToken)
			require.NotEqual(t, tokens.refreshToken, rotated.refreshToken)
			require.Equal(t, teamID.String(), client.mcpTeam(t, resource, rotated.accessToken))
			client.requireInvalidGrant(t, metadata.TokenEndpoint, url.Values{
				"grant_type": {"refresh_token"}, "refresh_token": {tokens.refreshToken}, "client_id": {registered.ClientID},
			})
			revokedAccess := client.mcp(t, resource, rotated.accessToken)
			require.Equal(t, nethttp.StatusUnauthorized, revokedAccess.status, string(revokedAccess.body))
			client.requireInvalidGrant(t, metadata.TokenEndpoint, url.Values{
				"grant_type": {"refresh_token"}, "refresh_token": {rotated.refreshToken}, "client_id": {registered.ClientID},
			})

			// The redeemed code cannot be reused.
			client.requireInvalidGrant(t, metadata.TokenEndpoint, oauthIntegrationCodeForm(registered.ClientID, code, verifier))

			// Replaying a code revokes the family it issued.
			replayCode, replayVerifier := client.authorizeWithTeamKey(t, oauthIntegrationAuthorization{
				issuer: issuer, basePath: test.basePath, clientID: registered.ClientID, resource: resource,
				teamID: teamID, teamKey: teamKey,
			})
			replayTokens := client.exchangeCode(t, metadata.TokenEndpoint, registered.ClientID, replayCode, replayVerifier)
			require.Equal(t, teamID.String(), client.mcpTeam(t, resource, replayTokens.accessToken))
			client.requireInvalidGrant(t, metadata.TokenEndpoint, oauthIntegrationCodeForm(registered.ClientID, replayCode, replayVerifier))
			replayRevoked := client.mcp(t, resource, replayTokens.accessToken)
			require.Equal(t, nethttp.StatusUnauthorized, replayRevoked.status, string(replayRevoked.body))

			// A code_verifier that does not match the S256 challenge is rejected.
			pkceCode, _ := client.authorizeWithTeamKey(t, oauthIntegrationAuthorization{
				issuer: issuer, basePath: test.basePath, clientID: registered.ClientID, resource: resource,
				teamID: teamID, teamKey: teamKey,
			})
			wrongVerifier, _ := oauthIntegrationPKCE(t)
			client.requireInvalidGrant(t, metadata.TokenEndpoint, oauthIntegrationCodeForm(registered.ClientID, pkceCode, wrongVerifier))
		})
	}
}

func TestMCPConnectionCutoverHistoricalOAuthStateIntegration(t *testing.T) {
	for _, affected := range []bool{false, true} {
		name := "builtin"
		if affected {
			name = "external"
		}
		t.Run(name, func(t *testing.T) { checkOAuthAuthorityCutover(t, affected) })
	}
	ctx := t.Context()
	env := newOAuthIntegrationEnv(t, setupSSOHTTPIntegrationDB(t), nil)
	issuer := env.server.URL
	env.runtime.setPublicBaseURL(issuer)
	client := newOAuthIntegrationClient(t, env.server, "")
	registered, err := oauthex.RegisterClient(ctx, issuer+"/oauth/register", &oauthex.ClientRegistrationMetadata{
		RedirectURIs: []string{oauthIntegrationRedirectURI},
	}, client.discovery)
	require.NoError(t, err)
	teamID, key := env.createTeamKey(t, ctx)
	root := issuer + "/mcp"
	alias := root + "/c/work"
	retired := issuer + "/teams/" + teamID.String() + "/mcp"
	tokenEndpoint := issuer + "/oauth/token"
	in := oauthIntegrationAuthorization{issuer: issuer, clientID: registered.ClientID, resource: alias, teamID: teamID, teamKey: key}

	pending := client.beginConsent(t, in)
	code, verifier := client.authorizeWithTeamKey(t, in)
	redeemed, redeemedVerifier := client.authorizeWithTeamKey(t, in)
	old := client.exchangeCode(t, tokenEndpoint, in.clientID, redeemed, redeemedVerifier)
	require.Equal(t, teamID.String(), client.mcpTeam(t, alias, old.accessToken))
	_, oldGrant, err := env.oauthStore.GetAccessTokenGrant(ctx, accessservice.HashSSOToken(old.accessToken))
	require.NoError(t, err)
	require.NotNil(t, oldGrant)
	in.resource = root
	rootCode, rootVerifier := client.authorizeWithTeamKey(t, in)
	current := client.exchangeCode(t, tokenEndpoint, in.clientID, rootCode, rootVerifier)

	// Restore the resource and team binding written by the former scoped route, keeping the real browser, PKCE and token bindings.
	require.NoError(t, env.rls.WithSystemTx(ctx, env.db, func(tx *gorm.DB) error {
		if err := tx.Exec(`UPDATE oauth_auth_requests SET resource = ?, requested_team_id = ? WHERE request_hash = ?`,
			retired, teamID, accessservice.HashSSOToken(pending.id)).Error; err != nil {
			return err
		}
		if err := tx.Exec(`UPDATE oauth_authorization_codes SET resource = ? WHERE code_hash = ?`,
			retired, accessservice.HashSSOToken(code)).Error; err != nil {
			return err
		}
		return tx.Exec(`UPDATE oauth_grants SET resource = ? WHERE id = ?`, retired, oldGrant.ID).Error
	}))

	require.Equal(t, nethttp.StatusBadRequest, client.do(t, nethttp.MethodGet, pending.path, nil, nil).status)
	approval := client.consentJSON(t, pending.path+"/approve", pending.csrf,
		map[string]string{"method": accessservice.OAuthApprovalTeamKey, "team_key": key})
	require.Equal(t, nethttp.StatusBadRequest, approval.status)
	client.requireInvalidGrant(t, tokenEndpoint, oauthIntegrationCodeForm(in.clientID, code, verifier))
	client.requireInvalidGrant(t, tokenEndpoint, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {old.refreshToken}, "client_id": {in.clientID},
	})
	require.Equal(t, nethttp.StatusUnauthorized, client.mcp(t, root, old.accessToken).status)
	require.Equal(t, nethttp.StatusUnauthorized, client.mcp(t, alias, old.accessToken).status)
	retiredResponse := client.mcp(t, retired, old.accessToken)
	require.Equal(t, nethttp.StatusNotFound, retiredResponse.status)
	require.Empty(t, retiredResponse.header.Get(echo.HeaderWWWAuthenticate))
	require.Equal(t, teamID.String(), client.mcpTeam(t, root, current.accessToken))
	rotated := client.refresh(t, tokenEndpoint, in.clientID, current.refreshToken)
	require.Equal(t, teamID.String(), client.mcpTeam(t, root, rotated.accessToken))
}

type oauthIntegrationEnv struct {
	db         *gorm.DB
	rls        *storagepostgres.RLS
	runtime    *oauthIntegrationRuntimeConfig
	oauthStore accessservice.OAuthASStore
	server     *httptest.Server
}

// newOAuthIntegrationEnv mirrors buildAccessApplication and
// buildTransportComposition for the OAuth discovery, authorization server, and
// protected MCP routes. The MCP handler only reports the authenticated
// principal.
func newOAuthIntegrationEnv(t *testing.T, db *gorm.DB, transport nethttp.RoundTripper) *oauthIntegrationEnv {
	t.Helper()
	rls := storagepostgres.NewRLS()
	runtime := &oauthIntegrationRuntimeConfig{}
	ssoRepo := accesspostgres.NewSSORepository(db, rls)
	ssoService := accessservice.NewSSOService(ssoRepo, accessservice.SSOConfig{RuntimeConfig: runtime})
	credentialRepo := accesspostgres.NewCredentialRepository(db, rls, nil)
	oauthStore := accesspostgres.NewOAuthASRepository(db, rls)
	verifier := crypto.NewArgon2Verifier(4)
	oauthAS := accessservice.NewOAuthASService(accessservice.OAuthASDeps{
		CIMDTransport:            transport,
		Store:                    oauthStore,
		Authority:                ssoService,
		SSO:                      ssoService,
		SSOStore:                 ssoRepo,
		Credentials:              credentialRepo,
		CredentialVerifier:       verifier,
		CredentialLookupPrefixes: crypto.GetLookupPrefixes,
	})
	cfg := &config.Config{RateLimitPerMinute: 1000}
	rateLimit := accessservice.NewRateLimitService(inmem.NewInMemoryRateLimitStore())

	e := NewServer(*cfg, nil, HealthConfig{})
	e.Use(httpmw.CorrelationIDMiddleware(), httpmw.ClientIPMiddleware())
	RegisterOAuthProtectedResourceRoutes(e, ssoService, nil)
	RegisterOAuthAuthorizationServerRoutes(e, OAuthASRouteDeps{
		Service:      oauthAS,
		Browser:      ssoService,
		RateLimitSvc: rateLimit,
		Config:       cfg,
	})
	RegisterProtectedRoutesWithHandlers(e, ProtectedDeps{
		CredentialRepo:            credentialRepo,
		TeamSvc:                   accessservice.NewTeamService(accesspostgres.NewTeamRepository(db, rls), nil, nil),
		RateLimitService:          rateLimit,
		SSOAuthenticator:          ssoService,
		OAuthMetadata:             ssoService,
		BuiltinOAuthAuthenticator: oauthAS,
		Config:                    cfg,
		CredentialVerifier:        verifier,
		CredentialLookupPrefixes:  crypto.GetLookupPrefixes,
	}, ProtectedHandlers{MCPPost: oauthIntegrationPrincipalHandler})
	server := httptest.NewServer(e)
	t.Cleanup(server.Close)
	return &oauthIntegrationEnv{db: db, rls: rls, runtime: runtime, oauthStore: oauthStore, server: server}
}

// oauthIntegrationPrincipalHandler stands in for the MCP handler and reports
// the principal admitted by the protected-route middleware chain.
func oauthIntegrationPrincipalHandler(c *echo.Context) error {
	principal := httpmw.GetPrincipal(c.Request().Context())
	if principal == nil {
		return httperr.New(httperr.AUTH_MISSING, "authentication required")
	}
	return c.JSON(nethttp.StatusOK, map[string]any{
		"team_id":     principal.TeamID.String(),
		"grants":      principal.Grants,
		"auth_method": principal.AuthMethod,
	})
}

// createTeamKey creates a team and an active team API key through the
// credential repository, returning the raw key once.
func (env *oauthIntegrationEnv) createTeamKey(t *testing.T, ctx context.Context) (uuid.UUID, string) {
	t.Helper()
	credential, rawKey := env.teamKeyFixture(t, ctx)
	require.NoError(t, accesspostgres.NewCredentialRepository(env.db, env.rls, nil).CreateCredential(ctx, credential))
	return credential.TeamID, rawKey
}

func (env *oauthIntegrationEnv) teamKeyFixture(t *testing.T, ctx context.Context) (*domain.Credential, string) {
	t.Helper()
	teamID := uuid.New()
	require.NoError(t, env.rls.WithSystemTx(ctx, env.db, func(tx *gorm.DB) error {
		return tx.Exec(`
			INSERT INTO teams (id, name, description, metadata, config)
			VALUES (?::uuid, ?, '', '{}'::jsonb, '{}'::jsonb)
		`, teamID, "OAuth integration "+teamID.String()).Error
	}))
	rawKey, err := crypto.GenerateRawKey()
	require.NoError(t, err)
	keyHash, err := crypto.HashKey(rawKey)
	require.NoError(t, err)
	credential := &domain.Credential{
		TeamID:    teamID,
		Name:      "oauth integration key",
		Role:      accessservice.CredentialRoleMember,
		Scopes:    []string{accessservice.CredentialScopeRead, accessservice.CredentialScopeWrite},
		KeyHash:   keyHash,
		KeyPrefix: crypto.GetKeyPrefix(rawKey),
		KeySuffix: crypto.GetKeySuffix(rawKey),
	}
	return credential, rawKey
}

type oauthIntegrationRuntimeConfig struct {
	mu            sync.RWMutex
	publicBaseURL string
}

func (c *oauthIntegrationRuntimeConfig) SSORuntimeConfig(context.Context) (accessservice.SSORuntimeConfig, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return accessservice.SSORuntimeConfig{PublicBaseURL: c.publicBaseURL}, nil
}

func (c *oauthIntegrationRuntimeConfig) setPublicBaseURL(value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.publicBaseURL = value
}

// oauthIntegrationProxy emulates a reverse proxy that publishes the server
// under basePath and strips it before forwarding. It clones the request so the
// client's cookie jar still sees the public URL.
type oauthIntegrationProxy struct {
	basePath string
	next     nethttp.RoundTripper
}

func (p oauthIntegrationProxy) RoundTrip(req *nethttp.Request) (*nethttp.Response, error) {
	if p.basePath != "" {
		if rest, ok := strings.CutPrefix(req.URL.Path, p.basePath+"/"); ok {
			req = req.Clone(req.Context())
			req.URL.Path = "/" + rest
			req.URL.RawPath = ""
		}
	}
	return p.next.RoundTrip(req)
}

type oauthIntegrationClient struct {
	redirectURI string
	// discovery is handed to the go-sdk helpers.
	discovery *nethttp.Client
	// browser keeps consent cookies and never follows redirects.
	browser *nethttp.Client
	jar     nethttp.CookieJar
}

func newOAuthIntegrationClient(t *testing.T, server *httptest.Server, basePath string) *oauthIntegrationClient {
	t.Helper()
	transport := oauthIntegrationProxy{basePath: basePath, next: server.Client().Transport}
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	return &oauthIntegrationClient{
		redirectURI: oauthIntegrationRedirectURI,
		discovery:   &nethttp.Client{Transport: transport},
		browser: &nethttp.Client{
			Transport:     transport,
			Jar:           jar,
			CheckRedirect: func(*nethttp.Request, []*nethttp.Request) error { return nethttp.ErrUseLastResponse },
		},
		jar: jar,
	}
}

type oauthIntegrationResponse struct {
	status  int
	header  nethttp.Header
	body    []byte
	cookies []*nethttp.Cookie
}

func (r oauthIntegrationResponse) jsonObject(t *testing.T) map[string]any {
	t.Helper()
	var body map[string]any
	require.NoError(t, json.Unmarshal(r.body, &body), string(r.body))
	return body
}

func (c *oauthIntegrationClient) do(t *testing.T, method, target string, body io.Reader, header nethttp.Header) oauthIntegrationResponse {
	t.Helper()
	req, err := nethttp.NewRequestWithContext(context.Background(), method, target, body)
	require.NoError(t, err)
	for name, values := range header {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	resp, err := c.browser.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return oauthIntegrationResponse{status: resp.StatusCode, header: resp.Header, body: payload, cookies: resp.Cookies()}
}

func (c *oauthIntegrationClient) consentJSON(t *testing.T, target, csrf string, payload any) oauthIntegrationResponse {
	t.Helper()
	body, err := json.Marshal(payload)
	require.NoError(t, err)
	header := nethttp.Header{}
	header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	header.Set(OAuthConsentCSRFHeader, csrf)
	return c.do(t, nethttp.MethodPost, target, strings.NewReader(string(body)), header)
}

type oauthIntegrationAuthorization struct {
	issuer   string
	basePath string
	clientID string
	resource string
	teamID   uuid.UUID
	teamKey  string
	preview  bool
}

type oauthIntegrationConsent struct {
	id, path, csrf, state, verifier string
}

func (c *oauthIntegrationClient) beginConsent(t *testing.T, in oauthIntegrationAuthorization) oauthIntegrationConsent {
	t.Helper()
	verifier, challenge := oauthIntegrationPKCE(t)
	state := "state-" + uuid.NewString()
	query := url.Values{
		"client_id":             {in.clientID},
		"redirect_uri":          {c.redirectURI},
		"response_type":         {"code"},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {in.resource},
	}
	start := c.do(t, nethttp.MethodGet, in.issuer+"/oauth/authorize?"+query.Encode(), nil, nil)
	require.Equal(t, nethttp.StatusFound, start.status, string(start.body))
	location, err := url.Parse(start.header.Get(echo.HeaderLocation))
	require.NoError(t, err)
	require.Equal(t, in.basePath+"/ui/oauth/authorize", location.Path)
	requestID := location.Query().Get("request")
	require.NotEmpty(t, requestID)

	var binding *nethttp.Cookie
	for _, cookie := range start.cookies {
		if cookie.Name == OAuthBrowserCookieName {
			binding = cookie
		}
	}
	require.NotNil(t, binding, "authorize must set the browser binding cookie")
	requestPath := in.issuer + "/oauth/requests/" + requestID
	require.Equal(t, in.basePath+"/oauth/requests/"+requestID, binding.Path)
	require.True(t, binding.HttpOnly)
	require.Equal(t, nethttp.SameSiteLaxMode, binding.SameSite)
	// The binding reaches only this request's consent endpoints.
	require.Len(t, c.jar.Cookies(mustParseOAuthIntegrationURL(t, requestPath+"/approve")), 1)
	require.Empty(t, c.jar.Cookies(mustParseOAuthIntegrationURL(t, in.issuer+"/oauth/requests/another-request")))
	require.Empty(t, c.jar.Cookies(mustParseOAuthIntegrationURL(t, in.issuer+"/oauth/token")))

	loaded := c.do(t, nethttp.MethodGet, requestPath, nil, nil)
	require.Equal(t, nethttp.StatusOK, loaded.status, string(loaded.body))
	var consent struct {
		Data struct {
			RequestID       string  `json:"request_id"`
			Resource        string  `json:"resource"`
			ConnectionAlias *string `json:"connection_alias"`
			CSRFToken       string  `json:"csrf_token"`
			Client          struct {
				ClientID string `json:"client_id"`
			} `json:"client"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(loaded.body, &consent))
	require.Equal(t, requestID, consent.Data.RequestID)
	require.Equal(t, in.resource, consent.Data.Resource)
	require.Equal(t, in.clientID, consent.Data.Client.ClientID)
	if alias, ok := strings.CutPrefix(in.resource, in.issuer+"/mcp/c/"); ok {
		require.NotNil(t, consent.Data.ConnectionAlias)
		require.Equal(t, alias, *consent.Data.ConnectionAlias)
	} else {
		require.Nil(t, consent.Data.ConnectionAlias)
	}
	require.NotEmpty(t, consent.Data.CSRFToken)
	return oauthIntegrationConsent{id: requestID, path: requestPath, csrf: consent.Data.CSRFToken, state: state, verifier: verifier}
}

// authorizeWithTeamKey runs /oauth/authorize and the browser consent API with
// a team API key and returns the authorization code and PKCE verifier.
func (c *oauthIntegrationClient) authorizeWithTeamKey(t *testing.T, in oauthIntegrationAuthorization) (string, string) {
	t.Helper()
	pending := c.beginConsent(t, in)
	preview := c.consentJSON(t, pending.path+"/preview-key", pending.csrf, map[string]string{"team_key": in.teamKey})
	require.Equal(t, nethttp.StatusOK, preview.status, string(preview.body))
	var previewBody struct {
		Data struct {
			PreviewID string   `json:"preview_id"`
			TeamID    string   `json:"team_id"`
			Scopes    []string `json:"scopes"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(preview.body, &previewBody))
	require.NotEmpty(t, previewBody.Data.PreviewID)
	if in.preview {
		require.Equal(t, in.teamID.String(), previewBody.Data.TeamID)
		require.Equal(t, []string{accessservice.CredentialScopeRead, accessservice.CredentialScopeWrite}, previewBody.Data.Scopes)
	}

	approved := c.consentJSON(t, pending.path+"/approve", pending.csrf, map[string]string{"method": accessservice.OAuthApprovalTeamKey, "team_key": in.teamKey, "preview_id": previewBody.Data.PreviewID})
	require.Equal(t, nethttp.StatusOK, approved.status, string(approved.body))
	var approval struct {
		Data struct {
			RedirectURL string `json:"redirect_url"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(approved.body, &approval))
	redirect, err := url.Parse(approval.Data.RedirectURL)
	require.NoError(t, err)
	require.Equal(t, c.redirectURI, redirect.Scheme+"://"+redirect.Host+redirect.Path)
	require.Equal(t, pending.state, redirect.Query().Get("state"))
	require.Equal(t, in.issuer, redirect.Query().Get("iss"))
	code := redirect.Query().Get("code")
	require.NotEmpty(t, code)
	return code, pending.verifier
}

type oauthIntegrationTokens struct {
	accessToken  string
	refreshToken string
}

func (c *oauthIntegrationClient) tokenRequest(t *testing.T, endpoint string, form url.Values) oauthIntegrationResponse {
	t.Helper()
	header := nethttp.Header{}
	header.Set(echo.HeaderContentType, "application/x-www-form-urlencoded")
	return c.do(t, nethttp.MethodPost, endpoint, strings.NewReader(form.Encode()), header)
}

// requireTokens asserts a raw RFC 6749 token response (no envelope).
func requireOAuthIntegrationTokens(t *testing.T, response oauthIntegrationResponse) oauthIntegrationTokens {
	t.Helper()
	require.Equal(t, nethttp.StatusOK, response.status, string(response.body))
	require.Equal(t, "no-store", response.header.Get(echo.HeaderCacheControl))
	body := response.jsonObject(t)
	require.NotContains(t, body, "data")
	require.Equal(t, "Bearer", body["token_type"])
	require.EqualValues(t, 3600, body["expires_in"])
	require.Equal(t, "read write", body["scope"])
	access, _ := body["access_token"].(string)
	refresh, _ := body["refresh_token"].(string)
	require.True(t, strings.HasPrefix(access, domain.OAuthAccessTokenPrefix), "access token prefix")
	require.True(t, strings.HasPrefix(refresh, domain.OAuthRefreshTokenPrefix), "refresh token prefix")
	return oauthIntegrationTokens{accessToken: access, refreshToken: refresh}
}

func oauthIntegrationCodeForm(clientID, code, verifier string) url.Values {
	return url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"code_verifier": {verifier},
		"client_id":     {clientID},
		"redirect_uri":  {oauthIntegrationRedirectURI},
	}
}

func (c *oauthIntegrationClient) exchangeCode(t *testing.T, endpoint, clientID, code, verifier string) oauthIntegrationTokens {
	t.Helper()
	form := oauthIntegrationCodeForm(clientID, code, verifier)
	form.Set("redirect_uri", c.redirectURI)
	return requireOAuthIntegrationTokens(t, c.tokenRequest(t, endpoint, form))
}

func (c *oauthIntegrationClient) refresh(t *testing.T, endpoint, clientID, refreshToken string) oauthIntegrationTokens {
	t.Helper()
	return requireOAuthIntegrationTokens(t, c.tokenRequest(t, endpoint, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}, "client_id": {clientID},
	}))
}

// requireInvalidGrant asserts a raw RFC 6749 §5.2 invalid_grant error.
func (c *oauthIntegrationClient) requireInvalidGrant(t *testing.T, endpoint string, form url.Values) {
	t.Helper()
	response := c.tokenRequest(t, endpoint, form)
	require.Equal(t, nethttp.StatusBadRequest, response.status, string(response.body))
	require.Equal(t, "no-store", response.header.Get(echo.HeaderCacheControl))
	body := response.jsonObject(t)
	require.NotContains(t, body, "data")
	require.Equal(t, "invalid_grant", body["error"])
}

func (c *oauthIntegrationClient) mcp(t *testing.T, target, bearer string) oauthIntegrationResponse {
	t.Helper()
	header := nethttp.Header{}
	header.Set(echo.HeaderAuthorization, "Bearer "+bearer)
	header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	return c.do(t, nethttp.MethodPost, target, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), header)
}

// mcpTeam asserts an admitted built-in OAuth bearer and returns its team.
func (c *oauthIntegrationClient) mcpTeam(t *testing.T, target, bearer string) string {
	t.Helper()
	response := c.mcp(t, target, bearer)
	require.Equal(t, nethttp.StatusOK, response.status, string(response.body))
	var principal struct {
		TeamID     string   `json:"team_id"`
		Grants     []string `json:"grants"`
		AuthMethod string   `json:"auth_method"`
	}
	require.NoError(t, json.Unmarshal(response.body, &principal))
	require.Equal(t, "oauth", principal.AuthMethod)
	require.ElementsMatch(t, []string{accessservice.CredentialScopeRead, accessservice.CredentialScopeWrite}, principal.Grants)
	return principal.TeamID
}

func oauthIntegrationPKCE(t *testing.T) (string, string) {
	t.Helper()
	verifier := oauthFixtureValue(t)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func oauthFixtureValue(t *testing.T) string {
	t.Helper()
	raw := make([]byte, 32)
	_, err := rand.Read(raw)
	require.NoError(t, err)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func mustParseOAuthIntegrationURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	require.NoError(t, err)
	return parsed
}

// The pre-retirement writer had no consent preview or credential revisions.
// Seed its persisted state and exercise the HTTP endpoints after installation.
func checkOAuthAuthorityCutover(t *testing.T, affected bool) {
	ctx := t.Context()
	db := emptySSOHTTPIntegrationDB(t)
	storagepostgres.StopAtIntegrityForTest(t, db)
	env := newOAuthIntegrationEnv(t, db, nil)
	issuer := env.server.URL
	env.runtime.setPublicBaseURL(issuer)
	client := newOAuthIntegrationClient(t, env.server, "")
	credential, key := env.teamKeyFixture(t, ctx)
	credential.ID = uuid.New()
	require.NoError(t, testfixture.CreateLegacyCredential(ctx, db, env.rls, credential))
	team := credential.TeamID
	root, alias, endpoint := issuer+"/mcp", issuer+"/mcp/c/work", issuer+"/oauth/token"
	clientID := "dmc_" + oauthFixtureValue(t)[:22]
	fingerprint := accessservice.HashSSOToken(credential.KeyHash)
	requestID, binding, code := oauthFixtureValue(t), oauthFixtureValue(t), oauthFixtureValue(t)
	verifier, challenge := oauthIntegrationPKCE(t)
	pending := issuer + "/oauth/requests/" + requestID
	client.jar.SetCookies(mustParseOAuthIntegrationURL(t, pending), []*nethttp.Cookie{
		{Name: OAuthBrowserCookieName, Value: binding, Path: "/oauth/requests/" + requestID, HttpOnly: true},
	})
	grants := make(map[string]oauthIntegrationTokens)
	require.NoError(t, env.rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO oauth_clients(client_id,registration_kind,redirect_uris)
 VALUES(?,'dcr',ARRAY[?]::text[])`, clientID, client.redirectURI).Error; err != nil {
			return err
		}
		for _, resource := range []string{root, alias} {
			id := uuid.New()
			tokens := oauthIntegrationTokens{domain.OAuthAccessTokenPrefix + oauthFixtureValue(t), domain.OAuthRefreshTokenPrefix + oauthFixtureValue(t)}
			grants[resource] = tokens
			if err := tx.Exec(`INSERT INTO oauth_grants(id,client_id,auth_source,team_id,identity_id,membership_id,owner_id,
 credential_id,credential_key_fingerprint,resource,scopes,expires_at)
 VALUES(?,?,'team_key',?,?,?,?,?,?,?,ARRAY['read','write'],now()+interval '30 days')`,
				id, clientID, team, credential.ActorIdentityID, credential.MembershipID, credential.OwnerID, credential.ID, fingerprint, resource).Error; err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO oauth_access_tokens(token_hash,grant_id,expires_at)
 VALUES(?,?,now()+interval '1 hour')`, accessservice.HashSSOToken(tokens.accessToken), id).Error; err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO oauth_refresh_tokens(id,token_hash,grant_id,expires_at)
 VALUES(gen_random_uuid(),?,?,now()+interval '30 days')`, accessservice.HashSSOToken(tokens.refreshToken), id).Error; err != nil {
				return err
			}
		}
		if err := tx.Exec(`INSERT INTO oauth_auth_requests(request_hash,browser_binding_hash,client_id,redirect_uri,
 code_challenge,code_challenge_method,resource,requested_scopes,expires_at)
 VALUES(?,?,?,?,?,'S256',?,ARRAY['read','write'],now()+interval '10 minutes')`,
			accessservice.HashSSOToken(requestID), accessservice.HashSSOToken(binding), clientID, client.redirectURI, challenge, root).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO oauth_authorization_codes(code_hash,client_id,redirect_uri,code_challenge,
 code_challenge_method,auth_source,team_id,identity_id,membership_id,owner_id,credential_id,credential_key_fingerprint,resource,scopes,expires_at)
 VALUES(?,?,?,?,'S256','team_key',?,?,?,?,?,?,?,ARRAY['read','write'],now()+interval '1 minute')`,
			accessservice.HashSSOToken(code), clientID, client.redirectURI, challenge, team, credential.ActorIdentityID,
			credential.MembershipID, credential.OwnerID, credential.ID, fingerprint, root).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO sso_providers(name,kind,issuer_url,client_id,enabled,protected_resource_config)
		VALUES('employee','generic_oidc','https://issuer.example.test','browser',true,jsonb_build_object('enabled',?::boolean))`, affected).Error
	}))
	require.NoError(t, storagepostgres.RunUp(ctx, db))
	require.NoError(t, storagepostgres.RunUp(ctx, db))
	direct := client.mcp(t, root, key)
	require.Equal(t, nethttp.StatusOK, direct.status)
	require.Equal(t, team.String(), direct.jsonObject(t)["team_id"])
	for resource, tokens := range grants {
		if affected {
			require.Equal(t, nethttp.StatusUnauthorized, client.mcp(t, resource, tokens.accessToken).status)
			client.requireInvalidGrant(t, endpoint, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens.refreshToken}, "client_id": {clientID}})
		} else {
			require.Equal(t, team.String(), client.mcpTeam(t, resource, tokens.accessToken))
			renewed := client.refresh(t, endpoint, clientID, tokens.refreshToken)
			require.Equal(t, team.String(), client.mcpTeam(t, resource, renewed.accessToken))
		}
	}
	if affected {
		require.Equal(t, nethttp.StatusBadRequest, client.do(t, nethttp.MethodGet, pending, nil, nil).status)
		client.requireInvalidGrant(t, endpoint, oauthIntegrationCodeForm(clientID, code, verifier))
	} else {
		require.Equal(t, nethttp.StatusOK, client.do(t, nethttp.MethodGet, pending, nil, nil).status)
		require.Equal(t, team.String(), client.mcpTeam(t, root, client.exchangeCode(t, endpoint, clientID, code, verifier).accessToken))
	}
	registered, err := oauthex.RegisterClient(ctx, issuer+"/oauth/register", &oauthex.ClientRegistrationMetadata{
		RedirectURIs: []string{oauthIntegrationRedirectURI},
	}, client.discovery)
	require.NoError(t, err)
	// Reconnect the original client with fresh consent and exercise a newly
	// registered client on the named connection.
	for _, in := range []oauthIntegrationAuthorization{
		{issuer: issuer, clientID: clientID, resource: root, teamID: team, teamKey: key},
		{issuer: issuer, clientID: registered.ClientID, resource: alias, teamID: team, teamKey: key},
	} {
		fresh, proof := client.authorizeWithTeamKey(t, in)
		require.Equal(t, team.String(), client.mcpTeam(t, in.resource, client.exchangeCode(t, endpoint, in.clientID, fresh, proof).accessToken))
	}
}
