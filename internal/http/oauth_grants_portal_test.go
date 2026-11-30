package http

import (
	"context"
	"encoding/json"
	nethttp "net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/domain"
	httpmw "github.com/markhuangai/dense-mem/internal/http/middleware"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/storage/inmem"
)

// fakeOAuthGrantStore enforces the owner filter like the real repository so
// cross-owner revocation is observable as a uniform 404.
type fakeOAuthGrantStore struct {
	grants       []*domain.OAuthGrant
	filters      []domain.OAuthGrantOwnerFilter
	revokeActor  accessservice.OAuthAuditActor
	operatorHits int
	listTeamID   *uuid.UUID
	limit        int
	offset       int
	status       accessservice.OAuthASStatus
}

func (f *fakeOAuthGrantStore) owned(filter domain.OAuthGrantOwnerFilter, grant *domain.OAuthGrant) bool {
	subject := grant.Subject
	if subject.TeamID != filter.TeamID || subject.AuthSource != filter.AuthSource {
		return false
	}
	if filter.CredentialID != nil {
		return subject.CredentialID != nil && *subject.CredentialID == *filter.CredentialID
	}
	return filter.IdentityID != nil && subject.IdentityID == *filter.IdentityID
}

func (f *fakeOAuthGrantStore) ListOwnedGrants(_ context.Context, filter domain.OAuthGrantOwnerFilter) ([]*domain.OAuthGrant, error) {
	f.filters = append(f.filters, filter)
	var result []*domain.OAuthGrant
	for _, grant := range f.grants {
		if f.owned(filter, grant) {
			result = append(result, grant)
		}
	}
	return result, nil
}

func (f *fakeOAuthGrantStore) RevokeOwnedGrant(_ context.Context, filter domain.OAuthGrantOwnerFilter, grantID uuid.UUID, actor accessservice.OAuthAuditActor) error {
	f.filters = append(f.filters, filter)
	f.revokeActor = actor
	for _, grant := range f.grants {
		if grant.ID == grantID && f.owned(filter, grant) {
			return nil
		}
	}
	return accessservice.ErrOAuthGrantNotFound
}

func (f *fakeOAuthGrantStore) Status(context.Context) (accessservice.OAuthASStatus, error) {
	return f.status, nil
}

func (f *fakeOAuthGrantStore) ListGrants(_ context.Context, teamID *uuid.UUID, limit, offset int) ([]*domain.OAuthGrant, int64, error) {
	f.listTeamID, f.limit, f.offset = teamID, limit, offset
	return f.grants, int64(len(f.grants)), nil
}

func (f *fakeOAuthGrantStore) RevokeGrantAsOperator(_ context.Context, grantID uuid.UUID, actor accessservice.OAuthAuditActor) error {
	f.operatorHits++
	f.revokeActor = actor
	for _, grant := range f.grants {
		if grant.ID == grantID {
			return nil
		}
	}
	return accessservice.ErrOAuthGrantNotFound
}

func teamKeyGrant(teamID, credentialID uuid.UUID) *domain.OAuthGrant {
	created := time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC)
	return &domain.OAuthGrant{
		ID: uuid.New(), ClientID: "dmc_client", ClientName: "Claude", Resource: "https://memory.example.test/mcp/c/team-a",
		Scopes: []string{"read"}, CreatedAt: created, ExpiresAt: created.Add(30 * 24 * time.Hour), TeamName: "Team A", SubjectDisplayName: "laptop",
		Subject: domain.OAuthGrantSubject{AuthSource: domain.OAuthAuthSourceTeamKey, TeamID: teamID, CredentialID: &credentialID, IdentityID: credentialID},
	}
}

