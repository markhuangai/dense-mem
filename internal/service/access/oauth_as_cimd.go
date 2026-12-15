package access

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/netguard"
	"github.com/markhuangai/dense-mem/internal/observability"
)

// Client ID Metadata Document limits (ADR 0024). The fetch target is chosen by
// an unauthenticated caller, so every bound is enforced before or during I/O.
const (
	oauthCIMDTimeout       = 5 * time.Second
	oauthCIMDMaxBodyBytes  = 64 << 10
	oauthCIMDCacheTTL      = 10 * time.Minute
	oauthCIMDCacheCapacity = 256
)

var (
	errCIMDURLInvalid = errors.New("cimd client_id url is invalid")
	// errCIMDHostBlocked rejects IP literals and localhost before any fetch;
	// it is reported as ssrf_blocked like the dial-time address guard. It
	// wraps errCIMDURLInvalid because a blocked host is still an invalid URL.
	errCIMDHostBlocked    = fmt.Errorf("%w: names a blocked host", errCIMDURLInvalid)
	errCIMDAddressBlocked = errors.New("cimd destination address is not globally routable")
)

func cimdGlobalAddress(addr netip.Addr) bool { return netguard.GlobalAddress(addr) }

func cimdDialControl(network, address string, connection syscall.RawConn) error {
	if err := netguard.DialControl(network, address, connection); err != nil {
		return errCIMDAddressBlocked
	}
	return nil
}

// newCIMDTransport is the production CIMD transport: no proxy (a proxy would
// connect to the target on our behalf without the dial guard) and the dial
// guard on every connection.
func newCIMDTransport() *http.Transport {
	dialer := &net.Dialer{Timeout: oauthCIMDTimeout, Control: cimdDialControl}
	return &http.Transport{
		Proxy:                  nil,
		DialContext:            dialer.DialContext,
		ForceAttemptHTTP2:      true,
		TLSHandshakeTimeout:    oauthCIMDTimeout,
		ResponseHeaderTimeout:  oauthCIMDTimeout,
		MaxResponseHeaderBytes: 16 << 10,
		MaxIdleConns:           16,
		IdleConnTimeout:        30 * time.Second,
	}
}

func newCIMDHTTPClient(transport http.RoundTripper) *http.Client {
	if transport == nil {
		transport = newCIMDTransport()
	}
	return &http.Client{
		Transport: transport,
		Timeout:   oauthCIMDTimeout,
		// Zero redirects: a 3xx is returned as-is and rejected by the caller.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// validateCIMDClientID enforces the CIMD client_id URL grammar: https on port
// 443, a DNS host name (no IP literal), no userinfo, query, or fragment, and a
// non-root path without dot segments.
func validateCIMDClientID(raw string) (*url.URL, error) {
	if len(raw) > domain.OAuthMaxRedirectURILength || !strings.HasPrefix(raw, "https://") ||
		strings.ContainsAny(raw, "?#\\") ||
		strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return nil, errCIMDURLInvalid
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil || parsed.Opaque != "" ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return nil, errCIMDURLInvalid
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return nil, errCIMDURLInvalid
	}
	host := parsed.Hostname()
	if strings.EqualFold(host, "localhost") {
		return nil, errCIMDHostBlocked
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return nil, errCIMDHostBlocked
	}
	if host == "" || !strings.Contains(host, ".") ||
		strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return nil, errCIMDURLInvalid
	}
	for _, r := range host {
		if !(r == '.' || r == '-' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return nil, errCIMDURLInvalid
		}
	}
	path := parsed.EscapedPath()
	if path == "" || path == "/" || strings.Contains(strings.ToLower(path), "%2e") {
		return nil, errCIMDURLInvalid
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "." || segment == ".." {
			return nil, errCIMDURLInvalid
		}
	}
	return parsed, nil
}

// cimdFetchError carries the diagnostic reason for a rejected document.
type cimdFetchError struct {
	reason string
	err    error
}

func (e *cimdFetchError) Error() string { return "cimd " + e.reason + ": " + e.err.Error() }
func (e *cimdFetchError) Unwrap() error { return e.err }

type cimdCacheEntry struct {
	client    *domain.OAuthClient
	expiresAt time.Time
}

type cimdCall struct {
	done   chan struct{}
	client *domain.OAuthClient
	err    error
}

