package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/cmd/internal/serverapp"
)

func TestHealthcheckAddress(t *testing.T) {
	for _, address := range []string{"", " \t\n\u0085\u00a0\u1680\u2000\u200a\u2028\u2029\u202f\u205f\u3000", ":8080 ", "\u2003:8080\u3000"} {
		t.Run(address, func(t *testing.T) {
			t.Setenv("HTTP_ADDR", address)
			url, err := healthcheckURL(serverapp.PublicHTTPAddress())
			require.NoError(t, err)
			require.Equal(t, "http://127.0.0.1:8080/health", url)
		})
	}
	url, err := healthcheckURL("operator.example:018081")
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:18081/health", url)
}

func TestHealthcheckExecutable(t *testing.T) {
	dockerfile, err := os.ReadFile("../../Dockerfile.demo")
	require.NoError(t, err)
	directive := regexp.MustCompile(`(?m)^HEALTHCHECK ([^\n]+)\n[ \t]+CMD (\[[^\n]+\])$`).FindSubmatch(dockerfile)
	require.Len(t, directive, 3)
	require.Equal(t, "--interval=30s --timeout=5s --start-period=30m --retries=3 \\", string(directive[1]))
	var argv []string
	require.NoError(t, json.Unmarshal(directive[2], &argv))
	require.Equal(t, []string{"/app/demo-server", "healthcheck"}, argv)
	binary := filepath.Join(t.TempDir(), filepath.Base(argv[0]))
	buildCtx, cancelBuild := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancelBuild()
	output, err := exec.CommandContext(buildCtx, "go", "build", "-o", binary, ".").CombinedOutput()
	require.NoError(t, err, "%s", output)

	var requests atomic.Int32
	var status atomic.Int32
	var delay atomic.Int64
	var stalled atomic.Bool
	status.Store(http.StatusOK)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.IsAbs() {
			t.Error("healthcheck used an outbound proxy")
		}
		if r.URL.Path != "/health" {
			t.Errorf("unexpected healthcheck path: %s", r.URL.Path)
		}
		if stalled.Load() {
			<-r.Context().Done()
			return
		}
		if wait := time.Duration(delay.Load()); wait > 0 {
			timer := time.NewTimer(wait)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Location", "/redirected")
		w.WriteHeader(int(status.Load()))
	}))
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err)
	probe := func(address string, succeeds bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, binary, argv[1:]...)
		command.Env = []string{"HTTP_ADDR=" + address, "HTTP_PROXY=" + server.URL, "http_proxy=" + server.URL}
		output, err := command.CombinedOutput()
		require.NoError(t, ctx.Err(), "healthcheck must exit before its deadline")
		if succeeds {
			require.NoError(t, err, "%s", output)
			require.Empty(t, output)
			return
		}
		var exitError *exec.ExitError
		require.ErrorAs(t, err, &exitError)
		require.Equal(t, 1, exitError.ExitCode())
		require.LessOrEqual(t, len(output), 512)
		require.Contains(t, string(output), "healthcheck")
		_, diagnostic, _ := strings.Cut(string(output), "healthcheck")
		require.NotContains(t, diagnostic, address)
	}
	for _, address := range []string{":" + port, "operator.example:" + port, " \t\n0.0.0.0:" + port + "\r\n", "\u00a0\u2003:" + port + "\u202f\u3000"} {
		probe(address, true)
	}
	require.EqualValues(t, 4, requests.Load())
	for _, invalid := range []string{":service" + port + "-alt", ":" + port + "\u200b", ":" + port + "\x01", ":" + port[:1] + " " + port[1:], "8080", ":", ":0", ":65536", ":-1", ":+8080"} {
		probe(invalid, false)
	}
	require.EqualValues(t, 4, requests.Load(), "invalid addresses must not issue requests")
	for _, failure := range []int{http.StatusServiceUnavailable, http.StatusFound} {
		status.Store(int32(failure))
		probe(":"+port, false)
	}
	require.EqualValues(t, 6, requests.Load(), "redirects must not be followed")
	status.Store(http.StatusOK)
	delay.Store(int64(4 * time.Second))
	probe(":"+port, true)
	delay.Store(0)
	stalled.Store(true)
	started := time.Now()
	probe(":"+port, false)
	require.GreaterOrEqual(t, time.Since(started), 5*time.Second, "a stalled response must use the full client timeout")
	require.EqualValues(t, 8, requests.Load())
	server.Close()
	probe(":"+port, false)
}

func TestHealthcheckRejectsMalformedHostPort(t *testing.T) {
	for _, address := range []string{"[::1", "host:80:80", ":８０８０", ":80\ufffd80", ":80\xff80", ":80\x0080"} {
		_, err := healthcheckURL(address)
		require.Error(t, err)
		require.NotContains(t, err.Error(), address)
	}
}
