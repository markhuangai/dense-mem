package access

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/oauth2"

	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
)

const (
	oauthPKCEVerifierMinLength = 43
	oauthPKCEVerifierMaxLength = 128
)

// errOAuthIssuancePrecheck ends the read-only first pass of a code redemption
// or refresh rotation. The store rolls back on any validate error, so the first
// pass only reads the locked row; live revalidation and the SSO entitlement
// expiry cap are then computed outside the transaction before the second pass.
var errOAuthIssuancePrecheck = errors.New("oauth issuance precheck")

func oauthInvalidGrant(description, reason string) *OAuthProtocolError {
	return newOAuthProtocolError(http.StatusBadRequest, "invalid_grant", description, reason)
}

func oauthInvalidTarget(reason string) *OAuthProtocolError {
	return newOAuthProtocolError(http.StatusBadRequest, "invalid_target", "resource must equal the authorized Dense-Mem MCP URL", reason)
}

func oauthTemporarilyUnavailable(reason string) *OAuthProtocolError {
	return newOAuthProtocolError(http.StatusServiceUnavailable, "temporarily_unavailable", "authorization server is temporarily unavailable", reason)
}

// validPKCEVerifier enforces RFC 7636 §4.1: 43..128 unreserved characters.
func validPKCEVerifier(verifier string) bool {
	if len(verifier) < oauthPKCEVerifierMinLength || len(verifier) > oauthPKCEVerifierMaxLength {
		return false
	}
	for i := 0; i < len(verifier); i++ {
		c := verifier[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_' || c == '~') {
			return false
		}
	}
	return true
}

// oauthTokenResource validates an optional RFC 8707 resource on /oauth/token.
// The returned value is "" when the parameter was omitted.
func oauthTokenResource(baseURL string, values []string) (string, *OAuthProtocolError) {
	if len(values) == 0 {
		return "", nil
	}
	resource, ok := oauthRequestedResource(baseURL, values)
	if !ok {
		return "", oauthInvalidTarget("invalid_target")
	}
	return resource, nil
}

type oauthIssuedTokens struct {
	access    string
	refresh   string
	expiresIn int64
	issue     OAuthTokenIssue
}

// mintTokens creates a token pair. A non-zero expiryCap bounds the access
// token, refresh token, and grant expiry; the standard TTLs apply otherwise.
func (s *OAuthASService) mintTokens(now time.Time, grantID uuid.UUID, scopes []string, expiryCap time.Time) (oauthIssuedTokens, error) {
	// The cap is compared with the issuance time, not the earlier live check,
	// so a cap reached in between rejects instead of minting expired tokens.
	if !expiryCap.IsZero() && expiryCap.Sub(now) < time.Second {
		return oauthIssuedTokens{}, oauthSSOEntitlementStale()
	}
	capped := func(ttl time.Duration) time.Time {
		at := now.Add(ttl)
		if !expiryCap.IsZero() && expiryCap.Before(at) {
			return expiryCap
		}
		return at
	}
	accessExpiresAt := capped(domain.OAuthAccessTokenTTL)
	refreshExpiresAt := capped(domain.OAuthRefreshTokenTTL)
	accessBody, err := secureRandomToken(oauthSecretRandomBytes)
	if err != nil {
		return oauthIssuedTokens{}, fmt.Errorf("generate access token: %w", err)
	}
	refreshBody, err := secureRandomToken(oauthSecretRandomBytes)
	if err != nil {
		return oauthIssuedTokens{}, fmt.Errorf("generate refresh token: %w", err)
	}
	access := domain.OAuthAccessTokenPrefix + accessBody
	refresh := domain.OAuthRefreshTokenPrefix + refreshBody
	return oauthIssuedTokens{
		access:    access,
		refresh:   refresh,
		expiresIn: int64(accessExpiresAt.Sub(now) / time.Second),
		issue: OAuthTokenIssue{
			GrantID: grantID,
			AccessToken: domain.OAuthAccessToken{
				TokenHash: HashSSOToken(access),
				GrantID:   grantID,
				ExpiresAt: accessExpiresAt,
				CreatedAt: now,
			},
			RefreshToken: domain.OAuthRefreshToken{
				ID:        uuid.New(),
				TokenHash: HashSSOToken(refresh),
				GrantID:   grantID,
				ExpiresAt: refreshExpiresAt,
				CreatedAt: now,
			},
			GrantExpiresAt: refreshExpiresAt,
			Scopes:         scopes,
		},
	}, nil
}

func oauthTokenResponse(tokens oauthIssuedTokens, scopes []string) *OAuthTokenResponse {
	return &OAuthTokenResponse{
		AccessToken:  tokens.access,
		TokenType:    "Bearer",
		ExpiresIn:    tokens.expiresIn,
		RefreshToken: tokens.refresh,
		Scope:        strings.Join(scopes, " "),
	}
}

