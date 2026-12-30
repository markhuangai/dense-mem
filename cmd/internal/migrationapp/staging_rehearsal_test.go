//go:build staging_rehearsal

package migrationapp_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/markhuangai/dense-mem/cmd/internal/migrationapp"
	"github.com/markhuangai/dense-mem/cmd/internal/serverapp"
	"github.com/markhuangai/dense-mem/internal/observability"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

const (
	stagingDatabaseName            = "dense-mem"
	stagingPostgresPort            = uint16(15433)
	ephemeralRehearsalPostgresPort = uint16(15434)
)

var onStagingEvidenceFingerprint func()

var stagingEvidenceTables = []string{
	"evidence_sources", "evidence_source_revisions", "evidence_exact_aliases",
	"evidence_occurrences", "evidence_fragments", "evidence_security_events",
	"evidence_security_signals", "evidence_quarantines", "evidence_lifecycle_operations",
	"evidence_lifecycle_events", "evidence_conflict_cases", "evidence_conflict_positions",
	"evidence_conflict_events",
}

func TestStagingMigrationRehearsal(t *testing.T) {
	protectRehearsal(t, func(result *rehearsalResult) {
		db, dsn, _ := openStagingDatabase(t, ephemeralRehearsalPostgresPort)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		if retentionReportAuthorized() {
			result.Measurements = &retentionComparison{}
		}
		runRehearsal(t, ctx, db, dsn, result)
	})
}

func rehearseStagingMigrations(t *testing.T, migrationCtx context.Context, db *gorm.DB, dsn string) {
	t.Helper()
	runRehearsal(t, migrationCtx, db, dsn, &rehearsalResult{})
}

func runRehearsal(t *testing.T, migrationCtx context.Context, db *gorm.DB, dsn string, result *rehearsalResult) {
	t.Helper()
	result.Stage = "admission"
	migrator, err := storagepostgres.NewMigrator(db)
	require.NoError(t, err)
	t.Setenv("POSTGRES_DSN", dsn)
	t.Setenv("POSTGRES_MIGRATION_TIMEOUT_SECONDS", "1800")
	connection, err := pgconn.ParseConfig(dsn)
	require.NoError(t, err)
	logger := observability.NewWithProtector(slog.LevelInfo, observability.NewCredentialProtector(dsn, connection.Password))
	var before map[string]string
	migrator.WithPreflight(func(pending, empty bool) error {
		result.Stage = "preflight"
		var preflight bytes.Buffer
		if err := serverapp.RunPrivateMemoryPreflight(migrationCtx, &preflight); err != nil {
			return err
		}
		var report privacy.PrivateMemoryMigrationReport
		if err := json.Unmarshal(preflight.Bytes(), &report); err != nil {
			return err
		}
		if !empty && report.Status != "complete" {
			return errors.New("complete private history on the pinned v2 route first")
		}
		if pending && !empty {
			before = stagingEvidenceFingerprints(t, migrationCtx, db)
		}
		if m := result.Measurements; m != nil {
			result.Stage = "inventory_before"
			m.Before = migrationapp.RetentionSnapshot(t, migrationCtx, db)
		}
		result.Stage = "migration"
		return nil
	})
	if err := migrator.WithLogger(logger.Slog()).RunUp(migrationCtx); err != nil {
		t.Fatalf("staging migration rehearsal failed: %s", storagepostgres.MigrationFailureReason(err))
	}
	result.Stage = "fingerprints"
	if before != nil {
		checkEvidenceFingerprints(t, before, stagingEvidenceFingerprints(t, migrationCtx, db))
	}
	result.Stage = "validation"
	validationCtx, validationCancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer validationCancel()
	if err := storagepostgres.CheckPGVectorExtension(validationCtx, db); err != nil {
		t.Fatal("staging migration rehearsal failed pgvector validation; database details suppressed")
	}
	assertStagingEvidenceOnlyCatalog(t, validationCtx, db, false)

	if m := result.Measurements; m != nil {
		result.Stage = "inventory_after"
		m.After = migrationapp.RetentionSnapshot(t, validationCtx, db)
	}
	result.Stage = "validated"
}

func checkEvidenceFingerprints(t *testing.T, before, after map[string]string) {
	t.Helper()
	if !maps.Equal(before, after) {
		t.Fatal("Evidence identity/content/provenance changed through startup migration")
	}
}

func stagingEvidenceFingerprints(t *testing.T, ctx context.Context, db *gorm.DB) map[string]string {
	t.Helper()
	if onStagingEvidenceFingerprint != nil {
		onStagingEvidenceFingerprint()
	}
	result := make(map[string]string, len(stagingEvidenceTables))
	var failedTable string
	err := storagepostgres.NewRLS().WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
		for _, table := range stagingEvidenceTables {
			hash, err := stagingTableFingerprint(ctx, tx, table)
			if err != nil {
				failedTable = table
				return err
			}
			result[table] = hash
		}
		return nil
	})
	if err != nil {
		t.Fatalf("staging evidence fingerprinting failed: table=%s reason=%s", failedTable, storagepostgres.MigrationFailureReason(err))
	}
	return result
}

