package http

import (
	"context"
	"errors"
	"fmt"
	"net"
	nethttp "net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/markhuangai/dense-mem/internal/domain"
	httpcontract "github.com/markhuangai/dense-mem/internal/http/contract"
	httpmw "github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/httperr"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
)

// OAuthProtectedResourceProvider resolves which authority owns MCP OAuth and
// the external protected-resource contract when an external IdP owns it.
type OAuthProtectedResourceProvider interface {
	ResolveOAuthAuthority(context.Context) domain.OAuthAuthority
	OAuthProtectedResourceMetadata(context.Context) (accessservice.OAuthProtectedResourceMetadata, error)
	MCPPublicBaseURL(context.Context) (string, error)
}

type oauthProtectedResourceDocument struct {
	Resource             string   `json:"resource"`
	ResourceName         string   `json:"resource_name"`
	AuthorizationServers []string `json:"authorization_servers"`
	ScopesSupported      []string `json:"scopes_supported"`
	BearerMethods        []string `json:"bearer_methods_supported"`
}

const (
	oauthProtectedResourceMetadataPrefix        = "/.well-known/oauth-protected-resource"
	oauthProtectedResourceMetadataWildcardRoute = oauthProtectedResourceMetadataPrefix + "/*"
	oauthProtectedResourceAliasRoute            = oauthProtectedResourceMetadataPrefix + "/mcp/c/:alias"
)

// builtinOAuthScopes is the closed scope vocabulary of the built-in server.
func builtinOAuthScopes() []string {
	return []string{accessservice.CredentialScopeFeedbackRead, accessservice.CredentialScopeRead, accessservice.CredentialScopeWrite}
}

func RegisterOAuthProtectedResourceRoutes(e *echo.Echo, provider OAuthProtectedResourceProvider, logger httpcontract.LogProvider) {
	if e == nil || provider == nil {
		return
	}
	handler := oauthProtectedResourceMetadataHandler(provider, logger)
	for _, route := range []string{
		oauthProtectedResourceMetadataPrefix + "/mcp",
		oauthProtectedResourceMetadataPrefix + "/teams/:teamId/mcp",
		oauthProtectedResourceAliasRoute,
		oauthProtectedResourceMetadataWildcardRoute,
	} {
		e.GET(route, handler)
		e.OPTIONS(route, oauthPublicPreflight("GET, OPTIONS"))
	}
}

func oauthProtectedResourceMetadataHandler(provider OAuthProtectedResourceProvider, logger httpcontract.LogProvider) echo.HandlerFunc {
	return func(c *echo.Context) error {
		c.Response().Header().Set(echo.HeaderAccessControlAllowOrigin, "*")
		discovery, authority, reasonCode, err := resolveOAuthDiscovery(c, provider)
		if err != nil {
			if reasonCode != "" {
				httpcontract.LogWarnContext(c.Request().Context(), logger, "oauth discovery unavailable",
					httpcontract.String("stage", "oauth_discovery"),
					httpcontract.String("route", c.Path()),
					httpcontract.String("authority_mode", string(authority.Mode)),
					httpcontract.String("reason_code", reasonCode))
			}
			return err
		}
		target, err := oauthMetadataTarget(c, discovery.base.Path)
		if err != nil {
			return err
		}
		resourceURL, metadataURL, ok := discovery.resourceURLs(target)
		if !ok {
			return httperr.New(httperr.SERVICE_UNAVAILABLE, "oauth resource metadata unavailable")
		}
		if c.Path() == oauthProtectedResourceMetadataWildcardRoute && c.Request().URL.Path != metadataURL.Path {
			return httperr.New(httperr.NOT_FOUND, "oauth protected resource metadata not found")
		}
		c.Response().Header().Set(echo.HeaderCacheControl, "no-store")
		return c.JSON(nethttp.StatusOK, oauthProtectedResourceDocument{
			Resource:             resourceURL,
			ResourceName:         "Dense-Mem MCP",
			AuthorizationServers: discovery.servers,
			ScopesSupported:      discovery.scopes,
			BearerMethods:        []string{"header"},
		})
	}
}

func oauthProtectedResourceChallenge(provider OAuthProtectedResourceProvider) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			err := next(c)
			if err == nil || provider == nil || oauthErrorStatus(err) != nethttp.StatusUnauthorized {
				return err
			}
			// Validate the addressed resource before advertising any metadata so
			// malformed team IDs or aliases never receive a challenge.
			target, targetErr := oauthRequestTarget(c)
			if targetErr != nil {
				return err
			}
			discovery, _, _, discoveryErr := resolveOAuthDiscovery(c, provider)
			if discoveryErr != nil {
				return err
			}
			if _, metadataURL, ok := discovery.resourceURLs(target); ok {
				c.Response().Header().Set(echo.HeaderWWWAuthenticate, fmt.Sprintf("Bearer resource_metadata=%q", metadataURL.String()))
			}
			return err
		}
	}
}

