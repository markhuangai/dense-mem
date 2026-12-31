//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

// getTestDSN returns the DSN to use for testing.
// It checks DATABASE_URL environment variable first, then tries to start a test container.
func getTestDSN(t *testing.T, ctx context.Context) (string, func(), error) {
	t.Helper()
	// First, try DATABASE_URL environment variable
	if dsn := os.Getenv("DATABASE_URL"); dsn != "" {
		return dsn, func() {}, nil
	}

	// Try to start a test container
	container, err := testfixture.Run(ctx, "pgvector/pgvector:0.8.2-pg18-trixie", postgresTestContainerOptions()...)
	if err != nil {
		return "", nil, fmt.Errorf("failed to start postgres container: %w", err)
	}

	cleanup := func() {
		// testing cancels t.Context before running registered cleanup.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := container.Terminate(cleanupCtx); err != nil {
			t.Errorf("terminate Postgres test container %s: %v", container.GetContainerID(), err)
		}
	}
	connStr, err := postgresTestContainerDSN(ctx, container)
	if err != nil {
		cleanup()
		return "", nil, err
	}

	return connStr, cleanup, nil
}

func postgresTestContainerOptions() []testcontainers.ContainerCustomizer {
	options := []testcontainers.ContainerCustomizer{
		postgres.WithDatabase("testdb"),
		postgres.WithUsername("testuser"),
		postgres.WithPassword("testpass"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(30 * time.Second),
		),
	}
	if networkName := strings.TrimSpace(os.Getenv("DENSE_MEM_CI_PRECHECK_NETWORK")); networkName != "" {
		options = append(options, tcnetwork.WithNetworkName([]string{"postgres"}, networkName))
	}
	return options
}

func postgresTestContainerDSN(ctx context.Context, container *postgres.PostgresContainer) (string, error) {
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

// skipIfNoPostgres skips the test if postgres is not available.
func skipIfNoPostgres(t *testing.T, ctx context.Context) (string, func()) {
	t.Helper()
	dsn, cleanup, err := getTestDSN(t, ctx)
	checkPostgresStartup(t, err)
	return dsn, cleanup
}

func checkPostgresStartup(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		if os.Getenv("DENSE_MEM_REQUIRE_POSTGRES_TESTS") == "1" {
			t.Fatalf("Postgres is required for this test run: %v", err)
		}
		t.Skipf("Postgres not available: %v", err)
	}
}

// TestOpenSuccess verifies successful connection and ping.
func TestOpenSuccess(t *testing.T) {
	ctx := context.Background()

	dsn, cleanup := skipIfNoPostgres(t, ctx)
	defer cleanup()

	cfg := &testConfig{dsn: dsn}

	db, err := Open(ctx, cfg)
	require.NoError(t, err, "Open should succeed with valid postgres")
	require.NotNil(t, db, "Open should return a non-nil db")

	// Verify we can get the underlying sql.DB and check pool settings
	sqlDB, err := db.DB()
	require.NoError(t, err, "should be able to get underlying sql.DB")

	// Verify pool configuration
	stats := sqlDB.Stats()
	assert.LessOrEqual(t, stats.MaxOpenConnections, 25, "max open connections should be 25")

	// Clean up
	err = sqlDB.Close()
	assert.NoError(t, err, "Close should not error")
}

