package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing/fstest"
	"time"

	"github.com/pressly/goose/v3"
	gooselock "github.com/pressly/goose/v3/lock"
	"gorm.io/gorm"
)

// LegacyMigrator is the historical regression installer. Runtime callers
// use Migrator, which cannot discover or execute archived SQL.
type LegacyMigrator struct {
	db  *sql.DB
	dir string
}

// MigratorClient is the common interface for migration commands.
// Consumers and tests depend on this abstraction rather than the concrete struct.
type MigratorClient interface {
	RunUp(ctx context.Context) error
	RunDown(ctx context.Context) error
	Status(ctx context.Context) error
}

var _ MigratorClient = (*Migrator)(nil)
var _ MigratorClient = (*LegacyMigrator)(nil)

var (
	migrationFilenamePattern = regexp.MustCompile(`^((?:\d{10}|\d{14}))_[a-z0-9][a-z0-9_-]*\.sql$`)
	migrationReleasePattern  = regexp.MustCompile(`^v\d+_\d+$`)
	migrationUpDirective     = regexp.MustCompile(`(?im)^--[ \t]+\+goose[ \t]+up[ \t]*\r?$`)
	migrationDownDirective   = regexp.MustCompile(`(?im)^--[ \t]+\+goose[ \t]+down[ \t]*\r?$`)
)

type migrationSource struct {
	version  int64
	filename string
	contents []byte
}

const (
	v2Checkpoint                                 int64 = 20261223120001
	migrationControlRetirementFilename                 = "20260917010001_retire_migration_control.sql"
	migrationControlRetirementMaintenanceVersion int64 = 20260917010001
)

// Only the explicitly selected historical installer and its regression
// fixtures walk the v2 archive. The runtime reads the v3 manifest directly.
func listMigrationSources(dir string) ([]migrationSource, error) {
	sources := make([]migrationSource, 0)
	err := filepath.WalkDir(dir, func(filename string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("migration history: %q is not a regular file", filename)
		}
		relative, err := filepath.Rel(dir, filename)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		parts := strings.Split(relative, "/")
		if len(parts) != 2 || !migrationReleasePattern.MatchString(parts[0]) {
			return fmt.Errorf("migration history: %q is not inside one versioned release directory", relative)
		}
		match := migrationFilenamePattern.FindStringSubmatch(parts[1])
		if match == nil {
			return fmt.Errorf("migration history: malformed filename %q", relative)
		}
		version, err := strconv.ParseInt(match[1], 10, 64)
		if err != nil || version <= 0 {
			return fmt.Errorf("migration history: invalid version in %q", relative)
		}
		if version > v2Checkpoint {
			return nil
		}
		contents, err := os.ReadFile(filename)
		if err != nil {
			return fmt.Errorf("migration history: read %q: %w", relative, err)
		}
		text := string(contents)
		if !migrationUpDirective.MatchString(text) || !migrationDownDirective.MatchString(text) {
			return fmt.Errorf("migration history: %q must contain Goose Up and Down sections", relative)
		}
		sources = append(sources, migrationSource{version: version, filename: relative, contents: contents})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("migration history: read directory: %w", err)
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("migration history: no migrations found")
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].version < sources[j].version })
	for i := 1; i < len(sources); i++ {
		if sources[i-1].version == sources[i].version {
			return nil, fmt.Errorf(
				"migration history: duplicate version %d (%s and %s)",
				sources[i].version,
				sources[i-1].filename,
				sources[i].filename,
			)
		}
	}
	return sources, nil
}

func migrationFilesystem(dir string) (fstest.MapFS, error) {
	sources, err := listMigrationSources(dir)
	if err != nil {
		return nil, err
	}
	filesystem := make(fstest.MapFS, len(sources))
	for _, source := range sources {
		name := path.Base(source.filename)
		filesystem[name] = &fstest.MapFile{Data: source.contents, Mode: 0o644}
	}
	return filesystem, nil
}

func runtimeMigrationFilesystem(dir string) (fstest.MapFS, error) {
	sources, err := listMigrationSources(dir)
	if err != nil {
		return nil, err
	}
	filesystem := make(fstest.MapFS, len(sources))
	for _, source := range sources {
		if path.Base(source.filename) == migrationControlRetirementFilename {
			continue
		}
		filesystem[path.Base(source.filename)] = &fstest.MapFile{Data: source.contents, Mode: 0o644}
	}
	return filesystem, nil
}

