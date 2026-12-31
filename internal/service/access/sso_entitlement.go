package access

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
)

type ssoEntitlementFailureDecision struct {
	Check   domain.SSOEntitlementCheck
	Outcome string
	Reason  string
}

func (e *ssoEntitlementFailureDecision) Error() string { return e.Reason }
func (e *ssoEntitlementFailureDecision) Unwrap() error { return ErrSSOEntitlementRefreshStale }

// WithRecallSSORecheck marks only a live recheck of an already authenticated
// Recall request. Normal sign-in, bearer admission and token issuance retain
// their existing stale/unavailable SSO classifications.
func WithRecallSSORecheck(ctx context.Context) context.Context {
	return accesscontract.WithSSORenewalRecheck(ctx)
}

func ssoRenewalInterruption(ctx context.Context, cause error) error {
	if errors.Is(cause, accesscontract.ErrSSOEntitlementSuperseded) ||
		errors.Is(cause, ErrSSOAccessDenied) || errors.Is(cause, ErrSSOProviderDisabled) {
		return nil
	}
	return accesscontract.SSORenewalRecheckInterruption(ctx, cause)
}

func ssoVerificationUnavailable(err error) bool {
	var decision *ssoEntitlementFailureDecision
	return errors.As(err, &decision) && decision.Outcome == "unavailable"
}

func ssoVerificationFailure(provider domain.SSOProvider, subject string, cache *domain.SSOEntitlementCache, outcome, reason string) error {
	check := domain.SSOEntitlementCheck{ProviderID: provider.ID, Subject: subject, AuthorityRevision: provider.AuthorityRevision, InteractiveOnly: !ssoBackgroundGroupRefreshConfigured(provider), Source: ssoProviderEntitlementSource(provider, cache)}
	if cache != nil {
		check.Order = cache.Check.Order
		check.ExpiresAt = cache.ExpiresAt
		check.StartedAt = cache.CheckedAt
	}
	return &ssoEntitlementFailureDecision{Check: check, Outcome: outcome, Reason: reason}
}
func ssoProviderEntitlementSource(provider domain.SSOProvider, cache *domain.SSOEntitlementCache) string {
	if provider.EntitlementLookup != nil && provider.EntitlementLookup.Mode != "" {
		return provider.EntitlementLookup.Mode
	}
	if cache != nil && cache.Error == "source=claims" {
		return "claims"
	}
	if provider.GroupsEndpoint != "" {
		return "groups_endpoint"
	}
	return "claims"
}

type ssoEntitlementSubject struct {
	ProviderID uuid.UUID
	IdentityID uuid.UUID
	TeamID     uuid.UUID
	Subject    string
	GroupID    string
}

func (s *SSOService) ValidateCredential(ctx context.Context, credential *domain.Credential) (*domain.Credential, error) {
	if credential == nil {
		s.debugSSOFailure("sso credential validation credential missing", ErrSSOAccessDenied, ssoCredentialLogAttrs(credential)...)
		return nil, ErrSSOAccessDenied
	}
	if credential.OwnerIdentityID == nil {
		return credential, nil
	}
	if credential.SSOProviderID == nil || strings.TrimSpace(credential.SSOSubject) == "" {
		s.debugSSOFailure("sso credential validation incomplete owner link", ErrSSOAccessDenied, ssoCredentialLogAttrs(credential)...)
		return nil, ErrSSOAccessDenied
	}

	entitlement, err := s.validateSSOEntitlement(ctx, ssoEntitlementSubject{
		ProviderID: *credential.SSOProviderID,
		IdentityID: *credential.OwnerIdentityID,
		TeamID:     credential.TeamID,
		Subject:    credential.SSOSubject,
		GroupID:    credential.SSOGroupID,
	}, ssoCredentialLogAttrs(credential))
	if err != nil {
		return nil, err
	}
	if entitlement != nil {
		credential.SSOCheck = entitlement.Check
	}
	if entitlement != nil && (entitlement.Check == nil || !entitlement.Check.Directory) {
		credential.Scopes = intersectSSOGrants(credential.Scopes, entitlement.Scopes)
		credential.Role = restrictedSSORole(credential.Role, entitlement.Role)
		credential.SSOGroupID = entitlement.GroupID
	}
	current, err := s.repo.GetSSOOwnedCredentialByID(ctx, credential.TeamID, *credential.OwnerIdentityID, credential.ID)
	if err != nil {
		return nil, err
	}
	if current == nil || credential.KeyRevision != current.KeyRevision || credential.ReadRevision != current.ReadRevision ||
		credential.OwnerMembershipID != current.OwnerMembershipID {
		return nil, ErrSSOAccessDenied
	}
	credential.Scopes = intersectSSOGrants(credential.Scopes, current.EffectiveMemoryGrants)
	if !hasCredentialScope(credential.Scopes, CredentialScopeRead) {
		return nil, ErrSSOAccessDenied
	}
	credential.EffectiveMemoryGrants = append([]string(nil), credential.Scopes...)
	if credential.SSOCheck != nil {
		credential.SSOCheck.IdentityID = *credential.OwnerIdentityID
		credential.SSOCheck.TeamID = credential.TeamID
		credential.SSOCheck.Scopes = append([]string(nil), credential.Scopes...)
	}
	credential.SSOEntitlementStatus = "active"
	return credential, nil
}

