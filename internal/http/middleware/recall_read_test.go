package middleware

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
)

func TestRecallHopBuiltinOAuthChecksOriginalGrantAfterAdmission(t *testing.T) {
	actor := builtinOAuthTeamKeyActor(uuid.New())
	actor.Credential.MemorySpaceID, actor.Credential.MemorySpaceGeneration = uuid.New(), 3
	grant := uuid.New()
	auth := &stubBuiltinOAuthAuthenticator{actor: actor, grantID: grant}
	opts := AuthOptions{BuiltinOAuthAuthenticator: auth}
	rec := serveBuiltinOAuth(t, opts, nil, MCPAliasRoute, "/mcp/c/recall-test", "dmoa_synthetic", func(c *echo.Context) error {
		ctx := c.Request().Context()
		space := domain.MemorySpaceAccess{ID: actor.Credential.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: 3}
		require.NoError(t, requestctx.RecheckRecallRead(ctx, space))
		auth.grantID = uuid.New() // The same owner is not sufficient for a different grant.
		require.ErrorIs(t, requestctx.RecheckRecallRead(ctx, space), requestctx.ErrRecallReadDenied)
		auth.grantID, auth.err = grant, accessservice.ErrOAuthTokenExpired
		require.ErrorIs(t, requestctx.RecheckRecallRead(ctx, space), requestctx.ErrRecallReadDenied)
		auth.err = accessservice.ErrOAuthProviderUnavailable
		err := requestctx.RecheckRecallRead(ctx, space)
		require.ErrorIs(t, err, requestctx.ErrRecallReadRecheck)
		require.NotErrorIs(t, err, requestctx.ErrRecallReadDenied)
		return c.NoContent(http.StatusNoContent)
	})
	require.Equal(t, http.StatusNoContent, rec.Code)
	require.Equal(t, domain.OAuthResourceTarget{Kind: domain.OAuthResourceAlias, Alias: "recall-test"}, auth.target)
	require.Equal(t, 5, auth.calls)
}

func TestRecallHopAPIKeyBindsRotationAndMembershipRead(t *testing.T) {
	key := testCredential(uuid.New(), uuid.New())
	key.KeyHash, key.Scopes = "fixture-authenticated-hash", []string{"read"}
	key.MemorySpaceID, key.MemorySpaceGeneration = uuid.New(), 1
	key.KeyPrefix = "fixture-prefix"
	repo := &mockCredentialRepository{getActiveByPrefixFunc: func(ctx context.Context, prefix string) (*domain.Credential, error) {
		require.Equal(t, key.KeyPrefix, prefix)
		return key, nil
	}}
	options := AuthOptions{CredentialVerifier: stubCredentialVerifier{valid: true}, CredentialLookupPrefixes: func(string) []string { return []string{key.KeyPrefix} }}
	e := newTestEcho()
	e.Use(AuthMiddlewareWithOptions(repo, nil, nil, options))
	e.POST("/mcp", func(c *echo.Context) error {
		ctx := c.Request().Context()
		space := domain.MemorySpaceAccess{ID: key.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: 1}
		require.NoError(t, requestctx.RecheckRecallRead(ctx, space))
		key.Scopes = []string{"write"}
		require.ErrorIs(t, requestctx.RecheckRecallRead(ctx, space), requestctx.ErrRecallReadDenied)
		key.Scopes, key.KeyHash = []string{"read"}, "rotated-fixture-hash"
		require.ErrorIs(t, requestctx.RecheckRecallRead(ctx, space), requestctx.ErrRecallReadDenied)
		return c.NoContent(http.StatusNoContent)
	})
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer fixture-opaque-key")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code)
}

func TestRecallHopHeldCredentialRefreshDistinguishesDeadlineFromDenial(t *testing.T) {
	for _, test := range []struct {
		name   string
		read   func(context.Context) (*domain.Credential, error)
		want   error
		denied bool
	}{
		{"deadline", func(ctx context.Context) (*domain.Credential, error) {
			return nil, fmt.Errorf("fixture database read: %w", ctx.Err())
		}, context.DeadlineExceeded, false},
		{"revoked", func(context.Context) (*domain.Credential, error) {
			return nil, nil // The canonical lookup confirms it is no longer active.
		}, requestctx.ErrRecallReadDenied, true},
		{"storage failure", func(context.Context) (*domain.Credential, error) {
			return nil, errors.New("fixture storage unavailable")
		}, requestctx.ErrRecallReadRecheck, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				key := testCredential(uuid.New(), uuid.New())
				key.KeyHash, key.Scopes = "fixture-verified-hash", []string{"read"}
				key.MemorySpaceID, key.MemorySpaceGeneration = uuid.New(), 1
				projected := domain.AuthenticatedActorFromCredential(key)
				_, actor, err := principalAndActorContext(projected, "api_key", "")
				require.NoError(t, err)
				calls := 0
				repo := &mockCredentialRepository{getActiveByPrefixFunc: func(ctx context.Context, _ string) (*domain.Credential, error) {
					calls++
					if calls > 1 {
						if test.denied {
							return nil, nil
						}
						return key, nil
					}
					require.NoError(t, ctx.Err(), "the refresh must start before the optional deadline")
					<-ctx.Done() // Synchronized under the test clock, not a wall-clock race.
					return test.read(ctx)
				}}
				admitted := requestctx.WithAuthenticationVerified(requestctx.WithActor(t.Context(), actor))
				outer := withRecallReadRefresh(admitted, "api_key", credentialReadRefresh(repo, nil, "fixture-prefix", key.KeyHash))
				optional, cancel := context.WithTimeout(outer, time.Second)
				defer cancel()
				space := domain.MemorySpaceAccess{ID: key.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: 1}
				err = requestctx.RecheckRecallRead(optional, space)
				require.ErrorIs(t, err, test.want)
				if test.want == context.DeadlineExceeded {
					require.NotErrorIs(t, err, requestctx.ErrRecallReadRecheck)
				} else {
					require.NotErrorIs(t, err, context.DeadlineExceeded)
				}
				if !test.denied {
					require.NotErrorIs(t, err, requestctx.ErrRecallReadDenied)
				}
				require.NoError(t, outer.Err())
				err = requestctx.RecheckRecallRead(outer, space)
				if test.denied {
					require.ErrorIs(t, err, requestctx.ErrRecallReadDenied)
				} else {
					require.NoError(t, err)
				}
				require.Equal(t, 2, calls)
			})
		})
	}
}
