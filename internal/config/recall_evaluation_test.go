package config

import (
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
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
