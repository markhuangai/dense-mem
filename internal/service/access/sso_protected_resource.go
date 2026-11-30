package access

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/url"
	"sort"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
)

var (
	ErrOAuthAccessDenied error = oauthAccessDeniedError{}
	ErrOAuthTeamRequired error = oauthTeamRequiredError{}
)

type oauthAccessDeniedError struct{}

func (oauthAccessDeniedError) Error() string { return "oauth membership access denied" }

type oauthTeamRequiredError struct{}

func (oauthTeamRequiredError) Error() string { return "oauth team selection required" }

type OAuthProtectedResourceMetadata struct {
	AuthorizationServers []string
	ScopesSupported      []string
}

type oauthProtectedResourceState struct {
	mu         sync.RWMutex
	validators map[string]oauthValidatorEntry
}

type oauthValidatorEntry struct {
	validator   *OAuthProtectedResourceValidator
	fingerprint [sha256.Size]byte
}

type oauthProviderSnapshot struct {
	profiles           []domain.OAuthProtectedResourceProfile
	providers          map[string]*domain.SSOProvider
	unavailableIssuers map[string]struct{}
	// invalidExternalCount counts enabled protected-resource providers whose
	// configuration fails validation, including providers with a blank issuer
	// that cannot appear in unavailableIssuers.
	invalidExternalCount int
	fingerprint          [sha256.Size]byte
}

// Authority reason codes reported by ResolveOAuthAuthority.
const (
	OAuthAuthorityReasonProviderListUnavailable = "provider_list_unavailable"
	OAuthAuthorityReasonExternalUnavailable     = "external_provider_unavailable"
	OAuthAuthorityReasonPublicBaseURLInvalid    = "public_base_url_invalid"
	OAuthAuthorityReasonPublicBaseURLMissing    = "public_base_url_missing"
	OAuthAuthorityReasonResolverUnavailable     = "authority_unavailable"
)

// ResolveOAuthAuthority is the single owner of MCP OAuth discovery authority
// (ADR 0024). Any configuration that cannot be resolved safely fails closed as
// unavailable; it never falls back to the built-in authorization server.
func (s *SSOService) ResolveOAuthAuthority(ctx context.Context) domain.OAuthAuthority {
	if s == nil {
		return domain.OAuthAuthority{Mode: domain.OAuthAuthorityUnavailable, ReasonCode: OAuthAuthorityReasonResolverUnavailable}
	}
	if s.repo != nil {
		snapshot, err := s.oauthProviderSnapshot(ctx)
		if err != nil {
			s.debugSSOFailure("oauth authority provider snapshot failed", err)
			return domain.OAuthAuthority{Mode: domain.OAuthAuthorityUnavailable, ReasonCode: OAuthAuthorityReasonProviderListUnavailable}
		}
		if len(snapshot.profiles) > 0 {
			authority := domain.OAuthAuthority{Mode: domain.OAuthAuthorityExternal}
			if cfg, err := s.runtimeConfig(ctx); err == nil {
				authority.BaseURL, _ = canonicalOAuthPublicBaseURL(cfg.MCPPublicBaseURL)
			}
			return authority
		}
		if len(snapshot.unavailableIssuers) > 0 || snapshot.invalidExternalCount > 0 {
			return domain.OAuthAuthority{Mode: domain.OAuthAuthorityUnavailable, ReasonCode: OAuthAuthorityReasonExternalUnavailable}
		}
	}
	cfg, err := s.runtimeConfig(ctx)
	if err != nil {
		s.warnOAuthAuthorityRuntimeConfig(ctx, err)
		return domain.OAuthAuthority{Mode: domain.OAuthAuthorityUnavailable, ReasonCode: OAuthAuthorityReasonPublicBaseURLInvalid}
	}
	if cfg.MCPPublicBaseURL == "" {
		return domain.OAuthAuthority{Mode: domain.OAuthAuthorityDormant, ReasonCode: OAuthAuthorityReasonPublicBaseURLMissing}
	}
	base, ok := canonicalOAuthPublicBaseURL(cfg.MCPPublicBaseURL)
	if !ok {
		return domain.OAuthAuthority{Mode: domain.OAuthAuthorityUnavailable, ReasonCode: OAuthAuthorityReasonPublicBaseURLInvalid}
	}
	return domain.OAuthAuthority{Mode: domain.OAuthAuthorityBuiltin, BaseURL: base}
}

