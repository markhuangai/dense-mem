package postgres

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
	require.GreaterOrEqual(t, len(lines), 13)
	source := func(t *testing.T, contents string) fstest.MapFS {
		t.Helper()
		files := fstest.MapFS{v3Manifest: {Data: []byte(contents)}}
		for _, line := range lines[:12] {
			_, name, ok := strings.Cut(strings.TrimSpace(line), "  ")
			require.True(t, ok)
			body, err := fs.ReadFile(root, name)
			require.NoError(t, err)
			files[name] = &fstest.MapFile{Data: body}
		}
		return files
	}
	entries := strings.Join(lines[:12], "")
	installed := source(t, entries)
	bundle, err := readV3(installed)
	require.NoError(t, err)
	require.Equal(t, []int64{V3EntryVersion, V3IntegrityVersion, V3OAuthRetirementVersion, V3RecallRetirementVersion, V3AuditRetentionVersion, V3DeletionVersion, V3LocalHistoryVersion, V3GroupingVersion, V3PersonalVersion, V3CleanupVersion, V3SpaceProofVersion}, bundle.versions)
	require.Len(t, bundle.files, 1)
	// Only the read-only selected-image verifier may accept the exact
	// pre-audit manifest. The serving path rejects it below.
	prior := source(t, strings.Join(lines[:5], ""))
	previous, err := parseBundle(prior, []byte(entries))
	require.NoError(t, err)
	require.Equal(t, bundle.versions[:4], previous.versions)
	prior = source(t, strings.Join(lines[:6], ""))
	previous, err = parseBundle(prior, []byte(entries))
	require.NoError(t, err)
	require.Equal(t, bundle.versions[:5], previous.versions)
	prior = source(t, strings.Join(lines[:7], ""))
	previous, err = parseBundle(prior, []byte(entries))
	require.NoError(t, err)
	require.Equal(t, bundle.versions[:6], previous.versions)
	prior = source(t, strings.Join(lines[:8], ""))
	previous, err = parseBundle(prior, []byte(entries))
	require.NoError(t, err)
	require.Equal(t, bundle.versions[:7], previous.versions)
	prior = source(t, strings.Join(lines[:9], ""))
	previous, err = parseBundle(prior, []byte(entries))
	require.NoError(t, err)
	require.Equal(t, bundle.versions[:8], previous.versions)
	require.Contains(t, bundle.entry, "CREATE TABLE public.teams")
	require.NotContains(t, bundle.entry, "-- v3schema SHA256")
	for name, contents := range map[string]string{
		"truncated":                 strings.TrimSuffix(entries, "\n"),
		"missing_audit_retention":   strings.Join(lines[:5], ""),
		"missing_personal":          strings.Join(lines[:9], ""),
		"missing_cleanup":           strings.Join(lines[:10], ""),
		"missing_space_proof":       strings.Join(lines[:11], ""),
		"missing_grouping":          strings.Join(lines[:8], ""),
		"missing_local_history":     strings.Join(lines[:7], ""),
		"missing_deletion":          strings.Join(lines[:6], ""),
		"missing_recall_retirement": strings.Join(lines[:4], ""),
		"missing_oauth_retirement":  lines[0] + lines[1] + lines[2],
		"missing_integrity":         lines[0] + lines[1],
		"only_entry":                lines[1],
		"only_maintenance":          lines[0],
		"repeated":                  entries + lines[1],
		"unordered":                 lines[1] + lines[0],
		"traversal":                 strings.Replace(entries, "v2_9/", "../", 1),
		"archived":                  strings.Replace(entries, "20261226010000", "20261223120001", 1),
		"checksum":                  "x" + entries[1:],
		"absent":                    entries + "bad  v3_0/20270102191703_next.sql\n",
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
	for _, invalid := range []string{"-- +goose Up\nSELECT 1;\n", "-- +goose Down\n-- +goose Up\n"} {
		installed[entry].Data = []byte(invalid)
		installed[v3Manifest].Data = fmt.Appendf(nil, "%s%x  %s\n", lines[0], sha256.Sum256([]byte(invalid)), entry)
		_, err = readV3(installed)
		require.ErrorContains(t, err, "invalid Goose directives")
	}
	reserved := "v2_9/20261223120002_gap.sql"
	files := source(t, fmt.Sprintf("%x  %s\n%s", sha256.Sum256(bad), reserved, entries))
	files[reserved] = &fstest.MapFile{Data: bad}
	_, err = readV3(files)
	require.ErrorContains(t, err, "reserved checkpoint range")
	installed = source(t, entries)
	installed[entry].Mode = fs.ModeSymlink
	_, err = readV3(installed)
	require.ErrorContains(t, err, "regular file")
}

