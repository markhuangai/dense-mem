package http

import (
	"context"
	"errors"
	"fmt"
	nethttp "net/http"
	"net/url"
	"strings"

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
	PublicBaseURL(context.Context) (string, error)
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
		oauthProtectedResourceAliasRoute,
		oauthProtectedResourceMetadataWildcardRoute,
	} {
		e.GET(route, handler)
		e.OPTIONS(route, handler)
	}
}

func oauthProtectedResourceMetadataHandler(provider OAuthProtectedResourceProvider, logger httpcontract.LogProvider) echo.HandlerFunc {
	return func(c *echo.Context) error {
		ctx := c.Request().Context()
		authority := provider.ResolveOAuthAuthority(ctx)
		base := parseOAuthPublicBaseURL(authority.BaseURL)
		if base == nil && c.Path() == oauthProtectedResourceMetadataWildcardRoute {
			// A provider outage can hide the issuer while the public mount is still known.
			if configured, configErr := provider.PublicBaseURL(ctx); configErr == nil {
				base = parseOAuthPublicBaseURL(configured)
			}
		}
		target, err := oauthMetadataTarget(c, base)
		if err != nil {
			return err
		}
		if c.Request().Method == nethttp.MethodOptions {
			return oauthPublicPreflight("GET, OPTIONS")(c)
		}
		c.Response().Header().Set(echo.HeaderAccessControlAllowOrigin, "*")
		discovery, reasonCode, err := resolveOAuthDiscovery(ctx, provider, authority, base)
		if err != nil {
			if reasonCode != "" {
				httpcontract.LogWarnContext(ctx, logger, "oauth discovery unavailable",
					httpcontract.String("stage", "oauth_discovery"),
					httpcontract.String("route", c.Path()),
					httpcontract.String("authority_mode", string(authority.Mode)),
					httpcontract.String("reason_code", reasonCode))
			}
			return err
		}
		resourceURL, _, ok := discovery.resourceURLs(target)
		if !ok {
			return httperr.New(httperr.SERVICE_UNAVAILABLE, "oauth resource metadata unavailable")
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
			// malformed aliases never receive a challenge.
			target, targetErr := oauthRequestTarget(c)
			if targetErr != nil {
				return err
			}
			ctx := c.Request().Context()
			authority := provider.ResolveOAuthAuthority(ctx)
			discovery, _, discoveryErr := resolveOAuthDiscovery(ctx, provider, authority, parseOAuthPublicBaseURL(authority.BaseURL))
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
}

// resolveOAuthDiscovery maps the resolved authority to discovery. A non-empty
// reason code accompanies every fail-closed 503 so the caller can log it.
func resolveOAuthDiscovery(ctx context.Context, provider OAuthProtectedResourceProvider, authority domain.OAuthAuthority, base *url.URL) (*oauthDiscovery, string, error) {
	unavailable := httperr.New(httperr.SERVICE_UNAVAILABLE, "oauth resource metadata unavailable")
	notConfigured := httperr.New(httperr.NOT_FOUND, "oauth protected resource is not configured")
	switch authority.Mode {
	case domain.OAuthAuthorityBuiltin:
		if base == nil {
			return nil, "public_base_url_invalid", unavailable
		}
		return &oauthDiscovery{servers: []string{base.String()}, scopes: builtinOAuthScopes(), base: base}, "", nil
	case domain.OAuthAuthorityExternal:
		metadata, err := provider.OAuthProtectedResourceMetadata(ctx)
		if err != nil {
			return nil, "external_provider_unavailable", unavailable
		}
		if len(metadata.AuthorizationServers) == 0 {
			return nil, "", notConfigured
		}
		if base == nil {
			return nil, "public_base_url_invalid", unavailable
		}
		return &oauthDiscovery{servers: metadata.AuthorizationServers, scopes: metadata.ScopesSupported, base: base}, "", nil
	case domain.OAuthAuthorityUnavailable:
		reason := strings.TrimSpace(authority.ReasonCode)
		if reason == "" {
			reason = "authority_unavailable"
		}
		return nil, reason, unavailable
	default:
		return nil, "", notConfigured
	}
}

// resourceURLs returns the RFC 8707 resource and its RFC 9728 metadata URL.
func (d *oauthDiscovery) resourceURLs(target domain.OAuthResourceTarget) (string, *url.URL, bool) {
	resource := accessservice.OAuthCanonicalResource(d.base.String(), target)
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

func oauthMetadataTarget(c *echo.Context, base *url.URL) (domain.OAuthResourceTarget, error) {
	notFound := httperr.New(httperr.NOT_FOUND, "oauth protected resource metadata not found")
	switch c.Path() {
	case oauthProtectedResourceAliasRoute:
		return oauthAliasTarget(c.Param("alias"), notFound)
	case oauthProtectedResourceMetadataPrefix + "/mcp":
		return domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault}, nil
	}
	if base != nil {
		// RFC 9728 inserts the well-known name between the origin and the full public resource path.
		path := strings.TrimPrefix(c.Request().URL.EscapedPath(), oauthProtectedResourceMetadataPrefix)
		resource := (&url.URL{Scheme: base.Scheme, Host: base.Host}).String() + path
		if target, ok := accessservice.ParseOAuthResource(base.String(), resource); ok {
			return target, nil
		}
	}
	return domain.OAuthResourceTarget{}, notFound
}

func oauthAliasTarget(alias string, invalid error) (domain.OAuthResourceTarget, error) {
	if !accessservice.ValidOAuthConnectionAlias(alias) {
		return domain.OAuthResourceTarget{}, invalid
	}
	return domain.OAuthResourceTarget{Kind: domain.OAuthResourceAlias, Alias: alias}, nil
}

func oauthRequestTarget(c *echo.Context) (domain.OAuthResourceTarget, error) {
	switch c.Path() {
	case httpmw.MCPAliasRoute:
		return oauthAliasTarget(c.Param("alias"), httperr.New(httperr.NOT_FOUND, "mcp connection not found"))
	case "/mcp":
		return domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault}, nil
	default:
		return domain.OAuthResourceTarget{}, httperr.New(httperr.NOT_FOUND, "mcp connection not found")
	}
}

func parseOAuthPublicBaseURL(configured string) *url.URL {
	base, err := domain.NormalizePublicBaseURL(configured)
	if err != nil || base == "" {
		return nil
	}
	parsed, _ := url.Parse(base)
	return parsed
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