// TestOpenFailsOnUnreachable verifies error returned (not panic) when Postgres is unreachable.
// TestOpenFailsOnEmptyDSN verifies error when DSN is empty.
// TestMigratorRunUp verifies migrations apply and schema changes are present.
func TestMigratorRunUp(t *testing.T) {
	ctx := context.Background()

	sqlDB, dsn, cleanup := openMigrationTarget(t, ctx)
	defer cleanup()

	require.NoError(t, RunV2SQLFixture(ctx, sqlDB, dsn, "checkpoint"))
	require.NoError(t, ValidateLegacyStartupMigrationState(ctx, sqlDB, LegacyMigrationsDir()))
	m := NewMigratorWithDB(sqlDB)
	err := m.RunUp(ctx)
	assert.NoError(t, err, "RunUp should succeed")
	err = m.RunUp(ctx)
	assert.NoError(t, err, "repeat RunUp should be idempotent")
	assert.True(t, tableExists(t, ctx, sqlDB, "v2_migration_runs"), "startup must retain the maintenance control tables")
	var retirementApplied bool
	require.NoError(t, sqlDB.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM goose_db_version
			WHERE version_id IN (20260917010001, 20261226010000) AND is_applied
		)
	`).Scan(&retirementApplied))
	assert.False(t, retirementApplied, "destructive retirement must require its explicit maintenance runner")
	require.NoError(t, ValidateStartupMigrationState(ctx, sqlDB, MigrationsDir()))
	assertEvidenceOnlyCatalog(t, ctx, sqlDB)
	assert.False(t, indexExists(t, ctx, sqlDB, "idx_credentials_owner_team_active_unique"), "SSO credential ownership must not remain singleton")
}

func testV3Origins(t *testing.T, check func(*testing.T, *sql.DB)) {
	t.Helper()
	for _, origin := range []string{"fresh", "checkpoint"} {
		t.Run(origin, func(t *testing.T) {
			container, dsn, err := testfixture.StartDedicated(t.Context())
			if container != nil {
				t.Cleanup(func() { require.NoError(t, container.Terminate(context.Background())) })
			}
			checkPostgresStartup(t, err)
			db, restrictedDSN := restrictedMigrationDB(t, t.Context(), dsn)
			if origin == "checkpoint" {
				require.NoError(t, RunV2SQLFixture(t.Context(), db, restrictedDSN, "checkpoint"))
			}
			require.NoError(t, NewMigratorWithDB(db).RunUp(t.Context()))
			check(t, db)
		})
	}
}

func TestSearchStorageMigrationAllowsIndexGenerationLifecycleOnly(t *testing.T) {
	testV3Origins(t, checkIndexGenerationLifecycle)
}

func checkIndexGenerationLifecycle(t *testing.T, sqlDB *sql.DB) {
	ctx := t.Context()
	contractID := uuid.NewString()
	generationID := uuid.NewString()
	tx, err := sqlDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `SELECT set_config('app.tx_mode', 'migration', true)`)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO embedding_contracts (
		    embedding_contract_id, contract_key, version, provider, model,
		    dimensions, distance_metric, vector_normalization,
		    document_format_version, query_format_version, lifecycle_state
		) VALUES ($1::uuid, 'test-search-lifecycle', 1, 'test', 'test-model', 3, 'cosine', 'provider', 1, 1, 'active')
	`, contractID)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO search_index_generations (
		    search_index_generation_id, generation, embedding_contract_id,
		    embedding_dimensions, ann_strategy, activation_state
		) VALUES ($1::uuid, 1, $2::uuid, 3, 'exact', 'building')
	`, generationID, contractID)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `
		UPDATE search_index_generations
		SET activation_state = 'active',
		    activated_at = now()
		WHERE search_index_generation_id = $1::uuid
	`, generationID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	tx, err = sqlDB.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `SELECT set_config('app.tx_mode', 'migration', true)`)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `
		UPDATE search_index_generations
		SET metadata = '{"changed": true}'::jsonb
		WHERE search_index_generation_id = $1::uuid
	`, generationID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "immutable fields cannot be changed")
	require.NoError(t, tx.Rollback())

	insertCursor := func(kind any) error {
		return execPostgresTxMode(ctx, sqlDB, "system", func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO search_reconciliation_runs (
				embedding_contract_id, embedding_dimensions, local_run_date, status,
				selection_cursor_observed_at, selection_cursor_team_id,
				selection_cursor_source_kind, selection_cursor_source_id
			) VALUES ($1, 3, CURRENT_DATE, 'running', now(), gen_random_uuid(), $2, gen_random_uuid())`, contractID, kind)
			return err
		})
	}
	var pgErr *pgconn.PgError
	require.ErrorAs(t, insertCursor(nil), &pgErr)
	require.Equal(t, "23514", pgErr.Code)
	require.Equal(t, "embedding_reconciliation_runs_selection_cursor_shape_check", pgErr.ConstraintName)
	require.NoError(t, insertCursor("evidence"))
}

func TestSemanticLedgerMigrationUpgradesPopulated1703(t *testing.T) {
	ctx := context.Background()
	sqlDB, dsn, cleanup := openMigrationTarget(t, ctx)
	defer cleanup()

	require.NoError(t, RunV2SQLFixture(ctx, sqlDB, dsn, "ledger"))
	teamID, profileID := insertMigrationTeamProfile(t, ctx, sqlDB)
	insertMigrationAuthorityFixture(t, ctx, sqlDB, teamID, profileID, "primary")
	// Main's post-cutover guard requires a compatible marker for populated databases.
	require.NoError(t, RunV2SQLFixture(ctx, sqlDB, dsn, "ledger-marker"))
	require.NoError(t, execPostgresTxMode(ctx, sqlDB, "system", func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO v2_compatibility_markers (marker_kind, version, status, corpus_hash, gate_report_hash, metadata) VALUES ('v2_cutover', 'dense-mem.v2.1.cutover.v1', 'compatible', 'sha256:corpus', 'sha256:gates', '{}'::jsonb)`)
		return err
	}))

	require.NoError(t, RunV2SQLFixture(ctx, sqlDB, dsn, "checkpoint"))
	require.NoError(t, NewMigratorWithDB(sqlDB).RunUp(ctx))

	require.NoError(t, execPostgresTxMode(ctx, sqlDB, "system", func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO evidence_sources (team_id, owner_profile_id, source_key, source_kind, authority)
			VALUES ($1::uuid, $2::uuid, 'doc://post-1704-inferred', 'document', 'inferred')
		`, teamID, profileID)
		return err
	}))
}

