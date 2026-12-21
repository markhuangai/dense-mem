package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEvalProfileBinding(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.json")
	const id = "123-musique-off-le-fixed-1"
	p, expected, err := loadEvaluationProfile("", path, false)
	require.Nil(t, expected)
	require.NoError(t, err)
	require.True(t, p.Refine() && p.Overlap() && p.Relax())
	require.False(t, p.Expansion())
	_, _, err = loadEvaluationProfile(id, path, true)
	require.Error(t, err)
	for _, body := range []string{`{}`, `{"run_id":"123-musique-off-le-fixed-1","profile":"l"}`, `{"run_id":"123-musique-off-le-fixed-1","profile":"le","extra":0}`, `{"run_id":"123-musique-off-le-fixed-1","profile":"le","profile":"le"}`} {
		require.NoError(t, os.WriteFile(path, []byte(body), 0600))
		_, _, err = loadEvaluationProfile(id, path, true)
		require.Error(t, err)
	}
	require.NoError(t, os.WriteFile(path, []byte(`{"run_id":"123-musique-off-le-fixed-1","profile":"le"}`), 0600))
	_, _, err = loadEvaluationProfile(id, path, false)
	require.Error(t, err)
	p, expected, err = loadEvaluationProfile(id, path, true)
	require.Equal(t, new(false), expected)
	require.NoError(t, err)
	require.True(t, p.Expansion() && p.Relax())
	require.False(t, p.Overlap() || p.Refine())
}

func TestEvalProfileRejectsRetiredBindings(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	t.Cleanup(clearEnv)
	t.Setenv("DENSE_MEM_EVAL_BINDING_SHA256", "obsolete")
	for _, run := range []string{"", "123-musique-off-le-fixed-1"} {
		t.Setenv("DENSE_MEM_EVAL_RECALL_RUN", run)
		_, err := Load()
		require.ErrorContains(t, err, "retired evaluation binding")
	}
	path := filepath.Join(t.TempDir(), "job.json")
	for _, suffix := range []string{"single", "multi_turn"} {
		run := "42-hotpotqa-off-" + suffix
		require.NoError(t, os.WriteFile(path, []byte(`{"run_id":"`+run+`","profile":""}`), 0600))
		_, _, err := loadEvaluationProfile(run, path, false)
		require.Error(t, err)
	}
}
