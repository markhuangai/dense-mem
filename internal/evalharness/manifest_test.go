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
		{"version", "manifest version", func(m *Manifest) { m.Version = 2 }},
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
	frozen.ScoringSet = scoringFull
	frozen.Phase, frozen.ReaderMode, frozen.MultiHop = "answers", "single", new(true)
	frozen.RunID, frozen.Condition = "42-hotpotqa-off", "off"
	frozen.SeedImage = "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + strings.Repeat("d", 64)
	require.NoError(t, writeJSON(file, frozen))
	actual, err = ReadManifest(file)
	require.NoError(t, err)
	require.Equal(t, frozen.SeedImage, actual.PostgresRuntimeImage())
	t.Run("bind live scoring set and isolate fixtures", func(t *testing.T) {
		read := func(m Manifest, set string) error {
			t.Setenv("EVAL_SCORING_SET", set)
			require.NoError(t, writeJSON(file, m))
			_, err := ReadManifest(file)
			return err
		}
		require.ErrorContains(t, read(frozen, scoringQuick), "scoring_set")
		quick := frozen
		quick.ScoringSet = scoringQuick
		require.NoError(t, read(quick, scoringQuick))
		require.ErrorContains(t, read(quick, scoringFull), "scoring_set")
		quick.ScoringSet = "custom"
		require.ErrorContains(t, read(quick, "custom"), "scoring_set")
		quick.ScoringSet = scoringSmoke
		require.ErrorContains(t, read(quick, scoringSmoke), "smoke requires")
		require.NoError(t, read(valid, scoringFull))
		require.ErrorContains(t, read(valid, scoringQuick), "live shared answers")
	})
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
		m.ScoringSet = ""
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
		{"scoring without a condition", "topic condition differs from requested dataset job", func(m *Manifest) { m.RunID, m.Condition = "42-hotpotqa", "" }},
		{"unknown condition", "topic condition differs from requested dataset job", func(m *Manifest) { m.Condition = "both" }},
		{"retired condition", "topic condition differs from requested dataset job", func(m *Manifest) { m.Condition = "on" }},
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
	t.Run("Topic generation budget", func(t *testing.T) {
		m := base
		m.Operation, m.BaseRelease, m.HeadingPolicy = "prepare-topics", "v2.9.9", "remember.heading.v1"
		m.SeedImage = "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + strings.Repeat("d", 64)
		m.ExpectedHeadings = &HeadingMeasurement{Policy: m.HeadingPolicy, Titles: 1, Vectors: 1, Digest: m.RegistryHash, Contract: m.RegistryHash, Generation: m.RegistryHash}
		t.Setenv("EVAL_DATASET", m.Dataset)
		t.Setenv("EVAL_SOURCE_REVISION", m.SourceRevision)
		t.Setenv("EVAL_IMAGE", m.Image)
		t.Setenv("EVAL_SEED_IMAGE", m.SeedImage)
		file := filepath.Join(t.TempDir(), "manifest.json")
		for _, workers := range []int{4, 48, 64, 0, 13, 68} {
			m.TopicWorkers = workers
			require.NoError(t, writeJSON(file, m))
			_, err := ReadManifest(file)
			if workers == 4 || workers == 48 || workers == 64 {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "Topic generation worker budget")
			}
		}
		m.Operation, m.TopicWorkers = "verify-seed", 4
		require.NoError(t, writeJSON(file, m))
		_, err := ReadManifest(file)
		require.ErrorContains(t, err, "Topic workers require local Topic preparation")
	})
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

