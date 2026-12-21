package access

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

type OnboardingStep struct {
	ID         string `json:"id"`
	Required   bool   `json:"required"`
	State      string `json:"state"`
	Reason     string `json:"reason"`
	NextAction string `json:"next_action"`
}

type ControlOnboarding struct {
	Viewer    string           `json:"viewer"`
	Selection string           `json:"selection"`
	Steps     []OnboardingStep `json:"steps"`
}

type UserOnboarding struct {
	Viewer            string               `json:"viewer"`
	MemoryAccess      domain.MemoryAccess  `json:"memory_access"`
	CanManageTeam     bool                 `json:"can_manage_team"`
	CanManagePersonal bool                 `json:"can_manage_personal"`
	CanRotateKey      bool                 `json:"can_rotate_key"`
	Steps             []OnboardingStep     `json:"steps"`
	Connection        OnboardingConnection `json:"connection"`
}

type OnboardingConnection struct {
	Contract                string                    `json:"contract"`
	Resource                string                    `json:"resource,omitempty"`
	NamedResource           string                    `json:"named_resource,omitempty"`
	AllowBrowserKeyFallback bool                      `json:"allow_browser_key_fallback"`
	OAuthMode               domain.OAuthAuthorityMode `json:"oauth_mode"`
	AllowOAuth              bool                      `json:"allow_oauth"`
	Requests                map[string]map[string]any `json:"requests"`
}

// OnboardingSettings contains only checked public routing inputs. A refresh
// failure must never be presented as an empty or ready configuration.
type OnboardingSettings struct {
	PublicBaseURL string
	VerifiedAt    time.Time
}

type OnboardingSettingsReader interface {
	ReadOnboardingSettings(context.Context) (OnboardingSettings, error)
}

type OnboardingTeams interface {
	Count(context.Context) (int64, error)
	Get(context.Context, uuid.UUID) (*domain.Team, error)
}

type OnboardingTeamKeys interface {
	CountActiveKeys(context.Context, uuid.UUID) (int64, error)
}

type OnboardingService struct {
	Teams                    OnboardingTeams
	Keys                     OnboardingTeamKeys
	Settings                 OnboardingSettingsReader
	EmployeeSSO              *SSOService
	ControlSSO               *ControlIdentityService
	PortalMount              string
	Examples                 func(context.Context, []string, bool) map[string]map[string]any
	TypedDecisionsConfigured bool
	Logger                   *slog.Logger
}

func onboardingStep(id string, required bool, state, reason, action string) OnboardingStep {
	return OnboardingStep{ID: id, Required: required, State: state, Reason: reason, NextAction: action}
}

