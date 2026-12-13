package domain

import (
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

type SSOProviderKind string

const (
	SSOProviderKindAzureAD     SSOProviderKind = "azure_ad"
	SSOProviderKindPingOne     SSOProviderKind = "pingone"
	SSOProviderKindGenericOIDC SSOProviderKind = "generic_oidc"
)

type SSOProvider struct {
	ID                      uuid.UUID
	Name                    string
	Kind                    SSOProviderKind
	IssuerURL               string
	TenantID                string
	IdentityClaim           string
	ClientID                string
	ClientSecretEnv         string
	Scopes                  []string
	GroupClaims             []string
	GroupsEndpoint          string
	GroupsScopes            []string
	EntitlementLookup       *SSOEntitlementLookup
	AuthorityRevision       int64
	RenewalSource           string
	InvalidatedEntitlements int64
	ProtectedResource       SSOProtectedResourceConfig
	Enabled                 bool
	RetiredAt               *time.Time
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

type SSOEntitlementLookup struct {
	Mode            string `json:"mode"`
	ProjectID       string `json:"project_id"`
	OrganizationID  string `json:"organization_id"`
	CredentialAlias string `json:"credential_alias"`
}

type SSOEntitlementCheck struct {
	Source            string
	IdentityID        uuid.UUID
	TeamID            uuid.UUID
	Scopes            []string
	ProviderID        uuid.UUID
	Subject           string
	AuthorityRevision int64
	Order             int64
	StartedAt         time.Time
	ExpiresAt         time.Time
	InteractiveOnly   bool
	Directory         bool
}

// SSOProtectedResourceConfig enables the existing OAuth validator profile for
// an SSO provider without duplicating its validation contract.
type SSOProtectedResourceConfig struct {
	Enabled bool `json:"enabled"`
	OAuthProtectedResourceConfig
}

type SSOGroupMapping struct {
	ID         uuid.UUID
	ProviderID uuid.UUID
	TeamID     uuid.UUID
	TeamName   string
	GroupID    string
	GroupName  string
	Scopes     []string
	Role       string
	Enabled    bool
	Origin     string
	RetiredAt  *time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

type SSOIdentity struct {
	ID                     uuid.UUID
	ProviderID             uuid.UUID
	Subject                string
	ExternalID             string
	Email                  string
	DisplayName            string
	Active                 bool
	LastLoginAt            *time.Time
	LastEntitlementCheckAt *time.Time
	CreatedAt              time.Time
	UpdatedAt              time.Time
}

type SSOEntitlementCache struct {
	Check      SSOEntitlementCheck
	ProviderID uuid.UUID
	Subject    string
	Groups     []string
	Status     string
	CheckedAt  time.Time
	ExpiresAt  time.Time
	Error      string
}

type SSOOAuthState struct {
	StateHash    string
	ProviderID   uuid.UUID
	PKCEVerifier string
	Nonce        string
	RedirectPath string
	ExpiresAt    time.Time
	CreatedAt    time.Time
}

type SSOSession struct {
	SessionHash  string
	IdentityID   uuid.UUID
	ProviderID   uuid.UUID
	MembershipID uuid.UUID
	OwnerID      uuid.UUID
	TeamID       uuid.UUID
	CSRFHash     string
	ExpiresAt    time.Time
	CreatedAt    time.Time
	LastSeenAt   time.Time
}

type Membership struct {
	SSOCheck                    *SSOEntitlementCheck
	TeamSharedSpaceID           uuid.UUID
	TeamSharedSpaceGeneration   int64
	ID                          uuid.UUID
	MemorySpaceID               uuid.UUID
	MemorySpaceGeneration       int64
	ActorIdentityID             uuid.UUID
	TeamID                      uuid.UUID
	OwnerID                     uuid.UUID
	Name                        string
	Grants                      []string
	Role                        string
	Status                      string
	CreatedAt                   time.Time
	SSOProviderID               *uuid.UUID
	SSOSubject                  string
	SSOEmail                    string
	SSOGroupID                  string
	SSOEntitlementStatus        string
	SSOLastEntitlementCheckedAt *time.Time
	SSOLastLoginAt              *time.Time
}

type SSOTeamMembership struct {
	Team       Team
	Membership Membership
}

type ActorIdentity struct {
	ID          uuid.UUID
	Kind        string
	DisplayName string
}

type AuthenticatedActor struct {
	SSOCheck   *SSOEntitlementCheck
	Team       Team
	Identity   ActorIdentity
	Membership Membership
	OwnerID    uuid.UUID
	Credential *Credential
}

// AuthenticatedActorFromCredential projects a validated credential without performing authentication.
func AuthenticatedActorFromCredential(credential *Credential) *AuthenticatedActor {
	if credential == nil {
		return nil
	}
	return &AuthenticatedActor{
		SSOCheck: credential.SSOCheck,
		Team:     Team{ID: credential.TeamID, Name: credential.TeamName},
		Identity: ActorIdentity{
			ID:          credential.ActorIdentityID,
			Kind:        "api_client",
			DisplayName: credential.Name,
		},
		Membership: Membership{
			ID:              credential.MembershipID,
			ActorIdentityID: credential.ActorIdentityID,
			TeamID:          credential.TeamID,
			OwnerID:         credential.OwnerID,
			Name:            credential.Name,
			Grants:          append([]string(nil), credential.Scopes...),
			Role:            credential.GetRole(),
			Status:          "active",
		},
		OwnerID:    credential.OwnerID,
		Credential: credential,
	}
}

var ssoCredentialAliasPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

type SSOConfigurationError struct{ Reason string }

func (e *SSOConfigurationError) Error() string { return "sso " + e.Reason }

func (lookup *SSOEntitlementLookup) Authority() [3]string {
	if lookup == nil || lookup.Mode == "" {
		return [3]string{}
	}
	return [3]string{lookup.Mode, lookup.ProjectID, lookup.OrganizationID}
}

func ValidateSSOEntitlementLookup(provider SSOProvider) error {
	if strings.HasPrefix(provider.ClientSecretEnv, "DENSE_MEM_ZITADEL_") {
		return &SSOConfigurationError{Reason: "service credential cannot be used for browser login"}
	}
	lookup := provider.EntitlementLookup
	if lookup == nil {
		return nil
	}
	if lookup.Mode == "" {
		if lookup.ProjectID != "" || lookup.OrganizationID != "" || lookup.CredentialAlias != "" {
			return &SSOConfigurationError{Reason: "default membership source cannot include lookup fields"}
		}
		return nil
	}
	if lookup.Mode != "zitadel_project_roles" || lookup.ProjectID == "" || lookup.OrganizationID == "" || provider.Kind != SSOProviderKindGenericOIDC || provider.IdentityClaim != "sub" || provider.GroupsEndpoint != "" || len(provider.GroupsScopes) != 0 || !ssoCredentialAliasPattern.MatchString(lookup.CredentialAlias) {
		return &SSOConfigurationError{Reason: "invalid entitlement lookup configuration"}
	}
	for _, value := range []string{lookup.ProjectID, lookup.OrganizationID} {
		if strings.TrimSpace(value) != value || len(value) > 256 {
			return &SSOConfigurationError{Reason: "invalid entitlement lookup identifier"}
		}
	}
	issuer, err := url.Parse(provider.IssuerURL)
	if err != nil || issuer.Scheme != "https" || issuer.Host == "" || issuer.User != nil || issuer.RawQuery != "" || issuer.Fragment != "" {
		return &SSOConfigurationError{Reason: "invalid entitlement lookup issuer"}
	}
	return nil
}
