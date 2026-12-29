package http

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/markhuangai/dense-mem/internal/domain"
	httpmw "github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
)

const maximumControlSSOProviderRequestBytes = 128 * 1024

func (h *controlIdentityHandler) listSSOProviders(c *echo.Context) error {
	if h.sso == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "sso service unavailable")
	}
	providers, err := h.sso.ListProviders(c.Request().Context())
	if err != nil {
		return err
	}
	items := make([]controlSSOProviderResponse, 0, len(providers))
	for _, provider := range providers {
		items = append(items, toControlSSOProvider(provider))
	}
	return c.JSON(200, map[string]any{"data": items})
}

func (h *controlIdentityHandler) createSSOProvider(c *echo.Context) error {
	if h.sso == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "sso service unavailable")
	}
	var body controlSSOProviderRequest
	if err := jsonstrict.Decode(c.Request().Body, &body, maximumControlSSOProviderRequestBytes); err != nil {
		return httperr.New(httperr.VALIDATION_ERROR, "malformed JSON body")
	}
	provider, err := h.sso.CreateProvider(c.Request().Context(), body.toDomain(uuid.Nil))
	if err != nil {
		return controlSSOServiceError(err)
	}
	return c.JSON(201, map[string]any{"data": toControlSSOProvider(provider)})
}

func (h *controlIdentityHandler) updateSSOProvider(c *echo.Context) error {
	if h.sso == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "sso service unavailable")
	}
	providerID, err := parseControlUUID(c.Param("providerId"), "SSO provider ID")
	if err != nil {
		return err
	}
	var body controlSSOProviderRequest
	if err := jsonstrict.Decode(c.Request().Body, &body, maximumControlSSOProviderRequestBytes); err != nil {
		return httperr.New(httperr.VALIDATION_ERROR, "malformed JSON body")
	}
	providerUpdate := body.toDomain(providerID)
	provider, err := h.sso.UpdateProviderConfig(c.Request().Context(), providerUpdate, body.ProtectedResource == nil, !body.EntitlementLookup.Present)
	if err != nil {
		return controlSSOServiceError(err)
	}
	return c.JSON(200, map[string]any{"data": toControlSSOProvider(provider)})
}

func (h *controlIdentityHandler) deleteSSOProvider(c *echo.Context) error {
	if h.sso == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "sso service unavailable")
	}
	providerID, err := parseControlUUID(c.Param("providerId"), "SSO provider ID")
	if err != nil {
		return err
	}
	if err := h.sso.DeleteProvider(c.Request().Context(), providerID); err != nil {
		return err
	}
	return c.JSON(200, map[string]any{"data": map[string]string{"status": "deleted"}})
}

func (h *controlIdentityHandler) listSSOMappings(c *echo.Context) error {
	if h.sso == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "sso service unavailable")
	}
	providerID, err := parseControlUUID(c.Param("providerId"), "SSO provider ID")
	if err != nil {
		return err
	}
	mappings, err := h.sso.ListMappings(c.Request().Context(), providerID)
	if err != nil {
		return err
	}
	items := make([]controlSSOGroupMappingResponse, 0, len(mappings))
	for _, mapping := range mappings {
		items = append(items, toControlSSOGroupMapping(mapping))
	}
	return c.JSON(200, map[string]any{"data": items})
}

func (h *controlIdentityHandler) createSSOMapping(c *echo.Context) error {
	if h.sso == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "sso service unavailable")
	}
	providerID, err := parseControlUUID(c.Param("providerId"), "SSO provider ID")
	if err != nil {
		return err
	}
	var body controlSSOGroupMappingRequest
	if err := c.Bind(&body); err != nil {
		return httperr.New(httperr.VALIDATION_ERROR, "malformed JSON body")
	}
	mapping, err := h.sso.CreateMapping(c.Request().Context(), body.toDomain(providerID, uuid.Nil))
	if err != nil {
		return controlSSOServiceError(err)
	}
	return c.JSON(201, map[string]any{"data": toControlSSOGroupMapping(mapping)})
}

func (h *controlIdentityHandler) updateSSOMapping(c *echo.Context) error {
	if h.sso == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "sso service unavailable")
	}
	providerID, err := parseControlUUID(c.Param("providerId"), "SSO provider ID")
	if err != nil {
		return err
	}
	mappingID, err := parseControlUUID(c.Param("mappingId"), "SSO group mapping ID")
	if err != nil {
		return err
	}
	var body controlSSOGroupMappingRequest
	if err := c.Bind(&body); err != nil {
		return httperr.New(httperr.VALIDATION_ERROR, "malformed JSON body")
	}
	mapping, err := h.sso.UpdateMapping(c.Request().Context(), body.toDomain(providerID, mappingID))
	if err != nil {
		return controlSSOServiceError(err)
	}
	return c.JSON(200, map[string]any{"data": toControlSSOGroupMapping(mapping)})
}

