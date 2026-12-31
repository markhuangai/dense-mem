//go:build integration

package http

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"io"
	"math/big"
	nethttp "net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	cryptoutil "github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	accesspostgres "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/storage/inmem"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

func TestSSOOIDCCallbackSkipsArchivedTeamMappingIntegration(t *testing.T) {
	db := setupSSOHTTPIntegrationDB(t)
	ctx := context.Background()
	rls := storagepostgres.NewRLS()
	ssoRepo := accesspostgres.NewSSORepository(db, rls)
	idp := newSSOIntegrationOIDCProvider(t)

	activeTeamID := uuid.New()
	archivedTeamID := uuid.New()
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Exec(`
			INSERT INTO teams (id, name, description, metadata, config)
			VALUES
			    (?::uuid, 'Active SSO Team', '', '{}'::jsonb, '{}'::jsonb),
			    (?::uuid, 'Archived SSO Team', '', '{}'::jsonb, '{}'::jsonb)
		`, activeTeamID, archivedTeamID).Error
	}))

	runtime := &ssoIntegrationRuntimeConfig{}
	ssoSvc := accessservice.NewSSOService(ssoRepo, accessservice.SSOConfig{
		HTTPClient:    idp.server.Client(),
		RuntimeConfig: runtime,
	})
	provider, err := ssoSvc.CreateProvider(ctx, domain.SSOProvider{
		Name:        "Integration OIDC",
		Kind:        domain.SSOProviderKindGenericOIDC,
		IssuerURL:   idp.server.URL,
		ClientID:    "dense-mem-integration",
		Scopes:      []string{"openid", "profile", "email"},
		GroupClaims: []string{"groups"},
		Enabled:     true,
	})
	require.NoError(t, err)
	for _, mapping := range []domain.SSOGroupMapping{
		{
			ProviderID: provider.ID,
			TeamID:     archivedTeamID,
			GroupID:    "engineering",
			Scopes:     []string{accessservice.CredentialScopeRead},
			Role:       accessservice.CredentialRoleMember,
			Enabled:    true,
		},
		{
			ProviderID: provider.ID,
			TeamID:     activeTeamID,
			GroupID:    "engineering",
			Scopes:     []string{accessservice.CredentialScopeRead, accessservice.CredentialScopeWrite},
			Role:       accessservice.CredentialRoleManager,
			Enabled:    true,
		},
	} {
		_, err := ssoSvc.CreateMapping(ctx, mapping)
		require.NoError(t, err)
	}
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Exec(`
			UPDATE teams
			SET status = 'archived',
			    deleted_at = now()
			WHERE id = ?::uuid
		`, archivedTeamID).Error
	}))

	cfg := &config.Config{
		RateLimitPerMinute: 100,
	}
	e := NewServer(*cfg, nil, HealthConfig{})
	RegisterUserPortal(e, UserPortalDeps{
		CredentialRepo: accesspostgres.NewCredentialRepository(db, rls, nil),
		RateLimitSvc:   accessservice.NewRateLimitService(inmem.NewInMemoryRateLimitStore()),
		SSOService:     ssoSvc,
		Config:         cfg,
		UserStaticDir:  t.TempDir(),
	})
	app := httptest.NewServer(e)
	t.Cleanup(app.Close)
	runtime.setPublicBaseURL(app.URL)

	client := &nethttp.Client{
		CheckRedirect: func(*nethttp.Request, []*nethttp.Request) error {
			return nethttp.ErrUseLastResponse
		},
	}
	startURL := app.URL + "/ui/api/sso/start/" + provider.ID.String() + "?redirect=" + url.QueryEscape("/ui/knowledge")
	startRequest, err := nethttp.NewRequestWithContext(ctx, nethttp.MethodGet, startURL, nil)
	require.NoError(t, err)
	startResponse, err := client.Do(startRequest)
	require.NoError(t, err)
	authorizationURL := integrationRedirectLocation(t, startResponse, nethttp.StatusFound)
	parsedAuthorizationURL, err := url.Parse(authorizationURL)
	require.NoError(t, err)
	require.Equal(t, idp.server.URL+"/authorize", parsedAuthorizationURL.Scheme+"://"+parsedAuthorizationURL.Host+parsedAuthorizationURL.Path)
	require.NotEmpty(t, parsedAuthorizationURL.Query().Get("state"))
	require.NotEmpty(t, parsedAuthorizationURL.Query().Get("nonce"))
	idp.setNonce(parsedAuthorizationURL.Query().Get("nonce"))

	callbackURL := app.URL + "/ui/api/sso/callback?code=integration-code&state=" +
		url.QueryEscape(parsedAuthorizationURL.Query().Get("state"))
	callbackRequest, err := nethttp.NewRequestWithContext(ctx, nethttp.MethodGet, callbackURL, nil)
	require.NoError(t, err)
	callbackResponse, err := client.Do(callbackRequest)
	require.NoError(t, err)
	cookies := callbackResponse.Cookies()
	require.Equal(t, "/ui/knowledge", integrationRedirectLocation(t, callbackResponse, nethttp.StatusFound))
	require.NotEmpty(t, integrationCookieValue(cookies, accessservice.SSOSessionCookieName))

	sessionRequest, err := nethttp.NewRequestWithContext(ctx, nethttp.MethodGet, app.URL+"/ui/api/session", nil)
	require.NoError(t, err)
	for _, cookie := range cookies {
		sessionRequest.AddCookie(cookie)
	}
	sessionResponse, err := client.Do(sessionRequest)
	require.NoError(t, err)
	defer sessionResponse.Body.Close()
	require.Equal(t, nethttp.StatusOK, sessionResponse.StatusCode)
	var session struct {
		Data struct {
			Team struct {
				ID uuid.UUID `json:"id"`
			} `json:"team"`
			Membership struct {
				TeamID uuid.UUID `json:"team_id"`
				Role   string    `json:"role"`
			} `json:"membership"`
			Teams []json.RawMessage `json:"teams"`
		} `json:"data"`
	}
	require.NoError(t, json.NewDecoder(sessionResponse.Body).Decode(&session))
	assert.Equal(t, activeTeamID, session.Data.Team.ID)
	assert.Equal(t, activeTeamID, session.Data.Membership.TeamID)
	assert.Equal(t, accessservice.CredentialRoleManager, session.Data.Membership.Role)
	assert.Len(t, session.Data.Teams, 1)

	identity, err := ssoRepo.GetIdentityByProviderSubject(ctx, provider.ID, "integration-subject")
	require.NoError(t, err)
	require.NotNil(t, identity)
	profiles, err := ssoRepo.ListTeamMembershipsForIdentity(ctx, identity.ID)
	require.NoError(t, err)
	require.Len(t, profiles, 1)
	assert.Equal(t, activeTeamID, profiles[0].Team.ID)

	t.Run("SCIM rename cannot undo suspension or deletion", func(t *testing.T) {
		checkDelayedSCIMRename(t, db)
	})
}

