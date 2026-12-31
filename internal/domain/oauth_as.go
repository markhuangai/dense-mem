package domain

import (
	"errors"
	"time"

	"github.com/google/uuid"
)

// Built-in MCP OAuth 2.1 authorization server contract (ADR 0024).
//
// Dense-Mem issues opaque bearer values and stores only their SHA-256 hashes.
// A grant is bound to exactly one team, one resource URL, and one backing
// authentication source (a team API key credential or an SSO membership).
const (
	OAuthAccessTokenPrefix  = "dmoa_"
	OAuthRefreshTokenPrefix = "dmor_"

	OAuthAuthSourceTeamKey = "team_key"
	OAuthAuthSourceSSO     = "sso"

	OAuthRegistrationDCR  = "dcr"
	OAuthRegistrationCIMD = "cimd"

	OAuthTokenEndpointAuthNone = "none"
	OAuthCodeChallengeS256     = "S256"

	OAuthAccessTokenTTL       = time.Hour
	OAuthRefreshTokenTTL      = 30 * 24 * time.Hour
	OAuthAuthorizationCodeTTL = 60 * time.Second
	OAuthAuthRequestTTL       = 10 * time.Minute

	OAuthMaxRedirectURILength   = 2048
	OAuthMaxDCRRedirectURIs     = 8
	OAuthMaxCIMDRedirectURIs    = 32
	OAuthMaxDCRClients          = 10000
	OAuthConnectionAliasMax     = 64
	OAuthConnectionAliasPattern = `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`
)

// OAuthAuthorityMode is the computed discovery authority for MCP OAuth.
type OAuthAuthorityMode string

const (
	// OAuthAuthorityDormant: an empty PUBLIC_BASE_URL disables OAuth discovery and endpoints.
	OAuthAuthorityDormant OAuthAuthorityMode = "dormant"
	// OAuthAuthorityBuiltin: the built-in authorization server is active.
	OAuthAuthorityBuiltin OAuthAuthorityMode = "builtin"
	// OAuthAuthorityUnavailable: configuration cannot be resolved safely.
	// Discovery fails closed with 503 and never falls back to built-in mode.
	OAuthAuthorityUnavailable OAuthAuthorityMode = "unavailable"
)

// OAuthAuthority is the resolved authority plus the canonical public base.
type OAuthAuthority struct {
	Mode OAuthAuthorityMode
	// BaseURL is the canonical PUBLIC_BASE_URL without a trailing slash.
	// It is set only for OAuthAuthorityBuiltin.
	BaseURL string
	// ReasonCode explains OAuthAuthorityUnavailable or OAuthAuthorityDormant.
	ReasonCode string
}

// OAuthResourceKind distinguishes the supported MCP resource URLs.
type OAuthResourceKind string

const (
	OAuthResourceDefault OAuthResourceKind = "default" // <base>/mcp
	OAuthResourceAlias   OAuthResourceKind = "alias"   // <base>/mcp/c/<alias>
)

// OAuthResourceTarget identifies the MCP resource a request is addressed to.
type OAuthResourceTarget struct {
	Kind  OAuthResourceKind
	Alias string
}

