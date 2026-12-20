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
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/stretchr/testify/require"
)

type onboardingSettingsFunc func(context.Context) (OnboardingSettings, error)

func (f onboardingSettingsFunc) ReadOnboardingSettings(ctx context.Context) (OnboardingSettings, error) {
	return f(ctx)
}

type onboardingInventory struct {
	team     *domain.Team
	count    int64
	keys     int64
	err      error
	keyReads []uuid.UUID
}

func (i *onboardingInventory) Count(context.Context) (int64, error) { return i.count, i.err }
func (i *onboardingInventory) Get(context.Context, uuid.UUID) (*domain.Team, error) {
	return i.team, i.err
}
func (i *onboardingInventory) CountActiveKeys(_ context.Context, id uuid.UUID) (int64, error) {
	i.keyReads = append(i.keyReads, id)
	return i.keys, i.err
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
	db.err = errors.New("private database details")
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
