package evalharness

import (
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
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

func ReadManifest(path string) (Manifest, error) {
	var manifest Manifest
	if err := readJSON(path, &manifest); err != nil {
		return manifest, err
	}
	if manifest.CampaignStage != "" || os.Getenv("EVAL_CAMPAIGN_STAGE") != "" || manifest.CampaignPins != "" || os.Getenv("EVAL_CAMPAIGN_PINS") != "" {
		if err := manifest.validateCampaign(); err != nil {
			return manifest, err
		}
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
	if manifest.Version != 1 || manifest.RunID == "" || !revisionPattern.MatchString(manifest.SourceRevision) || !imageValid {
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

func (m Manifest) validateCampaign() error {
	const repository = "markhuangai/dense-mem"
	ref := os.Getenv("GITHUB_REF")
	env := os.Getenv
	preview := previewPattern.FindStringSubmatch(m.Image)
	pins := env("EVAL_CAMPAIGN_PINS")
	if m.CampaignStage == "" || m.CampaignStage != env("EVAL_CAMPAIGN_STAGE") ||
		m.SeedBuildID != "" || m.IntakeProof || m.SkipAISecurityReview || m.ResumeScope != nil ||
		env("GITHUB_EVENT_NAME") != "workflow_dispatch" || env("GITHUB_REPOSITORY") != repository ||
		env("EVAL_SOURCE_REPOSITORY") != repository || !strings.HasPrefix(ref, "refs/heads/") || ref == "refs/heads/" || ref == "refs/heads/main" ||
		env("GITHUB_WORKFLOW_REF") != repository+"/.github/workflows/production-image-e2e.yml@"+ref ||
		m.SourceRevision != env("GITHUB_WORKFLOW_SHA") || m.SourceRevision != env("GITHUB_SHA") ||
		m.SourceRevision != env("EVAL_SOURCE_REVISION") || !prPattern.MatchString(m.WorkflowRunID) ||
		!prPattern.MatchString(m.PR) || m.PR != env("EVAL_PR_NUMBER") || preview == nil || preview[1] != m.PR ||
		m.Image != env("EVAL_IMAGE") || m.Dataset != env("EVAL_DATASET") || m.Mode != env("EVAL_MODE") ||
		env("EVAL_ANSWER_WORKERS") != "6" || (m.Operation == "run" && m.AnswerWorkers != 6) ||
		strconv.FormatInt(m.ModelDeadline.Unix(), 10) != env("EVAL_MODEL_DEADLINE_EPOCH") ||
		!digestPattern.MatchString(m.RegistryHash) || pins == "" || m.CampaignPins != bytesHash([]byte(pins)) {
		return errors.New("invalid campaign caller, settings or identity")
	}
	var frozen map[string]struct {
		Image     string `json:"image"`
		Registry  string `json:"registry_sha256"`
		Dataset   string `json:"dataset"`
		Version   string `json:"version"`
		Canonical string `json:"canonical_sha256"`
	}
	if json.Unmarshal([]byte(pins), &frozen) != nil || len(frozen) != 5 {
		return errors.New("invalid campaign seed set")
	}
	images := map[string]bool{}
	for _, dataset := range []string{"hotpotqa", "musique", "2wikimultihopqa", "nq_rear", "popqa"} {
		pin := frozen[dataset]
		if pin.Dataset != dataset || !seedImagePattern.MatchString(pin.Image) || images[pin.Image] ||
			!digestPattern.MatchString(pin.Canonical) || !digestPattern.MatchString(pin.Registry) ||
			pin.Registry != frozen["hotpotqa"].Registry || pin.Version == "" || pin.Version == "latest" || pin.Version != env("EVAL_SEED_VERSION") {
			return errors.New("invalid frozen campaign dataset")
		}
		images[pin.Image] = true
	}
	if m.CampaignStage == "fixtures" {
		if m.Mode == "fixtures" && m.Dataset == "hotpotqa" && m.Model == "fixture" && m.ContextWindowTokens == 300000 &&
			env("EVAL_PHASE") == "answers" && m.Pass == "" && env("EVAL_RETRIEVAL_PASS") == "" && env("EVAL_SEED_IMAGE") == "" &&
			((m.Operation == "prepare" && m.Phase == "" && m.SeedImage == "") ||
				(m.Operation == "run" && m.Phase == "answers" && localImagePattern.MatchString(m.SeedImage))) {
			return nil
		}
		return errors.New("invalid campaign fixture")
	}
	if m.Mode != "live" || m.Operation != "run" || m.Model != "dense-mem-testing" || m.ContextWindowTokens != 500000 ||
		m.Phase != m.CampaignStage || m.Phase != env("EVAL_PHASE") ||
		(m.Phase != "answers" && m.Phase != "retrieval" && m.Phase != "previous_prompt") ||
		(m.Dataset != "hotpotqa" && m.Dataset != "musique" && m.Dataset != "2wikimultihopqa" &&
			(m.Phase != "answers" || (m.Dataset != "nq_rear" && m.Dataset != "popqa"))) ||
		m.SeedImage != env("EVAL_SEED_IMAGE") || frozen[m.Dataset].Image != m.SeedImage || frozen[m.Dataset].Registry != m.RegistryHash ||
		m.Pass != env("EVAL_RETRIEVAL_PASS") {
		return errors.New("invalid campaign phase, pass or frozen seed")
	}
	return nil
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
	return id
}

func validateImportWorkers(workers int) error {
	if workers < 1 || workers > maxImportWorkers {
		return errors.New("import workers must be between 1 and 100")
	}
	return nil
}
