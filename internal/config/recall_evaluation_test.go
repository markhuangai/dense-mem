package config

import (
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEvalProfileBinding(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.json")
	const id = "123-musique-off-le-fixed-1"
	p, err := loadEvaluationProfile("", path, false)
	require.NoError(t, err)
	require.True(t, p.Refine() && p.Overlap() && p.Relax())
	require.False(t, p.Expansion())
	_, err = loadEvaluationProfile(id, path, true)
	require.Error(t, err)
	for _, body := range []string{`{}`, `{"run_id":"123-musique-off-le-fixed-1","profile":"l"}`, `{"run_id":"123-musique-off-le-fixed-1","profile":"le","extra":0}`, `{"run_id":"123-musique-off-le-fixed-1","profile":"le","profile":"le"}`} {
		require.NoError(t, os.WriteFile(path, []byte(body), 0600))
		_, err = loadEvaluationProfile(id, path, true)
		require.Error(t, err)
	}
	require.NoError(t, os.WriteFile(path, []byte(`{"run_id":"123-musique-off-le-fixed-1","profile":"le"}`), 0600))
	_, err = loadEvaluationProfile(id, path, false)
	require.Error(t, err)
	p, err = loadEvaluationProfile(id, path, true)
	require.NoError(t, err)
	require.True(t, p.Expansion() && p.Relax())
	require.False(t, p.Overlap() || p.Refine())
}

func TestSplitEvaluationServerBinding(t *testing.T) {
	for _, policy := range []string{"single", "multi_turn"} {
		path := filepath.Join(t.TempDir(), "profile.json")
		run := "42-hotpotqa-off-" + policy
		data := `{"run_id":"` + run + `","profile":"","recall_trial":"split","reader_policy":"` + policy + `","manifest_sha256":"` + strings.Repeat("a", 64) + `"}`
		require.NoError(t, os.WriteFile(path, []byte(data), 0600))
		profile, err := loadEvaluationProfile(run, path, false)
		require.NoError(t, err)
		require.Empty(t, profile)
		require.True(t, profile.Overlap() && profile.Relax() && profile.Refine())
		_, err = loadEvaluationProfile(run, path, true)
		require.Error(t, err)
		for _, bad := range []string{
			strings.Replace(data, `"profile":""`, `"profile":"b"`, 1),
			strings.Replace(data, `"reader_policy":"`+policy, `"reader_policy":"other`, 1),
			strings.Replace(data, `"split"`, `"sweep"`, 1),
			strings.Replace(data, strings.Repeat("a", 64), "", 1),
			strings.Replace(data, `"profile"`, `"prompt":"input","profile"`, 1),
		} {
			require.NoError(t, os.WriteFile(path, []byte(bad), 0600))
			_, err = loadEvaluationProfile(run, path, false)
			require.Error(t, err)
		}
	}
}