func stagingTableFingerprint(ctx context.Context, tx *gorm.DB, table string) (string, error) {
	rowJSON := "to_jsonb(row_value)"
	if table == "evidence_lifecycle_events" {
		// The partition migration adds NULL replacement IDs without changing historical events.
		rowJSON = `CASE WHEN to_jsonb(row_value)->'replacement_source_item_id' = 'null'::jsonb THEN to_jsonb(row_value) - 'replacement_source_item_id' ELSE to_jsonb(row_value) END`
	}
	query := fmt.Sprintf(`SELECT sha256(convert_to(body::text, 'UTF8')) AS row_hash FROM (SELECT %s AS body FROM %s row_value) retained ORDER BY row_hash`, rowJSON, table)
	rows, err := tx.WithContext(ctx).Raw(query).Rows()
	if err != nil {
		return "", err
	}
	defer rows.Close()

	hasher := sha256.New()
	for rows.Next() {
		var rowHash []byte
		if err := rows.Scan(&rowHash); err != nil {
			return "", err
		}
		if len(rowHash) != sha256.Size {
			return "", fmt.Errorf("unexpected row hash length %d for table %s", len(rowHash), table)
		}
		_, _ = hasher.Write(rowHash)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func TestStagingEvidenceFingerprintsNullableLifecycleField(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	db, _ := stagingMigrationTestDatabase(t, ctx)
	for _, table := range stagingEvidenceTables {
		require.NoError(t, db.WithContext(ctx).Exec(fmt.Sprintf(
			`CREATE TABLE %s (id INTEGER PRIMARY KEY, content TEXT, metadata JSONB)`, table)).Error)
	}
	empty := stagingEvidenceFingerprints(t, ctx, db)
	require.Len(t, empty, 13)
	require.NoError(t, db.WithContext(ctx).Exec(`INSERT INTO evidence_lifecycle_events VALUES
 (1,'original','{"replacement_source_item_id":null,"nested":{"nullable":null}}'),
 (2,'second','{"nullable":null}');
 INSERT INTO evidence_sources VALUES (1,'source','{"replacement_source_item_id":null}')`).Error)
	before := stagingEvidenceFingerprints(t, ctx, db)
	require.NoError(t, db.WithContext(ctx).Exec(
		`ALTER TABLE evidence_lifecycle_events ADD COLUMN replacement_source_item_id UUID`).Error)
	require.Equal(t, before, stagingEvidenceFingerprints(t, ctx, db), "adding the nullable lifecycle field must preserve historical fingerprints")
	require.NoError(t, db.WithContext(ctx).Exec(`WITH reordered AS (
 DELETE FROM evidence_lifecycle_events RETURNING *
) INSERT INTO evidence_lifecycle_events SELECT * FROM reordered ORDER BY id DESC`).Error)
	require.Equal(t, before, stagingEvidenceFingerprints(t, ctx, db), "physical row order must not change fingerprints")

	tests := []struct {
		name, table, query string
		args               []any
	}{
		{"replacement becomes non-null", "evidence_lifecycle_events",
			`UPDATE evidence_lifecycle_events SET replacement_source_item_id=? WHERE id=1`, []any{uuid.New()}},
		{"replacement changes", "evidence_lifecycle_events",
			`UPDATE evidence_lifecycle_events SET replacement_source_item_id=? WHERE id=1`, []any{uuid.New()}},
		{"replacement becomes null", "evidence_lifecycle_events",
			`UPDATE evidence_lifecycle_events SET replacement_source_item_id=NULL WHERE id=1`, nil},
		{"historical content changes", "evidence_lifecycle_events",
			`UPDATE evidence_lifecycle_events SET content='changed' WHERE id=1`, nil},
		{"nested replacement field changes", "evidence_lifecycle_events",
			`UPDATE evidence_lifecycle_events SET metadata=jsonb_set(metadata,'{replacement_source_item_id}','"changed"') WHERE id=1`, nil},
		{"nested null is removed", "evidence_lifecycle_events",
			`UPDATE evidence_lifecycle_events SET metadata=metadata#-'{nested,nullable}' WHERE id=1`, nil},
		{"another nullable field is added", "evidence_lifecycle_events",
			`ALTER TABLE evidence_lifecycle_events ADD COLUMN historical_nullable TEXT`, nil},
		{"same field in another table", "evidence_sources",
			`ALTER TABLE evidence_sources ADD COLUMN replacement_source_item_id UUID`, nil},
		{"row is inserted", "evidence_lifecycle_events",
			`INSERT INTO evidence_lifecycle_events(id,content,metadata) VALUES(3,'additional','{}')`, nil},
		{"row is deleted", "evidence_lifecycle_events",
			`DELETE FROM evidence_lifecycle_events WHERE id=3`, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := stagingEvidenceFingerprints(t, ctx, db)
			require.NoError(t, db.WithContext(ctx).Exec(tt.query, tt.args...).Error)
			after := stagingEvidenceFingerprints(t, ctx, db)
			require.NotEqual(t, before[tt.table], after[tt.table], "data changes must remain visible in the fingerprint")
			for table, hash := range before {
				if table != tt.table {
					require.Equal(t, hash, after[table], table)
				}
			}
		})
	}

	t.Run("duplicate identical rows change fingerprint", func(t *testing.T) {
		require.NoError(t, db.WithContext(ctx).Exec(`ALTER TABLE evidence_sources DROP CONSTRAINT evidence_sources_pkey`).Error)
		require.NoError(t, db.WithContext(ctx).Exec(`TRUNCATE evidence_sources`).Error)
		require.NoError(t, db.WithContext(ctx).Exec(`INSERT INTO evidence_sources(id,content,metadata) VALUES(10,'duplicate','{}')`).Error)
		oneRow := stagingEvidenceFingerprints(t, ctx, db)
		require.NoError(t, db.WithContext(ctx).Exec(`INSERT INTO evidence_sources(id,content,metadata) VALUES(10,'duplicate','{}')`).Error)
		twoIdenticalRows := stagingEvidenceFingerprints(t, ctx, db)
		require.NotEqual(t, oneRow["evidence_sources"], twoIdenticalRows["evidence_sources"], "duplicate identical rows must change the fingerprint")
	})

	require.NoError(t, db.WithContext(ctx).Exec(`TRUNCATE evidence_lifecycle_events,evidence_sources`).Error)
	require.Equal(t, empty, stagingEvidenceFingerprints(t, ctx, db), "empty tables must remain stable across the schema addition")
}

func assertStagingEvidenceOnlyCatalog(t *testing.T, ctx context.Context, db *gorm.DB, legacy bool) {
	t.Helper()
	var remaining int
	require.NoError(t, db.WithContext(ctx).Raw(`SELECT count(*) FROM pg_class WHERE relnamespace='public'::regnamespace
		AND relname ~ '^(entity_|value_|relationship_|predicate_|team_predicate_|hypothes|dream_|community_)'
		AND relname NOT IN ('community_placement_outcomes','community_placement_outcomes_pkey','community_placement_operation_idx','community_placement_topic_idx')`).Row().Scan(&remaining))
	require.Zero(t, remaining, "factual graph catalog remains after rehearsal")
	if !legacy {
		var origin string
		require.NoError(t, storagepostgres.NewRLS().WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
			return tx.Raw(`SELECT marker_kind FROM v2_compatibility_markers WHERE marker_kind IN ('v3_fresh','v3_upgrade') AND status='compatible' AND version='dense-mem.v3.entry.v1'`).Row().Scan(&origin)
		}))
		if origin == "v3_fresh" {
			return
		}
	}
	var metadata []byte
	require.NoError(t, storagepostgres.NewRLS().WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT metadata FROM v2_compatibility_markers WHERE marker_kind='evidence_only' AND version='dense-mem.v2.8.0' AND status='compatible'`).Row().Scan(&metadata)
	}))
	var receipt struct {
		Verified bool             `json:"retained_fingerprints_verified"`
		Retained map[string]int64 `json:"retained_counts"`
		Removed  map[string]int64 `json:"removed_counts"`
		Outcome  string           `json:"transaction_outcome"`
	}
	require.NoError(t, json.Unmarshal(metadata, &receipt))
	require.True(t, receipt.Verified)
	require.Len(t, receipt.Retained, 13)
	require.NotEmpty(t, receipt.Removed)
	require.Equal(t, "committed", receipt.Outcome)
	t.Log("Evidence-only rehearsal verified retained fingerprints, explicit graph-object absence, and committed inventory receipt")
}

func stopStagingServer(ctx context.Context, directory string) error {
	// Existing Compose identity avoids requiring the image selected for a later deployment.
	output, err := exec.CommandContext(ctx, "docker", "ps", "--no-trunc",
		"--filter", "label=com.docker.compose.project.working_dir="+directory,
		"--filter", "label=com.docker.compose.service=server", "--format", "{{.ID}}").Output()
	if err != nil {
		return err
	}
	containerIDs := strings.Fields(string(output))
	if len(containerIDs) == 0 {
		return nil
	}
	return exec.CommandContext(ctx, "docker", append([]string{"stop", "-t", "30"}, containerIDs...)...).Run()
}

func TestStopStagingServerWithoutImageSelection(t *testing.T) {
	t.Setenv("DENSE_MEM_IMAGE", "")
	compose := func(directory string, args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		command := exec.CommandContext(ctx, "docker", append([]string{"compose", "--project-directory",
			directory, "--file", filepath.Join(directory, "compose.yaml"),
			"--project-name", filepath.Base(directory)}, args...)...)
		command.Env = append(os.Environ(), "DENSE_MEM_IMAGE=alpine:3.24")
		output, err := command.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return strings.TrimSpace(string(output))
	}
	newFixture := func() string {
		t.Helper()
		directory, err := os.MkdirTemp(t.TempDir(), "staging-stop-")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(directory, "compose.yaml"), []byte(`services:
  server:
    image: ${DENSE_MEM_IMAGE:?DENSE_MEM_IMAGE must be set}
    command: ["sh", "-c", "trap 'exit 0' TERM INT; while :; do sleep 1; done"]
    network_mode: none
  keeper:
    image: ${DENSE_MEM_IMAGE:?DENSE_MEM_IMAGE must be set}
    command: ["sh", "-c", "trap 'exit 0' TERM INT; while :; do sleep 1; done"]
    network_mode: none
`), 0o600))
		t.Cleanup(func() { compose(directory, "down", "--remove-orphans") })
		compose(directory, "up", "-d", "--scale", "server=2")
		return directory
	}
	stagingDirectory, otherDirectory := newFixture(), newFixture()
	stagingServers := strings.Fields(compose(stagingDirectory, "ps", "--all", "--quiet", "server"))
	require.Len(t, stagingServers, 2)
	protected := strings.Fields(compose(stagingDirectory, "ps", "--quiet", "keeper") + "\n" +
		compose(otherDirectory, "ps", "--quiet"))
	require.Len(t, protected, 4)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	assertRunning := func(ids []string, expected string) {
		t.Helper()
		for _, id := range ids {
			output, err := exec.CommandContext(ctx, "docker", "inspect", "--format", "{{.State.Running}}", id).Output()
			require.NoError(t, err)
			require.Equal(t, expected, strings.TrimSpace(string(output)))
		}
	}
	cancelled, cancelStop := context.WithCancel(ctx)
	cancelStop()
	require.Error(t, stopStagingServer(cancelled, stagingDirectory))
	assertRunning(stagingServers, "true")
	require.NoError(t, stopStagingServer(ctx, stagingDirectory))
	assertRunning(stagingServers, "false")
	assertRunning(protected, "true")
	require.NoError(t, stopStagingServer(ctx, stagingDirectory))
}

func isAllowedLoopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1"
}

func validateStagingDSN(connectionConfig *pgconn.Config, allowedPorts ...uint16) error {
	if connectionConfig == nil || len(allowedPorts) == 0 {
		return errors.New("staging migration rehearsal could not validate the PostgreSQL DSN")
	}
	if !isAllowedLoopbackHost(connectionConfig.Host) || !slices.Contains(allowedPorts, connectionConfig.Port) {
		return errors.New("staging migration rehearsal refused a DSN for an unexpected PostgreSQL endpoint")
	}
	for _, fallback := range connectionConfig.Fallbacks {
		if fallback == nil || fallback.Host != connectionConfig.Host || fallback.Port != connectionConfig.Port {
			return errors.New("staging migration rehearsal refused a PostgreSQL DSN with a fallback endpoint")
		}
	}
	return nil
}

func TestValidateStagingDSN(t *testing.T) {
	rehearsalPorts := []uint16{ephemeralRehearsalPostgresPort}
	tests := []struct {
		name         string
		dsn          string
		allowedPorts []uint16
		wantErr      bool
	}{
		{
			name:         "ephemeral loopback ipv4",
			dsn:          "postgres://user:password@127.0.0.1:15434/dense-mem?sslmode=disable",
			allowedPorts: rehearsalPorts,
		},
		{
			name:         "ephemeral loopback localhost",
			dsn:          "postgres://user:password@localhost:15434/dense-mem?sslmode=disable",
			allowedPorts: rehearsalPorts,
		},
		{
			name:         "staging loopback ipv4",
			dsn:          "postgres://user:password@127.0.0.1:15433/dense-mem",
			allowedPorts: rehearsalPorts,
			wantErr:      true,
		},
		{
			name:         "staging loopback localhost",
			dsn:          "postgres://user:password@localhost:15433/dense-mem",
			allowedPorts: rehearsalPorts,
			wantErr:      true,
		},
		{
			name:         "staging image verification allows 15433",
			dsn:          "postgres://user:password@localhost:15433/dense-mem",
			allowedPorts: []uint16{stagingPostgresPort},
		},
		{
			name:         "staging image verification rejects ephemeral 15434",
			dsn:          "postgres://user:password@127.0.0.1:15434/dense-mem?sslmode=disable",
			allowedPorts: []uint16{stagingPostgresPort},
			wantErr:      true,
		},
		{
			name:         "ipv6 loopback rejected",
			dsn:          "postgres://user:password@[::1]:15434/dense-mem",
			allowedPorts: rehearsalPorts,
			wantErr:      true,
		},
		{
			name:         "mixed fallback host and port rejected",
			dsn:          "postgres://user:password@127.0.0.1:15434,localhost:15433/dense-mem?sslmode=disable",
			allowedPorts: rehearsalPorts,
			wantErr:      true,
		},
		{
			name:         "mixed fallback port rejected",
			dsn:          "postgres://user:password@127.0.0.1:15434,127.0.0.1:15433/dense-mem?sslmode=disable",
			allowedPorts: rehearsalPorts,
			wantErr:      true,
		},
		{
			name:         "fallback endpoint",
			dsn:          "postgres://user:password@localhost:15433,prod-db:5432/dense-mem?sslmode=disable",
			allowedPorts: rehearsalPorts,
			wantErr:      true,
		},
		{
			name:         "production host",
			dsn:          "postgres://user:password@prod-db:15433/dense-mem",
			allowedPorts: rehearsalPorts,
			wantErr:      true,
		},
		{
			name:         "production port 5432",
			dsn:          "postgres://user:password@localhost:5432/dense-mem",
			allowedPorts: rehearsalPorts,
			wantErr:      true,
		},
		{
			name:         "production port 5433",
			dsn:          "postgres://user:password@127.0.0.1:5433/dense-mem",
			allowedPorts: rehearsalPorts,
			wantErr:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			connectionConfig, err := pgconn.ParseConfig(tt.dsn)
			if err != nil {
				t.Fatal(err)
			}
			if err := validateStagingDSN(connectionConfig, tt.allowedPorts...); (err != nil) != tt.wantErr {
				t.Fatalf("validateStagingDSN() error = %v, want error: %t", err, tt.wantErr)
			}
		})
	}

	if err := validateStagingDSN(nil, rehearsalPorts...); err == nil {
		t.Fatal("validateStagingDSN(nil) should fail")
	}
	cfg, err := pgconn.ParseConfig("postgres://user:password@127.0.0.1:15434/dense-mem")
	require.NoError(t, err)
	if err := validateStagingDSN(cfg); err == nil {
		t.Fatal("validateStagingDSN without allowedPorts should fail")
	}
}

func stagingMigrationTestDatabase(t *testing.T, ctx context.Context) (*gorm.DB, string) {
	t.Helper()
	container, err := testfixture.Run(ctx, "pgvector/pgvector:0.8.2-pg18-trixie",
		tcpostgres.WithDatabase("rehearsal"), tcpostgres.WithUsername("testuser"), tcpostgres.WithPassword("testpass"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(30*time.Second)))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, container.Terminate(context.Background())) })
	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	admin, err := gorm.Open(gormpostgres.Open(dsn), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	require.NoError(t, err)
	adminSQL, err := admin.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, adminSQL.Close()) })
	require.NoError(t, admin.Exec(`CREATE EXTENSION IF NOT EXISTS vector; CREATE EXTENSION IF NOT EXISTS pg_trgm;
 CREATE ROLE migration_rehearsal_owner LOGIN PASSWORD 'migration_rehearsal_test' NOSUPERUSER NOBYPASSRLS;
 GRANT ALL ON SCHEMA public TO migration_rehearsal_owner;
 DO $$ BEGIN EXECUTE format('GRANT CREATE ON DATABASE %I TO migration_rehearsal_owner',current_database()); END $$;`).Error)
	connection, err := url.Parse(dsn)
	require.NoError(t, err)
	connection.User = url.UserPassword("migration_rehearsal_owner", "migration_rehearsal_test")
	t.Setenv("POSTGRES_DSN", connection.String())
	db, err := gorm.Open(gormpostgres.Open(connection.String()), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	var bypass bool
	require.NoError(t, db.Raw(`SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname=current_user`).Row().Scan(&bypass))
	require.False(t, bypass)
	var authenticatedOwner, ownActivityVisible bool
	require.NoError(t, db.Raw(`SELECT session_user=current_user,(SELECT backend_start IS NOT NULL FROM pg_stat_activity WHERE pid=pg_backend_pid())`).Row().Scan(&authenticatedOwner, &ownActivityVisible))
	require.True(t, authenticatedOwner)
	require.True(t, ownActivityVisible)
	return db, connection.String()
}

func TestPrivateMemoryRehearsalFromDeployedSchema(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	db, dsn := stagingMigrationTestDatabase(t, ctx)
	source := storagepostgres.LegacyMigrationsDir()
	legacyRoot := t.TempDir()
	files, err := filepath.Glob(filepath.Join(source, "*", "*.sql"))
	require.NoError(t, err)
	for _, file := range files {
		name := filepath.Base(file)
		if strings.SplitN(name, "_", 2)[0] > "20261003010001" {
			continue
		}
		relative, err := filepath.Rel(source, file)
		require.NoError(t, err)
		destination := filepath.Join(legacyRoot, "migrations", "postgres", relative)
		require.NoError(t, os.MkdirAll(filepath.Dir(destination), 0o755))
		data, err := os.ReadFile(file)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(destination, data, 0o600))
	}
	cwd, err := os.Getwd()
	require.NoError(t, err)
	t.Chdir(legacyRoot)
	old, err := storagepostgres.NewLegacyMigrator(db)
	require.NoError(t, err)
	require.NoError(t, old.RunUp(ctx))
	t.Chdir(cwd)
	team, issuer, writer, membership, credential, ingest, fragment := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	space := uuid.New()
	rls := storagepostgres.NewRLS()
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO teams(id,name) VALUES(?,'synthetic deployed-schema upgrade')`, team).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO actor_identities(id,kind,team_id,active) VALUES(?,'human',?,true),(?,'api_client',?,true)`, issuer, team, writer, team).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO team_memberships(id,team_id,actor_identity_id,status,maximum_grants) VALUES(?,?,?,'active',ARRAY['read','write'])`, membership, team, writer).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO memory_spaces(id,team_id,kind,owner_credential_id) VALUES(?,?,'credential_private',?)`, space, team, credential).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO credentials(id,team_id,actor_identity_id,owner_identity_id,key_hash,key_prefix,key_suffix,name,scopes,memory_binding,memory_space_id) VALUES(?,?,?,?,'synthetic-upgrade-hash','synthetic-upgrade','test01','synthetic upgrade',ARRAY['read','write'],'credential_private',?)`, credential, team, writer, issuer, space).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO ownership_aliases(team_id,legacy_owner_id,canonical_identity_id,credential_id) VALUES(?,?,?,?)`, team, writer, writer, credential).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO knowledge_ingests(team_id,ingest_id,owner_profile_id,space_id,status,idempotency_key,request_hash,proposal) VALUES(?,?,?,?,'completed','synthetic-targetless','preserved-legacy-hash','{"synthetic":true}')`, team, ingest, writer, space).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO evidence_fragments(team_id,fragment_id,ingest_id,owner_profile_id,space_id,evidence_index,content,content_hash) VALUES(?,?,?,?,?,0,'Synthetic private upgrade evidence.','synthetic-fragment-hash')`, team, fragment, ingest, writer, space).Error
	}))
	var output bytes.Buffer
	err = serverapp.RunPrivateMemoryPreflight(ctx, &output)
	require.ErrorContains(t, err, "manifest")
	imageSnapshot := filepath.Join(t.TempDir(), "legacy-image-evidence.json")
	writeStagingEvidenceSnapshot(t, ctx, db, imageSnapshot)
	require.False(t, stagingPrivateMemoryComplete(t, ctx, db))
	require.ErrorIs(t, storagepostgres.RunUp(ctx, db), storagepostgres.ErrInvalidMigrationState)
	require.NoError(t, migrationapp.RunLegacyPrivateMemoryMigration(ctx, db, "", slog.Default()))
	for range 2 {
		rehearseStagingMigrations(t, ctx, db, dsn)
	}
	require.NoError(t, rls.WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
		var count int
		if err := tx.Raw(`SELECT count(*) FROM knowledge_ingests ingest JOIN memory_spaces space ON space.id=ingest.space_id AND space.team_id=ingest.team_id JOIN evidence_fragments evidence ON evidence.team_id=ingest.team_id AND evidence.ingest_id=ingest.ingest_id AND evidence.space_id=ingest.space_id WHERE ingest.ingest_id=? AND ingest.request_hash='preserved-legacy-hash' AND space.kind='private' AND space.owner_membership_id=? AND evidence.fragment_id=? AND evidence.content='Synthetic private upgrade evidence.' AND evidence.content_hash='synthetic-fragment-hash'`, ingest, membership, fragment).Row().Scan(&count); err != nil {
			return err
		}
		require.Equal(t, 1, count)
		return nil
	}))
	require.NoError(t, compareStagingEvidenceSnapshot(t, ctx, db, imageSnapshot))
	assertStagingImageEvidenceSnapshot(t, ctx, db)

}

func TestStagingMigrationRehearsalFreshDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	db, dsn := stagingMigrationTestDatabase(t, ctx)
	snapshot := filepath.Join(t.TempDir(), "fresh-image-evidence.json")
	writeStagingEvidenceSnapshot(t, ctx, db, snapshot)

	var fingerprintCalls int
	onStagingEvidenceFingerprint = func() { fingerprintCalls++ }
	t.Cleanup(func() { onStagingEvidenceFingerprint = nil })

	rehearseStagingMigrations(t, ctx, db, dsn)
	fingerprintCalls = 0
	measured := &rehearsalResult{Measurements: &retentionComparison{}}
	runRehearsal(t, ctx, db, dsn, measured)
	require.Equal(t, "validated", measured.Stage)
	require.Positive(t, measured.Measurements.Before.Tables["goose_db_version"].Rows)
	require.Equal(t, measured.Measurements.Before.Tables["goose_db_version"].Rows, measured.Measurements.After.Tables["goose_db_version"].Rows)
	require.Zero(t, fingerprintCalls, "second rehearsal pass with no pending migrations must skip Evidence fingerprinting")
	require.NoError(t, compareStagingEvidenceSnapshot(t, ctx, db, snapshot))

	t.Run("changed current image with recomputed checksum", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "migrations", "postgres")
		require.NoError(t, os.CopyFS(dir, os.DirFS(storagepostgres.MigrationsDir())))
		_, err := validateStagingImageMigrations(t, ctx, db, dir)
		require.NoError(t, err)
		script := filepath.Join(dir, "v2_9", "20261228010000_v3_integrity.sql")
		body, err := os.ReadFile(script)
		require.NoError(t, err)
		modified := append([]byte("-- altered\n"), body...)
		require.NoError(t, os.WriteFile(script, modified, 0600))
		manifest := filepath.Join(dir, "v3.sha256")
		data, err := os.ReadFile(manifest)
		require.NoError(t, err)
		updated := bytes.Replace(data, fmt.Appendf(nil, "%x", sha256.Sum256(body)), fmt.Appendf(nil, "%x", sha256.Sum256(modified)), 1)
		require.NotEqual(t, data, updated)
		require.NoError(t, os.WriteFile(manifest, updated, 0600))
		_, err = validateStagingImageMigrations(t, ctx, db, dir)
		require.ErrorContains(t, err, "differs from the trusted installer")
	})
	t.Run("selected images require exact committed history", func(t *testing.T) {
		prior, _ := stagingMigrationTestDatabase(t, ctx)
		current := storagepostgres.MigrationsDir()
		data, err := os.ReadFile(filepath.Join(current, "v3.sha256"))
		require.NoError(t, err)
		lines := strings.SplitAfter(string(data), "\n")
		require.GreaterOrEqual(t, len(lines), 6)
		pool, err := prior.DB()
		require.NoError(t, err)
		for _, tc := range []struct {
			name    string
			files   int
			advance func(*testing.T, *gorm.DB)
		}{
			{"entry", 2, migrationapp.StopAtV3Entry},
			{"integrity", 3, migrationapp.AdvanceToV3Integrity},
			{"oauth", 4, migrationapp.AdvanceToV3OAuthRetirement},
		} {
			if !t.Run(tc.name, func(t *testing.T) {
				tc.advance(t, prior)
				old := filepath.Join(t.TempDir(), "migrations", "postgres")
				require.NoError(t, os.CopyFS(old, os.DirFS(current)))
				require.NoError(t, os.WriteFile(filepath.Join(old, "v3.sha256"), []byte(strings.Join(lines[:tc.files], "")), 0600))
				for _, line := range lines[tc.files:] {
					if line == "" {
						continue
					}
					_, name, ok := strings.Cut(strings.TrimSpace(line), "  ")
					require.True(t, ok)
					require.True(t, filepath.IsLocal(name))
					require.NoError(t, os.Remove(filepath.Join(old, name)))
				}
				history := func() string {
					var rows string
					require.NoError(t, prior.Raw("SELECT jsonb_agg(to_jsonb(g) ORDER BY id)::text FROM goose_db_version g").Row().Scan(&rows))
					return rows
				}
				before := history()
				_, err := validateStagingImageMigrations(t, ctx, prior, old)
				require.NoError(t, err)
				_, err = validateStagingImageMigrations(t, ctx, prior, current)
				require.Error(t, err)
				_, err = validateStagingImageMigrations(t, ctx, db, old)
				require.Error(t, err)
				require.ErrorContains(t, storagepostgres.ValidateStartupMigrationState(ctx, pool, old), "missing manifest")
				_, script, ok := strings.Cut(strings.TrimSpace(lines[tc.files-1]), "  ")
				require.True(t, ok)
				require.True(t, filepath.IsLocal(script))
				require.NoError(t, os.WriteFile(filepath.Join(old, script), []byte("changed"), 0600))
				_, err = validateStagingImageMigrations(t, ctx, prior, old)
				require.Error(t, err)
				require.Equal(t, before, history())
			}) {
				return
			}
		}
	})
	t.Run("pending post-private-memory migrations verify fingerprints twice then skip", func(t *testing.T) {
		pendingDB, pendingDSN := stagingMigrationTestDatabase(t, ctx)
		require.NoError(t, storagepostgres.RunLegacyUp(ctx, pendingDB))
		require.True(t, stagingPrivateMemoryComplete(t, ctx, pendingDB))
		checkpoint := storagepostgres.LegacyMigrationsDir()
		legacy, err := validateStagingImageMigrations(t, ctx, pendingDB, checkpoint)
		require.NoError(t, err)
		require.True(t, legacy)
		assertStagingEvidenceOnlyCatalog(t, ctx, pendingDB, legacy)
		_, err = validateStagingImageMigrations(t, ctx, pendingDB, storagepostgres.MigrationsDir())
		require.Error(t, err, "a v3 image must publish its entry")
		damaged := filepath.Join(t.TempDir(), "migrations", "postgres")
		require.NoError(t, os.CopyFS(damaged, os.DirFS(checkpoint)))
		manifest := filepath.Join(damaged, "v3.sha256")
		require.NoError(t, os.WriteFile(manifest, []byte("broken"), 0600))
		_, err = validateStagingImageMigrations(t, ctx, pendingDB, damaged)
		require.ErrorContains(t, err, "manifest")
		require.NoError(t, os.Remove(manifest))
		files, err := filepath.Glob(filepath.Join(damaged, "*", "*.sql"))
		require.NoError(t, err)
		require.Len(t, files, 174)
		require.NoError(t, os.WriteFile(files[0], []byte("altered"), 0600))
		_, err = validateStagingImageMigrations(t, ctx, pendingDB, damaged)
		require.ErrorContains(t, err, "unverified v2.9.9")
		migrator, err := storagepostgres.NewMigrator(pendingDB)
		require.NoError(t, err)
		hasPending, err := migrator.HasPending(ctx)
		require.NoError(t, err)
		require.True(t, hasPending)

		fingerprintCalls = 0
		rehearseStagingMigrations(t, ctx, pendingDB, pendingDSN)
		require.Equal(t, 2, fingerprintCalls, "rehearsal with pending runtime migrations must fingerprint before and after RunUp")

		legacy, err = validateStagingImageMigrations(t, ctx, pendingDB, storagepostgres.MigrationsDir())
		require.NoError(t, err)
		require.False(t, legacy)
		_, err = validateStagingImageMigrations(t, ctx, pendingDB, checkpoint)
		require.Error(t, err, "a v2 image cannot serve the v3 database")

		fingerprintCalls = 0
		rehearseStagingMigrations(t, ctx, pendingDB, pendingDSN)
		require.Zero(t, fingerprintCalls, "subsequent rehearsal with no pending migrations must skip fingerprinting")
	})
}

func openStagingDatabase(t *testing.T, allowedPorts ...uint16) (*gorm.DB, string, uint16) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("DENSE_MEM_STAGE_POSTGRES_DSN"))
	if dsn == "" {
		t.Fatal("DENSE_MEM_STAGE_POSTGRES_DSN is required")
	}
	connectionConfig, err := pgconn.ParseConfig(dsn)
	if err != nil {
		t.Fatal("DENSE_MEM_STAGE_POSTGRES_DSN is invalid; connection details suppressed")
	}
	if connectionConfig.Database != stagingDatabaseName {
		t.Fatalf("staging migration rehearsal refused a DSN for a database other than %q", stagingDatabaseName)
	}
	if err := validateStagingDSN(connectionConfig, allowedPorts...); err != nil {
		t.Fatal(err)
	}

	db, err := gorm.Open(gormpostgres.Open(dsn), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatal("staging migration rehearsal could not open PostgreSQL; connection details suppressed")
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal("staging migration rehearsal could not access PostgreSQL; connection details suppressed")
	}
	t.Cleanup(func() {
		_ = sqlDB.Close()
	})

	preflightCtx, preflightCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer preflightCancel()
	if err := sqlDB.PingContext(preflightCtx); err != nil {
		t.Fatal("staging migration rehearsal could not reach PostgreSQL; connection details suppressed")
	}
	var databaseName string
	if err := sqlDB.QueryRowContext(preflightCtx, `SELECT current_database()`).Scan(&databaseName); err != nil {
		t.Fatal("staging migration rehearsal could not verify the PostgreSQL database; details suppressed")
	}
	if databaseName != stagingDatabaseName {
		t.Fatalf("staging migration rehearsal refused a database other than %q", stagingDatabaseName)
	}
	if err := storagepostgres.ValidateSinglePrimaryTopology(preflightCtx, db); err != nil {
		t.Fatal("staging migration rehearsal requires a writable single-primary PostgreSQL database")
	}

	return db, dsn, connectionConfig.Port
}

// The trusted staging helper and the selected image can come from different
// revisions. Only the exact checkpoint inventory can use the v2 verifier.
func validateStagingImageMigrations(t *testing.T, ctx context.Context, db *gorm.DB, dir string) (legacy bool, err error) {
	t.Helper()
	sqlDB, err := db.DB()
	if err != nil {
		return false, err
	}
	if _, err := os.Lstat(filepath.Join(dir, "v3.sha256")); !errors.Is(err, os.ErrNotExist) {
		return false, storagepostgres.ValidateSelectedImage(ctx, sqlDB, dir)
	}
	root := filepath.Dir(filepath.Dir(dir))
	if dir == "" || filepath.Clean(dir) != filepath.Join(root, "migrations", "postgres") {
		return false, errors.New("expected the selected image's migrations/postgres directory")
	}
	check := exec.CommandContext(ctx, "bash", "-c", `
