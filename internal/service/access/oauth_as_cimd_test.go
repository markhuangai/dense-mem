package access

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
)

const cimdTestClientID = "https://client.example.test/oauth/client.json"

type cimdRoundTripper func(*http.Request) (*http.Response, error)

func (f cimdRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func cimdTestResponse(status int, contentType, body string, headers ...string) *http.Response {
	header := http.Header{"Content-Type": {contentType}}
	for i := 0; i+1 < len(headers); i += 2 {
		header.Set(headers[i], headers[i+1])
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}
}

func cimdTestDocument(t *testing.T, fields map[string]any) string {
	t.Helper()
	document := map[string]any{
		"client_id":     cimdTestClientID,
		"client_name":   "Example MCP Client",
		"redirect_uris": []string{"http://127.0.0.1/callback"},
	}
	for key, value := range fields {
		if value == nil {
			delete(document, key)
			continue
		}
		document[key] = value
	}
	encoded, err := json.Marshal(document)
	require.NoError(t, err)
	return string(encoded)
}

func TestCIMDClientAuthorizesThroughInjectedTransportAndCaches(t *testing.T) {
	var calls atomic.Int32
	f := newOAuthTestFixtureWithTransport(t, cimdRoundTripper(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		assert.Equal(t, cimdTestClientID, r.URL.String())
		assert.Equal(t, "application/json", r.Header.Get("Accept"))
		return cimdTestResponse(http.StatusOK, "application/json; charset=utf-8", cimdTestDocument(t, nil)), nil
	}))
	f.clientID = cimdTestClientID

	tokens := f.connect(f.resource(domain.OAuthResourceAlias, nil, "team-a"), f.keyA)
	require.NotEmpty(t, tokens.AccessToken)
	stored, err := f.store.GetClient(t.Context(), cimdTestClientID)
	require.NoError(t, err)
	require.Equal(t, domain.OAuthRegistrationCIMD, stored.RegistrationKind)
	require.Equal(t, domain.OAuthTokenEndpointAuthNone, stored.TokenEndpointAuthMethod)
	require.NotNil(t, stored.MetadataExpiresAt)

	_ = f.begin("")
	require.Equal(t, int32(1), calls.Load(), "a fresh cached document is not fetched again")
	f.clock.Advance(oauthCIMDCacheTTL + time.Second)
	_ = f.begin("")
	require.Equal(t, int32(2), calls.Load(), "an expired cache entry is refetched")
}

func TestCIMDRejectsUnsafeDocumentsWithoutRedirecting(t *testing.T) {
	thirtyThree := make([]string, 33)
	for i := range thirtyThree {
		thirtyThree[i] = "https://app.example/cb" + strings.Repeat("x", i)
	}
	cases := []struct {
		name     string
		response func(t *testing.T) *http.Response
		reason   string
	}{
		{"redirect", func(t *testing.T) *http.Response {
			return cimdTestResponse(http.StatusFound, "text/html", "", "Location", "https://169.254.169.254/latest/meta-data")
		}, "redirect_blocked"},
		{"oversized body", func(t *testing.T) *http.Response {
			return cimdTestResponse(http.StatusOK, "application/json", cimdTestDocument(t, map[string]any{"client_name": strings.Repeat("a", oauthCIMDMaxBodyBytes)}))
		}, "body_too_large"},
		{"wrong content type", func(t *testing.T) *http.Response {
			return cimdTestResponse(http.StatusOK, "text/html", cimdTestDocument(t, nil))
		}, "content_type_invalid"},
		{"client id mismatch", func(t *testing.T) *http.Response {
			return cimdTestResponse(http.StatusOK, "application/json", cimdTestDocument(t, map[string]any{"client_id": "https://other.example.test/client.json"}))
		}, "client_id_mismatch"},
		{"missing client id", func(t *testing.T) *http.Response {
			return cimdTestResponse(http.StatusOK, "application/json", cimdTestDocument(t, map[string]any{"client_id": nil}))
		}, "client_id_mismatch"},
		{"client secret method", func(t *testing.T) *http.Response {
			return cimdTestResponse(http.StatusOK, "application/json", cimdTestDocument(t, map[string]any{"token_endpoint_auth_method": "client_secret_basic"}))
		}, "invalid_client_metadata"},
		{"duplicate field", func(t *testing.T) *http.Response {
			body := `{"client_id":"` + cimdTestClientID + `","redirect_uris":["http://127.0.0.1/callback"],"redirect_uris":["https://evil.example/cb"]}`
			return cimdTestResponse(http.StatusOK, "application/json", body)
		}, "invalid_client_metadata"},
		{"unsafe redirect uri", func(t *testing.T) *http.Response {
			return cimdTestResponse(http.StatusOK, "application/json", cimdTestDocument(t, map[string]any{"redirect_uris": []string{"javascript:alert(1)"}}))
		}, "invalid_redirect_uri"},
		{"too many redirect uris", func(t *testing.T) *http.Response {
			return cimdTestResponse(http.StatusOK, "application/json", cimdTestDocument(t, map[string]any{"redirect_uris": thirtyThree}))
		}, "invalid_redirect_uri"},
		{"server error", func(t *testing.T) *http.Response {
			return cimdTestResponse(http.StatusInternalServerError, "application/json", `{}`)
		}, "fetch_failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newOAuthTestFixtureWithTransport(t, cimdRoundTripper(func(*http.Request) (*http.Response, error) {
				return tc.response(t), nil
			}))
			f.clientID = cimdTestClientID
			_, err := f.service.BeginAuthorization(t.Context(), f.authorizeInput(""))
			var authorizeErr *OAuthAuthorizeError
			require.ErrorAs(t, err, &authorizeErr)
			require.False(t, authorizeErr.Redirect, "an unverified client never receives a redirect")
			require.Equal(t, "client_unverified", authorizeErr.ReasonCode)
			require.Zero(t, f.store.cimdUps)
			require.Empty(t, f.store.requests)
			record := f.requireLog(oauthStageCIMD, tc.reason)
			require.Equal(t, "WARN", record["level"])
		})
	}
}