func (s *SSOService) ValidateMembership(ctx context.Context, membership *domain.Membership) (*domain.Membership, error) {
	if membership == nil || membership.SSOProviderID == nil || membership.ActorIdentityID == uuid.Nil || strings.TrimSpace(membership.SSOSubject) == "" {
		s.debugSSOFailure("sso membership validation incomplete membership", ErrSSOAccessDenied, ssoMembershipLogAttrs(membership)...)
		return nil, ErrSSOAccessDenied
	}
	entitlement, err := s.validateSSOEntitlement(ctx, ssoEntitlementSubject{
		ProviderID: *membership.SSOProviderID,
		IdentityID: membership.ActorIdentityID,
		TeamID:     membership.TeamID,
		Subject:    membership.SSOSubject,
		GroupID:    membership.SSOGroupID,
	}, ssoMembershipLogAttrs(membership))
	if err != nil {
		return nil, err
	}
	if entitlement != nil {
		membership.SSOCheck = entitlement.Check
	}
	if entitlement != nil && (entitlement.Check == nil || !entitlement.Check.Directory) {
		membership.Grants = intersectSSOGrants(membership.Grants, entitlement.Scopes)
		membership.Role = restrictedSSORole(membership.Role, entitlement.Role)
		membership.SSOGroupID = entitlement.GroupID
	}
	if !hasCredentialScope(membership.Grants, CredentialScopeRead) {
		return nil, ErrSSOAccessDenied
	}
	if membership.SSOCheck != nil {
		membership.SSOCheck.IdentityID = membership.ActorIdentityID
		membership.SSOCheck.TeamID = membership.TeamID
		membership.SSOCheck.Scopes = append([]string(nil), membership.Grants...)
	}
	membership.SSOEntitlementStatus = "active"
	return membership, nil
}

