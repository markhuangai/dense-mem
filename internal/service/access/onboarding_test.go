package access

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/stretchr/testify/require"
)

type onboardingSettingsFunc func(context.Context) (OnboardingSettings, error)

func (f onboardingSettingsFunc) ReadOnboardingSettings(ctx context.Context) (OnboardingSettings, error) {
	return f(ctx)
}

type onboardingInventory struct {
	team                      *domain.Team
	count, keys               int64
	countErr, teamErr, keyErr error
	keyReads                  []uuid.UUID
}

func (i *onboardingInventory) Count(context.Context) (int64, error) { return i.count, i.countErr }
func (i *onboardingInventory) Get(context.Context, uuid.UUID) (*domain.Team, error) {
	return i.team, i.teamErr
}
func (i *onboardingInventory) CountActiveKeys(_ context.Context, id uuid.UUID) (int64, error) {
	i.keyReads = append(i.keyReads, id)
	return i.keys, i.keyErr
}

func TestOnboardingCheckedIngressAndAuthority(t *testing.T) {
	for _, tc := range []struct {
		name, base, authority, portal, reason string
		stale, keyFallback, allowOAuth        bool
	}{
		{"dormant", "", "", "/lab", "public_base_missing", false, true, false},
		{"valid built-in", "https://example.test/lab", "https://example.test/lab", "/lab", "public_target_configured", false, false, true},
		{"root with proxy prefix", "https://example.test/lab/", "https://example.test/lab", "", "public_prefix_copy_only", false, false, false},
		{"root with invalid prefix", "https://example.test/lab//other", "https://example.test/lab", "", "public_base_invalid", false, false, false},
		{"root with stale prefix", "https://example.test/lab", "https://example.test/lab", "", "settings_unavailable", true, false, false},
		{"mismatch", "https://example.test/lab", "https://example.test/lab", "/other", "portal_prefix_mismatch", false, false, false},
		{"changed authority", "https://example.test/lab", "https://example.test/old", "/lab", "public_target_configured", false, false, false},
		{"bad base", "https://some:credential@example.test/lab", "https://example.test/lab", "/lab", "public_base_invalid", false, false, false},
		{"refresh failure", "https://example.test/lab", "https://example.test/lab", "/lab", "settings_unavailable", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := onboardingSettingsFunc(func(context.Context) (OnboardingSettings, error) {
				v := OnboardingSettings{PublicBaseURL: tc.base, VerifiedAt: time.Now()}
				if tc.stale {
					return v, errors.New("stale previous state")
				}
				return v, nil
			})
			s := &OnboardingService{Settings: settings, PortalMount: tc.portal, EmployeeSSO: NewSSOService(nil, SSOConfig{PublicBaseURL: tc.authority})}
			_, c, steps := s.connection(t.Context())
			require.Equal(t, tc.reason, steps[0].Reason)
			require.Equal(t, tc.keyFallback, c.AllowBrowserKeyFallback)
			require.Equal(t, tc.allowOAuth, c.AllowOAuth)
			if tc.allowOAuth {
				require.Equal(t, "https://example.test/lab/mcp", c.Resource)
				require.Equal(t, "https://example.test/lab/mcp/c/dense-mem-setup", c.NamedResource)
			}
			if tc.reason == "public_prefix_copy_only" {
				require.Equal(t, "unverified", steps[0].State)
				require.Equal(t, "https://example.test/lab/mcp", c.Resource)
				require.Empty(t, c.NamedResource)
				require.Equal(t, "unavailable", steps[1].State)
				require.Equal(t, "oauth_resource_unverified", steps[1].Reason)
			}
			if tc.stale || tc.reason == "portal_prefix_mismatch" || tc.reason == "public_base_invalid" {
				require.Empty(t, c.Resource)
				require.Empty(t, c.NamedResource)
			}
		})
	}
}

