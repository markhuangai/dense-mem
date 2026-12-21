package evalharness

import (
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
)

var revisionPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
var previewPattern = regexp.MustCompile(`^ghcr\.io/markhuangai/dense-mem-preview(?::test-([1-9][0-9]*))?@sha256:[0-9a-f]{64}$`)
var passPattern = regexp.MustCompile(`^(b|l|overlap|default|legacy|e|le|ler)-(fixed-[12]|live-1)$|^(b|l|overlap|default)-live-2$`)
var prPattern = regexp.MustCompile(`^[1-9][0-9]*$`)
var imagePattern = regexp.MustCompile(`^ghcr\.io/markhuangai/dense-mem(?::[A-Za-z0-9._-]+)?@sha256:[0-9a-f]{64}$`)
var modelPattern = regexp.MustCompile(`^[A-Za-z0-9@][A-Za-z0-9_./:-]{0,127}$`)
var seedBuildPattern = regexp.MustCompile(`^local-[a-f0-9]{32}$`)
var localImagePattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

func RequireRunner() error {
	if os.Getenv("GITHUB_ACTIONS") != "true" || os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" || os.Getenv("GITHUB_RUN_ID") == "" || os.Getenv("GITHUB_RUN_ATTEMPT") != "1" {
		return errors.New("evaluation requires a fresh GitHub-hosted workflow run; local execution and job reruns are unsupported")
	}
	return nil
}

const (
	readerSingle = "single"
	readerBoth   = "single+multiple"
)

func (m Manifest) MultiHopEnabled() bool {
	return m.MultiHop == nil || *m.MultiHop
}

func (m Manifest) readerMode() string {
	if m.ReaderMode != "" {
		return m.ReaderMode
	}
	if m.Mode == "live" {
		return readerSingle
	}
	// Synthetic fixtures exercise both readers regardless of the live controls.
	return readerBoth
}

func readerPolicies(mode string) []string {
	switch mode {
	case readerSingle:
		return []string{"single"}
	case readerBoth:
		return []string{"single", "multi_turn"}
	default:
		return nil
	}
}

