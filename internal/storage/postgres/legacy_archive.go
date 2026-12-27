package postgres

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
)

// Only historical tests request the archive. A test that switches into a
// partial or synthetic migrations directory must keep seeing that directory.
var legacyTestRoot string
var openLegacyArchive func() string

func LegacyMigrationsDir() string {
	dir := MigrationsDir()
	if openLegacyArchive != nil && dir == legacyTestRoot {
		return openLegacyArchive()
	}
	return dir
}

// RunLegacyMigrationTests gives a test process one lazy, verified v2 fixture.
// The ordinary installer and v3-only tests never need Git or network access.
func RunLegacyMigrationTests(run func() int) int {
	legacyTestRoot = MigrationsDir()
	var tmp string
	openLegacyArchive = sync.OnceValue(func() string {
		var err error
		tmp, err = os.MkdirTemp("", "dense-mem-v2-")
		if err != nil {
			panic(err)
		}
		dest := filepath.Join(tmp, "archive")
		cmd := exec.Command("bash", "scripts/postgres-v2-archive.sh", dest)
		cmd.Dir = filepath.Dir(filepath.Dir(legacyTestRoot))
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			if cleanupErr := os.RemoveAll(tmp); cleanupErr != nil {
				fmt.Fprintln(os.Stderr, "clean up incomplete v2 fixtures:", cleanupErr)
			}
			panic(fmt.Errorf("prepare verified v2.9.9 regression fixtures: %w", err))
		}
		return filepath.Join(dest, "migrations", "postgres")
	})
	status := run()
	if tmp != "" {
		if err := os.RemoveAll(tmp); err != nil {
			fmt.Fprintln(os.Stderr, "clean up v2 migration fixtures:", err)
			return 1
		}
	}
	return status
}