source scripts/postgres-v2-archive.sh
postgres_inventory "$1" > "$2"
verify_v2_inventory "$2"
`, "verify-checkpoint", root, filepath.Join(t.TempDir(), "inventory"))
	check.Dir = filepath.Dir(filepath.Dir(storagepostgres.MigrationsDir()))
	if err := check.Run(); err != nil {
		return false, fmt.Errorf("missing v3 manifest and unverified v2.9.9 migration inventory: %w", err)
	}
	return true, storagepostgres.ValidateLegacyStartupMigrationState(ctx, sqlDB, dir)
}

func TestStagingImageMigrationVerification(t *testing.T) {
	db, _, _ := openStagingDatabase(t, stagingPostgresPort)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	snapshot := os.Getenv("DENSE_MEM_STAGE_EVIDENCE_SNAPSHOT")
	switch os.Getenv("DENSE_MEM_STAGE_IMAGE_PHASE") {
	case "before":
		writeStagingEvidenceSnapshot(t, ctx, db, snapshot)
	case "after":
		require.NoError(t, compareStagingEvidenceSnapshot(t, ctx, db, snapshot))
		legacy, err := validateStagingImageMigrations(t, ctx, db, os.Getenv("DENSE_MEM_STAGE_EXPECTED_MIGRATIONS"))
		require.NoError(t, err)
		require.NoError(t, storagepostgres.CheckPGVectorExtension(ctx, db))
		assertStagingEvidenceOnlyCatalog(t, ctx, db, legacy)
	default:
		t.Fatal("image verification requires a before or after phase")
	}
}

func compareStagingEvidenceSnapshot(t *testing.T, ctx context.Context, db *gorm.DB, snapshot string) error {
	t.Helper()
	data, err := os.ReadFile(snapshot)
	if err != nil {
		return err
	}
	var before stagingImageEvidenceSnapshot
	if err := json.Unmarshal(data, &before); err != nil {
		return err
	}
	if !stagingPrivateMemoryComplete(t, ctx, db) {
		return errors.New("private-memory migration is incomplete after image migration")
	}
	switch before.PrivateMemoryStatus {
	case "pending":
		if len(before.Evidence) != 0 {
			return errors.New("pending private-memory snapshot contains unexpected exact fingerprints")
		}
		return nil
	case "complete":
		if len(before.Evidence) != 13 {
			return errors.New("retained Evidence snapshot is incomplete")
		}
	default:
		return errors.New("retained Evidence snapshot has an invalid private-memory status")
	}
	after := stagingEvidenceFingerprints(t, ctx, db)
	for table, hash := range before.Evidence {
		if after[table] != hash {
			return fmt.Errorf("retained Evidence fingerprint changed: %s", table)
		}
	}
	return nil
}

func assertStagingImageEvidenceSnapshot(t *testing.T, ctx context.Context, db *gorm.DB) {
	t.Helper()
	snapshot := filepath.Join(t.TempDir(), "evidence.json")
	writeStagingEvidenceSnapshot(t, ctx, db, snapshot)
	require.NoError(t, compareStagingEvidenceSnapshot(t, ctx, db, snapshot))

	require.NoError(t, storagepostgres.NewRLS().WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO evidence_fragments(team_id,fragment_id,ingest_id,owner_profile_id,space_id,space_generation,evidence_index,content,content_hash)
 SELECT team_id,gen_random_uuid(),ingest_id,owner_profile_id,space_id,space_generation,evidence_index+1,'Additional snapshot regression Evidence.','snapshot-regression-hash' FROM evidence_fragments`).Error
	}))
	require.ErrorContains(t, compareStagingEvidenceSnapshot(t, ctx, db, snapshot), "fingerprint changed")
	require.NoError(t, os.WriteFile(snapshot, []byte(`{}`), 0o600))
	require.ErrorContains(t, compareStagingEvidenceSnapshot(t, ctx, db, snapshot), "invalid private-memory status")
	require.NoError(t, os.WriteFile(snapshot, []byte(`invalid`), 0o600))
	require.Error(t, compareStagingEvidenceSnapshot(t, ctx, db, snapshot))
}

