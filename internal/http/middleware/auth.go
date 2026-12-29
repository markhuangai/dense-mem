package middleware

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/domain"
	httpcontract "github.com/markhuangai/dense-mem/internal/http/contract"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
)

// Principal represents the authenticated principal stored in context.
type Principal struct {
	TeamID           uuid.UUID
	IdentityID       uuid.UUID
	MembershipID     uuid.UUID
	OwnerID          uuid.UUID
	OwnerName        string
	CredentialID     *uuid.UUID
	CredentialExpiry *time.Time
	Role             string
	Grants           []string
	KeyPrefix        string
	RateLimit        int
	AuthMethod       string
	SSOProviderID    *uuid.UUID
	SSOSubject       string
	AllowedSpaces    []domain.MemorySpaceAccess
	// OAuthGrantID identifies the built-in OAuth grant that admitted a dmoa_
	// bearer. It is nil for every other authentication method.
	OAuthGrantID *uuid.UUID
}

// PrincipalInterface is the companion interface for Principal.
// Consumers and tests depend on this abstraction rather than the concrete struct.
type PrincipalInterface interface {
	GetTeamID() uuid.UUID
	GetIdentityID() uuid.UUID
	GetMembershipID() uuid.UUID
	GetOwnerID() uuid.UUID
	GetOwnerName() string
	GetCredentialID() *uuid.UUID
	GetRole() string
	GetGrants() []string
	GetKeyPrefix() string
	GetRateLimit() int
}

// Ensure Principal implements PrincipalInterface
var _ PrincipalInterface = (*Principal)(nil)

// Getters for PrincipalInterface
func (p *Principal) GetTeamID() uuid.UUID        { return p.TeamID }
func (p *Principal) GetIdentityID() uuid.UUID    { return p.IdentityID }
func (p *Principal) GetMembershipID() uuid.UUID  { return p.MembershipID }
func (p *Principal) GetOwnerID() uuid.UUID       { return p.OwnerID }
func (p *Principal) GetOwnerName() string        { return p.OwnerName }
func (p *Principal) GetCredentialID() *uuid.UUID { return p.CredentialID }
func (p *Principal) GetRole() string             { return p.Role }
func (p *Principal) GetGrants() []string         { return p.Grants }
func (p *Principal) GetKeyPrefix() string        { return p.KeyPrefix }
func (p *Principal) GetRateLimit() int           { return p.RateLimit }

// principalContextKey is the unexported context key type for storing principals.
// Using an unexported type prevents downstream code from constructing fake principals.
type principalContextKey struct{}

type SSOEntitlementValidator interface {
	ValidateCredential(ctx context.Context, credential *domain.Credential) (*domain.Credential, error)
}

type SSOSessionAuthenticator interface {
	AuthenticateSession(ctx context.Context, sessionToken, csrfToken string, requireCSRF bool) (*domain.AuthenticatedActor, error)
}

type UserPortalSessionAuthenticator interface {
	AuthenticateSession(ctx context.Context, sessionToken, csrfToken string, requireCSRF bool) (*domain.AuthenticatedActor, error)
}

type OAuthBearerAuthenticator interface {
	AuthenticateOAuthBearer(ctx context.Context, rawToken string) (*domain.AuthenticatedActor, error)
}

// BuiltinOAuthAuthenticator validates opaque dmoa_ access tokens issued by the
// built-in authorization server for exactly one MCP resource target.
type BuiltinOAuthAuthenticator interface {
	AuthenticateBuiltinOAuthBearer(ctx context.Context, raw string, target domain.OAuthResourceTarget) (*domain.AuthenticatedActor, uuid.UUID, error)
}

type AuthOptions struct {
	UserPortalBasePath             string
	CredentialVerifier             httpcontract.CredentialVerifier
	CredentialLookupPrefixes       httpcontract.CredentialLookupPrefixes
	SSOEntitlementValidator        SSOEntitlementValidator
	SSOSessionAuthenticator        SSOSessionAuthenticator
	UserPortalSessionAuthenticator UserPortalSessionAuthenticator
	OAuthBearerAuthenticator       OAuthBearerAuthenticator
	// BuiltinOAuthAuthenticator is set only for MCP routes. A nil value rejects
	// dmoa_ bearers, which keeps them out of /ui/api and other surfaces.
	BuiltinOAuthAuthenticator BuiltinOAuthAuthenticator
	AllowMissingCredentials   bool
}