// Interleave two real requests at the boundary between the handler's read
// and the database's version-checked write.
type scimRenameStore struct {
	accessservice.DirectoryIdentityStore
	afterRead func()
}

func (s *scimRenameStore) GetDirectoryUser(ctx context.Context, connector, id uuid.UUID) (*domain.DirectoryUser, error) {
	user, err := s.DirectoryIdentityStore.GetDirectoryUser(ctx, connector, id)
	if err == nil && s.afterRead != nil {
		next := s.afterRead
		s.afterRead = nil
		next()
	}
	return user, err
}

func checkDelayedSCIMRename(t *testing.T, db *gorm.DB) {
	ctx, rls := t.Context(), storagepostgres.NewRLS()
	provider := &domain.SSOProvider{Name: "SCIM rename", Kind: domain.SSOProviderKindGenericOIDC, IssuerURL: "https://rename.example.test", ClientID: "scim", GroupsScopes: []string{}, Enabled: true}
	repo := accesspostgres.NewSSORepository(db, rls)
	require.NoError(t, repo.CreateProvider(ctx, provider))
	token := uuid.NewString()
	hash, err := cryptoutil.HashKey(token)
	require.NoError(t, err)
	directoryRepo := accesspostgres.NewDirectoryIdentityRepository(db, rls)
	conn := &domain.DirectoryConnector{ProviderID: provider.ID, BearerTokenHash: hash, CredentialVersion: 1, Status: domain.DirectoryConnectorActive, MaxAutoTeams: 5,
		GroupPattern: "^(?P<team>.+?)(?P<role>Member)$", RoleEntitlements: map[string]domain.DirectoryRoleEntitlement{"Member": {Role: "member", Scopes: []string{"read"}}}}
	require.NoError(t, directoryRepo.CreateDirectoryConnector(ctx, conn))
	store := &scimRenameStore{DirectoryIdentityStore: directoryRepo}
	directory := accessservice.NewDirectoryIdentityService(store, accessservice.DirectoryIdentityConfig{})
	server := echo.New()
	require.NoError(t, RegisterDirectorySCIM(server, directory, DirectorySCIMConfig{}))
	for _, action := range []string{"suspend", "remove"} {
		person, err := directory.UpsertUser(ctx, conn.ID, domain.DirectoryUser{ExternalID: action, UserName: action + "@example.test", Active: true})
		require.NoError(t, err)
		_, err = directory.UpsertGroupWithMembers(ctx, conn.ID, domain.DirectoryGroup{ExternalID: "group-" + action, DisplayName: "Rename" + action + "Member", Active: true}, []uuid.UUID{person.ID})
		require.NoError(t, err)
		before, err := repo.ListTeamMembershipsForIdentity(ctx, person.IdentityID)
		require.NoError(t, err)
		require.Len(t, before, 1)
		request := func(method, operation string) int {
			body := ""
			if operation != "" {
				body = `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[` + operation + `]}`
			}
			req := httptest.NewRequest(method, "/scim/v2/"+conn.ID.String()+"/Users/"+person.ID.String(), strings.NewReader(body))
			req.Header.Set(echo.HeaderAuthorization, "Bearer "+token)
			req.Header.Set(echo.HeaderContentType, "application/scim+json")
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)
			return rec.Code
		}
		store.afterRead = func() {
			if action == "remove" {
				require.Equal(t, 204, request("DELETE", ""))
			} else {
				require.Equal(t, 200, request("PATCH", `{"op":"Replace","path":"active","value":false}`))
			}
		}
		require.Equal(t, 409, request("PATCH", `{"op":"Replace","path":"displayName","value":"late rename"}`))
		require.Nil(t, store.afterRead)
		require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			var intact bool
			err := tx.Raw(`SELECT NOT u.active AND u.display_name<>'late rename'
 AND NOT EXISTS(SELECT FROM sso_sessions WHERE identity_id=u.identity_id)
 AND (SELECT count(*)=1 AND bool_and(id=? AND status<>'active' AND (ended_at IS NOT NULL)=?)
      FROM team_memberships WHERE actor_identity_id=u.identity_id)
 FROM sso_directory_users u WHERE u.id=?`, before[0].Membership.ID, action == "remove", person.ID).Row().Scan(&intact)
			require.NoError(t, err)
			require.True(t, intact)
			return nil
		}))
	}
}

func setupSSOHTTPIntegrationDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := emptySSOHTTPIntegrationDB(t)
	require.NoError(t, storagepostgres.RunUp(t.Context(), db))
	return db
}

func emptySSOHTTPIntegrationDB(t *testing.T) *gorm.DB {
	t.Helper()
	if os.Getenv("DENSE_MEM_REPOSITORY_TESTCONTAINERS") != "1" {
		t.Skip("set DENSE_MEM_REPOSITORY_TESTCONTAINERS=1 to run disposable SSO HTTP integration tests")
	}
	ctx := context.Background()
	containerOptions := []testcontainers.ContainerCustomizer{
		tcpostgres.WithDatabase("testdb"),
		tcpostgres.WithUsername("testuser"),
		tcpostgres.WithPassword("testpass"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(30 * time.Second),
		),
	}
	containerOptions = append(containerOptions, precheckNetworkOptions()...)
	container, err := testfixture.Run(ctx, "pgvector/pgvector:0.8.2-pg18-trixie", containerOptions...)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, container.Terminate(context.Background()))
	})
	dsn, err := postgresContainerDSN(ctx, container)
	require.NoError(t, err)
	db, err := gorm.Open(gormpostgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		sqlDB, err := db.DB()
		if err == nil {
			require.NoError(t, sqlDB.Close())
		}
	})
	return db
}

func postgresContainerDSN(ctx context.Context, container *tcpostgres.PostgresContainer) (string, error) {
	if strings.TrimSpace(os.Getenv("DENSE_MEM_CI_PRECHECK_NETWORK")) == "" {
		return container.ConnectionString(ctx, "sslmode=disable")
	}
	connectionURL := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword("testuser", "testpass"),
		Host:   "postgres:5432",
		Path:   "/testdb",
	}
	query := connectionURL.Query()
	query.Set("sslmode", "disable")
	connectionURL.RawQuery = query.Encode()
	return connectionURL.String(), nil
}

func precheckNetworkOptions() []testcontainers.ContainerCustomizer {
	networkName := strings.TrimSpace(os.Getenv("DENSE_MEM_CI_PRECHECK_NETWORK"))
	if networkName == "" {
		return nil
	}
	return []testcontainers.ContainerCustomizer{tcnetwork.WithNetworkName([]string{"postgres"}, networkName)}
}