func (s *SSOService) validateSSOEntitlement(ctx context.Context, subject ssoEntitlementSubject, attrs []observability.LogAttr) (*teamEntitlement, error) {
	provider, err := s.repo.GetProvider(ctx, subject.ProviderID)
	if err != nil {
		s.debugSSOFailure("sso entitlement provider lookup failed", err, attrs...)
		return nil, err
	}
	if provider == nil || !provider.Enabled || provider.RetiredAt != nil {
		s.debugSSOProviderFailure("sso entitlement provider disabled", ErrSSOProviderDisabled, provider, attrs...)
		return nil, ErrSSOProviderDisabled
	}
	directoryAuthority, err := s.repo.DirectoryAuthorityActive(ctx, provider.ID)
	if err != nil {
		s.debugSSOProviderFailure("sso entitlement directory authority lookup failed", err, provider, attrs...)
		return nil, err
	}
	if directoryAuthority {
		entitled, err := s.repo.DirectoryMembershipEntitled(ctx, provider.ID, subject.IdentityID, subject.TeamID, subject.GroupID)
		if err != nil {
			s.debugSSOProviderFailure("sso entitlement directory membership lookup failed", err, provider, attrs...)
			return nil, err
		}
		if !entitled {
			s.debugSSOProviderFailure("sso entitlement directory membership missing", ErrSSOAccessDenied, provider, attrs...)
			return nil, ErrSSOAccessDenied
		}
		return &teamEntitlement{Check: &domain.SSOEntitlementCheck{ProviderID: provider.ID, Subject: subject.Subject, AuthorityRevision: provider.AuthorityRevision, Directory: true, Source: "directory"}}, nil
	}

	cache, err := s.repo.GetEntitlementCache(ctx, provider.ID, subject.Subject)
	if err != nil {
		s.debugSSOProviderFailure("sso entitlement cache lookup failed", err, provider, attrs...)
		return nil, err
	}
	s.traceEntitlementStep(ctx, *provider, subject.Subject, "cache_read")
	now := s.now()
	renewable := ssoBackgroundGroupRefreshConfigured(*provider)
	if cache == nil || !cache.ExpiresAt.After(now) || cache.Check.AuthorityRevision != provider.AuthorityRevision {
		if !renewable {
			return nil, ssoVerificationFailure(*provider, subject.Subject, cache, "expired", "interactive_evidence_expired")
		}
		s.traceEntitlementStep(ctx, *provider, subject.Subject, "lookup_required")
		previousStatus := "missing"
		if cache != nil {
			previousStatus = cache.Status
		}
		runtime, err := s.runtimeConfig(ctx)
		if err != nil {
			return nil, err
		}
		check, err := s.repo.StartEntitlementCheck(ctx, domain.SSOEntitlementCheck{ProviderID: provider.ID, Subject: subject.Subject, AuthorityRevision: provider.AuthorityRevision, StartedAt: now})
		if err != nil {
			if stopped := ssoRenewalInterruption(ctx, err); stopped != nil {
				return nil, stopped
			}
			return nil, ssoVerificationFailure(*provider, subject.Subject, cache, "unavailable", "entitlement_check_unavailable")
		}
		providerCtx, cancel := s.providerContext(ctx, runtime)
		groups, complete, lookupErr := s.groupSnapshot(providerCtx, runtime, *provider, subject.Subject, "")
		check.CompleteGroups = complete
		stopped := ssoRenewalInterruption(providerCtx, lookupErr)
		cancel()
		if stopped != nil {
			// No verdict was made. In particular, do not persist a provider
			// outage based on the optional Recall deadline.
			return nil, stopped
		}
		mappingCount := 0
		var effectiveScopes []string
		status, reason := "active", "verified"
		ttl := runtime.EntitlementCacheTTL
		if lookupErr != nil {
			var upstream *accesscontract.SSOLookupError
			if errors.As(lookupErr, &upstream) && upstream.Denied {
				status = "denied"
				reason = upstream.Reason
			} else {
				status = "error"
				reason = ssoLookupFailureReason(lookupErr)
				if ttl > 30*time.Second {
					ttl = 30 * time.Second
				}
			}
		} else {
			mappings, err := s.repo.ListMappingsForGroups(ctx, provider.ID, groups)
			if err != nil {
				return nil, err
			}
			mappingCount = len(mappings)
			if entitlement, ok := mergedEntitlementForTeam(mappings, subject.TeamID); ok {
				effectiveScopes = entitlement.Scopes
			}
			if len(mappings) == 0 {
				status = "denied"
				reason = "mapping_missing"
			}
		}
		check.ExpiresAt = s.now().Add(ttl)
		cache = &domain.SSOEntitlementCache{ProviderID: provider.ID, Subject: subject.Subject, Groups: groups, Status: status, CheckedAt: check.StartedAt, ExpiresAt: check.ExpiresAt, Error: reason, Check: check}
		if err := s.repo.SetEntitlementCache(ctx, *cache); err != nil {
			reason := "cache_store_unavailable"
			if errors.Is(err, accesscontract.ErrSSOEntitlementSuperseded) {
				reason = "superseded"
			}
			s.logEntitlementCheck(ctx, *provider, *cache, reason)
			// A matching cache-write interruption is not a new verdict, but
			// it must not hide a prior outage or loss of this team's read.
			if status == "active" && hasCredentialScope(effectiveScopes, CredentialScopeRead) {
				if stopped := ssoRenewalInterruption(ctx, err); stopped != nil {
					return nil, stopped
				}
			}
			return nil, ssoVerificationFailure(*provider, subject.Subject, cache, "unavailable", reason)
		}
		s.logEntitlementCheck(ctx, *provider, *cache, reason, observability.String("cache_result", "miss"), observability.String("previous_cache_status", previousStatus), observability.Int("mapping_count", mappingCount), observability.String("selected_team_id", subject.TeamID.String()), observability.LogAttr{Key: "effective_scopes", Value: effectiveScopes})
		if logger, ok := s.logger.(observability.ContextLogProvider); ok {
			if status == "error" && previousStatus != "error" {
				logger.WarnContext(ctx, "sso_entitlement_degraded", append(attrs, observability.String("reason_code", reason), observability.String("next_action", ssoLookupNextAction(reason)))...)
			}
			if status == "active" && previousStatus == "error" {
				logger.InfoContext(ctx, "sso_entitlement_recovered", append(attrs, observability.String("entitlement_source", ssoProviderEntitlementSource(*provider, cache)), observability.String("next_action", "continue"))...)
			}
		}
	} else {
		s.traceEntitlementStep(ctx, *provider, subject.Subject, "cache_hit")
	}
	if cache.Status == "error" {
		if !renewable {
			return nil, ssoVerificationFailure(*provider, subject.Subject, cache, "expired", "interactive_evidence_expired")
		}
		return nil, ssoVerificationFailure(*provider, subject.Subject, cache, "unavailable", cache.Error)
	}
	if cache.Status != "active" {
		return nil, ErrSSOAccessDenied
	}
	mappings, err := s.repo.ListMappingsForGroups(ctx, provider.ID, cache.Groups)
	if err != nil {
		s.debugSSOProviderFailure("sso entitlement cached mapping lookup failed", err, provider, append(attrs, observability.Int("group_count", len(cache.Groups)))...)
		return nil, err
	}
	entitlement, ok := mergedEntitlementForTeam(mappings, subject.TeamID)
	if !ok {
		s.debugSSOProviderFailure("sso entitlement team mapping missing", ErrSSOAccessDenied, provider, append(attrs, observability.Int("mapping_count", len(mappings)))...)
		return nil, ErrSSOAccessDenied
	}
	check := cache.Check
	check.ProviderID = provider.ID
	check.Subject = subject.Subject
	check.ExpiresAt = cache.ExpiresAt
	check.InteractiveOnly = !renewable
	check.Source = ssoProviderEntitlementSource(*provider, cache)
	if !check.ExpiresAt.After(s.now()) {
		return nil, ssoVerificationFailure(*provider, subject.Subject, cache, "unavailable", "entitlement_check_expired")
	}
	entitlement.Check = &check
	return &entitlement, nil
}

