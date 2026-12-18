package middleware

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
)

func TestRecallHopSSOOwnedKeyRenewalPreservesOnlyProvenInterruptions(t *testing.T) {
	for _, tc := range []struct {
		name, phase, fault string
		want               error
		revokeAfter        bool
	}{
		{"start deadline with retained grant", "start", "", context.DeadlineExceeded, false},
		{"cache write deadline with retained grant", "cache", "", context.DeadlineExceeded, false},
		{"cache write deadline then revoked grant", "cache", "", context.DeadlineExceeded, true},
		{"parent canceled while starting", "start", "parent_cancel", context.Canceled, false},
		{"different storage error at deadline", "start", "storage", requestctx.ErrRecallReadRecheck, false},
		{"storage timeout while request is live", "start", "independent_deadline", requestctx.ErrRecallReadRecheck, false},
		{"superseded authority with deadline", "cache", "superseded", requestctx.ErrRecallReadRecheck, false},
		{"known loss of this team's mapping", "cache", "other_team", requestctx.ErrRecallReadRecheck, false},
		{"known provider outage", "cache", "provider", requestctx.ErrRecallReadRecheck, false},
		{"ordinary portal authentication still returns forbidden", "cache", "ordinary", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				key := testCredential(uuid.New(), uuid.New())
				key.KeyHash, key.Scopes = "fixture-verified-hash", []string{"read"}
				key.MemorySpaceID, key.MemorySpaceGeneration = uuid.New(), 3
				key.OwnerIdentityID = testUUIDPtr(key.ActorIdentityID)
				key.SSOProviderID, key.SSOSubject = testUUIDPtr(uuid.New()), "fixture-subject"
				now := time.Now()
				store := &recallSSORenewalStore{
					key: key, mappingTeam: key.TeamID,
					provider: domain.SSOProvider{ID: *key.SSOProviderID, Enabled: true, AuthorityRevision: 2,
						EntitlementLookup: &domain.SSOEntitlementLookup{Mode: "zitadel_project_roles"}},
					cache: domain.SSOEntitlementCache{
						ProviderID: *key.SSOProviderID, Subject: key.SSOSubject, Status: "active", Groups: []string{"fixture-reader"},
						ExpiresAt: now.Add(time.Minute), Check: domain.SSOEntitlementCheck{AuthorityRevision: 2, Order: 1},
					},
				}
				// Exercise the real SSO entitlement validator, with all backing
				// reads, writes and upstream roles held inside this fixture.
				svc := accessservice.NewSSOService(store, accessservice.SSOConfig{RoleReader: store})
				original := *key
				validated, err := svc.ValidateCredential(t.Context(), &original)
				require.NoError(t, err)
				_, actor, err := principalAndActorContext(domain.AuthenticatedActorFromCredential(validated), "api_key", "")
				require.NoError(t, err)
				require.Equal(t, 1, store.credentialChecks)
				require.Zero(t, store.starts+store.writes+store.lookups)

				// The entitlement expires after admission, so the next read
				// has to start a new check, resolve roles and persist its result.
				store.cache.ExpiresAt = now.Add(-time.Second)
				if tc.fault == "other_team" {
					store.mappingTeam = uuid.New()
				}
				if tc.fault == "provider" {
					store.lookupErr = errors.New("fixture provider unavailable")
				}
				live, cancelLive := context.WithCancel(t.Context())
				defer cancelLive()
				held := func(ctx context.Context) error {
					require.NoError(t, ctx.Err(), "the SSO store operation must start before cancellation")
					if tc.fault == "independent_deadline" {
						return context.DeadlineExceeded
					}
					if tc.fault == "parent_cancel" {
						cancelLive()
					}
					<-ctx.Done() // The test clock advances only after the store has entered this wait.
					switch tc.fault {
					case "storage":
						return errors.New("fixture unrelated store failure")
					case "superseded":
						return errors.Join(accesscontract.ErrSSOEntitlementSuperseded, ctx.Err())
					default:
						return fmt.Errorf("fixture store interrupted: %w", ctx.Err())
					}
				}
				if tc.phase == "start" {
					store.onFirstStart = held
				} else {
					store.onFirstWrite = held
				}
				credentialReads := 0
				credentials := &mockCredentialRepository{getActiveByPrefixFunc: func(context.Context, string) (*domain.Credential, error) {
					credentialReads++
					fresh := *key
					return &fresh, nil
				}}
				admitted := requestctx.WithAuthenticationVerified(requestctx.WithActor(live, actor))
				outer := withRecallReadRefresh(admitted, "api_key", credentialReadRefresh(credentials, svc, "fixture-prefix", key.KeyHash))
				if tc.fault == "ordinary" {
					ordinary, stop := context.WithTimeout(live, time.Second)
					defer stop()
					fresh := *key
					_, err := validateRecallCredential(ordinary, svc, &fresh)
					var public *httperr.APIError
					require.ErrorAs(t, err, &public)
					require.Equal(t, http.StatusForbidden, httperr.HTTPStatusCode(public.Code))
					require.NotErrorIs(t, err, context.DeadlineExceeded)
					require.Equal(t, 1, store.writes)
					return
				}

				optional, cancel := context.WithTimeout(outer, time.Second)
				defer cancel()
				space := domain.MemorySpaceAccess{Kind: domain.MemorySpacePrivate, ID: key.MemorySpaceID, Generation: key.MemorySpaceGeneration}
				err = requestctx.RecheckRecallRead(optional, space)
				require.ErrorIs(t, err, tc.want)
				require.Equal(t, 1, credentialReads)
				require.Equal(t, 1, store.starts)
				before := 0
				if tc.phase == "cache" {
					before = 1
				}
				require.Equal(t, before, store.lookups)
				require.Equal(t, before, store.writes)
				require.Equal(t, 1, store.credentialChecks, "interrupted renewal cannot authorize the optional read")

				switch tc.want {
				case context.Canceled:
					require.ErrorIs(t, outer.Err(), context.Canceled)
					require.ErrorIs(t, requestctx.RecheckRecallRead(outer, space), context.Canceled)
					require.Equal(t, 1, credentialReads)
				case context.DeadlineExceeded:
					require.NotErrorIs(t, err, requestctx.ErrRecallReadRecheck)
					require.NoError(t, outer.Err())
					store.revoked = tc.revokeAfter
					err = requestctx.RecheckRecallRead(outer, space)
					if tc.revokeAfter {
						require.ErrorIs(t, err, requestctx.ErrRecallReadDenied)
					} else {
						require.NoError(t, err)
					}
					require.Equal(t, 2, credentialReads)
					require.Equal(t, 2, store.starts)
					require.Equal(t, before+1, store.writes)
					require.Equal(t, before+1, store.lookups)
					require.Equal(t, 2, store.credentialChecks, "outer authorization still checks the canonical SSO credential")
				default:
					require.NoError(t, outer.Err())
					require.NotErrorIs(t, err, context.DeadlineExceeded, "a genuine failure must not become optional")
				}
				require.False(t, errors.Is(err, accesscontract.ErrSSOEntitlementSuperseded), "do not publish internal store causes")
			})
		})
	}
}