func AuthMiddlewareWithOptions(repo accessservice.CredentialStore, auditSvc accessservice.AuditService, securitySvc SecurityBanService, opts AuthOptions) echo.MiddlewareFunc {
	policy, _ := securitySvc.(interface{ OmitAuthFailureRequest() bool })
	omitRequest := policy != nil && policy.OmitAuthFailureRequest()
	verifier := opts.CredentialVerifier
	cookies := accessservice.NewUserPortalCookiePolicy(opts.UserPortalBasePath)
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			c.Set(userPortalCookiePolicyKey, cookies)
			// OAuth can deliberately skip IP failure counting. The demo audit
			// policy still applies even when that call passes no ban service.
			if omitRequest && correlation.IsClientProvided(c.Request().Context()) {
				c.Set(auditCorrelationKey, uuid.NewString())
			}
			// Extract Authorization header
			authHeader := c.Request().Header.Get("Authorization")

			// Missing header
			if authHeader == "" {
				if opts.UserPortalSessionAuthenticator != nil {
					if err := authenticateUserPortalSession(c, opts.UserPortalSessionAuthenticator, opts.SSOEntitlementValidator, cookies.SessionName); err != nil {
						if err != errNoUserPortalSession {
							logAuthFailure(c, auditSvc, securitySvc, nil, "UI_SESSION_AUTH_INVALID", "user portal session authentication failed")
							return err
						}
					} else {
						return next(c)
					}
				}
				if opts.SSOSessionAuthenticator != nil {
					if err := authenticateSSOSession(c, opts.SSOSessionAuthenticator, cookies.SSOSessionName, cookies.SSOCSRFName); err != nil {
						if err == errNoSSOSession {
							if opts.AllowMissingCredentials {
								return next(c)
							}
							logAuthFailure(c, auditSvc, securitySvc, nil, "AUTH_MISSING", "missing authorization header")
							return httperr.New(httperr.AUTH_MISSING, "missing authorization header")
						}
						logAuthFailure(c, auditSvc, securitySvc, nil, "SSO_AUTH_INVALID", "sso session authentication failed")
						return err
					}
					return next(c)
				}
				if opts.AllowMissingCredentials {
					return next(c)
				}
				logAuthFailure(c, auditSvc, securitySvc, nil, "AUTH_MISSING", "missing authorization header")
				return httperr.New(httperr.AUTH_MISSING, "missing authorization header")
			}

			// Parse Bearer token
			parts := strings.SplitN(authHeader, " ", 2)
			if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
				logAuthFailure(c, auditSvc, securitySvc, nil, "AUTH_INVALID", "malformed authorization header")
				return httperr.New(httperr.AUTH_INVALID, "malformed authorization header")
			}

			rawKey := parts[1]
			if rawKey == "" {
				logAuthFailure(c, auditSvc, securitySvc, nil, "AUTH_INVALID", "empty bearer token")
				return httperr.New(httperr.AUTH_INVALID, "empty bearer token")
			}
			// Keep the presented credential available for redaction if authentication
			// or a later authorization check rejects the request. This does not admit
			// an actor or principal.
			ctx := requestctx.WithAuthenticationSecrets(c.Request().Context(), rawKey)
			c.SetRequest(c.Request().WithContext(ctx))

			target, valid := authenticatedMCPTarget(c)
			if !valid {
				logAuthFailure(c, auditSvc, securitySvc, nil, "MCP_ALIAS_INVALID", "malformed mcp connection alias")
				return httperr.New(httperr.NOT_FOUND, "mcp connection not found")
			}
			if accessservice.IsJWTBearer(rawKey) {
				if opts.OAuthBearerAuthenticator == nil {
					logMCPOAuthFailure(c, "external_oauth_idp", target, "surface_forbidden")
					logOAuthAuthFailure(c, auditSvc, securitySvc, nil, "OAUTH_INVALID", "oauth bearer authentication is unavailable")
					return httperr.New(httperr.AUTH_INVALID, "invalid bearer token")
				}
				actor, err := opts.OAuthBearerAuthenticator.AuthenticateOAuthBearer(c.Request().Context(), rawKey)
				if err != nil {
					var failureSecurity SecurityBanService
					if errors.Is(err, accessservice.ErrOAuthTokenExpired) ||
						errors.Is(err, accessservice.ErrOAuthTokenInvalid) ||
						errors.Is(err, accessservice.ErrOAuthAccessDenied) {
						failureSecurity = securitySvc
					}
					logMCPOAuthFailure(c, "external_oauth_idp", target, mcpOAuthFailureReason(err))
					logOAuthAuthFailure(c, auditSvc, failureSecurity, nil, "OAUTH_DENIED", "oauth bearer authentication failed")
					return oauthAuthError(err)
				}
				principal, actorContext, err := principalAndActorContext(actor, "oauth", "")
				if err != nil {
					return err
				}
				ctx := c.Request().Context()
				ctx = context.WithValue(ctx, principalContextKey{}, principal)
				ctx = requestctx.WithActor(ctx, actorContext)
				ctx = requestctx.WithAuthenticationVerified(ctx)
				ctx = withRecallReadRefresh(ctx, "oauth", func(live context.Context) (*domain.AuthenticatedActor, error) {
					actor, err := opts.OAuthBearerAuthenticator.AuthenticateOAuthBearer(accessservice.WithCancellableOAuthJWKSWait(live), rawKey)
					if err != nil {
						return nil, recallRefreshError(live, err, oauthAuthError(err))
					}
					return actor, nil
				})
				req := c.Request().Clone(ctx)
				req.Header.Del("Authorization")
				c.SetRequest(req)
				return next(c)
			}
			if accessservice.IsBuiltinOAuthRefreshToken(rawKey) {
				// A refresh token is never a resource credential; reject it before
				// any API-key lookup or Argon2id verification.
				logMCPOAuthFailure(c, "builtin_oauth_as", target, "refresh_token_as_bearer")
				logOAuthAuthFailure(c, auditSvc, securitySvc, nil, "OAUTH_REFRESH_AS_BEARER", "refresh token rejected as bearer")
				return httperr.New(httperr.AUTH_INVALID, "invalid bearer token")
			}
			if accessservice.IsBuiltinOAuthAccessToken(rawKey) {
				return authenticateBuiltinOAuthBearer(c, next, opts.BuiltinOAuthAuthenticator, auditSvc, securitySvc, rawKey, target)
			}

			if verifier == nil || opts.CredentialLookupPrefixes == nil {
				logAuthFailure(c, auditSvc, securitySvc, nil, "AUTH_UNAVAILABLE", "authentication dependencies are unavailable")
				return httperr.New(httperr.SERVICE_UNAVAILABLE, "authentication service unavailable")
			}
			prefixes := opts.CredentialLookupPrefixes(rawKey)
			if len(prefixes) > 0 && strings.HasPrefix(rawKey, "dm_") && len(rawKey) > len(prefixes[0])+16 {
				c.Set(authFailurePrefixKey, prefixes[0])
			}
			if len(prefixes) == 0 {
				logAuthFailure(c, auditSvc, securitySvc, nil, "AUTH_INVALID", "invalid key format")
				return httperr.New(httperr.AUTH_INVALID, "invalid key format")
			}

			// Look up active key by prefix
			var (
				key    *domain.Credential
				prefix string
			)
			for _, candidate := range prefixes {
				found, err := repo.GetActiveByPrefix(ctx, candidate)
				if err != nil {
					return httperr.New(httperr.INTERNAL_ERROR, "failed to lookup key")
				}
				if found != nil {
					key = found
					prefix = candidate
					break
				}
			}

			// No matching key found
			if key == nil {
				logAuthFailure(c, auditSvc, securitySvc, nil, "AUTH_INVALID", "invalid api key")
				return httperr.New(httperr.AUTH_INVALID, "invalid api key")
			}

			// Check if key is revoked (shouldn't happen with GetActiveByPrefix, but defensive)
			if key.RevokedAt != nil {
				teamID := key.GetTeamID().String()
				logAuthFailure(c, auditSvc, securitySvc, &teamID, "AUTH_REVOKED", "api key has been revoked")
				return httperr.New(httperr.AUTH_REVOKED, "api key has been revoked")
			}

			// Check if key is expired (shouldn't happen with GetActiveByPrefix, but defensive)
			if key.ExpiresAt != nil && key.ExpiresAt.Before(time.Now().UTC()) {
				teamID := key.GetTeamID().String()
				logAuthFailure(c, auditSvc, securitySvc, &teamID, "AUTH_EXPIRED", "api key has expired")
				return httperr.New(httperr.AUTH_EXPIRED, "api key has expired")
			}

			// Verify the raw key against the stored Argon2id hash
			verifiedHash := key.KeyHash
			verified, verifyErr := verifier.Verify(ctx, rawKey, verifiedHash)
			if verifyErr != nil {
				return httperr.New(httperr.SERVICE_UNAVAILABLE, "authentication service unavailable")
			}
			if !verified {
				teamID := key.GetTeamID().String()
				logAuthFailure(c, auditSvc, securitySvc, &teamID, "AUTH_INVALID", "invalid api key")
				return httperr.New(httperr.AUTH_INVALID, "invalid api key")
			}

			// All runtime keys must be team-bound. Legacy team-less keys are
			// rejected so the server only accepts the multi-tenant bearer model.
			teamID := key.GetTeamID()
			if teamID == uuid.Nil {
				logAuthFailure(c, auditSvc, securitySvc, nil, "AUTH_INVALID", "api credential is not team bound")
				return httperr.New(httperr.AUTH_INVALID, "invalid api key")
			}
			if opts.SSOEntitlementValidator != nil {
				validated, err := opts.SSOEntitlementValidator.ValidateCredential(ctx, key)
				if err != nil {
					teamIDStr := teamID.String()
					logAuthFailure(c, auditSvc, securitySvc, &teamIDStr, "SSO_ENTITLEMENT_DENIED", "sso entitlement denied")
					return ssoAuthError(err)
				}
				if validated == nil {
					teamIDStr := teamID.String()
					logAuthFailure(c, auditSvc, securitySvc, &teamIDStr, "SSO_ENTITLEMENT_DENIED", "sso entitlement denied")
					return httperr.New(httperr.FORBIDDEN, "sso access denied")
				}
				key = validated
			}
			teamID = key.GetTeamID()
			if teamID == uuid.Nil {
				logAuthFailure(c, auditSvc, securitySvc, nil, "AUTH_INVALID", "api credential is not team bound")
				return httperr.New(httperr.AUTH_INVALID, "invalid api key")
			}

			actor := domain.AuthenticatedActorFromCredential(key)
			principal, actorContext, err := principalAndActorContext(actor, "api_key", prefix)
			if err != nil {
				return err
			}
			ctx = requestctx.WithActor(ctx, actorContext)
			ctx = requestctx.WithAuthenticationVerified(ctx)
			ctx = withRecallReadRefresh(ctx, "api_key", credentialReadRefresh(repo, opts.SSOEntitlementValidator, prefix, verifiedHash))
			ctx = context.WithValue(ctx, principalContextKey{}, principal)

			// Remove the Authorization header to prevent downstream access to raw key
			req := c.Request().Clone(ctx)
			req.Header.Del("Authorization")
			c.SetRequest(req)

			return next(c)
		}
	}
}

