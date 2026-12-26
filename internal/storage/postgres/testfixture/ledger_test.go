package testfixture

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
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
	require.Empty(t, PrecheckLabels())
	t.Setenv("DENSE_MEM_CI_PRECHECK_PROJECT", "fixture-project")
	t.Setenv("DENSE_MEM_CI_PRECHECK_NETWORK", "fixture-net")
	var req testcontainers.GenericContainerRequest
	require.NoError(t, testcontainers.WithLabels(PrecheckLabels()).Customize(&req))
	for _, opt := range precheckNetworkOptions("postgres-1") {
		require.NoError(t, opt.Customize(&req))
	}
	require.Equal(t, "fixture-project", req.Labels["com.docker.compose.project"])
	require.Equal(t, "RUN_ID", req.Labels["io.dense-mem.ci.run-id"])
	require.Equal(t, "precheck", req.Labels["io.dense-mem.ci.phase"])
	require.Equal(t, "IMAGE_DIGEST", req.Labels["io.dense-mem.ci.image-digest"])
	require.Equal(t, "CONTRACT", req.Labels["io.dense-mem.ci.contract"])
	require.Equal(t, "REPOSITORY", req.Labels["io.dense-mem.ci.repository"])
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

// Capture only the fatal message. The real testing.T still runs all cleanup.
type ledgerFailure struct{ testing.TB }

func (ledgerFailure) Fatal(args ...any)                 { panic(fmt.Sprint(args...)) }
func (ledgerFailure) Fatalf(format string, args ...any) { panic(fmt.Sprintf(format, args...)) }

func TestLedgerStartupDoesNotPrintRawError(t *testing.T) {
	t.Setenv("DENSE_MEM_REPOSITORY_TESTCONTAINERS", "1")
	t.Setenv("LOG_LEVEL", "synthetic-invalid-level")
	defer func() {
		message, ok := recover().(string)
		require.True(t, ok)
		require.Contains(t, message, "start ledger fixture postgres-")
		require.Contains(t, message, "LOG_LEVEL")
		require.NotContains(t, message, "synthetic-invalid-level")
	}()
	LedgerDSN(ledgerFailure{t}, "")
}

func TestLedgerRoleCheckFailureRunsPackageCleanup(t *testing.T) {
	cleaned := 0
	t.Run("closed application pool", func(t *testing.T) {
		pool, err := sql.Open("pgx", "postgres://127.0.0.1:1/unreachable")
		require.NoError(t, err)
		require.NoError(t, pool.Close())
		app, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: pool}), &gorm.Config{DisableAutomaticPing: true})
		require.NoError(t, err)
		require.PanicsWithValue(t, "inspect ledger application role failed", func() {
			VerifyLedgerFixture(ledgerFailure{t}, app, "restricted", func() { cleaned++ })
		})
	})
	require.Equal(t, 1, cleaned)
}