// SSOEntitlementRenewal describes how a subject's cached SSO entitlement is
// renewed once it expires.
type SSOEntitlementRenewal struct {
	// InteractiveOnly is true when only an interactive SSO login can renew the
	// entitlement: the provider has no active directory authority and cannot
	// refresh groups without the user's access token.
	InteractiveOnly bool
	// ExpiresAt is the expiry of an active cached entitlement; zero when the
	// entitlement is directory-managed or no active cache exists.
	ExpiresAt time.Time
	// RefreshFailed is true when the cache records a failed background renewal.
	RefreshFailed bool
}

// EntitlementRenewal reports how the entitlement for (providerID, subject)
// renews. It mirrors validateSSOEntitlement: directory authority needs no
// cache; otherwise an expired cache is renewed through resolveGroups without
// a user token, which succeeds only for a custom resolver or a groups endpoint
// with client credentials. A denied cache is ErrSSOAccessDenied.
func (s *SSOService) EntitlementRenewal(ctx context.Context, providerID uuid.UUID, subject string) (SSOEntitlementRenewal, error) {
	if s == nil || s.repo == nil || providerID == uuid.Nil || strings.TrimSpace(subject) == "" {
		return SSOEntitlementRenewal{}, ErrSSOAccessDenied
	}
	provider, err := s.repo.GetProvider(ctx, providerID)
	if err != nil {
		return SSOEntitlementRenewal{}, err
	}
	if provider == nil || !provider.Enabled || provider.RetiredAt != nil {
		return SSOEntitlementRenewal{}, ErrSSOProviderDisabled
	}
	directoryAuthority, err := s.repo.DirectoryAuthorityActive(ctx, provider.ID)
	if err != nil {
		return SSOEntitlementRenewal{}, err
	}
	if directoryAuthority {
		return SSOEntitlementRenewal{}, nil
	}
	renewal := SSOEntitlementRenewal{InteractiveOnly: !ssoBackgroundGroupRefreshConfigured(*provider)}
	cache, err := s.repo.GetEntitlementCache(ctx, provider.ID, subject)
	if err != nil {
		return SSOEntitlementRenewal{}, err
	}
	switch {
	case cache == nil:
	case cache.Check.AuthorityRevision != provider.AuthorityRevision:
		renewal.RefreshFailed = !renewal.InteractiveOnly
	case cache.Status == "active":
		renewal.ExpiresAt = cache.ExpiresAt
	case cache.Status == "error":
		renewal.RefreshFailed = true
	default:
		return SSOEntitlementRenewal{}, ErrSSOAccessDenied
	}
	return renewal, nil
}

func intersectSSOGrants(maximum, entitled []string) []string {
	allowed := make(map[string]struct{}, len(entitled))
	for _, grant := range entitled {
		allowed[grant] = struct{}{}
	}
	result := make([]string, 0, len(maximum))
	for _, grant := range maximum {
		if _, ok := allowed[grant]; ok {
			result = append(result, grant)
		}
	}
	return result
}

func restrictedSSORole(maximum, entitled string) string {
	if maximum == CredentialRoleManager && entitled == CredentialRoleManager {
		return CredentialRoleManager
	}
	return CredentialRoleMember
}
