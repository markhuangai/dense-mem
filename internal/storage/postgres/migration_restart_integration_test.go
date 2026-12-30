//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"
)

// The migrator works directly with database/sql, including statements outside
// transactions. Use the fixture's actual pgx connection settings and let the
// database abort one statement per restart. Leave Goose's journal and lock
// implementation alone so its normal recovery protocol applies.
type migrationConnector struct {
	driver.Connector
	mu          sync.Mutex
	seen        map[uintptr]bool
	interrupted string
}
type migrationConn struct {
	*stdlib.Conn
	faults *migrationConnector
}

func (c *migrationConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &migrationConn{conn.(*stdlib.Conn), c}, nil
}
func (c *migrationConnector) interrupt() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.interrupted != "" {
		return false
	}
	var pcs [32]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs[:])])
	for {
		frame, more := frames.Next()
		if strings.HasPrefix(frame.Function, "github.com/pressly/goose/") {
			return false
		}
		if strings.HasPrefix(frame.Function, "github.com/markhuangai/dense-mem/internal/storage/postgres.") {
			file := filepath.Base(frame.File)
			if strings.HasSuffix(file, "_test.go") || c.seen[frame.PC] {
				return false
			}
			c.seen[frame.PC] = true
			c.interrupted = frame.Function
			return true
		}
		if !more {
			return false
		}
	}
}
func (c *migrationConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if c.faults.interrupt() {
		q, args = "DO $$ BEGIN RAISE query_canceled; END $$", nil
	}
	return c.Conn.ExecContext(ctx, q, args)
}
func (c *migrationConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if c.faults.interrupt() {
		q, args = "DO $$ BEGIN RAISE query_canceled; END $$", nil
	}
	return c.Conn.QueryContext(ctx, q, args)
}

func TestMigrationRestartPreservesHistory(t *testing.T) {
	ctx := t.Context()
	initial, cleanup := openMigrationSQLDB(t, ctx)
	defer cleanup()
	conn, err := initial.Conn(ctx)
	require.NoError(t, err)
	var cfg *pgx.ConnConfig
	require.NoError(t, conn.Raw(func(c any) error { cfg = c.(*stdlib.Conn).Conn().Config(); return nil }))
	require.NoError(t, conn.Close())
	faults := &migrationConnector{Connector: stdlib.GetConnector(*cfg), seen: make(map[uintptr]bool)}
	resume := func(op func(*sql.DB) error) {
		t.Helper()
		start := len(faults.seen)
		for range 256 {
			faults.interrupted = ""
			db := sql.OpenDB(faults)
			err := op(db)
			require.NoError(t, db.Close())
			if faults.interrupted == "" {
				require.NoError(t, err)
				require.Greater(t, len(faults.seen), start, "no migration statement was interrupted")
				return
			}
			require.Error(t, err, "ignored statement failure in %s", faults.interrupted)
		}
		t.Fatal("migration did not converge after restarts")
	}
	resume(func(db *sql.DB) error {
		return NewLegacyMigratorWithDB(db).RunUpTo(ctx, OperationLogPartitionVersion-1)
	})
	_, err = initial.ExecContext(ctx, "INSERT INTO operation_logs (severity,severity_rank,message) VALUES ('INFO',20,'retained during restart')")
	require.NoError(t, err)
	resume(func(db *sql.DB) error { return NewLegacyMigratorWithDB(db).RunUp(ctx) })
	resume(func(db *sql.DB) error { return ValidateLegacyStartupMigrationState(ctx, db, LegacyMigrationsDir()) })
	var count int
	require.NoError(t, initial.QueryRowContext(ctx, "SELECT count(*) FROM operation_logs WHERE message='retained during restart'").Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, ValidateLegacyStartupMigrationState(ctx, initial, LegacyMigrationsDir()))

	// Interrupt the common entry at each statement, including replacement
	// of the assessment trigger and publication of the authority marker.
	var before, after string
	history := `SELECT jsonb_agg(to_jsonb(v) ORDER BY id)::text FROM goose_db_version v WHERE version_id<$1`
	require.NoError(t, initial.QueryRowContext(ctx, history, V3EntryVersion).Scan(&before))
	resume(func(db *sql.DB) error { return NewMigratorWithDB(db).RunUp(ctx) })
	require.NoError(t, ValidateStartupMigrationState(ctx, initial, MigrationsDir()))
	require.NoError(t, initial.QueryRowContext(ctx, history, V3EntryVersion).Scan(&after))
	require.Equal(t, before, after)
	require.NoError(t, initial.QueryRowContext(ctx, "SELECT count(*) FROM goose_db_version WHERE version_id=$1 AND is_applied", V3EntryVersion).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, initial.QueryRowContext(ctx, "SELECT count(*) FROM goose_db_version WHERE version_id=$1 AND is_applied", V3IntegrityVersion).Scan(&count))
	require.Equal(t, 1, count)

	require.NoError(t, initial.QueryRowContext(ctx, "SELECT count(*) FROM goose_db_version WHERE version_id=$1 AND is_applied", V3OAuthRetirementVersion).Scan(&count))
	require.Equal(t, 1, count)
	require.NoError(t, initial.QueryRowContext(ctx, "SELECT count(*) FROM goose_db_version WHERE version_id=$1 AND is_applied", V3RecallRetirementVersion).Scan(&count))
	require.Equal(t, 1, count)

	require.NoError(t, initial.QueryRowContext(ctx, "SELECT count(*) FROM goose_db_version WHERE version_id=$1 AND is_applied", V3AuditRetentionVersion).Scan(&count))
	require.Equal(t, 1, count)

	// A failed maintenance command must leave ordinary startup usable.
	// Only the separately approved retry can retire the control tables.
	m := NewMigratorWithDB(initial)
	require.ErrorContains(t, m.RunMigrationControlRetirement(ctx), "latest migration run lacks approved detached-release retirement preflight")
	require.NoError(t, m.RunUp(ctx))
	seedMigrationControlRetirementFixture(t, ctx, initial)
	resume(func(db *sql.DB) error { return NewMigratorWithDB(db).RunMigrationControlRetirement(ctx) })
	require.NoError(t, ValidateStartupMigrationState(ctx, initial, MigrationsDir()))
	require.NoError(t, initial.QueryRowContext(ctx, "SELECT count(*) FROM goose_db_version WHERE version_id=$1 AND is_applied", V3RetirementVersion).Scan(&count))
	require.Equal(t, 1, count)
}