func ReadManifest(path string) (Manifest, error) {
	var manifest Manifest
	if err := readJSON(path, &manifest); err != nil {
		return manifest, err
	}
	if manifest.SeedBuildID == "" {
		if err := RequireRunner(); err != nil {
			return manifest, err
		}
		refresh := manifest.Operation == "verify-seed" && manifest.Mode == "live" &&
			os.Getenv("GITHUB_WORKFLOW_REF") == "markhuangai/dense-mem/.github/workflows/refresh-evaluation-seeds.yml@refs/heads/main" &&
			manifest.Dataset == os.Getenv("EVAL_DATASET") && manifest.PR == "" && manifest.Phase == "" &&
			manifest.SourceRevision == os.Getenv("EVAL_SOURCE_REVISION") && manifest.Image == os.Getenv("EVAL_IMAGE") &&
			imagePattern.MatchString(manifest.Image) && manifest.SeedImage == os.Getenv("EVAL_REFRESH_IMAGE")
		if manifest.WorkflowRunID != os.Getenv("GITHUB_RUN_ID") || (manifest.Mode == "live" && manifest.Operation != "run" && !refresh) {
			return manifest, errors.New("hosted execution manifest identity or operation is invalid")
		}
	} else if os.Getenv("GITHUB_ACTIONS") == "true" || manifest.WorkflowRunID != "" || manifest.Mode != "live" || !seedBuildPattern.MatchString(manifest.SeedBuildID) || manifest.SeedBuildID != os.Getenv("EVAL_LOCAL_SEED_ID") ||
		(manifest.Operation != "bootstrap" && manifest.Operation != "prepare" && manifest.Operation != "verify-seed") {
		return manifest, errors.New("local execution permits only public seed preparation and restore verification")
	}
	imageValid := imagePattern.MatchString(manifest.Image)
	if manifest.SeedBuildID == "" {
		if preview := previewPattern.FindStringSubmatch(manifest.Image); preview != nil {
			imageValid = manifest.PR == os.Getenv("EVAL_PR_NUMBER") && (manifest.PR == "" || prPattern.MatchString(manifest.PR)) && (preview[1] == "" || preview[1] == manifest.PR)
		}
	}
	if manifest.Phase != "" && manifest.Phase != "answers" {
		if manifest.SeedBuildID != "" || manifest.Operation != "run" || !prPattern.MatchString(manifest.PR) || manifest.PR != os.Getenv("EVAL_PR_NUMBER") ||
			(manifest.Phase != "retrieval" && manifest.Phase != "previous_prompt") {
			return manifest, errors.New("invalid PR evaluation phase")
		}
	}
	if manifest.Phase == "retrieval" && !passPattern.MatchString(manifest.Pass) || manifest.Phase != "retrieval" && manifest.Pass != "" {
		return manifest, errors.New("invalid retrieval pass")
	}
	if manifest.IntakeProof {
		imageValid = manifest.SeedBuildID != "" && localImagePattern.MatchString(manifest.Image) && (manifest.Operation == "prepare" || manifest.Operation == "verify-seed")
	}
	if manifest.SkipAISecurityReview && (manifest.SeedBuildID == "" || manifest.Operation != "prepare" || !seedImagePattern.MatchString(manifest.SeedImage)) {
		return manifest, errors.New("skipping AI security review requires preparation from a public seed bootstrap")
	}
	if manifest.ResumeScope != nil && (manifest.SeedBuildID == "" || manifest.Operation != "prepare" || manifest.IntakeProof || !seedImagePattern.MatchString(manifest.SeedImage)) {
		return manifest, errors.New("resuming requires a local public seed build and its pinned bootstrap")
	}
	if err := manifest.validateTrial(); err != nil {
		return manifest, err
	}
	if manifest.Operation == "run" && manifest.Mode == "live" && manifest.Phase == "" {
		return manifest, errors.New("missing live evaluation phase")
	}
	if manifest.Operation == "run" && manifest.Mode == "live" && manifest.Phase == "answers" && manifest.RecallTrial == "" {
		requested := os.Getenv("EVAL_READER_MODE")
		if requested == "" {
			requested = readerSingle
		}
		if manifest.ReaderMode != requested || readerPolicies(requested) == nil {
			return manifest, errors.New("reader_mode differs from the requested scoring job")
		}
		hop := os.Getenv("EVAL_MULTI_HOP")
		if hop == "" {
			hop = "true"
		}
		if manifest.MultiHop == nil || strconv.FormatBool(*manifest.MultiHop) != hop {
			return manifest, errors.New("multi_hop differs from the requested scoring job")
		}
	} else if manifest.ReaderMode != "" || manifest.MultiHop != nil {
		return manifest, errors.New("reader_mode and multi_hop require live shared answers")
	}
	if manifest.RunID == "" || !revisionPattern.MatchString(manifest.SourceRevision) || !imageValid {
		return manifest, errors.New("execution manifest identity is invalid")
	}
	if manifest.Mode != "live" && manifest.Mode != "fixtures" {
		return manifest, errors.New("invalid runner campaign mode")
	}
	if (manifest.Operation == "run" && manifest.Condition != scoringCondition) ||
		(manifest.Operation != "run" && manifest.Condition != "") {
		return manifest, errors.New("scored evaluation requires topic maintenance to be disabled")
	}
	if manifest.RunID != manifest.DatasetRunID() {
		return manifest, errors.New("manifest does not belong to this dataset job")
	}
	if !modelPattern.MatchString(manifest.Model) || strings.Contains(manifest.Model, "://") || manifest.EmbeddingModel != "text-embedding-3-small" || manifest.EmbeddingDimensions != 1536 || manifest.ContextWindowTokens < 16384 {
		return manifest, errors.New("explicit verified model and context settings are required")
	}
	if manifest.Operation != "prepare" && manifest.Operation != "run" && manifest.Operation != "bootstrap" && manifest.Operation != "verify-seed" {
		return manifest, errors.New("invalid workflow-internal operation")
	}
	if manifest.Operation == "run" {
		manifest.AnswerWorkers = manifest.effectiveAnswerWorkers()
		if manifest.AnswerWorkers < defaultAnswerWorkers || manifest.AnswerWorkers > maxAnswerWorkers {
			return manifest, errors.New("answer_workers must be 4..10")
		}
	} else if manifest.AnswerWorkers != 0 {
		return manifest, errors.New("answer_workers applies only to scored evaluation")
	}
	if manifest.Operation == "prepare" || manifest.Operation == "bootstrap" {
		if err := validateImportWorkers(manifest.ImportWorkers); err != nil {
			return manifest, err
		}
		if !releasePattern.MatchString(manifest.BaseRelease) {
			return manifest, errors.New("seed preparation base release is invalid")
		}
	} else if manifest.ImportWorkers != 0 {
		return manifest, errors.New("scored evaluation has no import workers")
	}
	if manifest.SeedDir == "" || (manifest.Operation == "run" && manifest.Mode == "live" && !seedImagePattern.MatchString(manifest.SeedImage)) {
		return manifest, errors.New("immutable seed identity and directory are required")
	}
	hostedParent := manifest.SeedBuildID == "" && manifest.Mode == "live" && seedImagePattern.MatchString(manifest.SeedImage)
	if manifest.Operation == "verify-seed" && !manifest.IntakeProof && !hostedParent && !localImagePattern.MatchString(manifest.SeedImage) {
		return manifest, errors.New("seed boot verification requires an immutable local PostgreSQL image")
	}
	if manifest.Operation == "run" && manifest.Mode == "fixtures" && !localImagePattern.MatchString(manifest.SeedImage) {
		return manifest, errors.New("fixture seed must use an immutable local PostgreSQL image")
	}
	if manifest.DataDir == "" || manifest.OutputDir == "" || len(manifest.RegistryHash) != 64 {
		return manifest, errors.New("manifest data and output identity missing")
	}
	if manifest.ModelDeadline.IsZero() || manifest.ModelDeadline.After(time.Now().Add(330*time.Minute)) {
		return manifest, errors.New("model deadline is missing or exceeds the campaign limit")
	}
	return manifest, nil
}

