package zitadel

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

	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
)

func TestRecallSSORenewalZitadelRequiresTransportCauseNotConnectDeadline(t *testing.T) {
	const issuer = "https://identity.example.test"
	for _, tc := range []struct {
		name, stage, fault string
		interrupted        bool
	}{
		{"discovery body", "discovery", "body", true},
		{"token body", "token", "body", true},
		{"role RPC transport", "rpc", "headers", true},
		{"earlier transport outage replaced by Connect", "rpc", "outage", false},
		{"deadline reported by the remote service", "rpc", "wire_deadline", false},
		{"remote permission failure at the deadline", "rpc", "permission", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hits := 0
				client := &http.Client{Transport: renewalRoleRoundTrip(func(req *http.Request) (*http.Response, error) {
					stage, data := "", ""
					switch req.URL.Path {
					case "/.well-known/openid-configuration":
						stage = "discovery"
						data = `{"issuer":"https://identity.example.test","token_endpoint":"https://identity.example.test/token","jwks_uri":"https://identity.example.test/keys"}`
					case "/token":
						stage, data = "token", `{"access_token":"fixture-roles-token","token_type":"Bearer","expires_in":60}`
					default:
						require.True(t, strings.HasSuffix(req.URL.Path, "/GetUserByID"), "unexpected follow-on identity call")
						stage = "rpc"
					}
					reply := func(status int, body io.Reader) (*http.Response, error) {
						return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(body)}, nil
					}
					if stage != tc.stage {
						return reply(http.StatusOK, strings.NewReader(data))
					}
					hits++
					ctx := req.Context()
					require.NoError(t, ctx.Err())
					held := func() error {
						<-ctx.Done()
						return fmt.Errorf("fixture hidden identity transport detail: %w", ctx.Err())
					}
					switch tc.fault {
					case "body":
						return reply(http.StatusOK, roleResponseReader(func([]byte) (int, error) { return 0, held() }))
					case "headers":
						return nil, held()
					case "outage":
						<-ctx.Done()
						return nil, errors.New("fixture unrelated transport error")
					case "wire_deadline":
						return reply(http.StatusGatewayTimeout, strings.NewReader(`{"code":"deadline_exceeded","message":"upstream deadline"}`))
					case "permission":
						<-ctx.Done()
						return reply(http.StatusForbidden, strings.NewReader(`{"code":"permission_denied","message":"provider rejection"}`))
					default:
						t.Fatal("unexpected fixture fault")
						return nil, nil
					}
				})}
				service := NewReader(client, nil)
				service.credential = func(string) (config.ZITADELServiceCredential, error) {
					return config.ZITADELServiceCredential{Issuer: issuer, ClientID: "fixture-service", ClientSecret: "fixture-secret"}, nil
				}
				provider := domain.SSOProvider{
					IssuerURL: issuer, ClientID: "fixture-browser",
					EntitlementLookup: &domain.SSOEntitlementLookup{Mode: "zitadel_project_roles", ProjectID: "project", OrganizationID: "org"},
				}
				optional, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				roles, err := service.ResolveGroups(contract.WithSSORenewalRecheck(optional), provider, "fixture-user")
				require.Nil(t, roles)
				require.Error(t, err)
				require.NotContains(t, err.Error(), "fixture hidden identity transport detail")
				require.Equal(t, 1, hits)
				if tc.interrupted {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				} else {
					var failure *contract.SSOLookupError
					require.ErrorAs(t, err, &failure)
					require.NotErrorIs(t, err, context.DeadlineExceeded)
				}
			})
		})
	}
}

type renewalRoleRoundTrip func(*http.Request) (*http.Response, error)

func (f renewalRoleRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type roleResponseReader func([]byte) (int, error)

func (f roleResponseReader) Read(buf []byte) (int, error) {
	return f(buf)
}
