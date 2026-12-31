//go:build integration

package migrationapp

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	"gorm.io/gorm"
)

const (
	migrationTestSetupTimeout     = 30 * time.Second
	migrationTestOperationTimeout = 5 * time.Minute
	migrationTestSafetyTimeout    = 30 * time.Second
	migrationTestLockProbeTimeout = time.Second
)

func TestRunUpTimeoutRollsBackBlockedMigrationAndReleasesLock(t *testing.T) {
	for _, timeout := range []time.Duration{0, migrationTestOperationTimeout} {
		t.Run(timeout.String(), func(t *testing.T) {
			db := openMigrationIntegrationDB(t)
			sqlDB, err := db.DB()
			require.NoError(t, err)

			useBlockedMigrationDirectory(t, db)

			blockerConn, err := sqlDB.Conn(context.Background())
			require.NoError(t, err)
			t.Cleanup(func() {
				_ = blockerConn.Close()
			})
			blockerTx, err := blockerConn.BeginTx(context.Background(), nil)
			require.NoError(t, err)
			t.Cleanup(func() {
				_ = blockerTx.Rollback()
			})
			_, err = blockerTx.Exec(`LOCK TABLE app_config IN ACCESS SHARE MODE`)
			require.NoError(t, err)

			before := v3History(t, db, storagepostgres.V3LocalHistoryVersion+1)
			err = runBlockedMigrationUntilDeadline(t, sqlDB, func(parent context.Context) error {
				return RunUp(parent, db, timeout, newRecordingLogger())
			})
			require.Error(t, err)
			require.Equal(t, before, v3History(t, db, storagepostgres.V3LocalHistoryVersion+1))
			require.True(t, errors.Is(err, context.DeadlineExceeded), "migration error = %v, want context deadline exceeded", err)
			require.False(t, migrationTimeoutProbeExists(t, sqlDB), "timed-out migration must roll back its probe row")

			require.NoError(t, blockerTx.Rollback())
			require.NoError(t, blockerConn.Close())
			require.NoError(t, RunUp(context.Background(), db, timeout, newRecordingLogger()))
			require.True(t, migrationTimeoutProbeExists(t, sqlDB), "retry must acquire the migration lock and apply the migration")
		})
	}
}

func TestRunDownTimeoutRollsBackBlockedMigration(t *testing.T) {
	db := openMigrationIntegrationDB(t)
	sqlDB, err := db.DB()
	require.NoError(t, err)

	useBlockedMigrationDirectory(t, db)
	require.NoError(t, RunUp(context.Background(), db, migrationTestSetupTimeout, newRecordingLogger()))
	require.True(t, migrationTimeoutProbeExists(t, sqlDB), "setup must apply the probe migration")

	blockerConn, err := sqlDB.Conn(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = blockerConn.Close()
	})
	blockerTx, err := blockerConn.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = blockerTx.Rollback()
	})
	_, err = blockerTx.Exec(`LOCK TABLE app_config IN ACCESS SHARE MODE`)
	require.NoError(t, err)

	before := v3History(t, db, storagepostgres.V3LocalHistoryVersion+1)
	err = runBlockedMigrationUntilDeadline(t, sqlDB, func(parent context.Context) error {
		return RunDown(parent, db, migrationTestOperationTimeout, newRecordingLogger())
	})
	require.Error(t, err)
	require.Equal(t, before, v3History(t, db, storagepostgres.V3LocalHistoryVersion+1))
	require.True(t, errors.Is(err, context.DeadlineExceeded), "migration error = %v, want context deadline exceeded", err)
	require.True(t, migrationTimeoutProbeExists(t, sqlDB), "timed-out rollback must restore its probe row")

	require.NoError(t, blockerTx.Rollback())
	require.NoError(t, blockerConn.Close())
	require.NoError(t, RunDown(context.Background(), db, migrationTestSetupTimeout, newRecordingLogger()))
	require.False(t, migrationTimeoutProbeExists(t, sqlDB), "retry must complete the rollback")
}

func openMigrationIntegrationDB(t testing.TB) *gorm.DB {
	db, _ := openMigrationProgressDB(t)
	return db
}

func openMigrationProgressDB(t testing.TB, extra ...testcontainers.ContainerCustomizer) (*gorm.DB, string) {
	t.Helper()
	db, dsn, _ := openMigrationContainer(t, extra...)
	return db, dsn
}

