package evalharness

import (
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestReadManifestValidatesExecutionPins(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("RUNNER_ENVIRONMENT", "github-hosted")
	t.Setenv("GITHUB_RUN_ID", "42")
	t.Setenv("GITHUB_RUN_ATTEMPT", "1")
	valid := Manifest{Version: 1, RunID: "42-hotpotqa", WorkflowRunID: "42", SourceRevision: strings.Repeat("a", 40), Image: "ghcr.io/markhuangai/dense-mem@sha256:" + strings.Repeat("b", 64), RegistryHash: strings.Repeat("c", 64), Dataset: "hotpotqa", Mode: "fixtures", Operation: "prepare", SeedDir: "seed", BaseRelease: "v2.8.1-rc.5", Model: "dense-mem-testing", EmbeddingModel: "text-embedding-3-small", EmbeddingDimensions: 1536, ContextWindowTokens: 500000, ImportWorkers: 20, ModelDeadline: time.Now().UTC().Add(time.Hour).Truncate(time.Second), DataDir: "data", OutputDir: "public"}
	file := filepath.Join(t.TempDir(), "manifest.json")
	require.NoError(t, writeJSON(file, valid))
	actual, err := ReadManifest(file)
	require.NoError(t, err)
	require.Equal(t, valid, actual)
	for _, tc := range []struct {
		name          string
		workers, want int
	}{
		{"omitted", 0, 4}, {"minimum", 4, 4}, {"maximum", 10, 10}, {"too few", 3, 0}, {"too many", 11, 0},
	} {
		t.Run("answer workers "+tc.name, func(t *testing.T) {
			manifest := valid
			manifest.Operation, manifest.ImportWorkers, manifest.AnswerWorkers = "run", 0, tc.workers
			manifest.Condition, manifest.RunID = "off", "42-hotpotqa-off"
			manifest.SeedImage = "sha256:" + strings.Repeat("d", 64)
			require.NoError(t, writeJSON(file, manifest))
			read, err := ReadManifest(file)
			if tc.want == 0 {
				require.ErrorContains(t, err, "answer_workers must be 4..10")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, read.AnswerWorkers)
		})
	}
	for _, tc := range []struct {
		name, message string
		change        func(*Manifest)
	}{
		{"unknown operation", "workflow-internal operation", func(m *Manifest) { m.Operation = "retired" }},
		{"version", "identity", func(m *Manifest) { m.Version = 2 }},
		{"run identity", "identity", func(m *Manifest) { m.RunID = "" }},
		{"workflow run", "identity", func(m *Manifest) { m.WorkflowRunID = "43" }},
		{"source revision", "identity", func(m *Manifest) { m.SourceRevision = strings.Repeat("z", 40) }},
		{"image digest", "identity", func(m *Manifest) { m.Image = "ghcr.io/markhuangai/dense-mem:latest" }},
		{"public hosted preparation", "operation", func(m *Manifest) { m.Mode = "live" }},
		{"hosted AI review skip", "skipping AI security review", func(m *Manifest) {
			m.SkipAISecurityReview = true
			m.SeedImage = "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + strings.Repeat("d", 64)
		}},
		{"mode", "mode", func(m *Manifest) { m.Mode = "local" }},
		{"retired replay mode", "mode", func(m *Manifest) { m.Mode = "replay" }},
		{"dataset ownership", "dataset job", func(m *Manifest) { m.Dataset = "musique" }},
		{"model", "model and context", func(m *Manifest) { m.Model = "" }},
		{"provider URL as model", "model and context", func(m *Manifest) { m.Model = "https://provider.example/v1" }},
		{"embedding model", "model and context", func(m *Manifest) { m.EmbeddingModel = "another-model" }},
		{"retired embedding model", "model and context", func(m *Manifest) { m.EmbeddingModel = "@cf/baai/bge-m3" }},
		{"embedding dimensions", "model and context", func(m *Manifest) { m.EmbeddingDimensions = 512 }},
		{"retired embedding dimensions", "model and context", func(m *Manifest) { m.EmbeddingDimensions = 1024 }},
		{"context", "model and context", func(m *Manifest) { m.ContextWindowTokens = 16383 }},
		{"answer workers during preparation", "answer_workers applies only to scored evaluation", func(m *Manifest) { m.AnswerWorkers = 4 }},
		{"missing import workers", "import workers", func(m *Manifest) { m.ImportWorkers = 0 }},
		{"negative import workers", "import workers", func(m *Manifest) { m.ImportWorkers = -1 }},
		{"excessive import workers", "import workers", func(m *Manifest) { m.ImportWorkers = 101 }},
		{"data directory", "data and output", func(m *Manifest) { m.DataDir = "" }},
		{"output directory", "data and output", func(m *Manifest) { m.OutputDir = "" }},
		{"registry identity", "data and output", func(m *Manifest) { m.RegistryHash = "short" }},
		{"missing deadline", "deadline", func(m *Manifest) { m.ModelDeadline = time.Time{} }},
		{"extended deadline", "deadline", func(m *Manifest) { m.ModelDeadline = time.Now().Add(331 * time.Minute) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := valid
			tc.change(&manifest)
			require.NoError(t, writeJSON(file, manifest))
			_, err := ReadManifest(file)
			require.ErrorContains(t, err, tc.message)
		})
	}
	frozen := valid
	frozen.Mode, frozen.Operation, frozen.ImportWorkers = "live", "run", 0
	frozen.Phase, frozen.ReaderMode, frozen.MultiHop = "answers", "single", new(true)
	frozen.RunID, frozen.Condition = "42-hotpotqa-off", "off"
	frozen.SeedImage = "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + strings.Repeat("d", 64)
	require.NoError(t, writeJSON(file, frozen))
	actual, err = ReadManifest(file)
	require.NoError(t, err)
	require.Equal(t, frozen.SeedImage, actual.PostgresRuntimeImage())
	t.Run("standalone preview digest", func(t *testing.T) {
		t.Setenv("EVAL_PR_NUMBER", "")
		m := valid
		m.Image = "ghcr.io/markhuangai/dense-mem-preview@sha256:" + strings.Repeat("b", 64)
		require.NoError(t, writeJSON(file, m))
		_, err := ReadManifest(file)
		require.NoError(t, err)
		m.Image = strings.Replace(m.Image, "@sha256", ":test-43@sha256", 1)
		require.NoError(t, writeJSON(file, m))
		_, err = ReadManifest(file)
		require.Error(t, err)
	})
	t.Run("own PR retrieval image", func(t *testing.T) {
		t.Setenv("EVAL_PR_NUMBER", "43")
		m := frozen
		m.PR = "43"
		m.Phase = "retrieval"
		m.ReaderMode, m.MultiHop = "", nil
		m.Pass = "b-live-1"
		m.RunID = m.DatasetRunID()
		for _, tag := range []string{"", ":test-43", ":test-44", ":test-0", ":latest"} {
			m.Image = "ghcr.io/markhuangai/dense-mem-preview" + tag + "@sha256:" + strings.Repeat("a", 64)
			require.NoError(t, writeJSON(file, m))
			_, err := ReadManifest(file)
			if tag == "" || tag == ":test-43" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		}
		m.Image = frozen.Image
		m.Pass = "unknown"
		require.NoError(t, writeJSON(file, m))
		_, err := ReadManifest(file)
		require.ErrorContains(t, err, "retrieval pass")
	})
	for _, tc := range []struct {
		name, message string
		change        func(*Manifest)
	}{
		{"scoring without a condition", "requires topic maintenance to be disabled", func(m *Manifest) { m.RunID, m.Condition = "42-hotpotqa", "" }},
		{"unknown condition", "requires topic maintenance to be disabled", func(m *Manifest) { m.Condition = "both" }},
		{"retired condition", "requires topic maintenance to be disabled", func(m *Manifest) { m.Condition = "on" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := frozen
			tc.change(&manifest)
			require.NoError(t, writeJSON(file, manifest))
			_, err := ReadManifest(file)
			require.ErrorContains(t, err, tc.message)
		})
	}
	for _, tc := range []struct{ key, value string }{
		{"GITHUB_ACTIONS", "false"}, {"RUNNER_ENVIRONMENT", "self-hosted"}, {"GITHUB_RUN_ID", ""}, {"GITHUB_RUN_ATTEMPT", "2"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			t.Setenv(tc.key, tc.value)
			require.NoError(t, writeJSON(file, valid))
			_, err := ReadManifest(file)
			require.ErrorContains(t, err, "fresh GitHub-hosted")
		})
	}
}

