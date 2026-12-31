//go:build integration || staging_rehearsal

package postgres

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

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

// RunV2Fixture only prepares committed states. Connection-local guards and
// interruption probes must stay with the connection that installed them.
func RunV2Fixture(ctx context.Context, db *gorm.DB, step string) error {
	dialect, ok := db.Dialector.(*pg.Dialector)
	if !ok || dialect.DSN == "" || openLegacyArchive == nil {
		return errors.New("v2.9.9 fixture requires an explicit PostgreSQL test database and archive")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	v2Fixture.once.Do(func() { buildV2Fixture(ctx) })
	if v2Fixture.err != nil {
		return v2Fixture.err
	}
	cmd := exec.CommandContext(ctx, v2Fixture.bin, step)
	cmd.Dir = filepath.Dir(v2Fixture.bin)
	if step == "preflight" {
		// The caller deliberately omits the private migration boundary from
		// a copy of the verified archive, without editing the shared release.
		cmd.Dir = filepath.Dir(filepath.Dir(MigrationsDir()))
	}
	cmd.Env = []string{}
	cmd.Stdin = strings.NewReader(dialect.DSN)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("v2.9.9 fixture %s failed, check the disposable database and seed state: %w", step, errors.Join(ctx.Err(), err))
	}
	return nil
}
