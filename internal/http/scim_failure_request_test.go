package http

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	nethttp "net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	cryptoutil "github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/observability"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/settings"
	settingscontract "github.com/markhuangai/dense-mem/internal/settings/contract"
	"github.com/stretchr/testify/require"
)

type securitySnapshotRepository struct {
	settingscontract.SecurityRepository
	ban *domain.SecurityIPBan
}

func (r *securitySnapshotRepository) GetSettings(context.Context) (*domain.SecuritySettings, error) {
	return &domain.SecuritySettings{Enabled: true, FailureThreshold: 1, FailureWindowSeconds: 600}, nil
}

func (r *securitySnapshotRepository) GetActiveBan(context.Context, string, time.Time) (*domain.SecurityIPBan, error) {
	return r.ban, nil
}
func (r *securitySnapshotRepository) RecordFailure(_ context.Context, ip, surface, reason string, _ int, at time.Time) (*domain.SecurityIPFailure, error) {
	return &domain.SecurityIPFailure{IP: ip, FailureCount: 1, LastFailedAt: at, LastReason: reason, LastSurface: surface}, nil
}
func (r *securitySnapshotRepository) UpsertBan(_ context.Context, ban *domain.SecurityIPBan) (bool, error) {
	r.ban = ban
	return true, nil
}

func TestDirectorySCIMOAuthFailureRequestDiagnostics(t *testing.T) {
	const valid = "valid-client-credential"
	const presented = "wrong+client/credential"
	const clientID = "directory-client-identity"
	hash, err := cryptoutil.HashKey(valid)
	require.NoError(t, err)
	for _, mode := range []string{"basic", "form", "query", "success", "basic_form", "basic_query", "duplicate_form", "form_query", "basic_success"} {
		t.Run(mode, func(t *testing.T) {
			directoryRepo := &directorySCIMRepositoryStub{connector: &domain.DirectoryConnector{ID: uuid.New(), Status: domain.DirectoryConnectorObserve, OAuthClientID: clientID, OAuthClientSecretHash: hash}, oauthTokens: make(map[string]directorySCIMOAuthToken)}
			directory := accessservice.NewDirectoryIdentityService(directoryRepo, accessservice.DirectoryIdentityConfig{})
			securityRepo := &securitySnapshotRepository{}
			var output bytes.Buffer
			logger := observability.NewWithHandler(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: observability.LevelTrace}))
			security := settings.NewSecurityServiceWithDiagnostics(securityRepo, nil, settings.SecurityDiagnosticsOptions{Protector: observability.NewCredentialProtector("configured-diagnostic-secret"), Logger: logger})
			h := &directorySCIMHandler{directory: directory, security: security}
			body := "grant_type=client_credentials&marker=original%2Bwire"
			path := "/scim/oauth/token"
			if mode == "form" || mode == "duplicate_form" || mode == "form_query" || mode == "basic_success" {
				body += "&client_id=" + url.QueryEscape(clientID) + "&client_secret=" + url.QueryEscape(presented)
			}
			if mode == "basic_form" || mode == "duplicate_form" {
				body += "&client_id=" + url.QueryEscape(clientID) + "&client_secret=" + url.QueryEscape(valid)
			}
			if mode == "query" {
				path += "?client_id=" + url.QueryEscape(clientID) + "&client_secret=" + url.QueryEscape(presented)
			}
			if mode == "basic_query" || mode == "form_query" {
				path += "?client_id=" + url.QueryEscape(clientID) + "&client_secret=" + url.QueryEscape(valid)
			}
			if mode == "success" {
				body += "&client_id=" + url.QueryEscape(clientID) + "&client_secret=" + url.QueryEscape(valid)
			}
			req := httptest.NewRequest(nethttp.MethodPost, path, strings.NewReader(body))
			req.RemoteAddr = "192.0.2.128:1234"
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			if strings.HasPrefix(mode, "basic") {
				secret := presented
				if mode == "basic_success" {
					secret = valid
				}
				req.SetBasicAuth(clientID, secret)
			}
			recorder := httptest.NewRecorder()
			ctx := echo.New().NewContext(req, recorder)
			require.NoError(t, h.oauthToken(ctx))
			if mode == "success" || mode == "basic_success" {
				require.Equal(t, nethttp.StatusOK, recorder.Code)
				require.Equal(t, "original+wire", ctx.Request().PostForm.Get("marker"))
				if mode == "basic_success" {
					require.Equal(t, presented, ctx.Request().PostForm.Get("client_secret"))
					require.Contains(t, observability.AuthenticationSecretsFromContext(ctx.Request().Context()), presented)
				} else {
					require.Equal(t, valid, ctx.Request().PostForm.Get("client_secret"))
				}
				require.Nil(t, securityRepo.ban)
				return
			}
			require.Equal(t, nethttp.StatusUnauthorized, recorder.Code)
			require.NotNil(t, securityRepo.ban)
			encoded, err := json.Marshal(securityRepo.ban.Metadata["last_request"])
			require.NoError(t, err)
			var snapshot domain.SecurityAuthFailureRequest
			require.NoError(t, json.Unmarshal(encoded, &snapshot))
			require.Contains(t, snapshot.Body, "marker=original%2Bwire")
			require.NotContains(t, string(encoded), presented)
			require.NotContains(t, string(encoded), url.QueryEscape(presented))
			require.NotContains(t, string(encoded), valid)
			require.NotContains(t, output.String(), presented)
			require.NotContains(t, output.String(), url.QueryEscape(presented))
			require.NotContains(t, output.String(), valid)
			require.Contains(t, output.String(), "security.auth_failure.request")
			if strings.HasPrefix(mode, "basic") {
				require.Equal(t, "basic", snapshot.AuthScheme)
			} else {
				require.Equal(t, "client_secret", snapshot.AuthScheme)
			}
			require.Len(t, snapshot.CredentialFingerprint, 64)
		})
	}
}