// oauthDiscovery is the resolved discovery contract for one request.
type oauthDiscovery struct {
	servers []string
	scopes  []string
	base    *url.URL
	// issuer is set only in built-in mode, where resource URLs must equal the
	// service's canonical RFC 8707 resource strings exactly.
	issuer string
}

// resolveOAuthDiscovery maps the resolved authority to discovery. A non-empty
// reason code accompanies every fail-closed 503 so the caller can log it.
func resolveOAuthDiscovery(c *echo.Context, provider OAuthProtectedResourceProvider) (*oauthDiscovery, domain.OAuthAuthority, string, error) {
	unavailable := httperr.New(httperr.SERVICE_UNAVAILABLE, "oauth resource metadata unavailable")
	notConfigured := httperr.New(httperr.NOT_FOUND, "oauth protected resource is not configured")
	ctx := c.Request().Context()
	authority := provider.ResolveOAuthAuthority(ctx)
	switch authority.Mode {
	case domain.OAuthAuthorityBuiltin:
		base := parseOAuthPublicBaseURL(authority.BaseURL)
		if base == nil {
			return nil, authority, "public_base_url_invalid", unavailable
		}
		return &oauthDiscovery{servers: []string{authority.BaseURL}, scopes: builtinOAuthScopes(), base: base, issuer: authority.BaseURL}, authority, "", nil
	case domain.OAuthAuthorityExternal:
		metadata, err := provider.OAuthProtectedResourceMetadata(ctx)
		if err != nil {
			return nil, authority, "external_provider_unavailable", unavailable
		}
		if len(metadata.AuthorizationServers) == 0 {
			return nil, authority, "", notConfigured
		}
		base := oauthPublicBaseURL(c, provider)
		if base == nil {
			return nil, authority, "public_base_url_invalid", unavailable
		}
		return &oauthDiscovery{servers: metadata.AuthorizationServers, scopes: metadata.ScopesSupported, base: base}, authority, "", nil
	case domain.OAuthAuthorityUnavailable:
		reason := strings.TrimSpace(authority.ReasonCode)
		if reason == "" {
			reason = "authority_unavailable"
		}
		return nil, authority, reason, unavailable
	default:
		return nil, authority, "", notConfigured
	}
}

// resourceURLs returns the RFC 8707 resource and its RFC 9728 metadata URL.
func (d *oauthDiscovery) resourceURLs(target domain.OAuthResourceTarget) (string, *url.URL, bool) {
	if d.issuer == "" {
		resourceURL, metadataURL := oauthResourceURLs(d.base, target)
		return resourceURL.String(), metadataURL, true
	}
	resource := accessservice.OAuthCanonicalResource(d.issuer, target)
	parsed, err := url.Parse(resource)
	if err != nil || parsed.Path == "" {
		return "", nil, false
	}
	metadataURL := *d.base
	metadataURL.Path = oauthProtectedResourceMetadataPrefix + parsed.Path
	metadataURL.RawPath = ""
	return resource, &metadataURL, true
}

func oauthErrorStatus(err error) int {
	var apiErr *httperr.APIError
	if errors.As(err, &apiErr) {
		return httperr.HTTPStatusCode(apiErr.Code)
	}
	if status := echo.StatusCode(err); status != 0 {
		return status
	}
	return nethttp.StatusInternalServerError
}

func oauthMetadataTarget(c *echo.Context, basePath string) (domain.OAuthResourceTarget, error) {
	notFound := httperr.New(httperr.NOT_FOUND, "oauth protected resource metadata not found")
	if c.Path() == oauthProtectedResourceAliasRoute {
		return oauthAliasTarget(c.Param("alias"), notFound)
	}
	if c.Path() != oauthProtectedResourceMetadataWildcardRoute {
		return oauthTeamTarget(c)
	}
	configuredPrefix := oauthProtectedResourceMetadataPrefix + strings.TrimSuffix(basePath, "/")
	relative, ok := strings.CutPrefix(c.Request().URL.Path, configuredPrefix)
	if !ok {
		return domain.OAuthResourceTarget{}, notFound
	}
	if relative == "/mcp" {
		return domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault}, nil
	}
	parts := strings.Split(strings.TrimPrefix(relative, "/"), "/")
	if len(parts) == 3 && parts[0] == "mcp" && parts[1] == "c" {
		return oauthAliasTarget(parts[2], notFound)
	}
	if len(parts) != 3 || parts[0] != "teams" || parts[2] != "mcp" {
		return domain.OAuthResourceTarget{}, notFound
	}
	teamID, err := uuid.Parse(parts[1])
	if err != nil || teamID == uuid.Nil {
		return domain.OAuthResourceTarget{}, httperr.New(httperr.INVALID_UUID, "invalid team ID format")
	}
	return domain.OAuthResourceTarget{Kind: domain.OAuthResourceTeam, TeamID: &teamID}, nil
}