func TestOnboardingSeparatesInventorySelectionAndSessionType(t *testing.T) {
	var logs bytes.Buffer
	team := uuid.New()
	db := &onboardingInventory{}
	s := &OnboardingService{Teams: db, Keys: db, Logger: slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	zero, err := s.Control(t.Context(), "control_token", uuid.Nil)
	require.NoError(t, err)
	require.Equal(t, "no_teams", zero.Steps[0].Reason)
	require.Empty(t, db.keyReads)
	db.count = 2
	db.team = &domain.Team{ID: team, Status: "archived"}
	control, err := s.Control(t.Context(), "sso", team)
	require.NoError(t, err)
	require.Equal(t, "unavailable", control.Selection)
	require.Empty(t, db.keyReads)
	db.team.Status = "active"
	control, err = s.Control(t.Context(), "sso", team)
	require.NoError(t, err)
	require.Equal(t, "no_active_key", control.Steps[1].Reason)
	db.keys = 1
	control, err = s.Control(t.Context(), "sso", team)
	require.NoError(t, err)
	require.Equal(t, "active_key_present", control.Steps[1].Reason)
	require.Equal(t, []uuid.UUID{team, team}, db.keyReads)
	db.countErr = errors.New("private database details")
	_, err = s.Control(t.Context(), "sso", team)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "private database details")
	require.Contains(t, logs.String(), "onboarding.status")
	require.NotContains(t, logs.String(), "private database details")

	id := uuid.New()
	actor := requestctx.Actor{TeamID: team, OwnerID: uuid.New(), CredentialID: &id, Role: CredentialRoleManager, Grants: []string{"read"},
		AllowedSpaces: []domain.MemorySpaceAccess{{ID: uuid.New(), Kind: domain.MemorySpacePrivate, Generation: 1}, {ID: uuid.New(), Kind: domain.MemorySpaceTeamShared, Generation: 1}}}
	for _, auth := range []string{"api_key", "credential_session", "sso_session", "oauth"} {
		actor.AuthMethod = auth
		user, err := s.User(requestctx.WithActor(t.Context(), actor))
		if auth == "oauth" {
			require.Error(t, err)
			continue
		}
		require.NoError(t, err)
		require.True(t, user.CanManageTeam)
		require.False(t, user.CanManagePersonal)
		if auth == "sso_session" {
			require.Equal(t, "sso", user.Viewer)
			require.Contains(t, user.Steps[0].NextAction, "team administration")
			require.NotContains(t, user.Steps[0].NextAction, "authorize")
			require.Equal(t, "unavailable", onboardingStepByID(t, user.Steps, "oauth").State)
			require.Equal(t, "signed_in", onboardingStepByID(t, user.Steps, "employee_sso").Reason)
		}
		require.False(t, user.CanRotateKey)
		require.True(t, user.MemoryAccess.Private.Write)
		require.False(t, user.MemoryAccess.TeamShared.Write)
	}
	actor.Role, actor.AuthMethod = CredentialRoleMember, "sso_session"
	member, err := s.User(requestctx.WithActor(t.Context(), actor))
	require.NoError(t, err)
	require.True(t, member.CanManagePersonal)
	require.False(t, member.CanManageTeam)
	require.Contains(t, member.Steps[0].NextAction, "My credentials")
	require.NotContains(t, member.Steps[0].NextAction, "authorize")
	require.Equal(t, "unavailable", onboardingStepByID(t, member.Steps, "oauth").State)
	install := onboardingStepByID(t, member.Steps, "client_installation")
	require.False(t, install.Required)
	require.Equal(t, "unverified", install.State)
	require.Equal(t, "installation_not_checked", install.Reason)
	connection := onboardingStepByID(t, member.Steps, "client")
	require.True(t, connection.Required)
	require.Equal(t, "client_not_run", connection.Reason)
}

func onboardingStepByID(t *testing.T, steps []OnboardingStep, id string) OnboardingStep {
	t.Helper()
	for _, step := range steps {
		if step.ID == id {
			return step
		}
	}
	t.Fatalf("missing onboarding step %q", id)
	return OnboardingStep{}
}