// TestMigratorStatus verifies status command works.
func TestMigratorStatus(t *testing.T) {
	ctx := context.Background()

	sqlDB, cleanup := openMigrationSQLDB(t, ctx)
	defer cleanup()

	require.NoError(t, NewMigratorWithDB(sqlDB).Status(ctx))
	require.False(t, tableExists(t, ctx, sqlDB, "goose_db_version"))
}

// TestOpenWithClient verifies the DB wrapper implements PostgresClient interface.
func TestOpenWithClient(t *testing.T) {
	ctx := context.Background()

	dsn, cleanup := skipIfNoPostgres(t, ctx)
	defer cleanup()

	cfg := &testConfig{dsn: dsn}

	client, err := OpenWithClient(ctx, cfg)
	require.NoError(t, err, "OpenWithClient should succeed")
	require.NotNil(t, client, "OpenWithClient should return a non-nil client")

	// Verify interface implementation
	var _ PostgresClient = client

	// Verify Ping works
	err = client.Ping(ctx)
	assert.NoError(t, err, "Ping should succeed")

	// Verify GetDB works
	db := client.GetDB()
	assert.NotNil(t, db, "GetDB should return non-nil db")

	// Verify Close works
	err = client.Close()
	assert.NoError(t, err, "Close should not error")
}

func TestOpenOperationLogClientUsesDedicatedTwoConnectionPool(t *testing.T) {
	ctx := context.Background()
	dsn, cleanup := skipIfNoPostgres(t, ctx)
	defer cleanup()
	client, err := OpenOperationLogClient(ctx, &testConfig{dsn: dsn}, nil)
	require.NoError(t, err)
	require.NotNil(t, client)
	sqlDB, err := client.GetDB().DB()
	require.NoError(t, err)
	stats := sqlDB.Stats()
	assert.Equal(t, 2, stats.MaxOpenConnections)
	require.NoError(t, client.Close())
}

func TestOperationLogPoolMakesProgressWhileApplicationPoolIsHeld(t *testing.T) {
	ctx := context.Background()
	dsn, cleanup := skipIfNoPostgres(t, ctx)
	defer cleanup()
	application, err := Open(ctx, &testConfig{dsn: dsn})
	require.NoError(t, err)
	applicationSQL, err := application.DB()
	require.NoError(t, err)
	defer func() { _ = applicationSQL.Close() }()
	applicationSQL.SetMaxOpenConns(1)
	conn, err := applicationSQL.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()

	operationLogs, err := OpenOperationLogClient(ctx, &testConfig{dsn: dsn}, nil)
	require.NoError(t, err)
	defer operationLogs.Close()
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	require.NoError(t, operationLogs.Ping(checkCtx))
}

// TestDBPingTimeout verifies ping respects timeout.
func openMigrationSQLDB(t *testing.T, ctx context.Context) (*sql.DB, func()) {
	db, _, cleanup := openMigrationTarget(t, ctx)
	return db, cleanup
}

func openMigrationTarget(t *testing.T, ctx context.Context) (*sql.DB, string, func()) {
	t.Helper()
	dsn, cleanup := skipIfNoPostgres(t, ctx)
	if os.Getenv("DATABASE_URL") != "" {
		isolatedDSN, isolatedCleanup := createMigrationTestDatabase(t, ctx, dsn)
		dsn = isolatedDSN
		baseCleanup := cleanup
		cleanup = func() {
			isolatedCleanup()
			baseCleanup()
		}
	}
	cfg := &testConfig{dsn: dsn}
	db, err := Open(ctx, cfg)
	require.NoError(t, err, "Open should succeed")
	sqlDB, err := db.DB()
	require.NoError(t, err, "underlying sql.DB should be available")
	return sqlDB, dsn, func() {
		_ = sqlDB.Close()
		cleanup()
	}
}