// MCPAliasRoute is the opaque per-connection MCP route.
const MCPAliasRoute = "/mcp/c/:alias"

// MCPAliasMiddleware rejects a malformed connection alias before the OAuth
// challenge and authentication run, so an invalid alias never receives a
// WWW-Authenticate challenge, whether or not credentials were presented.
func MCPAliasMiddleware() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if !accessservice.ValidOAuthConnectionAlias(c.Param("alias")) {
				return httperr.New(httperr.NOT_FOUND, "mcp connection not found")
			}
			return next(c)
		}
	}
}

// authenticatedMCPTarget validates the addressed MCP resource before any
// credential is evaluated. Non-MCP routes resolve to the default target.
func authenticatedMCPTarget(c *echo.Context) (domain.OAuthResourceTarget, bool) {
	if c.Path() == MCPAliasRoute {
		alias := c.Param("alias")
		if !accessservice.ValidOAuthConnectionAlias(alias) {
			return domain.OAuthResourceTarget{}, false
		}
		return domain.OAuthResourceTarget{Kind: domain.OAuthResourceAlias, Alias: alias}, true
	}
	return domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault}, true
}

func authenticateBuiltinOAuthBearer(c *echo.Context, next echo.HandlerFunc, authenticator BuiltinOAuthAuthenticator, auditSvc accessservice.AuditService, securitySvc SecurityBanService, rawKey string, target domain.OAuthResourceTarget) error {
	if authenticator == nil {
		logMCPOAuthFailure(c, "builtin_oauth_as", target, "surface_forbidden")
		logOAuthAuthFailure(c, auditSvc, securitySvc, nil, "OAUTH_INVALID", "oauth bearer authentication is unavailable")
		return httperr.New(httperr.AUTH_INVALID, "invalid bearer token")
	}
	actor, grantID, err := authenticator.AuthenticateBuiltinOAuthBearer(c.Request().Context(), rawKey, target)
	if err != nil {
		// Expired tokens arrive in legitimate bursts at the 1h boundary and
		// provider or storage failures are not caller misconduct, so only
		// invalid or denied bearers count toward automatic IP bans.
		var failureSecurity SecurityBanService
		if errors.Is(err, accessservice.ErrOAuthTokenInvalid) || errors.Is(err, accessservice.ErrOAuthAccessDenied) {
			failureSecurity = securitySvc
		}
		logMCPOAuthFailure(c, "builtin_oauth_as", target, mcpOAuthFailureReason(err))
		logOAuthAuthFailure(c, auditSvc, failureSecurity, nil, "OAUTH_DENIED", "oauth bearer authentication failed")
		return oauthAuthError(err)
	}
	principal, actorContext, err := principalAndActorContext(actor, "oauth", "")
	if err != nil {
		return err
	}
	if grantID != uuid.Nil {
		id := grantID
		principal.OAuthGrantID = &id
	}
	ctx := c.Request().Context()
	ctx = context.WithValue(ctx, principalContextKey{}, principal)
	ctx = requestctx.WithActor(ctx, actorContext)
	ctx = requestctx.WithAuthenticationVerified(ctx)
	ctx = withRecallReadRefresh(ctx, "oauth", func(live context.Context) (*domain.AuthenticatedActor, error) {
		fresh, id, err := authenticator.AuthenticateBuiltinOAuthBearer(live, rawKey, target)
		if err != nil {
			return nil, recallRefreshError(live, err, oauthAuthError(err))
		}
		if grantID == uuid.Nil || id != grantID {
			return nil, requestctx.ErrRecallReadDenied
		}
		return fresh, nil
	})
	req := c.Request().Clone(ctx)
	req.Header.Del("Authorization")
	c.SetRequest(req)
	return next(c)
}

