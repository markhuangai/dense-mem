package access

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	"github.com/markhuangai/dense-mem/internal/observability"
)

const (
	oauthDCRMaxBodyBytes         = 16 << 10
	oauthDCRClientIDPrefix       = "dmc_"
	oauthDCRClientIDRandomBytes  = 16
	oauthDCRClientIDRandomLength = 22
	oauthClientNameMaxRunes      = 200

	oauthGrantAuthorizationCode = "authorization_code"
	oauthGrantRefreshToken      = "refresh_token"
	oauthResponseTypeCode       = "code"
)

// oauthCustomSchemePattern is the RFC 3986 scheme grammar for RFC 8252 native
// redirects, restricted to lowercase so registration and matching are exact.
var oauthCustomSchemePattern = regexp.MustCompile(`^[a-z][a-z0-9+.-]{1,63}$`)

// oauthDeniedRedirectSchemes can execute content, address local resources, or
// leave the OAuth flow, so they are never accepted as redirect targets.
var oauthDeniedRedirectSchemes = map[string]struct{}{
	"javascript": {}, "data": {}, "vbscript": {}, "file": {}, "blob": {}, "about": {}, "mailto": {}, "ftp": {},
}

var errOAuthRedirectURIInvalid = errors.New("redirect_uri is invalid")

// validateOAuthRedirectURI enforces the redirect grammar shared by DCR, CIMD,
// and /oauth/authorize: https, loopback http (RFC 8252 §7.3), or a private-use
// native scheme; no fragment, userinfo, whitespace, control character, or
// backslash; at most 2048 bytes.
func validateOAuthRedirectURI(raw string) error {
	if raw == "" || len(raw) > domain.OAuthMaxRedirectURILength || !utf8.ValidString(raw) ||
		strings.ContainsRune(raw, '\\') || strings.ContainsRune(raw, '#') ||
		strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return errOAuthRedirectURIInvalid
	}
	scheme, _, ok := strings.Cut(raw, ":")
	if !ok || !oauthCustomSchemePattern.MatchString(scheme) {
		return errOAuthRedirectURIInvalid
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil || parsed.Fragment != "" {
		return errOAuthRedirectURIInvalid
	}
	// url.Parse checks only that a port is numeric.
	if port := parsed.Port(); port != "" {
		if value, err := strconv.ParseUint(port, 10, 16); err != nil || value == 0 {
			return errOAuthRedirectURIInvalid
		}
	}
	switch scheme {
	case "https":
		if parsed.Opaque != "" || parsed.Hostname() == "" {
			return errOAuthRedirectURIInvalid
		}
	case "http":
		if parsed.Opaque != "" || !oauthLoopbackRedirectHost(parsed.Hostname()) {
			return errOAuthRedirectURIInvalid
		}
	default:
		if _, denied := oauthDeniedRedirectSchemes[scheme]; denied {
			return errOAuthRedirectURIInvalid
		}
		if parsed.Opaque == "" && parsed.Host == "" && parsed.Path == "" {
			return errOAuthRedirectURIInvalid
		}
	}
	return nil
}

func oauthLoopbackRedirectHost(host string) bool {
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}

// oauthRedirectURIRegistered reports whether requested matches a registered
// redirect URI exactly, or, for loopback http URIs, matches everything except
// the port (RFC 8252 §7.3). The caller binds the exact requested URI.
func oauthRedirectURIRegistered(registered []string, requested string) bool {
	if validateOAuthRedirectURI(requested) != nil {
		return false
	}
	for _, candidate := range registered {
		if candidate == requested {
			return true
		}
	}
	want, err := url.Parse(requested)
	if err != nil || want.Scheme != "http" || !oauthLoopbackRedirectHost(want.Hostname()) {
		return false
	}
	for _, candidate := range registered {
		have, err := url.Parse(candidate)
		if err != nil || have.Scheme != "http" {
			continue
		}
		if have.Hostname() == want.Hostname() && have.EscapedPath() == want.EscapedPath() &&
			have.RawQuery == want.RawQuery && have.ForceQuery == want.ForceQuery {
			return true
		}
	}
	return false
}

