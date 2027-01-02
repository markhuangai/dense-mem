//go:build integration

package serverapp

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	accesspostgres "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/observability"
	searchapp "github.com/markhuangai/dense-mem/internal/search"
	searchpg "github.com/markhuangai/dense-mem/internal/search/postgres"
	"github.com/markhuangai/dense-mem/internal/settings"
	settingspg "github.com/markhuangai/dense-mem/internal/settings/postgres"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	containerapi "github.com/moby/moby/api/types/container"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	tcnetwork "github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestRunnerSeedLogicalRestoreMigrationAndCredentialIdentity(t *testing.T) {
	t.Run("untitled_seed_restore", func(t *testing.T) {
		headingStartupToFreeze(t, []string{"Orion moved east.", "Orion moved west."}, 0, 2)
	})
	const legacyOperationLogVersion int64 = 20261201010001
	// Exercise lost responses and resumption through the current MCP writer.
	f := newRunnerServiceFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	manifest := f.manifest
	manifest.ImportWorkers, manifest.Dataset, manifest.RegistryHash, manifest.BaseRelease, manifest.SourceRevision = 1, "synthetic", strings.Repeat("a", 64), "v2.8.1-rc.5", strings.Repeat("b", 40)
	manifest.SeedDir, manifest.ModelDeadline = t.TempDir(), time.Now().Add(time.Minute)
	manifest.RunID = "seed-roundtrip"
	f.native.Client.Capture = runnerSeedCapture(t)
	f.provider.failures = 0
	corpus := []evalharness.CorpusItem{{SourceDocID: "seed-document", Content: "Project Alpha stores durable memory in PostgreSQL."}}
	originalClient := f.native.Client.Client
	transport := originalClient.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	discarded := false
	f.native.Client.Client = &http.Client{Transport: seedRoundTripper(func(req *http.Request) (*http.Response, error) {
		response, err := transport.RoundTrip(req)
		if err != nil || discarded || req.Header.Get("Mcp-Name") != "remember" || response.StatusCode != http.StatusOK {
			return response, err
		}
		_, err = io.Copy(io.Discard, response.Body)
		closeErr := response.Body.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
		discarded = true
		return nil, io.ErrUnexpectedEOF
	})}
	seed, err := evalharness.Prepare(ctx, manifest, corpus, f.native.Client, f.native)
	require.NoError(t, err)
	f.native.Client.Client = originalClient
	require.True(t, discarded, "the test loses the completed Remember response before the importer reads it")
	require.Equal(t, 1, f.provider.calls, "the identical retry replays the committed row")
	wrongScope := seed.Scope
	wrongScope.SpaceID = uuid.NewString()
	manifest.ResumeScope = &wrongScope
	_, err = evalharness.Prepare(ctx, manifest, corpus, f.native.Client, f.native)
	require.ErrorContains(t, err, "checkpoint database scope differs")
	require.Equal(t, 1, f.provider.calls, "a different scope must not dispatch provider work")
	pinnedScope := seed.Scope
	manifest.ResumeScope = &pinnedScope
	changed := append([]evalharness.CorpusItem(nil), corpus...)
	changed[0].Metadata = map[string]any{"altered": true}
	_, err = evalharness.Prepare(ctx, manifest, changed, f.native.Client, f.native)
	require.ErrorContains(t, err, "checkpoint receipt differs from the original Remember request")
	require.Equal(t, 1, f.provider.calls, "a changed request must not dispatch provider work")
	corpus = append(corpus, evalharness.CorpusItem{SourceDocID: "unfinished-document", Content: "The library opens on Sunday."})
	seed, err = evalharness.Prepare(ctx, manifest, corpus, f.native.Client, f.native)
	require.NoError(t, err)
	require.Equal(t, 2, f.provider.calls, "resume imports only the uncommitted row")
	require.Equal(t, 2, seed.CorpusRows)
	_, err = evalharness.Prepare(ctx, manifest, corpus, f.native.Client, f.native)
	require.NoError(t, err)
	require.Equal(t, 2, f.provider.calls, "a completed checkpoint can export without Remember calls")
	// Export the completed submissions from the historical schema, without
	// dispatching any v3 writes to the database awaiting upgrade.
	live := f
	f = newRunnerServiceFixtureAtMigration(t, "seed")
	f.native.Client.Capture = runnerSeedCapture(t)
	key := "dm_seed_fixed_credential_identity_canary_782"
	hash, err := crypto.HashKey(key)
	require.NoError(t, err)
	fixtureRLS := storagepostgres.NewRLS()
	require.NoError(t, fixtureRLS.WithSystemTx(ctx, f.admin, func(tx *gorm.DB) error {
		result := tx.Exec(`UPDATE credentials SET key_hash=?,key_prefix=?,key_suffix=?,updated_at=clock_timestamp()
			WHERE team_id=?::uuid AND id=?::uuid AND kind='api_key'`, hash, crypto.GetKeyPrefix(key), crypto.GetKeySuffix(key), f.native.Scope.TeamID, f.native.Scope.CredentialID)
		if result.Error != nil {
			return result.Error
		}
		require.EqualValues(t, 1, result.RowsAffected)
		return nil
	}))
	credential, err := testfixture.LegacyCredential(ctx, f.admin, fixtureRLS, uuid.MustParse(f.native.Scope.TeamID), uuid.MustParse(f.native.Scope.CredentialID))
	require.NoError(t, err)
	seedHistoricalRunnerCheckpoint(t, live, f, credential, corpus)
	legacyScope := f.native.Scope
	manifest.ResumeScope = &legacyScope
	manifest.SeedDir, manifest.ModelDeadline = t.TempDir(), time.Now().Add(time.Minute)
	seed, err = evalharness.Prepare(ctx, manifest, corpus, f.native.Client, f.native)
	require.NoError(t, err)
	require.Zero(t, f.provider.calls, "the historical checkpoint must already be complete")
	manifest.ResumeScope = nil
	const validationVersion = storagepostgres.PublicBaseURLCutoverVersion
	require.Equal(t, legacyOperationLogVersion, seed.SchemaVersion)
	var applied bool
	_, err = f.native.DB.ExecContext(ctx, "INSERT INTO operation_logs(severity,severity_rank,message) VALUES ('DEBUG',10,$1)", "seed-provider-credential-canary-782")
	require.NoError(t, err)
	sourceDSN := f.admin.Dialector.(*gormpostgres.Dialector).Config.DSN
	checkpoint := func(pool *sql.DB, database string) {
		// pgx.Config.ConnString still names the original database after a clone.
		target, err := url.Parse(sourceDSN)
		require.NoError(t, err)
		target.Path, target.RawPath = "/"+database, ""
		require.NoError(t, storagepostgres.RunV2SQLFixture(ctx, pool, target.String(), "checkpoint"))
	}
	config, err := pgx.ParseConfig(sourceDSN)
	require.NoError(t, err)
	capture := f.native.Client.Capture
	capture.Protector = evalharness.NewRunnerCredentialProtector(key, config.Password)
	client, runPostgres := seedPostgresClient(t, ctx, config, capture)
	runPostgres("pg_dump", "--file=/tmp/upgrade-backup.dump", "--format=custom", "--no-owner", "--no-privileges")
	backupEntries := strings.Split(runPostgres("pg_restore", "--list", "/tmp/upgrade-backup.dump"), "\n")
	backupSpaces := 0
	for index, entry := range backupEntries {
		if strings.Contains(entry, " TABLE DATA public memory_spaces ") {
			backupEntries[index] = ";" + entry
			backupSpaces++
		}
	}
	require.Equal(t, 1, backupSpaces)
	require.NoError(t, client.CopyToContainer(ctx, []byte(strings.Join(backupEntries, "\n")), "/tmp/upgrade-backup.list", 0600))
	rehearsalTarget := "upgrade_rehearsal_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = f.native.DB.ExecContext(ctx, `CREATE DATABASE "`+rehearsalTarget+`" TEMPLATE template0`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, dropErr := f.native.DB.Exec(`DROP DATABASE "` + rehearsalTarget + `" WITH (FORCE)`)
		require.NoError(t, dropErr)
	})
	rehearsalCommand := []string{"pg_restore", "--dbname", rehearsalTarget, "--no-owner", "--no-privileges", "--exit-on-error", "--jobs=2"}
	runPostgres(append(append([]string{}, rehearsalCommand...), "--section=pre-data", "--clean", "--if-exists", "/tmp/upgrade-backup.dump")...)
	runPostgres(append(append([]string{}, rehearsalCommand...), "--data-only", "--schema=public", "--table=memory_spaces", "/tmp/upgrade-backup.dump")...)
	runPostgres(append(append([]string{}, rehearsalCommand...), "--section=data", "--section=post-data", "--use-list=/tmp/upgrade-backup.list", "/tmp/upgrade-backup.dump")...)
	rehearsalConfig := config.Copy()
	rehearsalConfig.Database = rehearsalTarget
	rehearsalDB := stdlib.OpenDB(*rehearsalConfig)
	t.Cleanup(func() { require.NoError(t, rehearsalDB.Close()) })
	var backupLogCount, backupEvidenceCount int
	require.NoError(t, rehearsalDB.QueryRowContext(ctx, "SELECT count(*) FROM operation_logs WHERE message=$1", "seed-provider-credential-canary-782").Scan(&backupLogCount))
	require.Equal(t, 1, backupLogCount)
	require.NoError(t, rehearsalDB.QueryRowContext(ctx, "SELECT count(*) FROM evidence_fragments").Scan(&backupEvidenceCount))
	require.Positive(t, backupEvidenceCount)
	privileges, err := os.ReadFile("../../../tests/eval/scripts/restore-seed-privileges.sql")
	require.NoError(t, err)
	checkpoint(rehearsalDB, rehearsalTarget)
	require.ErrorContains(t, storagepostgres.NewMigratorWithDB(rehearsalDB).RunUp(ctx), "dense_mem_active_space_generation")
	_, err = rehearsalDB.ExecContext(ctx, string(privileges))
	require.NoError(t, err)
	require.NoError(t, storagepostgres.NewMigratorWithDB(rehearsalDB).RunUp(ctx))
	require.NoError(t, storagepostgres.ValidateStartupMigrationState(ctx, rehearsalDB, storagepostgres.MigrationsDir()))
	var migratedLogCount int
	require.NoError(t, rehearsalDB.QueryRowContext(ctx, "SELECT count(*) FROM operation_logs WHERE message=$1", "seed-provider-credential-canary-782").Scan(&migratedLogCount))
	require.Equal(t, backupLogCount, migratedLogCount)
	var securedSessions, correlationIndex bool
	require.NoError(t, rehearsalDB.QueryRowContext(ctx, `SELECT relrowsecurity AND relforcerowsecurity FROM pg_class WHERE oid='public.control_token_sessions'::regclass`).Scan(&securedSessions))
	require.True(t, securedSessions)
	require.NoError(t, rehearsalDB.QueryRowContext(ctx, `SELECT indisvalid FROM pg_index WHERE indexrelid='public.operation_logs_correlation_timestamp_idx'::regclass`).Scan(&correlationIndex))
	require.True(t, correlationIndex)

	runPostgres("pg_dump", "--file=/tmp/seed.dump", "--format=custom", "--no-owner", "--no-privileges", "--exclude-table-data-and-children=public.operation_logs", "--exclude-table-data=public.remember_attempt_diagnostics", "--exclude-table-data=public.remember_invocation_diagnostics", "--exclude-table-data=public.remember_failure_artifacts")
	dump, err := client.CopyFileFromContainer(ctx, "/tmp/seed.dump")
	require.NoError(t, err)
	dumpPath := filepath.Join(manifest.SeedDir, "database.dump")
	file, err := os.OpenFile(dumpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	require.NoError(t, err)
	_, err = io.Copy(file, dump)
	readCloseErr, writeCloseErr := dump.Close(), file.Close()
	require.NoError(t, err)
	require.NoError(t, readCloseErr)
	require.NoError(t, writeCloseErr)
	seed.DumpHash, err = evalharness.FileHash(dumpPath)
	require.NoError(t, err)
	info, err := os.Stat(dumpPath)
	require.NoError(t, err)
	seed.DumpBytes = info.Size()
	body, err := json.Marshal(seed)
	require.NoError(t, err)
	seedPath := filepath.Join(manifest.SeedDir, "seed.json")
	require.NoError(t, os.WriteFile(seedPath, body, 0600))
	restoredDB, restored := restoreRunnerDump(t, ctx, f, config, client, runPostgres)
	require.NoError(t, restoredDB.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM goose_db_version WHERE version_id=$1 AND is_applied)", validationVersion).Scan(&applied))
	require.False(t, applied, "the restored seed must require the supported startup migration")
	_, err = restoredDB.ExecContext(ctx, string(privileges))
	require.NoError(t, err)
	checkpoint(restoredDB, config.Database)
	// Restore verification reserves ordinary and heading repair before startup.
	_, err = restoredDB.ExecContext(ctx, strings.ReplaceAll(evalharness.HeadingGuardSQL, "GRANT USAGE ON SCHEMA eval_guard TO eval_runtime;", ""))
	require.NoError(t, err)
	_, err = restoredDB.ExecContext(ctx, "ALTER TABLE heading_maintenance DISABLE TRIGGER heading_admission")
	require.NoError(t, err)
	require.ErrorIs(t, storagepostgres.NewMigratorWithDB(restoredDB).RunUp(ctx), storagepostgres.ErrInvalidMigrationState)
	_, err = restoredDB.ExecContext(ctx, "ALTER TABLE heading_maintenance ENABLE TRIGGER heading_admission")
	require.NoError(t, err)
	require.NoError(t, storagepostgres.NewMigratorWithDB(restoredDB).RunUp(ctx))
	require.NoError(t, storagepostgres.ValidateStartupMigrationState(ctx, restoredDB, storagepostgres.MigrationsDir()))
	for _, table := range []string{"operation_logs", "remember_attempt_diagnostics", "remember_invocation_diagnostics", "remember_failure_artifacts"} {
		var count int
		require.NoError(t, restoredDB.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&count))
		require.Zero(t, count)
	}
	require.NoError(t, restoredDB.QueryRowContext(ctx, "SELECT is_applied FROM goose_db_version WHERE version_id=$1 ORDER BY id DESC LIMIT 1", validationVersion).Scan(&applied))
	require.True(t, applied)
	loaded, err := accesspostgres.NewCredentialRepository(restored, storagepostgres.NewRLS(), nil).GetActiveByPrefix(ctx, crypto.GetKeyPrefix(key))
	require.NoError(t, err)
	require.NotNil(t, loaded)
	require.Equal(t, credential.ID, loaded.ID)
	require.Equal(t, credential.MembershipID, loaded.MembershipID)
	require.Equal(t, credential.MemorySpaceID, loaded.MemorySpaceID)
	require.True(t, crypto.VerifyKey(key, loaded.KeyHash))
	require.False(t, crypto.VerifyKey("wrong-seed-key", loaded.KeyHash))
	rls := storagepostgres.NewRLS()
	restoredSettings := settings.NewAppConfigService(settingspg.NewAppConfigRepository(restored, rls), nil)
	restoredControl := runnerControlServer(t, restoredSettings, searchapp.NewSearchConvergenceService(
		searchpg.NewStore(restored, rls), searchpg.NewStore(restored, rls),
	))
	native := *f.native
	native.DB, native.ControlURL = restoredDB, restoredControl.URL
	beforeCalls := f.provider.calls
	_, _, _, cleanObservation, err := evalharness.VerifySeed(ctx, manifest, corpus, f.native.Client, &native)
	require.NoError(t, err)
	require.Equal(t, seed.CanonicalHash, cleanObservation.CanonicalHash, "heading migration must preserve the populated legacy receipt")
	require.True(t, cleanObservation.GroupingPaused)
	require.Equal(t, beforeCalls, f.provider.calls, "restoring and verifying a seed performs no Remember provider work")
	require.Equal(t, seed.Scope, native.Scope)
	setRestoredGrouping := func(value string) {
		t.Helper()
		err := rls.WithSystemTx(ctx, restored, func(tx *gorm.DB) error {
			return tx.Exec("UPDATE app_config SET value=? WHERE key='EQUIVALENCE_MAINTENANCE_ENABLED'", value).Error
		})
		require.NoError(t, err)
	}
	setRestoredGrouping("true")
	_, _, _, restoredObservation, err := evalharness.VerifySeed(ctx, manifest, corpus, f.native.Client, &native)
	require.ErrorContains(t, err, "disabled, paused and idle Evidence grouping")
	require.True(t, restoredObservation.GroupingEnabled)
	_, _, _, sourceObservation, err := evalharness.VerifySeed(ctx, manifest, corpus, f.native.Client, f.native)
	require.NoError(t, err)
	require.False(t, sourceObservation.GroupingEnabled)
	setRestoredGrouping("false")
	claimedSkip := seed
	claimedSkip.AISecurityReview = "skipped"
	claimedBody, err := json.Marshal(claimedSkip)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(seedPath, claimedBody, 0600))
	_, _, _, _, err = evalharness.VerifySeed(ctx, manifest, corpus, f.native.Client, &native)
	require.ErrorContains(t, err, "seed assessment provenance differs")
	require.NoError(t, os.WriteFile(seedPath, body, 0600))
	// Keep the projection converged so VerifySeed must detect the changed vector through its fingerprint.
	changedVector := "[" + strings.TrimSuffix(strings.Repeat("0.5,", manifest.EmbeddingDimensions), ",") + "]"
	require.NoError(t, storagepostgres.NewRLS().WithSystemTx(ctx, restored, func(tx *gorm.DB) error {
		result := tx.Exec(`UPDATE search_documents SET embedding=?::vector WHERE team_id=? AND search_state='current'`, changedVector, native.Scope.TeamID)
		require.Positive(t, result.RowsAffected)
		return result.Error
	}))
	incompatibleSearch, err := native.SearchFingerprint(ctx)
	require.NoError(t, err)
	require.NotEqual(t, seed.SearchHash, incompatibleSearch)
	_, _, _, observation, err := evalharness.VerifySeed(ctx, manifest, corpus, f.native.Client, &native)
	require.ErrorContains(t, err, "restored search state changed; rebuild the seed")
	require.NoError(t, evalharness.NativeReady(observation, manifest))
	require.Equal(t, seed.CanonicalHash, observation.CanonicalHash)
	require.Equal(t, beforeCalls, f.provider.calls, "an incompatible seed must not trigger Remember provider work")
	afterRejection, err := native.SearchFingerprint(ctx)
	require.NoError(t, err)
	require.Equal(t, incompatibleSearch, afterRejection, "verification must reject incompatible search data without repairing it")
	seed.Dataset = "wrong-dataset"
	body, err = json.Marshal(seed)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(seedPath, body, 0600))
	_, _, _, _, err = evalharness.VerifySeed(ctx, manifest, corpus, f.native.Client, &native)
	require.ErrorContains(t, err, "dataset")
	seed.Dataset = manifest.Dataset
	seed.Scope.OwnerID = uuid.NewString()
	body, err = json.Marshal(seed)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(seedPath, body, 0600))
	_, _, _, _, err = evalharness.VerifySeed(ctx, manifest, corpus, f.native.Client, &native)
	require.ErrorContains(t, err, "scope differs")
}

