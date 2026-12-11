package http

import (
	"context"
	"encoding/json"
	"errors"
	nethttp "net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/config"
	cryptoutil "github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/storage/inmem"
)

func TestDirectorySCIMUserLifecycleAndConnectorIsolation(t *testing.T) {
	t.Parallel()
	connectorID := uuid.New()
	bearerToken := "directory-test-token"
	bearerHash, err := cryptoutil.HashKey(bearerToken)
	require.NoError(t, err)
	repo := &directorySCIMRepositoryStub{
		connector: &domain.DirectoryConnector{
			ID:              connectorID,
			ProviderID:      uuid.New(),
			Status:          domain.DirectoryConnectorObserve,
			BearerTokenHash: bearerHash,
		},
		users:  make(map[uuid.UUID]*domain.DirectoryUser),
		groups: make(map[uuid.UUID]*domain.DirectoryGroup),
	}
	directory := accessservice.NewDirectoryIdentityService(repo, accessservice.DirectoryIdentityConfig{})
	e := echo.New()
	require.NoError(t, RegisterDirectorySCIM(e, directory, DirectorySCIMConfig{}))

	userBody := `{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"externalId":"entra-user-1","userName":"alex@example.com","displayName":"Alex Example","active":true,"emails":[{"value":"alex@example.com","type":"work","primary":true}]}`
	request := httptest.NewRequest(nethttp.MethodPost, "/scim/v2/"+connectorID.String()+"/Users", strings.NewReader(userBody))
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	request.Header.Set(echo.HeaderContentType, "application/scim+json")
	response := httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusCreated, response.Code, response.Body.String())
	var created struct {
		ID       string `json:"id"`
		External string `json:"externalId"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &created))
	require.NotEmpty(t, created.ID)
	require.Equal(t, "entra-user-1", created.External)

	duplicateBody := `{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"externalId":"entra-user-1","userName":"alex@example.com","displayName":"Unexpected overwrite","active":true}`
	request = httptest.NewRequest(nethttp.MethodPost, "/scim/v2/"+connectorID.String()+"/Users", strings.NewReader(duplicateBody))
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	request.Header.Set(echo.HeaderContentType, "application/scim+json")
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusConflict, response.Code, response.Body.String())

	request = httptest.NewRequest(nethttp.MethodGet, "/scim/v2/"+connectorID.String()+"/Users/"+created.ID, nil)
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusOK, response.Code, response.Body.String())
	userID, err := uuid.Parse(created.ID)
	require.NoError(t, err)
	require.Contains(t, response.Body.String(), `"displayName":"Alex Example"`)

	replacement := `{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"externalId":"entra-user-1","userName":"alex@example.com","displayName":"Alex Updated","active":true}`
	request = httptest.NewRequest(nethttp.MethodPut, "/scim/v2/"+connectorID.String()+"/Users/"+created.ID, strings.NewReader(replacement))
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	request.Header.Set(echo.HeaderContentType, "application/scim+json")
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusOK, response.Code, response.Body.String())
	require.Empty(t, repo.users[userID].Email)

	request = httptest.NewRequest(nethttp.MethodGet, "/scim/v2/"+connectorID.String()+"/Users?filter=userName%20eq%20%22ALEX@example.com%22", nil)
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusOK, response.Code, response.Body.String())
	var listed struct {
		TotalResults int `json:"totalResults"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &listed))
	require.Equal(t, 1, listed.TotalResults)

	patch := `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"Replace","path":"active","value":false}]}`
	request = httptest.NewRequest(nethttp.MethodPatch, "/scim/v2/"+connectorID.String()+"/Users/"+created.ID, strings.NewReader(patch))
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	request.Header.Set(echo.HeaderContentType, "application/scim+json")
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusOK, response.Code, response.Body.String())
	require.False(t, repo.users[userID].Active)

	request = httptest.NewRequest(nethttp.MethodDelete, "/scim/v2/"+connectorID.String()+"/Users/"+created.ID, nil)
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusNoContent, response.Code, response.Body.String())

	request = httptest.NewRequest(nethttp.MethodGet, "/scim/v2/"+connectorID.String()+"/Users", nil)
	request.Header.Set(echo.HeaderAuthorization, "Bearer wrong-token")
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusUnauthorized, response.Code)
	require.Contains(t, response.Header().Get(echo.HeaderContentType), "application/scim+json")
}

