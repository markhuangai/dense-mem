//go:build integration

package serverapp

import (
	"context"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"
)

func TestServerLifecycleControlPortalRecovery(t *testing.T) {
	withLifecyclePostgres(t, func(t *testing.T) {
		configureLifecycleEnvironment(t, "127.0.0.1:0")
		occupied, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer occupied.Close()
		addr := occupied.Addr().String()
		t.Setenv("CONTROL_HTTP_ADDR", addr)
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		probe := newLifecycleProbeWorker()
		defer probe.release()
		observe := func(l *runtimeLifecycle, _ *echo.Echo, address string) error {
			probe.addresses <- address
			l.start(probe.Name(), probe.Run)
			return nil
		}
		err = runFromEnvironment(ctx, observe)
		require.ErrorContains(t, err, "bind control portal listener")
		require.Empty(t, probe.addresses)
		require.Zero(t, probe.starts.Load())
		require.NoError(t, occupied.Close())
		stopped := make(chan error, 1)
		go func() { stopped <- runFromEnvironment(ctx, observe) }()
		select {
		case <-probe.started:
		case err := <-stopped:
			t.Fatalf("second startup stopped early: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		stop := func() {
			cancel()
			probe.release()
			select {
			case err := <-stopped:
				require.NoError(t, err)
			case <-time.After(time.Minute):
				t.Fatal("shutdown did not finish")
			}
		}
		shutdown := sync.OnceFunc(stop)
		defer shutdown()
		public := <-probe.addresses
		require.NotEqual(t, addr, public)
		client := http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		for _, endpoint := range []struct {
			url    string
			status int
		}{
			{public + "/health", http.StatusOK},
			{addr + "/control/api/session", http.StatusUnauthorized},
		} {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+endpoint.url, nil)
			require.NoError(t, err)
			resp, err := client.Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, endpoint.status, resp.StatusCode, endpoint.url)
		}
		shutdown()
		require.EqualValues(t, 1, probe.starts.Load())
		for _, listener := range []string{public, addr} {
			released, err := net.Listen("tcp", listener)
			require.NoError(t, err)
			require.NoError(t, released.Close())
		}
	})
}
