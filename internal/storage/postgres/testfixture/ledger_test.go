package testfixture

import (
	"context"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
)

func TestLedgerExternalDatabaseRequiresExplicitOptIn(t *testing.T) {
	const unreachable = "postgres://127.0.0.1:1/unreachable?sslmode=disable"
	t.Setenv("DENSE_MEM_REPOSITORY_TESTCONTAINERS", "1")
	t.Setenv("DENSE_MEM_ALLOW_DESTRUCTIVE_POSTGRES_TESTS", "")
	t.Run("refused before opening a connection", func(t *testing.T) {
		LedgerDSN(t, unreachable)
		t.Fatal("unguarded external database selected")
	})
	t.Setenv("DENSE_MEM_ALLOW_DESTRUCTIVE_POSTGRES_TESTS", "1")
	selected, cleanup := LedgerDSN(t, unreachable)
	defer cleanup()
	require.Equal(t, unreachable, selected)
	restricted, err := url.Parse(LedgerAppDSN(t, selected, "restricted", "synthetic"))
	require.NoError(t, err)
	require.Equal(t, "restricted", restricted.User.Username())
	restricted.User = nil
	require.Equal(t, unreachable, restricted.String())
}

func TestLedgerPrecheckNetworkAndOwnership(t *testing.T) {
	for _, key := range []string{"CONTRACT", "REPOSITORY", "RUN_ID", "RUN_ATTEMPT", "IMAGE_DIGEST"} {
		t.Setenv("DENSE_MEM_CI_PRECHECK_"+key, key)
	}
	t.Setenv("DENSE_MEM_CI_PRECHECK_PROJECT", "")
	require.Empty(t, precheckContainerLabels())
	t.Setenv("DENSE_MEM_CI_PRECHECK_PROJECT", "fixture-project")
	t.Setenv("DENSE_MEM_CI_PRECHECK_NETWORK", "fixture-net")
	var req testcontainers.GenericContainerRequest
	for _, opt := range append(precheckContainerLabels(), precheckNetworkOptions("postgres-1")...) {
		require.NoError(t, opt.Customize(&req))
	}
	require.Equal(t, "fixture-project", req.Labels["com.docker.compose.project"])
	require.Equal(t, "RUN_ID", req.Labels["io.dense-mem.ci.run-id"])
	require.Equal(t, "precheck", req.Labels["io.dense-mem.ci.phase"])
	require.Equal(t, []string{"postgres-1"}, req.NetworkAliases["fixture-net"])
	_, err := postgresContainerDSN(context.Background(), nil, "")
	require.Error(t, err)
	raw, err := postgresContainerDSN(context.Background(), nil, "postgres-1")
	require.NoError(t, err)
	connection, err := url.Parse(raw)
	require.NoError(t, err)
	require.Equal(t, "postgres-1:5432", connection.Host)
	require.Equal(t, "/testdb", connection.Path)
	require.Equal(t, "disable", connection.Query().Get("sslmode"))
}