func migrationPath(dir string, version int64) (string, error) {
	sources, err := listMigrationSources(dir)
	if err != nil {
		return "", err
	}
	for _, source := range sources {
		if source.version == version {
			return filepath.Join(dir, filepath.FromSlash(source.filename)), nil
		}
	}
	return "", fmt.Errorf("migration history: version %d not found", version)
}

// getMigrationsDir returns the absolute path to the migrations directory.
// It checks multiple strategies to find the migrations:
// 1. If running from project root (migrations/postgres exists relative to cwd)
// 2. If running from a subdirectory, walks up to find project root
// 3. Falls back to hardcoded absolute path
func getMigrationsDir() string {
	relDir := "migrations/postgres"

	// Strategy 1: Check if migrations exists relative to current working directory
	if _, err := os.Stat(relDir); err == nil {
		absPath, _ := filepath.Abs(relDir)
		return absPath
	}

	// Strategy 2: Walk up directories to find project root
	cwd, _ := os.Getwd()
	for {
		migrationsPath := filepath.Join(cwd, "migrations/postgres")
		if _, err := os.Stat(migrationsPath); err == nil {
			return migrationsPath
		}
		parent := filepath.Dir(cwd)
		if parent == cwd {
			break // reached root
		}
		cwd = parent
	}

	// Strategy 3: Fallback to absolute path
	return "/app/dense-mem/migrations/postgres"
}

// MigrationsDir returns the repository migration root used by runtime startup.
func MigrationsDir() string {
	return getMigrationsDir()
}

// NewLegacyMigrator creates a new migrator instance for the given GORM database.
// Migrations are loaded as one history across the release directories.
func NewLegacyMigrator(db *gorm.DB) (*LegacyMigrator, error) {
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("failed to get underlying sql.DB: %w", err)
	}

	return &LegacyMigrator{
		db:  sqlDB,
		dir: getMigrationsDir(),
	}, nil
}

// NewLegacyMigratorWithDB creates a migrator from a sql.DB directly.
func NewLegacyMigratorWithDB(sqlDB *sql.DB) *LegacyMigrator {
	return &LegacyMigrator{
		db:  sqlDB,
		dir: getMigrationsDir(),
	}
}

func newMigrationProvider(dir string, db *sql.DB, withLock bool) (*goose.Provider, error) {
	return newMigrationProviderWithFilesystem(dir, db, withLock, migrationFilesystem)
}

func newRuntimeMigrationProvider(dir string, db *sql.DB, withLock bool) (*goose.Provider, error) {
	return newMigrationProviderWithFilesystem(dir, db, withLock, runtimeMigrationFilesystem)
}