func (m Manifest) effectiveAnswerWorkers() int {
	if m.AnswerWorkers == 0 {
		return defaultAnswerWorkers
	}
	return m.AnswerWorkers
}

func (m Manifest) PostgresRuntimeImage() string {
	if (m.Operation == "run" || m.Operation == "verify-seed") && m.SeedImage != "" {
		return m.SeedImage
	}
	return PostgresImage
}

func (m Manifest) ExecutionID() string {
	if m.SeedBuildID != "" {
		return m.SeedBuildID
	}
	return m.WorkflowRunID
}

func (m Manifest) DatasetRunID() string {
	id := m.ExecutionID() + "-" + m.Dataset
	if m.Condition != "" {
		id += "-" + m.Condition
	}
	if m.Pass != "" {
		id += "-" + m.Pass
	}
	if m.ReaderPolicy != "" {
		id += "-" + m.ReaderPolicy
	}
	return id
}

func validateImportWorkers(workers int) error {
	if workers < 1 || workers > maxImportWorkers {
		return errors.New("import workers must be between 1 and 100")
	}
	return nil
}

var datedSeed = regexp.MustCompile(`^[0-9]{8}T[0-9]{9}Z-v[0-9]+\.[0-9]+\.[0-9]+(?:-rc\.[0-9]+)?$`)

func (m Manifest) validateTrial() error {
	invalid := errors.New("invalid evaluation trial identity")
	if m.RecallTrial != "hop" && (m.HopMappingHash != "" || m.HopCanonicalHash != "") {
		return invalid
	}
	if m.RecallTrial == "" {
		if m.Version != 1 || m.TrialIdentity != (TrialIdentity{}) || m.Strategy != "" || os.Getenv("EVAL_TRIAL_STRATEGY") != "" || os.Getenv("EVAL_RECALL_TRIAL") != "" || os.Getenv("EVAL_READER_POLICY") != "" {
			return invalid
		}
		return nil
	}
	strategy, admitted := recallcontract.TrialStrategy(m.RecallTrial, m.ReaderPolicy)
	if !admitted || m.RecallTrial == "split" && (m.Version != 2 || m.Strategy != "") ||
		m.RecallTrial == "hop" && (m.Version != 3 || m.Strategy != strategy) || !recallcontract.SplitEvaluation(m.Dataset, m.ReaderPolicy) ||
		m.Operation != "run" || m.Phase != "answers" || m.Pass != "" || m.Condition != scoringCondition ||
		m.SeedBuildID != "" || m.SourceRepository != "markhuangai/dense-mem" || !prPattern.MatchString(m.PR) ||
		!prPattern.MatchString(m.WorkflowRunID) || m.RunAttempt != 1 || m.RunID != m.DatasetRunID() ||
		!revisionPattern.MatchString(m.BaseRevision) || !revisionPattern.MatchString(m.SourceRevision) ||
		!digestPattern.MatchString(m.ManifestHash) || !digestPattern.MatchString(m.RegistryHash) || !datedSeed.MatchString(m.SeedVersion) ||
		m.ModelDeadline.Nanosecond() != 0 || m.AnswerWorkers != 6 || m.EmbeddingModel != "text-embedding-3-small" || m.EmbeddingDimensions != 1536 {
		return invalid
	}
	if m.RecallTrial == "hop" && !m.matchesTrialSeed(Reproducibility{MappingHash: m.HopMappingHash, CanonicalHash: m.HopCanonicalHash}) {
		return invalid
	}
	switch m.Mode {
	case "live":
		if !previewPattern.MatchString(m.Image) || !strings.HasPrefix(m.Image, "ghcr.io/markhuangai/dense-mem-preview:test-"+m.PR+"@") ||
			os.Getenv("GITHUB_REPOSITORY") != m.SourceRepository || os.Getenv("GITHUB_SHA") != m.SourceRevision ||
			os.Getenv("GITHUB_WORKFLOW_SHA") != m.SourceRevision || !seedImagePattern.MatchString(m.SeedImage) || m.Model != "dense-mem-testing" || m.ContextWindowTokens != 500000 {
			return invalid
		}
	case "fixtures":
		// Only the internal hosted Docker contract test can bind this synthetic cell.
		if m.RecallTrial != "split" || m.Dataset != "hotpotqa" || !localImagePattern.MatchString(m.SeedImage) || m.Model != "fixture" || m.ContextWindowTokens != 300000 {
			return invalid
		}
	default:
		return invalid
	}
	for key, want := range map[string]string{
		"EVAL_MODEL_DEADLINE_EPOCH": strconv.FormatInt(m.ModelDeadline.Unix(), 10),
		"GITHUB_RUN_ID":             m.WorkflowRunID, "GITHUB_RUN_ATTEMPT": strconv.Itoa(m.RunAttempt),
		"EVAL_BASE_REVISION": m.BaseRevision, "EVAL_SOURCE_REVISION": m.SourceRevision, "EVAL_IMAGE": m.Image,
		"EVAL_SOURCE_REPOSITORY": m.SourceRepository, "EVAL_PR_NUMBER": m.PR,
		"EVAL_RECALL_TRIAL": m.RecallTrial, "EVAL_TRIAL_STRATEGY": m.Strategy, "EVAL_READER_POLICY": m.ReaderPolicy, "EVAL_DATASET": m.Dataset,
		"EVAL_MODE": m.Mode, "EVAL_PHASE": m.Phase, "EVAL_RETRIEVAL_PASS": "", "EVAL_MANIFEST_SHA256": m.ManifestHash,
		"EVAL_SEED_VERSION": m.SeedVersion, "EVAL_SEED_IMAGE": m.SeedImage, "EVAL_ANSWER_WORKERS": strconv.Itoa(m.AnswerWorkers),
	} {
		if os.Getenv(key) != want {
			return errors.New("split evaluation identity mismatch: " + key)
		}
	}
	return RequireRunner()
}