// ExchangeToken implements the /oauth/token authorization_code and
// refresh_token grants for public PKCE clients.
func (s *OAuthASService) ExchangeToken(ctx context.Context, req OAuthTokenRequest) (*OAuthTokenResponse, error) {
	ctx = withOAuthSecrets(ctx, req.Code, req.CodeVerifier, req.RefreshToken)
	authority, err := s.builtinAuthority(ctx)
	if err != nil {
		return nil, err
	}
	switch req.GrantType {
	case oauthGrantAuthorizationCode:
		return s.exchangeAuthorizationCode(ctx, authority, req)
	case oauthGrantRefreshToken:
		return s.refreshTokens(ctx, authority, req)
	case "":
		return nil, s.rejectToken(ctx, oauthStageTokenExchange, req, nil, oauthInvalidRequest("grant_type is required", "grant_type_missing"))
	default:
		return nil, s.rejectToken(ctx, oauthStageTokenExchange, req, nil,
			newOAuthProtocolError(http.StatusBadRequest, "unsupported_grant_type", "grant_type must be authorization_code or refresh_token", "unsupported_grant_type"))
	}
}

func (s *OAuthASService) exchangeAuthorizationCode(ctx context.Context, authority domain.OAuthAuthority, req OAuthTokenRequest) (*OAuthTokenResponse, error) {
	const stage = oauthStageTokenExchange
	switch {
	case req.ClientID == "":
		return nil, s.rejectToken(ctx, stage, req, nil, oauthInvalidRequest("client_id is required", "client_id_missing"))
	case !validOAuthBase64URL(req.Code, oauthSecretLength):
		return nil, s.rejectToken(ctx, stage, req, nil, oauthInvalidGrant("authorization code is invalid", "code_invalid"))
	case !validPKCEVerifier(req.CodeVerifier):
		return nil, s.rejectToken(ctx, stage, req, nil, oauthInvalidRequest("code_verifier must be 43 to 128 unreserved characters", "pkce_verifier_invalid"))
	}
	requestedResource, resourceErr := oauthTokenResource(authority.BaseURL, req.Resources)
	if resourceErr != nil {
		return nil, s.rejectToken(ctx, stage, req, nil, resourceErr)
	}

	verifierChallenge := oauth2.S256ChallengeFromVerifier(req.CodeVerifier)
	checkCode := func(code domain.OAuthAuthorizationCode) error {
		_, supported := ParseOAuthResource(authority.BaseURL, code.Resource)
		switch {
		case code.ClientID != req.ClientID:
			return oauthInvalidGrant("authorization code was not issued to this client", "client_mismatch")
		case code.CodeChallengeMethod != domain.OAuthCodeChallengeS256 ||
			subtle.ConstantTimeCompare([]byte(verifierChallenge), []byte(code.CodeChallenge)) != 1:
			return oauthInvalidGrant("code_verifier does not match the code challenge", "pkce_mismatch")
		case req.RedirectURIPresent && req.RedirectURI != code.RedirectURI:
			return oauthInvalidGrant("redirect_uri does not match the authorization request", "redirect_mismatch")
		case !supported:
			return oauthInvalidGrant("the authorized resource is no longer available", "resource_retired")
		case requestedResource != "" && requestedResource != code.Resource:
			return oauthInvalidTarget("resource_mismatch")
		case !code.Subject.Valid() || len(code.Scopes) == 0:
			return oauthInvalidGrant("authorization code is invalid", "code_invalid")
		}
		return nil
	}

	// First pass: validate and read the locked code without redeeming it. A
	// replayed code still revokes its grant family here.
	codeHash := HashSSOToken(req.Code)
	var snapshot domain.OAuthAuthorizationCode
	locked, err := s.store.RedeemAuthorizationCode(ctx, codeHash, s.now(), func(code domain.OAuthAuthorizationCode) error {
		if err := checkCode(code); err != nil {
			return err
		}
		snapshot = code
		snapshot.Scopes = append([]string(nil), code.Scopes...)
		return errOAuthIssuancePrecheck
	}, OAuthTokenIssue{})
	if !errors.Is(err, errOAuthIssuancePrecheck) {
		if err == nil {
			return nil, fmt.Errorf("authorization code precheck unexpectedly issued a grant")
		}
		return nil, s.tokenStoreError(ctx, stage, req, locked, err)
	}

	// Revalidate the subject live and derive the SSO entitlement expiry cap
	// outside the store transaction.
	pending := domain.OAuthGrant{ClientID: snapshot.ClientID, Subject: snapshot.Subject, Resource: snapshot.Resource, Scopes: snapshot.Scopes}
	actor, expiryCap, liveErr := s.issuanceActor(ctx, &pending)
	if liveErr != nil {
		return nil, s.rejectToken(ctx, stage, req, &pending, s.issuanceLiveError(liveErr))
	}

	now := s.now()
	tokens, err := s.mintTokens(now, uuid.New(), nil, expiryCap)
	if err != nil {
		if OAuthErrorReasonCode(err) != "" {
			return nil, s.rejectToken(ctx, stage, req, &pending, s.issuanceLiveError(err))
		}
		return nil, err
	}
	tokens.issue.SSOCheck = actor.SSOCheck
	ctx = withOAuthSecrets(ctx, tokens.access, tokens.refresh)
	grant, err := s.store.RedeemAuthorizationCode(ctx, codeHash, now, func(code domain.OAuthAuthorizationCode) error {
		if err := checkCode(code); err != nil {
			return err
		}
		if !sameOAuthGrantSubject(code.Subject, snapshot.Subject) {
			return oauthInvalidGrant("authorization code is invalid", "subject_changed")
		}
		return nil
	}, tokens.issue)
	if err != nil {
		// The pending grant identifies team and client in the rejection log.
		// Replays never use it: a non-nil grant there means a revoked family.
		if errors.Is(err, domain.ErrOAuthSSOProviderDisabled) {
			grant = &pending
		}
		return nil, s.tokenStoreError(ctx, stage, req, grant, err)
	}
	if grant == nil {
		return nil, fmt.Errorf("redeem authorization code returned no grant")
	}
	s.log(ctx, slog.LevelInfo, "oauth_token_issued", stage, append(oauthGrantLogAttrs(grant),
		observability.String("grant_type", req.GrantType),
		oauthExpiryCapAttr(expiryCap),
		observability.String("entitlement_source", oauthEntitlementSource(actor.SSOCheck)),
		observability.String("entitlement_checked_at", oauthEntitlementCheckTime(actor.SSOCheck)),
		observability.String("access_expires_at", tokens.issue.AccessToken.ExpiresAt.UTC().Format(time.RFC3339)),
		observability.String("refresh_expires_at", tokens.issue.RefreshToken.ExpiresAt.UTC().Format(time.RFC3339)),
		observability.ClientIP(req.ClientIP))...)
	return oauthTokenResponse(tokens, intersectOAuthGrants(grant.Scopes, actor.Membership.Grants)), nil
}

