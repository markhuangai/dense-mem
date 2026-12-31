//go:build integration

package migrationapp

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/operations"
	operationspg "github.com/markhuangai/dense-mem/internal/operations/postgres"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/stretchr/testify/require"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"gorm.io/gorm"
)

type schemaCluster struct {
	admin     *gorm.DB
	dsn       string
	container *tcpostgres.PostgresContainer
}

func newSchemaCluster(t *testing.T) schemaCluster {
	t.Helper()
	admin, dsn, container := openMigrationContainer(t)
	require.NoError(t, admin.Exec(`CREATE ROLE schema_owner LOGIN PASSWORD 'schema-fixture' NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS`).Error)
	return schemaCluster{admin, dsn, container}
}

func (s schemaCluster) command(t *testing.T, args ...string) {
	t.Helper()
	code, output, err := s.container.Exec(t.Context(), args)
	require.NoError(t, err)
	body, err := io.ReadAll(output)
	require.NoError(t, err)
	require.Zerof(t, code, "%s: %s", args[0], body)
}

func (s schemaCluster) open(t *testing.T, name, restore string) *gorm.DB {
	t.Helper()
	require.Regexp(t, `^[a-z][a-z0-9_]+$`, name)
	require.NoError(t, s.admin.Exec("CREATE DATABASE "+name+" TEMPLATE template0").Error)
	require.NoError(t, s.admin.Exec("GRANT CONNECT,CREATE,TEMPORARY ON DATABASE "+name+" TO schema_owner").Error)
	psql := []string{"psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-U", "testuser", "-d", name}
	if restore != "" {
		s.command(t, append(psql, "-f", restore)...)
	} else {
		s.command(t, append(psql, "-c", "CREATE EXTENSION pgcrypto; CREATE EXTENSION vector; GRANT USAGE,CREATE ON SCHEMA public TO schema_owner")...)
	}
	return s.connect(t, name, "schema_owner")
}

func (s schemaCluster) connect(t *testing.T, name, role string) *gorm.DB {
	t.Helper()
	dsn, err := url.Parse(s.dsn)
	require.NoError(t, err)
	dsn.Path = "/" + name
	dsn.User = url.UserPassword(role, "schema-fixture")
	db, err := storage.Open(t.Context(), migrationProgressTestConfig{dsn.String()})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	var restricted bool
	require.NoError(t, db.Raw(`SELECT NOT (rolsuper OR rolcreatedb OR rolcreaterole OR rolreplication OR rolbypassrls)
 AND pg_get_userbyid(d.datdba)<>current_user AND current_user=?
 AND (SELECT extversion FROM pg_extension WHERE extname='vector')='0.8.2'
 AND current_setting('server_version_num')::int/10000=18
 FROM pg_roles r JOIN pg_database d ON d.datname=current_database() WHERE r.rolname=current_user`, role).Row().Scan(&restricted))
	require.True(t, restricted)
	return db
}

func (s schemaCluster) dump(t *testing.T, name, kind string) (string, string) {
	t.Helper()
	file := "/tmp/" + name + kind + ".sql"
	s.command(t, "pg_dump", "-U", "testuser", "-d", name, kind, "-f", file)
	r, err := s.container.CopyFileFromContainer(t.Context(), file)
	require.NoError(t, err)
	defer r.Close()
	data, err := io.ReadAll(r)
	require.NoError(t, err)
	nonces := regexp.MustCompile(`(?m)^\\(un)?restrict ([a-zA-Z0-9]+)$`).FindAllStringSubmatch(string(data), -1)
	require.Len(t, nonces, 2)
	require.Empty(t, nonces[0][1])
	require.Equal(t, "un", nonces[1][1])
	require.Equal(t, nonces[0][2], nonces[1][2])
	require.Equal(t, 2, strings.Count(string(data), nonces[0][2]))
	return file, strings.ReplaceAll(string(data), nonces[0][2], "NONCE")
}

func schemaDiff(t *testing.T, expected, actual string) string {
	t.Helper()
	dir := t.TempDir()
	a, b := filepath.Join(dir, "reference"), filepath.Join(dir, "candidate")
	require.NoError(t, os.WriteFile(a, []byte(expected), 0600))
	require.NoError(t, os.WriteFile(b, []byte(actual), 0600))
	out, err := exec.CommandContext(t.Context(), "diff", "-u", a, b).CombinedOutput()
	if err != nil {
		var exit *exec.ExitError
		require.True(t, errors.As(err, &exit) && exit.ExitCode() == 1, "%v", err)
		require.NotEmpty(t, out)
	}
	return string(out)
}

//go:embed operation_log_horizon_test.sql
var partitionHorizonSQL string