func TestCIMDClientIDURLValidation(t *testing.T) {
	for _, raw := range []string{
		cimdTestClientID,
		"https://client.example.test:443/c",
		"https://a.example.test/@user/client",
	} {
		_, err := validateCIMDClientID(raw)
		require.NoError(t, err, raw)
	}
	for _, raw := range []string{
		"http://client.example.test/c",
		"https://169.254.169.254/latest/meta-data",
		"https://127.0.0.1/c",
		"https://10.0.0.8/c",
		"https://[::1]/c",
		"https://[::ffff:127.0.0.1]/c",
		"https://client.example.test:8443/c",
		"https://client.example.test:6379/c",
		"https://user:secret@client.example.test/c",
		"https://client.example.test/c?x=1",
		"https://client.example.test/c?",
		"https://client.example.test/c#f",
		"https://client.example.test/",
		"https://client.example.test",
		"https://client.example.test/a/../c",
		"https://client.example.test/./c",
		"https://client.example.test/a/%2e%2e/c",
		"https://localhost/c",
		"https://intranet/c",
		"https://client.example.test./c",
		"https://client.example.test/c d",
		"HTTPS://client.example.test/c",
	} {
		_, err := validateCIMDClientID(raw)
		require.ErrorIs(t, err, errCIMDURLInvalid, raw)
	}
	// IP literals and localhost are additionally classified as blocked hosts,
	// which the resolver reports as ssrf_blocked.
	for _, raw := range []string{
		"https://169.254.169.254/latest/meta-data",
		"https://127.0.0.1/c",
		"https://10.0.0.8/c",
		"https://[::1]/c",
		"https://[::ffff:127.0.0.1]/c",
		"https://localhost/c",
	} {
		_, err := validateCIMDClientID(raw)
		require.ErrorIs(t, err, errCIMDHostBlocked, raw)
	}
	for _, raw := range []string{"https://client.example.test:8443/c", "https://intranet/c", "http://client.example.test/c"} {
		_, err := validateCIMDClientID(raw)
		require.NotErrorIs(t, err, errCIMDHostBlocked, raw)
	}
}

