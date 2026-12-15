package client

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/netguard"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"github.com/stretchr/testify/require"
)

type transferRoundTrip func(*http.Request) (*http.Response, error)

func (fn transferRoundTrip) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

type transferInterruptedBody struct{}

func (transferInterruptedBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (transferInterruptedBody) Close() error             { return nil }

func TestTeamTransferPeerResponseClassification(t *testing.T) {
	cases := []struct {
		name            string
		status          int
		body            io.ReadCloser
		media, encoding string
		transient       bool
		integrity       bool
	}{
		{"incomplete response", 200, transferInterruptedBody{}, "application/json", "", true, false},
		{"complete invalid JSON", 200, io.NopCloser(strings.NewReader(`{"data":`)), "application/json", "", false, true},
		{"gateway challenge", 200, io.NopCloser(strings.NewReader("<html>sign in</html>")), "text/html", "", false, true},
		{"redirect", 302, io.NopCloser(strings.NewReader("")), "application/json", "", false, false},
		{"compressed response", 200, io.NopCloser(strings.NewReader("")), "application/json", "gzip", false, true},
		{"rate limit", 429, io.NopCloser(strings.NewReader("")), "application/json", "", true, false},
		{"temporary source failure", 503, io.NopCloser(strings.NewReader("")), "application/json", "", true, false},
		{"authentication denial", 403, io.NopCloser(strings.NewReader("")), "application/json", "", false, false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			instance := &client{http: &http.Client{Transport: transferRoundTrip(func(request *http.Request) (*http.Response, error) {
				require.Equal(t, "POST", request.Method)
				require.Equal(t, "https://source.example.test/prefix/instance-transfer/v1", request.URL.String())
				require.Empty(t, request.Header.Get("Authorization"))
				require.Empty(t, request.Header.Get("Cookie"))
				return &http.Response{StatusCode: test.status, Header: http.Header{"Content-Type": []string{test.media}, "Content-Encoding": []string{test.encoding}, "Retry-After": []string{"120"}}, Body: test.body, Request: request}, nil
			})}}
			_, delay, err := instance.Exchange(context.Background(), "https://source.example.test/prefix", transfer.WireRequest{})
			require.Error(t, err)
			if test.integrity {
				require.ErrorIs(t, err, transfer.ErrIntegrity)
				return
			}
			var peer *transfer.PeerFailure
			require.ErrorAs(t, err, &peer)
			require.Equal(t, test.transient, peer.Transient)
			if test.status != 200 {
				require.Equal(t, 120*time.Second, delay)
			}
		})
	}
}

func TestTeamTransferClientProductionPolicy(t *testing.T) {
	instance := New()
	require.Nil(t, instance.http.Jar)
	transport, ok := instance.http.Transport.(*http.Transport)
	require.True(t, ok)
	require.Nil(t, transport.Proxy)
	require.True(t, transport.DisableCompression)
	require.NotNil(t, transport.DialContext)
	require.ErrorIs(t, instance.http.CheckRedirect(nil, nil), http.ErrUseLastResponse)
	require.Greater(t, instance.http.Timeout, time.Duration(0))
	_, _, err := instance.Exchange(context.Background(), "http://source.example.test", transfer.WireRequest{})
	require.True(t, errors.Is(err, transfer.ErrInvalid))
}

func TestTeamTransferPeerUsesRemainingQuota(t *testing.T) {
	identity, err := transfer.GenerateIdentity()
	require.NoError(t, err)
	body, err := json.Marshal(struct {
		Data transfer.WireReply `json:"data"`
	}{transfer.WireReply{Source: identity.Public, Envelope: "encrypted-response"}})
	require.NoError(t, err)
	for _, remaining := range []int{2, 1, 0} {
		t.Run(strconv.Itoa(remaining), func(t *testing.T) {
			instance := &client{http: &http.Client{Transport: transferRoundTrip(func(request *http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{
					"Content-Type":          []string{"application/json"},
					"X-Ratelimit-Remaining": []string{strconv.Itoa(remaining)},
					"X-Ratelimit-Reset":     []string{strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)},
				}, Body: io.NopCloser(strings.NewReader(string(body))), Request: request}, nil
			})}}
			_, delay, err := instance.Exchange(t.Context(), "https://source.example.test", transfer.WireRequest{})
			require.NoError(t, err)
			if remaining > 0 {
				require.Zero(t, delay)
			} else {
				require.Greater(t, delay, 58*time.Second)
				require.LessOrEqual(t, delay, time.Minute)
			}
		})
	}
}

func TestTeamTransferPeerTransportRecovery(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	require.Equal(t, time.Minute, retryAfter(now.Add(time.Minute).Format(http.TimeFormat), now))
	require.Zero(t, retryAfter(now.Add(-time.Minute).Format(http.TimeFormat), now))
	for _, tc := range []struct {
		cause  error
		reason string
		retry  bool
	}{
		{&net.DNSError{IsTemporary: true}, "source_dns_failed", true},
		{io.EOF, "connection_failed", true},
		{netguard.ErrAddressBlocked, "source_address_blocked", false},
		{&tls.CertificateVerificationError{Err: errors.New("certificate rejected")}, "certificate_invalid", false},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			c := New()
			c.http.Transport = transferRoundTrip(func(*http.Request) (*http.Response, error) { return nil, tc.cause })
			_, _, err := c.Exchange(t.Context(), "https://source.example.test", transfer.WireRequest{})
			var failure *transfer.PeerFailure
			require.ErrorAs(t, err, &failure)
			require.Equal(t, tc.retry, failure.Transient)
			require.Equal(t, tc.reason, failure.Reason)
			require.ErrorIs(t, err, transfer.ErrPeerUnavailable)
			require.NotContains(t, err.Error(), "source.example.test")
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := New().Exchange(ctx, "https://source.example.test", transfer.WireRequest{})
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = New().Exchange(t.Context(), "https://source.example.test", transfer.WireRequest{Envelope: strings.Repeat("x", transfer.MaxWireBytes)})
	require.ErrorIs(t, err, transfer.ErrInvalid)
}