// oauthClientMetadataDocument is the subset of RFC 7591 client metadata that
// Dense-Mem honors for both DCR requests and CIMD documents. Unknown extension
// fields are ignored.
type oauthClientMetadataDocument struct {
	ClientID                *string  `json:"client_id"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod *string  `json:"token_endpoint_auth_method"`
	Scope                   string   `json:"scope"`
}

// oauthClientMetadataError identifies the RFC 7591 error and diagnostic reason.
type oauthClientMetadataError struct {
	code        string
	description string
	reason      string
}

func (e *oauthClientMetadataError) Error() string { return e.code + ": " + e.description }

func invalidClientMetadata(description, reason string) *oauthClientMetadataError {
	return &oauthClientMetadataError{code: "invalid_client_metadata", description: description, reason: reason}
}

func invalidRedirectURIMetadata(description string) *oauthClientMetadataError {
	return &oauthClientMetadataError{code: "invalid_redirect_uri", description: description, reason: "invalid_redirect_uri"}
}

// decodeOAuthClientMetadata parses one JSON object, rejecting duplicate fields
// so a validator and a later consumer cannot read different values.
func decodeOAuthClientMetadata(body []byte) (oauthClientMetadataDocument, *oauthClientMetadataError) {
	var document oauthClientMetadataDocument
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return document, invalidClientMetadata("client metadata must be a JSON object", "invalid_client_metadata")
	}
	if err := jsonstrict.RejectDuplicateFields(trimmed); err != nil {
		return document, invalidClientMetadata("client metadata must be one JSON object without duplicate fields", "invalid_client_metadata")
	}
	if err := json.Unmarshal(trimmed, &document); err != nil {
		return document, invalidClientMetadata("client metadata has an invalid field type", "invalid_client_metadata")
	}
	return document, nil
}

// normalizedOAuthClient validates registration metadata shared by DCR and
// CIMD. Every client is public: token_endpoint_auth_method is always "none".
func normalizedOAuthClient(document oauthClientMetadataDocument, maxRedirectURIs int, allowSecretMethods bool) (*domain.OAuthClient, *oauthClientMetadataError) {
	if document.TokenEndpointAuthMethod != nil {
		switch method := *document.TokenEndpointAuthMethod; {
		case method == "" || method == domain.OAuthTokenEndpointAuthNone:
		case allowSecretMethods && (method == "client_secret_post" || method == "client_secret_basic"):
			// RFC 7591 §3.2.1: the server may replace requested metadata. Public
			// PKCE clients are registered without a secret.
		default:
			return nil, invalidClientMetadata("token_endpoint_auth_method is not supported; use none", "invalid_client_metadata")
		}
	}
	redirectURIs := make([]string, 0, len(document.RedirectURIs))
	seen := make(map[string]struct{}, len(document.RedirectURIs))
	for _, redirectURI := range document.RedirectURIs {
		if err := validateOAuthRedirectURI(redirectURI); err != nil {
			return nil, invalidRedirectURIMetadata("redirect_uris contains an unsupported URI")
		}
		if _, duplicate := seen[redirectURI]; duplicate {
			continue
		}
		seen[redirectURI] = struct{}{}
		redirectURIs = append(redirectURIs, redirectURI)
	}
	if len(redirectURIs) == 0 || len(redirectURIs) > maxRedirectURIs {
		return nil, invalidRedirectURIMetadata(fmt.Sprintf("redirect_uris must contain between 1 and %d URIs", maxRedirectURIs))
	}

	if document.GrantTypes != nil {
		for _, grantType := range document.GrantTypes {
			if grantType != oauthGrantAuthorizationCode && grantType != oauthGrantRefreshToken {
				return nil, invalidClientMetadata("grant_types may contain only authorization_code and refresh_token", "invalid_client_metadata")
			}
		}
		if !containsString(document.GrantTypes, oauthGrantAuthorizationCode) {
			return nil, invalidClientMetadata("grant_types must include authorization_code", "invalid_client_metadata")
		}
	}
	// RFC 7591 §3.2.1: the server may replace requested metadata. Every client
	// receives a refresh token, so both grant types are always registered.
	grantTypes := []string{oauthGrantAuthorizationCode, oauthGrantRefreshToken}
	if document.ResponseTypes != nil {
		for _, responseType := range document.ResponseTypes {
			if responseType != oauthResponseTypeCode {
				return nil, invalidClientMetadata("response_types must be [\"code\"]", "invalid_client_metadata")
			}
		}
		if len(document.ResponseTypes) == 0 {
			return nil, invalidClientMetadata("response_types must be [\"code\"]", "invalid_client_metadata")
		}
	}

	clientName := strings.TrimSpace(document.ClientName)
	if utf8.RuneCountInString(clientName) > oauthClientNameMaxRunes || strings.ContainsFunc(clientName, unicode.IsControl) {
		return nil, invalidClientMetadata("client_name is too long or contains control characters", "invalid_client_metadata")
	}
	// Scopes are granted per consent from the user's live entitlement; the
	// registered value is informational and keeps only supported scopes.
	scope := strings.Join(supportedOAuthScopes(document.Scope), " ")

	client := &domain.OAuthClient{
		ClientName:              clientName,
		RedirectURIs:            redirectURIs,
		GrantTypes:              grantTypes,
		ResponseTypes:           []string{oauthResponseTypeCode},
		TokenEndpointAuthMethod: domain.OAuthTokenEndpointAuthNone,
		Scope:                   scope,
	}
	client.Metadata = oauthClientMetadataProjection(client)
	return client, nil
}

// oauthClientMetadataProjection stores only validated registered values, never
// the raw request, so a client cannot persist arbitrary or secret fields.
func oauthClientMetadataProjection(client *domain.OAuthClient) map[string]any {
	return map[string]any{
		"client_name":                client.ClientName,
		"redirect_uris":              append([]string(nil), client.RedirectURIs...),
		"grant_types":                append([]string(nil), client.GrantTypes...),
		"response_types":             append([]string(nil), client.ResponseTypes...),
		"token_endpoint_auth_method": client.TokenEndpointAuthMethod,
		"scope":                      client.Scope,
	}
}

// RegisterClient implements RFC 7591 dynamic registration for public PKCE
// clients. A requested client secret method is replaced with "none".
func (s *OAuthASService) RegisterClient(ctx context.Context, body []byte, clientIP string) (*domain.OAuthClient, error) {
	started := time.Now()
	if _, err := s.builtinAuthority(ctx); err != nil {
		return nil, err
	}
	reject := func(err *oauthClientMetadataError, attrs ...observability.LogAttr) (*domain.OAuthClient, error) {
		s.log(ctx, slog.LevelWarn, "oauth_client_registration_rejected", oauthStageDCR, append([]observability.LogAttr{
			observability.String("registration_kind", domain.OAuthRegistrationDCR),
			observability.String("oauth_error", err.code),
			oauthReasonAttr(err.reason),
			observability.ClientIP(clientIP),
			oauthDurationAttr(started),
		}, attrs...)...)
		return nil, newOAuthProtocolError(http.StatusBadRequest, err.code, err.description, err.reason)
	}
	if len(body) > oauthDCRMaxBodyBytes {
		return reject(invalidClientMetadata("client metadata exceeds 16 KiB", "body_too_large"))
	}
	document, metadataErr := decodeOAuthClientMetadata(body)
	if metadataErr != nil {
		return reject(metadataErr)
	}
	client, metadataErr := normalizedOAuthClient(document, domain.OAuthMaxDCRRedirectURIs, true)
	if metadataErr != nil {
		return reject(metadataErr, observability.Int("redirect_uri_count", len(document.RedirectURIs)))
	}
	random, err := secureRandomToken(oauthDCRClientIDRandomBytes)
	if err != nil {
		return nil, fmt.Errorf("generate oauth client id: %w", err)
	}
	now := s.now()
	client.ClientID = oauthDCRClientIDPrefix + random
	client.RegistrationKind = domain.OAuthRegistrationDCR
	client.CreatedAt = now
	client.UpdatedAt = now
	if err := s.store.CreateDCRClient(ctx, client, domain.OAuthMaxDCRClients); err != nil {
		if errors.Is(err, domain.ErrOAuthClientLimitReach) {
			s.log(ctx, slog.LevelWarn, "oauth_client_registration_rejected", oauthStageDCR,
				observability.String("registration_kind", domain.OAuthRegistrationDCR),
				oauthReasonAttr("client_limit_reached"), observability.ClientIP(clientIP), oauthDurationAttr(started))
			return nil, newOAuthProtocolError(http.StatusServiceUnavailable, "temporarily_unavailable", "client registration capacity is exhausted", "client_limit_reached")
		}
		s.log(ctx, slog.LevelError, "oauth_client_registration_failed", oauthStageDCR,
			observability.String("registration_kind", domain.OAuthRegistrationDCR),
			oauthReasonAttr("store_unavailable"), observability.String("error", err.Error()), oauthDurationAttr(started))
		return nil, fmt.Errorf("store oauth client: %w", err)
	}
	s.log(ctx, slog.LevelInfo, "oauth_client_registered", oauthStageDCR,
		observability.String("registration_kind", domain.OAuthRegistrationDCR),
		observability.String("oauth_client_id", client.ClientID),
		observability.Int("redirect_uri_count", len(client.RedirectURIs)),
		observability.ClientIP(clientIP),
		oauthDurationAttr(started))
	return client, nil
}