func TestReadManifestPermitsOnlyPublicSeedOperationsLocally(t *testing.T) {
	buildID := "local-" + strings.Repeat("a", 32)
	t.Setenv("GITHUB_ACTIONS", "")
	t.Setenv("EVAL_LOCAL_SEED_ID", buildID)
	base := Manifest{Version: 1, RunID: buildID + "-hotpotqa", SeedBuildID: buildID, SourceRevision: strings.Repeat("a", 40), Image: "ghcr.io/markhuangai/dense-mem@sha256:" + strings.Repeat("b", 64), RegistryHash: strings.Repeat("c", 64), Dataset: "hotpotqa", Mode: "live", SeedDir: "seed", BaseRelease: "v2.8.1-rc.5", Model: "dense-mem-testing", EmbeddingModel: "text-embedding-3-small", EmbeddingDimensions: 1536, ContextWindowTokens: 500000, ModelDeadline: time.Now().UTC().Add(time.Hour), DataDir: "data", OutputDir: "public"}
	for _, tc := range []struct {
		operation string
		workers   int
	}{
		{"bootstrap", 20}, {"prepare", 40}, {"verify-seed", 0},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			manifest := base
			manifest.Operation, manifest.ImportWorkers = tc.operation, tc.workers
			if tc.operation == "verify-seed" {
				manifest.SeedImage = "sha256:" + strings.Repeat("d", 64)
			}
			file := filepath.Join(t.TempDir(), "manifest.json")
			require.NoError(t, writeJSON(file, manifest))
			actual, err := ReadManifest(file)
			require.NoError(t, err)
			require.Equal(t, manifest, actual)
		})
	}

	for _, tc := range []struct {
		name   string
		change func(*Manifest)
	}{
		{"scoring", func(m *Manifest) { m.Operation = "run" }},
		{"retired ontology preparation", func(m *Manifest) { m.Operation = "bake-ontology" }},
		{"fixtures", func(m *Manifest) { m.Mode = "fixtures" }},
		{"hosted identity", func(m *Manifest) { m.WorkflowRunID = "42" }},
		{"different local build", func(m *Manifest) { m.SeedBuildID = "local-" + strings.Repeat("f", 32) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := base
			manifest.Operation, manifest.ImportWorkers = "prepare", 20
			tc.change(&manifest)
			file := filepath.Join(t.TempDir(), "manifest.json")
			require.NoError(t, writeJSON(file, manifest))
			_, err := ReadManifest(file)
			require.ErrorContains(t, err, "local execution permits only public seed preparation and restore verification")
		})
	}

	prepare := base
	prepare.Operation, prepare.ImportWorkers, prepare.SkipAISecurityReview = "prepare", 20, true
	prepare.SeedImage = "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + strings.Repeat("d", 64)
	file := filepath.Join(t.TempDir(), "manifest.json")
	require.NoError(t, writeJSON(file, prepare))
	actual, err := ReadManifest(file)
	require.NoError(t, err)
	require.Equal(t, prepare, actual)
	for _, tc := range []struct {
		name   string
		change func(*Manifest)
	}{
		{"bootstrap", func(m *Manifest) { m.Operation = "bootstrap" }},
		{"restore verification", func(m *Manifest) { m.Operation, m.ImportWorkers = "verify-seed", 0 }},
		{"unpinned bootstrap", func(m *Manifest) { m.SeedImage = "ghcr.io/markhuangai/dense-mem-eval-postgres:bootstrap-latest" }},
	} {
		t.Run("AI review skip during "+tc.name, func(t *testing.T) {
			manifest := prepare
			tc.change(&manifest)
			require.NoError(t, writeJSON(file, manifest))
			_, err := ReadManifest(file)
			require.ErrorContains(t, err, "skipping AI security review requires preparation from a public seed bootstrap")
		})
	}

	prepare.ResumeScope, prepare.SkipAISecurityReview = &Scope{}, false
	require.NoError(t, writeJSON(file, prepare))
	actual, err = ReadManifest(file)
	require.NoError(t, err)
	require.Equal(t, prepare, actual)
	for _, tc := range []struct {
		name   string
		change func(*Manifest)
	}{
		{"bootstrap", func(m *Manifest) { m.Operation = "bootstrap" }},
		{"restore verification", func(m *Manifest) { m.Operation, m.ImportWorkers = "verify-seed", 0 }},
		{"intake proof", func(m *Manifest) { m.IntakeProof, m.Image = true, "sha256:"+strings.Repeat("a", 64) }},
		{"unpinned bootstrap", func(m *Manifest) { m.SeedImage = "" }},
	} {
		t.Run("resume during "+tc.name, func(t *testing.T) {
			m := prepare
			tc.change(&m)
			require.NoError(t, writeJSON(file, m))
			_, err := ReadManifest(file)
			require.ErrorContains(t, err, "resuming requires a local public seed build")
		})
	}
}

