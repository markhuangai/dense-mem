package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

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
