package access

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
)

func TestRecallHopSSORenewalThroughBuiltinBearerAndBrowserSession(t *testing.T) {
	for _, route := range []struct {
		name      string
		phase     string
		ordinary  error
		withdrawn error
	}{
		{"builtin SSO membership", "start", ErrOAuthProviderUnavailable, ErrOAuthAccessDenied},
		{"builtin SSO-owned team key", "cache", ErrOAuthProviderUnavailable, ErrOAuthAccessDenied},
		{"browser SSO session", "cache", ErrSSOEntitlementRefreshStale, ErrSSOAccessDenied},
	} {
		t.Run(route.name, func(t *testing.T) {
			f := newOAuthTestFixture(t)
			configureOAuthFixtureBackgroundLookup(t, f)
			f.sso.groupResolver = &ssoGroupResolverStub{groups: []string{"memory-users"}}
			var authenticate func(context.Context) (*domain.AuthenticatedActor, error)
			if route.name == "browser SSO session" {
				authenticate = func(ctx context.Context) (*domain.AuthenticatedActor, error) {
					return f.sso.AuthenticateSession(ctx, f.ssoSession, f.ssoCSRF, false)
				}
			} else {
				var tokens *OAuthTokenResponse
				if route.name == "builtin SSO-owned team key" {
					owned := f.credentials.byID[f.credA]
					owned.OwnerIdentityID, owned.SSOProviderID, owned.SSOSubject = &f.identity.ID, &f.providerID, f.identity.Subject
					f.ssoRepo.ownedCredentials = map[uuid.UUID]*domain.Credential{owned.ID: owned}
					tokens = f.connect("", f.keyA)
				} else {
					tokens = f.connectSSO("", f.teamA)
				}
				authenticate = func(ctx context.Context) (*domain.AuthenticatedActor, error) {
					actor, _, err := f.service.AuthenticateBuiltinOAuthBearer(ctx, tokens.AccessToken,
						domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault})
					return actor, err
				}
			}
			checkSSORenewalProjection(t, f.sso, f.ssoRepo, authenticate, route.phase, route.ordinary, route.withdrawn)
			f.requireNoSecretsLogged()
		})
	}
}

func TestRecallHopSSORenewalThroughWarmExternalJWT(t *testing.T) {
	f := newSSOOAuthFixture(t)
	f.provider.GroupsEndpoint = "https://idp.example.test/users/{subject}/groups"
	f.provider.ClientSecretEnv = oauthTestGroupsSecretEnv
	f.provider.GroupsScopes = []string{"groups.read"}
	f.service.groupResolver = &ssoGroupResolverStub{groups: []string{"memory-users"}}
	raw := f.token(t, true)
	checkSSORenewalProjection(t, f.service, f.repo, func(ctx context.Context) (*domain.AuthenticatedActor, error) {
		return f.service.AuthenticateOAuthBearer(ctx, raw)
	}, "cache", ErrOAuthProviderUnavailable, ErrOAuthAccessDenied)
	require.Equal(t, 1, f.compatibility.jwksRequests("entra"), "this exercises entitlement renewal, not a JWKS refresh")
}

func checkSSORenewalProjection(t *testing.T, sso *SSOService, store *ssoRepositoryStub, authenticate func(context.Context) (*domain.AuthenticatedActor, error), phase string, ordinaryErr, deniedErr error) {
	t.Helper()
	// Warm any real local JWT fixture and admit a still-valid entitlement.
	admitted, err := authenticate(t.Context())
	require.NoError(t, err)
	require.NotNil(t, admitted)
	store.cache.ExpiresAt = sso.now().Add(-time.Second)
	saved := sso.repo
	synctest.Test(t, func(t *testing.T) {
		defer func() { sso.repo = saved }()
		calls := 0
		block := func(ctx context.Context) error {
			calls++
			require.NoError(t, ctx.Err(), "the selected SSO operation must begin before the deadline")
			<-ctx.Done()
			return fmt.Errorf("fixture private store detail: %w", ctx.Err())
		}
		held := heldRecallSSORenewalStore{SSOStore: saved}
		if phase == "start" {
			held.start = block
		} else {
			held.write = block
		}
		sso.repo = held
		for _, recheck := range []bool{false, true} {
			live, cancel := context.WithTimeout(t.Context(), time.Second)
			ctx := live
			if recheck {
				ctx = WithRecallSSORecheck(live)
			}
			actor, err := authenticate(ctx)
			cancel()
			require.Nil(t, actor, "interrupted entitlement work must not admit authorization")
			require.Error(t, err)
			require.NotContains(t, err.Error(), "fixture private store detail")
			if recheck {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.NotErrorIs(t, err, deniedErr)
				require.NotErrorIs(t, err, ErrSSOEntitlementRefreshStale)
			} else {
				require.ErrorIs(t, err, ordinaryErr)
				require.NotErrorIs(t, err, context.DeadlineExceeded, "initial authentication keeps its original classification")
			}
		}
		require.Equal(t, 2, calls)
		require.NoError(t, t.Context().Err())
	})

	// Only a separate, still-live recheck can recover. Its actor is freshly
	// entitled, and an actual loss of the team mapping remains a hard denial.
	outer := WithRecallSSORecheck(t.Context())
	resolved, err := authenticate(outer)
	require.NoError(t, err)
	require.NotNil(t, resolved)
	require.Equal(t, admitted.Membership.ID, resolved.Membership.ID)
	store.mappings = nil
	resolved, err = authenticate(outer)
	require.Nil(t, resolved)
	require.ErrorIs(t, err, deniedErr)
	require.NotErrorIs(t, err, context.DeadlineExceeded)
}

type heldRecallSSORenewalStore struct {
	SSOStore
	start, write func(context.Context) error
}

func (s heldRecallSSORenewalStore) StartEntitlementCheck(ctx context.Context, check domain.SSOEntitlementCheck) (domain.SSOEntitlementCheck, error) {
	if s.start != nil {
		return check, s.start(ctx)
	}
	return s.SSOStore.StartEntitlementCheck(ctx, check)
}

func (s heldRecallSSORenewalStore) SetEntitlementCache(ctx context.Context, cache domain.SSOEntitlementCache) error {
	if s.write != nil {
		return s.write(ctx)
	}
	return s.SSOStore.SetEntitlementCache(ctx, cache)
}