// refreshTokens rotates a refresh token. Live revalidation runs between two
// store passes so no external I/O happens while grant rows are locked; the
// second pass re-checks that the locked grant is the one revalidated.
func (s *OAuthASService) refreshTokens(ctx context.Context, authority domain.OAuthAuthority, req OAuthTokenRequest) (*OAuthTokenResponse, error) {
	const stage = oauthStageTokenRefresh
	switch {
	case req.ClientID == "":
		return nil, s.rejectToken(ctx, stage, req, nil, oauthInvalidRequest("client_id is required", "client_id_missing"))
	case !validOAuthOpaqueToken(req.RefreshToken, domain.OAuthRefreshTokenPrefix):
		return nil, s.rejectToken(ctx, stage, req, nil, oauthInvalidGrant("refresh token is invalid", "refresh_invalid"))
	}
	requestedScopes, ok := parseOAuthScope(req.Scope)
	if !ok || (len(requestedScopes) > 0 && !hasCredentialScope(requestedScopes, CredentialScopeRead)) {
		return nil, s.rejectToken(ctx, stage, req, nil, newOAuthProtocolError(http.StatusBadRequest, "invalid_scope", "scope must be a subset of the granted scopes and include read", "invalid_scope"))
	}
	requestedResource, resourceErr := oauthTokenResource(authority.BaseURL, req.Resources)
	if resourceErr != nil {
		return nil, s.rejectToken(ctx, stage, req, nil, resourceErr)
	}
	tokenHash := HashSSOToken(req.RefreshToken)
	checkGrant := func(grant domain.OAuthGrant) error {
		_, supported := ParseOAuthResource(authority.BaseURL, grant.Resource)
		switch {
		case grant.ClientID != req.ClientID:
			return oauthInvalidGrant("refresh token was not issued to this client", "client_mismatch")
		case !supported:
			return oauthInvalidGrant("the authorized resource is no longer available", "resource_retired")
		case requestedResource != "" && requestedResource != grant.Resource:
			return oauthInvalidTarget("resource_mismatch")
		case !oauthScopesSubset(requestedScopes, grant.Scopes):
			return newOAuthProtocolError(http.StatusBadRequest, "invalid_scope", "scope must be a subset of the granted scopes and include read", "invalid_scope")
		}
		return nil
	}

	var snapshot domain.OAuthGrant
	locked, err := s.store.RotateRefreshToken(ctx, tokenHash, s.now(), func(grant domain.OAuthGrant, _ domain.OAuthRefreshToken) error {
		snapshot = grant
		snapshot.Scopes = append([]string(nil), grant.Scopes...)
		if err := checkGrant(grant); err != nil {
			return err
		}
		return errOAuthIssuancePrecheck
	}, OAuthTokenIssue{})
	if !errors.Is(err, errOAuthIssuancePrecheck) {
		if err == nil {
			return nil, fmt.Errorf("refresh precheck unexpectedly rotated grant")
		}
		if snapshot.ID != uuid.Nil && locked == nil {
			locked = &snapshot
		}
		return nil, s.tokenStoreError(ctx, stage, req, locked, err)
	}

	actor, expiryCap, liveErr := s.issuanceActor(ctx, &snapshot)
	if liveErr != nil {
		return nil, s.rejectToken(ctx, stage, req, &snapshot, s.issuanceLiveError(liveErr))
	}
	effectiveBase := snapshot.Scopes
	if len(requestedScopes) > 0 {
		effectiveBase = requestedScopes
	}
	effective := intersectOAuthGrants(effectiveBase, actor.Membership.Grants)
	if !hasCredentialScope(effective, CredentialScopeRead) {
		return nil, s.rejectToken(ctx, stage, req, &snapshot, oauthInvalidGrant("the authorization no longer permits read access", "underlying_auth_revoked"))
	}

	now := s.now()
	tokens, err := s.mintTokens(now, snapshot.ID, requestedScopes, expiryCap)
	if err != nil {
		if OAuthErrorReasonCode(err) != "" {
			return nil, s.rejectToken(ctx, stage, req, &snapshot, s.issuanceLiveError(err))
		}
		return nil, err
	}
	tokens.issue.SSOCheck = actor.SSOCheck
	ctx = withOAuthSecrets(ctx, tokens.access, tokens.refresh)
	grant, err := s.store.RotateRefreshToken(ctx, tokenHash, now, func(grant domain.OAuthGrant, _ domain.OAuthRefreshToken) error {
		if grant.ID != snapshot.ID || !sameOAuthGrantSubject(grant.Subject, snapshot.Subject) {
			return oauthInvalidGrant("refresh token is invalid", "subject_changed")
		}
		return checkGrant(grant)
	}, tokens.issue)
	if err != nil {
		return nil, s.tokenStoreError(ctx, stage, req, grant, err)
	}
	if grant == nil {
		return nil, fmt.Errorf("rotate refresh token returned no grant")
	}
	scopes := intersectOAuthGrants(grant.Scopes, actor.Membership.Grants)
	s.log(ctx, slog.LevelInfo, "oauth_token_refreshed", stage, append(oauthGrantLogAttrs(grant),
		observability.String("grant_type", req.GrantType),
		oauthExpiryCapAttr(expiryCap),
		observability.String("entitlement_source", oauthEntitlementSource(actor.SSOCheck)),
		observability.String("entitlement_checked_at", oauthEntitlementCheckTime(actor.SSOCheck)),
		observability.String("access_expires_at", tokens.issue.AccessToken.ExpiresAt.UTC().Format(time.RFC3339)),
		observability.String("refresh_expires_at", tokens.issue.RefreshToken.ExpiresAt.UTC().Format(time.RFC3339)),
		observability.ClientIP(req.ClientIP))...)
	return oauthTokenResponse(tokens, scopes), nil
}