func (h *controlIdentityHandler) deleteSSOMapping(c *echo.Context) error {
	if h.sso == nil {
		return httperr.New(httperr.SERVICE_UNAVAILABLE, "sso service unavailable")
	}
	providerID, err := parseControlUUID(c.Param("providerId"), "SSO provider ID")
	if err != nil {
		return err
	}
	mappingID, err := parseControlUUID(c.Param("mappingId"), "SSO group mapping ID")
	if err != nil {
		return err
	}
	if err := h.sso.DeleteMapping(c.Request().Context(), providerID, mappingID); err != nil {
		return err
	}
	return c.JSON(200, map[string]any{"data": map[string]string{"status": "deleted"}})
}

type optionalSSOLookup struct {
	Value   *domain.SSOEntitlementLookup
	Present bool
}

func (o *optionalSSOLookup) UnmarshalJSON(data []byte) error {
	o.Present = true
	return jsonstrict.Decode(bytes.NewReader(data), &o.Value, 4096)
}

type controlSSOProviderRequest struct {
	Name              string                             `json:"name"`
	Kind              string                             `json:"kind"`
	IssuerURL         string                             `json:"issuer_url"`
	TenantID          string                             `json:"tenant_id"`
	IdentityClaim     string                             `json:"identity_claim"`
	ClientID          string                             `json:"client_id"`
	ClientSecretEnv   string                             `json:"client_secret_env"`
	Scopes            []string                           `json:"scopes"`
	GroupClaims       []string                           `json:"group_claims"`
	GroupsEndpoint    string                             `json:"groups_endpoint"`
	EntitlementLookup optionalSSOLookup                  `json:"entitlement_lookup"`
	GroupsScopes      []string                           `json:"groups_scopes"`
	ProtectedResource *domain.SSOProtectedResourceConfig `json:"protected_resource"`
	Enabled           *bool                              `json:"enabled"`
}

func (r controlSSOProviderRequest) toDomain(id uuid.UUID) domain.SSOProvider {
	enabled := true
	if r.Enabled != nil {
		enabled = *r.Enabled
	}
	protectedResource := domain.SSOProtectedResourceConfig{}
	if r.ProtectedResource != nil {
		protectedResource = *r.ProtectedResource
	}
	return domain.SSOProvider{
		ID:                id,
		Name:              r.Name,
		Kind:              domain.SSOProviderKind(r.Kind),
		IssuerURL:         r.IssuerURL,
		TenantID:          r.TenantID,
		IdentityClaim:     r.IdentityClaim,
		ClientID:          r.ClientID,
		ClientSecretEnv:   r.ClientSecretEnv,
		Scopes:            append([]string(nil), r.Scopes...),
		GroupClaims:       append([]string(nil), r.GroupClaims...),
		GroupsEndpoint:    r.GroupsEndpoint,
		GroupsScopes:      append([]string(nil), r.GroupsScopes...),
		EntitlementLookup: r.EntitlementLookup.Value,
		ProtectedResource: protectedResource,
		Enabled:           enabled,
	}
}

type controlSSOGroupMappingRequest struct {
	TeamID    uuid.UUID `json:"team_id"`
	GroupID   string    `json:"group_id"`
	GroupName string    `json:"group_name"`
	Scopes    []string  `json:"scopes"`
	Role      string    `json:"role"`
	Enabled   *bool     `json:"enabled"`
}

func (r controlSSOGroupMappingRequest) toDomain(providerID, mappingID uuid.UUID) domain.SSOGroupMapping {
	enabled := true
	if r.Enabled != nil {
		enabled = *r.Enabled
	}
	return domain.SSOGroupMapping{
		ID:         mappingID,
		ProviderID: providerID,
		TeamID:     r.TeamID,
		GroupID:    r.GroupID,
		GroupName:  r.GroupName,
		Scopes:     append([]string(nil), r.Scopes...),
		Role:       r.Role,
		Enabled:    enabled,
	}
}

type controlSSOProviderResponse struct {
	RenewalSource     string                            `json:"renewal_source"`
	ID                uuid.UUID                         `json:"id"`
	Name              string                            `json:"name"`
	Kind              string                            `json:"kind"`
	IssuerURL         string                            `json:"issuer_url"`
	TenantID          string                            `json:"tenant_id"`
	IdentityClaim     string                            `json:"identity_claim"`
	ClientID          string                            `json:"client_id"`
	ClientSecretEnv   string                            `json:"client_secret_env"`
	Scopes            []string                          `json:"scopes"`
	GroupClaims       []string                          `json:"group_claims"`
	GroupsEndpoint    string                            `json:"groups_endpoint"`
	EntitlementLookup *domain.SSOEntitlementLookup      `json:"entitlement_lookup"`
	GroupsScopes      []string                          `json:"groups_scopes"`
	ProtectedResource domain.SSOProtectedResourceConfig `json:"protected_resource"`
	Enabled           bool                              `json:"enabled"`
	CreatedAt         string                            `json:"created_at"`
	UpdatedAt         string                            `json:"updated_at"`
}