func mcpOAuthFailureReason(err error) string {
	if reason := accessservice.OAuthErrorReasonCode(err); reason != "" {
		return reason
	}
	switch {
	case errors.Is(err, accessservice.ErrOAuthTokenExpired):
		return "token_expired"
	case errors.Is(err, accessservice.ErrOAuthTokenInvalid):
		return "token_invalid"
	case errors.Is(err, accessservice.ErrOAuthTeamRequired):
		return "team_required"
	case errors.Is(err, accessservice.ErrOAuthAccessDenied):
		return "access_denied"
	case errors.Is(err, accessservice.ErrOAuthProviderUnavailable):
		return "provider_unavailable"
	default:
		return "authentication_error"
	}
}

// logMCPOAuthFailure emits the content-free stage=mcp_oauth_auth diagnostic.
// The correlation ID is attached by the context-aware log handler.
func logMCPOAuthFailure(c *echo.Context, authSource string, target domain.OAuthResourceTarget, reasonCode string) {
	logger := c.Logger()
	if logger == nil {
		return
	}
	attrs := []any{"stage", "mcp_oauth_auth", "auth_source", authSource, "reason_code", reasonCode, "route", c.Path(), "resource_kind", string(target.Kind)}
	logger.WarnContext(c.Request().Context(), "mcp oauth bearer rejected", attrs...)
}