// sameOAuthGrantSubject compares subjects by value, including optional IDs.
func sameOAuthGrantSubject(a, b domain.OAuthGrantSubject) bool {
	return a.AuthSource == b.AuthSource && a.TeamID == b.TeamID && a.IdentityID == b.IdentityID &&
		a.MembershipID == b.MembershipID && a.OwnerID == b.OwnerID &&
		a.CredentialKeyFingerprint == b.CredentialKeyFingerprint &&
		sameOptionalUUID(a.CredentialID, b.CredentialID) && sameOptionalUUID(a.SSOProviderID, b.SSOProviderID)
}

func sameOptionalUUID(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// issuanceLiveError maps a failed live revalidation onto the token endpoint.
// Provider and store outages are temporarily_unavailable so the client
// retries; everything else, including an interactive-only SSO entitlement that
// expired (sso_entitlement_stale), is invalid_grant so the client signs in again.
func (s *OAuthASService) issuanceLiveError(err error) *OAuthProtocolError {
	reason := OAuthErrorReasonCode(err)
	if errors.Is(err, ErrOAuthProviderUnavailable) {
		if reason == "" {
			reason = "live_check_unavailable"
		}
		return oauthTemporarilyUnavailable(reason)
	}
	if reason == "" {
		reason = "underlying_auth_revoked"
	}
	return oauthInvalidGrant("the underlying authorization is no longer valid", reason)
}

// tokenStoreError maps atomic store outcomes. Replays have already revoked the
// whole grant family inside the store transaction; they are audited here.
func (s *OAuthASService) tokenStoreError(ctx context.Context, stage string, req OAuthTokenRequest, grant *domain.OAuthGrant, err error) error {
	var protocolErr *OAuthProtocolError
	switch {
	case errors.Is(err, accesscontract.ErrSSOEntitlementSuperseded):
		return s.rejectToken(ctx, stage, req, grant, oauthTemporarilyUnavailable("sso_decision_superseded"))
	case errors.As(err, &protocolErr):
		return s.rejectToken(ctx, stage, req, grant, protocolErr)
	case errors.Is(err, domain.ErrOAuthCodeReplayed):
		return s.rejectReplay(ctx, stage, req, grant, domain.OAuthRevokedCodeReplay)
	case errors.Is(err, domain.ErrOAuthRefreshReplayed):
		return s.rejectReplay(ctx, stage, req, grant, domain.OAuthRevokedRefreshReplay)
	case errors.Is(err, domain.ErrOAuthGrantRevoked):
		return s.rejectToken(ctx, stage, req, grant, oauthInvalidGrant("the grant has been revoked", "grant_revoked"))
	case errors.Is(err, domain.ErrOAuthSSOProviderDisabled):
		return s.rejectToken(ctx, stage, req, grant, oauthInvalidGrant("the sign-in provider is disabled", "sso_provider_disabled"))
	case errors.Is(err, domain.ErrOAuthRecordExpired):
		reason := "code_expired"
		if stage == oauthStageTokenRefresh {
			reason = "refresh_expired"
		}
		return s.rejectToken(ctx, stage, req, grant, oauthInvalidGrant("the grant has expired", reason))
	case errors.Is(err, domain.ErrOAuthRecordNotFound):
		reason := "code_invalid"
		if stage == oauthStageTokenRefresh {
			reason = "refresh_invalid"
		}
		return s.rejectToken(ctx, stage, req, grant, oauthInvalidGrant("the grant is invalid", reason))
	default:
		s.log(ctx, slog.LevelError, "oauth_token_failed", stage,
			observability.String("grant_type", req.GrantType),
			oauthClientLogID(req.ClientID),
			oauthReasonAttr("store_unavailable"),
			observability.String("error", err.Error()))
		return oauthTemporarilyUnavailable("store_unavailable")
	}
}

func (s *OAuthASService) rejectToken(ctx context.Context, stage string, req OAuthTokenRequest, grant *domain.OAuthGrant, err *OAuthProtocolError) error {
	attrs := []observability.LogAttr{
		observability.String("grant_type", req.GrantType),
		observability.String("oauth_error", err.Code),
		observability.String("next_action", map[bool]string{true: "retry", false: "sign_in"}[err.Code == "temporarily_unavailable"]),
		oauthReasonAttr(err.ReasonCode),
		observability.ClientIP(req.ClientIP),
	}
	if grant != nil {
		attrs = append(attrs, oauthRejectedGrantLogAttrs(grant)...)
	} else {
		attrs = append(attrs, oauthClientLogID(req.ClientID))
	}
	level := slog.LevelWarn
	if err.Status >= http.StatusInternalServerError {
		level = slog.LevelError
	}
	s.log(ctx, level, "oauth_token_rejected", stage, attrs...)
	return err
}

// rejectReplay reports a replayed code or rotated refresh token. The store has
// committed revocation of the grant and all of its tokens.
func (s *OAuthASService) rejectReplay(ctx context.Context, stage string, req OAuthTokenRequest, grant *domain.OAuthGrant, reason string) error {
	attrs := []observability.LogAttr{
		observability.String("grant_type", req.GrantType),
		observability.String("oauth_error", "invalid_grant"),
		oauthReasonAttr(reason),
		observability.Bool("revoked_family", grant != nil),
		observability.ClientIP(req.ClientIP),
	}
	if grant != nil {
		attrs = append(attrs, oauthGrantLogAttrs(grant)...)
	} else {
		attrs = append(attrs, oauthClientLogID(req.ClientID))
	}
	s.log(ctx, slog.LevelWarn, "oauth_token_replay_detected", stage, attrs...)
	if grant != nil && s.audit != nil {
		teamID := grant.Subject.TeamID.String()
		auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := s.audit.Append(auditCtx, AuditLogEntry{
			ProfileID:     &teamID,
			Operation:     "REVOKE",
			EntityType:    "oauth_grant",
			EntityID:      grant.ID.String(),
			ActorRole:     "oauth_client",
			ClientIP:      req.ClientIP,
			CorrelationID: correlation.FromContext(ctx),
			Metadata: map[string]interface{}{
				"revocation_reason": reason,
				"revoked_family":    true,
				"security_event":    "oauth_token_replay",
				"grant_type":        req.GrantType,
				"oauth_client_id":   grant.ClientID,
				"auth_source":       grant.Subject.AuthSource,
				"resource":          grant.Resource,
			},
		}); err != nil {
			s.log(ctx, slog.LevelError, "oauth_replay_audit_failed", stage,
				oauthUUIDAttr("grant_id", grant.ID), oauthReasonAttr("audit_unavailable"), observability.String("error", err.Error()))
		}
	}
	return oauthInvalidGrant("the grant is invalid", reason)
}

// RevokeToken implements RFC 7009. Unknown tokens and client mismatches
// succeed without revoking anything, so revocation is not an existence oracle.
func (s *OAuthASService) RevokeToken(ctx context.Context, token, tokenTypeHint, clientID, clientIP string) error {
	ctx = withOAuthSecrets(ctx, token)
	if _, err := s.builtinAuthority(ctx); err != nil {
		return err
	}
	if token == "" {
		return oauthInvalidRequest("token is required", "token_missing")
	}
	if clientID == "" {
		return nil
	}
	now := s.now()
	var (
		grant  *domain.OAuthGrant
		err    error
		reason = domain.OAuthRevokedByClient
		family bool
	)
	switch {
	case validOAuthOpaqueToken(token, domain.OAuthRefreshTokenPrefix):
		family = true
		grant, err = s.store.RevokeGrantByRefreshToken(ctx, HashSSOToken(token), clientID, reason, now)
	case validOAuthOpaqueToken(token, domain.OAuthAccessTokenPrefix):
		grant, err = s.store.RevokeAccessToken(ctx, HashSSOToken(token), clientID, now)
	default:
		return nil
	}
	if err != nil {
		s.log(ctx, slog.LevelError, "oauth_token_revocation_failed", oauthStageRevoke,
			oauthClientLogID(clientID), oauthReasonAttr("store_unavailable"), observability.String("error", err.Error()))
		return oauthTemporarilyUnavailable("store_unavailable")
	}
	if grant == nil {
		return nil
	}
	s.log(ctx, slog.LevelInfo, "oauth_token_revoked", oauthStageRevoke, append(oauthGrantLogAttrs(grant),
		observability.String("revocation_reason", reason),
		observability.String("token_type_hint", tokenTypeHint),
		observability.String("actor_role", "oauth_client"),
		observability.Bool("revoked_family", family),
		observability.ClientIP(clientIP))...)
	return nil
}

// AuthenticateBuiltinOAuthBearer authenticates a dmoa_ access token for one MCP
// request. The token must address exactly this resource, its grant must be
// active, and the backing credential or SSO membership must still be valid.
func (s *OAuthASService) AuthenticateBuiltinOAuthBearer(ctx context.Context, raw string, target domain.OAuthResourceTarget) (actor *domain.AuthenticatedActor, grantID uuid.UUID, err error) {
	ctx = withOAuthSecrets(ctx, raw)
	var grant *domain.OAuthGrant
	defer func() {
		if err == nil {
			return
		}
		reason := OAuthErrorReasonCode(err)
		if reason == "" {
			reason = "internal_error"
		}
		attrs := []observability.LogAttr{
			observability.String("auth_source", "builtin_oauth_as"),
			oauthReasonAttr(reason),
			observability.String("resource_kind", string(target.Kind)),
		}
		attrs = append(attrs, oauthRejectedGrantLogAttrs(grant)...)
		s.log(ctx, slog.LevelWarn, "oauth_bearer_rejected", oauthStageBearer, attrs...)
	}()

	if !validOAuthOpaqueToken(raw, domain.OAuthAccessTokenPrefix) {
		return nil, uuid.Nil, oauthReason(ErrOAuthTokenInvalid, "token_malformed")
	}
	authority, authorityErr := s.builtinBearerAuthority(ctx)
	switch {
	case errors.Is(authorityErr, ErrOAuthASUnavailable):
		failure := ErrOAuthProviderUnavailable
		if interrupted := oauthReadInterruption(ctx, authorityErr); interrupted != nil {
			failure = interrupted
		}
		return nil, uuid.Nil, oauthReason(failure, "authority_unavailable")
	case authorityErr != nil:
		return nil, uuid.Nil, oauthReason(ErrOAuthTokenInvalid, "authority_inactive")
	}
	expected := OAuthCanonicalResource(authority.BaseURL, target)
	if expected == "" {
		return nil, uuid.Nil, oauthReason(ErrOAuthTokenInvalid, "resource_mismatch")
	}
	token, grant, err := s.store.GetAccessTokenGrant(ctx, HashSSOToken(raw))
	switch {
	case err != nil:
		return nil, uuid.Nil, oauthReadFailure(ctx, err, "store_unavailable")
	case token == nil || grant == nil || token.GrantID != grant.ID:
		grant = nil
		return nil, uuid.Nil, oauthReason(ErrOAuthTokenInvalid, "token_unknown")
	case token.RevokedAt != nil || grant.RevokedAt != nil:
		return nil, uuid.Nil, oauthReason(ErrOAuthTokenInvalid, "grant_revoked")
	}
	now := s.now()
	if !token.ExpiresAt.After(now) || !grant.ExpiresAt.After(now) {
		return nil, uuid.Nil, oauthReason(ErrOAuthTokenExpired, "token_expired")
	}
	if grant.Resource != expected {
		return nil, uuid.Nil, oauthReason(ErrOAuthTokenInvalid, "resource_mismatch")
	}
	actor, err = s.liveGrantActor(ctx, grant)
	if err != nil {
		return nil, uuid.Nil, err
	}
	return actor, grant.ID, nil
}

// Preserve interruption only when the I/O itself returned the context cause.
// An unrelated error racing cancellation still identifies an unavailable provider.
func oauthReadInterruption(ctx context.Context, cause error) error {
	if interrupted := ctx.Err(); interrupted != nil && errors.Is(cause, interrupted) {
		return fmt.Errorf("%w: %w", ErrOAuthProviderUnavailable, interrupted)
	}
	return nil
}

func oauthReadFailure(ctx context.Context, cause error, reason string) error {
	if interrupted := oauthReadInterruption(ctx, cause); interrupted != nil {
		return oauthReason(interrupted, reason)
	}
	return oauthReason(fmt.Errorf("%w: %v", ErrOAuthProviderUnavailable, cause), reason)
}

// liveGrantActor revalidates the grant's backing authentication source and
// returns the actor with effective grants = grant scopes ∩ live grants.
func (s *OAuthASService) liveGrantActor(ctx context.Context, grant *domain.OAuthGrant) (*domain.AuthenticatedActor, error) {
	if grant == nil || !grant.Subject.Valid() {
		return nil, oauthReason(ErrOAuthTokenInvalid, "subject_invalid")
	}
	var (
		actor *domain.AuthenticatedActor
		err   error
	)
	switch grant.Subject.AuthSource {
	case domain.OAuthAuthSourceTeamKey:
		actor, err = s.liveTeamKeyActor(ctx, grant)
	case domain.OAuthAuthSourceSSO:
		actor, err = s.liveSSOActor(ctx, grant)
	default:
		return nil, oauthReason(ErrOAuthTokenInvalid, "subject_invalid")
	}
	if err != nil {
		return nil, err
	}
	if actor.Team.ID != grant.Subject.TeamID || actor.Membership.TeamID != grant.Subject.TeamID ||
		actor.Identity.ID != grant.Subject.IdentityID || actor.Membership.ID != grant.Subject.MembershipID ||
		actor.OwnerID != grant.Subject.OwnerID {
		return nil, oauthReason(ErrOAuthTokenInvalid, "subject_mismatch")
	}
	effective := intersectOAuthGrants(grant.Scopes, actor.Membership.Grants)
	if !hasCredentialScope(effective, CredentialScopeRead) {
		return nil, oauthReason(ErrOAuthAccessDenied, "scope_lost")
	}
	actor.Membership.Grants = effective
	if actor.Credential != nil {
		actor.Credential.Scopes = append([]string(nil), effective...)
		actor.Credential.EffectiveMemoryGrants = intersectOAuthGrants(effective, actor.Credential.EffectiveMemoryGrants)
	}
	return actor, nil
}

// issuanceActor revalidates a grant before tokens are issued and returns the
// expiry cap for them. An SSO grant whose entitlement only an interactive login
// can renew (a claims-only provider) is capped to that entitlement's expiry;
// the demo also caps credentials to their trial expiry.
func (s *OAuthASService) issuanceActor(ctx context.Context, grant *domain.OAuthGrant) (*domain.AuthenticatedActor, time.Time, error) {
	actor, err := s.liveGrantActor(ctx, grant)
	if err != nil {
		return nil, time.Time{}, err
	}
	if grant.Subject.AuthSource != domain.OAuthAuthSourceSSO {
		if s.boundCredentialExpiry && actor.Credential != nil && actor.Credential.ExpiresAt != nil {
			return actor, *actor.Credential.ExpiresAt, nil
		}
		return actor, time.Time{}, nil
	}
	if actor.SSOCheck == nil {
		return nil, time.Time{}, oauthReason(ErrOAuthProviderUnavailable, "sso_decision_missing")
	}
	if !actor.SSOCheck.InteractiveOnly {
		return actor, time.Time{}, nil
	}
	if actor.SSOCheck.ExpiresAt.IsZero() {
		return nil, time.Time{}, oauthSSOEntitlementStale()
	}
	return actor, actor.SSOCheck.ExpiresAt, nil
}

// oauthSSOEntitlementStale reports an interactive-only SSO entitlement that
// has expired. Bearer use is an expired token (401 AUTH_EXPIRED, no IP ban) so
// the client refreshes; refresh is invalid_grant so the client signs in again.
func oauthSSOEntitlementStale() error {
	return oauthReason(ErrOAuthTokenExpired, "sso_entitlement_stale")
}

// ssoEntitlementFailure classifies a stale or denied SSO entitlement check.
// An interactive-only entitlement that expired, or whose renewal failed, is
// stale; a failed background renewal is a provider outage; anything else is
// a lost entitlement.
func (s *OAuthASService) ssoEntitlementFailure(_ context.Context, _ *uuid.UUID, _ string, cause error) error {
	var decision *ssoEntitlementFailureDecision
	if errors.As(cause, &decision) {
		if decision.Outcome == "expired" {
			return oauthSSOEntitlementStale()
		}
		return oauthReason(ErrOAuthProviderUnavailable, "sso_entitlement_refresh_failed")
	}
	if errors.Is(cause, ErrSSOEntitlementRefreshStale) {
		return oauthReason(ErrOAuthProviderUnavailable, "sso_entitlement_refresh_failed")
	}
	return oauthReason(ErrOAuthAccessDenied, "sso_entitlement_lost")
}

// liveTeamKeyActor requires the backing credential to be active with an
// unchanged key fingerprint and, when SSO-owned, a current SSO entitlement.
func (s *OAuthASService) liveTeamKeyActor(ctx context.Context, grant *domain.OAuthGrant) (*domain.AuthenticatedActor, error) {
	if s.credentials == nil {
		return nil, oauthReason(ErrOAuthProviderUnavailable, "credential_loader_unavailable")
	}
	credential, err := s.credentials.GetActiveByID(ctx, *grant.Subject.CredentialID)
	if err != nil {
		return nil, oauthReadFailure(ctx, err, "store_unavailable")
	}
	now := s.now()
	switch {
	case credential == nil || credential.RevokedAt != nil:
		return nil, oauthReason(ErrOAuthTokenInvalid, "underlying_auth_revoked")
	case credential.ExpiresAt != nil && !credential.ExpiresAt.After(now):
		return nil, oauthReason(ErrOAuthTokenInvalid, "underlying_auth_revoked")
	case credential.ID != *grant.Subject.CredentialID || credential.TeamID != grant.Subject.TeamID ||
		credential.ActorIdentityID != grant.Subject.IdentityID || credential.MembershipID != grant.Subject.MembershipID ||
		credential.OwnerID != grant.Subject.OwnerID:
		return nil, oauthReason(ErrOAuthTokenInvalid, "subject_mismatch")
	case credential.KeyHash == "" ||
		subtle.ConstantTimeCompare([]byte(oauthKeyFingerprint(credential.KeyHash)), []byte(grant.Subject.CredentialKeyFingerprint)) != 1:
		return nil, oauthReason(ErrOAuthTokenInvalid, "key_rotated")
	}
	if credential.OwnerIdentityID != nil {
		if s.sso == nil {
			return nil, oauthReason(ErrOAuthProviderUnavailable, "sso_unavailable")
		}
		validated, err := s.sso.ValidateCredential(ctx, credential)
		switch {
		case errors.Is(err, ErrSSOEntitlementRefreshStale), errors.Is(err, ErrSSOAccessDenied):
			return nil, s.ssoEntitlementFailure(ctx, credential.SSOProviderID, credential.SSOSubject, err)
		case err == nil && validated == nil, errors.Is(err, ErrSSOProviderDisabled):
			return nil, oauthReason(ErrOAuthAccessDenied, "sso_entitlement_lost")
		case err != nil:
			return nil, oauthReadFailure(ctx, err, "sso_unavailable")
		}
		credential = validated
	}
	return domain.AuthenticatedActorFromCredential(credential), nil
}

// liveSSOActor requires the SSO identity to be active and the exact team
// membership to remain listed for it and entitled by its provider.
func (s *OAuthASService) liveSSOActor(ctx context.Context, grant *domain.OAuthGrant) (*domain.AuthenticatedActor, error) {
	if s.sso == nil || s.ssoStore == nil {
		return nil, oauthReason(ErrOAuthProviderUnavailable, "sso_unavailable")
	}
	subject := grant.Subject
	identity, err := s.ssoStore.GetIdentity(ctx, subject.IdentityID)
	switch {
	case err != nil:
		return nil, oauthReadFailure(ctx, err, "store_unavailable")
	case identity == nil || identity.ID != subject.IdentityID || identity.ProviderID != *subject.SSOProviderID:
		return nil, oauthReason(ErrOAuthTokenInvalid, "underlying_auth_revoked")
	case !identity.Active:
		return nil, oauthReason(ErrOAuthAccessDenied, "sso_entitlement_lost")
	}
	memberships, err := s.ssoStore.ListTeamMembershipsForIdentity(ctx, identity.ID)
	if err != nil {
		return nil, oauthReadFailure(ctx, err, "store_unavailable")
	}
	var selected *domain.SSOTeamMembership
	for _, item := range memberships {
		if item == nil || item.Team.ID != subject.TeamID {
			continue
		}
		m := item.Membership
		if m.ID == subject.MembershipID && m.TeamID == subject.TeamID && m.OwnerID == subject.OwnerID &&
			m.ActorIdentityID == identity.ID && m.SSOProviderID != nil && *m.SSOProviderID == *subject.SSOProviderID &&
			m.SSOSubject == identity.Subject {
			selected = item
			break
		}
	}
	if selected == nil {
		return nil, oauthReason(ErrOAuthTokenInvalid, "underlying_auth_revoked")
	}
	membership := selected.Membership
	membership.Grants = append([]string(nil), selected.Membership.Grants...)
	validated, err := s.sso.ValidateMembership(ctx, &membership)
	switch {
	case errors.Is(err, ErrSSOEntitlementRefreshStale), errors.Is(err, ErrSSOAccessDenied):
		return nil, s.ssoEntitlementFailure(ctx, subject.SSOProviderID, identity.Subject, err)
	case err == nil && validated == nil, errors.Is(err, ErrSSOProviderDisabled):
		return nil, oauthReason(ErrOAuthAccessDenied, "sso_entitlement_lost")
	case err != nil:
		return nil, oauthReadFailure(ctx, err, "sso_unavailable")
	}
	return &domain.AuthenticatedActor{
		Team: selected.Team,
		Identity: domain.ActorIdentity{
			ID:          identity.ID,
			Kind:        "human",
			DisplayName: identity.DisplayName,
		},
		SSOCheck:   validated.SSOCheck,
		Membership: *validated,
		OwnerID:    validated.OwnerID,
	}, nil
}

func oauthEntitlementSource(check *domain.SSOEntitlementCheck) string {
	if check == nil {
		return "team_key"
	}
	return check.Source
}
func oauthEntitlementCheckTime(check *domain.SSOEntitlementCheck) string {
	if check == nil || check.StartedAt.IsZero() {
		return ""
	}
	return check.StartedAt.UTC().Format(time.RFC3339Nano)
}