type ssoIntegrationRuntimeConfig struct {
	mu            sync.RWMutex
	publicBaseURL string
}

func (c *ssoIntegrationRuntimeConfig) SSORuntimeConfig(context.Context) (accessservice.SSORuntimeConfig, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return accessservice.SSORuntimeConfig{
		PublicBaseURL:       c.publicBaseURL,
		EntitlementCacheTTL: accessservice.DefaultSSOEntitlementCacheTTL,
		SessionTTL:          accessservice.DefaultSSOSessionTTL,
		StateTTL:            accessservice.DefaultSSOStateTTL,
		HTTPTimeout:         accessservice.DefaultSSOHTTPTimeout,
	}, nil
}

func (c *ssoIntegrationRuntimeConfig) setPublicBaseURL(value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.publicBaseURL = value
}

type ssoIntegrationOIDCProvider struct {
	server     *httptest.Server
	privateKey *rsa.PrivateKey
	mu         sync.RWMutex
	nonce      string
}

func newSSOIntegrationOIDCProvider(t *testing.T) *ssoIntegrationOIDCProvider {
	t.Helper()
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	provider := &ssoIntegrationOIDCProvider{privateKey: privateKey}
	provider.server = httptest.NewServer(nethttp.HandlerFunc(provider.handle))
	t.Cleanup(provider.server.Close)
	return provider
}

func (p *ssoIntegrationOIDCProvider) setNonce(value string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nonce = value
}

func (p *ssoIntegrationOIDCProvider) currentNonce() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.nonce
}

func (p *ssoIntegrationOIDCProvider) handle(w nethttp.ResponseWriter, r *nethttp.Request) {
	switch r.URL.Path {
	case "/.well-known/openid-configuration":
		integrationWriteJSON(w, map[string]any{
			"issuer":                                p.server.URL,
			"authorization_endpoint":                p.server.URL + "/authorize",
			"token_endpoint":                        p.server.URL + "/token",
			"jwks_uri":                              p.server.URL + "/jwks",
			"userinfo_endpoint":                     p.server.URL + "/userinfo",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	case "/jwks":
		integrationWriteJSON(w, map[string]any{
			"keys": []map[string]string{integrationRSAJWK(&p.privateKey.PublicKey, "integration-key")},
		})
	case "/token":
		now := time.Now().UTC()
		idToken, err := integrationSignedOIDCToken(p.privateKey, "integration-key", map[string]any{
			"iss":    p.server.URL,
			"sub":    "integration-subject",
			"aud":    "dense-mem-integration",
			"exp":    now.Add(time.Hour).Unix(),
			"iat":    now.Add(-time.Minute).Unix(),
			"nonce":  p.currentNonce(),
			"email":  "integration@example.com",
			"name":   "Integration User",
			"groups": []string{"engineering"},
		})
		if err != nil {
			nethttp.Error(w, "failed to sign ID token", nethttp.StatusInternalServerError)
			return
		}
		integrationWriteJSON(w, map[string]any{
			"access_token": "integration-access-token",
			"token_type":   "Bearer",
			"expires_in":   3600,
			"id_token":     idToken,
		})
	case "/userinfo":
		integrationWriteJSON(w, map[string]any{"sub": "integration-subject"})
	default:
		nethttp.NotFound(w, r)
	}
}

func integrationSignedOIDCToken(key *rsa.PrivateKey, keyID string, claims map[string]any) (string, error) {
	headerJSON, err := json.Marshal(map[string]any{"alg": "RS256", "kid": keyID, "typ": "JWT"})
	if err != nil {
		return "", err
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	sum := sha256.Sum256([]byte(signingInput))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

func integrationRSAJWK(key *rsa.PublicKey, keyID string) map[string]string {
	return map[string]string{
		"kty": "RSA",
		"use": "sig",
		"alg": "RS256",
		"kid": keyID,
		"n":   base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
	}
}

func integrationWriteJSON(w nethttp.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		nethttp.Error(w, "failed to encode response", nethttp.StatusInternalServerError)
	}
}

func integrationRedirectLocation(t *testing.T, response *nethttp.Response, status int) string {
	t.Helper()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equalf(t, status, response.StatusCode, "body: %s", body)
	location := response.Header.Get("Location")
	require.NotEmpty(t, location)
	return location
}

func integrationCookieValue(cookies []*nethttp.Cookie, name string) string {
	for _, cookie := range cookies {
		if cookie.Name == name {
			return cookie.Value
		}
	}
	return ""
}