func toControlSSOProvider(provider *domain.SSOProvider) controlSSOProviderResponse {
	if provider == nil {
		return controlSSOProviderResponse{}
	}
	return controlSSOProviderResponse{
		RenewalSource:     provider.RenewalSource,
		ID:                provider.ID,
		Name:              provider.Name,
		Kind:              string(provider.Kind),
		IssuerURL:         provider.IssuerURL,
		TenantID:          provider.TenantID,
		IdentityClaim:     provider.IdentityClaim,
		ClientID:          provider.ClientID,
		ClientSecretEnv:   provider.ClientSecretEnv,
		Scopes:            append([]string{}, provider.Scopes...),
		GroupClaims:       append([]string{}, provider.GroupClaims...),
		GroupsEndpoint:    provider.GroupsEndpoint,
		GroupsScopes:      append([]string{}, provider.GroupsScopes...),
		EntitlementLookup: provider.EntitlementLookup,
		ProtectedResource: controlSSOProtectedResourceConfig(provider.ProtectedResource),
		Enabled:           provider.Enabled,
		CreatedAt:         provider.CreatedAt.Format(time.RFC3339),
		UpdatedAt:         provider.UpdatedAt.Format(time.RFC3339),
	}
}

func controlSSOProtectedResourceConfig(config domain.SSOProtectedResourceConfig) domain.SSOProtectedResourceConfig {
	copyConfig := config
	copyConfig.Audiences = append([]string{}, config.Audiences...)
	copyConfig.Algorithms = append([]string{}, config.Algorithms...)
	copyConfig.ScopeMappings = append([]domain.OAuthScopeMapping{}, config.ScopeMappings...)
	for index := range copyConfig.ScopeMappings {
		copyConfig.ScopeMappings[index].InternalScopes = append([]string{}, config.ScopeMappings[index].InternalScopes...)
	}
	return copyConfig
}

type controlSSOGroupMappingResponse struct {
	ID         uuid.UUID `json:"id"`
	ProviderID uuid.UUID `json:"provider_id"`
	TeamID     uuid.UUID `json:"team_id"`
	TeamName   string    `json:"team_name"`
	GroupID    string    `json:"group_id"`
	GroupName  string    `json:"group_name"`
	Scopes     []string  `json:"scopes"`
	Role       string    `json:"role"`
	Enabled    bool      `json:"enabled"`
	Origin     string    `json:"origin"`
	RetiredAt  *string   `json:"retired_at"`
	CreatedAt  string    `json:"created_at"`
	UpdatedAt  string    `json:"updated_at"`
}

func toControlSSOGroupMapping(mapping *domain.SSOGroupMapping) controlSSOGroupMappingResponse {
	if mapping == nil {
		return controlSSOGroupMappingResponse{}
	}
	var retiredAt *string
	if mapping.RetiredAt != nil {
		formatted := mapping.RetiredAt.Format(time.RFC3339)
		retiredAt = &formatted
	}
	return controlSSOGroupMappingResponse{
		ID:         mapping.ID,
		ProviderID: mapping.ProviderID,
		TeamID:     mapping.TeamID,
		TeamName:   mapping.TeamName,
		GroupID:    mapping.GroupID,
		GroupName:  mapping.GroupName,
		Scopes:     accessservice.VisibleMappingScopes(mapping.Scopes),
		Role:       mapping.Role,
		Enabled:    mapping.Enabled,
		Origin:     mapping.Origin,
		RetiredAt:  retiredAt,
		CreatedAt:  mapping.CreatedAt.Format(time.RFC3339),
		UpdatedAt:  mapping.UpdatedAt.Format(time.RFC3339),
	}
}

// ControlPortalOAuthService is the operator subset of
// accessservice.OAuthAuthorizationServer.
type ControlPortalOAuthService interface {
	Status(ctx context.Context) (accessservice.OAuthASStatus, error)
	ListGrants(ctx context.Context, teamID *uuid.UUID, limit, offset int) ([]*domain.OAuthGrant, int64, error)
	RevokeGrantAsOperator(ctx context.Context, grantID uuid.UUID, actor accessservice.OAuthAuditActor) error
}

type controlOAuthHandler struct {
	oauth ControlPortalOAuthService
}