func TestCIMDGuardedDialerRejectsNonGlobalAddresses(t *testing.T) {
	transport := newCIMDTransport()
	require.Nil(t, transport.Proxy, "a proxy would bypass the dial guard")
	for _, address := range []string{
		"169.254.169.254:443",
		"127.0.0.1:443",
		"10.1.2.3:443",
		"172.16.0.1:443",
		"192.168.1.1:443",
		"100.64.0.1:443",
		"0.0.0.0:443",
		"198.18.0.1:443",
		"240.0.0.1:443",
		"224.0.0.1:443",
		"[::1]:443",
		"[::]:443",
		"[::ffff:127.0.0.1]:443",
		"[::ffff:169.254.169.254]:443",
		"[fd00:ec2::254]:443",
		"[fe80::1]:443",
		"[64:ff9b::a00:1]:443",
		"[2002:a00:1::1]:443",
		"[ff02::1]:443",
	} {
		conn, err := transport.DialContext(t.Context(), "tcp", address)
		if conn != nil {
			_ = conn.Close()
		}
		require.ErrorIs(t, err, errCIMDAddressBlocked, address)
	}
	require.True(t, cimdGlobalAddress(netip.MustParseAddr("93.184.216.34")))
	require.True(t, cimdGlobalAddress(netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946")))
}

func TestCIMDProductionClientNeverReachesLoopbackOrFollowsRedirects(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	_, err := newCIMDHTTPClient(nil).Get(server.URL + "/client.json")
	require.ErrorIs(t, err, errCIMDAddressBlocked)
	require.Zero(t, hits.Load())

	client := newCIMDHTTPClient(cimdRoundTripper(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "client.example.test", r.URL.Host, "redirect targets are never requested")
		return cimdTestResponse(http.StatusMovedPermanently, "text/plain", "", "Location", "https://10.0.0.1/c"), nil
	}))
	response, err := client.Get(cimdTestClientID)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusMovedPermanently, response.StatusCode)
}

// A public host name that resolves to an internal address (DNS rebinding) is
// rejected at connect time by the production dial guard.
func TestCIMDRebindingToMetadataAddressIsBlockedAndLogged(t *testing.T) {
	guard := &net.Dialer{Timeout: time.Second, Control: cimdDialControl}
	transport := newCIMDTransport()
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return guard.DialContext(ctx, network, "169.254.169.254:443")
	}
	f := newOAuthTestFixtureWithTransport(t, transport)
	f.clientID = cimdTestClientID
	_, err := f.service.BeginAuthorization(t.Context(), f.authorizeInput(""))
	var authorizeErr *OAuthAuthorizeError
	require.ErrorAs(t, err, &authorizeErr)
	require.False(t, authorizeErr.Redirect)
	record := f.requireLog(oauthStageCIMD, "ssrf_blocked")
	require.Equal(t, cimdTestClientID, record["oauth_client_id"])
	require.Zero(t, f.store.cimdUps)

	// Each case below must find its own record, not the dial-time one above.
	f.logs.Reset()
	f.clientID = "https://169.254.169.254/latest/meta-data"
	_, err = f.service.BeginAuthorization(t.Context(), f.authorizeInput(""))
	require.ErrorAs(t, err, &authorizeErr)
	record = f.requireLog(oauthStageCIMD, "ssrf_blocked")
	require.NotEmpty(t, record["oauth_client_id_hash"])
	require.Nil(t, record["oauth_client_id"])

	f.logs.Reset()
	f.clientID = "https://client.example.test:8443/dense-mem/client.json"
	_, err = f.service.BeginAuthorization(t.Context(), f.authorizeInput(""))
	require.ErrorAs(t, err, &authorizeErr)
	record = f.requireLog(oauthStageCIMD, "invalid_client_id_url")
	require.NotEmpty(t, record["oauth_client_id_hash"])
}

func TestCIMDConcurrentResolutionSharesOneFetch(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	store := newFakeOAuthASStore()
	resolver := newCIMDResolver(cimdRoundTripper(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		<-release
		return cimdTestResponse(http.StatusOK, "application/json", cimdTestDocument(t, nil)), nil
	}), store, func() time.Time { return time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC) })
	results := make(chan error, 4)
	for i := 0; i < 4; i++ {
		go func() {
			_, err := resolver.resolve(context.Background(), cimdTestClientID)
			results <- err
		}()
	}
	require.Eventually(t, func() bool { return calls.Load() == 1 }, time.Second, 5*time.Millisecond)
	close(release)
	for i := 0; i < 4; i++ {
		require.NoError(t, <-results)
	}
	require.Equal(t, int32(1), calls.Load())
	require.Equal(t, 1, store.cimdUps)
}