func createMigrationTestDatabase(t *testing.T, ctx context.Context, dsn string) (string, func()) {
	t.Helper()
	adminDB, err := Open(ctx, &testConfig{dsn: dsn})
	require.NoError(t, err, "Open should succeed")
	adminSQLDB, err := adminDB.DB()
	require.NoError(t, err, "underlying sql.DB should be available")

	dbName := "dense_mem_migration_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quotedName := quoteMigrationIdentifier(dbName)
	if _, err := adminSQLDB.ExecContext(ctx, "CREATE DATABASE "+quotedName+" TEMPLATE template0"); err != nil {
		closeErr := adminSQLDB.Close()
		if isPostgresInsufficientPrivilege(err) {
			if closeErr != nil {
				t.Errorf("close migration admin database after CREATE DATABASE privilege error: %v", closeErr)
			}
			t.Skipf("Postgres migration tests require CREATE DATABASE privilege for DATABASE_URL isolation: %v", err)
		}
		if closeErr != nil {
			t.Errorf("close migration admin database after CREATE DATABASE failure: %v", closeErr)
		}
		t.Fatalf("create migration test database %q: %v", dbName, err)
	}

	cleanup := func() {
		// testing cancels t.Context before running registered cleanup.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if _, err := adminSQLDB.ExecContext(cleanupCtx, `
			SELECT pg_terminate_backend(pid)
			FROM pg_stat_activity
			WHERE datname = $1
			  AND pid <> pg_backend_pid()
		`, dbName); err != nil {
			t.Errorf("terminate connections to migration test database %q: %v", dbName, err)
		}
		if _, err := adminSQLDB.ExecContext(cleanupCtx, "DROP DATABASE IF EXISTS "+quotedName); err != nil {
			t.Errorf("drop migration test database %q: %v", dbName, err)
		}
		_ = adminSQLDB.Close()
	}
	return migrationDatabaseDSN(t, dsn, dbName), cleanup
}

func execPostgresTxMode(ctx context.Context, db *sql.DB, txMode string, fn func(tx *sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tx_mode', $1, true),set_config('app.storage_layout','feature-storage-v1',true),set_config('app.topic_layout','topic-storage-v1',true)`, txMode); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.current_team_id', '', true)`); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.current_profile_id', '', true)`); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func tableExists(t *testing.T, ctx context.Context, db *sql.DB, tableName string) bool {
	t.Helper()
	var exists bool
	err := db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM information_schema.tables
			WHERE table_schema = 'public'
			  AND table_name = $1
		)
	`, tableName).Scan(&exists)
	require.NoError(t, err)
	return exists
}

func columnExists(t *testing.T, ctx context.Context, db *sql.DB, tableName, columnName string) bool {
	t.Helper()
	var exists bool
	err := db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM information_schema.columns
			WHERE table_schema = 'public'
			  AND table_name = $1
			  AND column_name = $2
		)
	`, tableName, columnName).Scan(&exists)
	require.NoError(t, err)
	return exists
}

func insertMigrationAuthorityFixture(t *testing.T, ctx context.Context, db *sql.DB, teamID, profileID, authority string) {
	t.Helper()
	sourceID := uuid.NewString()
	sourceRevisionID := uuid.NewString()
	ingestID := uuid.NewString()
	fragmentID := uuid.NewString()
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO semantic_team_refs (team_id)
			VALUES ($1::uuid)
			ON CONFLICT (team_id) DO NOTHING
		`, teamID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO semantic_profile_refs (team_id, profile_id)
			VALUES ($1::uuid, $2::uuid)
			ON CONFLICT (team_id, profile_id) DO NOTHING
		`, teamID, profileID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO knowledge_ingests (team_id, ingest_id, owner_profile_id, idempotency_key, request_hash, status, metadata)
			VALUES ($1::uuid, $2::uuid, $3::uuid, 'migration-authority-' || $2::text, 'migration-authority-request-' || $2::text, 'queued', '{"_dense_mem_telemetry_origin":"remember"}'::jsonb)
		`, teamID, ingestID, profileID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO evidence_sources (team_id, source_id, owner_profile_id, source_key, source_kind, authority)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4, 'document', $5)
		`, teamID, sourceID, profileID, "doc://migration-"+authority+"-"+sourceID, authority); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO evidence_source_revisions (
				team_id, source_revision_id, source_id, owner_profile_id, revision_token, content_hash
			) VALUES (
				$1::uuid, $2::uuid, $3::uuid, $4::uuid, 'rev-1', $5
			)
		`, teamID, sourceRevisionID, sourceID, profileID, "sha256:"+sourceRevisionID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO evidence_fragments (
				team_id, fragment_id, ingest_id, owner_profile_id, source_id, source_revision_id,
				evidence_index, content, content_hash, source_type, authority
			) VALUES (
				$1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid,
				0, 'migration authority fixture', $7, 'document', $8
			)
		`, teamID, fragmentID, ingestID, profileID, sourceID, sourceRevisionID, "sha256:"+fragmentID, authority)
		return err
	}))
}