// cimdResolver fetches, validates, persists, and caches CIMD clients. One
// in-flight fetch per client_id serves every concurrent caller.
type cimdResolver struct {
	client *http.Client
	store  OAuthASStore
	now    func() time.Time

	mu       sync.Mutex
	cache    map[string]cimdCacheEntry
	inflight map[string]*cimdCall
}

func newCIMDResolver(transport http.RoundTripper, store OAuthASStore, now func() time.Time) *cimdResolver {
	return &cimdResolver{
		client:   newCIMDHTTPClient(transport),
		store:    store,
		now:      now,
		cache:    make(map[string]cimdCacheEntry),
		inflight: make(map[string]*cimdCall),
	}
}

func (r *cimdResolver) resolve(ctx context.Context, clientID string) (*domain.OAuthClient, error) {
	if _, err := validateCIMDClientID(clientID); err != nil {
		reason := "invalid_client_id_url"
		if errors.Is(err, errCIMDHostBlocked) {
			reason = "ssrf_blocked"
		}
		return nil, &cimdFetchError{reason: reason, err: err}
	}
	r.mu.Lock()
	if entry, ok := r.cache[clientID]; ok && r.now().Before(entry.expiresAt) {
		r.mu.Unlock()
		return cloneOAuthClient(entry.client), nil
	}
	call, running := r.inflight[clientID]
	if !running {
		call = &cimdCall{done: make(chan struct{})}
		r.inflight[clientID] = call
		// The shared fetch must not inherit one caller's cancellation.
		go r.run(context.WithoutCancel(ctx), clientID, call)
	}
	r.mu.Unlock()
	select {
	case <-call.done:
		if call.err != nil {
			return nil, call.err
		}
		return cloneOAuthClient(call.client), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *cimdResolver) run(ctx context.Context, clientID string, call *cimdCall) {
	ctx, cancel := context.WithTimeout(ctx, oauthCIMDTimeout)
	defer cancel()
	client, err := r.fetch(ctx, clientID)
	if err == nil {
		if storeErr := r.store.UpsertCIMDClient(ctx, client); storeErr != nil {
			client, err = nil, &cimdFetchError{reason: "store_unavailable", err: storeErr}
		}
	}
	r.mu.Lock()
	if err == nil {
		if len(r.cache) >= oauthCIMDCacheCapacity {
			now := r.now()
			for key, entry := range r.cache {
				if !now.Before(entry.expiresAt) {
					delete(r.cache, key)
				}
			}
			if len(r.cache) >= oauthCIMDCacheCapacity {
				clear(r.cache)
			}
		}
		r.cache[clientID] = cimdCacheEntry{client: client, expiresAt: *client.MetadataExpiresAt}
	}
	delete(r.inflight, clientID)
	call.client, call.err = client, err
	r.mu.Unlock()
	close(call.done)
}

// A fetched document can advertise capabilities for several authorization servers.
type cimdDocument struct {
	oauthClientMetadataDocument
	AuthMethods cimdCapabilities `json:"token_endpoint_auth_methods_supported"`
	Grants      cimdCapabilities `json:"grant_types"`
}

type cimdCapabilities []string

// An omitted capability list uses the existing defaults. An explicit null or empty list cannot.
func (c *cimdCapabilities) UnmarshalJSON(data []byte) error {
	var entries []string
	if err := json.Unmarshal(data, &entries); err != nil {
		return err
	}
	if len(entries) == 0 {
		return errors.New("empty client capability list")
	}
	for _, entry := range entries {
		if entry == "" || strings.ContainsFunc(entry, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
			return errors.New("invalid client capability")
		}
	}
	*c = entries
	return nil
}

func (d cimdDocument) publicClient() (*domain.OAuthClient, *oauthClientMetadataError) {
	selected := d.oauthClientMetadataDocument
	if d.AuthMethods != nil {
		if !containsString(d.AuthMethods, domain.OAuthTokenEndpointAuthNone) {
			return nil, invalidClientMetadata("client does not offer public authentication", "no_public_auth_method")
		}
		method := domain.OAuthTokenEndpointAuthNone
		selected.TokenEndpointAuthMethod = &method
	}
	if d.Grants != nil {
		if !containsString(d.Grants, oauthGrantAuthorizationCode) {
			return nil, invalidClientMetadata("client does not offer authorization_code", "no_authorization_code_grant")
		}
		selected.GrantTypes = []string{oauthGrantAuthorizationCode}
	}
	return normalizedOAuthClient(selected, domain.OAuthMaxCIMDRedirectURIs, false)
}

func (r *cimdResolver) fetch(ctx context.Context, clientID string) (*domain.OAuthClient, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, clientID, nil)
	if err != nil {
		return nil, &cimdFetchError{reason: "invalid_client_id_url", err: err}
	}
	request.Header.Set("Accept", "application/json")
	response, err := r.client.Do(request)
	if err != nil {
		if errors.Is(err, errCIMDAddressBlocked) {
			return nil, &cimdFetchError{reason: "ssrf_blocked", err: err}
		}
		return nil, &cimdFetchError{reason: "fetch_failed", err: err}
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode >= 300 && response.StatusCode < 400:
		return nil, &cimdFetchError{reason: "redirect_blocked", err: fmt.Errorf("status %d", response.StatusCode)}
	case response.StatusCode != http.StatusOK:
		return nil, &cimdFetchError{reason: "fetch_failed", err: fmt.Errorf("status %d", response.StatusCode)}
	}
	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return nil, &cimdFetchError{reason: "content_type_invalid", err: fmt.Errorf("content type %q", response.Header.Get("Content-Type"))}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, oauthCIMDMaxBodyBytes+1))
	if err != nil {
		return nil, &cimdFetchError{reason: "fetch_failed", err: err}
	}
	if len(body) > oauthCIMDMaxBodyBytes {
		return nil, &cimdFetchError{reason: "body_too_large", err: fmt.Errorf("document exceeds %d bytes", oauthCIMDMaxBodyBytes)}
	}
	var document cimdDocument
	if metadataErr := decodeOAuthClientMetadata(body, &document); metadataErr != nil {
		return nil, &cimdFetchError{reason: metadataErr.reason, err: metadataErr}
	}
	if document.ClientID == nil || *document.ClientID != clientID {
		return nil, &cimdFetchError{reason: "client_id_mismatch", err: errors.New("document client_id does not equal the requested client_id")}
	}
	client, metadataErr := document.publicClient()
	if metadataErr != nil {
		return nil, &cimdFetchError{reason: metadataErr.reason, err: metadataErr}
	}
	now := r.now()
	expiresAt := now.Add(oauthCIMDCacheTTL)
	client.ClientID = clientID
	client.RegistrationKind = domain.OAuthRegistrationCIMD
	client.MetadataExpiresAt = &expiresAt
	client.CreatedAt = now
	client.UpdatedAt = now
	return client, nil
}

