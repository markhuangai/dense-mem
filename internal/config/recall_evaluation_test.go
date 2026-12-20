package config

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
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

func TestSplitEvaluationServerBinding(t *testing.T) {
	for _, policy := range []string{"single", "multi_turn"} {
		path := filepath.Join(t.TempDir(), "profile.json")
		run := "42-hotpotqa-off-" + policy
		data := `{"run_id":"` + run + `","profile":"","recall_trial":"split","reader_policy":"` + policy + `","manifest_sha256":"` + strings.Repeat("a", 64) + `"}`
		require.NoError(t, os.WriteFile(path, []byte(data), 0600))
		profile, expected, err := loadEvaluationProfile(run, path, false)
		require.Equal(t, new(false), expected)
		require.NoError(t, err)
		require.Empty(t, profile)
		require.True(t, profile.Overlap() && profile.Relax() && profile.Refine())
		_, _, err = loadEvaluationProfile(run, path, true)
		require.Error(t, err)
		for _, bad := range []string{
			strings.Replace(data, `"profile":""`, `"profile":"b"`, 1),
			strings.Replace(data, `"reader_policy":"`+policy, `"reader_policy":"other`, 1),
			strings.Replace(data, `"split"`, `"sweep"`, 1),
			strings.Replace(data, strings.Repeat("a", 64), "", 1),
			strings.Replace(data, `"profile"`, `"prompt":"input","profile"`, 1),
		} {
			require.NoError(t, os.WriteFile(path, []byte(bad), 0600))
			_, _, err = loadEvaluationProfile(run, path, false)
			require.Error(t, err)
		}
	}
}

func TestRecallHopServerBindingRequiresExactImmutablePreview(t *testing.T) {
	for _, policy := range []string{"single", "multi_turn"} {
		b := rc.SplitBinding{RunID: "42-hotpotqa-off-" + policy, Trial: "hop", ReaderPolicy: policy, ManifestHash: strings.Repeat("f", 64)}
		b.Strategy, _ = rc.TrialStrategy("hop", policy)
		b.HopPreviewBinding = rc.HopPreviewBinding{Dataset: "hotpotqa", PR: "81", Source: strings.Repeat("c", 40), Base: strings.Repeat("b", 40),
			Image: "ghcr.io/markhuangai/dense-mem-preview:test-81@sha256:" + strings.Repeat("a", 64), Registry: strings.Repeat("1", 64),
			SeedVersion: "20261215T154439000Z-v2.9.6", SeedImage: "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + strings.Repeat("2", 64),
			Mapping: strings.Repeat("3", 64), Canonical: strings.Repeat("4", 64)}
		file := filepath.Join(t.TempDir(), "profile.json")
		write := func(v rc.SplitBinding) {
			body, err := json.Marshal(v)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(file, body, 0600))
			t.Setenv("DENSE_MEM_EVAL_BINDING_SHA256", fmt.Sprintf("%x", sha256.Sum256(body)))
		}
		on := policy == "single"
		write(b)
		_, expected, err := loadEvaluationProfile(b.RunID, file, false)
		require.NoError(t, err)
		require.Equal(t, &on, expected)
		t.Setenv("DENSE_MEM_EVAL_BINDING_SHA256", strings.Repeat("0", 64))
		_, _, err = loadEvaluationProfile(b.RunID, file, false)
		require.Error(t, err)
		for _, change := range []func(*rc.SplitBinding){
			func(v *rc.SplitBinding) { v.Dataset = "musique" }, func(v *rc.SplitBinding) { v.Trial = "split" }, func(v *rc.SplitBinding) { v.Strategy = "invalid" },
			func(v *rc.SplitBinding) { v.SeedVersion = "latest" }, func(v *rc.SplitBinding) { v.SeedImage = v.Image }, func(v *rc.SplitBinding) { v.PR = "82" },
			func(v *rc.SplitBinding) { v.Source = "" }, func(v *rc.SplitBinding) { v.Canonical = "" },
		} {
			bad := b
			change(&bad)
			write(bad)
			_, _, err := loadEvaluationProfile(b.RunID, file, false)
			require.Error(t, err)
		}
	}
}

func TestRecallHopVerifierBudgetIsBoundOnlyInEvaluation(t *testing.T) {
	require.NoError(t, checkHopEvaluationVerifierBudget(new(true), 491808, 8192, "o200k_base"))
	require.Error(t, checkHopEvaluationVerifierBudget(new(true), 491807, 8192, "o200k_base"))
	require.Error(t, checkHopEvaluationVerifierBudget(new(true), 491808, 8193, "o200k_base"))
	require.Error(t, checkHopEvaluationVerifierBudget(new(true), 491808, 8192, "cl100k_base"))
	require.NoError(t, checkHopEvaluationVerifierBudget(nil, 1234, 8193, "cl100k_base"))
	require.NoError(t, checkHopEvaluationVerifierBudget(new(false), 1234, 8193, "cl100k_base"))
}