func TestOnboardingInventoryFailuresStopAtTheFailedRead(t *testing.T) {
	failure := errors.New("private inventory diagnostic")
	teamID := uuid.New()
	for _, tc := range []struct {
		name, message, reason     string
		countErr, teamErr, keyErr error
		keyReads                  []uuid.UUID
	}{
		{"team count", "onboarding inventory unavailable", "inventory_unavailable", failure, nil, nil, nil},
		{"selected team read", "onboarding selection unavailable", "selection_read_failed", nil, failure, nil, nil},
		{"selected credential read", "onboarding credential inventory unavailable", "credential_read_failed", nil, nil, failure, []uuid.UUID{teamID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &onboardingInventory{count: 1, team: &domain.Team{ID: teamID, Status: "active"},
				countErr: tc.countErr, teamErr: tc.teamErr, keyErr: tc.keyErr}
			var logs bytes.Buffer
			s := &OnboardingService{Teams: db, Keys: db, Logger: slog.New(slog.NewJSONHandler(&logs, nil)),
				Settings: onboardingSettingsFunc(func(context.Context) (OnboardingSettings, error) {
					t.Fatal("settings must not be checked after a required inventory failure")
					return OnboardingSettings{}, nil
				})}
			_, err := s.Control(t.Context(), "control_token", teamID)
			var unavailable *httperr.APIError
			require.ErrorAs(t, err, &unavailable)
			require.Equal(t, httperr.SERVICE_UNAVAILABLE, unavailable.Code)
			require.Equal(t, tc.message, unavailable.Message)
			require.Equal(t, tc.keyReads, db.keyReads)
			require.Contains(t, logs.String(), tc.reason)
			require.NotContains(t, logs.String(), failure.Error())
		})
	}
}

func TestOnboardingVerifiedSettingsDistinguishOptionalProviders(t *testing.T) {
	p := &domain.SSOProvider{ID: uuid.New(), Name: "Fixture provider", Kind: domain.SSOProviderKindGenericOIDC,
		IssuerURL: "https://issuer.example.test", ClientID: "fixture-client", Enabled: true}
	failure := errors.New("private provider inventory diagnostic")
	for _, tc := range []struct {
		name                                                       string
		employee, control                                          *domain.SSOProvider
		employeeErr, controlErr                                    error
		controlDisabled, decisionsConfigured                       bool
		employeeState, employeeReason, controlState, controlReason string
	}{
		{"verified empty inventories", nil, nil, nil, nil, false, false, "missing", "no_employee_provider", "missing", "no_control_provider"},
		{"available does not mean signed in", p, p, nil, nil, false, true, "configured", "employee_provider_available", "configured", "control_provider_available"},
		{"employee inventory unavailable", nil, p, failure, nil, false, true, "unavailable", "provider_list_unavailable", "configured", "control_provider_available"},
		{"Control inventory unavailable", p, nil, nil, failure, false, true, "configured", "employee_provider_available", "unavailable", "provider_list_unavailable"},
		{"Control SSO disabled", p, nil, nil, nil, true, false, "configured", "employee_provider_available", "missing", "control_sso_disabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const base = "https://memory.example.test"
			db := &onboardingInventory{}
			employeeRepo := &ssoRepositoryStub{t: t, listProvidersErr: tc.employeeErr}
			if tc.employee != nil {
				employeeRepo.providerList = []*domain.SSOProvider{tc.employee}
			}
			s := &OnboardingService{Teams: db, Keys: db, EmployeeSSO: NewSSOService(employeeRepo, SSOConfig{PublicBaseURL: base}),
				TypedDecisionsConfigured: tc.decisionsConfigured,
				Settings: onboardingSettingsFunc(func(context.Context) (OnboardingSettings, error) {
					return OnboardingSettings{PublicBaseURL: base, VerifiedAt: time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)}, nil
				})}
			if !tc.controlDisabled {
				groups := &controlIdentityRepositoryStub{groups: []*domain.ControlAdminGroup{{ProviderID: p.ID, GroupID: "fixture-admins", Enabled: true}}}
				s.ControlSSO = NewControlIdentityService(groups, &controlIdentitySSORepositoryStub{provider: tc.control, listProvidersErr: tc.controlErr},
					ControlIdentityConfig{RuntimeConfig: ssoRuntimeConfigStub{cfg: SSORuntimeConfig{ControlPublicBaseURL: "https://control.example.test"}}})
			}
			view, err := s.Control(t.Context(), "control_token", uuid.Nil)
			require.NoError(t, err)
			employee := onboardingStepByID(t, view.Steps, "employee_sso")
			require.Equal(t, tc.employeeState, employee.State)
			require.Equal(t, tc.employeeReason, employee.Reason)
			control := onboardingStepByID(t, view.Steps, "control_sso")
			require.Equal(t, tc.controlState, control.State)
			require.Equal(t, tc.controlReason, control.Reason)
			decision := onboardingStepByID(t, view.Steps, "decision_provider")
			require.False(t, decision.Required)
			if tc.decisionsConfigured {
				require.Equal(t, "unverified", decision.State)
				require.Equal(t, "decision_provider_configured", decision.Reason)
			} else {
				require.Equal(t, "missing", decision.State)
				require.Equal(t, "decision_provider_not_configured", decision.Reason)
			}
		})
	}
}

