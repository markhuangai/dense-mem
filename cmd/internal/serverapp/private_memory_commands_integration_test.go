//go:build integration

package serverapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	testcontainerspostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

func privateCommandDatabase(t *testing.T) (*gorm.DB, *testcontainerspostgres.PostgresContainer) {
	t.Helper()
	container := startLifecyclePostgres(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, listener.Close()) })
	configureLifecycleEnvironment(t, listener.Addr().String())
	db, err := gorm.Open(gormpostgres.Open(os.Getenv("POSTGRES_DSN")), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	return db, container
}

func TestPrivateMemoryCommandsInspectFreshDatabaseWithoutStartingOrMigrating(t *testing.T) {
	t.Run("without fingerprint", func(t *testing.T) { checkFreshPrivateMemoryCommands(t, false) })
	t.Run("with fingerprint", func(t *testing.T) { checkFreshPrivateMemoryCommands(t, true) })
}

func checkFreshPrivateMemoryCommands(t *testing.T, guardFirstRun bool) {
	db, _ := privateCommandDatabase(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var output bytes.Buffer
	require.NoError(t, RunPrivateMemoryPreflight(ctx, &output))
	var report privacy.PrivateMemoryMigrationReport
	require.NoError(t, json.Unmarshal(output.Bytes(), &report))
	require.Equal(t, privacy.PrivateMemoryPlannerVersion, report.PlannerVersion)
	require.Empty(t, report.Blockers)
	require.Regexp(t, `^sha256:[a-f0-9]{64}$`, report.SourceFingerprint)
	fingerprint := report.SourceFingerprint
	guarded := []string{"--maintenance-confirmed", "--source-fingerprint", fingerprint}
	var count int
	require.NoError(t, db.Raw(`SELECT count(*) FROM pg_tables WHERE schemaname='public'`).Row().Scan(&count))
	require.Zero(t, count, "preflight must not install even migration metadata")
	for _, args := range [][]string{{"unexpected"}, {"--source-fingerprint", "invalid"}, {"--maintenance-confirmed", "--source-fingerprint", report.SourceFingerprint, "unexpected"}} {
		require.Error(t, RunPrivateMemoryMigration(ctx, args, &bytes.Buffer{}))
	}
	require.NoError(t, db.Raw(`SELECT count(*) FROM pg_tables WHERE schemaname='public'`).Row().Scan(&count))
	require.Zero(t, count, "invalid maintenance requests must not prepare schema")
	var firstArgs []string
	if guardFirstRun {
		firstArgs = guarded
	}
	output.Reset()
	require.NoError(t, RunPrivateMemoryMigration(ctx, firstArgs, &output))
	require.JSONEq(t, `{"planner_version":"private-memory.v2.7.0.1","status":"complete"}`, output.String())
	output.Reset()
	require.NoError(t, RunPrivateMemoryPreflight(ctx, &output))
	report = privacy.PrivateMemoryMigrationReport{}
	require.NoError(t, json.Unmarshal(output.Bytes(), &report))
	require.Equal(t, "complete", report.Status)
	require.Equal(t, fingerprint, report.SourceFingerprint)
	output.Reset()
	require.NoError(t, RunPrivateMemoryMigration(ctx, guarded, &output))
	require.JSONEq(t, `{"planner_version":"private-memory.v2.7.0.1","status":"complete"}`, output.String())
	stale := "sha256:" + strings.Repeat("0", 64)
	logFile, err := os.CreateTemp(t.TempDir(), "command-*.jsonl")
	require.NoError(t, err)
	func() {
		previous := os.Stderr
		os.Stderr = logFile
		defer func() { os.Stderr = previous }()
		output.Reset()
		err := RunPrivateMemoryMigration(ctx, []string{"--source-fingerprint", stale}, &output)
		require.ErrorIs(t, err, privacy.ErrPrivateMemoryMigrationBlocked)
		require.ErrorContains(t, err, "source fingerprint changed")
		require.ErrorContains(t, err, "rerun private-memory-preflight")
		require.NotContains(t, err.Error(), stale)
		require.NotContains(t, err.Error(), fingerprint)
		require.Empty(t, output.String())
	}()
	require.NoError(t, logFile.Close())
	raw, err := os.ReadFile(logFile.Name())
	require.NoError(t, err)
	require.NotContains(t, string(raw), stale)
	require.NotContains(t, string(raw), fingerprint)
	var failure map[string]any
	require.NoError(t, json.Unmarshal(raw, &failure))
	require.Equal(t, "postgres_v3_migration_failed", failure["msg"])
	require.Equal(t, "preflight", failure["stage"])
	require.Equal(t, "private_memory_migration_state", failure["object"])
	require.Equal(t, "not_started", failure["transaction_outcome"])
	require.Equal(t, "v3 private_memory_migration_state: source fingerprint changed", failure["cause"])
	require.Contains(t, failure["recovery_action"], "rerun private-memory-preflight")
	require.NoError(t, RunPrivateMemoryMigration(ctx, []string{"--source-fingerprint", report.SourceFingerprint}, &bytes.Buffer{}))
	if guardFirstRun {
		// A completed private preflight grants no authority to retire the
		// migration tables. Refusal must leave the private command usable.
		require.ErrorContains(t, RunMigrationControlRetirement(ctx), "latest migration run lacks approved detached-release retirement preflight")
		require.NoError(t, RunPrivateMemoryMigration(ctx, guarded, &bytes.Buffer{}))
		var intact bool
		require.NoError(t, db.Raw(`SELECT to_regclass('public.v2_migration_runs') IS NOT NULL
 AND NOT EXISTS (SELECT FROM goose_db_version WHERE version_id=?)`, storage.V3RetirementVersion).Row().Scan(&intact))
		require.True(t, intact)
	}
}

func TestPrivateMemoryPreflightCommandBoundsLegacyReportAndReturnsBlockers(t *testing.T) {
	db, container := privateCommandDatabase(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	source := storage.LegacyMigrationsDir()
	root := t.TempDir()
	files, err := filepath.Glob(filepath.Join(source, "*", "*.sql"))
	require.NoError(t, err)
	for _, file := range files {
		if strings.HasPrefix(filepath.Base(file), "2026101401000") || filepath.Base(file) >= "20261110010000" {
			continue
		}
		relative, err := filepath.Rel(source, file)
		require.NoError(t, err)
		destination := filepath.Join(root, "migrations", "postgres", relative)
		require.NoError(t, os.MkdirAll(filepath.Dir(destination), 0755))
		body, err := os.ReadFile(file)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(destination, body, 0600))
	}
	cwd, err := os.Getwd()
	require.NoError(t, err)
	t.Chdir(root)
	require.NoError(t, storage.RunV2Fixture(ctx, db, "preflight"))
	t.Chdir(cwd)
	team, owner := uuid.New(), uuid.New()
	var space uuid.UUID
	rls := storage.NewRLS()
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO teams(id,name) VALUES(?,'preflight command')`, team).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO actor_identities(id,kind,team_id,active) VALUES(?,'human',?,true)`, owner, team).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO team_memberships(team_id,actor_identity_id,status,maximum_grants) VALUES(?,?,'active',ARRAY['read','write'])`, team, owner).Error; err != nil {
			return err
		}
		if err := tx.Raw(`INSERT INTO memory_spaces(team_id,kind,owner_profile_id) VALUES(?,'profile_private',?) RETURNING id`, team, owner).Row().Scan(&space); err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO actor_identities(id,kind,team_id,active) SELECT md5('preflight actor:'||n)::uuid,'api_client',?,true FROM generate_series(1,1001) n`, team).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO team_memberships(team_id,actor_identity_id,status,maximum_grants) SELECT ?,md5('preflight actor:'||n)::uuid,'active',ARRAY['read','write'] FROM generate_series(1,1001) n`, team).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO ownership_aliases(team_id,legacy_owner_id,canonical_identity_id) SELECT ?,md5('preflight actor:'||n)::uuid,md5('preflight actor:'||n)::uuid FROM generate_series(1,1001) n`, team).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO knowledge_ingests(team_id,owner_profile_id,space_id,request_hash,source_summary,status) SELECT ?,md5('preflight actor:'||n)::uuid,?,'original-'||n,'private preflight content canary','completed' FROM generate_series(1,1001) n`, team, space).Error
	}))
	// Use one random psql restriction key for these snapshots so identical
	// schema, journal, sequences and rows produce identical dump bytes.
	key := strings.ReplaceAll(uuid.NewString(), "-", "")
	snapshot := func() []byte {
		t.Helper()
		const file = "/tmp/private-preflight.sql"
		code, _, err := container.Exec(ctx, []string{"pg_dump", "-U", "densemem", "-d", "densemem", "--restrict-key=" + key, "-f", file})
		require.NoError(t, err)
		require.Zero(t, code)
		r, err := container.CopyFileFromContainer(ctx, file)
		require.NoError(t, err)
		defer r.Close()
		digest := sha256.New()
		n, err := io.Copy(digest, r)
		require.NoError(t, err)
		require.Positive(t, n)
		return digest.Sum(nil)
	}
	before := snapshot()
	var output bytes.Buffer
	require.NoError(t, RunPrivateMemoryPreflight(ctx, &output))
	var report privacy.PrivateMemoryMigrationReport
	require.NoError(t, json.Unmarshal(output.Bytes(), &report))
	require.EqualValues(t, 1001, report.MappingCount)
	require.Len(t, report.Mappings, 1000)
	require.True(t, report.MappingsTruncated)
	require.Less(t, output.Len(), 512*1024)
	require.NotContains(t, output.String(), "private preflight content canary")
	require.Equal(t, before, snapshot())
	var prepared bool
	require.NoError(t, db.Raw(`SELECT to_regclass('public.private_memory_migration_state') IS NOT NULL`).Row().Scan(&prepared))
	require.False(t, prepared)
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO entity_records(team_id,entity_kind,space_id) VALUES(?,'project',?)`, team, space).Error
	}))
	blocked := snapshot()
	require.NotEqual(t, before, blocked)
	output.Reset()
	require.ErrorIs(t, RunPrivateMemoryPreflight(ctx, &output), privacy.ErrPrivateMemoryMigrationBlocked)
	require.NoError(t, json.Unmarshal(output.Bytes(), &report))
	require.NotEmpty(t, report.Blockers)
	require.NotContains(t, output.String(), "private preflight content canary")
	require.Equal(t, blocked, snapshot())
	// Neither startup nor an explicit maintenance command may turn a
	// pre-checkpoint installation into a new v3 database.
	for _, run := range []func() error{
		func() error { return RunFromEnvironment(ctx) },
		func() error { return RunMigrationControlRetirement(ctx) },
		func() error { return RunPrivateMemoryMigration(ctx, nil, &bytes.Buffer{}) },
	} {
		err := run()
		require.Equal(t, blocked, snapshot())
		require.ErrorIs(t, err, storage.ErrInvalidMigrationState)
		require.ErrorContains(t, err, "v3 preflight")
		require.NotContains(t, err.Error(), "private preflight content canary")
	}
	require.NoError(t, db.Raw(`SELECT to_regclass('public.private_memory_migration_state') IS NOT NULL`).Row().Scan(&prepared))
	require.False(t, prepared, "blocked inspection must remain read-only")
}