func newMigrationProviderWithFilesystem(
	dir string,
	db *sql.DB,
	withLock bool,
	filesystemLoader func(string) (fstest.MapFS, error),
) (*goose.Provider, error) {
	if db == nil {
		return nil, fmt.Errorf("migration provider: database is required")
	}
	filesystem, err := filesystemLoader(dir)
	if err != nil {
		return nil, err
	}
	options := []goose.ProviderOption{
		// Registered Go migrations are global in Goose. Disable that implicit registry so
		// isolated migration providers do not receive runtime-only migrations whose source
		// is not part of their filesystem.
		goose.WithDisableGlobalRegistry(true),
	}
	var excludedNames []string
	var goMigrations []*goose.Migration
	if _, ok := filesystem[publicBaseURLCutoverFile]; ok {
		excludedNames = append(excludedNames, publicBaseURLCutoverFile)
		goMigrations = append(goMigrations, goose.NewGoMigration(PublicBaseURLCutoverVersion,
			&goose.GoFunc{RunTx: publicBaseURLCutoverUp}, &goose.GoFunc{RunTx: publicBaseURLCutoverDown}))
	}
	if _, ok := filesystem[operationLogPartitionFile]; ok {
		excludedNames = append(excludedNames, operationLogPartitionFile)
		goMigrations = append(goMigrations, goose.NewGoMigration(
			OperationLogPartitionVersion,
			&goose.GoFunc{RunDB: operationLogPartitionUp, Mode: goose.TransactionDisabled},
			&goose.GoFunc{RunDB: operationLogPartitionDown, Mode: goose.TransactionDisabled},
		))
	}
	if _, ok := filesystem[operationLogCorrelationIndexFile]; ok {
		excludedNames = append(excludedNames, operationLogCorrelationIndexFile)
		goMigrations = append(goMigrations, goose.NewGoMigration(
			operationLogCorrelationIndexVersion,
			&goose.GoFunc{RunDB: operationLogCorrelationIndexUp, Mode: goose.TransactionDisabled},
			&goose.GoFunc{RunDB: operationLogCorrelationIndexDown, Mode: goose.TransactionDisabled},
		))
	}
	if _, ok := filesystem[operationLogInvocationIndexMigrationSQLName]; ok {
		// This migration is registered as a no-transaction Go migration so it can reserve one
		// connection and restore session settings even when concurrent DDL fails.
		excludedNames = append(excludedNames, operationLogInvocationIndexMigrationSQLName)
		goMigrations = append(goMigrations, goose.NewGoMigration(
			operationLogInvocationIndexMigrationVersion,
			&goose.GoFunc{RunDB: operationLogInvocationIndexMigrationUp, Mode: goose.TransactionDisabled},
			&goose.GoFunc{RunDB: operationLogInvocationIndexMigrationDown, Mode: goose.TransactionDisabled},
		))
	}
	if _, ok := filesystem[operationLogProjectionFile]; ok {
		excludedNames = append(excludedNames, operationLogProjectionFile)
		goMigrations = append(goMigrations, goose.NewGoMigration(
			operationLogProjectionVersion,
			&goose.GoFunc{RunDB: operationLogProjectionUp, Mode: goose.TransactionDisabled},
			&goose.GoFunc{RunDB: operationLogProjectionDown, Mode: goose.TransactionDisabled},
		))
	}
	if _, ok := filesystem[topicHybridBackfillFile]; ok {
		excludedNames = append(excludedNames, topicHybridBackfillFile)
		goMigrations = append(goMigrations, goose.NewGoMigration(
			topicHybridBackfillVersion,
			&goose.GoFunc{RunDB: topicHybridBackfillUp, Mode: goose.TransactionDisabled},
			&goose.GoFunc{RunDB: topicHybridBackfillDown, Mode: goose.TransactionDisabled},
		))
	}
	if _, ok := filesystem[topicMaintenanceIndexesFile]; ok {
		excludedNames = append(excludedNames, topicMaintenanceIndexesFile)
		goMigrations = append(goMigrations, goose.NewGoMigration(
			topicMaintenanceIndexesVersion,
			&goose.GoFunc{RunDB: topicMaintenanceIndexesUp, Mode: goose.TransactionDisabled},
			&goose.GoFunc{RunDB: topicMaintenanceIndexesDown, Mode: goose.TransactionDisabled},
		))
	}
	if _, ok := filesystem[relationalTopicDataFile]; ok {
		excludedNames = append(excludedNames, relationalTopicDataFile)
		goMigrations = append(goMigrations, relationalTopicDataMigration())
	}
	if _, ok := filesystem[topicStorageDataFile]; ok {
		excludedNames = append(excludedNames, topicStorageDataFile)
		goMigrations = append(goMigrations, topicStorageDataMigration())
	}
	if source, ok := filesystem[evidenceOnlyMigrationSQLName]; ok {
		migration, err := newEvidenceOnlyMigration(source.Data)
		if err != nil {
			return nil, err
		}
		excludedNames = append(excludedNames, evidenceOnlyMigrationSQLName)
		goMigrations = append(goMigrations, migration)
	}
	for _, item := range []struct {
		name    string
		version int64
		cutover bool
	}{
		{featureStorageDataSQLName, FeatureStorageDataVersion, false},
		{featureStorageCutoverSQLName, FeatureStorageCutoverVersion, true},
	} {
		if source, ok := filesystem[item.name]; ok {
			migration, err := featureMigrationRegistration(item.version, source.Data, item.cutover)
			if err != nil {
				return nil, err
			}
			excludedNames = append(excludedNames, item.name)
			goMigrations = append(goMigrations, migration)
		}
	}
	if len(excludedNames) > 0 {
		options = append(options, goose.WithExcludeNames(excludedNames), goose.WithGoMigrations(goMigrations...))
	}
	if withLock {
		locker, err := gooselock.NewPostgresSessionLocker()
		if err != nil {
			return nil, fmt.Errorf("failed to create postgres migration lock: %w", err)
		}
		options = append(options, goose.WithSessionLocker(observedMigrationLocker{locker}))
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, db, filesystem, options...)
	if err != nil {
		return nil, fmt.Errorf("failed to create migration provider: %w", err)
	}
	return provider, nil
}