func TestDirectorySCIMGroupAndOAuthLifecycle(t *testing.T) {
	t.Parallel()

	connectorID := uuid.New()
	bearerToken := "directory-group-token"
	bearerHash, err := cryptoutil.HashKey(bearerToken)
	require.NoError(t, err)
	clientSecret := "directory-client-secret"
	clientSecretHash, err := cryptoutil.HashKey(clientSecret)
	require.NoError(t, err)
	repo := &directorySCIMRepositoryStub{
		connector: &domain.DirectoryConnector{
			ID:                    connectorID,
			ProviderID:            uuid.New(),
			Status:                domain.DirectoryConnectorObserve,
			BearerTokenHash:       bearerHash,
			OAuthClientID:         "directory-client",
			OAuthClientSecretHash: clientSecretHash,
		},
		users:       make(map[uuid.UUID]*domain.DirectoryUser),
		groups:      make(map[uuid.UUID]*domain.DirectoryGroup),
		oauthTokens: make(map[string]directorySCIMOAuthToken),
	}
	directory := accessservice.NewDirectoryIdentityService(repo, accessservice.DirectoryIdentityConfig{})
	e := echo.New()
	require.NoError(t, RegisterDirectorySCIM(e, directory, DirectorySCIMConfig{PublicBaseURL: "https://scim.example.com"}))

	createUser := func(externalID, userName string) string {
		body := `{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"externalId":"` + externalID + `","userName":"` + userName + `","displayName":"` + userName + `","active":true}`
		request := httptest.NewRequest(nethttp.MethodPost, "/scim/v2/"+connectorID.String()+"/Users", strings.NewReader(body))
		request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
		request.Header.Set(echo.HeaderContentType, "application/scim+json")
		response := httptest.NewRecorder()
		e.ServeHTTP(response, request)
		require.Equal(t, nethttp.StatusCreated, response.Code, response.Body.String())
		var resource struct {
			ID string `json:"id"`
		}
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &resource))
		return resource.ID
	}

	firstUserID := createUser("entra-user-1", "alex@example.com")
	secondUserID := createUser("entra-user-2", "bea@example.com")
	request := httptest.NewRequest(nethttp.MethodGet, "/scim/v2/"+connectorID.String()+"/Users?startIndex=2&count=1", nil)
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	response := httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"totalResults":2`)
	require.Contains(t, response.Body.String(), `"userName":"bea@example.com"`)
	request = httptest.NewRequest(nethttp.MethodGet, "/scim/v2/"+connectorID.String()+"/Users", nil)
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusOK, response.Code, response.Body.String())
	var defaultPage struct {
		Resources []json.RawMessage `json:"Resources"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &defaultPage))
	require.Len(t, defaultPage.Resources, 2)
	groupBody := `{"schemas":["urn:ietf:params:scim:schemas:core:2.0:Group"],"externalId":"entra-research-manager","displayName":"ResearchManager","members":[{"value":"` + firstUserID + `"},{"value":"` + secondUserID + `"}]}`
	request = httptest.NewRequest(nethttp.MethodPost, "/scim/v2/"+connectorID.String()+"/Groups", strings.NewReader(groupBody))
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	request.Header.Set(echo.HeaderContentType, "application/scim+json")
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusCreated, response.Code, response.Body.String())
	var groupResource struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &groupResource))
	groupID, err := uuid.Parse(groupResource.ID)
	require.NoError(t, err)
	require.Len(t, repo.groups[groupID].Members, 2)

	request = httptest.NewRequest(nethttp.MethodPost, "/scim/v2/"+connectorID.String()+"/Groups", strings.NewReader(groupBody))
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	request.Header.Set(echo.HeaderContentType, "application/scim+json")
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusConflict, response.Code, response.Body.String())

	request = httptest.NewRequest(nethttp.MethodGet, "/scim/v2/"+connectorID.String()+"/Groups/"+groupResource.ID, nil)
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusOK, response.Code, response.Body.String())

	request = httptest.NewRequest(nethttp.MethodGet, "/scim/v2/"+connectorID.String()+"/Groups?filter=displayName%20eq%20%22ResearchManager%22", nil)
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"totalResults":1`)

	patch := `{"schemas":["urn:ietf:params:scim:api:messages:2.0:PatchOp"],"Operations":[{"op":"Replace","path":"displayName","value":"ResearchTeamManager"},{"op":"Remove","path":"members[value eq \"` + secondUserID + `\"]"}]}`
	request = httptest.NewRequest(nethttp.MethodPatch, "/scim/v2/"+connectorID.String()+"/Groups/"+groupResource.ID, strings.NewReader(patch))
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	request.Header.Set(echo.HeaderContentType, "application/scim+json")
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusOK, response.Code, response.Body.String())
	require.Equal(t, "ResearchTeamManager", repo.groups[groupID].DisplayName)
	require.Len(t, repo.groups[groupID].Members, 1)

	replace := `{"schemas":["urn:ietf:params:scim:schemas:core:2.0:Group"],"externalId":"entra-research-manager","displayName":"ResearchManager","members":[{"value":"` + secondUserID + `"}]}`
	request = httptest.NewRequest(nethttp.MethodPut, "/scim/v2/"+connectorID.String()+"/Groups/"+groupResource.ID, strings.NewReader(replace))
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	request.Header.Set(echo.HeaderContentType, "application/scim+json")
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusOK, response.Code, response.Body.String())
	require.Equal(t, "ResearchManager", repo.groups[groupID].DisplayName)
	require.Len(t, repo.groups[groupID].Members, 1)

	request = httptest.NewRequest(nethttp.MethodDelete, "/scim/v2/"+connectorID.String()+"/Groups/"+groupResource.ID, nil)
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusNoContent, response.Code, response.Body.String())
	require.False(t, repo.groups[groupID].Active)

	request = httptest.NewRequest(nethttp.MethodPut, "/scim/v2/"+connectorID.String()+"/Users/"+firstUserID, strings.NewReader(`{"schemas":["urn:ietf:params:scim:schemas:core:2.0:User"],"externalId":"entra-user-1","userName":"alex@example.com","displayName":"Alex Updated","active":true}`))
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	request.Header.Set(echo.HeaderContentType, "application/scim+json")
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusOK, response.Code, response.Body.String())
	firstUserUUID := uuid.MustParse(firstUserID)
	require.Equal(t, "Alex Updated", repo.users[firstUserUUID].DisplayName)

	request = httptest.NewRequest(nethttp.MethodDelete, "/scim/v2/"+connectorID.String()+"/Users/"+firstUserID, nil)
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusNoContent, response.Code, response.Body.String())
	require.False(t, repo.users[firstUserUUID].Active)

	request = httptest.NewRequest(nethttp.MethodPost, "/scim/oauth/token", strings.NewReader("grant_type=client_credentials"))
	request.SetBasicAuth("directory-client", clientSecret)
	request.Header.Set(echo.HeaderContentType, "application/x-www-form-urlencoded")
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusOK, response.Code, response.Body.String())
	require.Equal(t, "no-store", response.Header().Get(echo.HeaderCacheControl))
	require.Equal(t, "no-cache", response.Header().Get("Pragma"))
	var tokenResponse struct {
		AccessToken string `json:"access_token"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &tokenResponse))
	require.NotEmpty(t, tokenResponse.AccessToken)

	request = httptest.NewRequest(nethttp.MethodGet, "/scim/v2/"+connectorID.String()+"/ServiceProviderConfig", nil)
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+tokenResponse.AccessToken)
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"patch"`)
}

func TestDirectorySCIMRejectsMalformedOrUnauthorizedRequestsWithoutLeakingState(t *testing.T) {
	t.Parallel()

	require.Error(t, RegisterDirectorySCIM(nil, nil, DirectorySCIMConfig{}))
	e := echo.New()
	require.Error(t, RegisterDirectorySCIM(e, nil, DirectorySCIMConfig{}))

	connectorID := uuid.New()
	bearerToken := "directory-safe-error-token"
	bearerHash, err := cryptoutil.HashKey(bearerToken)
	require.NoError(t, err)
	repo := &directorySCIMRepositoryStub{
		connector: &domain.DirectoryConnector{
			ID:              connectorID,
			ProviderID:      uuid.New(),
			Status:          domain.DirectoryConnectorObserve,
			BearerTokenHash: bearerHash,
		},
		users:  make(map[uuid.UUID]*domain.DirectoryUser),
		groups: make(map[uuid.UUID]*domain.DirectoryGroup),
	}
	directory := accessservice.NewDirectoryIdentityService(repo, accessservice.DirectoryIdentityConfig{})
	require.NoError(t, RegisterDirectorySCIM(e, directory, DirectorySCIMConfig{}))

	request := httptest.NewRequest(nethttp.MethodGet, "/scim/v2/not-a-uuid/Users", nil)
	response := httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusNotFound, response.Code)

	request = httptest.NewRequest(nethttp.MethodGet, "/scim/v2/"+connectorID.String()+"/Users", nil)
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusUnauthorized, response.Code)

	request = httptest.NewRequest(nethttp.MethodGet, "/scim/v2/"+connectorID.String()+"/Users/not-a-uuid", nil)
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusNotFound, response.Code)

	request = httptest.NewRequest(nethttp.MethodGet, "/scim/v2/"+connectorID.String()+"/Users/"+uuid.NewString(), nil)
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusNotFound, response.Code)

	request = httptest.NewRequest(nethttp.MethodGet, "/scim/v2/"+connectorID.String()+"/Groups/"+uuid.NewString(), nil)
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusNotFound, response.Code)

	request = httptest.NewRequest(nethttp.MethodPost, "/scim/oauth/token", strings.NewReader("grant_type=password"))
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusBadRequest, response.Code)
	require.Contains(t, response.Body.String(), "unsupported_grant_type")

	request = httptest.NewRequest(nethttp.MethodPost, "/scim/oauth/token", strings.NewReader("grant_type=client_credentials"))
	request.SetBasicAuth("missing", "wrong")
	request.Header.Set(echo.HeaderContentType, "application/x-www-form-urlencoded")
	response = httptest.NewRecorder()
	e.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusUnauthorized, response.Code)
	require.Contains(t, response.Body.String(), "invalid_client")

	runtimeFailure := echo.New()
	require.NoError(t, RegisterDirectorySCIM(runtimeFailure, directory, DirectorySCIMConfig{RuntimeConfig: controlIdentityHTTPRuntime{err: errors.New("runtime unavailable")}}))
	request = httptest.NewRequest(nethttp.MethodGet, "/scim/v2/"+connectorID.String()+"/ServiceProviderConfig", nil)
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+bearerToken)
	response = httptest.NewRecorder()
	runtimeFailure.ServeHTTP(response, request)
	require.Equal(t, nethttp.StatusInternalServerError, response.Code)
}

func TestDirectorySCIMRoutesAreRateLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(49200 * time.Millisecond)

		connectorID := uuid.New()
		repo := &directorySCIMRepositoryStub{
			connector: &domain.DirectoryConnector{ID: connectorID, ProviderID: uuid.New(), Status: domain.DirectoryConnectorObserve},
			users:     make(map[uuid.UUID]*domain.DirectoryUser),
			groups:    make(map[uuid.UUID]*domain.DirectoryGroup),
		}
		directory := accessservice.NewDirectoryIdentityService(repo, accessservice.DirectoryIdentityConfig{})
		e := echo.New()
		e.HTTPErrorHandler = httperr.ErrorHandler
		require.NoError(t, RegisterDirectorySCIM(e, directory, DirectorySCIMConfig{
			RateLimitSvc: accessservice.NewRateLimitService(inmem.NewInMemoryRateLimitStore()),
			Config:       &config.Config{RateLimitPerMinute: 1},
		}))

		for _, path := range []string{"/scim/v2/" + connectorID.String(), "/scim/v2/" + connectorID.String() + "/Users"} {
			response := httptest.NewRecorder()
			e.ServeHTTP(response, httptest.NewRequest("SEARCH", path, nil))
			require.Equal(t, nethttp.StatusMethodNotAllowed, response.Code)
			require.Contains(t, response.Header().Get("Allow"), nethttp.MethodGet)
			require.Empty(t, response.Header().Get("X-RateLimit-Limit"))
		}

		for _, testCase := range []struct {
			name    string
			method  string
			path    string
			request func(*nethttp.Request)
		}{
			{
				name:   "token",
				method: nethttp.MethodPost,
				path:   "/scim/oauth/token",
				request: func(request *nethttp.Request) {
					request.SetBasicAuth("missing", "wrong")
				},
			},
			{
				name:    "protocol",
				method:  nethttp.MethodGet,
				path:    "/scim/v2/" + connectorID.String() + "/Users",
				request: func(*nethttp.Request) {},
			},
		} {
			request := httptest.NewRequest(testCase.method, testCase.path, nil)
			testCase.request(request)
			response := httptest.NewRecorder()
			e.ServeHTTP(response, request)
			require.NotEqual(t, nethttp.StatusTooManyRequests, response.Code, "%s: %s", testCase.name, response.Body.String())
			require.Empty(t, response.Header().Get("Retry-After"), testCase.name)
			require.Equal(t, "1", response.Header().Get("X-RateLimit-Limit"), testCase.name)

			request = httptest.NewRequest(testCase.method, testCase.path, nil)
			testCase.request(request)
			response = httptest.NewRecorder()
			e.ServeHTTP(response, request)
			require.Equal(t, nethttp.StatusTooManyRequests, response.Code, "%s: %s", testCase.name, response.Body.String())
			require.Equal(t, "11", response.Header().Get("Retry-After"), testCase.name)
		}
	})
}

type scimContextCapturingVerifier struct {
	ctx context.Context
}

func (v *scimContextCapturingVerifier) Verify(ctx context.Context, _, _ string) (bool, error) {
	v.ctx = ctx
	return true, nil
}

func TestDirectorySCIMAuthenticatedRequestProtectsBearerAndPreservesOriginal(t *testing.T) {
	connectorID := uuid.New()
	rawToken := "scim-bearer-secret"
	original := httptest.NewRequest(nethttp.MethodGet, "/scim/v2/"+connectorID.String()+"/Users", nil)
	original.Header.Set(echo.HeaderAuthorization, "Bearer "+rawToken)

	forwarded := directorySCIMAuthenticatedRequest(original, connectorID, rawToken)
	require.NotNil(t, forwarded)
	assert.Empty(t, forwarded.Header.Get(echo.HeaderAuthorization))
	assert.Equal(t, "Bearer "+rawToken, original.Header.Get(echo.HeaderAuthorization))
	assert.Equal(t, []string{rawToken}, requestctx.AuthenticationSecretsFromContext(forwarded.Context()))
	assert.True(t, requestctx.AuthenticationVerifiedFromContext(forwarded.Context()))
	gotConnectorID, err := directorySCIMConnectorID(forwarded)
	require.NoError(t, err)
	assert.Equal(t, connectorID, gotConnectorID)
}

func TestDirectorySCIMOAuthTokenVerificationReceivesProtectedSecretContext(t *testing.T) {
	clientSecret := "scim-client-secret"
	connectorID := uuid.New()
	verifier := &scimContextCapturingVerifier{}
	repo := &directorySCIMRepositoryStub{
		connector: &domain.DirectoryConnector{
			ID:                    connectorID,
			Status:                domain.DirectoryConnectorObserve,
			OAuthClientID:         "scim-client",
			OAuthClientSecretHash: "encoded-secret",
		},
		oauthTokens: make(map[string]directorySCIMOAuthToken),
	}
	directory := accessservice.NewDirectoryIdentityService(repo, accessservice.DirectoryIdentityConfig{CredentialVerifier: verifier})
	h := &directorySCIMHandler{directory: directory}
	e := echo.New()
	request := httptest.NewRequest(nethttp.MethodPost, "/scim/oauth/token", strings.NewReader("grant_type=client_credentials"))
	request.SetBasicAuth("scim-client", clientSecret)
	request.Header.Set(echo.HeaderContentType, "application/x-www-form-urlencoded")
	response := httptest.NewRecorder()
	ctx := e.NewContext(request, response)
	err := h.oauthToken(ctx)
	require.NoError(t, err)
	require.NotNil(t, verifier.ctx)
	authorization := request.Header.Get(echo.HeaderAuthorization)
	basicToken := strings.TrimSpace(strings.TrimPrefix(authorization, "Basic "))
	wantSecrets := []string{clientSecret, basicToken, authorization}
	assert.ElementsMatch(t, wantSecrets, requestctx.AuthenticationSecretsFromContext(verifier.ctx))
	assert.ElementsMatch(t, wantSecrets, requestctx.AuthenticationSecretsFromContext(ctx.Request().Context()))
}

func TestDirectorySCIMOAuthFailureRetainsOuterSecretContext(t *testing.T) {
	clientID := "scim-client"
	validSecret := "scim-valid-secret"
	presentedSecret := "scim-presented-secret"
	secretHash, err := cryptoutil.HashKey(validSecret)
	require.NoError(t, err)
	repo := &directorySCIMRepositoryStub{connector: &domain.DirectoryConnector{
		ID:                    uuid.New(),
		Status:                domain.DirectoryConnectorObserve,
		OAuthClientID:         clientID,
		OAuthClientSecretHash: secretHash,
	}}
	directory := accessservice.NewDirectoryIdentityService(repo, accessservice.DirectoryIdentityConfig{})
	h := &directorySCIMHandler{directory: directory}
	e := echo.New()
	request := httptest.NewRequest(nethttp.MethodPost, "/scim/oauth/token", strings.NewReader("grant_type=client_credentials"))
	request.SetBasicAuth(clientID, presentedSecret)
	request.Header.Set(echo.HeaderContentType, "application/x-www-form-urlencoded")
	recorder := httptest.NewRecorder()
	ctx := e.NewContext(request, recorder)

	require.NoError(t, h.oauthToken(ctx))
	assert.Equal(t, nethttp.StatusUnauthorized, recorder.Code)
	authorization := request.Header.Get(echo.HeaderAuthorization)
	basicToken := strings.TrimSpace(strings.TrimPrefix(authorization, "Basic "))
	assert.ElementsMatch(t, []string{presentedSecret, basicToken, authorization}, requestctx.AuthenticationSecretsFromContext(ctx.Request().Context()))
}

func TestDirectorySCIMOuterRequestRetainsAuthenticatedSecrets(t *testing.T) {
	connectorID := uuid.New()
	rawToken := "scim-bearer-secret"
	verifier := &scimContextCapturingVerifier{}
	bearerHash, err := cryptoutil.HashKey(rawToken)
	require.NoError(t, err)
	repo := &directorySCIMRepositoryStub{connector: &domain.DirectoryConnector{
		ID: connectorID, Status: domain.DirectoryConnectorObserve, BearerTokenHash: bearerHash,
	}}
	directory := accessservice.NewDirectoryIdentityService(repo, accessservice.DirectoryIdentityConfig{CredentialVerifier: verifier})
	h := &directorySCIMHandler{directory: directory}
	e := echo.New()
	request := httptest.NewRequest(nethttp.MethodGet, "/scim/v2/"+connectorID.String()+"/ServiceProviderConfig", nil)
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+rawToken)
	ctx := e.NewContext(request, httptest.NewRecorder())
	ctx.SetPathValues(echo.PathValues{{Name: "connectorId", Value: connectorID.String()}, {Name: "*", Value: "ServiceProviderConfig"}})

	require.NoError(t, h.serve(ctx))
	assert.Equal(t, []string{rawToken}, requestctx.AuthenticationSecretsFromContext(ctx.Request().Context()))
}

func TestDirectorySCIMFailureRetainsOuterBearerSecretContext(t *testing.T) {
	connectorID := uuid.New()
	validToken := "scim-valid-bearer"
	presentedToken := "scim-presented-bearer"
	bearerHash, err := cryptoutil.HashKey(validToken)
	require.NoError(t, err)
	repo := &directorySCIMRepositoryStub{connector: &domain.DirectoryConnector{
		ID:              connectorID,
		Status:          domain.DirectoryConnectorObserve,
		BearerTokenHash: bearerHash,
	}}
	directory := accessservice.NewDirectoryIdentityService(repo, accessservice.DirectoryIdentityConfig{})
	h := &directorySCIMHandler{directory: directory}
	e := echo.New()
	request := httptest.NewRequest(nethttp.MethodGet, "/scim/v2/"+connectorID.String()+"/Users", nil)
	request.Header.Set(echo.HeaderAuthorization, "Bearer "+presentedToken)
	recorder := httptest.NewRecorder()
	ctx := e.NewContext(request, recorder)
	ctx.SetPathValues(echo.PathValues{{Name: "connectorId", Value: connectorID.String()}, {Name: "*", Value: "Users"}})

	require.NoError(t, h.serve(ctx))
	assert.Equal(t, nethttp.StatusUnauthorized, recorder.Code)
	assert.Equal(t, []string{presentedToken}, requestctx.AuthenticationSecretsFromContext(ctx.Request().Context()))
}

type directorySCIMRepositoryStub struct {
	accessservice.DirectoryIdentityStore
	connector       *domain.DirectoryConnector
	users           map[uuid.UUID]*domain.DirectoryUser
	groups          map[uuid.UUID]*domain.DirectoryGroup
	oauthTokens     map[string]directorySCIMOAuthToken
	appliedPlans    []domain.DirectoryReconcilePlan
	activationPlans []domain.DirectoryReconcilePlan
	adoptions       []directorySCIMTeamAdoption
}

type directorySCIMOAuthToken struct {
	connectorID uuid.UUID
	expiresAt   time.Time
}

type directorySCIMTeamAdoption struct {
	connectorID uuid.UUID
	groupID     uuid.UUID
	teamID      uuid.UUID
}

func (r *directorySCIMRepositoryStub) CreateDirectoryConnector(_ context.Context, connector *domain.DirectoryConnector) error {
	if connector.ID == uuid.Nil {
		connector.ID = uuid.New()
	}
	copy := *connector
	r.connector = &copy
	return nil
}

func (r *directorySCIMRepositoryStub) GetDirectoryConnector(_ context.Context, id uuid.UUID) (*domain.DirectoryConnector, error) {
	if r.connector == nil || r.connector.ID != id {
		return nil, nil
	}
	copy := *r.connector
	return &copy, nil
}

func (r *directorySCIMRepositoryStub) GetDirectoryConnectorByProviderID(_ context.Context, providerID uuid.UUID) (*domain.DirectoryConnector, error) {
	if r.connector == nil || r.connector.ProviderID != providerID {
		return nil, nil
	}
	copy := *r.connector
	return &copy, nil
}

func (r *directorySCIMRepositoryStub) ListDirectoryConnectors(context.Context) ([]*domain.DirectoryConnector, error) {
	if r.connector == nil {
		return []*domain.DirectoryConnector{}, nil
	}
	copy := *r.connector
	return []*domain.DirectoryConnector{&copy}, nil
}

func (r *directorySCIMRepositoryStub) UpdateDirectoryConnector(_ context.Context, connector *domain.DirectoryConnector) error {
	if r.connector == nil || r.connector.ID != connector.ID {
		return nil
	}
	copy := *connector
	r.connector = &copy
	return nil
}

func (r *directorySCIMRepositoryStub) SetDirectoryConnectorStatus(_ context.Context, connectorID uuid.UUID, status domain.DirectoryConnectorStatus, _ *time.Time) error {
	if r.connector != nil && r.connector.ID == connectorID {
		r.connector.Status = status
	}
	return nil
}

func (r *directorySCIMRepositoryStub) SetDirectoryCredentials(_ context.Context, connectorID uuid.UUID, version int, bearerHash, clientID, secretHash string) error {
	if r.connector == nil || r.connector.ID != connectorID {
		return nil
	}
	r.connector.CredentialVersion = version
	r.connector.BearerTokenHash = bearerHash
	r.connector.OAuthClientID = clientID
	r.connector.OAuthClientSecretHash = secretHash
	return nil
}

func (r *directorySCIMRepositoryStub) GetDirectoryOAuthToken(_ context.Context, connectorID uuid.UUID, tokenHash string) (bool, error) {
	token, ok := r.oauthTokens[tokenHash]
	return ok && token.connectorID == connectorID && token.expiresAt.After(time.Now()), nil
}

func (r *directorySCIMRepositoryStub) GetDirectoryConnectorByOAuthClientID(_ context.Context, clientID string) (*domain.DirectoryConnector, error) {
	if r.connector == nil || r.connector.OAuthClientID != clientID {
		return nil, nil
	}
	copy := *r.connector
	return &copy, nil
}

func (r *directorySCIMRepositoryStub) CreateDirectoryOAuthToken(_ context.Context, connectorID uuid.UUID, tokenHash string, expiresAt time.Time) error {
	if r.oauthTokens == nil {
		r.oauthTokens = make(map[string]directorySCIMOAuthToken)
	}
	r.oauthTokens[tokenHash] = directorySCIMOAuthToken{connectorID: connectorID, expiresAt: expiresAt}
	return nil
}

func (r *directorySCIMRepositoryStub) DeleteExpiredDirectoryOAuthTokens(_ context.Context, now time.Time) error {
	for tokenHash, token := range r.oauthTokens {
		if !token.expiresAt.After(now) {
			delete(r.oauthTokens, tokenHash)
		}
	}
	return nil
}

func (r *directorySCIMRepositoryStub) UpsertDirectoryUser(_ context.Context, user domain.DirectoryUser) (*domain.DirectoryUser, error) {
	if user.ID == uuid.Nil {
		for _, existing := range r.users {
			if existing.ConnectorID == user.ConnectorID && existing.ExternalID != "" && existing.ExternalID == user.ExternalID {
				user.ID = existing.ID
				break
			}
		}
		if user.ID == uuid.Nil {
			user.ID = uuid.New()
		}
	}
	if user.IdentityID == uuid.Nil {
		user.IdentityID = uuid.New()
	}
	copy := user
	r.users[user.ID] = &copy
	return &copy, nil
}

func (r *directorySCIMRepositoryStub) CreateDirectoryUser(ctx context.Context, user domain.DirectoryUser) (*domain.DirectoryUser, error) {
	for _, existing := range r.users {
		if existing.ConnectorID != user.ConnectorID {
			continue
		}
		if (user.ExternalID != "" && existing.ExternalID == user.ExternalID) || strings.EqualFold(existing.UserName, user.UserName) {
			return nil, accessservice.ErrDirectoryResourceConflict
		}
	}
	return r.UpsertDirectoryUser(ctx, user)
}

func (r *directorySCIMRepositoryStub) GetDirectoryUser(_ context.Context, connectorID, userID uuid.UUID) (*domain.DirectoryUser, error) {
	if r.connector == nil || r.connector.ID != connectorID || r.users[userID] == nil {
		return nil, nil
	}
	copy := *r.users[userID]
	return &copy, nil
}

func (r *directorySCIMRepositoryStub) ListDirectoryUsers(_ context.Context, connectorID uuid.UUID) ([]*domain.DirectoryUser, error) {
	if r.connector == nil || r.connector.ID != connectorID {
		return []*domain.DirectoryUser{}, nil
	}
	users := make([]*domain.DirectoryUser, 0, len(r.users))
	for _, user := range r.users {
		if user.ConnectorID != connectorID {
			continue
		}
		copy := *user
		users = append(users, &copy)
	}
	sort.Slice(users, func(i, j int) bool { return users[i].UserName < users[j].UserName })
	return users, nil
}

func (r *directorySCIMRepositoryStub) ListDirectoryUsersPage(ctx context.Context, connectorID uuid.UUID, request domain.DirectoryPageRequest) ([]*domain.DirectoryUser, int, error) {
	users, err := r.ListDirectoryUsers(ctx, connectorID)
	if err != nil {
		return nil, 0, err
	}
	filtered := make([]*domain.DirectoryUser, 0, len(users))
	for _, user := range users {
		if user != nil && directorySCIMUserMatches(*user, directorySCIMFilter{field: request.FilterField, value: request.FilterValue}) {
			filtered = append(filtered, user)
		}
	}
	total := len(filtered)
	if request.Offset >= total || request.Limit == 0 {
		return []*domain.DirectoryUser{}, total, nil
	}
	end := request.Offset + request.Limit
	if end > total {
		end = total
	}
	return filtered[request.Offset:end], total, nil
}

func (r *directorySCIMRepositoryStub) UpsertDirectoryGroup(_ context.Context, group domain.DirectoryGroup) (*domain.DirectoryGroup, error) {
	if group.ID == uuid.Nil {
		group.ID = uuid.New()
	}
	copy := group
	r.groups[group.ID] = &copy
	return &copy, nil
}

func (r *directorySCIMRepositoryStub) UpsertDirectoryGroupWithMembers(ctx context.Context, group domain.DirectoryGroup, memberIDs []uuid.UUID) (*domain.DirectoryGroup, error) {
	stored, err := r.UpsertDirectoryGroup(ctx, group)
	if err != nil {
		return nil, err
	}
	if err := r.ReplaceDirectoryGroupMembers(ctx, stored.ConnectorID, stored.ID, memberIDs); err != nil {
		return nil, err
	}
	return r.GetDirectoryGroup(ctx, stored.ConnectorID, stored.ID)
}

func (r *directorySCIMRepositoryStub) CreateDirectoryGroupWithMembers(ctx context.Context, group domain.DirectoryGroup, memberIDs []uuid.UUID) (*domain.DirectoryGroup, error) {
	for _, existing := range r.groups {
		if existing.ConnectorID == group.ConnectorID && group.ExternalID != "" && existing.ExternalID == group.ExternalID {
			return nil, accessservice.ErrDirectoryResourceConflict
		}
	}
	return r.UpsertDirectoryGroupWithMembers(ctx, group, memberIDs)
}

func (r *directorySCIMRepositoryStub) GetDirectoryGroup(_ context.Context, connectorID, groupID uuid.UUID) (*domain.DirectoryGroup, error) {
	if r.connector == nil || r.connector.ID != connectorID || r.groups[groupID] == nil {
		return nil, nil
	}
	copy := *r.groups[groupID]
	copy.Members = append([]domain.DirectoryUser(nil), r.groups[groupID].Members...)
	return &copy, nil
}

func (r *directorySCIMRepositoryStub) ListDirectoryGroups(_ context.Context, connectorID uuid.UUID) ([]*domain.DirectoryGroup, error) {
	if r.connector == nil || r.connector.ID != connectorID {
		return []*domain.DirectoryGroup{}, nil
	}
	groups := make([]*domain.DirectoryGroup, 0, len(r.groups))
	for _, group := range r.groups {
		if group.ConnectorID != connectorID {
			continue
		}
		copy := *group
		copy.Members = append([]domain.DirectoryUser(nil), group.Members...)
		groups = append(groups, &copy)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].DisplayName < groups[j].DisplayName })
	return groups, nil
}

func (r *directorySCIMRepositoryStub) ListDirectoryGroupsPage(ctx context.Context, connectorID uuid.UUID, request domain.DirectoryPageRequest) ([]*domain.DirectoryGroup, int, error) {
	groups, err := r.ListDirectoryGroups(ctx, connectorID)
	if err != nil {
		return nil, 0, err
	}
	filtered := make([]*domain.DirectoryGroup, 0, len(groups))
	for _, group := range groups {
		if group != nil && directorySCIMGroupMatches(*group, directorySCIMFilter{field: request.FilterField, value: request.FilterValue}) {
			filtered = append(filtered, group)
		}
	}
	total := len(filtered)
	if request.Offset >= total || request.Limit == 0 {
		return []*domain.DirectoryGroup{}, total, nil
	}
	end := request.Offset + request.Limit
	if end > total {
		end = total
	}
	return filtered[request.Offset:end], total, nil
}

func (r *directorySCIMRepositoryStub) ReplaceDirectoryGroupMembers(_ context.Context, connectorID, groupID uuid.UUID, memberIDs []uuid.UUID) error {
	if r.connector == nil || r.connector.ID != connectorID || r.groups[groupID] == nil {
		return nil
	}
	members := make([]domain.DirectoryUser, 0, len(memberIDs))
	for _, memberID := range memberIDs {
		if user := r.users[memberID]; user != nil {
			members = append(members, *user)
		}
	}
	r.groups[groupID].Members = members
	return nil
}

func (r *directorySCIMRepositoryStub) DirectoryConnectorSnapshot(_ context.Context, connectorID uuid.UUID) (*domain.DirectoryConnectorSnapshot, error) {
	if r.connector == nil || r.connector.ID != connectorID {
		return nil, nil
	}
	snapshot := &domain.DirectoryConnectorSnapshot{Connector: *r.connector}
	for _, user := range r.users {
		if user.ConnectorID == connectorID {
			snapshot.Users = append(snapshot.Users, *user)
		}
	}
	for _, group := range r.groups {
		if group.ConnectorID == connectorID {
			copy := *group
			copy.Members = append([]domain.DirectoryUser(nil), group.Members...)
			snapshot.Groups = append(snapshot.Groups, copy)
		}
	}
	return snapshot, nil
}

func (r *directorySCIMRepositoryStub) ApplyDirectoryReconcilePlan(_ context.Context, plan domain.DirectoryReconcilePlan) error {
	r.appliedPlans = append(r.appliedPlans, plan)
	return nil
}

func (r *directorySCIMRepositoryStub) ActivateDirectoryConnector(_ context.Context, plan domain.DirectoryReconcilePlan) error {
	if r.connector != nil && r.connector.ID == plan.ConnectorID {
		r.connector.Status = domain.DirectoryConnectorActive
	}
	r.activationPlans = append(r.activationPlans, plan)
	return nil
}

func (r *directorySCIMRepositoryStub) AdoptDirectoryTeam(_ context.Context, connectorID, groupID, teamID uuid.UUID) error {
	r.adoptions = append(r.adoptions, directorySCIMTeamAdoption{connectorID: connectorID, groupID: groupID, teamID: teamID})
	return nil
}
