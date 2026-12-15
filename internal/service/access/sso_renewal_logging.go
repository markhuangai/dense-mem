package access

import (
	"context"
	"errors"
	"strings"
	"time"

	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
)

func ssoLookupFailureReason(err error) string {
	var upstream *accesscontract.SSOLookupError
	if errors.As(err, &upstream) {
		return upstream.Reason
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "lookup_timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "lookup_cancelled"
	}
	if errors.Is(err, ErrSSOGroupRefreshUnavailable) {
		return "service_credential_unavailable"
	}
	return "lookup_unavailable"
}

func (s *SSOService) logEntitlementCheck(ctx context.Context, provider domain.SSOProvider, cache domain.SSOEntitlementCache, reason string, extra ...observability.LogAttr) {
	logger, ok := s.logger.(observability.ContextLogProvider)
	if !ok {
		return
	}
	source := "groups_endpoint"
	if provider.EntitlementLookup != nil && provider.EntitlementLookup.Mode != "" {
		source = provider.EntitlementLookup.Mode
	}
	attrs := append(ssoProviderLogAttrs(&provider), ssoHashLogAttr("subject", cache.Subject), observability.String("entitlement_source", source), observability.String("outcome", cache.Status), observability.String("reason_code", reason), observability.Int("group_count", len(cache.Groups)), observability.String("checked_at", cache.CheckedAt.UTC().Format(time.RFC3339Nano)), observability.String("entitlement_expires_at", cache.ExpiresAt.UTC().Format(time.RFC3339Nano)), observability.Int("authority_revision", int(provider.AuthorityRevision)), observability.Int("check_order", int(cache.Check.Order)), observability.Int("elapsed_ms", int(time.Since(cache.CheckedAt).Milliseconds())))
	attrs = append(attrs, extra...)
	if reason == "superseded" {
		logger.WarnContext(ctx, "sso_entitlement_checked", append(attrs, observability.String("next_action", "retry"), observability.String("transaction_outcome", "discarded"))...)
		return
	}
	if reason == "cache_store_unavailable" {
		logger.ErrorContext(ctx, "sso_entitlement_checked", nil, append(attrs, observability.String("next_action", "retry"), observability.String("transaction_outcome", "rolled_back"))...)
		return
	}
	if cache.Status == "error" {
		logger.ErrorContext(ctx, "sso_entitlement_checked", nil, append(attrs, observability.String("next_action", ssoLookupNextAction(reason)), observability.String("retry_at", cache.ExpiresAt.UTC().Format(time.RFC3339Nano)))...)
		return
	}
	logger.InfoContext(ctx, "sso_entitlement_checked", append(attrs, observability.String("next_action", map[bool]string{true: "continue", false: "check_role_mapping"}[cache.Status == "active"]))...)
}

func ssoLookupNextAction(reason string) string {
	switch reason {
	case "service_credential_unavailable", "service_authentication_failed", "service_permission_denied":
		return "fix_service_credentials"
	case "lookup_api_unsupported":
		return "check_provider_api"
	default:
		return "retry"
	}
}
func (s *SSOService) warnUnboundSSOEndpoint(ctx context.Context, provider domain.SSOProvider) {
	if provider.GroupsEndpoint == "" || ssoSubjectBoundEndpoint(provider.GroupsEndpoint) || provider.ClientSecretEnv == "" || len(provider.GroupsScopes) == 0 {
		return
	}
	if logger, ok := s.logger.(observability.ContextLogProvider); ok {
		logger.WarnContext(ctx, "sso_renewal_requires_login", append(ssoProviderLogAttrs(&provider), observability.String("reason_code", "groups_endpoint_not_subject_bound"), observability.String("next_action", "configure_subject_bound_lookup"))...)
	}
}
func (s *SSOService) logSSOProviderChange(ctx context.Context, provider domain.SSOProvider, operation string, err error) {
	logger, ok := s.logger.(observability.ContextLogProvider)
	if !ok {
		return
	}
	attrs := append(ssoProviderLogAttrs(&provider), observability.String("operation", operation), observability.LogAttr{Key: "setting_names", Value: []string{"identity", "membership_source", "protected_resource", "enabled"}}, observability.Int("authority_revision", int(provider.AuthorityRevision)), observability.Int("invalidated_cache_count", int(provider.InvalidatedEntitlements)))
	if err != nil {
		var invalid *domain.SSOConfigurationError
		if errors.As(err, &invalid) || strings.HasPrefix(err.Error(), "sso ") || strings.HasPrefix(err.Error(), "OAuth ") {
			logger.WarnContext(ctx, "sso_provider_change", append(attrs, observability.String("reason_code", "configuration_invalid"), observability.String("transaction_outcome", "rejected"))...)
		} else {
			logger.ErrorContext(ctx, "sso_provider_change", nil, append(attrs, observability.String("reason_code", "provider_write_unavailable"), observability.String("transaction_outcome", "failed"))...)
		}
		return
	}
	logger.InfoContext(ctx, "sso_provider_change", append(attrs, observability.String("transaction_outcome", "committed"))...)
	s.warnUnboundSSOEndpoint(ctx, provider)
}
func (s *SSOService) traceEntitlementStep(ctx context.Context, provider domain.SSOProvider, subject, step string) {
	if logger, ok := s.logger.(observability.ContextLogProvider); ok {
		logger.TraceContext(ctx, "sso_entitlement_step", append(ssoProviderLogAttrs(&provider), ssoHashLogAttr("subject", subject), observability.String("step", step))...)
	}
}

func (s *SSOService) logSessionReplacement(ctx context.Context, attempt sessionReconciliation, started time.Time, reason, action string) {
	logger, ok := s.logger.(observability.ContextLogProvider)
	if !ok {
		return
	}
	attrs := append(ssoSessionLogAttrs(&attempt.selected), attempt.details...)
	attrs = append(attrs, observability.Int("attempt", attempt.number), observability.Int("pass", attempt.pass), ssoUUIDLogAttr("target_team_id", attempt.target), observability.String("reason_code", reason), observability.String("next_action", action), observability.Int("elapsed_ms", int(time.Since(started).Milliseconds())))
	const event = "sso_session_reconciliation"
	switch reason {
	case "revalidated":
		logger.InfoContext(ctx, event, attrs...)
	case "superseded", "denied", "selection_changed", "cancelled":
		logger.WarnContext(ctx, event, attrs...)
	default:
		logger.ErrorContext(ctx, event, nil, attrs...)
	}
}