func TestReadManifestHostedSeedRefresh(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("RUNNER_ENVIRONMENT", "github-hosted")
	t.Setenv("GITHUB_RUN_ATTEMPT", "1")
	t.Setenv("GITHUB_RUN_ID", "42")
	t.Setenv("GITHUB_WORKFLOW_REF", "markhuangai/dense-mem/.github/workflows/refresh-evaluation-seeds.yml@refs/heads/main")
	m := Manifest{Version: 1, WorkflowRunID: "42", RunID: "42-hotpotqa", Dataset: "hotpotqa", Mode: "live", Operation: "verify-seed",
		SourceRevision: strings.Repeat("a", 40), Image: "ghcr.io/markhuangai/dense-mem@sha256:" + strings.Repeat("b", 64),
		RegistryHash: strings.Repeat("c", 64), SeedDir: "seed", DataDir: "data", OutputDir: "public", Model: "dense-mem-testing",
		EmbeddingModel: "text-embedding-3-small", EmbeddingDimensions: 1536, ContextWindowTokens: 500000, ModelDeadline: time.Now().Add(time.Hour)}
	t.Setenv("EVAL_DATASET", m.Dataset)
	t.Setenv("EVAL_SOURCE_REVISION", m.SourceRevision)
	t.Setenv("EVAL_IMAGE", m.Image)
	file := filepath.Join(t.TempDir(), "manifest.json")
	for _, image := range []string{"ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + strings.Repeat("d", 64), "sha256:" + strings.Repeat("e", 64)} {
		m.SeedImage = image
		t.Setenv("EVAL_REFRESH_IMAGE", image)
		require.NoError(t, writeJSON(file, m))
		got, err := ReadManifest(file)
		require.NoError(t, err)
		require.Equal(t, image, got.PostgresRuntimeImage())
	}
	for _, mutate := range []func(*Manifest){
		func(m *Manifest) { m.Operation = "prepare" },
		func(m *Manifest) { m.Operation = "bootstrap" },
		func(m *Manifest) { m.IntakeProof = true },
		func(m *Manifest) { m.SkipAISecurityReview = true },
		func(m *Manifest) { m.ResumeScope = &Scope{} },
		func(m *Manifest) { m.SourceRevision = strings.Repeat("0", 40) },
		func(m *Manifest) { m.Image += "1" },
		func(m *Manifest) { m.SeedImage = "sha256:" + strings.Repeat("a", 64) },
	} {
		invalid := m
		mutate(&invalid)
		require.NoError(t, writeJSON(file, invalid))
		_, err := ReadManifest(file)
		require.Error(t, err)
	}
	t.Setenv("GITHUB_WORKFLOW_REF", "markhuangai/dense-mem/.github/workflows/evaluation.yml@refs/heads/main")
	require.NoError(t, writeJSON(file, m))
	_, err := ReadManifest(file)
	require.Error(t, err)
}