// VerifyTrialMatrix regenerates the closed matrix from the checked-in registry,
// independently of the caller's serialized matrix and manifest file.
func (m Manifest) VerifyTrialMatrix(registry Registry) error {
	if m.RecallTrial == "" {
		return nil
	}
	type cell struct {
		Dataset  string `json:"dataset"`
		Strategy string `json:"strategy"`
		Policy   string `json:"reader_policy"`
	}
	matrix := struct {
		Version int    `json:"version"`
		Trial   string `json:"recall_trial"`
		Cells   []cell `json:"cells"`
	}{Version: 1, Trial: m.RecallTrial}
	if m.RecallTrial == "hop" {
		matrix.Version = 2
	}
	datasets, questions := 5, 1000
	if m.Mode == "fixtures" {
		datasets, questions = 1, 7
	}
	if len(registry.Datasets) != datasets {
		return errors.New("invalid split evaluation dataset count")
	}
	seen := map[string]bool{}
	for _, d := range registry.Datasets {
		if seen[d.ID] || !recallcontract.SplitEvaluation(d.ID, m.ReaderPolicy) || d.Questions.Rows != questions {
			return errors.New("invalid split evaluation dataset or denominator")
		}
		seen[d.ID] = true
		for _, policy := range []string{"single", "multi_turn"} {
			strategy, admitted := recallcontract.TrialStrategy(m.RecallTrial, policy)
			if !admitted {
				return errors.New("unknown evaluation trial")
			}
			matrix.Cells = append(matrix.Cells, cell{d.ID, strategy, policy})
		}
	}
	data, err := json.Marshal(matrix)
	if err != nil || string(data) != os.Getenv("EVAL_TRIAL_MANIFEST") || bytesHash(data) != m.ManifestHash {
		return errors.New("split evaluation matrix does not match registry")
	}
	return nil
}

func (m Manifest) checkRoster(questions []Question) error {
	if len(questions) == 0 || m.Mode == "live" && len(questions) != 1000 {
		return errors.New("invalid split question denominator")
	}
	for i, q := range questions {
		if q.ID != m.Dataset+":"+strconv.Itoa(i) {
			return errors.New("invalid split question roster")
		}
	}
	return nil
}

func (m Manifest) matchesTrialSeed(id Reproducibility) bool {
	if !digestPattern.MatchString(id.MappingHash) || !digestPattern.MatchString(id.CanonicalHash) {
		return false
	}
	if m.Mode == "fixtures" {
		return true
	}
	var pins map[string]struct {
		Image     string `json:"image"`
		Canonical string `json:"canonical_sha256"`
		Mapping   string `json:"mapping_sha256"`
	}
	if jsonstrict.Decode(strings.NewReader(os.Getenv("EVAL_PINNED_SEEDS")), &pins, 16384) != nil || len(pins) != 5 {
		return false
	}
	pin := pins[m.Dataset]
	return pin.Image == m.SeedImage && pin.Canonical == id.CanonicalHash && pin.Mapping == id.MappingHash
}
