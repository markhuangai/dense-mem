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
			require.Equal(t, tc.privateWrite, view.MemoryAccess.Private.Write)
			require.Equal(t, examples, view.Connection.Requests)
			require.Equal(t, 1, reads)
		})
	}
}