// Preserve the actual request hashes and public receipts, including the item
// and occurrence IDs that checkpoint recovery validates against the corpus.
func seedHistoricalRunnerCheckpoint(t *testing.T, live, legacy *runnerServiceFixture, key *domain.Credential, corpus []evalharness.CorpusItem) {
	t.Helper()
	rls := storagepostgres.NewRLS()
	for _, doc := range corpus {
		var item storagepostgres.LegacyEvidenceItem
		var receipt, contract string
		require.NoError(t, rls.WithSystemTx(t.Context(), live.admin, func(tx *gorm.DB) error {
			return tx.Raw(`SELECT a.attempt_id, s.source_item_id, f.fragment_id, a.idempotency_key,
 a.request_hash, f.source_type, f.metadata::text, a.public_result::text, a.contract_version
 FROM remember_attempts a JOIN remember_submitted_items s ON s.team_id=a.team_id AND s.ingest_id=a.attempt_id
 JOIN evidence_fragments f ON f.team_id=a.team_id AND f.ingest_id=a.attempt_id
 WHERE a.team_id=? AND a.outcome='completed' AND a.idempotency_key=? AND f.content=?`,
				live.native.Scope.TeamID, "eval:"+doc.SourceDocID, doc.Content).Row().Scan(
				&item.Ingest, &item.Item, &item.Fragment, &item.IdempotencyKey, &item.RequestHash, &item.SourceType, &item.Metadata, &receipt, &contract)
		}))
		item.Seed(t, legacy.admin, key, domain.MemorySpaceTeamShared, doc.Content)
		require.NoError(t, rls.WithSystemTx(t.Context(), legacy.admin, func(tx *gorm.DB) error {
			return tx.Exec(`INSERT INTO remember_attempts(team_id,attempt_id,owner_profile_id,space_id,space_generation,
 idempotency_key,request_hash,contract_version,outcome,public_result,evidence_count,document_count,completed_at)
 VALUES(?,?,?,?,?,?,?,?,'completed',?::jsonb,1,1,now())`, key.TeamID, item.Ingest, key.OwnerID, key.TeamSharedSpaceID,
				key.TeamSharedSpaceGeneration, item.IdempotencyKey, item.RequestHash, contract, receipt).Error
		}))
	}
}