type recallSSORenewalStore struct {
	accessservice.SSOStore
	key                        *domain.Credential
	provider                   domain.SSOProvider
	cache                      domain.SSOEntitlementCache
	mappingTeam                uuid.UUID
	lookupErr                  error
	revoked                    bool
	starts, writes, lookups    int
	credentialChecks           int
	onFirstStart, onFirstWrite func(context.Context) error
}

func (s *recallSSORenewalStore) GetProvider(context.Context, uuid.UUID) (*domain.SSOProvider, error) {
	return &s.provider, nil
}

func (s *recallSSORenewalStore) DirectoryAuthorityActive(context.Context, uuid.UUID) (bool, error) {
	return false, nil
}

func (s *recallSSORenewalStore) GetEntitlementCache(context.Context, uuid.UUID, string) (*domain.SSOEntitlementCache, error) {
	return &s.cache, nil
}

func (s *recallSSORenewalStore) StartEntitlementCheck(ctx context.Context, check domain.SSOEntitlementCheck) (domain.SSOEntitlementCheck, error) {
	s.starts++
	check.Order = int64(s.starts + 1)
	if s.starts == 1 && s.onFirstStart != nil {
		return check, s.onFirstStart(ctx)
	}
	return check, nil
}

func (s *recallSSORenewalStore) SetEntitlementCache(ctx context.Context, cache domain.SSOEntitlementCache) error {
	s.writes++
	if s.writes == 1 && s.onFirstWrite != nil {
		return s.onFirstWrite(ctx)
	}
	s.cache = cache
	return nil
}

func (s *recallSSORenewalStore) ResolveGroups(context.Context, domain.SSOProvider, string) ([]string, error) {
	s.lookups++
	if s.lookupErr != nil {
		return nil, s.lookupErr
	}
	return []string{"fixture-reader"}, nil
}

func (s *recallSSORenewalStore) ListMappingsForGroups(context.Context, uuid.UUID, []string) ([]*domain.SSOGroupMapping, error) {
	return []*domain.SSOGroupMapping{{TeamID: s.mappingTeam, Enabled: true, GroupID: "fixture-reader", Scopes: []string{"read"}}}, nil
}

func (s *recallSSORenewalStore) GetSSOOwnedCredentialByID(_ context.Context, team, identity, id uuid.UUID) (*domain.Credential, error) {
	s.credentialChecks++
	if s.revoked || s.key.TeamID != team || *s.key.OwnerIdentityID != identity || s.key.ID != id {
		return nil, nil
	}
	key := *s.key
	key.EffectiveMemoryGrants = []string{"read"}
	return &key, nil
}
