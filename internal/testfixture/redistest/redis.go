//go:build integration

// Package redistest configures integration-only Redis clients.
package redistest

import (
	"context"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

type Config struct {
	addr, password string
	db             int
	tls            bool
}

func (c Config) GetRedisAddr() string     { return c.addr }
func (c Config) GetRedisPassword() string { return c.password }
func (c Config) GetRedisDB() int          { return c.db }
func (c Config) GetRedisTLSEnabled() bool { return c.tls }

// Contract allows an explicitly configured endpoint for existing contract tests only.
func Contract(t *testing.T) Config {
	t.Helper()
	addr := strings.TrimSpace(os.Getenv("REDIS_ADDR"))
	if addr == "" {
		return Disposable(t)
	}
	cfg := Config{addr: addr, password: os.Getenv("REDIS_PASSWORD")}
	var err error
	if v := strings.TrimSpace(os.Getenv("REDIS_DB")); v != "" {
		cfg.db, err = strconv.Atoi(v)
		require.NoError(t, err)
	}
	if v := strings.TrimSpace(os.Getenv("REDIS_TLS_ENABLED")); v != "" {
		cfg.tls, err = strconv.ParseBool(v)
		require.NoError(t, err)
	}
	if cfg.password != "" && !cfg.tls && !Loopback(addr) {
		t.Fatal("REDIS_PASSWORD requires REDIS_TLS_ENABLED=true for external REDIS_ADDR")
	}
	return cfg
}

func Loopback(addr string) bool {
	host := strings.TrimSpace(addr)
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		host = parsedHost
	} else {
		host = strings.Trim(host, "[]")
	}
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "localhost":
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func terminate(t *testing.T, c testcontainers.Container) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	require.NoError(t, c.Terminate(ctx, testcontainers.StopTimeout(5*time.Second)))
}

// Disposable never reads REDIS_ADDR or credentials, even for local runs.
func Disposable(t *testing.T) Config {
	t.Helper()
	if os.Getenv("DENSE_MEM_REPOSITORY_TESTCONTAINERS") != "1" {
		if os.Getenv("DENSE_MEM_E2E_DB_RUNNER") == "1" || os.Getenv("DENSE_MEM_REQUIRE_POSTGRES_TESTS") == "1" {
			t.Fatal("required Redis precheck needs disposable Testcontainers")
		}
		t.Skip("set DENSE_MEM_REPOSITORY_TESTCONTAINERS=1 for disposable Redis")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	netName := strings.TrimSpace(os.Getenv("DENSE_MEM_CI_PRECHECK_NETWORK"))
	alias := "redis-" + uuid.NewString()
	opts := []testcontainers.ContainerCustomizer{testcontainers.WithLabels(testfixture.PrecheckLabels())}
	if netName != "" {
		opts = append(opts, network.WithNetworkName([]string{alias}, netName),
			testcontainers.WithWaitStrategy(wait.ForLog("Ready to accept connections").WithStartupTimeout(30*time.Second)))
	} else {
		opts = append(opts, testcontainers.WithExposedPorts("6379/tcp"),
			testcontainers.WithWaitStrategy(wait.ForListeningPort("6379/tcp").WithStartupTimeout(30*time.Second)))
	}
	for attempt := 1; ; attempt++ {
		c, err := testcontainers.Run(ctx, "redis:7-alpine", opts...)
		if err != nil {
			if c != nil {
				terminate(t, c)
			}
			if attempt >= 4 || ctx.Err() != nil || !testfixture.PublishedPortCollision(err) {
				t.Fatalf("start Redis attempt %d: %v", attempt, err)
			}
			t.Logf("redis_fixture_port_retry attempt=%d", attempt)
			time.Sleep(time.Duration(attempt) * 250 * time.Millisecond)
			continue
		}
		t.Cleanup(func() { terminate(t, c) })
		t.Logf("redis_fixture_ready attempt=%d container_id=%s alias=%s", attempt, c.GetContainerID(), alias)
		if netName != "" {
			return Config{addr: alias + ":6379"}
		}
		host, err := c.Host(ctx)
		require.NoError(t, err)
		port, err := c.MappedPort(ctx, "6379/tcp")
		require.NoError(t, err)
		return Config{addr: net.JoinHostPort(host, port.Port())}
	}
}