func (s *OnboardingService) Control(ctx context.Context, viewer string, teamID uuid.UUID) (ControlOnboarding, error) {
	start := time.Now()
	result := ControlOnboarding{Viewer: viewer, Selection: "none"}
	if s.Teams == nil || s.Keys == nil {
		s.log(ctx, slog.LevelError, start, viewer, uuid.Nil, time.Time{}, onboardingStep("team", true, "unavailable", "inventory_unavailable", "Retry after checking PostgreSQL and the Control logs."), "")
		return result, httperr.New(httperr.SERVICE_UNAVAILABLE, "onboarding inventory unavailable")
	}
	teamCount, err := s.Teams.Count(ctx)
	if err != nil {
		s.log(ctx, slog.LevelError, start, viewer, uuid.Nil, time.Time{}, onboardingStep("team", true, "unavailable", "inventory_unavailable", "Retry after checking PostgreSQL and the Control logs."), "")
		return result, httperr.New(httperr.SERVICE_UNAVAILABLE, "onboarding inventory unavailable")
	}
	if teamCount == 0 {
		result.Steps = append(result.Steps, onboardingStep("team", true, "missing", "no_teams", "Create a team in the team directory."))
	} else {
		result.Steps = append(result.Steps, onboardingStep("team", true, "configured", "teams_present", "Select the team you intend to connect."))
	}

	credential := onboardingStep("credential", true, "unverified", "no_team_selected", "Select an active team to check its credentials.")
	var selected uuid.UUID
	if teamID != uuid.Nil {
		team, readErr := s.Teams.Get(ctx, teamID)
		var notFound *httperr.APIError
		if readErr != nil && (!errors.As(readErr, &notFound) || notFound.Code != httperr.NOT_FOUND) {
			s.log(ctx, slog.LevelError, start, viewer, uuid.Nil, time.Time{}, onboardingStep("team", true, "unavailable", "selection_read_failed", "Check the Control logs and retry."), "")
			return result, httperr.New(httperr.SERVICE_UNAVAILABLE, "onboarding selection unavailable")
		}
		if team == nil || team.DeletedAt != nil || team.Status != "active" {
			result.Selection = "unavailable"
			credential = onboardingStep("credential", true, "unavailable", "selected_team_inactive", "Select an active team.")
		} else {
			result.Selection, selected = "active", team.ID
			n, err := s.Keys.CountActiveKeys(ctx, selected)
			if err != nil {
				s.log(ctx, slog.LevelError, start, viewer, selected, time.Time{}, onboardingStep("credential", true, "unavailable", "credential_read_failed", "Check the Control logs and retry."), "")
				return result, httperr.New(httperr.SERVICE_UNAVAILABLE, "onboarding credential inventory unavailable")
			}
			if n == 0 {
				credential = onboardingStep("credential", true, "missing", "no_active_key", "Use team administration to issue an ordinary member key or renew an expired credential.")
			} else {
				credential = onboardingStep("credential", true, "configured", "active_key_present", "Check expiry, rotation, scopes, current grants and rate limits. Try a real connection to verify access.")
			}
		}
	}
	result.Steps = append(result.Steps, credential, onboardingStep("provider", true, "unverified", "provider_not_tested", "Explicitly test the effective chat and embedding settings. This can use provider quota."))
	settings, connection, steps := s.connection(ctx)
	result.Steps = append(result.Steps, steps...)
	result.Steps = append(result.Steps, s.employeeSignup(ctx, settings, false))
	if settings.VerifiedAt.IsZero() {
		result.Steps = append(result.Steps, onboardingStep("control_sso", false, "unavailable", "settings_unavailable", "Check Control settings and retry."))
	} else if s.ControlSSO == nil {
		result.Steps = append(result.Steps, onboardingStep("control_sso", false, "missing", "control_sso_disabled", "Continue with your private Control token."))
	} else {
		providers, err := s.ControlSSO.ListEnabledProviders(ctx)
		switch {
		case err != nil:
			result.Steps = append(result.Steps, onboardingStep("control_sso", false, "unavailable", "provider_list_unavailable", "Check Control SSO settings and retry."))
		case len(providers) == 0:
			result.Steps = append(result.Steps, onboardingStep("control_sso", false, "missing", "no_control_provider", "Continue with your private Control token or configure Control SSO."))
		default:
			result.Steps = append(result.Steps, onboardingStep("control_sso", false, "configured", "control_provider_available", "A configured Control provider is not evidence of a completed sign-in."))
		}
	}
	decision := onboardingStep("decision_provider", false, "missing", "decision_provider_not_configured", "Continue with ordinary structured generation.")
	if s.TypedDecisionsConfigured {
		decision = onboardingStep("decision_provider", false, "unverified", "decision_provider_configured", "Use the Decisions settings to inspect this optional provider. The onboarding provider test does not exercise it.")
	}
	result.Steps = append(result.Steps, decision)
	s.logSteps(ctx, start, viewer, selected, settings.VerifiedAt, result.Steps, connection.OAuthMode)
	return result, ctx.Err()
}

