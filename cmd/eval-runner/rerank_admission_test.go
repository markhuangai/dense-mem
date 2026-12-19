package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"github.com/stretchr/testify/require"
)

func TestRecallHopRerankAdmissionOwnsReadOnlyMountAndLocksOneRecord(t *testing.T) {
	temp, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	const id = "42-hotpotqa-off-single"
	const digest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	base := filepath.Join(temp, "dense-mem-eval-"+id)
	require.NoError(t, os.Mkdir(base, 0700))
	path := filepath.Join(base, rerankwire.SettingsMountName)
	require.NoError(t, os.Mkdir(path, 0755))
	require.NoError(t, os.Chmod(path, 0755))
	profile := filepath.Join(base, "profile.json")
	require.NoError(t, os.WriteFile(profile, []byte("{}"), 0444))
	require.NoError(t, os.Chmod(profile, 0444))
	m := evalharness.Manifest{RunID: id, OutputDir: filepath.Join(base, "public")}
	get := func(k string) string {
		if k == "RUNNER_TEMP" {
			return temp
		}
		return ""
	}
	var app runtimeContainer
	app.Config.Env = []string{"DENSE_MEM_EVAL_BINDING_SHA256=" + digest}
	app.Mounts = []runtimeMount{{Type: "bind", Source: path, Destination: rerankwire.SettingsMountPath}}
	for _, bad := range []runtimeMount{{Type: "bind", Source: path, RW: true, Destination: rerankwire.SettingsMountPath},
		{Type: "bind", Source: filepath.Join(temp, "other"), Destination: rerankwire.SettingsMountPath}} {
		invalid := app
		invalid.Mounts = []runtimeMount{bad}
		_, err := bindRerankAdmission(m, get, invalid)
		require.ErrorIs(t, err, errOwnedRerankAdmission)
	}
	wrong := m
	wrong.OutputDir = filepath.Join(temp, "other", "public")
	_, err = bindRerankAdmission(wrong, get, app)
	require.ErrorIs(t, err, errOwnedRerankAdmission)
	for _, env := range [][]string{nil, {app.Config.Env[0], app.Config.Env[0]}} {
		other := app
		other.Config.Env = env
		_, err := bindRerankAdmission(m, get, other)
		require.ErrorIs(t, err, errOwnedRerankAdmission, "a bound settings mount needs a single matching profile pin")
	}
	att, err := bindRerankAdmission(m, get, app)
	require.NoError(t, err)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, att.publish(canceled, rerankRevision), errOwnedRerankAdmission)
	require.ErrorIs(t, att.publish(t.Context(), "not-a-settings-revision"), errOwnedRerankAdmission)
	missing := *att
	missing.dir = filepath.Join(base, "missing")
	require.ErrorIs(t, missing.publish(t.Context(), rerankRevision), errOwnedRerankAdmission)
	require.NoError(t, os.Chmod(path, 0o700))
	require.ErrorIs(t, att.publish(t.Context(), rerankRevision), errOwnedRerankAdmission, "reject a settings directory whose ownership evidence changed")
	require.NoError(t, os.Chmod(path, 0o755))
	stale := filepath.Join(path, "synthetic-incomplete-previous-state")
	require.NoError(t, os.WriteFile(stale, []byte("{}"), 0o600))
	_, err = bindRerankAdmission(m, get, app)
	require.ErrorIs(t, err, errOwnedRerankAdmission)
	require.ErrorIs(t, att.publish(t.Context(), rerankRevision), errOwnedRerankAdmission)
	require.NoFileExists(t, filepath.Join(path, rerankwire.SettingsReceiptName))
	require.NoError(t, os.Remove(stale))
	type result struct {
		revision string
		err      error
	}
	results := make(chan result, 2)
	for _, r := range []string{rerankRevision, "2026-12-18T06:00:01Z"} {
		go func() { results <- result{r, att.publish(t.Context(), r)} }()
	}
	var winner string
	for range 2 {
		r := <-results
		if r.err == nil {
			require.Empty(t, winner)
			winner = r.revision
		} else {
			require.ErrorIs(t, r.err, errOwnedRerankAdmission)
		}
	}
	require.NotEmpty(t, winner)
	raw, err := os.ReadFile(filepath.Join(path, rerankwire.SettingsReceiptName))
	require.NoError(t, err)
	var frozen rerankwire.SettingsReceipt
	require.NoError(t, json.Unmarshal(raw, &frozen))
	require.True(t, frozen.ValidFor(digest))
	require.Equal(t, winner, frozen.SettingsRevision)
	require.NotContains(t, string(raw), "secret")
	require.Equal(t, 1, strings.Count(string(raw), digest))
	_, err = bindRerankAdmission(m, get, app)
	require.ErrorIs(t, err, errOwnedRerankAdmission)
}
