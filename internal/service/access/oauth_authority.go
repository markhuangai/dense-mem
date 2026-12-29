package access

import (
	"context"
	"errors"
	"log/slog"

	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
)

type OAuthTokenInvalidError struct{}

func (OAuthTokenInvalidError) Error() string { return "oauth access token invalid" }

type OAuthTokenExpiredError struct{}

func (OAuthTokenExpiredError) Error() string { return "oauth access token expired" }

type OAuthProviderUnavailableError struct{}

func (OAuthProviderUnavailableError) Error() string { return "oauth provider unavailable" }

var (
	ErrOAuthTokenInvalid        error = OAuthTokenInvalidError{}
	ErrOAuthTokenExpired        error = OAuthTokenExpiredError{}
	ErrOAuthProviderUnavailable error = OAuthProviderUnavailableError{}
)

var ErrOAuthAccessDenied = errors.New("oauth membership access denied")

// Authority reason codes reported by ResolveOAuthAuthority.
const (
	OAuthAuthorityReasonPublicBaseURLInvalid = "public_base_url_invalid"
	OAuthAuthorityReasonPublicBaseURLMissing = "public_base_url_missing"
	OAuthAuthorityReasonResolverUnavailable  = "authority_unavailable"
)

// ResolveOAuthAuthority is the single owner of MCP OAuth discovery authority
// (ADR 0024). Employee login providers never choose the issuer.
func (s *SSOService) ResolveOAuthAuthority(ctx context.Context) domain.OAuthAuthority {
	authority, _ := s.resolveOAuthAuthority(ctx)
	return authority
}

// resolveOAuthAuthority carries private read errors to the bearer gate. The
// public authority projection keeps its established mode and reason only.
func (s *SSOService) resolveOAuthAuthority(ctx context.Context) (domain.OAuthAuthority, error) {
	if s == nil {
		return domain.OAuthAuthority{Mode: domain.OAuthAuthorityUnavailable, ReasonCode: OAuthAuthorityReasonResolverUnavailable}, nil
	}
	cfg, err := s.runtimeConfig(ctx)
	if err == nil {
		err = cfg.RefreshError
	}
	if err != nil {
		s.warnOAuthAuthorityRuntimeConfig(ctx, err)
		return domain.OAuthAuthority{Mode: domain.OAuthAuthorityUnavailable, ReasonCode: OAuthAuthorityReasonPublicBaseURLInvalid}, err
	}
	if cfg.PublicBaseURL == "" {
		return domain.OAuthAuthority{Mode: domain.OAuthAuthorityDormant, ReasonCode: OAuthAuthorityReasonPublicBaseURLMissing}, nil
	}
	base, err := domain.NormalizePublicBaseURL(cfg.PublicBaseURL)
	if err != nil {
		s.warnOAuthAuthorityRuntimeConfig(ctx, err)
		return domain.OAuthAuthority{Mode: domain.OAuthAuthorityUnavailable, ReasonCode: OAuthAuthorityReasonPublicBaseURLInvalid}, nil
	}
	return domain.OAuthAuthority{Mode: domain.OAuthAuthorityBuiltin, BaseURL: base}, nil
}

// warnOAuthAuthorityRuntimeConfig keeps the cause of an unavailable authority,
// such as a stored PUBLIC_BASE_URL that no longer validates, visible at INFO.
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