type stagingImageEvidenceSnapshot struct {
	PrivateMemoryStatus string            `json:"private_memory_status"`
	Evidence            map[string]string `json:"evidence_fingerprints,omitempty"`
}

func stagingPrivateMemoryComplete(t *testing.T, ctx context.Context, db *gorm.DB) bool {
	t.Helper()
	var complete bool
	require.NoError(t, storagepostgres.NewRLS().WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
		var installed bool
		if err := tx.Raw(`SELECT to_regclass('public.private_memory_migration_state') IS NOT NULL`).Row().Scan(&installed); err != nil || !installed {
			return err
		}
		return tx.Raw(`SELECT EXISTS(SELECT 1 FROM private_memory_migration_state WHERE singleton AND phase='complete')`).Row().Scan(&complete)
	}))
	return complete
}

func writeStagingEvidenceSnapshot(t *testing.T, ctx context.Context, db *gorm.DB, path string) {
	t.Helper()
	snapshot := stagingImageEvidenceSnapshot{PrivateMemoryStatus: "pending"}
	if stagingPrivateMemoryComplete(t, ctx, db) {
		snapshot.PrivateMemoryStatus = "complete"
		snapshot.Evidence = stagingEvidenceFingerprints(t, ctx, db)
	}
	data, err := json.Marshal(snapshot)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}