func (s *OnboardingService) User(ctx context.Context) (UserOnboarding, error) {
	start := time.Now()
	actor, ok := requestctx.ActorFromContext(ctx)
	if !ok || actor.TeamID == uuid.Nil || actor.OwnerID == uuid.Nil {
		return UserOnboarding{}, httperr.New(httperr.AUTH_MISSING, "authenticated portal session required")
	}
	access := domain.MemoryCapabilities(actor.Grants, actor.AllowedSpaces)
	result := UserOnboarding{MemoryAccess: access, CanManageTeam: actor.Role == CredentialRoleManager}
	switch actor.AuthMethod {
	case "sso_session":
		result.Viewer = "sso"
		// SSO proves sign-in, not which credential screen owns administration.
		// Managers use team administration; eligible members use My credentials.
		result.CanManagePersonal = actor.Role == CredentialRoleMember
	case "api_key", "credential_session":
		result.Viewer = "key"
		result.CanRotateKey = actor.CredentialID != nil && hasCredentialScope(actor.Grants, CredentialScopeWrite)
	default:
		return UserOnboarding{}, httperr.New(httperr.FORBIDDEN, "portal credential or employee sign-in required")
	}
	key := onboardingStep("credential", true, "configured", "portal_key_authorized", "A valid portal key does not prove an MCP connection. Ask the administrator who issued your key about rotation.")
	if result.Viewer == "sso" {
		action := "Ask your private Control operator which credential actions your current role allows."
		switch {
		case result.CanManageTeam:
			action = "Use team administration to manage ordinary member credentials."
		case result.CanManagePersonal:
			action = "Use My credentials to manage your personal credentials."
		}
		key = onboardingStep("credential", true, "unverified", "signed_in_with_sso", action)
	} else if result.CanRotateKey {
		key.NextAction = "A valid portal key does not prove an MCP connection. Manage rotation in the existing credentials screen."
	}
	settings, connection, steps := s.connection(ctx)
	if s.Examples != nil {
		connection.Requests = s.Examples(ctx, actor.Grants, access.Private.Write)
	}
	result.Connection = connection
	result.Steps = append([]OnboardingStep{key}, steps...)
	result.Steps = append(result.Steps, s.employeeSignup(ctx, settings, result.Viewer == "sso"),
		onboardingStep("client_installation", false, "unverified", "installation_not_checked", "If you need to install a client, follow the instructions for the selected example. The portal does not verify installation."),
		onboardingStep("client", true, "unverified", "client_not_run", "Confirm tools/list and a real authorized operation in the client you intend to use."))
	s.logSteps(ctx, start, result.Viewer, actor.TeamID, settings.VerifiedAt, result.Steps, connection.OAuthMode)
	return result, ctx.Err()
}

func (s *OnboardingService) employeeSignup(ctx context.Context, settings OnboardingSettings, signedIn bool) OnboardingStep {
	if signedIn {
		return onboardingStep("employee_sso", false, "verified", "signed_in", "Employee sign-in is verified for this session. Credential actions depend on the current role.")
	}
	if settings.VerifiedAt.IsZero() || s.EmployeeSSO == nil {
		return onboardingStep("employee_sso", false, "unavailable", "employee_settings_unavailable", "If you do not have SSO, ask your private Control operator for setup help.")
	}
	providers, err := s.EmployeeSSO.ListEnabledProviders(ctx)
	switch {
	case err != nil:
		return onboardingStep("employee_sso", false, "unavailable", "provider_list_unavailable", "Ask your private Control operator to check employee sign-in settings.")
	case len(providers) == 0:
		return onboardingStep("employee_sso", false, "missing", "no_employee_provider", "If you do not have SSO, ask your private Control operator for a team credential.")
	case !s.EmployeeSSO.PortalBaseMatches(settings.PublicBaseURL):
		return onboardingStep("employee_sso", false, "unavailable", "portal_prefix_mismatch", "Ask your private Control operator to align the public base URL with the mounted user portal.")
	default:
		return onboardingStep("employee_sso", false, "configured", "employee_provider_available", "Employee sign-in is available but has not been established by this session.")
	}
}