type seedRoundTripper func(*http.Request) (*http.Response, error)

func (f seedRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func runnerSeedCapture(t *testing.T) *evalharness.Capture {
	t.Helper()
	return &evalharness.Capture{RunID: "seed-test", Logger: slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelDebug})), Protector: observability.NewCredentialProtector("dm_seed_fixed_credential_identity_canary_782")}
}

func runnerSealSyntheticSeed(t *testing.T, directory string, seed evalharness.SeedMetadata) evalharness.SeedMetadata {
	t.Helper()
	dump := []byte("synthetic checksum fixture; PostgreSQL serialization is covered by the logical restore regression")
	file := filepath.Join(directory, "database.dump")
	require.NoError(t, os.WriteFile(file, dump, 0600))
	var err error
	seed.DumpHash, err = evalharness.FileHash(file)
	require.NoError(t, err)
	seed.DumpBytes = int64(len(dump))
	body, err := json.Marshal(seed)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(directory, "seed.json"), body, 0600))
	return seed
}

func seedPostgresClient(t *testing.T, ctx context.Context, config *pgx.ConnConfig, capture *evalharness.Capture) (testcontainers.Container, func(...string) string) {
	t.Helper()
	options := []testcontainers.ContainerCustomizer{
		testcontainers.WithLabels(testfixture.PrecheckLabels()),
		testcontainers.WithEntrypoint("sleep"), testcontainers.WithCmd("300"),
		testcontainers.WithEnv(map[string]string{"PGHOST": config.Host, "PGPORT": fmt.Sprint(config.Port), "PGDATABASE": config.Database, "PGUSER": config.User, "PGPASSWORD": config.Password}),
		testcontainers.WithWaitStrategy(wait.ForExec([]string{"true"}).WithStartupTimeout(time.Minute)),
	}
	if network := os.Getenv("DENSE_MEM_CI_PRECHECK_NETWORK"); network != "" {
		options = append(options, tcnetwork.WithNetworkName(nil, network))
	} else {
		options = append(options, testcontainers.WithHostConfigModifier(func(host *containerapi.HostConfig) { host.NetworkMode = "host" }))
	}
	client, err := testcontainers.Run(ctx, evalharness.PostgresImage, options...)
	require.Empty(t, capture.ProtectError(err))
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		require.Empty(t, capture.ProtectError(client.Terminate(cleanup)))
	})
	runPostgres := func(arguments ...string) string {
		exitCode, output, err := client.Exec(ctx, arguments, tcexec.Multiplexed())
		require.Empty(t, capture.ProtectError(err))
		details, err := io.ReadAll(io.LimitReader(output, (1<<20)+1))
		require.Empty(t, capture.ProtectError(err))
		require.LessOrEqual(t, len(details), 1<<20, "PostgreSQL command diagnostics exceeded capture bounds")
		require.Zero(t, exitCode, capture.ProtectError(fmt.Errorf("%s: %s", arguments[0], details)))
		return string(details)
	}

	return client, runPostgres
}

