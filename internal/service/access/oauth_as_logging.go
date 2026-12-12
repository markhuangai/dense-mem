package access

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

// Built-in OAuth diagnostic stages (plan §5). Every adverse path logs one of
// these with a reason_code so log-only diagnosis can identify it.
const (
	oauthStageDCR           = "oauth_dcr"
	oauthStageCIMD          = "oauth_cimd"
	oauthStageAuthorizeInit = "oauth_authorize_init"
	oauthStageConsentAuth   = "oauth_consent_auth"
	oauthStageConsentOK     = "oauth_consent_approve"
	oauthStageConsentDeny   = "oauth_consent_deny"
	oauthStageTokenExchange = "oauth_token_exchange"
	oauthStageTokenRefresh  = "oauth_token_refresh"
	oauthStageRevoke        = "oauth_revoke"
	oauthStageBearer        = "mcp_oauth_auth"
	oauthStagePrune         = "oauth_prune"
)

// oauthReasonError attaches a diagnostic reason code to a transport-neutral
// sentinel without changing errors.Is classification.
type oauthReasonError struct {
	reason string
	err    error
}

func (e *oauthReasonError) Error() string { return e.err.Error() }
func (e *oauthReasonError) Unwrap() error { return e.err }

func oauthReason(err error, reason string) error {
	return &oauthReasonError{reason: reason, err: err}
}

// OAuthErrorReasonCode returns the diagnostic reason_code carried by a
// built-in OAuth error, or "" when the error carries none.
func OAuthErrorReasonCode(err error) string {
	var reasonErr *oauthReasonError
	if errors.As(err, &reasonErr) {
		return reasonErr.reason
	}
	var protocolErr *OAuthProtocolError
	if errors.As(err, &protocolErr) {
		return protocolErr.ReasonCode
	}
	var authorizeErr *OAuthAuthorizeError
	if errors.As(err, &authorizeErr) {
		return authorizeErr.ReasonCode
	}
	return ""
}

// withOAuthSecrets registers presented or minted secrets for redaction by the
// operator logger while keeping secrets registered by earlier middleware.
func withOAuthSecrets(ctx context.Context, secrets ...string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	values := requestctx.AuthenticationSecretsFromContext(ctx)
	added := false
	for _, secret := range secrets {
		if strings.TrimSpace(secret) != "" {
			values = append(values, secret)
			added = true
		}
	}
	if !added {
		return ctx
	}
	return requestctx.WithAuthenticationSecrets(ctx, values...)
}

func (s *OAuthASService) log(ctx context.Context, level slog.Level, message, stage string, attrs ...observability.LogAttr) {
	if s == nil || s.logger == nil {
		return
	}
	attrs = append([]observability.LogAttr{observability.String("stage", stage)}, attrs...)
	if contextual, ok := s.logger.(observability.ContextLogProvider); ok {
		contextual.LogContext(ctx, level, message, attrs...)
		return
	}
	if id := correlation.FromContext(ctx); id != "" {
		attrs = append(attrs, observability.CorrelationID(id))
	}
	switch {
	case level >= slog.LevelError:
		s.logger.Error(message, nil, attrs...)
	case level >= slog.LevelWarn:
		s.logger.Warn(message, attrs...)
	case level >= slog.LevelInfo:
		s.logger.Info(message, attrs...)
	default:
		s.logger.Debug(message, attrs...)
	}
}

func oauthReasonAttr(reason string) observability.LogAttr {
	return observability.String("reason_code", reason)
}

func oauthDurationAttr(started time.Time) observability.LogAttr {
	return observability.LogAttr{Key: "duration_ms", Value: time.Since(started).Milliseconds()}
}

// oauthRequestIDAttr identifies a pending request by a short hash of its
// secret request ID so logs never carry the bearer-like value itself.
func oauthRequestIDAttr(requestHash string) observability.LogAttr {
	if len(requestHash) > 16 {
		requestHash = requestHash[:16]
	}
	return observability.String("auth_request_id", requestHash)
}

func oauthUUIDAttr(key string, id uuid.UUID) observability.LogAttr {
	if id == uuid.Nil {
		return observability.String(key, "")
	}
	return observability.String(key, id.String())
}

func oauthOptionalUUIDAttrs(key string, id *uuid.UUID) []observability.LogAttr {
	if id == nil || *id == uuid.Nil {
		return nil
	}
	return []observability.LogAttr{observability.String(key, id.String())}
}

func oauthGrantLogAttrs(grant *domain.OAuthGrant) []observability.LogAttr {
	if grant == nil {
		return []observability.LogAttr{observability.Bool("grant_found", false)}
	}
	attrs := []observability.LogAttr{
		oauthUUIDAttr("grant_id", grant.ID),
		observability.String("oauth_client_id", grant.ClientID),
		oauthUUIDAttr("team_id", grant.Subject.TeamID),
		oauthUUIDAttr("profile_id", grant.Subject.OwnerID),
		observability.String("auth_source", grant.Subject.AuthSource),
		observability.String("resource", grant.Resource),
		{Key: "scopes", Value: append([]string(nil), grant.Scopes...)},
	}
	if grant.Subject.SSOProviderID != nil {
		// Same key and hash as SSO records, so the two join on the provider.
		attrs = append(attrs, ssoUUIDLogAttr("provider_id", *grant.Subject.SSOProviderID))
	}
	return attrs
}

func oauthRejectedGrantLogAttrs(grant *domain.OAuthGrant) []observability.LogAttr {
	if grant == nil {
		return nil
	}
	attrs := oauthGrantLogAttrs(grant)
	if grant.RevokedAt != nil && grant.RevokedReason != "" {
		attrs = append(attrs, observability.String("revocation_reason", grant.RevokedReason))
	}
	return attrs
}

// oauthExpiryCapAttr records the SSO entitlement expiry that bounded issued
// tokens, or "" when the standard TTLs applied.
func oauthExpiryCapAttr(expiryCap time.Time) observability.LogAttr {
	if expiryCap.IsZero() {
		return observability.String("entitlement_expires_at", "")
	}
	return observability.String("entitlement_expires_at", expiryCap.UTC().Format(time.RFC3339))
}

func oauthClientLogID(clientID string) observability.LogAttr {
	if validOAuthClientIDForLog(clientID) {
		return observability.String("oauth_client_id", clientID)
	}
	return observability.String("oauth_client_id_hash", ssoRedactedHash(clientID))
}

// validOAuthClientIDForLog admits only identifiers Dense-Mem can verify as
// well formed; anything else is logged as a hash.
func validOAuthClientIDForLog(clientID string) bool {
	if strings.HasPrefix(clientID, oauthDCRClientIDPrefix) {
		return validOAuthBase64URL(strings.TrimPrefix(clientID, oauthDCRClientIDPrefix), oauthDCRClientIDRandomLength)
	}
	_, err := validateCIMDClientID(clientID)
	return err == nil
}