func TestRecallHopManifestAndRegistryBinding(t *testing.T) {
	for _, policy := range []string{"single", "multi_turn"} {
		m := splitFixture(t, policy)
		m.Version = 3
		m.RecallTrial = "hop"
		m.Strategy = "ordinary"
		if policy == "single" {
			m.Strategy = "generation_hop"
		}
		m.Mode = "live"
		m.Model = "dense-mem-testing"
		m.ContextWindowTokens = 500000
		m.Image = "ghcr.io/markhuangai/dense-mem-preview:test-" + m.PR + "@sha256:" + strings.Repeat("a", 64)
		m.SeedImage = "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + strings.Repeat("b", 64)
		m.HopCanonicalHash = strings.Repeat("1", 64)
		m.HopMappingHash = strings.Repeat("2", 64)
		registry, err := ReadRegistry("../../tests/eval/datasets.json")
		require.NoError(t, err)
		var cells []string
		pins := map[string]map[string]string{}
		for _, d := range registry.Datasets {
			pins[d.ID] = map[string]string{"image": m.SeedImage, "mapping_sha256": m.HopMappingHash, "canonical_sha256": m.HopCanonicalHash}
			cells = append(cells, `{"dataset":"`+d.ID+`","strategy":"generation_hop","reader_policy":"single"}`, `{"dataset":"`+d.ID+`","strategy":"ordinary","reader_policy":"multi_turn"}`)
		}
		matrix := `{"version":2,"recall_trial":"hop","cells":[` + strings.Join(cells, ",") + `]}`
		p, err := json.Marshal(pins)
		require.NoError(t, err)
		m.ManifestHash = bytesHash([]byte(matrix))
		for k, v := range map[string]string{"GITHUB_SHA": m.SourceRevision, "GITHUB_WORKFLOW_SHA": m.SourceRevision, "GITHUB_REPOSITORY": m.SourceRepository,
			"EVAL_TRIAL_MANIFEST": matrix, "EVAL_MANIFEST_SHA256": m.ManifestHash, "EVAL_PINNED_SEEDS": string(p), "EVAL_RECALL_TRIAL": "hop", "EVAL_TRIAL_STRATEGY": m.Strategy,
			"EVAL_IMAGE": m.Image, "EVAL_SEED_IMAGE": m.SeedImage, "EVAL_MODE": "live"} {
			t.Setenv(k, v)
		}
		path := filepath.Join(t.TempDir(), "manifest.json")
		require.NoError(t, writeJSON(path, m))
		actual, err := ReadManifest(path)
		require.NoError(t, err)
		require.NoError(t, actual.VerifyTrialMatrix(registry))
		badRegistry := registry
		badRegistry.Datasets = append([]Dataset(nil), registry.Datasets...)
		badRegistry.Datasets[1] = badRegistry.Datasets[0]
		require.Error(t, actual.VerifyTrialMatrix(badRegistry))
		for _, change := range []func(*Manifest){func(v *Manifest) { v.RecallTrial = "split" }, func(v *Manifest) { v.Strategy = "swapped" }, func(v *Manifest) { v.ReaderPolicy = "other" },
			func(v *Manifest) { v.HopCanonicalHash = v.HopMappingHash }, func(v *Manifest) { v.HopMappingHash = "" }, func(v *Manifest) { v.Image = v.SeedImage }, func(v *Manifest) { v.Mode = "fixtures" },
			func(v *Manifest) { v.Version = 2 }, func(v *Manifest) { v.BaseRevision = strings.Repeat("e", 40) }} {
			bad := m
			change(&bad)
			require.NoError(t, writeJSON(path, bad))
			_, err := ReadManifest(path)
			require.Error(t, err)
		}
	}
}

