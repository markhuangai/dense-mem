//go:build integration

package serverapp

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	accesspostgres "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/domain"
	densehttp "github.com/markhuangai/dense-mem/internal/http"
	"github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/observability"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/tools/registry"
)

const (
	oauthCompositionIssuer      = "https://memory.example.test"
	oauthCompositionRedirectURI = "http://127.0.0.1:33418/callback"
	oauthCompositionAlias       = "team-a"
)

// TestOAuthASServerCompositionIntegration builds the access application and
// transport composition with PostgreSQL repositories on the non-superuser
// application role, then proves the built-in authorization server is wired
// into discovery, registration, consent, token issuance, MCP protected routes,
// the User Portal grant list, and key-rotation revocation logging.
func TestOAuthASServerCompositionIntegration(t *testing.T) {
	admin, app, rls, cleanup := setupRememberProcessorIntegrationDB(t)
	t.Cleanup(cleanup)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)

	teamID := uuid.New()
	require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
		return tx.Exec(`
			INSERT INTO teams (id, name, description, metadata, config)
			VALUES (?::uuid, ?, '', '{}'::jsonb, '{}'::jsonb)
		`, teamID, "oauth composition "+teamID.String()).Error
	}))
	teamKey, err := crypto.GenerateRawKey()
	require.NoError(t, err)
	keyHash, err := crypto.HashKey(teamKey)
	require.NoError(t, err)
	credential := &domain.Credential{
		TeamID:    teamID,
		Name:      "oauth composition key",
		Role:      accessservice.CredentialRoleMember,
		Scopes:    []string{accessservice.CredentialScopeRead, accessservice.CredentialScopeWrite},
		KeyHash:   keyHash,
		KeyPrefix: crypto.GetKeyPrefix(teamKey),
		KeySuffix: crypto.GetKeySuffix(teamKey),
	}
	require.NoError(t, accesspostgres.NewCredentialRepository(admin, rls, nil).CreateCredential(ctx, credential))

	logs := &toolProgressLog{}
	logger := observability.NewConsoleWithHandler(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg := config.Config{RateLimitPerMinute: 1000, SSEMaxConcurrentStreams: 2}
	backend, err := buildInMemoryBackend(cfg)
	require.NoError(t, err)

	credentialRepo := accesspostgres.NewCredentialRepository(app, rls, nil)
	ssoRepo := accesspostgres.NewSSORepository(app, rls)
	auditService := buildAuditApplication(app)
	access := buildAccessApplication(accessApplicationDependencies{
		TeamRepo:              accesspostgres.NewTeamRepository(app, rls),
		CredentialRepo:        credentialRepo,
		ActiveCredentialRepo:  credentialRepo,
		CredentialActivity:    credentialRepo,
		CredentialBatch:       credentialRepo,
		SSORepo:               ssoRepo,
		PortalSessionRepo:     accesspostgres.NewUserPortalSessionRepository(app, rls),
		DirectoryIdentityRepo: accesspostgres.NewDirectoryIdentityRepository(app, rls),
		ControlIdentityRepo:   accesspostgres.NewControlIdentityRepository(app, rls),
		AuthVerifyConcurrency: 4,
		Audit:                 auditService,
		RuntimeConfig:         oauthCompositionRuntimeConfig{mcpPublicBaseURL: oauthCompositionIssuer},
		Logger:                logger,
		StatePurger:           backend.cleanupRepo,
		SessionInvalidator:    backend.cleanupRepo,
		OAuthASRepo:           accesspostgres.NewOAuthASRepository(app, rls),
		OAuthCredentials:      credentialRepo,
	})
	require.NotNil(t, access.OAuthAS)
	require.NotNil(t, access.OAuthGrantActivity)
	// Same lifecycle observer wiring as runActiveServer.
	credentialRepo.WithOAuthGrantRevocationObserver(access.OAuthAS)

	e, err := buildPublicServer(transportCompositionInputs{
		cfg:                      cfg,
		backend:                  backend,
		logger:                   logger,
		credentialLookupPrefixes: crypto.GetLookupPrefixes,
		toolRegistry:             registry.New(),
		credentialRepo:           credentialRepo,
		credentialVerifier:       access.CredentialVerifier,
		activityWriter:           access.ActivityWriter,
		teamService:              access.TeamService,
		credentialService:        access.CredentialService,
		ssoService:               access.SSOService,
		oauthAS:                  access.OAuthAS,
		oauthGrantActivity:       access.OAuthGrantActivity,
		portalSession:            access.PortalSessionService,
		directoryIdentity:        access.DirectoryIdentity,
		controlIdentity:          access.ControlIdentity,
		auditService:             auditService,
	}, densehttp.HealthConfig{})
	require.NoError(t, err)
	var admitted *middleware.Principal
	e.Use(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			err := next(c)
			if c.Request().URL.Path == "/mcp/c/"+oauthCompositionAlias {
				admitted = middleware.GetPrincipal(c.Request().Context())
			}
			return err
		}
	})

	// RFC 8414 metadata is served by the composed routes.
	metadata := serveOAuthComposition(t, e, http.MethodGet, "/.well-known/oauth-authorization-server", nil, nil)
	require.Equal(t, http.StatusOK, metadata.Code, metadata.Body.String())
	var document map[string]any
	require.NoError(t, json.Unmarshal(metadata.Body.Bytes(), &document))
	require.Equal(t, oauthCompositionIssuer, document["issuer"])
	require.Equal(t, oauthCompositionIssuer+"/oauth/register", document["registration_endpoint"])
	require.Equal(t, oauthCompositionIssuer+"/oauth/token", document["token_endpoint"])

	// RFC 7591 dynamic registration persists a public client.
	registration := serveOAuthComposition(t, e, http.MethodPost, "/oauth/register",
		strings.NewReader(`{"redirect_uris":["`+oauthCompositionRedirectURI+`"],"client_name":"Composition client","token_endpoint_auth_method":"client_secret_basic"}`),
		http.Header{echo.HeaderContentType: {echo.MIMEApplicationJSON}})
	require.Equal(t, http.StatusCreated, registration.Code, registration.Body.String())
	var registered map[string]any
	require.NoError(t, json.Unmarshal(registration.Body.Bytes(), &registered))
	clientID, _ := registered["client_id"].(string)
	require.True(t, strings.HasPrefix(clientID, "dmc_"), clientID)
	require.Equal(t, "none", registered["token_endpoint_auth_method"])
	require.NotContains(t, registered, "client_secret")

	// Authorization code flow with a team API key.
	accessToken := oauthCompositionAuthorize(t, e, clientID, teamKey)
	resource := "/mcp/c/" + oauthCompositionAlias

	admitted = nil
	mcp := serveOAuthComposition(t, e, http.MethodPost, resource, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), oauthCompositionBearer(accessToken))
	require.Equal(t, http.StatusOK, mcp.Code, mcp.Body.String())
	require.Contains(t, mcp.Body.String(), `"result"`)
	require.NotNil(t, admitted)
	require.Equal(t, teamID, admitted.TeamID)
	require.Equal(t, "oauth", admitted.AuthMethod)
	require.NotNil(t, admitted.CredentialID)
	require.Equal(t, credential.ID, *admitted.CredentialID)
	require.NotNil(t, admitted.OAuthGrantID)

	// Built-in tokens never authenticate the User Portal.
	session := serveOAuthComposition(t, e, http.MethodGet, "/ui/api/session", nil, oauthCompositionBearer(accessToken))
	require.Equal(t, http.StatusUnauthorized, session.Code, session.Body.String())

	// The backing key lists its own grant in the User Portal.
	listed := serveOAuthComposition(t, e, http.MethodGet, "/ui/api/oauth/grants", nil, oauthCompositionBearer(teamKey))
	require.Equal(t, http.StatusOK, listed.Code, listed.Body.String())
	var grants struct {
		Data struct {
			Grants []struct {
				ID         string   `json:"id"`
				ClientID   string   `json:"client_id"`
				Resource   string   `json:"resource"`
				AuthSource string   `json:"auth_source"`
				Scopes     []string `json:"scopes"`
			} `json:"grants"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(listed.Body.Bytes(), &grants))
	require.Len(t, grants.Data.Grants, 1)
	grant := grants.Data.Grants[0]
	require.Equal(t, admitted.OAuthGrantID.String(), grant.ID)
	require.Equal(t, clientID, grant.ClientID)
	require.Equal(t, oauthCompositionIssuer+resource, grant.Resource)
	require.Equal(t, domain.OAuthAuthSourceTeamKey, grant.AuthSource)
	require.Equal(t, []string{accessservice.CredentialScopeRead, accessservice.CredentialScopeWrite}, grant.Scopes)

	// Rotating the backing key revokes the grant in the same transaction and
	// reports it through the observer.
	_, rotatedKey, err := access.CredentialService.RotateForTeam(ctx, teamID, credential.ID, accessservice.CreateCredentialRequest{},
		nil, accessservice.CredentialRoleManager, "127.0.0.1", "oauth-composition-rotate")
	require.NoError(t, err)
	require.NotEmpty(t, rotatedKey)
	require.NotEqual(t, teamKey, rotatedKey)

	revoked := serveOAuthComposition(t, e, http.MethodPost, resource, strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`), oauthCompositionBearer(accessToken))
	require.Equal(t, http.StatusUnauthorized, revoked.Code, revoked.Body.String())

	record := findOAuthCompositionLog(t, logs.String(), map[string]string{
		"msg":               "oauth_grant_revoked",
		"stage":             "oauth_revoke",
		"revocation_reason": domain.OAuthRevokedKeyRotated,
		"grant_id":          grant.ID,
	})
	require.Equal(t, "INFO", record["level"])
	require.Equal(t, teamID.String(), record["team_id"])
	require.Equal(t, true, record["revoked_family"])
}