// OAuthClient is a registered public client (DCR) or a cached CIMD document.
type OAuthClient struct {
	ClientID                string
	RegistrationKind        string
	ClientName              string
	RedirectURIs            []string
	GrantTypes              []string
	ResponseTypes           []string
	TokenEndpointAuthMethod string
	Scope                   string
	Metadata                map[string]any
	MetadataETag            string
	MetadataExpiresAt       *time.Time
	LastUsedAt              *time.Time
	ExpiresAt               *time.Time
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

// OAuthAuthRequest is a pending browser authorization. RequestedTeamID identifies
// a legacy team-scoped request and disqualifies it from consent.
type OAuthAuthRequest struct {
	RequestHash         string
	BrowserBindingHash  string
	CSRFHash            string
	ClientID            string
	RedirectURI         string
	State               string
	CodeChallenge       string
	CodeChallengeMethod string
	Resource            string
	RequestedTeamID     *uuid.UUID
	RequestedScopes     []string
	ExpiresAt           time.Time
	CreatedAt           time.Time
}

// OAuthKeyConsent is private pending consent state. The browser receives only
// the opaque ID and human-readable permissions, never internal space IDs.
type OAuthKeyConsent struct {
	ID                uuid.UUID
	TeamID            uuid.UUID
	CredentialID      uuid.UUID
	MembershipID      uuid.UUID
	OwnerMembershipID uuid.UUID
	Class             CredentialClass
	KeyRevision       int64
	ReadRevision      int64
	ReadOwnerNotes    bool
	PrivateSpace      uuid.UUID
	PrivateGeneration int64
	OwnerRead         OwnerRead
	Role              string
	Scopes            []string
}

func (c *Credential) Consent(id uuid.UUID, scopes []string) OAuthKeyConsent {
	return OAuthKeyConsent{ID: id, TeamID: c.TeamID, CredentialID: c.ID, MembershipID: c.MembershipID,
		OwnerMembershipID: c.OwnerMembershipID, Class: c.Class, KeyRevision: c.KeyRevision,
		ReadRevision: c.ReadRevision, ReadOwnerNotes: c.ReadOwnerNotes, PrivateSpace: c.MemorySpaceID, PrivateGeneration: c.MemorySpaceGeneration,
		OwnerRead: c.OwnerRead, Role: c.GetRole(), Scopes: append([]string(nil), scopes...)}
}

// OAuthGrantSubject is the authenticated subject bound to a code and grant.
//
// team_key: CredentialID and CredentialKeyFingerprint are set; SSOProviderID
// is nil. IdentityID/MembershipID/OwnerID are the credential's API-client
// identity, membership, and owner (ADR 0011 credential private space).
//
// sso: SSOProviderID is set; CredentialID is nil and the fingerprint is empty.
// IdentityID/MembershipID/OwnerID are the SSO actor identity, team membership,
// and owner (ADR 0011 SSO membership private space).
type OAuthGrantSubject struct {
	AuthSource               string
	TeamID                   uuid.UUID
	IdentityID               uuid.UUID
	MembershipID             uuid.UUID
	OwnerID                  uuid.UUID
	CredentialID             *uuid.UUID
	CredentialKeyFingerprint string
	SSOProviderID            *uuid.UUID
}

// Valid reports whether the subject has the exact column shape for its source.
func (s OAuthGrantSubject) Valid() bool {
	if s.TeamID == uuid.Nil || s.IdentityID == uuid.Nil || s.MembershipID == uuid.Nil || s.OwnerID == uuid.Nil {
		return false
	}
	switch s.AuthSource {
	case OAuthAuthSourceTeamKey:
		return s.CredentialID != nil && *s.CredentialID != uuid.Nil && s.CredentialKeyFingerprint != "" && s.SSOProviderID == nil
	case OAuthAuthSourceSSO:
		return s.SSOProviderID != nil && *s.SSOProviderID != uuid.Nil && s.CredentialID == nil && s.CredentialKeyFingerprint == ""
	default:
		return false
	}
}

// OAuthAuthorizationCode is a single-use code. Consumed codes are retained
// until expiry so replay can revoke the issued grant family.
type OAuthAuthorizationCode struct {
	// KeyPreview is an issuance precondition. It is not part of the grant.
	KeyPreview          *OAuthKeyConsent
	CodeHash            string
	ClientID            string
	RedirectURI         string
	CodeChallenge       string
	CodeChallengeMethod string
	Subject             OAuthGrantSubject
	Resource            string
	Scopes              []string
	IssuedGrantID       *uuid.UUID
	UsedAt              *time.Time
	ExpiresAt           time.Time
	CreatedAt           time.Time
}

// OAuthGrant is one MCP connection's authorization family.
type OAuthGrant struct {
	ID            uuid.UUID
	ClientID      string
	ClientName    string
	Subject       OAuthGrantSubject
	Resource      string
	Scopes        []string
	CreatedAt     time.Time
	LastUsedAt    *time.Time
	ExpiresAt     time.Time
	RevokedAt     *time.Time
	RevokedReason string
	// TeamName and SubjectDisplayName are read-model projections for portals.
	TeamName           string
	SubjectDisplayName string
}

// OAuthAccessToken is an opaque dmoa_ access token row.
type OAuthAccessToken struct {
	TokenHash string
	GrantID   uuid.UUID
	ExpiresAt time.Time
	RevokedAt *time.Time
	CreatedAt time.Time
}

// OAuthRefreshToken is an opaque dmor_ refresh token row.
type OAuthRefreshToken struct {
	ID                uuid.UUID
	TokenHash         string
	GrantID           uuid.UUID
	ParentTokenID     *uuid.UUID
	ReplacedByTokenID *uuid.UUID
	UsedAt            *time.Time
	RevokedAt         *time.Time
	ExpiresAt         time.Time
	CreatedAt         time.Time
}

// OAuthGrantOwnerFilter restricts grant listing/revocation to the caller's own
// grants in one team. Exactly one of CredentialID (team_key) or IdentityID
// (sso) is set.
type OAuthGrantOwnerFilter struct {
	TeamID       uuid.UUID
	AuthSource   string
	CredentialID *uuid.UUID
	IdentityID   *uuid.UUID
}

// OAuthGrantRevocation is one grant family revoked by a committed lifecycle
// change (key revocation, rotation, retirement, team deletion, or SSO
// provider disablement).
type OAuthGrantRevocation struct {
	GrantID  uuid.UUID
	ClientID string
	TeamID   uuid.UUID
	Reason   string
}

// OAuthGrantActivity is one coalesced grant last-used update.
type OAuthGrantActivity struct {
	GrantID uuid.UUID
	At      time.Time
}

// OAuthPruneResult reports rows removed by one retention pass.
type OAuthPruneResult struct {
	AuthRequests  int64
	Codes         int64
	AccessTokens  int64
	RefreshTokens int64
	Grants        int64
	Clients       int64
	// ClientsRetainedForHistory counts clients old enough to prune that are
	// kept only because a revoked or expired grant still references them.
	ClientsRetainedForHistory int64
}

// Grant revocation reasons recorded in oauth_grants.revoked_reason.
const (
	OAuthRevokedByClient        = "client_revocation"
	OAuthRevokedByUser          = "user_revocation"
	OAuthRevokedByOperator      = "operator_revocation"
	OAuthRevokedCodeReplay      = "code_replayed"
	OAuthRevokedRefreshReplay   = "refresh_replayed"
	OAuthRevokedKeyRotated      = "key_rotated"
	OAuthRevokedKeyRevoked      = "key_revoked"
	OAuthRevokedKeyRetired      = "key_retired"
	OAuthRevokedTeamDeleted     = "team_deleted"
	OAuthRevokedSSOProvider     = "sso_provider_disabled"
	OAuthRevokedUnderlyingAuth  = "underlying_auth_revoked"
	OAuthRevokedRefreshExpired  = "refresh_expired"
	OAuthRevokedSubjectMismatch = "subject_mismatch"
)

// Storage-level sentinel outcomes for atomic OAuth transitions.
var (
	ErrOAuthRecordNotFound   = errors.New("oauth record not found")
	ErrOAuthRecordExpired    = errors.New("oauth record expired")
	ErrOAuthCodeReplayed     = errors.New("oauth authorization code replayed")
	ErrOAuthRefreshReplayed  = errors.New("oauth refresh token replayed")
	ErrOAuthGrantRevoked     = errors.New("oauth grant revoked")
	ErrOAuthBrowserMismatch  = errors.New("oauth browser binding mismatch")
	ErrOAuthClientLimitReach = errors.New("oauth dynamic client limit reached")
	// ErrOAuthSSOProviderDisabled reports an SSO grant whose provider was
	// disabled or retired before the grant could be inserted.
	ErrOAuthSSOProviderDisabled = errors.New("oauth sso provider disabled")
)
