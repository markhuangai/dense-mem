package postgres

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

func TestV3Manifest(t *testing.T) {
	root := os.DirFS(MigrationsDir())
	manifest, err := fs.ReadFile(root, v3Manifest)
	require.NoError(t, err)
	lines := strings.SplitAfter(string(manifest), "\n")
	require.GreaterOrEqual(t, len(lines), 3)
	source := func(t *testing.T, contents string) fstest.MapFS {
		t.Helper()
		files := fstest.MapFS{v3Manifest: {Data: []byte(contents)}}
		for _, line := range lines[:2] {
			_, name, ok := strings.Cut(strings.TrimSpace(line), "  ")
			require.True(t, ok)
			body, err := fs.ReadFile(root, name)
			require.NoError(t, err)
			files[name] = &fstest.MapFile{Data: body}
		}
		return files
	}
	entries := lines[0] + lines[1]
	installed := source(t, entries)
	bundle, err := readV3(installed)
	require.NoError(t, err)
	require.Equal(t, []int64{V3EntryVersion}, bundle.versions)
	require.Empty(t, bundle.files)
	require.Contains(t, bundle.entry, "CREATE TABLE public.teams")
	require.NotContains(t, bundle.entry, "-- v3schema SHA256")
	for name, contents := range map[string]string{
		"truncated":        strings.TrimSuffix(entries, "\n"),
		"only_entry":       lines[1],
		"only_maintenance": lines[0],
		"repeated":         entries + lines[1],
		"unordered":        lines[1] + lines[0],
		"traversal":        strings.Replace(entries, "v2_9/", "../", 1),
		"archived":         strings.Replace(entries, "20261226010000", "20261223120001", 1),
		"checksum":         "x" + entries[1:],
		"absent":           entries + "bad  v3_0/20261226010002_next.sql\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := readV3(source(t, contents))
			require.Error(t, err)
		})
	}
	_, entry, _ := strings.Cut(strings.TrimSpace(lines[1]), "  ")
	bad := []byte("-- +goose Up\nSELECT 1;\n-- +goose Down\nSELECT 2;\n")
	installed[entry].Data = bad
	installed[v3Manifest].Data = fmt.Appendf(nil, "%s%x  %s\n", lines[0], sha256.Sum256(bad), entry)
	_, err = readV3(installed)
	require.ErrorContains(t, err, "baseline checksum")
	installed[entry].Mode = fs.ModeSymlink
	_, err = readV3(installed)
	require.ErrorContains(t, err, "regular file")
}

func TestV3InstallerRequiresDatabase(t *testing.T) {
	_, err := NewMigrator(nil)
	require.Error(t, err)
	m := NewMigratorWithDB(nil)
	pending, err := m.HasPending(t.Context())
	require.Error(t, err)
	require.False(t, pending)
	require.Error(t, m.Status(t.Context()))
	require.Error(t, m.RunUp(t.Context()))
	require.Error(t, m.RunDown(t.Context()))
	require.Error(t, m.RunMigrationControlRetirement(t.Context()))
}