func migrationUpTo(ctx context.Context, db *sql.DB, version int64) error {
	provider, err := newMigrationProvider(getMigrationsDir(), db, false)
	if err != nil {
		return err
	}
	_, err = provider.UpTo(ctx, version)
	return err
}

func migrationDownTo(ctx context.Context, db *sql.DB, version int64) error {
	provider, err := newMigrationProvider(getMigrationsDir(), db, false)
	if err != nil {
		return err
	}
	_, err = provider.DownTo(ctx, version)
	return err
}

func migrationDown(ctx context.Context, db *sql.DB) error {
	provider, err := newMigrationProvider(getMigrationsDir(), db, false)
	if err != nil {
		return err
	}
	_, err = provider.Down(ctx)
	return err
}

// RunUp runs all pending up migrations.
func (m *LegacyMigrator) RunUp(ctx context.Context) error {
	if err := m.RunUpTo(ctx, math.MaxInt64); err != nil {
		return fmt.Errorf("failed to run up migrations: %w", err)
	}

	return nil
}

// HasPending reports whether any runtime startup migrations remain unapplied.
// It stays read-only when goose_db_version does not exist in the active schema.
func (m *LegacyMigrator) HasPending(ctx context.Context) (bool, error) {
	if m == nil || m.db == nil {
		return false, fmt.Errorf("migration provider: database is required")
	}
	provider, err := newRuntimeMigrationProvider(m.dir, m.db, false)
	if err != nil {
		return false, err
	}
	var versionTableExists bool
	// Match Goose's default PostgreSQL TableExists lookup so provider.HasPending cannot create a version table in another current_schema().
	if err := m.db.QueryRowContext(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_tables WHERE (current_schema() IS NULL OR schemaname = current_schema()) AND tablename = 'goose_db_version')`,
	).Scan(&versionTableExists); err != nil {
		return false, fmt.Errorf("failed to check migration version table: %w", err)
	}
	if !versionTableExists {
		return true, nil
	}
	hasPending, err := provider.HasPending(ctx)
	if err != nil {
		return false, fmt.Errorf("failed to check pending migrations: %w", err)
	}
	return hasPending, nil
}

func (m *LegacyMigrator) RunUpThroughEvidenceOnly(ctx context.Context) error {
	return m.RunUpTo(ctx, evidenceOnlyMigrationVersion)
}

func (m *LegacyMigrator) PrepareFeatureStorageMigration(ctx context.Context) error {
	return m.RunUpTo(ctx, FeatureStoragePrepareVersion)
}

func (m *LegacyMigrator) PreparePrivateMemoryMigration(ctx context.Context) error {
	return m.RunUpTo(ctx, 20261014010001)
}

func (m *LegacyMigrator) IncludesEvidenceOnlyMigration() (bool, error) {
	filesystem, err := runtimeMigrationFilesystem(m.dir)
	if err != nil {
		return false, err
	}
	_, included := filesystem[evidenceOnlyMigrationSQLName]
	return included, nil
}

func (m *LegacyMigrator) PrepareEvidenceOnlyMigration(ctx context.Context) error {
	return m.RunUpTo(ctx, 20261108010000)
}

// RunUpTo applies the existing Goose history through a specific migration version.
func (m *LegacyMigrator) RunUpTo(ctx context.Context, version int64) error {
	releasePool := reserveMigrationPool(m.db)
	defer releasePool()
	provider, err := newRuntimeMigrationProvider(m.dir, m.db, true)
	if err != nil {
		return err
	}
	// UpTo accepts bounds between migration versions. A bound alone does not start an upgrade.
	var target int64
	for _, source := range provider.ListSources() {
		if source.Version <= version {
			target = max(target, source.Version)
		}
	}
	if err := m.cleanupInflightTopicMaintenance(ctx, target); err != nil {
		return err
	}
	_, err = provider.UpTo(ctx, version)
	if !isRelationalTopicPrepareLock(err) {
		return err
	}
	if err := retryRelationalTopicPrepare(ctx, provider, err); err != nil {
		return err
	}
	if version == RelationalTopicPrepareVersion {
		return nil
	}
	_, err = provider.UpTo(ctx, version)
	return err
}

// RunMigrationControlRetirement runs the explicitly authorized destructive
// migration. Ordinary startup deliberately excludes this maintenance boundary.
func (m *LegacyMigrator) RunMigrationControlRetirement(ctx context.Context) error {
	if err := m.RunUp(ctx); err != nil {
		return fmt.Errorf("failed to run runtime migrations before migration-control retirement: %w", err)
	}
	releasePool := reserveMigrationPool(m.db)
	defer releasePool()
	provider, err := newMigrationProvider(m.dir, m.db, true)
	if err != nil {
		return err
	}
	if _, err := provider.ApplyVersion(ctx, migrationControlRetirementMaintenanceVersion, true); err != nil && !errors.Is(err, goose.ErrAlreadyApplied) {
		return fmt.Errorf("failed to run migration-control retirement: %w", err)
	}
	return nil
}

// RunDown runs all down migrations (rollback).
func (m *LegacyMigrator) RunDown(ctx context.Context) error {
	provider, err := newMigrationProvider(m.dir, m.db, false)
	if err != nil {
		return err
	}
	if _, err := provider.Down(ctx); err != nil {
		return fmt.Errorf("failed to run down migrations: %w", err)
	}

	return nil
}

func logMigrationStatuses(statuses []*goose.MigrationStatus) {
	log.Printf("    Applied At                  Migration")
	log.Printf("    =======================================")
	for _, status := range statuses {
		appliedAt := "Pending"
		if status.State == goose.StateApplied {
			appliedAt = status.AppliedAt.Format(time.ANSIC)
		}
		log.Printf("    %-24s -- %s", appliedAt, filepath.Base(status.Source.Path))
	}
}

// Status displays the current migration status.
func (m *LegacyMigrator) Status(ctx context.Context) error {
	provider, err := newMigrationProvider(m.dir, m.db, false)
	if err != nil {
		return err
	}
	statuses, err := provider.Status(ctx)
	if err != nil {
		return fmt.Errorf("failed to get migration status: %w", err)
	}
	logMigrationStatuses(statuses)

	return nil
}

// RunUp is a standalone function that runs up migrations on the given database.
// This is the primary export for external use.
func RunUp(ctx context.Context, db *gorm.DB) error {
	m, err := NewMigrator(db)
	if err != nil {
		return err
	}
	return m.RunUp(ctx)
}

// RunMigrationControlRetirement runs the explicitly authorized destructive
// migration without including it in the ordinary startup migration stream.
func RunMigrationControlRetirement(ctx context.Context, db *gorm.DB) error {
	m, err := NewMigrator(db)
	if err != nil {
		return err
	}
	return m.RunMigrationControlRetirement(ctx)
}

// RunDown is a standalone function that runs down migrations on the given database.
// This is the primary export for external use.
func RunDown(ctx context.Context, db *gorm.DB) error {
	m, err := NewMigrator(db)
	if err != nil {
		return err
	}
	return m.RunDown(ctx)
}

// RunLegacyUp is for explicit historical recovery and test fixtures.
func RunLegacyUp(ctx context.Context, db *gorm.DB) error {
	m, err := NewLegacyMigrator(db)
	if err != nil {
		return err
	}
	return m.RunUp(ctx)
}

func RunLegacyDown(ctx context.Context, db *gorm.DB) error {
	m, err := NewLegacyMigrator(db)
	if err != nil {
		return err
	}
	return m.RunDown(ctx)
}
