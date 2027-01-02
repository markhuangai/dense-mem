package access

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

// Built-in MCP OAuth 2.1 authorization server policy owner (ADR 0024).
//
// Transport-neutral errors. HTTP maps them to raw RFC OAuth JSON on
// /oauth/{register,token,revoke}, to RFC 6749 §4.1.2.1 redirects or an HTML
// 400 on /oauth/authorize, and to httperr envelopes on consent and portal APIs.
var (
	// ErrOAuthASInactive: built-in mode is not the resolved authority (404).
	ErrOAuthASInactive = errors.New("built-in oauth authorization server is not active")
	// ErrOAuthASUnavailable: authority cannot be resolved safely (503).
	ErrOAuthASUnavailable = errors.New("built-in oauth authorization server is unavailable")
	// ErrOAuthRequestInvalid: unknown, expired, or foreign-browser request (400).
	ErrOAuthRequestInvalid = errors.New("oauth authorization request is invalid or expired")
	// ErrOAuthCSRFInvalid: missing or mismatched consent CSRF token (403).
	ErrOAuthCSRFInvalid = errors.New("oauth consent csrf token is invalid")
	// ErrOAuthConsentDenied: uniform inline denial for a key or SSO sign-in that
	// cannot authorize the requested connection (403).
	ErrOAuthConsentDenied = errors.New("oauth consent denied")
	// ErrOAuthKeyInvalid: the presented team_key is not a live credential (401).
	ErrOAuthKeyInvalid = errors.New("oauth consent team key is invalid")
	// ErrOAuthSSOSessionRequired: SSO approval without a valid SSO session (401).
	ErrOAuthSSOSessionRequired = errors.New("oauth consent sso session required")
	// ErrOAuthGrantNotFound: grant is absent, revoked, or not owned (404).
	ErrOAuthGrantNotFound = errors.New("oauth grant not found")
	// ErrOAuthRateLimited: per-IP OAuth endpoint budget exhausted (429).
	ErrOAuthRateLimited = errors.New("oauth rate limit exceeded")
)

// OAuthProtocolError is an RFC 6749 §5.2 / RFC 7591 §3.2.2 / RFC 7009 error.
type OAuthProtocolError struct {
	Status      int
	Code        string
	Description string
	ReasonCode  string
}

func (e *OAuthProtocolError) Error() string { return e.Code + ": " + e.Description }

func newOAuthProtocolError(status int, code, description, reason string) *OAuthProtocolError {
	return &OAuthProtocolError{Status: status, Code: code, Description: description, ReasonCode: reason}
}

func oauthInvalidRequest(description, reason string) *OAuthProtocolError {
	return newOAuthProtocolError(http.StatusBadRequest, "invalid_request", description, reason)
}

// OAuthAuthorizeError is an /oauth/authorize failure. Redirect is true only
// after both client_id and redirect_uri are verified (RFC 6749 §4.1.2.1);
// otherwise the transport renders a non-redirecting HTML 400 page.
type OAuthAuthorizeError struct {
	Redirect    bool
	RedirectURI string
	State       string
	Issuer      string
	Code        string
	Description string
	ReasonCode  string
}

func (e *OAuthAuthorizeError) Error() string { return e.Code + ": " + e.Description }

// OAuthAuthorizeInput is the raw /oauth/authorize query. Resources holds every
// raw "resource" value so duplicate distinct values can be rejected.
type OAuthAuthorizeInput struct {
	ClientID            string
	RedirectURI         string
	ResponseType        string
	State               string
	CodeChallenge       string
	CodeChallengeMethod string
	Scope               string
	Resources           []string
	ClientIP            string
}

// OAuthAuthorizeStart is returned after a pending request is stored. RequestID
// and BrowserBinding are raw secrets: RequestID goes in the SPA URL and
// BrowserBinding in the dense_mem_oauth_browser cookie. Only hashes persist.
type OAuthAuthorizeStart struct {
	RequestID      string
	BrowserBinding string
	ExpiresAt      time.Time
	BasePath       string
}

type OAuthConsentClient struct {
	ClientID         string
	ClientName       string
	RegistrationKind string
	RedirectURI      string
}

// OAuthConsentView is the pre-authentication consent description. It never
// includes a team name.
type OAuthConsentView struct {
	RequestID       string
	Client          OAuthConsentClient
	Resource        string
	ResourceKind    domain.OAuthResourceKind
	ConnectionAlias string
	RequestedScopes []string
	ExpiresAt       time.Time
	CSRFToken       string
}

// OAuthKeyPreview describes what approving with a team_key would grant.
type OAuthKeyPreview struct {
	PreviewID        uuid.UUID
	Personal         bool
	ReadOwnerNotes   bool
	TeamID           uuid.UUID
	TeamName         string
	CredentialName   string
	Role             string
	Scopes           []string
	PrivateMemory    bool
	TeamSharedAccess string // "write", "read", or "none"
}

type OAuthSSOTeamOption struct {
	TeamID           uuid.UUID
	TeamName         string
	Role             string
	Scopes           []string
	TeamSharedAccess string
}

// OAuthSSOConsentView lists the signed-in SSO identity's entitled teams that
// can satisfy the request.
type OAuthSSOConsentView struct {
	ProviderID  uuid.UUID
	DisplayName string
	Email       string
	Teams       []OAuthSSOTeamOption
}

const (
	OAuthApprovalTeamKey = domain.OAuthAuthSourceTeamKey
	OAuthApprovalSSO     = domain.OAuthAuthSourceSSO
)

// OAuthApproval is one explicit consent decision.
type OAuthApproval struct {
	PreviewID       uuid.UUID
	Method          string
	TeamKey         string
	SSOSessionToken string
	SSOCSRFToken    string
	TeamID          *uuid.UUID
}

// OAuthTokenRequest is the parsed /oauth/token form. Resources holds every raw
// "resource" value. RedirectURIPresent distinguishes omission from "".
type OAuthTokenRequest struct {
	GrantType          string
	Code               string
	CodeVerifier       string
	ClientID           string
	RedirectURI        string
	RedirectURIPresent bool
	RefreshToken       string
	Scope              string
	Resources          []string
	ClientIP           string
}

// OAuthTokenResponse is the RFC 6749 §5.1 success body.
type OAuthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

// OAuthASStatus is the Control Portal readiness projection.
type OAuthASStatus struct {
	AuthorityMode      string
	ReasonCode         string
	PublicBaseURL      string
	PortalBaseMismatch bool
	ActiveGrantCount   int64
}

// OAuthAuditActor identifies who performs a portal revocation.
type OAuthAuditActor struct {
	TeamID        uuid.UUID
	CredentialID  *uuid.UUID
	Role          string
	ClientIP      string
	CorrelationID string
}

// OAuthAuthorizationServer is the transport-facing method set. HTTP depends
// on narrower interfaces with these exact signatures.
type OAuthAuthorizationServer interface {
	Authority(context.Context) domain.OAuthAuthority
	RegisterClient(ctx context.Context, body []byte, clientIP string) (*domain.OAuthClient, error)
	BeginAuthorization(ctx context.Context, in OAuthAuthorizeInput) (*OAuthAuthorizeStart, error)
	LoadConsent(ctx context.Context, requestID, browserBinding string) (*OAuthConsentView, error)
	PreviewTeamKey(ctx context.Context, requestID, browserBinding, csrfToken, teamKey, clientIP string) (*OAuthKeyPreview, error)
	SSOConsentOptions(ctx context.Context, requestID, browserBinding, csrfToken, ssoSessionToken string) (*OAuthSSOConsentView, error)
	Approve(ctx context.Context, requestID, browserBinding, csrfToken string, approval OAuthApproval, clientIP string) (string, error)
	Deny(ctx context.Context, requestID, browserBinding, csrfToken string) (string, error)
	ExchangeToken(ctx context.Context, req OAuthTokenRequest) (*OAuthTokenResponse, error)
	RevokeToken(ctx context.Context, token, tokenTypeHint, clientID, clientIP string) error
	AuthenticateBuiltinOAuthBearer(ctx context.Context, raw string, target domain.OAuthResourceTarget) (*domain.AuthenticatedActor, uuid.UUID, error)
	ListOwnedGrants(ctx context.Context, filter domain.OAuthGrantOwnerFilter) ([]*domain.OAuthGrant, error)
	RevokeOwnedGrant(ctx context.Context, filter domain.OAuthGrantOwnerFilter, grantID uuid.UUID, actor OAuthAuditActor) error
	ListGrants(ctx context.Context, teamID *uuid.UUID, limit, offset int) ([]*domain.OAuthGrant, int64, error)
	RevokeGrantAsOperator(ctx context.Context, grantID uuid.UUID, actor OAuthAuditActor) error
	Status(ctx context.Context) (OAuthASStatus, error)
}