type oauthCompositionRuntimeConfig struct {
	mcpPublicBaseURL string
}

func (c oauthCompositionRuntimeConfig) SSORuntimeConfig(context.Context) (accessservice.SSORuntimeConfig, error) {
	return accessservice.SSORuntimeConfig{PublicBaseURL: c.mcpPublicBaseURL}, nil
}

func serveOAuthComposition(t *testing.T, e *echo.Echo, method, target string, body io.Reader, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, body)
	for name, values := range header {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func oauthCompositionBearer(token string) http.Header {
	return http.Header{
		echo.HeaderAuthorization: {"Bearer " + token},
		echo.HeaderContentType:   {echo.MIMEApplicationJSON},
	}
}

// oauthCompositionAuthorize runs /oauth/authorize, browser consent with a team
// API key, and the authorization-code exchange, returning the access token.
func oauthCompositionAuthorize(t *testing.T, e *echo.Echo, clientID, teamKey string) string {
	t.Helper()
	const verifier = "composition-verifier-0123456789-abcdefghijklmnopqrstuvwxyz"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	query := url.Values{
		"client_id":             {clientID},
		"redirect_uri":          {oauthCompositionRedirectURI},
		"response_type":         {"code"},
		"state":                 {"composition-state"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {oauthCompositionIssuer + "/mcp/c/" + oauthCompositionAlias},
	}
	start := serveOAuthComposition(t, e, http.MethodGet, "/oauth/authorize?"+query.Encode(), nil, nil)
	require.Equal(t, http.StatusFound, start.Code, start.Body.String())
	location, err := url.Parse(start.Header().Get(echo.HeaderLocation))
	require.NoError(t, err)
	require.Equal(t, "/ui/oauth/authorize", location.Path)
	requestID := location.Query().Get("request")
	require.NotEmpty(t, requestID)
	var binding *http.Cookie
	for _, cookie := range start.Result().Cookies() {
		if cookie.Name == densehttp.OAuthBrowserCookieName {
			binding = cookie
		}
	}
	require.NotNil(t, binding)
	require.Equal(t, "/oauth/requests/"+requestID, binding.Path)
	cookieHeader := http.Header{"Cookie": {binding.Name + "=" + binding.Value}}

	loaded := serveOAuthComposition(t, e, http.MethodGet, "/oauth/requests/"+requestID, nil, cookieHeader)
	require.Equal(t, http.StatusOK, loaded.Code, loaded.Body.String())
	var consent struct {
		Data struct {
			CSRFToken string `json:"csrf_token"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(loaded.Body.Bytes(), &consent))
	require.NotEmpty(t, consent.Data.CSRFToken)

	previewBody, err := json.Marshal(map[string]string{"team_key": teamKey})
	require.NoError(t, err)
	approveHeader := cookieHeader.Clone()
	approveHeader.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	approveHeader.Set(densehttp.OAuthConsentCSRFHeader, consent.Data.CSRFToken)
	preview := serveOAuthComposition(t, e, http.MethodPost, "/oauth/requests/"+requestID+"/preview-key", strings.NewReader(string(previewBody)), approveHeader.Clone())
	require.Equal(t, http.StatusOK, preview.Code)
	var reviewed struct {
		Data struct {
			ID string `json:"preview_id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(preview.Body.Bytes(), &reviewed))
	require.NotEmpty(t, reviewed.Data.ID)
	approveBody, err := json.Marshal(map[string]string{"method": accessservice.OAuthApprovalTeamKey, "team_key": teamKey, "preview_id": reviewed.Data.ID})
	require.NoError(t, err)
	approved := serveOAuthComposition(t, e, http.MethodPost, "/oauth/requests/"+requestID+"/approve", strings.NewReader(string(approveBody)), approveHeader)
	require.Equal(t, http.StatusOK, approved.Code, approved.Body.String())
	var approval struct {
		Data struct {
			RedirectURL string `json:"redirect_url"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(approved.Body.Bytes(), &approval))
	redirect, err := url.Parse(approval.Data.RedirectURL)
	require.NoError(t, err)
	require.Equal(t, oauthCompositionIssuer, redirect.Query().Get("iss"))
	code := redirect.Query().Get("code")
	require.NotEmpty(t, code)

	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"code_verifier": {verifier},
		"client_id":     {clientID},
		"redirect_uri":  {oauthCompositionRedirectURI},
	}
	issued := serveOAuthComposition(t, e, http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()),
		http.Header{echo.HeaderContentType: {"application/x-www-form-urlencoded"}})
	require.Equal(t, http.StatusOK, issued.Code, issued.Body.String())
	var tokens map[string]any
	require.NoError(t, json.Unmarshal(issued.Body.Bytes(), &tokens))
	require.NotContains(t, tokens, "data")
	accessToken, _ := tokens["access_token"].(string)
	require.True(t, strings.HasPrefix(accessToken, domain.OAuthAccessTokenPrefix), "access token prefix")
	return accessToken
}

// findOAuthCompositionLog returns the first JSON log record whose string
// fields equal every wanted value.
func findOAuthCompositionLog(t *testing.T, output string, want map[string]string) map[string]any {
	t.Helper()
	scanner := bufio.NewScanner(strings.NewReader(output))
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for scanner.Scan() {
		var record map[string]any
		if json.Unmarshal(scanner.Bytes(), &record) != nil {
			continue
		}
		matched := true
		for key, value := range want {
			if got, _ := record[key].(string); got != value {
				matched = false
				break
			}
		}
		if matched {
			return record
		}
	}
	require.NoError(t, scanner.Err())
	require.Failf(t, "log record not found", "want %v in:\n%s", want, output)
	return nil
}