func oauthAuthError(err error) error {
	switch {
	case errors.Is(err, accessservice.ErrOAuthTokenExpired):
		return httperr.New(httperr.AUTH_EXPIRED, "oauth access token expired")
	case errors.Is(err, accessservice.ErrOAuthTokenInvalid):
		return httperr.New(httperr.AUTH_INVALID, "invalid oauth access token")
	case errors.Is(err, accessservice.ErrOAuthTeamRequired):
		return httperr.New(httperr.TEAM_REQUIRED, "obtain a new access token with the configured team claim for an entitled team")
	case errors.Is(err, accessservice.ErrOAuthAccessDenied):
		return httperr.New(httperr.FORBIDDEN, "oauth membership access denied")
	case errors.Is(err, accessservice.ErrOAuthProviderUnavailable):
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "oauth provider unavailable")
	default:
		return httperr.New(httperr.INTERNAL_ERROR, "oauth authentication failed")
	}
}

var errNoSSOSession = errors.New("no sso session")
var errNoUserPortalSession = errors.New("no user portal session")

func authenticateSSOSession(c *echo.Context, authenticator SSOSessionAuthenticator, names ...string) error {
	sessionName, csrfName := accessservice.SSOSessionCookieName, accessservice.SSOCSRFCookieName
	if len(names) == 2 {
		sessionName, csrfName = names[0], names[1]
	}
	cookie, err := c.Request().Cookie(sessionName)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return errNoSSOSession
	}
	requireCSRF := requestRequiresCSRF(c.Request().Method)
	csrfToken := c.Request().Header.Get(accessservice.SSOCSRFHeaderName)
	if csrfToken == "" && !requireCSRF {
		if csrfCookie, err := c.Request().Cookie(csrfName); err == nil {
			csrfToken = csrfCookie.Value
		}
	}
	secrets := []string{cookie.Value}
	if csrfToken != "" {
		secrets = append(secrets, csrfToken)
	}
	ctx := requestctx.WithAuthenticationSecrets(c.Request().Context(), secrets...)
	c.SetRequest(c.Request().WithContext(ctx))
	session := cookie.Value
	refresh := func(live context.Context) (*domain.AuthenticatedActor, error) {
		actor, err := authenticator.AuthenticateSession(live, session, csrfToken, requireCSRF)
		if err != nil {
			return nil, recallRefreshError(live, err, ssoAuthError(err))
		}
		return actor, nil
	}
	return setSessionPrincipal(c, refresh, "sso_session", session, csrfToken)
}