func TestOnboardingSeparatesKeyRotationFromPrivateExamplePermission(t *testing.T) {
	id := uuid.New()
	for _, tc := range []struct {
		name                 string
		grants               []string
		privateWrite, rotate bool
	}{
		{"member can write privately without key rotation", []string{"read"}, true, false},
		{"member may rotate their write credential", []string{"read", "write"}, true, true},
		{"team write does not imply private space", []string{"read", "write"}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			actor := requestctx.Actor{TeamID: uuid.New(), OwnerID: uuid.New(), CredentialID: &id, AuthMethod: "credential_session",
				Role: CredentialRoleMember, Grants: tc.grants,
				AllowedSpaces: []domain.MemorySpaceAccess{{ID: uuid.New(), Kind: domain.MemorySpaceTeamShared, Generation: 1}}}
			if tc.privateWrite {
				actor.AllowedSpaces = append(actor.AllowedSpaces, domain.MemorySpaceAccess{ID: uuid.New(), Kind: domain.MemorySpacePrivate, Generation: 1})
			}
			reads := 0
			examples := map[string]map[string]any{"recall_memory": {"query": "fixture"}}
			s := &OnboardingService{Examples: func(_ context.Context, scopes []string, privateWrite bool) map[string]map[string]any {
				reads++
				require.Equal(t, tc.grants, scopes)
				require.Equal(t, tc.privateWrite, privateWrite)
				return examples
			}}
			view, err := s.User(requestctx.WithActor(t.Context(), actor))
			require.NoError(t, err)
			require.Equal(t, tc.rotate, view.CanRotateKey)
			credential := onboardingStepByID(t, view.Steps, "credential")
			if tc.rotate {
				require.Equal(t, "A valid portal key does not prove an MCP connection. Manage rotation in the existing credentials screen.", credential.NextAction)
			} else {
				require.Equal(t, "A valid portal key does not prove an MCP connection. Ask the administrator who issued your key about rotation.", credential.NextAction)
			}
			require.Equal(t, tc.privateWrite, view.MemoryAccess.Private.Write)
			require.Equal(t, examples, view.Connection.Requests)
			require.Equal(t, 1, reads)
		})
	}
}

