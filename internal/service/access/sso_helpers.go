package access

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/google/uuid"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"

	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
)

type oidcLoginClaims struct {
	Subject             string
	ExternalID          string
	TenantID            string
	Email               string
	DisplayName         string
	Nonce               string
	Groups              []string
	IDTokenClaimNames   []string
	UserInfoClaimNames  []string
	GroupsFromUserInfo  bool
	UserInfoError       string
	UserInfoClaimsError string
}

var errSSOTenantMismatch = fmt.Errorf("oidc token tenant does not match the configured sso tenant: %w", ErrSSOAccessDenied)

var ssoClaimNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,127}$`)

type SSOSetupErrorCode string

const (
	SSOSetupGroupsMissing     SSOSetupErrorCode = "groups_missing"
	SSOSetupGroupLookupFailed SSOSetupErrorCode = "group_lookup_failed"
	SSOSetupMappingMissing    SSOSetupErrorCode = "mapping_missing"
	SSOSetupEntitlementEmpty  SSOSetupErrorCode = "entitlement_empty"

	ssoEntitlementSourceClaims   = "claims"
	ssoEntitlementSourceEndpoint = "endpoint"
)

type SSOSetupError struct {
	Code SSOSetupErrorCode
	Err  error
}

func NewSSOSetupError(code SSOSetupErrorCode, err error) error {
	if err == nil {
		err = ErrSSOAccessDenied
	}
	return &SSOSetupError{Code: code, Err: err}
}

func (e *SSOSetupError) Error() string {
	if e == nil || e.Err == nil {
		return ErrSSOAccessDenied.Error()
	}
	return e.Err.Error()
}

func (e *SSOSetupError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func SSOSetupErrorMessage(err error) (string, bool) {
	var setupErr *SSOSetupError
	if !errors.As(err, &setupErr) {
		return "", false
	}
	switch setupErr.Code {
	case SSOSetupGroupsMissing:
		return "sso setup failed: no groups found in configured claims", true
	case SSOSetupGroupLookupFailed:
		return "sso setup failed: group lookup failed", true
	case SSOSetupMappingMissing:
		return "No mapping matched your groups. Ask your administrator to check your identity-provider group assignment and Dense-Mem team mapping.", true
	case SSOSetupEntitlementEmpty:
		return "sso setup failed: no enabled team entitlement matched", true
	default:
		return "sso setup failed", true
	}
}

func readOIDCClaims(ctx context.Context, provider *oidc.Provider, token *oauth2.Token, idToken *oidc.IDToken, ssoProvider domain.SSOProvider) (oidcLoginClaims, error) {
	var raw map[string]json.RawMessage
	if err := idToken.Claims(&raw); err != nil {
		return oidcLoginClaims{}, fmt.Errorf("failed to parse oidc claims: %w", err)
	}
	externalID, err := oidcIdentityValue(raw, ssoProvider, idToken.Subject)
	if err != nil {
		return oidcLoginClaims{}, err
	}
	claims := oidcLoginClaims{
		Subject:           idToken.Subject,
		ExternalID:        externalID,
		TenantID:          firstClaimString(raw, "tid"),
		Email:             firstClaimString(raw, "email", "preferred_username", "upn"),
		DisplayName:       firstClaimString(raw, "name", "display_name"),
		Nonce:             firstClaimString(raw, "nonce"),
		Groups:            groupsFromRawClaims(raw, ssoProvider.GroupClaims),
		IDTokenClaimNames: rawClaimNames(raw),
	}
	if ssoProvider.TenantID != "" && claims.TenantID != ssoProvider.TenantID {
		return oidcLoginClaims{}, errSSOTenantMismatch
	}
	if claims.ExternalID != "" {
		claims.Subject = claims.ExternalID
	}
	if claims.Email == "" || claims.DisplayName == "" || len(claims.Groups) == 0 {
		info, err := provider.UserInfo(ctx, oauth2.StaticTokenSource(token))
		if err == nil && info != nil {
			if info.Subject != idToken.Subject {
				return oidcLoginClaims{}, fmt.Errorf("userinfo subject mismatch: %w", ErrSSOAccessDenied)
			}
			var userInfoRaw map[string]json.RawMessage
			if err := info.Claims(&userInfoRaw); err == nil {
				claims.UserInfoClaimNames = rawClaimNames(userInfoRaw)
				if claims.Email == "" {
					claims.Email = firstClaimString(userInfoRaw, "email", "preferred_username", "upn")
				}
				if claims.DisplayName == "" {
					claims.DisplayName = firstClaimString(userInfoRaw, "name", "display_name")
				}
				if len(claims.Groups) == 0 {
					claims.Groups = groupsFromRawClaims(userInfoRaw, ssoProvider.GroupClaims)
					claims.GroupsFromUserInfo = len(claims.Groups) > 0
				}
			} else {
				claims.UserInfoClaimsError = "userinfo_claims_invalid"
			}
		} else if err != nil {
			claims.UserInfoError = "userinfo_unavailable"
		} else {
			claims.UserInfoError = "userinfo response missing"
		}
	}
	if claims.DisplayName == "" {
		claims.DisplayName = claims.Email
	}
	if claims.DisplayName == "" {
		claims.DisplayName = claims.Subject
	}
	return claims, nil
}

func oidcIdentityValue(raw map[string]json.RawMessage, provider domain.SSOProvider, fallback string) (string, error) {
	claim := strings.TrimSpace(provider.IdentityClaim)
	explicit := claim != ""
	if claim == "" {
		claim = "sub"
		if provider.Kind == domain.SSOProviderKindAzureAD {
			claim = "oid"
		}
	}
	if claim == "sub" {
		return fallback, nil
	}
	value := firstClaimString(raw, claim)
	if value == "" {
		if explicit {
			return "", fmt.Errorf("configured oidc identity claim %q is missing", claim)
		}
		return fallback, nil
	}
	return value, nil
}

func rawClaimNames(raw map[string]json.RawMessage) []string {
	names := make([]string, 0, len(raw))
	for name := range raw {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

type HTTPSSOGroupResolver struct {
	HTTPClient *http.Client
}

func (r *HTTPSSOGroupResolver) ResolveGroups(ctx context.Context, provider domain.SSOProvider, subject, accessToken string) ([]string, error) {
	endpoint := strings.TrimSpace(provider.GroupsEndpoint)
	if endpoint == "" {
		return nil, ErrSSOGroupRefreshUnavailable
	}
	token := strings.TrimSpace(accessToken)
	if token == "" {
		if secret, ok := ssoClientCredentialsSecret(provider); ok {
			ctx = observability.WithAuthenticationSecrets(ctx, secret)
		}
		credentialToken, err := r.clientCredentialsToken(ctx, provider)
		if err != nil {
			return nil, err
		}
		token = credentialToken
	}

	ctx = observability.WithAuthenticationSecrets(ctx, token)
	endpoint = substituteSSOSubject(endpoint, subject)
	method := http.MethodGet
	var body io.Reader
	if provider.Kind == domain.SSOProviderKindAzureAD && strings.Contains(endpoint, "getMemberGroups") {
		method = http.MethodPost
		body = bytes.NewBufferString(`{"securityEnabledOnly":false}`)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}

	client := r.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &accesscontract.SSOLookupError{Reason: "groups_endpoint_unavailable"}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil {
		if stopped := accesscontract.SSORenewalRecheckInterruption(req.Context(), err); stopped != nil {
			return nil, stopped
		}
		return nil, &accesscontract.SSOLookupError{Reason: "groups_read_failed"}
	}
	if len(data) > 1<<20 {
		return nil, &accesscontract.SSOLookupError{Reason: "groups_response_too_large"}
	}
	var payload any
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, &accesscontract.SSOLookupError{Reason: "groups_response_invalid"}
	}
	return parseSSOGroups(payload)
}

// ssoClientCredentialsSecret returns the client secret used to refresh groups
// without a user access token, or false when the provider is not configured
// for it (no secret env, no groups scopes, or an empty secret value).
func ssoClientCredentialsSecret(provider domain.SSOProvider) (string, bool) {
	if provider.ClientSecretEnv == "" || strings.HasPrefix(provider.ClientSecretEnv, "DENSE_MEM_ZITADEL_") || len(provider.GroupsScopes) == 0 {
		return "", false
	}
	secret := os.Getenv(provider.ClientSecretEnv)
	if strings.TrimSpace(secret) == "" {
		return "", false
	}
	return secret, true
}

// ssoBackgroundGroupRefreshConfigured reports whether HTTPSSOGroupResolver can
// refresh a subject's groups without that user's access token. Otherwise an
// expired claims-sourced entitlement can be renewed only by interactive login.
func ssoBackgroundGroupRefreshConfigured(provider domain.SSOProvider) bool {
	if provider.EntitlementLookup != nil && provider.EntitlementLookup.Mode != "" {
		return true
	}
	return ssoSubjectBoundEndpoint(provider.GroupsEndpoint) && provider.ClientSecretEnv != "" && len(provider.GroupsScopes) > 0
}

func ssoSubjectBoundEndpoint(raw string) bool {
	decoded, err := url.QueryUnescape(raw)
	if err != nil {
		return false
	}
	marker := "SSOSUBJECT"
	for strings.Contains(raw, marker) || strings.Contains(decoded, marker) {
		marker += "X"
	}
	for _, placeholder := range []string{"{subject}", "{{subject}}"} {
		if !strings.Contains(raw, placeholder) {
			continue
		}
		parsed, err := url.Parse(strings.ReplaceAll(raw, placeholder, marker))
		if err != nil {
			return false
		}
		for _, segment := range strings.Split(parsed.Path, "/") {
			if segment == marker {
				return true
			}
		}
		for _, values := range parsed.Query() {
			for _, value := range values {
				if value == marker {
					return true
				}
			}
		}
	}
	return false
}

func (r *HTTPSSOGroupResolver) clientCredentialsToken(ctx context.Context, provider domain.SSOProvider) (string, error) {
	secret, ok := ssoClientCredentialsSecret(provider)
	if !ok {
		return "", ErrSSOGroupRefreshUnavailable
	}
	ctx = observability.WithAuthenticationSecrets(ctx, secret)
	discoveryClient, _ := ctx.Value(oauth2.HTTPClient).(*http.Client)
	observed, discoveryStopped := accesscontract.ObserveSSORenewalHTTP(ctx, discoveryClient)
	discoveryCtx := ctx
	if observed != discoveryClient {
		discoveryCtx = context.WithValue(ctx, oauth2.HTTPClient, observed)
	}
	oidcProvider, err := oidc.NewProvider(discoveryCtx, provider.IssuerURL)
	if err != nil {
		if stopped := discoveryStopped(); stopped != nil {
			return "", stopped
		}
		return "", &accesscontract.SSOLookupError{Reason: "service_authentication_failed"}
	}
	conf := clientcredentials.Config{
		ClientID:     provider.ClientID,
		ClientSecret: secret,
		TokenURL:     oidcProvider.Endpoint().TokenURL,
		Scopes:       provider.GroupsScopes,
	}
	httpClient := r.HTTPClient
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	observed, tokenStopped := accesscontract.ObserveSSORenewalHTTP(ctx, httpClient)
	ctx = context.WithValue(ctx, oauth2.HTTPClient, observed)
	token, err := conf.Token(ctx)
	if err != nil {
		if stopped := tokenStopped(); stopped != nil {
			return "", stopped
		}
		return "", &accesscontract.SSOLookupError{Reason: "service_authentication_failed"}
	}
	if token == nil || token.AccessToken == "" {
		return "", ErrSSOGroupRefreshUnavailable
	}
	return token.AccessToken, nil
}

func HashSSOToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func secureRandomToken(bytes int) (string, error) {
	buf := make([]byte, bytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func hashMatches(raw, expectedHash string) bool {
	if strings.TrimSpace(raw) == "" || strings.TrimSpace(expectedHash) == "" {
		return false
	}
	got := HashSSOToken(raw)
	return subtle.ConstantTimeCompare([]byte(got), []byte(expectedHash)) == 1
}

// maxSafeRedirectPathLength bounds post-login redirect paths, which include
// OAuth consent returns such as /ui/oauth/authorize?request=<id>.
const maxSafeRedirectPathLength = 2048

// safeRedirectPath keeps post-login redirects same-origin. Browsers normalize
// backslashes and strip control characters, so either can turn a relative path
// into a scheme-relative redirect; both are rejected anywhere in the value.
func safeRedirectPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" ||
		len(trimmed) > maxSafeRedirectPathLength ||
		!strings.HasPrefix(trimmed, "/") ||
		strings.HasPrefix(trimmed, "//") ||
		strings.ContainsRune(trimmed, '\\') ||
		strings.ContainsFunc(trimmed, unicode.IsControl) {
		return "/ui"
	}
	return trimmed
}

func ssoMembershipName(email, displayName string, identityID uuid.UUID) string {
	base := strings.TrimSpace(email)
	if base == "" {
		base = strings.TrimSpace(displayName)
	}
	if base == "" {
		base = identityID.String()
	}
	suffix := identityID.String()
	if len(suffix) > 8 {
		suffix = suffix[:8]
	}
	name := "SSO " + base + " " + suffix
	if len([]rune(name)) <= 100 {
		return name
	}
	runes := []rune(base)
	limit := 100 - len([]rune("SSO  "+suffix))
	if limit < 8 {
		limit = 8
	}
	if len(runes) > limit {
		runes = runes[:limit]
	}
	return "SSO " + string(runes) + " " + suffix
}

func firstClaimString(raw map[string]json.RawMessage, names ...string) string {
	for _, name := range names {
		data, ok := raw[name]
		if !ok {
			continue
		}
		var value string
		if err := json.Unmarshal(data, &value); err == nil {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func groupsFromRawClaims(raw map[string]json.RawMessage, names []string) []string {
	if len(names) == 0 {
		names = []string{"groups"}
	}
	var groups []string
	for _, name := range names {
		data, ok := raw[name]
		if !ok {
			continue
		}
		var values []string
		if err := json.Unmarshal(data, &values); err == nil {
			groups = append(groups, values...)
			continue
		}
		var single string
		if err := json.Unmarshal(data, &single); err == nil && single != "" {
			groups = append(groups, single)
			continue
		}
		var keyed map[string]json.RawMessage
		if err := json.Unmarshal(data, &keyed); err == nil {
			for key := range keyed {
				groups = append(groups, key)
			}
		}
	}
	return dedupeStrings(groups)
}

func substituteSSOSubject(raw, subject string) string {
	endpoint := strings.ReplaceAll(raw, "{{subject}}", "{subject}")
	path, query, hasQuery := strings.Cut(endpoint, "?")
	path = strings.ReplaceAll(path, "{subject}", url.PathEscape(subject))
	if hasQuery {
		return path + "?" + strings.ReplaceAll(query, "{subject}", url.QueryEscape(subject))
	}
	return path
}

func parseSSOGroups(payload any) ([]string, error) {
	if object, ok := payload.(map[string]any); ok {
		for _, name := range []string{"@odata.nextLink", "next", "nextPageToken"} {
			if v, exists := object[name]; exists && v != "" && v != nil {
				return nil, &accesscontract.SSOLookupError{Reason: "groups_incomplete"}
			}
		}
		var child any
		found := false
		for _, key := range []string{"groups", "value", "items", "members"} {
			if value, ok := object[key]; ok {
				if found {
					return nil, &accesscontract.SSOLookupError{Reason: "groups_response_invalid"}
				}
				child = value
				found = true
			}
		}
		if found {
			return parseSSOGroups(child)
		}
		if embedded, ok := object["_embedded"].(map[string]any); ok && len(embedded) == 1 {
			for _, value := range embedded {
				return parseSSOGroups(value)
			}
		}
	}
	if values, ok := payload.([]any); ok {
		result := make([]string, 0, len(values))
		for _, raw := range values {
			value := ""
			switch v := raw.(type) {
			case string:
				value = v
			case map[string]any:
				for _, key := range []string{"id", "group_id", "groupId"} {
					if id, ok := v[key].(string); ok && id != "" {
						value = id
						break
					}
				}
			}
			if value == "" || value != strings.TrimSpace(value) {
				return nil, &accesscontract.SSOLookupError{Reason: "groups_response_invalid"}
			}
			result = append(result, value)
		}
		return dedupeStrings(result), nil
	}
	return nil, &accesscontract.SSOLookupError{Reason: "groups_response_invalid"}
}

func extractGroupsFromPayload(payload any) []string {
	switch value := payload.(type) {
	case []any:
		return groupsFromArray(value)
	case map[string]any:
		for _, key := range []string{"groups", "value", "items", "members"} {
			if child, ok := value[key]; ok {
				if groups := extractGroupsFromPayload(child); len(groups) > 0 {
					return groups
				}
			}
		}
		if embedded, ok := value["_embedded"].(map[string]any); ok {
			for _, child := range embedded {
				if groups := extractGroupsFromPayload(child); len(groups) > 0 {
					return groups
				}
			}
		}
	}
	return nil
}

func groupsFromArray(values []any) []string {
	groups := make([]string, 0, len(values))
	for _, item := range values {
		switch v := item.(type) {
		case string:
			groups = append(groups, v)
		case map[string]any:
			for _, key := range []string{"id", "group_id", "groupId"} {
				if raw, ok := v[key].(string); ok && strings.TrimSpace(raw) != "" {
					groups = append(groups, raw)
					break
				}
			}
		}
	}
	return dedupeStrings(groups)
}

type teamEntitlement struct {
	Check   *domain.SSOEntitlementCheck
	Scopes  []string
	Role    string
	GroupID string
}

func mergedEntitlementForTeam(mappings []*domain.SSOGroupMapping, teamID uuid.UUID) (teamEntitlement, bool) {
	entitlement := teamEntitlement{Role: CredentialRoleMember}
	found := false
	for _, mapping := range mappings {
		if mapping == nil || !mapping.Enabled || mapping.TeamID != teamID {
			continue
		}
		found = true
		entitlement.Scopes = mergeScopes(entitlement.Scopes, mapping.Scopes)
		if normalizeSSORole(mapping.Role) == CredentialRoleManager {
			entitlement.Role = CredentialRoleManager
		}
		if entitlement.GroupID == "" {
			entitlement.GroupID = mapping.GroupID
		} else if !strings.Contains(","+entitlement.GroupID+",", ","+mapping.GroupID+",") {
			entitlement.GroupID += "," + mapping.GroupID
		}
	}
	if !found {
		return teamEntitlement{}, false
	}
	if len(entitlement.Scopes) == 0 {
		entitlement.Scopes = []string{CredentialScopeRead}
	}
	if entitlement.Role == CredentialRoleManager {
		entitlement.Scopes = managerCredentialScopes(entitlement.Scopes)
	}
	return entitlement, true
}

func normalizeSSOScopes(scopes []string) []string {
	if len(scopes) == 0 {
		return []string{CredentialScopeRead}
	}
	normalized, err := NormalizeCredentialScopes(scopes)
	if err != nil {
		return []string{CredentialScopeRead}
	}
	return normalized
}

func normalizeSSORole(role string) string {
	normalized, err := NormalizeCredentialRole(role)
	if err != nil || normalized == "" {
		return CredentialRoleMember
	}
	return normalized
}

func mergeScopes(left, right []string) []string {
	set := make(map[string]struct{}, len(left)+len(right))
	for _, scope := range normalizeSSOScopes(left) {
		set[scope] = struct{}{}
	}
	for _, scope := range normalizeSSOScopes(right) {
		set[scope] = struct{}{}
	}
	result := make([]string, 0, len(set))
	if _, ok := set[CredentialScopeRead]; ok {
		result = append(result, CredentialScopeRead)
	}
	if _, ok := set[CredentialScopeWrite]; ok {
		result = append(result, CredentialScopeWrite)
	}
	if _, ok := set[CredentialScopeFeedbackRead]; ok {
		result = append(result, CredentialScopeFeedbackRead)
	}
	return result
}

func dedupeStrings(values []string) []string {
	set := make(map[string]struct{}, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed != "" {
			set[trimmed] = struct{}{}
		}
	}
	result := make([]string, 0, len(set))
	for value := range set {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func interactiveOAuthScopes(provider domain.SSOProvider) []string {
	scopes := normalizeOAuthScopes(provider.Scopes)
	if len(scopes) == 0 {
		scopes = []string{"openid", "profile", "email"}
	}
	if strings.TrimSpace(provider.GroupsEndpoint) != "" {
		scopes = appendOAuthScopes(scopes, provider.GroupsScopes...)
	}
	if !containsString(scopes, oidc.ScopeOpenID) {
		scopes = append([]string{oidc.ScopeOpenID}, scopes...)
	}
	return scopes
}

func normalizeOAuthScopes(scopes []string) []string {
	return appendOAuthScopes(nil, scopes...)
}

func appendOAuthScopes(scopes []string, values ...string) []string {
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed != "" && !containsString(scopes, trimmed) {
			scopes = append(scopes, trimmed)
		}
	}
	return scopes
}

func ssoActiveEntitlementCacheTTL(runtime SSORuntimeConfig, source string) time.Duration {
	if source == ssoEntitlementSourceClaims {
		return runtime.SessionTTL
	}
	return runtime.EntitlementCacheTTL
}

func ssoEntitlementCacheMessage(source string) string {
	if strings.TrimSpace(source) == "" {
		return ""
	}
	return "source=" + source
}

func ssoKeyRequiresEntitlementValidation(key *domain.Credential) bool {
	return key != nil && key.OwnerIdentityID != nil
}

func ssoRuntimeReadyForPublicLogin(runtime SSORuntimeConfig) bool {
	base, err := domain.NormalizePublicBaseURL(runtime.PublicBaseURL)
	return err == nil && base != ""
}

func ssoProviderReadyForPublicLogin(provider *domain.SSOProvider) bool {
	if provider == nil || !provider.Enabled || provider.RetiredAt != nil {
		return false
	}
	copy := *provider
	if err := normalizeSSOProvider(&copy); err != nil {
		return false
	}
	if copy.ClientSecretEnv != "" && strings.TrimSpace(os.Getenv(copy.ClientSecretEnv)) == "" {
		return false
	}
	return true
}

func normalizeSSOProvider(provider *domain.SSOProvider) error {
	provider.Name = strings.TrimSpace(provider.Name)
	if provider.Name == "" {
		return fmt.Errorf("sso provider name is required")
	}
	if len([]rune(provider.Name)) > 100 {
		return fmt.Errorf("sso provider name must be at most 100 characters")
	}
	switch provider.Kind {
	case domain.SSOProviderKindAzureAD, domain.SSOProviderKindPingOne, domain.SSOProviderKindGenericOIDC:
	default:
		return fmt.Errorf("sso provider kind must be azure_ad, pingone, or generic_oidc")
	}
	provider.IssuerURL = strings.TrimSpace(provider.IssuerURL)
	if provider.IssuerURL == "" {
		return fmt.Errorf("sso issuer_url is required")
	}
	parsed, err := url.Parse(provider.IssuerURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("sso issuer_url must be an absolute URL")
	}
	if parsed.Scheme != "https" && parsed.Hostname() != "localhost" && parsed.Hostname() != "127.0.0.1" {
		return fmt.Errorf("sso issuer_url must use https")
	}
	provider.ClientID = strings.TrimSpace(provider.ClientID)
	if provider.ClientID == "" {
		return fmt.Errorf("sso client_id is required")
	}
	provider.ClientSecretEnv = strings.TrimSpace(provider.ClientSecretEnv)
	provider.TenantID = strings.TrimSpace(provider.TenantID)
	provider.IdentityClaim = strings.TrimSpace(provider.IdentityClaim)
	if provider.IdentityClaim == "" {
		provider.IdentityClaim = "sub"
		if provider.Kind == domain.SSOProviderKindAzureAD {
			provider.IdentityClaim = "oid"
		}
	}
	if !ssoClaimNamePattern.MatchString(provider.IdentityClaim) {
		return fmt.Errorf("sso identity_claim is invalid")
	}
	provider.GroupsEndpoint = strings.TrimSpace(provider.GroupsEndpoint)
	if provider.GroupsEndpoint != "" {
		parsedEndpoint, err := url.Parse(provider.GroupsEndpoint)
		if err != nil || parsedEndpoint.Scheme != "https" || parsedEndpoint.Host == "" {
			return fmt.Errorf("sso groups_endpoint must be an absolute https URL")
		}
		if parsedEndpoint.User != nil {
			return fmt.Errorf("sso groups_endpoint must not include credentials")
		}
	}
	provider.Scopes = dedupeStrings(provider.Scopes)
	if len(provider.Scopes) == 0 {
		provider.Scopes = []string{"openid", "profile", "email"}
	}
	if !containsString(provider.Scopes, "openid") {
		provider.Scopes = append([]string{"openid"}, provider.Scopes...)
	}
	provider.GroupClaims = dedupeStrings(provider.GroupClaims)
	if len(provider.GroupClaims) == 0 {
		provider.GroupClaims = []string{"groups"}
	}
	provider.GroupsScopes = dedupeStrings(provider.GroupsScopes)
	if err := domain.ValidateSSOEntitlementLookup(*provider); err != nil {
		return err
	}
	if provider.EntitlementLookup != nil && provider.EntitlementLookup.Mode == "" {
		provider.EntitlementLookup = nil
	}
	if lookup := provider.EntitlementLookup; lookup != nil && lookup.Mode != "" {
		if credential, err := config.ZITADELServiceCredentialFor(lookup.CredentialAlias); err == nil && (credential.Issuer != provider.IssuerURL || credential.ClientID == provider.ClientID) {
			return &domain.SSOConfigurationError{Reason: "lookup credential authority does not match provider"}
		}
	}
	return nil
}

func normalizeSSOProviderForWrite(provider *domain.SSOProvider) error {
	if err := normalizeSSOProvider(provider); err != nil {
		return err
	}
	if provider.Kind == domain.SSOProviderKindAzureAD && provider.TenantID == "" {
		return fmt.Errorf("sso tenant_id is required for azure_ad providers")
	}
	return normalizeSSOProtectedResourceConfig(provider)
}

func normalizeSSOProtectedResourceConfig(provider *domain.SSOProvider) error {
	config := &provider.ProtectedResource.OAuthProtectedResourceConfig
	if config.JWKSSource == "" {
		config.JWKSSource = "discovery"
	}
	if len(config.Algorithms) == 0 {
		config.Algorithms = []string{"RS256"}
	}
	if config.ScopeClaim == "" {
		config.ScopeClaim = "scope"
	}
	for _, mapping := range config.ScopeMappings {
		for _, internalScope := range mapping.InternalScopes {
			switch internalScope {
			case CredentialScopeRead, CredentialScopeWrite, CredentialScopeFeedbackRead:
			default:
				return fmt.Errorf("sso protected_resource internal scopes may contain only read, write, or feedback:read")
			}
		}
	}
	name := provider.ID.String()
	if provider.ProtectedResource.Enabled {
		_, err := validateOAuthProfiles([]domain.OAuthProtectedResourceProfile{{
			Name:              name,
			Issuer:            provider.IssuerURL,
			ProtectedResource: *config,
		}})
		return err
	}
	return validateOptionalOAuthProtectedResourceConfig(name, *config)
}

func (s *SSOService) validateProtectedResourceProviderSet(ctx context.Context, candidate *domain.SSOProvider) error {
	if s == nil || s.repo == nil || candidate == nil {
		return fmt.Errorf("sso provider repository is unavailable")
	}
	providers, err := s.repo.ListProviders(ctx)
	if err != nil {
		return err
	}
	profiles := make([]domain.OAuthProtectedResourceProfile, 0, len(providers)+1)
	seenCandidate := false
	for _, provider := range providers {
		if provider == nil {
			continue
		}
		if provider.ID == candidate.ID {
			provider = candidate
			seenCandidate = true
		}
		if !provider.Enabled || provider.RetiredAt != nil || !provider.ProtectedResource.Enabled {
			continue
		}
		profiles = append(profiles, oauthProfileFromSSOProvider(provider))
	}
	if !seenCandidate && candidate.Enabled && candidate.RetiredAt == nil && candidate.ProtectedResource.Enabled {
		profiles = append(profiles, oauthProfileFromSSOProvider(candidate))
	}
	if len(profiles) == 0 {
		return nil
	}
	_, err = validateOAuthProfiles(profiles)
	return err
}

func ssoProviderWriteError(err error, issuer string) error {
	if errors.Is(err, accesscontract.ErrSSOProtectedResourceProfileLimit) {
		return fmt.Errorf("OAuth protected-resource config requires between 1 and %d profiles", domain.OAuthProtectedResourceMaximumProfiles)
	}
	if errors.Is(err, accesscontract.ErrOAuthIssuerConflict) {
		return fmt.Errorf("OAuth profile issuer %q is duplicated", issuer)
	}
	return err
}

func oauthProfileFromSSOProvider(provider *domain.SSOProvider) domain.OAuthProtectedResourceProfile {
	return domain.OAuthProtectedResourceProfile{
		Name:              provider.ID.String(),
		Issuer:            provider.IssuerURL,
		ProtectedResource: provider.ProtectedResource.OAuthProtectedResourceConfig,
	}
}

func normalizeSSOGroupMapping(mapping *domain.SSOGroupMapping) error {
	if mapping.ProviderID == uuid.Nil {
		return fmt.Errorf("sso provider ID is required")
	}
	if mapping.TeamID == uuid.Nil {
		return fmt.Errorf("sso team ID is required")
	}
	mapping.GroupID = strings.TrimSpace(mapping.GroupID)
	if mapping.GroupID == "" {
		return fmt.Errorf("sso group_id is required")
	}
	mapping.GroupName = strings.TrimSpace(mapping.GroupName)
	scopes, err := NormalizeCredentialScopes(mapping.Scopes)
	if err != nil {
		return err
	}
	if len(mapping.Scopes) == 0 {
		scopes = []string{CredentialScopeRead}
	}
	mapping.Scopes = scopes
	role, err := NormalizeCredentialRole(mapping.Role)
	if err != nil {
		return err
	}
	if role == "" {
		role = CredentialRoleMember
	}
	mapping.Role = role
	if mapping.Role == CredentialRoleManager {
		mapping.Scopes = managerCredentialScopes(mapping.Scopes)
	}
	return nil
}