func TestV3SourceFailurePrecedesDatabaseAccess(t *testing.T) {
	// A closed pool makes any attempt to inspect or initialize a database
	// visible. The operator must get a bounded source error first.
	db, err := sql.Open("pgx", "")
	require.NoError(t, err)
	require.NoError(t, db.Close())
	root := t.TempDir()
	m := &Migrator{db: db, dir: filepath.Join(root, "absent")}
	require.ErrorIs(t, m.Status(t.Context()), fs.ErrNotExist)
	m.dir = root
	require.ErrorIs(t, m.RunUp(t.Context()), fs.ErrNotExist)
	require.NoError(t, os.CopyFS(root, os.DirFS(MigrationsDir())))
	require.ErrorContains(t, m.RunUp(t.Context()), "database connection closed")
	file := filepath.Join(root, v3Manifest)
	manifest, err := os.ReadFile(file)
	require.NoError(t, err)
	lines := strings.SplitAfter(string(manifest), "\n")
	require.GreaterOrEqual(t, len(lines), 13)
	for _, tc := range []struct{ manifest, object string }{
		{strings.Join(lines[:5], ""), "v3_migration version 20261229180059"},
		{lines[1], "v3_retirement version 20261226010000"},
		{lines[0], "v3_entry version 20261226010001"},
		{lines[0] + lines[1] + lines[2], "v3_oauth_retirement version 20261229031632"},
		{lines[0] + lines[1], "v3_integrity version 20261228010000"},
		{lines[0] + lines[1] + lines[2] + lines[3], "v3_recall_retirement version 20261229032116"},
		{strings.Join(lines[:6], ""), "v3_deletion version 20261230121500"},
		{strings.Join(lines[:8], ""), "v3_grouping version 20270102155427"},
		{strings.Join(lines[:7], ""), "v3_local_history version 20261231135819"},
		{strings.Join(lines[:9], ""), "v3_personal version 20270102191700"},
		{strings.Join(lines[:10], ""), "v3_cleanup version 20270102191701"},
		{strings.Join(lines[:11], ""), "v3_space_proof version 20270102191702"},
		{strings.Join(lines[:12], "") + "bad  v3_0/20270102191703_private_canary.sql\n", "v3_migration version 20270102191703"},
	} {
		require.NoError(t, os.WriteFile(file, []byte(tc.manifest), 0600))
		err := m.RunUp(t.Context())
		require.ErrorContains(t, err, tc.object)
		require.ErrorContains(t, err, "restore the complete matching installer image")
		require.NotContains(t, err.Error(), "private_canary")
		require.NotContains(t, err.Error(), root)
	}
}

func TestV3RetainedPrivateReport(t *testing.T) {
	const saved = `{"status":"pending","tables":[{"name":"knowledge_ingests","private_rows":1}],"ownership_mappings":[],"ownership_mapping_count":1,"ownership_mappings_truncated":true}`
	require.True(t, validPrivateReport([]byte(saved)))
	for _, invalid := range []string{
		strings.Replace(saved, "pending", "complete", 1),
		strings.Replace(saved, "knowledge_ingests", "", 1),
		strings.Replace(saved, "rows\":1", "rows\":-1", 1),
		strings.Replace(saved, "true", "false", 1),
		strings.Replace(saved, "[]", "null", 1),
	} {
		require.False(t, validPrivateReport([]byte(invalid)))
	}
}

func TestV3InstallerRequiresDatabase(t *testing.T) {
	_, err := NewMigrator(nil)
	require.Error(t, err)
	require.ErrorContains(t, RunUp(t.Context(), nil), "database is required")
	require.ErrorContains(t, RunDown(t.Context(), nil), "database is required")
	require.ErrorContains(t, RunMigrationControlRetirement(t.Context(), nil), "database is required")
	m := NewMigratorWithDB(nil)
	pending, err := m.HasPending(t.Context())
	require.Error(t, err)
	require.False(t, pending)
	require.Error(t, m.Status(t.Context()))
	require.Error(t, m.RunUp(t.Context()))
	require.Error(t, m.RunDown(t.Context()))
	require.Error(t, m.RunMigrationControlRetirement(t.Context()))
}
