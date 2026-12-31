package postgres

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gorm.io/gorm"
)

// MigratorClient is the common interface for migration commands.
// Consumers and tests depend on this abstraction rather than the concrete struct.
type MigratorClient interface {
	RunUp(ctx context.Context) error
	RunDown(ctx context.Context) error
	Status(ctx context.Context) error
}

var _ MigratorClient = (*Migrator)(nil)

var (
	migrationFilenamePattern = regexp.MustCompile(`^((?:\d{10}|\d{14}))_[a-z0-9][a-z0-9_-]*\.sql$`)
	migrationReleasePattern  = regexp.MustCompile(`^v\d+_\d+$`)
	migrationUpDirective     = regexp.MustCompile(`(?im)^--[ \t]+\+goose[ \t]+up[ \t]*\r?$`)
	migrationDownDirective   = regexp.MustCompile(`(?im)^--[ \t]+\+goose[ \t]+down[ \t]*\r?$`)
)

type migrationSource struct {
	version  int64
	filename string
}

const (
	v2Checkpoint                                 int64 = 20261223120001
	migrationControlRetirementFilename                 = "20260917010001_retire_migration_control.sql"
	migrationControlRetirementMaintenanceVersion int64 = 20260917010001
)

// Read-only verification of a selected historical image needs its original
// release order. The runtime installer reads the V3 manifest directly.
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
		sources = append(sources, migrationSource{version: version, filename: relative})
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

// MigrationsDir returns the absolute path to the migrations directory.
// It checks multiple strategies to find the migrations:
// 1. If running from project root (migrations/postgres exists relative to cwd)
// 2. If running from a subdirectory, walks up to find project root
// 3. Falls back to hardcoded absolute path
func MigrationsDir() string {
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