// warnOAuthAuthorityRuntimeConfig keeps the cause of an unavailable authority,
// such as a stored MCP_PUBLIC_BASE_URL that no longer validates, visible at INFO.
func (s *SSOService) warnOAuthAuthorityRuntimeConfig(ctx context.Context, err error) {
	if s.logger == nil {
		return
	}
	attrs := []observability.LogAttr{
		observability.String("stage", "oauth_discovery"),
		observability.String("reason_code", OAuthAuthorityReasonPublicBaseURLInvalid),
		observability.String("error", err.Error()),
	}
	const message = "oauth authority runtime config failed"
	if contextual, ok := s.logger.(observability.ContextLogProvider); ok {
		contextual.LogContext(ctx, slog.LevelWarn, message, attrs...)
		return
	}
	if id := correlation.FromContext(ctx); id != "" {
		attrs = append(attrs, observability.CorrelationID(id))
	}
	s.logger.Warn(message, attrs...)
}

// canonicalOAuthPublicBaseURL applies the MCP_PUBLIC_BASE_URL rules used by
// RFC 9728 metadata: https, or http only for a loopback host; a host and no
// userinfo, query, fragment, opaque part, or escaped path. The result has no
// trailing slash.
func canonicalOAuthPublicBaseURL(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || parsed.Hostname() == "" || parsed.User != nil ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || parsed.Opaque != "" || parsed.RawPath != "" {
		return "", false
	}
	switch parsed.Scheme {
	case "https":
	case "http":
		host := parsed.Hostname()
		ip := net.ParseIP(host)
		if !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
			return "", false
		}
	default:
		return "", false
	}
	parsed.Path = strings.TrimSuffix(parsed.Path, "/")
	return parsed.String(), true
}

func IsJWTBearer(raw string) bool {
	parts := strings.Split(raw, ".")
	return len(parts) == 3 && parts[0] != "" && parts[1] != "" && parts[2] != ""
}

func (s *SSOService) MCPPublicBaseURL(ctx context.Context) (string, error) {
	cfg, err := s.runtimeConfig(ctx)
	if err != nil {
		s.debugSSOFailure("mcp public base url runtime config failed", err)
		return "", err
	}
	return cfg.MCPPublicBaseURL, nil
}

func (s *SSOService) AuthenticateOAuthBearer(ctx context.Context, raw string, pathTeamID *uuid.UUID) (*domain.AuthenticatedActor, error) {
	if s == nil || s.repo == nil || !IsJWTBearer(raw) {
		return nil, ErrOAuthTokenInvalid
	}
	token, err := parseOAuthAccessToken(raw)
	if err != nil {
		return nil, ErrOAuthTokenInvalid
	}
	snapshot, err := s.oauthProvidersForIssuer(ctx, token.issuer)
	if err != nil {
		return nil, err
	}
	if _, unavailable := snapshot.unavailableIssuers[token.issuer]; unavailable {
		return nil, ErrOAuthProviderUnavailable
	}
	if len(snapshot.profiles) == 0 {
		return nil, ErrOAuthTokenInvalid
	}

	validated, provider, err := s.validateOAuthBearer(ctx, token, snapshot)
	if err != nil {
		return nil, err
	}
	identitySubject, err := requiredExactOAuthString(token.claims, provider.IdentityClaim)
	if err != nil {
		return nil, err
	}
	identity, err := s.repo.GetIdentityByProviderSubject(ctx, provider.ID, identitySubject)
	if err != nil {
		return nil, err
	}
	if identity == nil || !identity.Active || identity.ProviderID != provider.ID || identity.Subject != identitySubject {
		return nil, ErrOAuthAccessDenied
	}

	memberships, err := s.repo.ListTeamMembershipsForIdentity(ctx, identity.ID)
	if err != nil {
		return nil, err
	}
	claimedTeamID, err := oauthValidatedTeamID(validated.Team)
	if err != nil {
		return nil, err
	}
	selected, err := selectOAuthMembership(memberships, pathTeamID, claimedTeamID)
	if err != nil {
		return nil, err
	}
	if selected.Membership.ActorIdentityID != identity.ID ||
		selected.Membership.TeamID != selected.Team.ID ||
		selected.Membership.SSOProviderID == nil ||
		*selected.Membership.SSOProviderID != provider.ID ||
		selected.Membership.SSOSubject != identity.Subject {
		return nil, ErrOAuthAccessDenied
	}

	membership, err := s.ValidateMembership(ctx, &selected.Membership)
	if err != nil {
		switch {
		case errors.Is(err, ErrSSOAccessDenied), errors.Is(err, ErrSSOProviderDisabled):
			return nil, ErrOAuthAccessDenied
		case errors.Is(err, ErrSSOEntitlementRefreshStale):
			return nil, ErrOAuthProviderUnavailable
		default:
			return nil, err
		}
	}
	membership.Grants = intersectOAuthGrants(validated.Scopes, membership.Grants)

	return &domain.AuthenticatedActor{
		Team: selected.Team,
		Identity: domain.ActorIdentity{
			ID:          identity.ID,
			Kind:        "human",
			DisplayName: identity.DisplayName,
		},
		Membership: *membership,
		OwnerID:    membership.OwnerID,
	}, nil
}