func TestReaderModeSelection(t *testing.T) {
	for key, value := range map[string]string{"GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted", "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1"} {
		t.Setenv(key, value)
	}
	file := filepath.Join(t.TempDir(), "manifest.json")
	m := Manifest{Version: 1, WorkflowRunID: "42", RunID: "42-hotpotqa-off", Mode: "live", Phase: "answers", Operation: "run", Condition: "off", Dataset: "hotpotqa", SourceRevision: strings.Repeat("a", 40), Image: "ghcr.io/markhuangai/dense-mem@sha256:" + strings.Repeat("b", 64), RegistryHash: strings.Repeat("c", 64), SeedImage: "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + strings.Repeat("d", 64), SeedDir: "seed", DataDir: "data", OutputDir: "out", Model: "test", EmbeddingModel: "text-embedding-3-small", EmbeddingDimensions: 1536, ContextWindowTokens: 500000, ModelDeadline: time.Now().Add(time.Hour)}
	for _, mode := range []string{"single", "single+multiple", "single multiple", "multi_turn", "both", ""} {
		for _, hop := range []bool{true, false} {
			t.Setenv("EVAL_READER_MODE", mode)
			t.Setenv("EVAL_MULTI_HOP", strconv.FormatBool(hop))
			m.ReaderMode, m.MultiHop = mode, &hop
			require.NoError(t, writeJSON(file, m))
			got, err := ReadManifest(file)
			if mode != "single" && mode != "single+multiple" {
				require.Error(t, err)
				continue
			}
			require.NoError(t, err)
			require.Equal(t, hop, got.MultiHopEnabled())
			require.Equal(t, mode, got.ReaderMode)
			t.Setenv("EVAL_READER_MODE", "wrong")
			_, err = ReadManifest(file)
			require.Error(t, err)
			t.Setenv("EVAL_READER_MODE", mode)
			t.Setenv("EVAL_MULTI_HOP", strconv.FormatBool(!hop))
			_, err = ReadManifest(file)
			require.Error(t, err)
		}
	}
}