func TestControlExchangeFailureProtectsAuthenticationDiagnostics(t *testing.T) {
	const token = "wrong-control-fixture"
	const session = "presented-session-fixture"
	const csrf = "presented-csrf-fixture"
	repo := &securitySnapshotRepository{}
	var output bytes.Buffer
	logger := observability.NewWithHandler(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: observability.LevelTrace}))
	security := settings.NewSecurityServiceWithDiagnostics(repo, nil, settings.SecurityDiagnosticsOptions{
		Protector: observability.NewCredentialProtector("configured-fixture"),
		Logger:    logger,
	})
	identity := accessservice.NewControlIdentityService(newControlIdentityHTTPRepository(), nil, accessservice.ControlIdentityConfig{})
	handler := &controlIdentityHandler{controlIdentity: identity, controlToken: "configured-fixture", security: security}
	server := echo.New()
	server.HTTPErrorHandler = httperr.ErrorHandler
	registerControlIdentityRoutes(server, handler)
	request := httptest.NewRequest(nethttp.MethodPost, "/control/auth/session", strings.NewReader("diagnostic marker"))
	request.RemoteAddr = "192.0.2.128:1234"
	request.Header.Set("X-Control-Portal-Token", token)
	request.AddCookie(&nethttp.Cookie{Name: accessservice.ControlSessionCookieName, Value: session})
	request.Header.Set(accessservice.ControlCSRFHeaderName, csrf)
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusUnauthorized, response.Code)
	require.NotNil(t, repo.ban)
	snapshot, err := json.Marshal(repo.ban.Metadata["last_request"])
	require.NoError(t, err)
	for _, secret := range []string{token, session, csrf, "configured-fixture"} {
		require.NotContains(t, string(snapshot), secret)
		require.NotContains(t, output.String(), secret)
	}
	require.Contains(t, output.String(), "security.auth_failure.request")
}