func (s *SSOService) OAuthProtectedResourceMetadata(ctx context.Context) (OAuthProtectedResourceMetadata, error) {
	if s == nil || s.repo == nil {
		return OAuthProtectedResourceMetadata{}, nil
	}
	snapshot, err := s.oauthProviderSnapshot(ctx)
	if err != nil {
		return OAuthProtectedResourceMetadata{}, err
	}
	// An invalid or ambiguous external provider makes the advertised issuer set
	// untrustworthy, so discovery fails closed even when other profiles are valid.
	if len(snapshot.unavailableIssuers) > 0 || snapshot.invalidExternalCount > 0 {
		return OAuthProtectedResourceMetadata{}, ErrOAuthProviderUnavailable
	}
	issuers := make(map[string]struct{}, len(snapshot.profiles))
	scopes := make(map[string]struct{})
	for _, profile := range snapshot.profiles {
		issuers[profile.Issuer] = struct{}{}
		for _, mapping := range profile.ProtectedResource.ScopeMappings {
			scopes[mapping.ExternalScope] = struct{}{}
		}
	}
	return OAuthProtectedResourceMetadata{
		AuthorizationServers: sortedOAuthKeys(issuers),
		ScopesSupported:      sortedOAuthKeys(scopes),
	}, nil
}

func (s *SSOService) oauthProviderSnapshot(ctx context.Context) (oauthProviderSnapshot, error) {
	providers, err := s.repo.ListEnabledProviders(ctx)
	if err != nil {
		return oauthProviderSnapshot{}, ErrOAuthProviderUnavailable
	}
	return validatedOAuthProviders(providers)
}

func (s *SSOService) oauthProvidersForIssuer(ctx context.Context, issuer string) (oauthProviderSnapshot, error) {
	providers, err := s.repo.ListEnabledOAuthIssuer(ctx, issuer)
	if err != nil {
		return oauthProviderSnapshot{}, ErrOAuthProviderUnavailable
	}
	return validatedOAuthProviders(providers)
}

func validatedOAuthProviders(providers []*domain.SSOProvider) (oauthProviderSnapshot, error) {
	profilesByIssuer := make(map[string]domain.OAuthProtectedResourceProfile, len(providers))
	byName := make(map[string]*domain.SSOProvider, len(providers))
	unavailableIssuers := make(map[string]struct{})
	invalidExternalCount := 0
	for _, provider := range providers {
		if provider == nil || provider.RetiredAt != nil || !provider.ProtectedResource.Enabled {
			continue
		}
		copyProvider := *provider
		if err := normalizeSSOProviderForWrite(&copyProvider); err != nil {
			invalidExternalCount++
			if issuer := strings.TrimSpace(provider.IssuerURL); issuer != "" {
				unavailableIssuers[issuer] = struct{}{}
				if existing, ok := profilesByIssuer[issuer]; ok {
					delete(byName, existing.Name)
					delete(profilesByIssuer, issuer)
				}
			}
			continue
		}
		profile := oauthProfileFromSSOProvider(&copyProvider)
		if _, unavailable := unavailableIssuers[profile.Issuer]; unavailable {
			continue
		}
		if existing, duplicated := profilesByIssuer[profile.Issuer]; duplicated {
			delete(byName, existing.Name)
			delete(profilesByIssuer, profile.Issuer)
			unavailableIssuers[profile.Issuer] = struct{}{}
			continue
		}
		profilesByIssuer[profile.Issuer] = profile
		byName[profile.Name] = &copyProvider
	}
	profiles := make([]domain.OAuthProtectedResourceProfile, 0, len(profilesByIssuer))
	for _, profile := range profilesByIssuer {
		profiles = append(profiles, profile)
	}
	if len(profiles) == 0 {
		return oauthProviderSnapshot{providers: byName, unavailableIssuers: unavailableIssuers, invalidExternalCount: invalidExternalCount}, nil
	}
	sort.Slice(profiles, func(i, j int) bool { return profiles[i].Name < profiles[j].Name })
	if _, err := validateOAuthProfiles(profiles); err != nil {
		return oauthProviderSnapshot{}, ErrOAuthProviderUnavailable
	}
	encoded, err := json.Marshal(profiles)
	if err != nil {
		return oauthProviderSnapshot{}, ErrOAuthProviderUnavailable
	}
	return oauthProviderSnapshot{
		profiles:             profiles,
		providers:            byName,
		unavailableIssuers:   unavailableIssuers,
		invalidExternalCount: invalidExternalCount,
		fingerprint:          sha256.Sum256(encoded),
	}, nil
}

