package access

import (
	"context"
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

// cimdBlockedPrefixes are special-purpose ranges that netip does not classify
// as private, loopback, link-local, or multicast but that must never be dialed.
var cimdBlockedPrefixes = func() []netip.Prefix {
	values := []string{
		"0.0.0.0/8",          // "this" network
		"100.64.0.0/10",      // carrier-grade NAT
		"192.0.0.0/24",       // IETF protocol assignments
		"192.0.2.0/24",       // TEST-NET-1
		"192.88.99.0/24",     // 6to4 relay anycast
		"198.18.0.0/15",      // benchmarking
		"198.51.100.0/24",    // TEST-NET-2
		"203.0.113.0/24",     // TEST-NET-3
		"240.0.0.0/4",        // reserved, including limited broadcast
		"64:ff9b::/96",       // NAT64 can embed internal IPv4 addresses
		"64:ff9b:1::/48",     // local-use NAT64
		"100::/64",           // discard-only
		"2001::/23",          // IETF protocol assignments, including Teredo
		"2001:db8::/32",      // documentation
		"2002::/16",          // 6to4 can embed internal IPv4 addresses
		"fec0::/10",          // deprecated site-local
		"169.254.169.254/32", // cloud instance metadata (also link-local)
	}
	prefixes := make([]netip.Prefix, 0, len(values))
	for _, value := range values {
		prefixes = append(prefixes, netip.MustParsePrefix(value))
	}
	return prefixes
}()

// cimdGlobalAddress reports whether addr is a globally routable unicast
// address. IPv4-mapped IPv6 addresses are unmapped first so ::ffff:127.0.0.1
// cannot bypass the IPv4 rules.
func cimdGlobalAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.Zone() != "" || addr.IsUnspecified() || addr.IsLoopback() || addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() || !addr.IsGlobalUnicast() {
		return false
	}
	for _, prefix := range cimdBlockedPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

// cimdDialControl runs after DNS resolution and before connect for every
// candidate address, so DNS rebinding cannot reach an internal address.
func cimdDialControl(network, address string, _ syscall.RawConn) error {
	switch network {
	case "tcp", "tcp4", "tcp6":
	default:
		return errCIMDAddressBlocked
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return errCIMDAddressBlocked
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || !cimdGlobalAddress(addr) {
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
	document, metadataErr := decodeOAuthClientMetadata(body)
	if metadataErr != nil {
		return nil, &cimdFetchError{reason: metadataErr.reason, err: metadataErr}
	}
	if document.ClientID == nil || *document.ClientID != clientID {
		return nil, &cimdFetchError{reason: "client_id_mismatch", err: errors.New("document client_id does not equal the requested client_id")}
	}
	client, metadataErr := normalizedOAuthClient(document, domain.OAuthMaxCIMDRedirectURIs, false)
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
		observability.Int("redirect_uri_count", len(client.RedirectURIs)),
		oauthDurationAttr(started))
	return client, nil
}