func oauthAliasTarget(alias string, invalid error) (domain.OAuthResourceTarget, error) {
	if !accessservice.ValidOAuthConnectionAlias(alias) {
		return domain.OAuthResourceTarget{}, invalid
	}
	return domain.OAuthResourceTarget{Kind: domain.OAuthResourceAlias, Alias: alias}, nil
}

func oauthTeamTarget(c *echo.Context) (domain.OAuthResourceTarget, error) {
	raw := strings.TrimSpace(c.Param("teamId"))
	if raw == "" {
		return domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault}, nil
	}
	teamID, err := uuid.Parse(raw)
	if err != nil || teamID == uuid.Nil {
		return domain.OAuthResourceTarget{}, httperr.New(httperr.INVALID_UUID, "invalid team ID format")
	}
	return domain.OAuthResourceTarget{Kind: domain.OAuthResourceTeam, TeamID: &teamID}, nil
}

func oauthRequestTarget(c *echo.Context) (domain.OAuthResourceTarget, error) {
	switch c.Path() {
	case "/teams/:teamId/mcp":
		return oauthTeamTarget(c)
	case httpmw.MCPAliasRoute:
		return oauthAliasTarget(c.Param("alias"), httperr.New(httperr.NOT_FOUND, "mcp connection not found"))
	default:
		return domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault}, nil
	}
}

func oauthResourceURLs(base *url.URL, target domain.OAuthResourceTarget) (*url.URL, *url.URL) {
	resourcePath := strings.TrimSuffix(base.Path, "/")
	switch {
	case target.Kind == domain.OAuthResourceTeam && target.TeamID != nil:
		resourcePath += "/teams/" + target.TeamID.String() + "/mcp"
	case target.Kind == domain.OAuthResourceAlias:
		resourcePath += "/mcp/c/" + target.Alias
	default:
		resourcePath += "/mcp"
	}

	resourceURL := *base
	resourceURL.Path = resourcePath
	resourceURL.RawPath = ""
	metadataURL := *base
	metadataURL.Path = oauthProtectedResourceMetadataPrefix + resourcePath
	metadataURL.RawPath = ""
	return &resourceURL, &metadataURL
}

func oauthPublicBaseURL(c *echo.Context, provider OAuthProtectedResourceProvider) *url.URL {
	configured, err := provider.MCPPublicBaseURL(c.Request().Context())
	if err != nil {
		return nil
	}
	return parseOAuthPublicBaseURL(configured)
}

func parseOAuthPublicBaseURL(configured string) *url.URL {
	if strings.TrimSpace(configured) == "" {
		return nil
	}
	parsed, err := url.Parse(strings.TrimSpace(configured))
	if err != nil || !oauthPublicBaseSchemeAllowed(parsed) || parsed.Host == "" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" || parsed.RawPath != "" {
		return nil
	}
	parsed.Path = strings.TrimSuffix(parsed.Path, "/")
	return parsed
}

func oauthPublicBaseSchemeAllowed(parsed *url.URL) bool {
	if parsed == nil {
		return false
	}
	if parsed.Scheme == "https" {
		return true
	}
	if parsed.Scheme != "http" {
		return false
	}
	host := parsed.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// oauthPublicPreflight answers CORS preflight for public, credential-free
// discovery and protocol endpoints. Cookie-authenticated endpoints never use it.
func oauthPublicPreflight(methods string) echo.HandlerFunc {
	return func(c *echo.Context) error {
		header := c.Response().Header()
		header.Set(echo.HeaderAccessControlAllowOrigin, "*")
		header.Set(echo.HeaderAccessControlAllowMethods, methods)
		header.Set(echo.HeaderAccessControlAllowHeaders, "Authorization, Content-Type, MCP-Protocol-Version")
		header.Set(echo.HeaderAccessControlMaxAge, "600")
		return c.NoContent(nethttp.StatusNoContent)
	}
}