func cloneOAuthClient(source *domain.OAuthClient) *domain.OAuthClient {
	if source == nil {
		return nil
	}
	clone := *source
	clone.RedirectURIs = append([]string(nil), source.RedirectURIs...)
	clone.GrantTypes = append([]string(nil), source.GrantTypes...)
	clone.ResponseTypes = append([]string(nil), source.ResponseTypes...)
	clone.Metadata = oauthClientMetadataProjection(&clone)
	return &clone
}

// resolveCIMDClient resolves an https client_id and logs a rejected document
// with its diagnostic reason.
func (s *OAuthASService) resolveCIMDClient(ctx context.Context, clientID, clientIP string) (*domain.OAuthClient, error) {
	started := time.Now()
	client, err := s.cimd.resolve(ctx, clientID)
	if err != nil {
		reason := "fetch_failed"
		var fetchErr *cimdFetchError
		if errors.As(err, &fetchErr) {
			reason = fetchErr.reason
		}
		level := slog.LevelWarn
		if reason == "store_unavailable" {
			level = slog.LevelError
		}
		s.log(ctx, level, "oauth_cimd_rejected", oauthStageCIMD,
			observability.String("registration_kind", domain.OAuthRegistrationCIMD),
			oauthClientLogID(clientID),
			oauthReasonAttr(reason),
			observability.ClientIP(clientIP),
			observability.String("error", err.Error()),
			oauthDurationAttr(started))
		return nil, err
	}
	s.log(ctx, slog.LevelDebug, "oauth_cimd_resolved", oauthStageCIMD,
		observability.String("registration_kind", domain.OAuthRegistrationCIMD),
		observability.String("oauth_client_id", clientID),
		observability.String("token_endpoint_auth_method", client.TokenEndpointAuthMethod),
		observability.LogAttr{Key: "grant_types", Value: client.GrantTypes},
		observability.Int("redirect_uri_count", len(client.RedirectURIs)),
		oauthDurationAttr(started))
	return client, nil
}