func authenticateUserPortalSession(c *echo.Context, authenticator UserPortalSessionAuthenticator, entitlementValidator SSOEntitlementValidator, names ...string) error {
	sessionName := accessservice.UserPortalSessionCookieName
	if len(names) == 1 {
		sessionName = names[0]
	}
	cookie, err := c.Request().Cookie(sessionName)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return errNoUserPortalSession
	}
	requireCSRF := requestRequiresCSRF(c.Request().Method)
	csrfToken := c.Request().Header.Get(accessservice.SSOCSRFHeaderName)
	secrets := []string{cookie.Value}
	if csrfToken != "" {
		secrets = append(secrets, csrfToken)
	}
	ctx := requestctx.WithAuthenticationSecrets(c.Request().Context(), secrets...)
	c.SetRequest(c.Request().WithContext(ctx))
	session := cookie.Value
	refresh := func(live context.Context) (*domain.AuthenticatedActor, error) {
		actor, err := authenticator.AuthenticateSession(live, session, csrfToken, requireCSRF)
		if err != nil {
			return nil, recallRefreshError(live, err, userPortalSessionAuthError(err))
		}
		if actor == nil || actor.Credential == nil {
			return nil, httperr.New(httperr.AUTH_INVALID, "invalid user portal session")
		}
		if entitlementValidator == nil {
			return actor, nil
		}
		return validateRecallCredential(live, entitlementValidator, actor.Credential)
	}
	return setSessionPrincipal(c, refresh, "credential_session", session, csrfToken)
}

func setSessionPrincipal(c *echo.Context, refresh refreshAuthenticatedActor, authMethod string, secrets ...string) error {
	actor, err := refresh(c.Request().Context())
	if err != nil {
		return err
	}
	principal, actorContext, err := principalAndActorContext(actor, authMethod, "")
	if err != nil {
		return err
	}
	ctx := requestctx.WithAuthenticationSecrets(c.Request().Context(), secrets...)
	ctx = context.WithValue(ctx, principalContextKey{}, principal)
	ctx = requestctx.WithActor(ctx, actorContext)
	ctx = requestctx.WithAuthenticationVerified(ctx)
	ctx = withRecallReadRefresh(ctx, authMethod, refresh)
	c.SetRequest(c.Request().WithContext(ctx))
	return nil
}