func openMigrationContainer(t testing.TB, extra ...testcontainers.ContainerCustomizer) (*gorm.DB, string, *tcpostgres.PostgresContainer) {
	t.Helper()
	ctx := context.Background()
	containerOptions := []testcontainers.ContainerCustomizer{
		tcpostgres.WithDatabase("testdb"),
		tcpostgres.WithUsername("testuser"),
		tcpostgres.WithPassword("testpass"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(30 * time.Second),
		),
	}
	if networkName := strings.TrimSpace(os.Getenv("DENSE_MEM_CI_PRECHECK_NETWORK")); networkName != "" {
		containerOptions = append(containerOptions, tcnetwork.WithNetworkName([]string{"postgres"}, networkName))
	}
	containerOptions = append(containerOptions, extra...)
	container, err := testfixture.Run(ctx, "pgvector/pgvector:0.8.2-pg18-trixie", containerOptions...)
	if err != nil {
		if os.Getenv("DENSE_MEM_REQUIRE_POSTGRES_TESTS") == "1" {
			t.Fatalf("Postgres is required for this test run: %v", err)
		}
		t.Skipf("Postgres not available: %v", err)
	}
	t.Cleanup(func() {
		_ = container.Terminate(context.Background())
	})

	dsn, err := migrationIntegrationDSN(ctx, container)
	require.NoError(t, err)
	db, err := storagepostgres.Open(ctx, migrationProgressTestConfig{dsn})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = sqlDB.Close()
	})
	return db, dsn, container
}

func migrationIntegrationDSN(ctx context.Context, container *tcpostgres.PostgresContainer) (string, error) {
	if strings.TrimSpace(os.Getenv("DENSE_MEM_CI_PRECHECK_NETWORK")) == "" {
		return container.ConnectionString(ctx, "sslmode=disable")
	}
	connectionURL := &url.URL{
		Scheme: "postgres",
		User:   url.UserPassword("testuser", "testpass"),
		Host:   "postgres:5432",
		Path:   "/testdb",
	}
	query := connectionURL.Query()
	query.Set("sslmode", "disable")
	connectionURL.RawQuery = query.Encode()
	return connectionURL.String(), nil
}

// Block after the first write of the next migration. The stock manifest
// and its catalog must be valid when V3 acquires the installer lock.
func useBlockedMigrationDirectory(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, RunUp(t.Context(), db, migrationTestSetupTimeout, newRecordingLogger()))
	appendNextMigration(t, `-- +goose Up
SET LOCAL app.tx_mode='system';
INSERT INTO app_config(key,value) VALUES ('fixture_next','applied');
LOCK TABLE app_config IN ACCESS EXCLUSIVE MODE;
-- +goose Down
SET LOCAL app.tx_mode='system';
DELETE FROM app_config WHERE key='fixture_next';
LOCK TABLE app_config IN ACCESS EXCLUSIVE MODE;
`)
}

func migrationTimeoutProbeExists(t *testing.T, db *sql.DB) bool {
	t.Helper()
	var exists bool
	require.NoError(t, db.QueryRow(`SELECT EXISTS(SELECT 1 FROM app_config WHERE key='fixture_next')`).Scan(&exists))
	return exists
}

func runBlockedMigrationUntilDeadline(t *testing.T, db *sql.DB, run func(context.Context) error) error {
	t.Helper()
	parent := newControlledDeadlineContext()
	t.Cleanup(parent.expire)

	result := make(chan error, 1)
	go func() {
		result <- run(parent)
	}()

	waitForBlockedMigrationLock(t, db)
	parent.expire()

	select {
	case err := <-result:
		return err
	case <-time.After(migrationTestSafetyTimeout):
		t.Fatal("migration did not stop after the test deadline expired")
		return nil
	}
}

func waitForBlockedMigrationLock(t *testing.T, db *sql.DB) {
	t.Helper()
	deadline := time.Now().Add(migrationTestSafetyTimeout)
	for {
		probeCtx, cancel := context.WithTimeout(context.Background(), migrationTestLockProbeTimeout)
		var waiting bool
		err := db.QueryRowContext(probeCtx, `
			SELECT EXISTS (
				SELECT 1
				FROM pg_locks AS lock
				JOIN pg_class AS relation ON relation.oid = lock.relation
				WHERE relation.relname = 'app_config'
					AND lock.mode = 'AccessExclusiveLock'
					AND NOT lock.granted
			)
		`).Scan(&waiting)
		cancel()
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			require.NoError(t, err)
		}
		if err == nil && waiting {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("migration did not reach the blocked exclusive lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type controlledDeadlineContext struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func newControlledDeadlineContext() *controlledDeadlineContext {
	return &controlledDeadlineContext{
		Context: context.Background(),
		done:    make(chan struct{}),
	}
}

func (ctx *controlledDeadlineContext) Deadline() (time.Time, bool) {
	return time.Time{}, false
}

func (ctx *controlledDeadlineContext) Done() <-chan struct{} {
	return ctx.done
}

func (ctx *controlledDeadlineContext) Err() error {
	select {
	case <-ctx.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (ctx *controlledDeadlineContext) expire() {
	ctx.once.Do(func() {
		close(ctx.done)
	})
}

type migrationProgressTestConfig struct{ dsn string }

func (c migrationProgressTestConfig) GetPostgresDSN() string { return c.dsn }