func restoreRunnerDump(t *testing.T, ctx context.Context, f *runnerServiceFixture, config *pgx.ConnConfig, client testcontainers.Container, runPostgres func(...string) string) (*sql.DB, *gorm.DB) {
	t.Helper()
	target := "seed_restore_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	require.NoError(t, f.native.DB.PingContext(ctx))
	_, err := f.native.DB.ExecContext(ctx, `CREATE DATABASE "`+target+`" TEMPLATE template0`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, dropErr := f.native.DB.Exec(`DROP DATABASE "` + target + `" WITH (FORCE)`)
		require.NoError(t, dropErr)
	})
	entries := strings.Split(runPostgres("pg_restore", "--list", "/tmp/seed.dump"), "\n")
	spaces := 0
	for index, entry := range entries {
		if strings.Contains(entry, " TABLE DATA public memory_spaces ") {
			entries[index] = ";" + entry
			spaces++
		}
	}
	require.Equal(t, 1, spaces)
	require.NoError(t, client.CopyToContainer(ctx, []byte(strings.Join(entries, "\n")), "/tmp/seed-restore.list", 0600))
	command := []string{"pg_restore", "--dbname", target, "--no-owner", "--no-privileges", "--exit-on-error", "--jobs=2"}
	runPostgres(append(append([]string{}, command...), "--section=pre-data", "--clean", "--if-exists", "/tmp/seed.dump")...)
	runPostgres(append(append([]string{}, command...), "--data-only", "--schema=public", "--table=memory_spaces", "/tmp/seed.dump")...)
	runPostgres(append(append([]string{}, command...), "--section=data", "--section=post-data", "--use-list=/tmp/seed-restore.list", "/tmp/seed.dump")...)
	config.Database = target
	restoredDB := stdlib.OpenDB(*config)
	t.Cleanup(func() { require.NoError(t, restoredDB.Close()) })
	restored, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: restoredDB}), &gorm.Config{})
	require.NoError(t, err)
	var restoredDatabase string
	require.NoError(t, restoredDB.QueryRowContext(ctx, "SELECT current_database()").Scan(&restoredDatabase))
	require.Equal(t, target, restoredDatabase)

	return restoredDB, restored
}