// Map only confirmed identifiers (including their generated child objects)
// and exact partition bounds. Schema-only copies use their source's mapping
// because the dump deliberately omits Goose rows.
func checkPartitions(t *testing.T, db *gorm.DB) *strings.Replacer {
	t.Helper()
	var days []struct{ Name, Bounds string }
	require.NoError(t, db.Raw(partitionHorizonSQL).Scan(&days).Error)
	require.Len(t, days, 8, "expected the default partition and setup UTC days 0..7")
	var pairs []string
	for i, day := range days {
		pairs = append(pairs, day.Name, fmt.Sprintf("operation_logs_pDAY%d", i),
			day.Bounds, fmt.Sprintf("FOR VALUES FROM (DAY%d) TO (DAY%d)", i, i+1))
	}
	return strings.NewReplacer(pairs...)
}

func checkStartup(t *testing.T, db *gorm.DB) *strings.Replacer {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), migrationTestOperationTimeout)
	defer cancel()
	require.NoError(t, storage.ValidateSinglePrimaryTopology(ctx, db))
	logs := newProgressLog(t)
	require.NoError(t, runLegacyUp(ctx, db, migrationTestOperationTimeout, logs.logger))
	require.True(t, progressHas(t, logs, "postgres migrations completed", ""))
	pool, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, storage.ValidateLegacyStartupMigrationState(ctx, pool, storage.LegacyMigrationsDir()))
	require.NoError(t, storage.CheckPGVectorExtension(ctx, db))
	var compatible bool
	require.NoError(t, storage.NewRLS().WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT status='compatible' AND version='dense-mem.v2.6.1.cutover.v1' FROM v2_compatibility_markers WHERE marker_kind='v2_cutover' ORDER BY created_at DESC, marker_id DESC LIMIT 1`).Row().Scan(&compatible)
	}))
	require.True(t, compatible)
	return checkPartitions(t, db)
}

type schemaSnapshot struct {
	days                                               *strings.Replacer
	file, dump, catalog, restoredDump, restoredCatalog string
}

// PG18 reparses nested ANDs and array casts and generates NOT NULL
// constraint names on restore. Compare live with live and restore with
// independent restore, without erasing any of those differences.
func (s schemaCluster) captureSchema(t *testing.T, name string, db *gorm.DB, days *strings.Replacer) schemaSnapshot {
	t.Helper()
	file, dump := s.dump(t, name, "--schema-only")
	restored := s.open(t, name+"_restore", file)
	_, copyDump := s.dump(t, name+"_restore", "--schema-only")
	return schemaSnapshot{days: days, file: file, dump: dump, catalog: schemaCatalog(t, db),
		restoredDump: copyDump, restoredCatalog: schemaCatalog(t, restored)}
}

func (want schemaSnapshot) compare(t *testing.T, got schemaSnapshot) {
	t.Helper()
	for _, pair := range [][2]string{
		{want.dump, got.dump}, {want.catalog, got.catalog},
		{want.restoredDump, got.restoredDump}, {want.restoredCatalog, got.restoredCatalog},
	} {
		require.Empty(t, schemaDiff(t, want.days.Replace(pair[0]), got.days.Replace(pair[1])))
	}
}

func TestPostgresSchemaEquivalence(t *testing.T) {
	s := newSchemaCluster(t)
	db := s.open(t, "reference", "")
	reference := checkStartup(t, db)
	want := s.captureSchema(t, "reference", db, reference)
	_, data := s.dump(t, "reference", "--data-only")
	t.Run("fresh", func(t *testing.T) {
		assertDefaultsAndReceipts(t, db, "", 174)
		checkStartup(t, db)
		_, restart := s.dump(t, "reference", "--data-only")
		require.Empty(t, schemaDiff(t, data, restart))
		require.Empty(t, schemaDiff(t, want.catalog, schemaCatalog(t, db)))
		s.verifyAdjacentDays(t, reference, want.file, want.restoredDump, want.restoredCatalog)
	})
	for _, name := range []string{"v280", "v281"} {
		t.Run(name, func(t *testing.T) {
			upgraded := s.open(t, name, "")
			m, err := storage.NewLegacyMigrator(upgraded)
			require.NoError(t, err)
			require.NoError(t, m.PrepareEvidenceOnlyMigration(t.Context()))
			seedProgressMigration(t, upgraded, 2, 0)
			require.NoError(t, m.RunUpThroughEvidenceOnly(t.Context()))
			seedFeatureStorageProgress(t, upgraded, 2)
			fixture := seedSchemaData(t, upgraded)
			spans := name == "v281"
			if spans {
				require.NoError(t, m.RunUpTo(t.Context(), topicUpgradeV281))
				seedOriginalSpans(t, upgraded)
			}
			snap := preservedData(t, upgraded, spans)
			days := checkStartup(t, upgraded)
			assertDefaultsAndReceipts(t, upgraded, "https://example.org/dense", 174)
			require.Equal(t, snap, preservedData(t, upgraded, spans))
			want.compare(t, s.captureSchema(t, name, upgraded, days))
			_, after := s.dump(t, name, "--data-only")
			checkStartup(t, upgraded)
			_, restart := s.dump(t, name, "--data-only")
			require.Empty(t, schemaDiff(t, after, restart))
			fixture.verifyStoredData(t, upgraded, false)
			// The archived installer produces the input to v3. Only v3 serves requests.
			v3Startup(t, upgraded, domain.V3Upgrade)
			fixture.verifyV3(t, upgraded)
			require.Equal(t, snap, preservedData(t, upgraded, spans))
		})
	}
	for _, name := range []string{"extra_index", "changed_policy", "invalid_index", "schema_only"} {
		t.Run(name, func(t *testing.T) {
			restored := s.open(t, name, want.file)
			_, copyDump := s.dump(t, name, "--schema-only")
			require.Empty(t, schemaDiff(t, want.restoredDump, copyDump))
			require.Empty(t, schemaDiff(t, want.restoredCatalog, schemaCatalog(t, restored)))
			switch name {
			case "extra_index":
				require.NoError(t, restored.Exec("CREATE INDEX unexpected ON teams(name)").Error)
			case "changed_policy":
				require.NoError(t, restored.Exec("ALTER POLICY remember_submitted_items_select ON remember_submitted_items USING (false)").Error)
			case "invalid_index":
				require.NoError(t, restored.Exec("INSERT INTO goose_db_version(version_id,is_applied) VALUES(0,true),(0,true)").Error)
				require.ErrorContains(t, restored.Exec("CREATE UNIQUE INDEX CONCURRENTLY damaged ON goose_db_version(version_id)").Error, "23505")
				require.Regexp(t, `"index", "damaged", .*?, false, false, true,`, schemaDiff(t, want.restoredCatalog, schemaCatalog(t, restored)))
				return
			case "schema_only":
				_, before := s.dump(t, name, "--data-only")
				require.ErrorIs(t, runLegacyUp(t.Context(), restored, time.Minute, newProgressLog(t).logger), storage.ErrInvalidMigrationState)
				pool, err := restored.DB()
				require.NoError(t, err)
				require.ErrorIs(t, storage.ValidateLegacyStartupMigrationState(t.Context(), pool, storage.LegacyMigrationsDir()), storage.ErrInvalidMigrationState)
				_, err = operations.ClassifyAuthority(t.Context(), operationspg.NewAuthorityRepository(restored, storage.NewRLS()))
				require.ErrorIs(t, err, operations.ErrAuthorityBlocked)
				_, after := s.dump(t, name, "--data-only")
				require.Empty(t, schemaDiff(t, before, after))
				require.Empty(t, schemaDiff(t, want.restoredCatalog, schemaCatalog(t, restored)))
				return
			}
			_, modified := s.dump(t, name, "--schema-only")
			require.NotEmpty(t, schemaDiff(t, want.restoredDump, modified))
			require.NotEmpty(t, schemaDiff(t, want.restoredCatalog, schemaCatalog(t, restored)))
		})
	}
}

func schemaCatalog(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var lines []string
	require.NoError(t, db.Raw(schemaCatalogSQL).Scan(&lines).Error)
	require.NotEmpty(t, lines)
	return fmt.Sprintln(strings.Join(lines, "\n"))
}

// Roll a disposable schema-only clone back one UTC day. A restart on the
// following day must still recognize the original setup interval.
func (s schemaCluster) verifyAdjacentDays(t *testing.T, reference *strings.Replacer, file, dump, catalog string) {
	t.Helper()
	db := s.open(t, "previous_day", file)
	var first time.Time
	require.NoError(t, db.Raw(`SELECT min(right(relname,8)::date) FROM pg_class
 WHERE relnamespace='public'::regnamespace AND relname ~ '^operation_logs_p[0-9]{8}$'`).Row().Scan(&first))
	prior := first.AddDate(0, 0, -1)
	require.NoError(t, db.Exec("DROP TABLE operation_logs_p"+first.AddDate(0, 0, 7).Format("20060102")).Error)
	require.NoError(t, db.Exec("SELECT dense_mem_create_operation_log_partition('operation_logs',?::date)", prior).Error)
	require.NoError(t, db.Exec("INSERT INTO goose_db_version(version_id,is_applied,tstamp) VALUES (0,true,?),(?,true,?)", prior, storage.V3EntryVersion, prior).Error)
	days := checkPartitions(t, db)
	_, previous := s.dump(t, "previous_day", "--schema-only")
	require.Empty(t, schemaDiff(t, reference.Replace(dump), days.Replace(previous)))
	require.Empty(t, schemaDiff(t, reference.Replace(catalog), days.Replace(schemaCatalog(t, db))))

	// Keep the expected name but attach a half-day range instead.
	name := "operation_logs_p" + prior.Format("20060102")
	require.NoError(t, db.Exec("ALTER TABLE operation_logs DETACH PARTITION "+name).Error)
	require.NoError(t, db.Exec(fmt.Sprintf("ALTER TABLE operation_logs ATTACH PARTITION %s FOR VALUES FROM ('%s') TO ('%s 12:00:00+00')", name, prior.Format(time.DateOnly), prior.Format(time.DateOnly))).Error)
	var rows []struct{ Name, Bounds string }
	require.NoError(t, db.Raw(partitionHorizonSQL).Scan(&rows).Error)
	require.Empty(t, rows, "a malformed bound must never be normalized")
}
