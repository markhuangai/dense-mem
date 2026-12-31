//go:build integration || staging_rehearsal

package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"

	pg "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// The package's TestMain owns the archive, binary and their shared lifetime.
// V3-only tests never extract sources or invoke Go.
var v2Fixture struct {
	once sync.Once
	bin  string
	err  error
}

func buildV2Fixture(ctx context.Context) {
	archive := filepath.Dir(filepath.Dir(openLegacyArchive()))
	cmd := exec.CommandContext(ctx, "bash", "scripts/postgres-v2-archive.sh", archive, "--build-fixture")
	cmd.Dir = filepath.Dir(filepath.Dir(legacyTestRoot))
	cmd.Env = v2ArchiveEnv()
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		v2Fixture.err = fmt.Errorf("build v2.9.9 fixture failed before database setup, check the pinned source and Go toolchain: %w", errors.Join(ctx.Err(), err))
		return
	}
	v2Fixture.bin = filepath.Join(archive, "release", "fixture")
}

// RunV2Checkpoint completes the historical journal on a disposable test database.
func RunV2Checkpoint(ctx context.Context, db *gorm.DB) error {
	return RunV2Fixture(ctx, db, "checkpoint")
}

// RunV2Fixture uses the released installer only for a named preparation step.
// It never hands the calling process's operational environment to the child.
func RunV2Fixture(ctx context.Context, db *gorm.DB, step string) error {
	return runV2GORM(ctx, db, step, "")
}

// RunV2PrivateMove resumes from the operator's original report. Recomputing the
// fingerprint here would let a changed source pass the guard.
func RunV2PrivateMove(ctx context.Context, db *gorm.DB, fingerprint string) error {
	return runV2GORM(ctx, db, "guarded-move", fingerprint)
}

func runV2GORM(ctx context.Context, db *gorm.DB, step, fingerprint string) error {
	dialect, ok := db.Dialector.(*pg.Dialector)
	if !ok {
		return errors.New("v2.9.9 fixture requires PostgreSQL")
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	return runV2Step(ctx, pool, dialect.DSN, step, fingerprint)
}

// RunV2PrivateUpgrade executes the released command with the supplied approval.
func RunV2PrivateUpgrade(ctx context.Context, db *gorm.DB, fingerprint string) error {
	return runV2GORM(ctx, db, "private-upgrade", fingerprint)
}

// RunV2SQLFixture pairs the actual pool with its explicit destination. A
// restored clone can have a different database than the original DSN.
func RunV2SQLFixture(ctx context.Context, db *sql.DB, dsn, step string) error {
	return runV2Step(ctx, db, dsn, step, "")
}

// ErrV2FixtureInterrupted is returned only for the test trigger's SQLSTATE.
var ErrV2FixtureInterrupted = errors.New("private copy interrupted by fixture")

func runV2Step(ctx context.Context, db *sql.DB, dsn, step, fingerprint string) error {
	if db == nil || dsn == "" || openLegacyArchive == nil {
		return errors.New("v2.9.9 fixture requires an explicit PostgreSQL test database and archive")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	input := struct{ DSN, Database, Role, Fingerprint string }{DSN: dsn, Fingerprint: fingerprint}
	if err := db.QueryRowContext(ctx, "SELECT current_database(),current_user WHERE current_user=session_user").Scan(&input.Database, &input.Role); err != nil {
		return errors.Join(ctx.Err(), errors.New("v2.9.9 fixture cannot verify the active database and role"))
	}
	v2Fixture.once.Do(func() { buildV2Fixture(ctx) })
	if v2Fixture.err != nil {
		return v2Fixture.err
	}
	cmd := exec.CommandContext(ctx, v2Fixture.bin, step)
	cmd.Dir = filepath.Dir(v2Fixture.bin)
	if step == "preflight" {
		// The private preflight regression uses an intentionally shortened
		// copy of the archive, without changing the shared release.
		cmd.Dir = filepath.Dir(filepath.Dir(MigrationsDir()))
	}
	cmd.Env = []string{}
	request, err := json.Marshal(input)
	if err != nil {
		return err
	}
	cmd.Stdin = bytes.NewReader(request)
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			switch exit.ExitCode() {
			case 3:
				return errors.New("v2.9.9 fixture could not connect to the disposable database")
			case 5:
				return errors.New("v2.9.9 fixture database or role mismatch")
			case 6:
				return privacy.ErrPrivateMemoryMigrationBlocked
			case 7:
				return ErrInvalidMigrationState
			case 8:
				return ErrV2FixtureInterrupted
			}
		}
		return fmt.Errorf("v2.9.9 fixture %s failed, check the disposable database and seed state: %w", step, err)
	}
	return nil
}
