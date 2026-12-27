package http

import (
	"net/http/httptest"
	"testing"

	"github.com/elimity-com/scim"
	scimerrors "github.com/elimity-com/scim/errors"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
)

func TestDirectorySCIMConnectorBoundaries(t *testing.T) {
	id, connector := uuid.New(), uuid.New()
	repo := &directorySCIMRepositoryStub{
		connector: &domain.DirectoryConnector{ID: connector, Status: domain.DirectoryConnectorObserve},
		users:     map[uuid.UUID]*domain.DirectoryUser{id: {ID: id, ConnectorID: connector, UserName: "original", Active: true}},
		groups:    map[uuid.UUID]*domain.DirectoryGroup{id: {ID: id, ConnectorID: connector, DisplayName: "original", Active: true}},
	}
	directory := accessservice.NewDirectoryIdentityService(repo, accessservice.DirectoryIdentityConfig{})
	for _, tc := range []struct {
		name    string
		handler scim.ResourceHandler
		valid   scim.ResourceAttributes
	}{
		{"Users", directorySCIMUserResourceHandler{directory}, scim.ResourceAttributes{"userName": "replacement"}},
		{"Groups", directorySCIMGroupResourceHandler{directory}, scim.ResourceAttributes{"displayName": "replacement"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := tc.handler
			raw := httptest.NewRequest("GET", "/scim/v2/"+tc.name, nil)
			_, err := h.Create(raw, tc.valid)
			require.Equal(t, scimerrors.ScimErrorInternal, err)
			_, err = h.GetAll(raw, scim.ListRequestParams{})
			require.Equal(t, scimerrors.ScimErrorInternal, err)
			for _, scope := range []uuid.UUID{uuid.Nil, uuid.New(), connector} {
				r := directorySCIMAuthenticatedRequest(raw, scope, "fixture")
				resource := id.String()
				if scope == connector {
					resource = "invalid-id"
				}
				notFound := scimerrors.ScimErrorResourceNotFound(resource)
				_, err = h.Get(r, resource)
				require.Equal(t, notFound, err)
				_, err = h.Replace(r, resource, tc.valid)
				require.Equal(t, notFound, err)
				_, err = h.Patch(r, resource, nil)
				require.Equal(t, notFound, err)
				require.Equal(t, notFound, h.Delete(r, resource))
			}
			r := directorySCIMAuthenticatedRequest(raw, connector, "fixture")
			_, err = h.Replace(r, id.String(), nil)
			require.Equal(t, scimerrors.ScimErrorInvalidValue, err)
			_, err = h.Patch(r, id.String(), []scim.PatchOperation{{Op: scim.PatchOperationRemove}})
			require.Equal(t, scimerrors.ScimErrorInvalidPath, err)
			old, err := h.Get(r, id.String())
			require.NoError(t, err)
			require.Equal(t, id.String(), old.ID)
			r.URL.RawQuery = "filter=unsupported+eq+%22x%22"
			_, err = h.GetAll(r, scim.ListRequestParams{})
			require.Equal(t, scimerrors.ScimErrorInvalidFilter, err)
		})
	}
	require.True(t, repo.users[id].Active)
	require.True(t, repo.groups[id].Active)
	require.Equal(t, "original", repo.users[id].UserName)
	require.Equal(t, "original", repo.groups[id].DisplayName)
}

func TestDirectorySCIMAttributeErrors(t *testing.T) {
	request := directorySCIMAuthenticatedRequest(httptest.NewRequest("POST", "/scim/v2", nil), uuid.New(), "fixture")
	for key, bad := range map[string]any{"displayName": 123, "name": map[string]any{"formatted": true}, "emails": true, "externalId": 1, "active": 42} {
		_, err := (directorySCIMUserResourceHandler{}).Create(request, scim.ResourceAttributes{"userName": "example", key: bad})
		require.Equal(t, scimerrors.ScimErrorInvalidValue, err, key)
	}
	for key, bad := range map[string]any{"externalId": false, "active": 42, "members": []any{map[string]any{"value": "invalid"}}} {
		_, err := (directorySCIMGroupResourceHandler{}).Create(request, scim.ResourceAttributes{"displayName": "group", key: bad})
		require.Equal(t, scimerrors.ScimErrorInvalidValue, err, key)
	}
	group, _, err := directoryGroupFromSCIM(scim.ResourceAttributes{"displayName": "group", "active": false}, domain.DirectoryGroup{Active: true})
	require.NoError(t, err)
	require.False(t, group.Active)
	require.Zero(t, directorySCIMPageRequest(directorySCIMFilter{}, scim.ListRequestParams{Count: -1}))
	page := directorySCIMPageRequest(directorySCIMFilter{}, scim.ListRequestParams{StartIndex: 2, Count: domain.DirectoryPageMaxResults + 1})
	require.Equal(t, 1, page.Offset)
	require.Equal(t, domain.DirectoryPageMaxResults, page.Limit)
}