func TestOnboardingEmployeeSSOAvailabilityMatchesPortalMount(t *testing.T) {
	const base = "https://memory.example.test/lab"
	provider := &domain.SSOProvider{ID: uuid.New(), Name: "Employee fixture", Kind: domain.SSOProviderKindGenericOIDC,
		IssuerURL: "https://issuer.example.test", ClientID: "fixture-client", Enabled: true}
	for _, tc := range []struct {
		name, mount, auth, state, reason string
		hasResource                      bool
	}{
		{"matching mount", "/lab", "credential_session", "configured", "employee_provider_available", true},
		{"mismatched mount", "/other", "credential_session", "unavailable", "portal_prefix_mismatch", false},
		{"already signed in", "/other", "sso_session", "verified", "signed_in", false},
		{"root portal with copy-only resource", "", "credential_session", "configured", "employee_provider_available", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &ssoRepositoryStub{t: t, providerList: []*domain.SSOProvider{provider}}
			status := &OnboardingService{
				EmployeeSSO: NewSSOService(repo, SSOConfig{PublicBaseURL: base, UserPortalBasePath: tc.mount}),
				PortalMount: tc.mount,
				Settings: onboardingSettingsFunc(func(context.Context) (OnboardingSettings, error) {
					return OnboardingSettings{PublicBaseURL: base, VerifiedAt: time.Now()}, nil
				}),
			}
			ctx := requestctx.WithActor(t.Context(), requestctx.Actor{
				TeamID: uuid.New(), OwnerID: uuid.New(), Role: CredentialRoleMember,
				AuthMethod: tc.auth, Grants: []string{CredentialScopeRead},
			})
			view, err := status.User(ctx)
			require.NoError(t, err)
			step := onboardingStepByID(t, view.Steps, "employee_sso")
			require.Equal(t, tc.state, step.State)
			require.Equal(t, tc.reason, step.Reason)
			require.Equal(t, tc.hasResource, view.Connection.Resource != "")
		})
	}
}

func TestOnboardingExternalOAuthGuidanceUsesConfiguredAudience(t *testing.T) {
	const base = "https://memory.example.test"
	const audience = "fixture-resource-audience"
	provider := &domain.SSOProvider{
		ID: uuid.New(), Name: "External fixture", Kind: domain.SSOProviderKindGenericOIDC,
		IssuerURL: "https://issuer.example.test", ClientID: "fixture-client", Enabled: true,
		ProtectedResource: domain.SSOProtectedResourceConfig{
			Enabled: true,
			OAuthProtectedResourceConfig: domain.OAuthProtectedResourceConfig{
				Audiences: []string{audience},
				ScopeMappings: []domain.OAuthScopeMapping{
					{ExternalScope: "memory.read", InternalScopes: []string{CredentialScopeRead}},
				},
			},
		},
	}
	status := &OnboardingService{
		EmployeeSSO: NewSSOService(&ssoRepositoryStub{t: t, providerList: []*domain.SSOProvider{provider}}, SSOConfig{PublicBaseURL: base}),
		Settings: onboardingSettingsFunc(func(context.Context) (OnboardingSettings, error) {
			return OnboardingSettings{PublicBaseURL: base, VerifiedAt: time.Now()}, nil
		}),
	}
	ctx := requestctx.WithActor(t.Context(), requestctx.Actor{
		TeamID: uuid.New(), OwnerID: uuid.New(), Role: CredentialRoleMember,
		AuthMethod: "sso_session", Grants: []string{CredentialScopeRead},
	})
	view, err := status.User(ctx)
	require.NoError(t, err)
	require.True(t, view.Connection.AllowOAuth)
	require.Equal(t, domain.OAuthAuthorityExternal, view.Connection.OAuthMode)
	require.Equal(t, base+"/mcp/c/dense-mem-setup", view.Connection.NamedResource)
	credential := onboardingStepByID(t, view.Steps, "credential")
	require.Contains(t, credential.NextAction, "My credentials")
	require.NotContains(t, credential.NextAction, "authorize")
	step := onboardingStepByID(t, view.Steps, "oauth")
	require.Equal(t, "external_authority_configured", step.Reason)
	require.Contains(t, step.NextAction, "audience and scopes")
	require.NotContains(t, step.NextAction, "exact resource")
	require.NotContains(t, step.NextAction, audience)
}