func principalAndActorContext(actor *domain.AuthenticatedActor, authMethod, keyPrefix string) (*Principal, requestctx.Actor, error) {
	if actor == nil ||
		actor.Team.ID == uuid.Nil ||
		actor.Identity.ID == uuid.Nil ||
		actor.Membership.ID == uuid.Nil ||
		actor.OwnerID == uuid.Nil ||
		actor.Membership.TeamID != actor.Team.ID ||
		actor.Membership.ActorIdentityID != actor.Identity.ID ||
		actor.Membership.OwnerID != actor.OwnerID {
		return nil, requestctx.Actor{}, httperr.New(httperr.AUTH_INVALID, "invalid authenticated actor")
	}

	var credentialID *uuid.UUID
	var credentialExpiry *time.Time
	credentialName := ""
	rateLimit := 0
	var ssoProviderID *uuid.UUID
	ssoSubject := actor.Membership.SSOSubject
	if actor.Membership.SSOProviderID != nil {
		providerID := *actor.Membership.SSOProviderID
		ssoProviderID = &providerID
	}
	if actor.Credential != nil {
		if actor.Credential.ID == uuid.Nil ||
			actor.Credential.ActorIdentityID != actor.Identity.ID ||
			actor.Credential.MembershipID != actor.Membership.ID ||
			actor.Credential.OwnerID != actor.OwnerID ||
			actor.Credential.TeamID != actor.Team.ID {
			return nil, requestctx.Actor{}, httperr.New(httperr.AUTH_INVALID, "invalid authenticated credential")
		}
		id := actor.Credential.ID
		credentialID = &id
		credentialExpiry = actor.Credential.ExpiresAt
		credentialName = actor.Credential.Name
		rateLimit = actor.Credential.RateLimit
		if actor.Credential.SSOProviderID != nil {
			providerID := *actor.Credential.SSOProviderID
			ssoProviderID = &providerID
		}
		if actor.Credential.SSOSubject != "" {
			ssoSubject = actor.Credential.SSOSubject
		}
	}

	principal := &Principal{
		TeamID:           actor.Team.ID,
		IdentityID:       actor.Identity.ID,
		MembershipID:     actor.Membership.ID,
		OwnerID:          actor.OwnerID,
		OwnerName:        actor.Membership.Name,
		CredentialID:     credentialID,
		CredentialExpiry: credentialExpiry,
		Role:             actor.Membership.Role,
		Grants:           append([]string(nil), actor.Membership.Grants...),
		KeyPrefix:        keyPrefix,
		RateLimit:        rateLimit,
		AuthMethod:       authMethod,
		SSOProviderID:    ssoProviderID,
		SSOSubject:       ssoSubject,
		AllowedSpaces:    append([]domain.MemorySpaceAccess(nil), actorAllowedSpaces(actor)...),
	}
	actorContext := requestctx.Actor{
		TeamID:         actor.Team.ID,
		TeamName:       actor.Team.Name,
		IdentityID:     actor.Identity.ID,
		MembershipID:   actor.Membership.ID,
		OwnerID:        actor.OwnerID,
		OwnerName:      actor.Membership.Name,
		CredentialID:   credentialID,
		CredentialName: credentialName,
		AuthMethod:     authMethod,
		Role:           actor.Membership.Role,
		Grants:         append([]string(nil), actor.Membership.Grants...),
		AllowedSpaces:  append([]domain.MemorySpaceAccess(nil), actorAllowedSpaces(actor)...),
	}
	return principal, actorContext, nil
}

func actorAllowedSpaces(actor *domain.AuthenticatedActor) []domain.MemorySpaceAccess {
	if actor == nil {
		return nil
	}
	if actor.Credential != nil {
		return actor.Credential.MemorySpaces()
	}
	return actor.Membership.MemorySpaces()
}

func requestRequiresCSRF(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	default:
		return true
	}
}

func ssoAuthError(err error) error {
	switch {
	case errors.Is(err, accessservice.ErrSSOSessionInvalid):
		return httperr.New(httperr.AUTH_INVALID, "invalid sso session")
	case errors.Is(err, accessservice.ErrSSOCSRFInvalid):
		return httperr.New(httperr.FORBIDDEN, "invalid sso csrf token")
	case errors.Is(err, accessservice.ErrSSOAccessDenied), errors.Is(err, accessservice.ErrSSOProviderDisabled), errors.Is(err, accessservice.ErrSSOEntitlementRefreshStale):
		return httperr.New(httperr.FORBIDDEN, "sso access denied")
	default:
		return httperr.New(httperr.INTERNAL_ERROR, "sso authentication failed")
	}
}

func userPortalSessionAuthError(err error) error {
	switch {
	case errors.Is(err, accessservice.ErrUserPortalSessionInvalid):
		return httperr.New(httperr.AUTH_INVALID, "invalid user portal session")
	case errors.Is(err, accessservice.ErrUserPortalCSRFInvalid):
		return httperr.New(httperr.FORBIDDEN, "invalid user portal csrf token")
	default:
		return httperr.New(httperr.INTERNAL_ERROR, "user portal session authentication failed")
	}
}

// LastUsedRecorder receives an admitted API-credential activity event. Implementations
// own batching and lifecycle; the request path only enqueues an identifier.
type LastUsedRecorder interface {
	RecordLastUsed(id uuid.UUID, at time.Time)
}

// OAuthGrantActivityRecorder receives an admitted built-in OAuth grant use.
// Implementations own coalescing and persistence.
type OAuthGrantActivityRecorder interface {
	RecordGrantUsed(grantID uuid.UUID, at time.Time)
}

// LastUsedMiddleware updates credential last_used_at after earlier middleware has
// admitted the request. Place it after rate limiting to avoid activity writes
// for over-quota valid keys.
func LastUsedMiddleware(recorder LastUsedRecorder) echo.MiddlewareFunc {
	return LastUsedMiddlewareWithGrantActivity(recorder, nil)
}