func (s *SSOService) validateOAuthBearer(ctx context.Context, token parsedOAuthAccessToken, snapshot oauthProviderSnapshot) (*domain.OAuthValidatedToken, *domain.SSOProvider, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	s.oauth.mu.RLock()
	entry := s.oauth.validators[token.issuer]
	s.oauth.mu.RUnlock()
	if entry.validator == nil || entry.fingerprint != snapshot.fingerprint {
		s.oauth.mu.Lock()
		cached := s.oauth.validators[token.issuer]
		if cached.validator == nil || cached.fingerprint != snapshot.fingerprint {
			validator, err := NewOAuthProtectedResourceValidator(snapshot.profiles, OAuthProtectedResourceValidatorOptions{
				HTTPClient: s.httpClient, Now: s.now,
			})
			if err != nil {
				s.oauth.mu.Unlock()
				return nil, nil, ErrOAuthProviderUnavailable
			}
			// Share key material before publishing the new configuration snapshot.
			validator.retainCompatibleJWKS(cached.validator, token.issuer)
			if s.oauth.validators == nil {
				s.oauth.validators = make(map[string]oauthValidatorEntry)
			}
			if len(s.oauth.validators) >= domain.OAuthProtectedResourceMaximumProfiles {
				clear(s.oauth.validators)
			}
			cached = oauthValidatorEntry{validator: validator, fingerprint: snapshot.fingerprint}
			s.oauth.validators[token.issuer] = cached
		}
		entry = cached
		s.oauth.mu.Unlock()
	}
	validated, err := entry.validator.validateParsed(ctx, token)
	if err != nil {
		return nil, nil, err
	}
	provider := snapshot.providers[validated.ProfileName]
	if provider == nil || provider.IssuerURL != validated.Issuer {
		return nil, nil, ErrOAuthTokenInvalid
	}
	return validated, provider, nil
}

func oauthValidatedTeamID(raw string) (*uuid.UUID, error) {
	if raw == "" {
		return nil, nil
	}
	teamID, err := uuid.Parse(raw)
	if err != nil || teamID == uuid.Nil {
		return nil, ErrOAuthTokenInvalid
	}
	return &teamID, nil
}

func selectOAuthMembership(memberships []*domain.SSOTeamMembership, pathTeamID, claimedTeamID *uuid.UUID) (*domain.SSOTeamMembership, error) {
	if pathTeamID != nil && claimedTeamID != nil && *pathTeamID != *claimedTeamID {
		return nil, ErrOAuthAccessDenied
	}
	target := pathTeamID
	if target == nil {
		target = claimedTeamID
	}
	if target == nil {
		if len(memberships) == 0 {
			return nil, ErrOAuthAccessDenied
		}
		if len(memberships) != 1 {
			return nil, ErrOAuthTeamRequired
		}
		if memberships[0] == nil {
			return nil, ErrOAuthAccessDenied
		}
		return memberships[0], nil
	}
	for _, membership := range memberships {
		if membership != nil && membership.Team.ID == *target {
			return membership, nil
		}
	}
	return nil, ErrOAuthAccessDenied
}

func intersectOAuthGrants(mapped, membership []string) []string {
	membershipSet := make(map[string]struct{}, len(membership))
	for _, grant := range membership {
		membershipSet[grant] = struct{}{}
	}
	mappedSet := make(map[string]struct{}, len(mapped))
	for _, grant := range mapped {
		if _, ok := membershipSet[grant]; ok {
			mappedSet[grant] = struct{}{}
		}
	}
	result := make([]string, 0, len(mappedSet))
	for _, grant := range []string{CredentialScopeRead, CredentialScopeWrite, CredentialScopeFeedbackRead} {
		if _, ok := mappedSet[grant]; ok {
			result = append(result, grant)
		}
	}
	return result
}

func sortedOAuthKeys(values map[string]struct{}) []string {
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}