type controlOAuthStatusResponse struct {
	AuthorityMode      string `json:"authority_mode"`
	ReasonCode         string `json:"reason_code"`
	PublicBaseURL      string `json:"public_base_url"`
	PortalBaseMismatch bool   `json:"portal_base_mismatch,omitempty"`
	ActiveGrantCount   int64  `json:"active_grant_count"`
}

type controlOAuthGrantResponse struct {
	ID                 string   `json:"id"`
	TeamID             string   `json:"team_id"`
	TeamName           string   `json:"team_name"`
	ClientID           string   `json:"client_id"`
	ClientName         string   `json:"client_name"`
	AuthSource         string   `json:"auth_source"`
	SubjectDisplayName string   `json:"subject_display_name"`
	Resource           string   `json:"resource"`
	Scopes             []string `json:"scopes"`
	CreatedAt          string   `json:"created_at"`
	LastUsedAt         *string  `json:"last_used_at"`
	ExpiresAt          string   `json:"expires_at"`
}

type controlOAuthGrantsResponse struct {
	Grants []controlOAuthGrantResponse `json:"grants"`
	Total  int64                       `json:"total"`
}

func (h *controlOAuthHandler) status(c *echo.Context) error {
	status, err := h.oauth.Status(c.Request().Context())
	if err != nil {
		return err
	}
	return c.JSON(200, map[string]any{"data": controlOAuthStatusResponse{
		AuthorityMode:      status.AuthorityMode,
		ReasonCode:         status.ReasonCode,
		PublicBaseURL:      status.PublicBaseURL,
		PortalBaseMismatch: status.PortalBaseMismatch,
		ActiveGrantCount:   status.ActiveGrantCount,
	}})
}

func (h *controlOAuthHandler) listGrants(c *echo.Context) error {
	var teamID *uuid.UUID
	if raw := strings.TrimSpace(c.QueryParam("team_id")); raw != "" {
		parsed, err := parseControlUUID(raw, "team ID")
		if err != nil {
			return err
		}
		if parsed == uuid.Nil {
			return httperr.New(httperr.INVALID_UUID, "invalid team ID format")
		}
		teamID = &parsed
	}
	limit, offset := controlPagination(c)
	grants, total, err := h.oauth.ListGrants(c.Request().Context(), teamID, limit, offset)
	if err != nil {
		return err
	}
	items := make([]controlOAuthGrantResponse, 0, len(grants))
	for _, grant := range grants {
		if grant == nil {
			continue
		}
		items = append(items, controlOAuthGrantResponse{
			ID:                 grant.ID.String(),
			TeamID:             grant.Subject.TeamID.String(),
			TeamName:           grant.TeamName,
			ClientID:           grant.ClientID,
			ClientName:         grant.ClientName,
			AuthSource:         grant.Subject.AuthSource,
			SubjectDisplayName: grant.SubjectDisplayName,
			Resource:           grant.Resource,
			Scopes:             nonNilStrings(grant.Scopes),
			CreatedAt:          grant.CreatedAt.UTC().Format(time.RFC3339),
			LastUsedAt:         controlTimePtr(grant.LastUsedAt),
			ExpiresAt:          grant.ExpiresAt.UTC().Format(time.RFC3339),
		})
	}
	return c.JSON(200, map[string]any{"data": controlOAuthGrantsResponse{Grants: items, Total: total}})
}

func (h *controlOAuthHandler) revokeGrant(c *echo.Context) error {
	notFound := httperr.New(httperr.NOT_FOUND, "oauth grant not found")
	grantID, err := uuid.Parse(strings.TrimSpace(c.Param("grantId")))
	if err != nil || grantID == uuid.Nil {
		return notFound
	}
	ctx := c.Request().Context()
	err = h.oauth.RevokeGrantAsOperator(ctx, grantID, accessservice.OAuthAuditActor{
		Role:          "control",
		ClientIP:      c.RealIP(),
		CorrelationID: httpmw.GetCorrelationID(ctx),
	})
	if errors.Is(err, accessservice.ErrOAuthGrantNotFound) {
		return notFound
	}
	if err != nil {
		return err
	}
	return c.JSON(200, map[string]any{"data": map[string]any{"id": grantID.String(), "revoked": true}})
}

func controlSSOServiceError(err error) error {
	if err == nil {
		return nil
	}
	var configErr *domain.SSOConfigurationError
	if errors.As(err, &configErr) {
		return httperr.New(httperr.VALIDATION_ERROR, configErr.Error())
	}
	message := err.Error()
	if strings.HasPrefix(message, "sso ") || strings.HasPrefix(message, "OAuth ") || strings.Contains(message, "api key scopes") || strings.Contains(message, "api key role") {
		return httperr.New(httperr.VALIDATION_ERROR, message)
	}
	return err
}
