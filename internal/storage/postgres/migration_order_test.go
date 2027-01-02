package postgres

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigrationSourceOrderCombinesReleaseDirectories(t *testing.T) {
	dir := t.TempDir()
	writeMigrationFixture(t, dir, "v2_4/20260101020000_second.sql")
	writeMigrationFixture(t, dir, "v2_5/2026010101_first.sql")
	writeMigrationFixture(t, dir, "v2_9/20261226010000_v3_retirement.sql")
	writeMigrationFixture(t, dir, "v2_9/20261226010001_v3_entry.sql")

	sources, err := listMigrationSources(dir)
	require.NoError(t, err)
	require.Len(t, sources, 2)
	assert.Equal(t, int64(2026010101), sources[0].version)
	assert.Equal(t, "v2_5/2026010101_first.sql", sources[0].filename)
	assert.Equal(t, int64(20260101020000), sources[1].version)
	assert.Equal(t, "v2_4/20260101020000_second.sql", sources[1].filename)
}

func TestMigrationSourceOrderRejectsInvalidHistory(t *testing.T) {
	for name, want := range map[string]string{
		"v2_9/invalid.sql":         "malformed filename",
		"v2_9/0000000000_zero.sql": "invalid version",
	} {
		dir := t.TempDir()
		writeMigrationFixture(t, dir, name)
		_, err := listMigrationSources(dir)
		require.ErrorContains(t, err, want)
	}

	t.Run("linked SQL", func(t *testing.T) {
		dir := t.TempDir()
		writeMigrationFixture(t, dir, "v2_9/2026010101_first.sql")
		require.NoError(t, os.Symlink("2026010101_first.sql", filepath.Join(dir, "v2_9/2026010102_link.sql")))
		_, err := listMigrationSources(dir)
		require.ErrorContains(t, err, "not a regular file")
	})

	t.Run("duplicate version", func(t *testing.T) {
		dir := t.TempDir()
		writeMigrationFixture(t, dir, "v2_4/2026010101_first.sql")
		writeMigrationFixture(t, dir, "v2_5/2026010101_duplicate.sql")
		_, err := listMigrationSources(dir)
		require.ErrorContains(t, err, "duplicate version")
	})

	t.Run("root migration", func(t *testing.T) {
		dir := t.TempDir()
		writeMigrationFixture(t, dir, "2026010101_root.sql")
		_, err := listMigrationSources(dir)
		require.ErrorContains(t, err, "versioned release directory")
	})

	t.Run("missing goose section", func(t *testing.T) {
		dir := t.TempDir()
		filename := filepath.Join(dir, "v2_4", "2026010101_incomplete.sql")
		require.NoError(t, os.MkdirAll(filepath.Dir(filename), 0o755))
		require.NoError(t, os.WriteFile(filename, []byte("-- +goose Up\nSELECT 1;\n"), 0o644))
		_, err := listMigrationSources(dir)
		require.ErrorContains(t, err, "Goose Up and Down")
	})

	t.Run("directive text in a comment", func(t *testing.T) {
		dir := t.TempDir()
		filename := filepath.Join(dir, "v2_4", "2026010101_comment.sql")
		require.NoError(t, os.MkdirAll(filepath.Dir(filename), 0o755))
		require.NoError(t, os.WriteFile(filename, []byte("-- +goose Up\nSELECT 1;\n-- Documentation mentions -- +goose Down.\n"), 0o644))
		_, err := listMigrationSources(dir)
		require.ErrorContains(t, err, "Goose Up and Down")
	})
}

func writeMigrationFixture(t *testing.T, dir, relative string) {
	t.Helper()
	filename := filepath.Join(dir, filepath.FromSlash(relative))
	require.NoError(t, os.MkdirAll(filepath.Dir(filename), 0o755))
	require.NoError(t, os.WriteFile(filename, []byte("-- +goose Up\nSELECT 1;\n-- +goose Down\nSELECT 1;\n"), 0o644))
}
