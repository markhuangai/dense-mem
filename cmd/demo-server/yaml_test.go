package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/stretchr/testify/require"
)

func TestYAMLDemoStartupRequiresRedisInsteadOfControlToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`version: 2
postgres: {dsn: "postgres://localhost/data"}
control: {portal_token: ""}
redis: {addr: ""}
ai:
  embedding: {api_url: "http://127.0.0.1:1/v1", api_key: synthetic, model: test, dimensions: 1536}
  verifier: {model: test}
`), 0600))
	t.Setenv("DENSE_MEM_CONFIG_FILE", path)
	cfg, err := config.Load()
	require.NoError(t, err)
	require.ErrorContains(t, validateDemoStartupConfig(&cfg), "REDIS_ADDR")
	cfg.RedisAddr = "localhost:6379"
	require.NoError(t, validateDemoStartupConfig(&cfg))
	require.ErrorContains(t, cfg.ValidateServerStartup(), "CONTROL_PORTAL_TOKEN")
}
