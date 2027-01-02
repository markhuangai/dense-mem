package zitadel

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/markhuangai/dense-mem/internal/observability"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestReaderVerifiesCurrentScopedRoles(t *testing.T) {
	for _, variant := range []string{
		"active", "empty", "inactive", "foreign-user", "foreign-org", "foreign-project", "foreign-client",
		"unknown-state", "outage", "partial", "duplicate", "credential-echo", "oversize", "multi-page",
		"page-limit", "changing-total", "nonhuman", "delegated", "timeout", "rate-limit",
		"organization_inactive", "project_inactive", "application_inactive", "inactive-role",
		"organization_state_unknown", "project_state_unknown", "application_state_unknown",
		"authorization_state_unknown", "role_response_invalid", "authorizations_incomplete",
		"organization_response_invalid", "application_response_invalid", "service_permission_denied",
		"lookup_api_unsupported", "lookup_rate_limited", "service_token_unavailable", "discovery_unavailable",
	} {
		t.Run(variant, func(t *testing.T) {
			state := func(resource string) string {
				switch variant {
				case resource + "_inactive":
					return strings.ToUpper(resource) + "_STATE_INACTIVE"
				case resource + "_state_unknown":
					return strings.ToUpper(resource) + "_STATE_UNSPECIFIED"
				}
				return strings.ToUpper(resource) + "_STATE_ACTIVE"
			}
			counts := map[string]int{}
			var issuer string
			fixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				counts[r.URL.Path]++
				send := func(v any) { require.NoError(t, json.NewEncoder(w).Encode(v)) }
				if r.URL.Path == "/.well-known/openid-configuration" {
					if variant == "discovery_unavailable" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					send(map[string]any{"issuer": issuer, "token_endpoint": issuer + "/token", "jwks_uri": issuer + "/keys"})
					return
				}
				if r.URL.Path == "/token" {
					user, password, ok := r.BasicAuth()
					require.True(t, ok)
					require.Equal(t, "service", user)
					require.Equal(t, "machine-secret-canary", password)
					require.NoError(t, r.ParseForm())
					require.Equal(t, "client_credentials", r.Form.Get("grant_type"))
					require.Contains(t, r.Form.Get("scope"), "urn:zitadel:iam:org:project:id:zitadel:aud")
					switch variant {
					case "lookup_rate_limited":
						w.WriteHeader(http.StatusTooManyRequests)
						return
					case "service_token_unavailable":
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					if variant == "credential-echo" {
						w.WriteHeader(401)
						send(map[string]any{"error": "invalid_client", "error_description": "machine-secret-canary"})
						return
					}
					send(map[string]any{"access_token": "machine-access-canary", "token_type": "Bearer", "expires_in": 60})
					return
				}
				require.Equal(t, "Bearer machine-access-canary", r.Header.Get("Authorization"))
				var body map[string]any
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				switch {
				case strings.HasSuffix(r.URL.Path, "/GetUserByID"):
					require.Equal(t, "employee", body["userId"])
					id, owner, state := "employee", "org", "USER_STATE_ACTIVE"
					if variant == "foreign-user" {
						id = "other"
					}
					if variant == "foreign-org" {
						owner = "other"
					}
					if variant == "inactive" {
						state = "USER_STATE_LOCKED"
					}
					if variant == "unknown-state" {
						state = "USER_STATE_UNSPECIFIED"
					}
					if variant == "timeout" {
						<-r.Context().Done()
						return
					}
					if variant == "rate-limit" {
						w.WriteHeader(429)
						send(map[string]any{"code": "resource_exhausted"})
						return
					}
					person := map[string]any{"userId": id, "state": state, "details": map[string]any{"resourceOwner": owner}, "human": map[string]any{}}
					if variant == "nonhuman" {
						delete(person, "human")
						person["machine"] = map[string]any{}
					}
					send(map[string]any{"user": person})
				case strings.HasSuffix(r.URL.Path, "/ListOrganizations"):
					if variant == "service_permission_denied" {
						w.WriteHeader(http.StatusForbidden)
						send(map[string]any{"code": "permission_denied"})
						return
					}
					if variant == "organization_response_invalid" {
						send(map[string]any{"result": []any{}})
						return
					}
					send(map[string]any{"details": map[string]any{"totalResult": "1"}, "result": []any{map[string]any{"id": "org", "state": state("organization")}}})
				case strings.HasSuffix(r.URL.Path, "/GetProject"):
					if variant == "lookup_api_unsupported" {
						w.WriteHeader(http.StatusNotImplemented)
						send(map[string]any{"code": "unimplemented"})
						return
					}
					id := "project"
					if variant == "foreign-project" {
						id = "foreign"
					}
					project := map[string]any{"projectId": id, "organizationId": "org", "state": state("project")}
					if variant == "delegated" {
						project["grantedOrganizationId"] = "other"
					}
					send(map[string]any{"project": project})
				case strings.HasSuffix(r.URL.Path, "/ListApplications"):
					if variant == "application_response_invalid" {
						send(map[string]any{"applications": []any{}})
						return
					}
					client := "browser"
					if variant == "foreign-client" {
						client = "foreign"
					}
					send(map[string]any{"pagination": map[string]any{"totalResult": "1", "appliedLimit": "100"}, "applications": []any{map[string]any{"applicationId": "app", "projectId": "project", "state": state("application"), "oidcConfiguration": map[string]any{"clientId": client}}}})
				case strings.HasSuffix(r.URL.Path, "/ListAuthorizations"):
					encoded, err := json.Marshal(body)
					require.NoError(t, err)
					require.Contains(t, string(encoded), `"inUserIds":{"ids":["employee"]}`)
					require.Contains(t, string(encoded), `"organizationId":{"id":"org"}`)
					require.Contains(t, string(encoded), `"projectId":{"id":"project"}`)
					if variant == "outage" {
						w.WriteHeader(503)
						send(map[string]any{"code": "unavailable", "message": "machine-access-canary"})
						return
					}
					if variant == "oversize" {
						io.WriteString(w, strings.Repeat(" ", maximumBody+1))
						return
					}
					assignment := map[string]any{"id": "one", "state": "STATE_ACTIVE", "user": map[string]any{"id": "employee", "organizationId": "org"}, "project": map[string]any{"id": "project", "organizationId": "org"}, "organization": map[string]any{"id": "org"}, "roles": []any{map[string]any{"key": "writer"}}}
					total := "1"
					records := []any{assignment}
					switch variant {
					case "inactive-role":
						assignment["state"] = "STATE_INACTIVE"
					case "authorization_state_unknown":
						assignment["state"] = "STATE_UNSPECIFIED"
					case "role_response_invalid":
						assignment["roles"] = []any{map[string]any{"key": "writer"}, map[string]any{"key": " admin"}}
					case "authorizations_incomplete":
						total = "0"
					}
					if variant == "empty" {
						total = "0"
						records = []any{}
					}
					if variant == "partial" || variant == "duplicate" {
						total = "2"
						if counts[r.URL.Path] > 1 && variant == "partial" {
							records = []any{}
						}
					}
					if variant == "multi-page" || variant == "changing-total" {
						pagination, ok := body["pagination"].(map[string]any)
						require.True(t, ok)
						offset, _ := pagination["offset"].(string)
						if counts[r.URL.Path] == 1 {
							require.Contains(t, []string{"", "0"}, offset)
						} else {
							require.Equal(t, "1", offset)
						}
						total = "2"
						if offset == "1" {
							assignment["id"] = "two"
							assignment["roles"] = []any{map[string]any{"key": "reader"}}
						}
						if variant == "changing-total" && counts[r.URL.Path] > 1 {
							total = "3"
						}
					}
					if variant == "page-limit" {
						total = "11"
						assignment["id"] = string(rune('a' + counts[r.URL.Path]))
					}
					send(map[string]any{"pagination": map[string]any{"totalResult": total, "appliedLimit": "100"}, "authorizations": records})
				default:
					t.Errorf("unexpected identity operation %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer fixture.Close()
			issuer = fixture.URL
			var logs bytes.Buffer
			logger := observability.NewConsoleWithProtector(observability.LevelTrace, observability.NewCredentialProtector("machine-secret-canary"), &logs)
			reader := NewReader(fixture.Client(), logger)
			reader.credential = func(string) (config.ZITADELServiceCredential, error) {
				return config.ZITADELServiceCredential{Issuer: issuer, ClientID: "service", ClientSecret: "machine-secret-canary"}, nil
			}
			provider := domain.SSOProvider{IssuerURL: issuer, ClientID: "browser", EntitlementLookup: &domain.SSOEntitlementLookup{Mode: "zitadel_project_roles", ProjectID: "project", OrganizationID: "org", CredentialAlias: "TEST"}}
			timeout := time.Second * 5
			if variant == "timeout" {
				timeout = 100 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			roles, complete, err := reader.ResolveGroupSnapshot(ctx, provider, "employee")
			require.Equal(t, err == nil && variant != "inactive-role", complete)
			require.NotContains(t, logs.String(), "machine-secret-canary")
			require.NotContains(t, logs.String(), "machine-access-canary")
			require.Contains(t, logs.String(), "sso_lookup_exchange")
			switch variant {
			case "multi-page":
				require.NoError(t, err)
				require.Equal(t, []string{"reader", "writer"}, roles)
				require.Contains(t, logs.String(), "sso_lookup_page")
				require.Contains(t, logs.String(), "sso_lookup_step")
			case "active":
				require.NoError(t, err)
				require.Equal(t, []string{"writer"}, roles)
			case "empty", "inactive-role":
				require.NoError(t, err)
				require.Empty(t, roles)
			default:
				require.Error(t, err)
				var failure *contract.SSOLookupError
				require.ErrorAs(t, err, &failure)
				require.Nil(t, roles)
				require.Equal(t, variant == "inactive" || strings.HasSuffix(variant, "_inactive"), failure.Denied)
				if strings.Contains(variant, "_") {
					require.Equal(t, variant, failure.Reason)
				}
				require.NotContains(t, err.Error(), "canary")
			}
		})
	}
}

func TestReaderRejectsMisboundServiceCredentialBeforeDiscovery(t *testing.T) {
	reader := NewReader(nil, nil)
	provider := domain.SSOProvider{IssuerURL: "https://org.example", ClientID: "browser"}
	credential := config.ZITADELServiceCredential{Issuer: "https://other.example", ClientID: "service"}
	reader.credential = func(string) (config.ZITADELServiceCredential, error) { return credential, nil }
	check := func(reason string) {
		t.Helper()
		roles, err := reader.ResolveGroups(t.Context(), provider, "employee")
		require.Nil(t, roles)
		require.Equal(t, failure(reason), err)
	}
	check("lookup_configuration_invalid")
	provider.EntitlementLookup = &domain.SSOEntitlementLookup{Mode: "zitadel_project_roles"}
	check("service_credential_unavailable")
	credential.Issuer, credential.ClientID = provider.IssuerURL, provider.ClientID
	check("service_credential_unavailable")
	provider.IssuerURL = "http://org.example"
	credential.Issuer, credential.ClientID = provider.IssuerURL, "service"
	check("issuer_invalid")
}

func TestReaderRejectsAuthorityRedirect(t *testing.T) {
	hits := 0
	foreign := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++; w.WriteHeader(200) }))
	defer foreign.Close()
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, foreign.URL, http.StatusFound) }))
	defer origin.Close()
	reader := NewReader(origin.Client(), nil)
	client, err := reader.authorityClient(origin.URL)
	require.NoError(t, err)
	_, err = client.Get(origin.URL)
	require.Error(t, err)
	require.Zero(t, hits)
	_, err = client.Get(foreign.URL)
	require.Error(t, err)
	require.Zero(t, hits)
}
