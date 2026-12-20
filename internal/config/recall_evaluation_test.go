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
	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"github.com/stretchr/testify/require"
)

func TestEvalProfileBinding(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.json")
	const id = "123-musique-off-le-fixed-1"
	p, expected, err := loadEvaluationProfile("", path, false, new(rerankwire.CallScope))
	require.Nil(t, expected)
	require.NoError(t, err)
	require.True(t, p.Refine() && p.Overlap() && p.Relax())
	require.False(t, p.Expansion())
	_, _, err = loadEvaluationProfile(id, path, true, new(rerankwire.CallScope))
	require.Error(t, err)
	for _, body := range []string{`{}`, `{"run_id":"123-musique-off-le-fixed-1","profile":"l"}`, `{"run_id":"123-musique-off-le-fixed-1","profile":"le","extra":0}`, `{"run_id":"123-musique-off-le-fixed-1","profile":"le","profile":"le"}`} {
		require.NoError(t, os.WriteFile(path, []byte(body), 0600))
		_, _, err = loadEvaluationProfile(id, path, true, new(rerankwire.CallScope))
		require.Error(t, err)
	}
	require.NoError(t, os.WriteFile(path, []byte(`{"run_id":"123-musique-off-le-fixed-1","profile":"le"}`), 0600))
	_, _, err = loadEvaluationProfile(id, path, false, new(rerankwire.CallScope))
	require.Error(t, err)
	p, expected, err = loadEvaluationProfile(id, path, true, new(rerankwire.CallScope))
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
		profile, expected, err := loadEvaluationProfile(run, path, false, new(rerankwire.CallScope))
		require.Equal(t, new(false), expected)
		require.NoError(t, err)
		require.Empty(t, profile)
		require.True(t, profile.Overlap() && profile.Relax() && profile.Refine())
		_, _, err = loadEvaluationProfile(run, path, true, new(rerankwire.CallScope))
		require.Error(t, err)
		for _, bad := range []string{
			strings.Replace(data, `"profile":""`, `"profile":"b"`, 1),
			strings.Replace(data, `"reader_policy":"`+policy, `"reader_policy":"other`, 1),
			strings.Replace(data, `"split"`, `"sweep"`, 1),
			strings.Replace(data, strings.Repeat("a", 64), "", 1),
			strings.Replace(data, `"profile"`, `"prompt":"input","profile"`, 1),
		} {
			require.NoError(t, os.WriteFile(path, []byte(bad), 0600))
			_, _, err = loadEvaluationProfile(run, path, false, new(rerankwire.CallScope))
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
		_, expected, err := loadEvaluationProfile(b.RunID, file, false, new(rerankwire.CallScope))
		require.NoError(t, err)
		require.Equal(t, &on, expected)
		t.Setenv("DENSE_MEM_EVAL_BINDING_SHA256", strings.Repeat("0", 64))
		_, _, err = loadEvaluationProfile(b.RunID, file, false, new(rerankwire.CallScope))
		require.Error(t, err)
		for _, change := range []func(*rc.SplitBinding){
			func(v *rc.SplitBinding) { v.Dataset = "musique" }, func(v *rc.SplitBinding) { v.Trial = "split" }, func(v *rc.SplitBinding) { v.Strategy = "invalid" },
			func(v *rc.SplitBinding) { v.SeedVersion = "latest" }, func(v *rc.SplitBinding) { v.SeedImage = v.Image }, func(v *rc.SplitBinding) { v.PR = "82" },
			func(v *rc.SplitBinding) { v.Source = "" }, func(v *rc.SplitBinding) { v.Canonical = "" },
		} {
			bad := b
			change(&bad)
			write(bad)
			_, _, err := loadEvaluationProfile(b.RunID, file, false, new(rerankwire.CallScope))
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

func TestRecallHopRerankServerOwnsScopeOnBothReaders(t *testing.T) {
	for _, reader := range []string{"single", "multi_turn"} {
		head := strings.Repeat("c", 40)
		b := rc.SplitBinding{RunID: "42-hotpotqa-off-" + reader, Trial: rerankwire.Trial, ReaderPolicy: reader, ManifestHash: strings.Repeat("f", 64),
			HopPreviewBinding: rc.HopPreviewBinding{Dataset: "hotpotqa", PR: "81", Source: head, Base: strings.Repeat("b", 40),
				Image: "ghcr.io/markhuangai/dense-mem-preview:test-81@sha256:" + strings.Repeat("a", 64), Registry: strings.Repeat("1", 64),
				SeedVersion: "20261215T154439000Z-v2.9.6", SeedImage: "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + strings.Repeat("2", 64),
				Mapping: strings.Repeat("3", 64), Canonical: strings.Repeat("4", 64)},
			RerankBinding: rerankwire.JobBinding{Version: rerankwire.JobBindingVersion, WorkflowRunID: "42", RunAttempt: 1, JobID: "70", WorkflowSHA: head, HeadRef: "refs/heads/feature"}}
		b.Strategy, _ = rc.TrialStrategy(b.Trial, reader)
		path := filepath.Join(t.TempDir(), "profile.json")
		check := func(row rc.SplitBinding, raw func([]byte) []byte) (rerankwire.CallScope, *bool, error) {
			data, err := json.Marshal(row)
			require.NoError(t, err)
			if raw != nil {
				data = raw(data)
			}
			require.NoError(t, os.WriteFile(path, data, 0600))
			t.Setenv("DENSE_MEM_EVAL_BINDING_SHA256", fmt.Sprintf("%x", sha256.Sum256(data)))
			var scope rerankwire.CallScope
			_, enabled, err := loadEvaluationProfile(b.RunID, path, false, &scope)
			return scope, enabled, err
		}
		scope, on, err := check(b, nil)
		require.NoError(t, err)
		require.NotNil(t, on)
		require.Equal(t, reader == "single", *on)
		require.Equal(t, rerankwire.CallScope{WorkflowRunID: "42", RunAttempt: 1, JobID: "70", Dataset: "hotpotqa", Strategy: b.Strategy}, scope)
		for _, mutate := range []func(*rc.SplitBinding){
			func(r *rc.SplitBinding) { r.RerankBinding.WorkflowRunID = "43" },
			func(r *rc.SplitBinding) { r.RerankBinding.WorkflowSHA = r.Base },
			func(r *rc.SplitBinding) { r.RerankBinding.HeadRef = "refs/heads/main" },
			func(r *rc.SplitBinding) { r.Trial = "hop"; r.Strategy, _ = rc.TrialStrategy(r.Trial, reader) },
			func(r *rc.SplitBinding) { r.RerankBinding = rerankwire.JobBinding{} },
		} {
			bad := b
			mutate(&bad)
			zero, _, err := check(bad, nil)
			require.Error(t, err)
			require.Empty(t, zero.JobID)
		}
		b.Trial = "hop"
		b.Strategy, _ = rc.TrialStrategy(b.Trial, reader)
		b.RerankBinding = rerankwire.JobBinding{}
		for _, unused := range []string{"null", "{}"} {
			_, _, err := check(b, func(data []byte) []byte {
				return []byte(strings.TrimSuffix(string(data), "}") + `,"rerank_binding":` + unused + "}")
			})
			require.Error(t, err)
		}
	}
}

func TestRecallHopRerankDecisionAllowsSharedProviderKeyAndRequiresExactRoute(t *testing.T) {
	decisionEnvironment(t)
	in := inputs{
		"AI_API_KEY": "synthetic-embed", "AI_VERIFIER_API_KEY": "synthetic-reader",
		"AI_DECISION_PROVIDER": "openai", "AI_DECISION_API_URL": "https://api.openai.com/v1", "AI_DECISION_MODEL": "gpt-6-luna",
		"AI_DECISION_MAX_INPUT_TOKENS": "32000", "AI_DECISION_MAX_QUESTION_INPUT_TOKENS": "32000",
	}
	_, err := in.loadDecisionProviderConfig()
	require.ErrorContains(t, err, "AI_DECISION_API_KEY")
	for _, key := range []string{in["AI_API_KEY"], in["AI_VERIFIER_API_KEY"], "synthetic-decision"} {
		in["AI_DECISION_API_KEY"] = key
		route, err := in.loadDecisionProviderConfig()
		require.NoError(t, err)
		require.Equal(t, key, route.APIKey)
		require.NoError(t, verifyRerankProvider(route))
	}
}

func TestRecallHopRerankDecisionRejectsInvalidRoute(t *testing.T) {
	route := DecisionProviderConfig{Provider: "openai", AuthMode: DecisionAPIKey, APIKey: "synthetic-decision", APIURL: "https://api.openai.com/v1", Model: "gpt-6-luna",
		MaxInputTokens: 32000, MaxQuestionInputTokens: 32000, TimeoutSeconds: 10, MaxConcurrency: 4}
	for _, mutate := range []func(*DecisionProviderConfig){
		func(c *DecisionProviderConfig) { c.APIKey = "" },
		func(c *DecisionProviderConfig) { c.APIURL = "https://other.invalid/v1" }, func(c *DecisionProviderConfig) { c.Model = "other" },
		func(c *DecisionProviderConfig) { c.AuthMode = DecisionManagedIdentity }, func(c *DecisionProviderConfig) { c.MaxInputTokens++ },
		func(c *DecisionProviderConfig) { c.MaxQuestionInputTokens-- }, func(c *DecisionProviderConfig) { c.TimeoutSeconds++ },
		func(c *DecisionProviderConfig) { c.MaxConcurrency-- }, func(c *DecisionProviderConfig) { c.LongContextEnabled = true },
		func(c *DecisionProviderConfig) { c.QuestionInputInheritsRequest = true },
	} {
		bad := route
		mutate(&bad)
		require.Error(t, verifyRerankProvider(bad))
	}
}