func TestReadManifestRejectsRetired(t *testing.T) {
	for key, value := range map[string]string{"GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted", "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1", "EVAL_PR_NUMBER": "42"} {
		t.Setenv(key, value)
	}
	file := filepath.Join(t.TempDir(), "manifest.json")
	m := Manifest{Version: 1, WorkflowRunID: "42", RunID: "42-hotpotqa-off-b-fixed-1", PR: "42", Mode: "live", Phase: "retrieval", Pass: "b-fixed-1", Operation: "run", Condition: "off", Dataset: "hotpotqa", SourceRevision: strings.Repeat("a", 40), Image: "ghcr.io/markhuangai/dense-mem@sha256:" + strings.Repeat("b", 64), RegistryHash: strings.Repeat("c", 64), SeedImage: "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + strings.Repeat("d", 64), SeedDir: "seed", DataDir: "data", OutputDir: "out", Model: "test", EmbeddingModel: "text-embedding-3-small", EmbeddingDimensions: 1536, ContextWindowTokens: 500000, ModelDeadline: time.Now().Add(time.Hour)}
	require.NoError(t, writeJSON(file, m))
	_, err := ReadManifest(file)
	require.NoError(t, err)
	for _, key := range []string{"EVAL_RECALL_TRIAL", "EVAL_TRIAL_STRATEGY", "EVAL_READER_POLICY", "EVAL_TRIAL_MANIFEST", "EVAL_MANIFEST_SHA256", "EVAL_SMOKE"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "retired")
			_, err := ReadManifest(file)
			require.ErrorContains(t, err, "retired evaluation selector")
		})
	}
	raw, err := json.Marshal(m)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(raw, &fields))
	for _, key := range []string{"recall_trial", "reader_policy", "retrieval_strategy", "manifest_sha256", "hop_mapping_sha256", "hop_canonical_sha256", "smoke"} {
		fields[key] = "retired"
		require.NoError(t, writeJSON(file, fields))
		_, err = ReadManifest(file)
		require.Error(t, err, key)
		delete(fields, key)
	}
	for _, mutate := range []func(*Manifest){
		func(m *Manifest) { m.Version = 2 }, func(m *Manifest) { m.Version = 3 },
		func(m *Manifest) { m.Phase = "previous_prompt"; m.Pass = ""; m.RunID = m.DatasetRunID() },
		func(m *Manifest) { m.ReaderMode = readerSingle }, func(m *Manifest) { m.MultiHop = new(false) },
		func(m *Manifest) { m.RunID += "-single" },
	} {
		bad := m
		mutate(&bad)
		require.NoError(t, writeJSON(file, bad))
		_, err := ReadManifest(file)
		require.Error(t, err)
	}
}

func TestReaderModeSelection(t *testing.T) {
	for key, value := range map[string]string{"GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "github-hosted", "GITHUB_RUN_ID": "42", "GITHUB_RUN_ATTEMPT": "1"} {
		t.Setenv(key, value)
	}
	file := filepath.Join(t.TempDir(), "manifest.json")
	m := Manifest{Version: 1, WorkflowRunID: "42", RunID: "42-hotpotqa-off", Mode: "live", Phase: "answers", Operation: "run", Condition: "off", Dataset: "hotpotqa", SourceRevision: strings.Repeat("a", 40), Image: "ghcr.io/markhuangai/dense-mem@sha256:" + strings.Repeat("b", 64), RegistryHash: strings.Repeat("c", 64), SeedImage: "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:" + strings.Repeat("d", 64), SeedDir: "seed", DataDir: "data", OutputDir: "out", Model: "test", EmbeddingModel: "text-embedding-3-small", EmbeddingDimensions: 1536, ContextWindowTokens: 500000, ModelDeadline: time.Now().Add(time.Hour)}
	m.ScoringSet = scoringFull
	for _, mode := range []string{"single", "single+multiple", "single multiple", "multi_turn", "both", ""} {
		for _, hop := range []bool{true, false} {
			t.Setenv("EVAL_READER_MODE", mode)
			t.Setenv("EVAL_MULTI_HOP", strconv.FormatBool(hop))
			m.ReaderMode, m.MultiHop = mode, &hop
			require.NoError(t, writeJSON(file, m))
			got, err := ReadManifest(file)
			if mode != "single" && (mode != "single+multiple" || hop) {
				require.Error(t, err)
				continue
			}
			require.NoError(t, err)
			require.Equal(t, hop, got.MultiHopEnabled())
			require.Equal(t, mode, got.ReaderMode)
			for _, provider := range []string{"absent", "configured", "default", "other"} {
				m.DecisionProvider = provider
				require.NoError(t, writeJSON(file, m))
				t.Setenv("EVAL_DECISION_PROVIDER", provider)
				_, err = ReadManifest(file)
				require.Equal(t, provider == "other" || provider == "default", err != nil)
				t.Setenv("EVAL_DECISION_PROVIDER", "mismatch")
				_, err = ReadManifest(file)
				require.Error(t, err)
			}
			m.DecisionProvider = ""
			t.Setenv("EVAL_DECISION_PROVIDER", "")
			require.NoError(t, writeJSON(file, m))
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