func TestUserPortalOAuthGrantsAreOwnerScoped(t *testing.T) {
	teamID := uuid.New()
	readerID := uuid.New()
	reader, rawKey := userPortalTestKey(t, teamID, readerID, "Reader", []string{"read"})
	reader.Role = accessservice.CredentialRoleMember
	own := teamKeyGrant(teamID, readerID)
	foreign := teamKeyGrant(teamID, uuid.New())
	store := &fakeOAuthGrantStore{grants: []*domain.OAuthGrant{own, foreign}}
	e := NewServer(config.Config{HTTPMaxBodyBytes: 1 << 20}, nil, HealthConfig{})
	RegisterUserPortal(e, UserPortalDeps{
		CredentialRepo:           &userPortalAuthRepo{key: reader},
		RateLimitSvc:             accessservice.NewRateLimitService(inmem.NewInMemoryRateLimitStore()),
		Config:                   &config.Config{RateLimitPerMinute: 100},
		CredentialVerifier:       crypto.NewArgon2Verifier(0),
		CredentialLookupPrefixes: crypto.GetLookupPrefixes,
		OAuthGrants:              store,
	})
	serve := func(method, path, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}

	rec := serve(nethttp.MethodGet, "/ui/api/oauth/grants", rawKey)
	require.Equal(t, nethttp.StatusOK, rec.Code, rec.Body.String())
	var body struct {
		Data struct {
			Grants []map[string]any `json:"grants"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Len(t, body.Data.Grants, 1)
	require.Equal(t, map[string]any{
		"id": own.ID.String(), "client_id": "dmc_client", "client_name": "Claude", "resource": "https://memory.example.test/mcp/c/team-a",
		"scopes": []any{"read"}, "auth_source": "team_key", "created_at": "2026-11-29T15:00:00Z", "last_used_at": nil, "expires_at": "2026-12-29T15:00:00Z",
	}, body.Data.Grants[0])
	require.Equal(t, domain.OAuthGrantOwnerFilter{TeamID: teamID, AuthSource: domain.OAuthAuthSourceTeamKey, CredentialID: &readerID}, store.filters[0])

	rec = serve(nethttp.MethodDelete, "/ui/api/oauth/grants/"+own.ID.String(), rawKey)
	require.Equal(t, nethttp.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"data":{"id":"`+own.ID.String()+`","revoked":true}}`, rec.Body.String())
	require.Equal(t, teamID, store.revokeActor.TeamID)
	require.Equal(t, &readerID, store.revokeActor.CredentialID)

	for _, path := range []string{"/ui/api/oauth/grants/" + foreign.ID.String(), "/ui/api/oauth/grants/" + uuid.NewString(), "/ui/api/oauth/grants/not-a-uuid"} {
		rec = serve(nethttp.MethodDelete, path, rawKey)
		require.Equal(t, nethttp.StatusNotFound, rec.Code, path)
		require.Contains(t, rec.Body.String(), `"code":"NOT_FOUND"`)
	}

	calls := len(store.filters)
	rec = serve(nethttp.MethodGet, "/ui/api/oauth/grants", "dmoa_access-token")
	require.Equal(t, nethttp.StatusUnauthorized, rec.Code)
	require.Contains(t, rec.Body.String(), `"code":"AUTH_INVALID"`)
	require.Equal(t, calls, len(store.filters))
}

func TestUserPortalOAuthOwnerFilterUsesOnlyAuthenticatedSubject(t *testing.T) {
	teamID := uuid.New()
	identityID := uuid.New()
	credentialID := uuid.New()

	filter, err := userPortalOAuthOwnerFilter(&httpmw.Principal{TeamID: teamID, IdentityID: identityID, AuthMethod: "sso_session"})
	require.NoError(t, err)
	require.Equal(t, domain.OAuthGrantOwnerFilter{TeamID: teamID, AuthSource: domain.OAuthAuthSourceSSO, IdentityID: &identityID}, filter)

	filter, err = userPortalOAuthOwnerFilter(&httpmw.Principal{TeamID: teamID, IdentityID: identityID, CredentialID: &credentialID, AuthMethod: "credential_session"})
	require.NoError(t, err)
	require.Equal(t, domain.OAuthGrantOwnerFilter{TeamID: teamID, AuthSource: domain.OAuthAuthSourceTeamKey, CredentialID: &credentialID}, filter)

	for _, principal := range []*httpmw.Principal{
		nil,
		{TeamID: teamID, AuthMethod: "api_key"},
		{TeamID: teamID, CredentialID: &credentialID, AuthMethod: "oauth"},
	} {
		_, err := userPortalOAuthOwnerFilter(principal)
		require.Error(t, err)
	}
}

func TestControlPortalOAuthRoutes(t *testing.T) {
	teamID := uuid.New()
	grant := teamKeyGrant(teamID, uuid.New())
	store := &fakeOAuthGrantStore{
		grants: []*domain.OAuthGrant{grant},
		status: accessservice.OAuthASStatus{AuthorityMode: "builtin", MCPPublicBaseURL: "https://memory.example.test", SSOPublicBaseURL: "https://memory.example.test", OriginsMatch: true, ActiveGrantCount: 1},
	}
	e, err := NewControlPortalServerWithServices(&config.Config{ControlHTTPAddr: "127.0.0.1:8090", ControlPortalToken: "secret"},
		&controlProfileSvc{}, &controlKeySvc{}, nil, ControlPortalServices{OAuth: store}, HealthConfig{}, nil)
	require.NoError(t, err)

	rec := serveControlSSO(e, nethttp.MethodGet, "/control/api/oauth/status", "")
	require.Equal(t, nethttp.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"data":{"authority_mode":"builtin","reason_code":"","mcp_public_base_url":"https://memory.example.test","sso_public_base_url":"https://memory.example.test","origins_match":true,"active_grant_count":1}}`, rec.Body.String())

	rec = serveControlSSO(e, nethttp.MethodGet, "/control/api/oauth/grants?team_id="+teamID.String()+"&limit=5&offset=2", "")
	require.Equal(t, nethttp.StatusOK, rec.Code, rec.Body.String())
	var listed struct {
		Data struct {
			Grants []map[string]any `json:"grants"`
			Total  int64            `json:"total"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &listed))
	require.EqualValues(t, 1, listed.Data.Total)
	require.Equal(t, teamID.String(), listed.Data.Grants[0]["team_id"])
	require.Equal(t, "Team A", listed.Data.Grants[0]["team_name"])
	require.Equal(t, "laptop", listed.Data.Grants[0]["subject_display_name"])
	require.Equal(t, &teamID, store.listTeamID)
	require.Equal(t, []int{5, 2}, []int{store.limit, store.offset})

	rec = serveControlSSO(e, nethttp.MethodGet, "/control/api/oauth/grants?team_id=bad", "")
	require.Equal(t, nethttp.StatusBadRequest, rec.Code)

	// The nil UUID is not a team; it must not widen the filter to every team.
	store.limit, store.offset = -1, -1
	rec = serveControlSSO(e, nethttp.MethodGet, "/control/api/oauth/grants?team_id="+uuid.Nil.String(), "")
	require.Equal(t, nethttp.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), `"INVALID_UUID"`)
	require.Equal(t, []int{-1, -1}, []int{store.limit, store.offset}, "the store is not called")

	rec = serveControlSSO(e, nethttp.MethodGet, "/control/api/oauth/grants", "")
	require.Equal(t, nethttp.StatusOK, rec.Code, rec.Body.String())
	require.Nil(t, store.listTeamID, "an omitted team_id stays unfiltered")

	rec = serveControlSSO(e, nethttp.MethodDelete, "/control/api/oauth/grants/"+grant.ID.String(), "")
	require.Equal(t, nethttp.StatusOK, rec.Code, rec.Body.String())
	require.JSONEq(t, `{"data":{"id":"`+grant.ID.String()+`","revoked":true}}`, rec.Body.String())
	require.Equal(t, "control", store.revokeActor.Role)

	rec = serveControlSSO(e, nethttp.MethodDelete, "/control/api/oauth/grants/"+uuid.NewString(), "")
	require.Equal(t, nethttp.StatusNotFound, rec.Code)

	unauthenticated := httptest.NewRequest(nethttp.MethodDelete, "/control/api/oauth/grants/"+grant.ID.String(), strings.NewReader(""))
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, unauthenticated)
	require.Equal(t, nethttp.StatusUnauthorized, rec.Code)
	require.Equal(t, 2, store.operatorHits)
}