func (s *OnboardingService) connection(ctx context.Context) (OnboardingSettings, OnboardingConnection, []OnboardingStep) {
	c := OnboardingConnection{Contract: domain.ContractVersion, OAuthMode: domain.OAuthAuthorityUnavailable, Requests: map[string]map[string]any{}}
	ingress := onboardingStep("ingress", true, "unavailable", "settings_unavailable", "Cannot verify current public settings. Ask the Control operator to check configuration and retry.")
	oauth := onboardingStep("oauth", false, "unavailable", "authority_unavailable", "Use a key once a safe resource is available, or ask the Control operator to check OAuth.")
	if s.Settings == nil {
		return OnboardingSettings{}, c, []OnboardingStep{ingress, oauth}
	}
	settings, err := s.Settings.ReadOnboardingSettings(ctx)
	if err != nil || settings.VerifiedAt.IsZero() {
		return OnboardingSettings{}, c, []OnboardingStep{ingress, oauth}
	}
	base, baseErr := domain.NormalizePublicBaseURL(settings.PublicBaseURL)
	mountMatches := false
	switch {
	case baseErr != nil:
		ingress = onboardingStep("ingress", true, "failed", "public_base_invalid", "Correct the public base URL in audited Control settings.")
	case base == "":
		ingress = onboardingStep("ingress", true, "unverified", "public_base_missing", "A key may use this browser's safe public origin and mount. Configure the public base for OAuth.")
		c.AllowBrowserKeyFallback = true
	default:
		parsed, _ := url.Parse(base) // NormalizePublicBaseURL has already parsed it.
		mount := strings.TrimSuffix(s.PortalMount, "/")
		mountMatches = parsed.Path == mount
		switch {
		case mountMatches:
			ingress = onboardingStep("ingress", true, "configured", "public_target_configured", "Verify that the client reaches this resource. Configuration does not prove external reachability.")
			c.Resource = OAuthCanonicalResource(base, domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault})
			c.NamedResource = OAuthCanonicalResource(base, domain.OAuthResourceTarget{Kind: domain.OAuthResourceAlias, Alias: OnboardingConnectionAlias})
		case mount == "":
			// A reverse proxy may strip the configured prefix before reaching a root-mounted server.
			c.Resource = OAuthCanonicalResource(base, domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault})
			ingress = onboardingStep("ingress", true, "unverified", "public_prefix_copy_only", "Use the configured MCP URL for manual setup. Verify that the reverse proxy removes the public prefix. Reachability is not verified.")
		default:
			ingress = onboardingStep("ingress", true, "failed", "portal_prefix_mismatch", "Align the public base prefix and the mounted user portal; copying is disabled.")
		}
	}
	if s.EmployeeSSO != nil {
		authority := s.EmployeeSSO.ResolveOAuthAuthority(ctx)
		c.OAuthMode = authority.Mode
		switch authority.Mode {
		case domain.OAuthAuthorityDormant:
			oauth = onboardingStep("oauth", false, "missing", OAuthAuthorityReasonPublicBaseURLMissing, "Configure the public base URL to enable built-in OAuth, or use a key.")
		case domain.OAuthAuthorityBuiltin, domain.OAuthAuthorityExternal:
			if !mountMatches || c.Resource == "" || base != authority.BaseURL {
				oauth = onboardingStep("oauth", false, "unavailable", "oauth_resource_unverified", "Configure and verify the public base and mount before using OAuth.")
			} else if authority.Mode == domain.OAuthAuthorityExternal {
				metadata, err := s.EmployeeSSO.OAuthProtectedResourceMetadata(ctx)
				if err != nil || len(metadata.AuthorizationServers) == 0 {
					oauth = onboardingStep("oauth", false, "unavailable", "oauth_discovery_unavailable", "Ask the Control operator to check protected-resource metadata before using OAuth.")
				} else {
					c.AllowOAuth = true
					oauth = onboardingStep("oauth", false, "configured", "external_authority_configured", "Use an access token from a configured issuer with the audience and scopes required by its Dense-Mem provider settings.")
				}
			} else {
				c.AllowOAuth = true
				oauth = onboardingStep("oauth", false, "configured", "builtin_authority_configured", "Authorize the exact resource and supply its access token. Confirm your real client scopes.")
			}
		case domain.OAuthAuthorityUnavailable:
			switch authority.ReasonCode {
			case OAuthAuthorityReasonProviderListUnavailable, OAuthAuthorityReasonExternalUnavailable, OAuthAuthorityReasonPublicBaseURLInvalid:
				oauth.Reason = authority.ReasonCode
			}
		}
	}
	return settings, c, []OnboardingStep{ingress, oauth}
}

// OnboardingConnectionAlias is a stable example, not an entitlement or team path.
const OnboardingConnectionAlias = "dense-mem-setup"

func (s *OnboardingService) logSteps(ctx context.Context, start time.Time, viewer string, selected uuid.UUID, checked time.Time, steps []OnboardingStep, mode domain.OAuthAuthorityMode) {
	for _, step := range steps {
		level := slog.LevelDebug
		if step.State == "unavailable" {
			level = slog.LevelWarn
		}
		s.log(ctx, level, start, viewer, selected, checked, step, mode)
	}
}

func (s *OnboardingService) log(ctx context.Context, level slog.Level, start time.Time, viewer string, selected uuid.UUID, checked time.Time, step OnboardingStep, mode domain.OAuthAuthorityMode) {
	if s.Logger == nil || !s.Logger.Enabled(ctx, level) {
		return
	}
	fields := []any{"event", "onboarding.status", "viewer", viewer, "step", step.ID, "expected", step.Required, "observed", step.State, "reason", step.Reason, "next_action", step.NextAction, "authority_mode", mode, "elapsed_ms", time.Since(start).Milliseconds()}
	if selected != uuid.Nil {
		fields = append(fields, "selected_team_id", selected.String())
	}
	if !checked.IsZero() {
		fields = append(fields, "settings_verified_at", checked)
	}
	s.Logger.Log(ctx, level, "onboarding.status", fields...)
}