// LastUsedMiddlewareWithGrantActivity also records the built-in OAuth grant
// that admitted the request. A team_key OAuth grant updates its backing
// credential exactly like a direct API-key request.
func LastUsedMiddlewareWithGrantActivity(recorder LastUsedRecorder, grants OAuthGrantActivityRecorder) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			principal := GetPrincipal(c.Request().Context())
			if principal != nil {
				now := time.Now().UTC()
				if (principal.AuthMethod == "api_key" || principal.AuthMethod == "oauth") && principal.CredentialID != nil && recorder != nil {
					recorder.RecordLastUsed(*principal.CredentialID, now)
				}
				if principal.OAuthGrantID != nil && grants != nil {
					grants.RecordGrantUsed(*principal.OAuthGrantID, now)
				}
			}
			return next(c)
		}
	}
}

const auditCorrelationKey = "dense_mem.audit_correlation"

func auditCorrelationID(c *echo.Context) string {
	if id, ok := c.Get(auditCorrelationKey).(string); ok {
		return id
	}
	return GetCorrelationID(c.Request().Context())
}

// logAuthFailure logs an authentication failure event to the audit accessservice.
func logAuthFailure(c *echo.Context, auditSvc accessservice.AuditService, securitySvc SecurityBanService, profileID *string, reason, message string) {
	logAuthFailureForEntity(c, auditSvc, securitySvc, profileID, "api_key", reason, message)
}

func logOAuthAuthFailure(c *echo.Context, auditSvc accessservice.AuditService, securitySvc SecurityBanService, profileID *string, reason, message string) {
	logAuthFailureForEntity(c, auditSvc, securitySvc, profileID, "oauth", reason, message)
}

func logAuthFailureForEntity(c *echo.Context, auditSvc accessservice.AuditService, securitySvc SecurityBanService, profileID *string, entityType, reason, message string) {
	if securitySvc != nil {
		request := CaptureAuthFailureRequest(c, message)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request().Context()), 5*time.Second)
		if _, err := securitySvc.RecordAuthFailure(ctx, c.RealIP(), authFailureSurface(c), reason, request); err != nil {
			c.Logger().ErrorContext(c.Request().Context(), "security auth failure record failed", "error", err)
		}
		cancel()
	}

	if auditSvc == nil {
		return
	}

	clientIP := c.RealIP()
	correlationID := auditCorrelationID(c)

	metadata := map[string]interface{}{
		"reason":  reason,
		"message": message,
	}

	// Use a background context with timeout for logging
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_ = auditSvc.AuthFailure(ctx, profileID, entityType, "", metadata, clientIP, correlationID)
}

func authFailureSurface(c *echo.Context) string {
	path := c.Path()
	if path == "" {
		path = c.Request().URL.Path
	}
	if path == "/mcp" || strings.HasPrefix(path, "/mcp/") {
		return "mcp"
	}
	return "api"
}

// GetPrincipal retrieves the authenticated principal from the context.
// Returns nil if no principal is found.
func GetPrincipal(ctx context.Context) *Principal {
	if p, ok := ctx.Value(principalContextKey{}).(*Principal); ok {
		return p
	}
	return nil
}

// GetPrincipalInterface retrieves the authenticated principal as the interface type.
//
// Test helpers for injecting Principals live under the build tag `testhelpers`
// in auth_testhelpers.go; production code has no way to construct a Principal
// context.
// This is useful for consumers that want to depend on the interface rather than concrete type.
func GetPrincipalInterface(ctx context.Context) PrincipalInterface {
	return GetPrincipal(ctx)
}

// RequirePrincipal is a helper that returns the principal or an error if not authenticated.
// This is useful for handlers that require authentication.
func RequirePrincipal(ctx context.Context) (*Principal, error) {
	p := GetPrincipal(ctx)
	if p == nil {
		return nil, httperr.New(httperr.AUTH_MISSING, "authentication required")
	}
	return p, nil
}

// RequireAuth is middleware that ensures a principal is present in the context.
// It should be used after AuthMiddleware to enforce authentication on specific routes.
func RequireAuth() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if GetPrincipal(c.Request().Context()) == nil {
				return httperr.New(httperr.AUTH_MISSING, "authentication required")
			}
			return next(c)
		}
	}
}

// Ensure the imports are used
var _ = domain.Credential{}
var _ = http.StatusOK