// OAuthASAuthorityResolver is implemented by SSOService.ResolveOAuthAuthority.
type OAuthASAuthorityResolver interface {
	ResolveOAuthAuthority(context.Context) domain.OAuthAuthority
	PublicBaseURL(context.Context) (string, error)
	PortalBaseMatches(string) bool
}

// OAuthASSSOAuthority is the SSO policy (SSOService) used for SSO consent and
// for live revalidation of SSO-backed grants and SSO-owned team keys.
type OAuthASSSOAuthority interface {
	ValidateOAuthSSOPortal(context.Context) error
	CurrentSession(ctx context.Context, sessionToken string) (*SSOSessionInfo, error)
	AuthenticateSession(ctx context.Context, sessionToken, csrfToken string, requireCSRF bool) (*domain.AuthenticatedActor, error)
	ValidateMembership(ctx context.Context, membership *domain.Membership) (*domain.Membership, error)
	ValidateCredential(ctx context.Context, credential *domain.Credential) (*domain.Credential, error)
	// EntitlementRenewal classifies entitlement renewal so interactive-only
	// (claims-only) SSO grants can be capped and their expiry reported.
	EntitlementRenewal(ctx context.Context, providerID uuid.UUID, subject string) (SSOEntitlementRenewal, error)
}

// OAuthASSSOStore is the SSO storage subset used to reload live SSO state.
type OAuthASSSOStore interface {
	GetIdentity(ctx context.Context, identityID uuid.UUID) (*domain.SSOIdentity, error)
	ListTeamMembershipsForIdentity(ctx context.Context, identityID uuid.UUID) ([]*domain.SSOTeamMembership, error)
}

// OAuthASCredentialAuthority loads live credential state for team_key grants.
// Both lookups return the fully hydrated active credential, including its key
// hash for the fingerprint check, or nil when absent, revoked, or retired.
type OAuthASCredentialAuthority interface {
	GetActiveByPrefix(ctx context.Context, prefix string) (*domain.Credential, error)
	GetActiveByID(ctx context.Context, id uuid.UUID) (*domain.Credential, error)
}

// OAuthASDeps wires the built-in authorization server.
type OAuthASDeps struct {
	Store              OAuthASStore
	Authority          OAuthASAuthorityResolver
	SSO                OAuthASSSOAuthority
	SSOStore           OAuthASSSOStore
	Credentials        OAuthASCredentialAuthority
	CredentialVerifier interface {
		Verify(context.Context, string, string) (bool, error)
	}
	CredentialLookupPrefixes func(string) []string
	Audit                    AuditService
	Logger                   observability.LogProvider
	// CIMDTransport is a test seam. Production leaves it nil so the service
	// builds its SSRF-guarded transport; there is no runtime bypass.
	CIMDTransport http.RoundTripper
	Now           func() time.Time
}

const (
	// oauthSecretRandomBytes sizes request IDs, browser bindings, CSRF tokens,
	// authorization codes, and opaque token bodies (43 base64url characters).
	oauthSecretRandomBytes = 32
	oauthSecretLength      = 43
	oauthMaxStateBytes     = 2048
	oauthMaxTeamKeyBytes   = 512

	oauthDefaultGrantListLimit = 50
	oauthMaxGrantListLimit     = 200

	oauthTeamSharedWrite = "write"
	oauthTeamSharedRead  = "read"
	oauthTeamSharedNone  = "none"
)

var oauthConnectionAliasPattern = regexp.MustCompile(domain.OAuthConnectionAliasPattern)

// oauthScopeOrder is the canonical scope order used in grants and responses.
var oauthScopeOrder = []string{CredentialScopeRead, CredentialScopeWrite}

// OAuthASService owns built-in authorization-server policy (ADR 0024).
type OAuthASService struct {
	store       OAuthASStore
	authority   OAuthASAuthorityResolver
	sso         OAuthASSSOAuthority
	ssoStore    OAuthASSSOStore
	credentials OAuthASCredentialAuthority
	verifier    interface {
		Verify(context.Context, string, string) (bool, error)
	}
	lookupPrefixes func(string) []string
	audit          AuditService
	logger         observability.LogProvider
	cimd           *cimdResolver
	now            func() time.Time
}

var _ OAuthAuthorizationServer = (*OAuthASService)(nil)

// NewOAuthASService wires the built-in authorization server. Missing required
// dependencies fail closed at use rather than degrading silently.
func NewOAuthASService(deps OAuthASDeps) *OAuthASService {
	now := deps.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	s := &OAuthASService{
		store:          deps.Store,
		authority:      deps.Authority,
		sso:            deps.SSO,
		ssoStore:       deps.SSOStore,
		credentials:    deps.Credentials,
		verifier:       deps.CredentialVerifier,
		lookupPrefixes: deps.CredentialLookupPrefixes,
		audit:          deps.Audit,
		logger:         deps.Logger,
		now:            now,
	}
	s.cimd = newCIMDResolver(deps.CIMDTransport, deps.Store, now)
	return s
}

// Authority returns the resolved MCP OAuth authority.
func (s *OAuthASService) Authority(ctx context.Context) domain.OAuthAuthority {
	if s == nil || s.authority == nil {
		return domain.OAuthAuthority{Mode: domain.OAuthAuthorityUnavailable, ReasonCode: OAuthAuthorityReasonResolverUnavailable}
	}
	return s.authority.ResolveOAuthAuthority(ctx)
}

// builtinAuthority admits only the active built-in mode; every other mode is
// inactive (404) or unavailable (503) and never served by this server.
func (s *OAuthASService) builtinAuthority(ctx context.Context) (domain.OAuthAuthority, error) {
	if s == nil || s.store == nil {
		return domain.OAuthAuthority{}, ErrOAuthASUnavailable
	}
	return requireBuiltinAuthority(s.Authority(ctx))
}

// builtinBearerAuthority retains a cause only when the actual authority read
// reported this request's interruption. An opaque unavailable status, or an
// unrelated outage racing cancellation, keeps the ordinary 503 classification.
func (s *OAuthASService) builtinBearerAuthority(ctx context.Context) (domain.OAuthAuthority, error) {
	if s != nil && s.store != nil {
		if resolver, ok := s.authority.(interface {
			resolveOAuthAuthority(context.Context) (domain.OAuthAuthority, error)
		}); ok {
			authority, cause := resolver.resolveOAuthAuthority(ctx)
			if authority.Mode == domain.OAuthAuthorityUnavailable {
				if interrupted := ctx.Err(); interrupted != nil && errors.Is(cause, interrupted) {
					return authority, fmt.Errorf("%w: %w", ErrOAuthASUnavailable, interrupted)
				}
			}
			return requireBuiltinAuthority(authority)
		}
	}
	return s.builtinAuthority(ctx)
}

func requireBuiltinAuthority(authority domain.OAuthAuthority) (domain.OAuthAuthority, error) {
	switch authority.Mode {
	case domain.OAuthAuthorityBuiltin:
		if authority.BaseURL == "" {
			return authority, ErrOAuthASUnavailable
		}
		return authority, nil
	case domain.OAuthAuthorityUnavailable:
		return authority, ErrOAuthASUnavailable
	default:
		return authority, ErrOAuthASInactive
	}
}

// ValidOAuthConnectionAlias reports whether alias is a valid /mcp/c/<alias>.
func ValidOAuthConnectionAlias(alias string) bool {
	return oauthConnectionAliasPattern.MatchString(alias)
}

