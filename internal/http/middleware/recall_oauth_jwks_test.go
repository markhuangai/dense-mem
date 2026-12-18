package middleware

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
)

// Only the directory-to-actor projection is fixed; both admissions use the
// production signature, expiry and key-cache validator.
type recallJWKSAuthenticator struct {
	validator *accessservice.OAuthProtectedResourceValidator
	actor     *domain.AuthenticatedActor
}

func (a recallJWKSAuthenticator) AuthenticateOAuthBearer(ctx context.Context, raw string) (*domain.AuthenticatedActor, error) {
	if _, err := a.validator.Validate(ctx, raw); err != nil {
		return nil, err
	}
	return a.actor, nil
}

type recallJWKSWaitContext struct {
	context.Context
	entered func()
}

func (c recallJWKSWaitContext) Done() <-chan struct{} {
	c.entered()
	return c.Context.Done()
}

func observeRecallJWKSWait(ctx context.Context) (context.Context, <-chan struct{}) {
	entered := make(chan struct{})
	return recallJWKSWaitContext{ctx, sync.OnceFunc(func() { close(entered) })}, entered
}

func awaitRecallJWKS[T any](t *testing.T, task string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(4 * time.Second):
		t.Fatalf("%s did not finish while the JWKS response was held", task)
		var zero T
		return zero
	}
}

func TestRecallHopExternalJWTWaitLeavesSharedJWKSRefreshRunning(t *testing.T) {
	original, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	rotated, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	var hits atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	issuer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := original
		n := hits.Add(1)
		if n > 1 {
			key = rotated
		}
		if n == 2 {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{
			Key: &key.PublicKey, KeyID: "fixture", Algorithm: "ES256", Use: "sig",
		}}})
	}))
	t.Cleanup(issuer.Close)
	t.Cleanup(resume)

	now := time.Now().UTC()
	profile := domain.OAuthProtectedResourceProfile{Name: "fixture", Issuer: issuer.URL, ProtectedResource: domain.OAuthProtectedResourceConfig{
		Audiences: []string{"dense-mem"}, JWKSSource: "static", JWKSURI: issuer.URL + "/jwks",
		Algorithms: []string{"ES256"}, ScopeClaim: "scope",
		ScopeMappings: []domain.OAuthScopeMapping{{ExternalScope: "memory.read", InternalScopes: []string{"read"}}},
	}}
	validator, err := accessservice.NewOAuthProtectedResourceValidator([]domain.OAuthProtectedResourceProfile{profile},
		accessservice.OAuthProtectedResourceValidatorOptions{HTTPClient: issuer.Client(), Now: func() time.Time { return now }})
	require.NoError(t, err)
	token := func(key *ecdsa.PrivateKey) string {
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", "fixture"))
		require.NoError(t, err)
		raw, err := jwt.Signed(signer).Claims(map[string]any{
			"iss": issuer.URL, "sub": "reader", "aud": "dense-mem", "exp": now.Add(24 * time.Hour).Unix(), "scope": "memory.read",
		}).Serialize()
		require.NoError(t, err)
		return raw
	}
	oldToken, newToken := token(original), token(rotated)
	providerID := uuid.New()
	actor := testSSOActor(uuid.New(), uuid.New(), uuid.New(), uuid.New(), &providerID, []string{"read"})
	space := domain.MemorySpaceAccess{ID: uuid.New(), Kind: domain.MemorySpacePrivate, Generation: 1}
	actor.Membership.MemorySpaceID, actor.Membership.MemorySpaceGeneration = space.ID, space.Generation
	e := newTestEcho()
	e.Use(AuthMiddlewareWithOptions(nil, nil, nil, AuthOptions{OAuthBearerAuthenticator: recallJWKSAuthenticator{validator, actor}}))
	e.POST("/mcp", func(c *echo.Context) error {
		outer := c.Request().Context()
		require.EqualValues(t, 1, hits.Load())
		now = now.Add(time.Hour) // Expire the cached set, not either bearer.
		start := func(f func() error) <-chan error {
			done := make(chan error, 1)
			go func() { done <- f() }()
			return done
		}
		parent, cancelParent := context.WithCancel(outer)
		defer cancelParent()
		owner := start(func() error { return requestctx.RecheckRecallRead(parent, space) })
		awaitRecallJWKS(t, "provider entry", entered)
		optional, stop := context.WithTimeout(outer, time.Second)
		defer stop()
		queued, joining := observeRecallJWKSWait(optional)
		waiter := start(func() error { return requestctx.RecheckRecallRead(queued, space) })
		awaitRecallJWKS(t, "second caller at the wait boundary", joining)

		cancelParent()
		err := awaitRecallJWKS(t, "canceled refresh owner", owner)
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, requestctx.ErrRecallReadRecheck)
		err = awaitRecallJWKS(t, "queued optional deadline", waiter)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, requestctx.ErrRecallReadRecheck)

		live, joining := observeRecallJWKSWait(outer)
		remaining := start(func() error {
			_, err := validator.Validate(accessservice.WithCancellableOAuthJWKSWait(live), newToken)
			return err
		})
		awaitRecallJWKS(t, "remaining live caller at the wait boundary", joining)
		require.EqualValues(t, 2, hits.Load())
		resume()
		require.NoError(t, awaitRecallJWKS(t, "remaining bearer", remaining))
		require.EqualValues(t, 2, hits.Load(), "both interruptions must leave the one provider refresh usable")
		require.NoError(t, outer.Err())
		require.ErrorIs(t, requestctx.RecheckRecallRead(outer, space), requestctx.ErrRecallReadDenied,
			"the original bearer must not regain access using the retired key with the same ID")
		return c.NoContent(http.StatusNoContent)
	})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+oldToken)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code)
}
