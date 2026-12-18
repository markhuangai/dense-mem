package middleware

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
)

func TestRecallHopSSOCredentialRecognizesActualIdentityTransportInterruption(t *testing.T) {
	const issuer = "https://identity.example.test"
	const subject = "fixture-subject"
	const groupPath = "/users/" + subject + "/groups"
	const secretEnv = "DENSE_MEM_RECALL_TEST_GROUP_SECRET"
	t.Setenv(secretEnv, "fixture-service-secret")

	for _, tc := range []struct {
		name, stage, fault string
		interrupted        bool
		redirectStatus     int
	}{
		{"discovery headers", "discovery", "headers", true, 0},
		{"discovery body", "discovery", "body", true, 0},
		{"token headers", "token", "headers", true, 0},
		{"token body", "token", "body", true, 0},
		{"group headers", "groups", "headers", true, 0},
		{"group body", "groups", "body", true, 0},
		{"HTTP rejection at the deadline", "groups", "status", false, 0},
		{"unrelated transport failure at the deadline", "groups", "outage", false, 0},
		{"shorter client timeout returned after the request deadline", "groups", "client_timeout", false, 0},
		{"earlier token rejection despite canceled auth-style probe", "token", "rejected_probe", false, 0},
		{"redirected discovery headers", "discovery", "headers", true, http.StatusFound},
		{"redirected discovery body", "discovery", "body", true, http.StatusMovedPermanently},
		{"redirected token headers preserving post", "token", "headers", true, http.StatusTemporaryRedirect},
		{"redirected token body preserving post", "token", "body", true, http.StatusPermanentRedirect},
		{"redirected token body rewritten to get", "token", "body", true, http.StatusSeeOther},
		{"redirected token with earlier client timeout", "token", "client_timeout", false, http.StatusTemporaryRedirect},
		{"earlier token rejection despite redirected auth-style probe", "token", "rejected_probe", false, http.StatusTemporaryRedirect},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				key := testCredential(uuid.New(), uuid.New())
				key.KeyHash, key.Scopes = "fixture-verified-hash", []string{"read"}
				key.MemorySpaceID, key.MemorySpaceGeneration = uuid.New(), 3
				key.OwnerIdentityID, key.SSOProviderID, key.SSOSubject = testUUIDPtr(key.ActorIdentityID), testUUIDPtr(uuid.New()), subject
				now := time.Now()
				store := &recallSSORenewalStore{
					key: key, mappingTeam: key.TeamID,
					provider: domain.SSOProvider{
						ID: *key.SSOProviderID, Enabled: true, AuthorityRevision: 2, Kind: domain.SSOProviderKindGenericOIDC, IssuerURL: issuer,
						ClientID: "fixture-client", ClientSecretEnv: secretEnv, GroupsEndpoint: issuer + "/users/{subject}/groups", GroupsScopes: []string{"groups.read"},
					},
					cache: domain.SSOEntitlementCache{
						ProviderID: *key.SSOProviderID, Subject: subject, Status: "active", Groups: []string{"fixture-reader"},
						ExpiresAt: now.Add(time.Minute), Check: domain.SSOEntitlementCheck{AuthorityRevision: 2, Order: 1},
					},
				}
				var child context.Context
				armed := true
				calls := map[string]int{}
				transport := recallSSORoundTripFunc(func(req *http.Request) (*http.Response, error) {
					require.Equal(t, "identity.example.test", req.URL.Hostname())
					stage, response := "", ""
					redirected := strings.HasPrefix(req.URL.Path, "/redirected/")
					switch req.URL.Path {
					case "/.well-known/openid-configuration", "/redirected/discovery":
						stage, response = "discovery", `{"issuer":"https://identity.example.test","token_endpoint":"https://identity.example.test/token","jwks_uri":"https://identity.example.test/keys"}`
					case "/token", "/redirected/token":
						stage, response = "token", `{"access_token":"fixture-access-token","token_type":"Bearer","expires_in":60}`
					case groupPath:
						stage, response = "groups", `{"groups":["fixture-reader"]}`
					default:
						t.Fatal("unexpected identity request")
					}
					calls[stage]++
					reply := func(status int, body io.Reader) (*http.Response, error) {
						return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(body)}, nil
					}
					if !armed || stage != tc.stage {
						return reply(http.StatusOK, strings.NewReader(response))
					}
					ctx := req.Context()
					require.NoError(t, ctx.Err(), "the in-process transport must receive a live request")
					if tc.fault == "rejected_probe" && calls[stage] == 1 {
						require.Nil(t, req.Response)
						return reply(http.StatusUnauthorized, strings.NewReader(`{"error":"invalid_client"}`))
					}
					if tc.redirectStatus != 0 {
						if !redirected {
							require.Nil(t, req.Response, "a fresh SDK probe does not come from a redirect")
							resp, err := reply(tc.redirectStatus, strings.NewReader(""))
							resp.Header.Set("Location", "https://identity.example.test:443/redirected/"+stage)
							return resp, err
						}
						require.NotNil(t, req.Response, "net/http must have followed the actual redirect")
						require.Equal(t, tc.redirectStatus, req.Response.StatusCode)
						if stage == "token" && (tc.redirectStatus == http.StatusTemporaryRedirect || tc.redirectStatus == http.StatusPermanentRedirect) {
							require.Equal(t, http.MethodPost, req.Method)
							require.Positive(t, req.ContentLength)
						} else {
							require.Equal(t, http.MethodGet, req.Method)
							require.Zero(t, req.ContentLength)
						}
					}
					stopped := func() error {
						<-ctx.Done()
						return fmt.Errorf("fixture private identity transport detail: %w", ctx.Err())
					}
					switch tc.fault {
					case "headers", "rejected_probe":
						return nil, stopped()
					case "body":
						return reply(http.StatusOK, recallSSOResponseReader(func([]byte) (int, error) { return 0, stopped() }))
					case "status":
						<-ctx.Done()
						return reply(http.StatusForbidden, strings.NewReader(`{"error":"access_denied"}`))
					case "outage":
						<-ctx.Done()
						return nil, errors.New("fixture unrelated transport outage")
					case "client_timeout":
						<-ctx.Done()
						require.NoError(t, child.Err(), "the HTTP client timed out independently first")
						<-child.Done()
						return nil, fmt.Errorf("fixture earlier HTTP timeout: %w", ctx.Err())
					default:
						t.Fatal("unexpected fixture fault")
						return nil, nil
					}
				})
				timeout := 5 * time.Second
				if tc.fault == "client_timeout" {
					timeout = 500 * time.Millisecond
				}
				// No resolver stub: exercise the production discovery, token
				// exchange and HTTP group resolver end to end in process.
				svc := accessservice.NewSSOService(store, accessservice.SSOConfig{HTTPClient: &http.Client{Transport: transport, Timeout: timeout}})
				fresh := *key
				admitted, err := svc.ValidateCredential(t.Context(), &fresh)
				require.NoError(t, err)
				_, actor, err := principalAndActorContext(domain.AuthenticatedActorFromCredential(admitted), "api_key", "")
				require.NoError(t, err)
				store.cache.ExpiresAt = now.Add(-time.Second)
				store.onFirstWrite = func(ctx context.Context) error { return ctx.Err() }
				repo := &mockCredentialRepository{getActiveByPrefixFunc: func(context.Context, string) (*domain.Credential, error) {
					fresh := *key
					return &fresh, nil
				}}
				outer := withRecallReadRefresh(requestctx.WithAuthenticationVerified(requestctx.WithActor(t.Context(), actor)),
					"api_key", credentialReadRefresh(repo, svc, "fixture-prefix", key.KeyHash))
				optional, cancel := context.WithTimeout(outer, time.Second)
				defer cancel()
				child = optional
				space := domain.MemorySpaceAccess{ID: key.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: key.MemorySpaceGeneration}
				err = requestctx.RecheckRecallRead(optional, space)
				require.Error(t, err)
				require.NotContains(t, err.Error(), "fixture private identity transport detail")
				require.ErrorIs(t, optional.Err(), context.DeadlineExceeded)
				wantCalls := 1
				if tc.redirectStatus != 0 {
					wantCalls++
				}
				if tc.fault == "rejected_probe" {
					wantCalls++
				}
				require.Equal(t, wantCalls, calls[tc.stage], "a spent budget cannot dispatch another identity request")
				require.Equal(t, 1, store.credentialChecks, "the interrupted refresh did not admit a read")
				if tc.interrupted {
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.NotErrorIs(t, err, requestctx.ErrRecallReadRecheck)
					require.Zero(t, store.writes, "the optional deadline must not cache a provider outage")
				} else {
					require.ErrorIs(t, err, requestctx.ErrRecallReadRecheck)
					require.NotErrorIs(t, err, context.DeadlineExceeded)
					require.Equal(t, 1, store.writes, "the independently observed failure was not erased")
				}

				armed = false
				store.onFirstWrite = nil
				require.NoError(t, outer.Err())
				require.NoError(t, requestctx.RecheckRecallRead(outer, space))
				require.Equal(t, 2, store.credentialChecks, "a separate live check must reauthorize the original credential")
			})
		})
	}
}

type recallSSORoundTripFunc func(*http.Request) (*http.Response, error)

func (f recallSSORoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type recallSSOResponseReader func([]byte) (int, error)

func (f recallSSOResponseReader) Read(buf []byte) (int, error) {
	return f(buf)
}