// OAuthCanonicalResource returns the canonical RFC 8707 resource URL for an
// MCP target, or "" when the target is not well formed.
func OAuthCanonicalResource(baseURL string, target domain.OAuthResourceTarget) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return ""
	}
	switch target.Kind {
	case domain.OAuthResourceDefault:
		if target.Alias != "" {
			return ""
		}
		return base + "/mcp"
	case domain.OAuthResourceAlias:
		if !ValidOAuthConnectionAlias(target.Alias) {
			return ""
		}
		return base + "/mcp/c/" + target.Alias
	default:
		return ""
	}
}

// ParseOAuthResource accepts only an exact canonical MCP resource URL under
// baseURL: <base>/mcp or <base>/mcp/c/<alias>.
func ParseOAuthResource(baseURL, raw string) (domain.OAuthResourceTarget, bool) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	rest, ok := strings.CutPrefix(raw, base)
	if base == "" || !ok {
		return domain.OAuthResourceTarget{}, false
	}
	var target domain.OAuthResourceTarget
	switch {
	case rest == "/mcp":
		target = domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault}
	case strings.HasPrefix(rest, "/mcp/c/"):
		target = domain.OAuthResourceTarget{Kind: domain.OAuthResourceAlias, Alias: strings.TrimPrefix(rest, "/mcp/c/")}
	default:
		return domain.OAuthResourceTarget{}, false
	}
	if OAuthCanonicalResource(base, target) != raw {
		return domain.OAuthResourceTarget{}, false
	}
	return target, true
}

// oauthRequestedResource applies RFC 8707 to raw resource values: more than
// one distinct value is invalid_target; none selects <base>/mcp.
func oauthRequestedResource(baseURL string, values []string) (string, bool) {
	distinct := make([]string, 0, 1)
	for _, value := range values {
		if !containsString(distinct, value) {
			distinct = append(distinct, value)
		}
	}
	switch len(distinct) {
	case 0:
		target := domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault}
		return OAuthCanonicalResource(baseURL, target), true
	case 1:
		_, ok := ParseOAuthResource(baseURL, distinct[0])
		return distinct[0], ok
	default:
		return "", false
	}
}

// IsBuiltinOAuthAccessToken reports whether raw uses the dmoa_ access-token
// prefix. Dispatch is by prefix; the service validates the exact shape.
func IsBuiltinOAuthAccessToken(raw string) bool {
	return strings.HasPrefix(raw, domain.OAuthAccessTokenPrefix)
}

// IsBuiltinOAuthRefreshToken reports whether raw uses the dmor_ prefix. A
// refresh token is never a bearer credential.
func IsBuiltinOAuthRefreshToken(raw string) bool {
	return strings.HasPrefix(raw, domain.OAuthRefreshTokenPrefix)
}

