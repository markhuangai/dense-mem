package evalharness

import (
	"errors"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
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
	scoringFull  = "full"
	scoringQuick = "quick-100"
	scoringSmoke = "smoke-10"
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
	topicBuild := manifest.Operation == "prepare-topics"
	backfill := manifest.Operation == "backfill-headings" || topicBuild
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
		(!backfill && manifest.Operation != "bootstrap" && manifest.Operation != "prepare" && manifest.Operation != "verify-seed") {
		return manifest, errors.New("local execution permits only public seed preparation and restore verification")
	}
	imageValid := imagePattern.MatchString(manifest.Image)
	if manifest.SeedBuildID == "" {
		if preview := previewPattern.FindStringSubmatch(manifest.Image); preview != nil {
			imageValid = manifest.PR == os.Getenv("EVAL_PR_NUMBER") && (manifest.PR == "" || prPattern.MatchString(manifest.PR)) && (preview[1] == "" || preview[1] == manifest.PR)
		}
	}
	if manifest.SeedBuildID != "" && previewPattern.MatchString(manifest.Image) {
		imageValid = manifest.Image == os.Getenv("EVAL_IMAGE") && manifest.SourceRevision == os.Getenv("EVAL_SOURCE_REVISION") && manifest.PR == ""
	}
	if backfill && (manifest.SeedBuildID == "" || manifest.IntakeProof || manifest.Phase != "" || !seedImagePattern.MatchString(manifest.SeedImage) ||
		manifest.HeadingPolicy != knowledge.HeadingPolicy || !releasePattern.MatchString(manifest.BaseRelease) || manifest.SourceRevision != os.Getenv("EVAL_SOURCE_REVISION") ||
		manifest.Image != os.Getenv("EVAL_IMAGE") || manifest.SeedImage != os.Getenv("EVAL_SEED_IMAGE")) {
		return manifest, errors.New("heading backfill requires the validated local build and pinned parent")
	}
	if manifest.HeadingPolicy != "" && (manifest.HeadingPolicy != knowledge.HeadingPolicy || manifest.Mode != "live" || manifest.IntakeProof ||
		(!backfill && manifest.Operation != "verify-seed" && manifest.Operation != "prepare" && (manifest.Operation != "run" || manifest.Phase != "answers"))) {
		return manifest, errors.New("invalid seed heading policy")
	}
	needsProof := manifest.HeadingPolicy != "" && (topicBuild || manifest.Operation == "verify-seed" || manifest.Operation == "run")
	if proof := manifest.ExpectedHeadings; needsProof != (proof != nil) || (proof != nil && (proof.Policy != manifest.HeadingPolicy || !digestPattern.MatchString(proof.Digest) ||
		!digestPattern.MatchString(proof.Contract) || !digestPattern.MatchString(proof.Generation) || proof.Vectors <= 0 || proof.Titles+proof.Generated <= 0 || proof.Proof() != *proof)) {
		return manifest, errors.New("missing or incompatible frozen heading proof")
	}
	if manifest.Phase != "" && manifest.Phase != "answers" {
		if manifest.SeedBuildID != "" || manifest.Operation != "run" || !prPattern.MatchString(manifest.PR) || manifest.PR != os.Getenv("EVAL_PR_NUMBER") ||
			manifest.Phase != "retrieval" {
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
	if manifest.ResumeScope != nil && (manifest.SeedBuildID == "" || (!backfill && manifest.Operation != "prepare") || manifest.IntakeProof || !seedImagePattern.MatchString(manifest.SeedImage)) {
		return manifest, errors.New("resuming requires a local public seed build and its pinned bootstrap")
	}
	if manifest.Version != 1 {
		return manifest, errors.New("unsupported evaluation manifest version")
	}
	for _, key := range []string{"EVAL_RECALL_TRIAL", "EVAL_TRIAL_STRATEGY", "EVAL_READER_POLICY", "EVAL_TRIAL_MANIFEST", "EVAL_MANIFEST_SHA256", "EVAL_SMOKE"} {
		if os.Getenv(key) != "" {
			return manifest, errors.New("retired evaluation selector: " + key)
		}
	}
	if manifest.Operation == "run" && manifest.Mode == "live" && manifest.Phase == "" {
		return manifest, errors.New("missing live evaluation phase")
	}
	set := os.Getenv("EVAL_SCORING_SET")
	if manifest.Operation == "run" && manifest.Mode == "live" && manifest.Phase == "answers" {
		provider := os.Getenv("EVAL_DECISION_PROVIDER")
		if provider == "" {
			provider = "absent"
		}
		if manifest.DecisionProvider == "" && os.Getenv("EVAL_DECISION_PROVIDER") == "" {
			manifest.DecisionProvider = "absent"
		}
		if provider != manifest.DecisionProvider || (provider != "absent" && provider != "configured") {
			return manifest, errors.New("decision_provider differs from the requested scoring job")
		}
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
		if requested == "single+multiple" && hop == "true" {
			return manifest, errors.New("both readers require multi_hop=false")
		}
		if manifest.MultiHop == nil || strconv.FormatBool(*manifest.MultiHop) != hop {
			return manifest, errors.New("multi_hop differs from the requested scoring job")
		}
		if set == "" {
			set = scoringFull
		}
		if manifest.ScoringSet != set || (set != scoringFull && set != scoringQuick && set != scoringSmoke) {
			return manifest, errors.New("scoring_set differs from the requested scoring job or is invalid")
		}
		if set == scoringSmoke && (manifest.ReaderMode != readerSingle ||
			!manifest.MultiHopEnabled() || manifest.HeadingPolicy == "") {
			return manifest, errors.New("smoke requires live single-turn answers with multi-hop and prepared headings")
		}
		manifest.PlannedRosterSHA256 = os.Getenv("EVAL_ROSTER_SHA256")
	} else if manifest.ReaderMode != "" || manifest.MultiHop != nil || manifest.DecisionProvider != "" {
		return manifest, errors.New("reader_mode and multi_hop require live shared answers")
	} else if manifest.ScoringSet != "" || manifest.QuestionIDs != nil || os.Getenv("EVAL_ROSTER_SHA256") != "" ||
		(set != "" && !(manifest.Mode == "fixtures" && set == scoringFull)) {
		return manifest, errors.New("scoring sets require live shared answers")
	}
	if manifest.RunID == "" || !revisionPattern.MatchString(manifest.SourceRevision) || !imageValid {
		return manifest, errors.New("execution manifest identity is invalid")
	}
	if manifest.Mode != "live" && manifest.Mode != "fixtures" {
		return manifest, errors.New("invalid runner campaign mode")
	}
	if os.Getenv("EVAL_TOPIC_ARM") != "" || os.Getenv("EVAL_TOPIC_BASELINE") != "" {
		return manifest, errors.New("retired Topic selector")
	}
	if manifest.SeedImage == hotpotPilot.Seed || os.Getenv("EVAL_SEED_VERSION") == hotpotPilot.Tag {
		if !needsProof || !hotpotPilot.accepts(manifest) {
			return manifest, errors.New("invalid HotpotQA pilot manifest")
		}
	} else if manifest.PreparedTopics != nil && (!needsProof || topicBuild || !manifest.PreparedTopics.valid()) {
		return manifest, errors.New("invalid prepared Topic proof")
	}
	if topicBuild && (manifest.BaseRelease != "v2.9.9" || manifest.Dataset != os.Getenv("EVAL_DATASET") || os.Getenv("EVAL_TOPICS_ENABLED") != "") {
		return manifest, errors.New("invalid local Topic preparation inputs")
	}
	if manifest.Operation == "run" {
		want := scoringCondition
		switch os.Getenv("EVAL_TOPICS_ENABLED") {
		case "true":
			if manifest.Mode != "live" || manifest.Phase != "answers" || manifest.PreparedTopics == nil {
				return manifest, errors.New("topic reads require a prepared live seed")
			}
			want = topicEnabled
		case "", "false":
		default:
			return manifest, errors.New("invalid Topic setting")
		}
		if manifest.Condition != want {
			return manifest, errors.New("topic condition differs from requested dataset job")
		}
	} else if manifest.Condition != "" {
		return manifest, errors.New("unexpected scoring condition")
	}
	if manifest.RunID != manifest.DatasetRunID() {
		return manifest, errors.New("manifest does not belong to this dataset job")
	}
	if !modelPattern.MatchString(manifest.Model) || strings.Contains(manifest.Model, "://") || manifest.EmbeddingModel != "text-embedding-3-small" || manifest.EmbeddingDimensions != 1536 || manifest.ContextWindowTokens < 16384 {
		return manifest, errors.New("explicit verified model and context settings are required")
	}
	if !backfill && manifest.Operation != "prepare" && manifest.Operation != "run" && manifest.Operation != "bootstrap" && manifest.Operation != "verify-seed" {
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
	if topicBuild {
		if manifest.TopicWorkers < 4 || manifest.TopicWorkers > 64 || manifest.TopicWorkers%4 != 0 {
			return manifest, errors.New("invalid Topic generation worker budget")
		}
	} else if manifest.TopicWorkers != 0 {
		return manifest, errors.New("topic workers require local Topic preparation")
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
	if (m.Operation == "run" || m.Operation == "verify-seed" || m.Operation == "backfill-headings" || m.Operation == "prepare-topics") && m.SeedImage != "" {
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