func validOAuthBase64URL(value string, length int) bool {
	if len(value) != length {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func validOAuthOpaqueToken(raw, prefix string) bool {
	body, ok := strings.CutPrefix(raw, prefix)
	return ok && validOAuthBase64URL(body, oauthSecretLength)
}

// parseOAuthScope parses an RFC 6749 §3.3 scope parameter; unknown scopes
// fail. The result is unique and canonically ordered.
func parseOAuthScope(raw string) ([]string, bool) {
	tokens := strings.Fields(raw)
	for _, token := range tokens {
		if !containsString(oauthScopeOrder, token) {
			return nil, false
		}
	}
	return intersectOAuthGrants(tokens, oauthScopeOrder), true
}

// supportedOAuthScopes keeps only supported scopes from a registered value.
func supportedOAuthScopes(raw string) []string {
	return intersectOAuthGrants(strings.Fields(raw), oauthScopeOrder)
}

// grantableOAuthScopes clamps the requested scopes (all live scopes when none
// were requested) to live effective scopes. A grant always requires read and
// never escalates beyond the live actor.
func grantableOAuthScopes(requested, live []string) ([]string, bool) {
	base := requested
	if len(base) == 0 {
		base = live
	}
	scopes := intersectOAuthGrants(base, live)
	return scopes, hasCredentialScope(scopes, CredentialScopeRead)
}

func oauthScopesSubset(requested, granted []string) bool {
	for _, scope := range requested {
		if !containsString(granted, scope) {
			return false
		}
	}
	return true
}

// oauthMemoryAccess projects ADR 0011 memory capabilities for consent.
func oauthMemoryAccess(scopes []string, spaces []domain.MemorySpaceAccess) (bool, string) {
	access := domain.MemoryCapabilities(scopes, spaces)
	shared := oauthTeamSharedNone
	switch {
	case access.TeamShared.Write:
		shared = oauthTeamSharedWrite
	case access.TeamShared.Read:
		shared = oauthTeamSharedRead
	}
	return access.Private.Read, shared
}

func oauthKeyFingerprint(keyHash string) string {
	return HashSSOToken(keyHash)
}

func oauthBasePath(baseURL string) string {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(parsed.EscapedPath(), "/")
}

// oauthRedirectWithParams appends response parameters to a verified redirect
// URI, preserving its registered query.
func oauthRedirectWithParams(redirectURI string, params ...[2]string) (string, error) {
	parsed, err := url.Parse(redirectURI)
	if err != nil {
		return "", fmt.Errorf("parse verified redirect uri: %w", err)
	}
	query := parsed.Query()
	for _, param := range params {
		if param[1] != "" {
			query.Set(param[0], param[1])
		}
	}
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

// BeginAuthorization validates an /oauth/authorize request and stores it for
// browser consent. The client and redirect URI are verified before any error
// can redirect (RFC 6749 §4.1.2.1).
func (s *OAuthASService) BeginAuthorization(ctx context.Context, in OAuthAuthorizeInput) (start *OAuthAuthorizeStart, err error) {
	started := time.Now()
	authority, err := s.builtinAuthority(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err == nil {
			return
		}
		var authorizeErr *OAuthAuthorizeError
		if errors.As(err, &authorizeErr) {
			s.log(ctx, slog.LevelWarn, "oauth_authorize_rejected", oauthStageAuthorizeInit,
				oauthClientLogID(in.ClientID),
				observability.String("oauth_error", authorizeErr.Code),
				oauthReasonAttr(authorizeErr.ReasonCode),
				observability.Bool("redirect", authorizeErr.Redirect),
				observability.String("pkce_method", in.CodeChallengeMethod),
				observability.Int("resource_count", len(in.Resources)),
				observability.ClientIP(in.ClientIP),
				oauthDurationAttr(started))
			return
		}
		s.log(ctx, slog.LevelError, "oauth_authorize_failed", oauthStageAuthorizeInit,
			oauthClientLogID(in.ClientID), oauthReasonAttr("internal_error"),
			observability.String("error", err.Error()), oauthDurationAttr(started))
	}()

	client, err := s.authorizeClient(ctx, in.ClientID, in.ClientIP)
	if err != nil {
		return nil, err
	}
	redirectURI := in.RedirectURI
	if redirectURI == "" {
		if len(client.RedirectURIs) != 1 {
			return nil, &OAuthAuthorizeError{Code: "invalid_request", Description: "redirect_uri is required", ReasonCode: "invalid_redirect_uri"}
		}
		redirectURI = client.RedirectURIs[0]
	}
	if !oauthRedirectURIRegistered(client.RedirectURIs, redirectURI) {
		return nil, &OAuthAuthorizeError{Code: "invalid_request", Description: "redirect_uri is not registered for this client", ReasonCode: "invalid_redirect_uri"}
	}

	state := in.State
	fail := func(code, description, reason string) error {
		return &OAuthAuthorizeError{Redirect: true, RedirectURI: redirectURI, State: state, Issuer: authority.BaseURL, Code: code, Description: description, ReasonCode: reason}
	}
	if len(state) > oauthMaxStateBytes {
		state = ""
		return nil, fail("invalid_request", "state is too long", "state_invalid")
	}
	if in.ResponseType != oauthResponseTypeCode {
		return nil, fail("invalid_request", "response_type must be code", "unsupported_response_type")
	}
	switch {
	case in.CodeChallenge == "":
		return nil, fail("invalid_request", "code_challenge is required", "pkce_required")
	case in.CodeChallengeMethod == "" || in.CodeChallengeMethod == "plain":
		return nil, fail("invalid_request", "code_challenge_method must be S256", "pkce_plain_rejected")
	case in.CodeChallengeMethod != domain.OAuthCodeChallengeS256:
		return nil, fail("invalid_request", "code_challenge_method must be S256", "pkce_method_unsupported")
	case !validOAuthBase64URL(in.CodeChallenge, oauthSecretLength):
		return nil, fail("invalid_request", "code_challenge is malformed", "pkce_challenge_invalid")
	}
	resource, ok := oauthRequestedResource(authority.BaseURL, in.Resources)
	if !ok {
		return nil, fail("invalid_target", "resource must be one canonical Dense-Mem MCP URL", "invalid_target")
	}
	scopes, ok := parseOAuthScope(in.Scope)
	if !ok {
		return nil, fail("invalid_scope", "scope may contain only read and write", "invalid_scope")
	}
	if len(scopes) > 0 && !hasCredentialScope(scopes, CredentialScopeRead) {
		return nil, fail("invalid_scope", "scope must include read", "invalid_scope")
	}

	requestID, err := secureRandomToken(oauthSecretRandomBytes)
	if err != nil {
		return nil, fmt.Errorf("generate oauth request id: %w", err)
	}
	binding, err := secureRandomToken(oauthSecretRandomBytes)
	if err != nil {
		return nil, fmt.Errorf("generate oauth browser binding: %w", err)
	}
	ctx = withOAuthSecrets(ctx, requestID, binding)
	now := s.now()
	record := &domain.OAuthAuthRequest{
		RequestHash:         HashSSOToken(requestID),
		BrowserBindingHash:  HashSSOToken(binding),
		ClientID:            client.ClientID,
		RedirectURI:         redirectURI,
		State:               state,
		CodeChallenge:       in.CodeChallenge,
		CodeChallengeMethod: domain.OAuthCodeChallengeS256,
		Resource:            resource,
		RequestedScopes:     append([]string{}, scopes...),
		ExpiresAt:           now.Add(domain.OAuthAuthRequestTTL),
		CreatedAt:           now,
	}
	if err := s.store.CreateAuthRequest(ctx, record); err != nil {
		return nil, fmt.Errorf("store oauth authorization request: %w", err)
	}
	s.log(ctx, slog.LevelDebug, "oauth_authorize_started", oauthStageAuthorizeInit,
		oauthRequestIDAttr(record.RequestHash),
		observability.String("oauth_client_id", client.ClientID),
		observability.String("registration_kind", client.RegistrationKind),
		observability.String("resource", resource),
		observability.String("pkce_method", domain.OAuthCodeChallengeS256),
		observability.LogAttr{Key: "requested_scopes", Value: record.RequestedScopes},
		oauthDurationAttr(started))
	return &OAuthAuthorizeStart{
		RequestID:      requestID,
		BrowserBinding: binding,
		ExpiresAt:      record.ExpiresAt,
		BasePath:       oauthBasePath(authority.BaseURL),
	}, nil
}

// authorizeClient resolves a registered DCR client or a CIMD client. Any
// unverifiable client is a non-redirecting error.
func (s *OAuthASService) authorizeClient(ctx context.Context, clientID, clientIP string) (*domain.OAuthClient, error) {
	unverified := &OAuthAuthorizeError{Code: "invalid_client", Description: "client_id is not a verified client", ReasonCode: "client_unverified"}
	switch {
	case clientID == "":
		return nil, &OAuthAuthorizeError{Code: "invalid_request", Description: "client_id is required", ReasonCode: "client_unverified"}
	case strings.HasPrefix(clientID, "https://"):
		client, err := s.resolveCIMDClient(ctx, clientID, clientIP)
		if err != nil {
			var fetchErr *cimdFetchError
			if (errors.As(err, &fetchErr) && fetchErr.reason == "store_unavailable") || ctx.Err() != nil {
				return nil, err
			}
			return nil, unverified
		}
		return client, nil
	case !strings.HasPrefix(clientID, oauthDCRClientIDPrefix) ||
		!validOAuthBase64URL(strings.TrimPrefix(clientID, oauthDCRClientIDPrefix), oauthDCRClientIDRandomLength):
		return nil, unverified
	}
	client, err := s.store.GetClient(ctx, clientID)
	if err != nil {
		return nil, fmt.Errorf("load oauth client: %w", err)
	}
	if client == nil || client.RegistrationKind != domain.OAuthRegistrationDCR {
		return nil, unverified
	}
	return client, nil
}

// pendingRequest loads an unexpired request bound to this browser. Unknown,
// expired, and foreign-browser requests are indistinguishable to the caller.
func (s *OAuthASService) pendingRequest(ctx context.Context, baseURL, requestID, browserBinding string) (*domain.OAuthAuthRequest, string, string, error) {
	if !validOAuthBase64URL(requestID, oauthSecretLength) || !validOAuthBase64URL(browserBinding, oauthSecretLength) {
		return nil, "", "", oauthReason(ErrOAuthRequestInvalid, "request_unknown")
	}
	requestHash, bindingHash := HashSSOToken(requestID), HashSSOToken(browserBinding)
	request, err := s.store.GetAuthRequest(ctx, requestHash, bindingHash, s.now())
	switch {
	case errors.Is(err, domain.ErrOAuthBrowserMismatch):
		return nil, "", "", oauthReason(ErrOAuthRequestInvalid, "browser_mismatch")
	case errors.Is(err, domain.ErrOAuthRecordExpired):
		return nil, "", "", oauthReason(ErrOAuthRequestInvalid, "request_expired")
	case errors.Is(err, domain.ErrOAuthRecordNotFound):
		return nil, "", "", oauthReason(ErrOAuthRequestInvalid, "request_unknown")
	case err != nil:
		return nil, "", "", fmt.Errorf("load oauth authorization request: %w", err)
	case request == nil:
		return nil, "", "", oauthReason(ErrOAuthRequestInvalid, "request_unknown")
	}
	if _, ok := ParseOAuthResource(baseURL, request.Resource); !ok || request.RequestedTeamID != nil {
		return nil, "", "", oauthReason(ErrOAuthRequestInvalid, "invalid_target")
	}
	return request, requestHash, bindingHash, nil
}

// consentRequest additionally requires the per-request consent CSRF token.
func (s *OAuthASService) consentRequest(ctx context.Context, baseURL, requestID, browserBinding, csrfToken string) (*domain.OAuthAuthRequest, string, string, error) {
	request, requestHash, bindingHash, err := s.pendingRequest(ctx, baseURL, requestID, browserBinding)
	if err != nil {
		return nil, "", "", err
	}
	if !hashMatches(csrfToken, request.CSRFHash) {
		return nil, "", "", oauthReason(ErrOAuthCSRFInvalid, "csrf_invalid")
	}
	return request, requestHash, bindingHash, nil
}

func (s *OAuthASService) logConsentFailure(ctx context.Context, requestHash, method string, request *domain.OAuthAuthRequest, teamID *uuid.UUID, err error) {
	reason := OAuthErrorReasonCode(err)
	level := slog.LevelWarn
	switch {
	case reason != "":
	case errors.Is(err, ErrOAuthASInactive):
		reason = "authority_inactive"
	case errors.Is(err, ErrOAuthASUnavailable):
		reason = "authority_unavailable"
	default:
		reason, level = "internal_error", slog.LevelError
	}
	attrs := []observability.LogAttr{
		oauthRequestIDAttr(requestHash),
		observability.String("auth_method", method),
		oauthReasonAttr(reason),
		observability.String("error", err.Error()),
	}
	if request != nil {
		attrs = append(attrs, observability.String("oauth_client_id", request.ClientID))
	}
	attrs = append(attrs, oauthOptionalUUIDAttrs("team_id", teamID)...)
	s.log(ctx, level, "oauth_consent_rejected", oauthStageConsentAuth, attrs...)
}

// LoadConsent returns the pre-authentication consent view and rotates the
// per-request CSRF token. It never reveals a team name.
func (s *OAuthASService) LoadConsent(ctx context.Context, requestID, browserBinding string) (view *OAuthConsentView, err error) {
	ctx = withOAuthSecrets(ctx, requestID, browserBinding)
	requestHash := HashSSOToken(requestID)
	var request *domain.OAuthAuthRequest
	defer func() {
		if err != nil {
			s.logConsentFailure(ctx, requestHash, "", request, nil, err)
		}
	}()
	authority, err := s.builtinAuthority(ctx)
	if err != nil {
		return nil, err
	}
	request, _, bindingHash, err := s.pendingRequest(ctx, authority.BaseURL, requestID, browserBinding)
	if err != nil {
		return nil, err
	}
	client, err := s.store.GetClient(ctx, request.ClientID)
	if err != nil {
		return nil, fmt.Errorf("load oauth client: %w", err)
	}
	if client == nil {
		return nil, oauthReason(ErrOAuthRequestInvalid, "client_unverified")
	}
	target, ok := ParseOAuthResource(authority.BaseURL, request.Resource)
	if !ok {
		return nil, oauthReason(ErrOAuthRequestInvalid, "invalid_target")
	}
	csrfToken, err := secureRandomToken(oauthSecretRandomBytes)
	if err != nil {
		return nil, fmt.Errorf("generate oauth consent csrf token: %w", err)
	}
	ctx = withOAuthSecrets(ctx, csrfToken)
	if err := s.store.SetAuthRequestCSRF(ctx, requestHash, bindingHash, HashSSOToken(csrfToken), s.now()); err != nil {
		if errors.Is(err, domain.ErrOAuthRecordNotFound) || errors.Is(err, domain.ErrOAuthRecordExpired) || errors.Is(err, domain.ErrOAuthBrowserMismatch) {
			return nil, oauthReason(ErrOAuthRequestInvalid, "request_expired")
		}
		return nil, fmt.Errorf("store oauth consent csrf token: %w", err)
	}
	return &OAuthConsentView{
		RequestID: requestID,
		Client: OAuthConsentClient{
			ClientID:         client.ClientID,
			ClientName:       client.ClientName,
			RegistrationKind: client.RegistrationKind,
			RedirectURI:      request.RedirectURI,
		},
		Resource:        request.Resource,
		ResourceKind:    target.Kind,
		ConnectionAlias: target.Alias,
		RequestedScopes: append([]string{}, request.RequestedScopes...),
		ExpiresAt:       request.ExpiresAt,
		CSRFToken:       csrfToken,
	}, nil
}

// verifyTeamKey authenticates a presented team_key exactly like MCP bearer
// authentication: bounded Argon2id verification of the prefix-selected active
// credential, then SSO entitlement validation for SSO-owned keys.
func (s *OAuthASService) verifyTeamKey(ctx context.Context, teamKey string) (*domain.Credential, string, error) {
	if s.verifier == nil || s.lookupPrefixes == nil || s.credentials == nil {
		return nil, "", oauthReason(ErrOAuthASUnavailable, "credential_verifier_unavailable")
	}
	if teamKey == "" || len(teamKey) > oauthMaxTeamKeyBytes {
		return nil, "", oauthReason(ErrOAuthKeyInvalid, "key_invalid")
	}
	var credential *domain.Credential
	for _, prefix := range s.lookupPrefixes(teamKey) {
		found, err := s.credentials.GetActiveByPrefix(ctx, prefix)
		if err != nil {
			return nil, "", fmt.Errorf("lookup team key: %w", err)
		}
		if found != nil {
			credential = found
			break
		}
	}
	switch {
	case credential == nil:
		return nil, "", oauthReason(ErrOAuthKeyInvalid, "key_invalid")
	case credential.RevokedAt != nil:
		return nil, "", oauthReason(ErrOAuthKeyInvalid, "key_revoked")
	case credential.ExpiresAt != nil && !credential.ExpiresAt.After(s.now()):
		return nil, "", oauthReason(ErrOAuthKeyInvalid, "key_expired")
	}
	verified, err := s.verifier.Verify(ctx, teamKey, credential.KeyHash)
	if err != nil {
		return nil, "", oauthReason(ErrOAuthASUnavailable, "credential_verifier_unavailable")
	}
	if !verified || credential.TeamID == uuid.Nil || credential.KeyHash == "" {
		return nil, "", oauthReason(ErrOAuthKeyInvalid, "key_invalid")
	}
	fingerprint := oauthKeyFingerprint(credential.KeyHash)
	if credential.OwnerIdentityID == nil {
		return credential, fingerprint, nil
	}
	if s.sso == nil {
		return nil, "", oauthReason(ErrOAuthASUnavailable, "sso_unavailable")
	}
	validated, err := s.sso.ValidateCredential(ctx, credential)
	switch {
	case err == nil && validated != nil:
		return validated, fingerprint, nil
	case ssoVerificationUnavailable(err):
		return nil, "", oauthReason(ErrOAuthASUnavailable, "sso_verification_unavailable")
	case err == nil, errors.Is(err, ErrSSOAccessDenied), errors.Is(err, ErrSSOProviderDisabled), errors.Is(err, ErrSSOEntitlementRefreshStale):
		return nil, "", oauthReason(ErrOAuthConsentDenied, "sso_key_entitlement_denied")
	default:
		return nil, "", fmt.Errorf("validate sso-owned team key: %w", err)
	}
}

// PreviewTeamKey proves a team_key and describes what approving would grant.
func (s *OAuthASService) PreviewTeamKey(ctx context.Context, requestID, browserBinding, csrfToken, teamKey, clientIP string) (preview *OAuthKeyPreview, err error) {
	ctx = withOAuthSecrets(ctx, requestID, browserBinding, csrfToken, teamKey)
	requestHash := HashSSOToken(requestID)
	var (
		request *domain.OAuthAuthRequest
		teamID  *uuid.UUID
	)
	defer func() {
		if err != nil {
			s.logConsentFailure(ctx, requestHash, OAuthApprovalTeamKey, request, teamID, err)
		}
	}()
	authority, err := s.builtinAuthority(ctx)
	if err != nil {
		return nil, err
	}
	if request, _, _, err = s.consentRequest(ctx, authority.BaseURL, requestID, browserBinding, csrfToken); err != nil {
		return nil, err
	}
	credential, _, err := s.verifyTeamKey(ctx, teamKey)
	if err != nil {
		return nil, err
	}
	teamID = &credential.TeamID
	scopes, ok := grantableOAuthScopes(request.RequestedScopes, credential.Scopes)
	if !ok {
		return nil, oauthReason(ErrOAuthConsentDenied, "scope_unsatisfiable")
	}
	privateMemory, teamShared := oauthMemoryAccess(scopes, credential.MemorySpaces())
	previewID := uuid.New()
	if err := s.store.SaveKeyPreview(ctx, requestHash, HashSSOToken(browserBinding), HashSSOToken(csrfToken), credential.Consent(previewID, scopes), s.now()); err != nil {
		return nil, oauthReason(ErrOAuthConsentDenied, "preview_unavailable")
	}
	return &OAuthKeyPreview{
		PreviewID: previewID, Personal: credential.Class == domain.PersonalCredential, ReadOwnerNotes: credential.ReadOwnerNotes,
		TeamID:           credential.TeamID,
		TeamName:         credential.TeamName,
		CredentialName:   credential.Name,
		Role:             credential.GetRole(),
		Scopes:           scopes,
		PrivateMemory:    privateMemory,
		TeamSharedAccess: teamShared,
	}, nil
}

// verifySSOSession loads the signed-in SSO identity without changing the
// portal session's selected team.
func (s *OAuthASService) verifySSOSession(ctx context.Context, sessionToken string) (*SSOSessionInfo, error) {
	if err := s.validateSSOPortal(ctx); err != nil {
		return nil, err
	}
	if s.sso == nil || strings.TrimSpace(sessionToken) == "" {
		return nil, oauthReason(ErrOAuthSSOSessionRequired, "sso_session_invalid")
	}
	info, err := s.sso.CurrentSession(ctx, sessionToken)
	switch {
	case ssoVerificationUnavailable(err):
		return nil, oauthReason(ErrOAuthASUnavailable, "sso_verification_unavailable")
	case errors.Is(err, ErrSSOSessionInvalid):
		return nil, oauthReason(ErrOAuthSSOSessionRequired, "sso_session_invalid")
	case errors.Is(err, ErrSSOAccessDenied), errors.Is(err, ErrSSOProviderDisabled), errors.Is(err, ErrSSOEntitlementRefreshStale):
		return nil, oauthReason(ErrOAuthConsentDenied, "team_not_entitled")
	case err != nil:
		return nil, fmt.Errorf("load sso session: %w", err)
	case info == nil:
		return nil, oauthReason(ErrOAuthSSOSessionRequired, "sso_session_invalid")
	case !info.Identity.Active:
		return nil, oauthReason(ErrOAuthConsentDenied, "sso_identity_inactive")
	}
	return info, nil
}

func ssoConsentMembershipMatches(info *SSOSessionInfo, membership domain.Membership, teamID uuid.UUID) bool {
	return membership.TeamID == teamID &&
		membership.ActorIdentityID == info.Identity.ID &&
		membership.SSOProviderID != nil && *membership.SSOProviderID == info.Identity.ProviderID
}

// SSOConsentOptions lists the signed-in identity's entitled teams that can
// satisfy the request.
func (s *OAuthASService) SSOConsentOptions(ctx context.Context, requestID, browserBinding, csrfToken, ssoSessionToken string) (view *OAuthSSOConsentView, err error) {
	ctx = withOAuthSecrets(ctx, requestID, browserBinding, csrfToken, ssoSessionToken)
	requestHash := HashSSOToken(requestID)
	var request *domain.OAuthAuthRequest
	defer func() {
		if err != nil {
			s.logConsentFailure(ctx, requestHash, OAuthApprovalSSO, request, nil, err)
		}
	}()
	authority, err := s.builtinAuthority(ctx)
	if err != nil {
		return nil, err
	}
	if request, _, _, err = s.consentRequest(ctx, authority.BaseURL, requestID, browserBinding, csrfToken); err != nil {
		return nil, err
	}
	info, err := s.verifySSOSession(ctx, ssoSessionToken)
	if err != nil {
		return nil, err
	}
	options := make([]OAuthSSOTeamOption, 0, len(info.Teams))
	for _, team := range info.Teams {
		if !ssoConsentMembershipMatches(info, team.Membership, team.Team.ID) {
			continue
		}
		scopes, ok := grantableOAuthScopes(request.RequestedScopes, team.Membership.Grants)
		if !ok {
			continue
		}
		_, teamShared := oauthMemoryAccess(scopes, team.Membership.MemorySpaces())
		options = append(options, OAuthSSOTeamOption{
			TeamID:           team.Team.ID,
			TeamName:         team.Team.Name,
			Role:             team.Membership.Role,
			Scopes:           scopes,
			TeamSharedAccess: teamShared,
		})
	}
	if len(options) == 0 {
		return nil, oauthReason(ErrOAuthConsentDenied, "team_not_entitled")
	}
	return &OAuthSSOConsentView{
		ProviderID:  info.Identity.ProviderID,
		DisplayName: info.Identity.DisplayName,
		Email:       info.Identity.Email,
		Teams:       options,
	}, nil
}

// ssoApprovalMembership proves the SSO session with its CSRF token and
// revalidates the chosen team's membership. It never switches the session team.
func (s *OAuthASService) ssoApprovalMembership(ctx context.Context, approval OAuthApproval) (*domain.Membership, error) {
	if err := s.validateSSOPortal(ctx); err != nil {
		return nil, err
	}
	if approval.TeamID == nil || *approval.TeamID == uuid.Nil {
		return nil, oauthReason(ErrOAuthRequestInvalid, "team_required")
	}
	if s.sso == nil || strings.TrimSpace(approval.SSOSessionToken) == "" {
		return nil, oauthReason(ErrOAuthSSOSessionRequired, "sso_session_invalid")
	}
	actor, err := s.sso.AuthenticateSession(ctx, approval.SSOSessionToken, approval.SSOCSRFToken, true)
	switch {
	case ssoVerificationUnavailable(err):
		return nil, oauthReason(ErrOAuthASUnavailable, "sso_verification_unavailable")
	case errors.Is(err, ErrSSOSessionInvalid):
		return nil, oauthReason(ErrOAuthSSOSessionRequired, "sso_session_invalid")
	case errors.Is(err, ErrSSOCSRFInvalid):
		return nil, oauthReason(ErrOAuthCSRFInvalid, "sso_csrf_invalid")
	case errors.Is(err, ErrSSOAccessDenied), errors.Is(err, ErrSSOProviderDisabled), errors.Is(err, ErrSSOEntitlementRefreshStale):
		return nil, oauthReason(ErrOAuthConsentDenied, "team_not_entitled")
	case err != nil:
		return nil, fmt.Errorf("authenticate sso session: %w", err)
	case actor == nil:
		return nil, oauthReason(ErrOAuthSSOSessionRequired, "sso_session_invalid")
	}
	info, err := s.verifySSOSession(ctx, approval.SSOSessionToken)
	if err != nil {
		return nil, err
	}
	if actor.Identity.ID != info.Identity.ID {
		return nil, oauthReason(ErrOAuthSSOSessionRequired, "sso_session_invalid")
	}
	for _, team := range info.Teams {
		if team.Team.ID != *approval.TeamID {
			continue
		}
		membership := team.Membership
		membership.Grants = append([]string(nil), team.Membership.Grants...)
		validated, err := s.sso.ValidateMembership(ctx, &membership)
		switch {
		case ssoVerificationUnavailable(err):
			return nil, oauthReason(ErrOAuthASUnavailable, "sso_verification_unavailable")
		case errors.Is(err, ErrSSOAccessDenied), errors.Is(err, ErrSSOProviderDisabled), errors.Is(err, ErrSSOEntitlementRefreshStale):
			return nil, oauthReason(ErrOAuthConsentDenied, "team_not_entitled")
		case err != nil:
			return nil, fmt.Errorf("validate sso membership: %w", err)
		case validated == nil || !ssoConsentMembershipMatches(info, *validated, team.Team.ID):
			return nil, oauthReason(ErrOAuthConsentDenied, "team_not_entitled")
		}
		return validated, nil
	}
	return nil, oauthReason(ErrOAuthConsentDenied, "team_not_entitled")
}

// Approve records explicit consent: it atomically consumes the pending request,
// stores a single-use code bound to the client, exact redirect URI, PKCE
// challenge, resource, and subject, and returns the client redirect URL.
func (s *OAuthASService) Approve(ctx context.Context, requestID, browserBinding, csrfToken string, approval OAuthApproval, clientIP string) (redirectURL string, err error) {
	ctx = withOAuthSecrets(ctx, requestID, browserBinding, csrfToken, approval.TeamKey, approval.SSOSessionToken, approval.SSOCSRFToken)
	requestHash := HashSSOToken(requestID)
	var (
		request *domain.OAuthAuthRequest
		teamID  *uuid.UUID
	)
	defer func() {
		if err != nil {
			s.logConsentFailure(ctx, requestHash, approval.Method, request, teamID, err)
		}
	}()
	authority, err := s.builtinAuthority(ctx)
	if err != nil {
		return "", err
	}
	request, _, bindingHash, err := s.consentRequest(ctx, authority.BaseURL, requestID, browserBinding, csrfToken)
	if err != nil {
		return "", err
	}

	var approvingKey *domain.Credential
	var (
		subject domain.OAuthGrantSubject
		live    []string
	)
	switch approval.Method {
	case OAuthApprovalTeamKey:
		credential, fingerprint, verifyErr := s.verifyTeamKey(ctx, approval.TeamKey)
		if verifyErr != nil {
			return "", verifyErr
		}
		if approval.PreviewID == uuid.Nil {
			return "", oauthReason(ErrOAuthConsentDenied, "key_preview_required")
		}
		approvingKey = credential
		teamID = &credential.TeamID
		credentialID := credential.ID
		subject = domain.OAuthGrantSubject{
			AuthSource:               domain.OAuthAuthSourceTeamKey,
			TeamID:                   credential.TeamID,
			IdentityID:               credential.ActorIdentityID,
			MembershipID:             credential.MembershipID,
			OwnerID:                  credential.OwnerID,
			CredentialID:             &credentialID,
			CredentialKeyFingerprint: fingerprint,
		}
		if credential.SSOCheck != nil {
			ctx = accesscontract.WithSSOEntitlementCheck(ctx, *credential.SSOCheck)
		}
		live = credential.Scopes
	case OAuthApprovalSSO:
		membership, membershipErr := s.ssoApprovalMembership(ctx, approval)
		if membershipErr != nil {
			return "", membershipErr
		}
		if membership.SSOCheck != nil {
			ctx = accesscontract.WithSSOEntitlementCheck(ctx, *membership.SSOCheck)
		}
		teamID = &membership.TeamID
		providerID := *membership.SSOProviderID
		subject = domain.OAuthGrantSubject{
			AuthSource:    domain.OAuthAuthSourceSSO,
			TeamID:        membership.TeamID,
			IdentityID:    membership.ActorIdentityID,
			MembershipID:  membership.ID,
			OwnerID:       membership.OwnerID,
			SSOProviderID: &providerID,
		}
		live = membership.Grants
	default:
		return "", oauthReason(ErrOAuthRequestInvalid, "approval_method_invalid")
	}
	scopes, ok := grantableOAuthScopes(request.RequestedScopes, live)
	if !ok {
		return "", oauthReason(ErrOAuthConsentDenied, "scope_unsatisfiable")
	}
	if !subject.Valid() {
		return "", oauthReason(ErrOAuthConsentDenied, "subject_invalid")
	}

	code, err := secureRandomToken(oauthSecretRandomBytes)
	if err != nil {
		return "", fmt.Errorf("generate authorization code: %w", err)
	}
	ctx = withOAuthSecrets(ctx, code)
	now := s.now()
	record := &domain.OAuthAuthorizationCode{
		CodeHash:            HashSSOToken(code),
		ClientID:            request.ClientID,
		RedirectURI:         request.RedirectURI,
		CodeChallenge:       request.CodeChallenge,
		CodeChallengeMethod: domain.OAuthCodeChallengeS256,
		Subject:             subject,
		Resource:            request.Resource,
		Scopes:              scopes,
		ExpiresAt:           now.Add(domain.OAuthAuthorizationCodeTTL),
		CreatedAt:           now,
	}
	if approvingKey != nil {
		consent := approvingKey.Consent(approval.PreviewID, scopes)
		record.KeyPreview = &consent
	}
	if err := s.store.ConsumeAuthRequestForCode(ctx, requestHash, bindingHash, HashSSOToken(csrfToken), record, now); err != nil {
		if errors.Is(err, domain.ErrOAuthRecordNotFound) || errors.Is(err, domain.ErrOAuthRecordExpired) || errors.Is(err, domain.ErrOAuthBrowserMismatch) {
			return "", oauthReason(ErrOAuthRequestInvalid, "request_consumed")
		}
		return "", fmt.Errorf("store authorization code: %w", err)
	}
	redirectURL, err = oauthRedirectWithParams(request.RedirectURI,
		[2]string{"code", code}, [2]string{"state", request.State}, [2]string{"iss", authority.BaseURL})
	if err != nil {
		return "", err
	}
	s.log(ctx, slog.LevelInfo, "oauth_consent_approved", oauthStageConsentOK,
		oauthRequestIDAttr(requestHash),
		observability.String("oauth_client_id", request.ClientID),
		observability.String("auth_method", approval.Method),
		oauthUUIDAttr("team_id", subject.TeamID),
		oauthUUIDAttr("profile_id", subject.OwnerID),
		observability.String("resource", request.Resource),
		observability.LogAttr{Key: "scopes", Value: scopes},
		observability.ClientIP(clientIP))
	return redirectURL, nil
}

// Deny consumes the pending request and returns an access_denied redirect.
func (s *OAuthASService) Deny(ctx context.Context, requestID, browserBinding, csrfToken string) (redirectURL string, err error) {
	ctx = withOAuthSecrets(ctx, requestID, browserBinding, csrfToken)
	requestHash := HashSSOToken(requestID)
	var request *domain.OAuthAuthRequest
	defer func() {
		if err != nil {
			s.logConsentFailure(ctx, requestHash, "", request, nil, err)
		}
	}()
	authority, err := s.builtinAuthority(ctx)
	if err != nil {
		return "", err
	}
	request, _, bindingHash, err := s.consentRequest(ctx, authority.BaseURL, requestID, browserBinding, csrfToken)
	if err != nil {
		return "", err
	}
	deleted, err := s.store.DeleteAuthRequest(ctx, requestHash, bindingHash, HashSSOToken(csrfToken), s.now())
	if err != nil {
		if errors.Is(err, domain.ErrOAuthRecordNotFound) || errors.Is(err, domain.ErrOAuthRecordExpired) || errors.Is(err, domain.ErrOAuthBrowserMismatch) {
			return "", oauthReason(ErrOAuthRequestInvalid, "request_consumed")
		}
		return "", fmt.Errorf("delete oauth authorization request: %w", err)
	}
	if deleted == nil {
		deleted = request
	}
	redirectURL, err = oauthRedirectWithParams(deleted.RedirectURI,
		[2]string{"error", "access_denied"},
		[2]string{"error_description", "The user denied the authorization request."},
		[2]string{"state", deleted.State},
		[2]string{"iss", authority.BaseURL})
	if err != nil {
		return "", err
	}
	s.log(ctx, slog.LevelInfo, "oauth_consent_denied", oauthStageConsentDeny,
		oauthRequestIDAttr(requestHash),
		observability.String("oauth_client_id", deleted.ClientID),
		observability.String("resource", deleted.Resource))
	return redirectURL, nil
}

func validOAuthOwnerFilter(filter domain.OAuthGrantOwnerFilter) bool {
	if filter.TeamID == uuid.Nil {
		return false
	}
	switch filter.AuthSource {
	case domain.OAuthAuthSourceTeamKey:
		return filter.CredentialID != nil && *filter.CredentialID != uuid.Nil && filter.IdentityID == nil
	case domain.OAuthAuthSourceSSO:
		return filter.IdentityID != nil && *filter.IdentityID != uuid.Nil && filter.CredentialID == nil
	default:
		return false
	}
}

var errOAuthOwnerFilterInvalid = errors.New("oauth grant owner filter is invalid")

// A released source retains its frozen grants. Both portals advertise only
// scopes that the current server supports, without changing stored authority.
func portalOAuthGrants(grants []*domain.OAuthGrant) []*domain.OAuthGrant {
	for i, grant := range grants {
		if grant != nil {
			projected := *grant
			projected.Scopes = intersectOAuthGrants(grant.Scopes, oauthScopeOrder)
			grants[i] = &projected
		}
	}
	return grants
}

// ListOwnedGrants lists the caller's own active grants in one team.
func (s *OAuthASService) ListOwnedGrants(ctx context.Context, filter domain.OAuthGrantOwnerFilter) ([]*domain.OAuthGrant, error) {
	if s == nil || s.store == nil {
		return nil, ErrOAuthASUnavailable
	}
	if !validOAuthOwnerFilter(filter) {
		return nil, errOAuthOwnerFilterInvalid
	}
	grants, err := s.store.ListOwnedGrants(ctx, filter, s.now())
	if err != nil {
		return nil, fmt.Errorf("list owned oauth grants: %w", err)
	}
	return portalOAuthGrants(grants), nil
}

// RevokeOwnedGrant revokes one of the caller's own grants. Unknown, foreign,
// and inactive grants are the same not-found outcome.
func (s *OAuthASService) RevokeOwnedGrant(ctx context.Context, filter domain.OAuthGrantOwnerFilter, grantID uuid.UUID, actor OAuthAuditActor) error {
	if s == nil || s.store == nil {
		return ErrOAuthASUnavailable
	}
	if !validOAuthOwnerFilter(filter) || grantID == uuid.Nil {
		return ErrOAuthGrantNotFound
	}
	grant, err := s.store.RevokeOwnedGrant(ctx, filter, grantID, domain.OAuthRevokedByUser, s.now())
	if err != nil {
		return fmt.Errorf("revoke owned oauth grant: %w", err)
	}
	if grant == nil {
		return ErrOAuthGrantNotFound
	}
	s.recordGrantRevocation(ctx, grant, domain.OAuthRevokedByUser, actor.Role, actor)
	return nil
}

// ListGrants lists active grants for the Control Portal.
func (s *OAuthASService) ListGrants(ctx context.Context, teamID *uuid.UUID, limit, offset int) ([]*domain.OAuthGrant, int64, error) {
	if s == nil || s.store == nil {
		return nil, 0, ErrOAuthASUnavailable
	}
	if limit <= 0 {
		limit = oauthDefaultGrantListLimit
	}
	if limit > oauthMaxGrantListLimit {
		limit = oauthMaxGrantListLimit
	}
	if offset < 0 {
		offset = 0
	}
	grants, total, err := s.store.ListActiveGrants(ctx, teamID, limit, offset, s.now())
	if err != nil {
		return nil, 0, fmt.Errorf("list oauth grants: %w", err)
	}
	return portalOAuthGrants(grants), total, nil
}

// RevokeGrantAsOperator revokes any active grant with an audit record.
func (s *OAuthASService) RevokeGrantAsOperator(ctx context.Context, grantID uuid.UUID, actor OAuthAuditActor) error {
	if s == nil || s.store == nil {
		return ErrOAuthASUnavailable
	}
	if grantID == uuid.Nil {
		return ErrOAuthGrantNotFound
	}
	grant, err := s.store.RevokeGrant(ctx, grantID, domain.OAuthRevokedByOperator, s.now())
	if err != nil {
		return fmt.Errorf("revoke oauth grant: %w", err)
	}
	if grant == nil {
		return ErrOAuthGrantNotFound
	}
	role := actor.Role
	if role == "" {
		role = "control"
	}
	s.recordGrantRevocation(ctx, grant, domain.OAuthRevokedByOperator, role, actor)
	return nil
}

// ObserveOAuthGrantsRevoked logs grant families revoked by a committed
// lifecycle change (key revocation, rotation, retirement, team deletion, or
// SSO provider disablement). PostgreSQL adapters call it after commit.
func (s *OAuthASService) ObserveOAuthGrantsRevoked(ctx context.Context, revoked []domain.OAuthGrantRevocation) {
	role := "system"
	if actor, ok := requestctx.ActorFromContext(ctx); ok && actor.Role != "" {
		role = actor.Role
	}
	for _, grant := range revoked {
		s.log(ctx, slog.LevelInfo, "oauth_grant_revoked", oauthStageRevoke,
			oauthUUIDAttr("grant_id", grant.GrantID),
			oauthClientLogID(grant.ClientID),
			oauthUUIDAttr("team_id", grant.TeamID),
			observability.String("revocation_reason", grant.Reason),
			observability.String("actor_role", role),
			observability.Bool("revoked_family", true))
	}
}

// recordGrantRevocation logs and audits a committed grant-family revocation.
// The revocation already committed, so an audit write failure is logged as an
// error rather than reported as a failed revocation.
func (s *OAuthASService) recordGrantRevocation(ctx context.Context, grant *domain.OAuthGrant, reason, role string, actor OAuthAuditActor) {
	s.log(ctx, slog.LevelInfo, "oauth_grant_revoked", oauthStageRevoke, append(oauthGrantLogAttrs(grant),
		observability.String("revocation_reason", reason),
		observability.String("actor_role", role),
		observability.Bool("revoked_family", true))...)
	if s.audit == nil || grant == nil {
		return
	}
	teamID := grant.Subject.TeamID.String()
	var actorKeyID *string
	if actor.CredentialID != nil && *actor.CredentialID != uuid.Nil {
		value := actor.CredentialID.String()
		actorKeyID = &value
	}
	correlationID := actor.CorrelationID
	if correlationID == "" {
		correlationID = correlation.FromContext(ctx)
	}
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.audit.Append(auditCtx, AuditLogEntry{
		ProfileID:     &teamID,
		Operation:     "REVOKE",
		EntityType:    "oauth_grant",
		EntityID:      grant.ID.String(),
		ActorKeyID:    actorKeyID,
		ActorRole:     role,
		ClientIP:      actor.ClientIP,
		CorrelationID: correlationID,
		Metadata: map[string]interface{}{
			"revocation_reason": reason,
			"revoked_family":    true,
			"oauth_client_id":   grant.ClientID,
			"auth_source":       grant.Subject.AuthSource,
			"resource":          grant.Resource,
		},
	}); err != nil {
		s.log(ctx, slog.LevelError, "oauth_grant_revocation_audit_failed", oauthStageRevoke,
			oauthUUIDAttr("grant_id", grant.ID), oauthReasonAttr("audit_unavailable"), observability.String("error", err.Error()))
	}
}

// Status is the Control Portal readiness projection.
func (s *OAuthASService) Status(ctx context.Context) (OAuthASStatus, error) {
	if s == nil || s.store == nil || s.authority == nil {
		return OAuthASStatus{}, ErrOAuthASUnavailable
	}
	authority := s.Authority(ctx)
	base, err := s.authority.PublicBaseURL(ctx)
	if err != nil {
		return OAuthASStatus{}, fmt.Errorf("read public base url: %w", err)
	}
	count, err := s.store.CountActiveGrants(ctx, s.now())
	if err != nil {
		return OAuthASStatus{}, fmt.Errorf("count active oauth grants: %w", err)
	}
	return OAuthASStatus{
		AuthorityMode:      string(authority.Mode),
		ReasonCode:         authority.ReasonCode,
		PublicBaseURL:      base,
		PortalBaseMismatch: !s.authority.PortalBaseMatches(base),
		ActiveGrantCount:   count,
	}, nil
}

// Prune removes expired or retired authorization-server rows.
func (s *OAuthASService) Prune(ctx context.Context) (domain.OAuthPruneResult, error) {
	if s == nil || s.store == nil {
		return domain.OAuthPruneResult{}, ErrOAuthASUnavailable
	}
	started := time.Now()
	result, err := s.store.Prune(ctx, s.now())
	if err != nil {
		s.log(ctx, slog.LevelWarn, "oauth_prune_failed", oauthStagePrune, oauthReasonAttr("store_unavailable"), observability.String("error", err.Error()), oauthDurationAttr(started))
		return domain.OAuthPruneResult{}, fmt.Errorf("prune oauth authorization server state: %w", err)
	}
	level := slog.LevelDebug
	if result.AuthRequests+result.Codes+result.AccessTokens+result.RefreshTokens+result.Grants+result.Clients > 0 {
		level = slog.LevelInfo
	}
	s.log(ctx, level, "oauth_prune_completed", oauthStagePrune,
		observability.LogAttr{Key: "auth_requests", Value: result.AuthRequests},
		observability.LogAttr{Key: "codes", Value: result.Codes},
		observability.LogAttr{Key: "access_tokens", Value: result.AccessTokens},
		observability.LogAttr{Key: "refresh_tokens", Value: result.RefreshTokens},
		observability.LogAttr{Key: "grants", Value: result.Grants},
		observability.LogAttr{Key: "clients", Value: result.Clients},
		observability.LogAttr{Key: "clients_retained_for_history", Value: result.ClientsRetainedForHistory},
		oauthDurationAttr(started))
	return result, nil
}

func (s *OAuthASService) validateSSOPortal(ctx context.Context) error {
	if s.sso != nil {
		if err := s.sso.ValidateOAuthSSOPortal(ctx); err != nil {
			if errors.Is(err, ErrSSOPortalBaseMismatch) {
				return oauthReason(ErrOAuthASUnavailable, "sso_portal_base_mismatch")
			}
			s.log(ctx, slog.LevelWarn, "oauth sso portal runtime config failed", oauthStageConsentAuth,
				oauthReasonAttr("sso_runtime_config_unavailable"), observability.String("error", err.Error()))
			return oauthReason(ErrOAuthASUnavailable, "sso_runtime_config_unavailable")
		}
	}
	return nil
}
