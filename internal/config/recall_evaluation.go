package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"regexp"
	"strings"

	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
)

const HopEvaluationOutputTokens = 8192
const HopEvaluationTokenizer = "o200k_base"
const HopEvaluationInputTokens = 500000 - HopEvaluationOutputTokens

func checkHopEvaluationVerifierBudget(expected *bool, input, output int, tokenizer string) error {
	if expected != nil && *expected && (input != HopEvaluationInputTokens || output != HopEvaluationOutputTokens || tokenizer != HopEvaluationTokenizer) {
		return errors.New("hop preview verifier budget differs from the attested evaluation policy")
	}
	return nil
}

var recallRun = regexp.MustCompile(`^[1-9][0-9]*-[a-z0-9_]+-off-([a-z]+)-(live|fixed)-[12]$`)

var splitRun = regexp.MustCompile(`^[1-9][0-9]*-([a-z0-9_]+)-off-(single|multi_turn)$`)
var evalRevision = regexp.MustCompile(`^[a-f0-9]{40}$`)
var evalPR = regexp.MustCompile(`^[1-9][0-9]*$`)
var evalSeedVersion = regexp.MustCompile(`^[0-9]{8}T[0-9]{9}Z-v[0-9]+\.[0-9]+\.[0-9]+(?:-rc\.[0-9]+)?$`)
var splitHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

func loadEvaluationProfile(runID, path string, expansion bool, scope *rerankwire.CallScope) (recallcontract.EvaluationProfile, *bool, error) {
	if scope != nil {
		*scope = rerankwire.CallScope{}
	}
	if runID == "" {
		return "", nil, nil
	}
	var job struct {
		RunID   string                           `json:"run_id"`
		Profile recallcontract.EvaluationProfile `json:"profile"`
	}
	match := recallRun.FindStringSubmatch(runID)
	data, err := os.ReadFile(path)
	if split := splitRun.FindStringSubmatch(runID); split != nil {
		var binding recallcontract.SplitBinding
		if err != nil || expansion || !recallcontract.SplitEvaluation(split[1], split[2]) ||
			jsonstrict.Decode(bytes.NewReader(data), &binding, 4096) != nil ||
			binding.RunID != runID || binding.Profile != "" || binding.ReaderPolicy != split[2] || !splitHash.MatchString(binding.ManifestHash) {
			return "", nil, errors.New("invalid ordinary Recall split job binding")
		}
		strategy, valid := recallcontract.TrialStrategy(binding.Trial, binding.ReaderPolicy)
		protected := binding.Trial == "hop" || binding.Trial == rerankwire.Trial
		if !valid || protected && binding.Strategy != strategy || binding.Trial == "split" && binding.Strategy != "" {
			return "", nil, errors.New("recall trial binding differs from its declared retrieval strategy")
		}
		if binding.Trial != rerankwire.Trial && binding.RerankBinding != (rerankwire.JobBinding{}) {
			return "", nil, errors.New("unexpected rerank job identity on older binding")
		}
		if protected {
			b := binding.HopPreviewBinding
			sum := sha256.Sum256(data)
			image := strings.TrimPrefix(b.Image, "ghcr.io/markhuangai/dense-mem-preview:test-"+b.PR+"@sha256:")
			seed := strings.TrimPrefix(b.SeedImage, "ghcr.io/markhuangai/dense-mem-eval-postgres@sha256:")
			if os.Getenv("DENSE_MEM_EVAL_BINDING_SHA256") != hex.EncodeToString(sum[:]) ||
				b.Dataset != split[1] || !evalPR.MatchString(b.PR) || !evalRevision.MatchString(b.Source) || !evalRevision.MatchString(b.Base) ||
				!evalSeedVersion.MatchString(b.SeedVersion) || b.Image == image || b.SeedImage == seed ||
				!splitHash.MatchString(image) || !splitHash.MatchString(seed) ||
				!splitHash.MatchString(b.Registry) || !splitHash.MatchString(b.Mapping) || !splitHash.MatchString(b.Canonical) {
				return "", nil, errors.New("invalid immutable hop preview binding")
			}
		} else if binding.HopPreviewBinding != (recallcontract.HopPreviewBinding{}) || os.Getenv("DENSE_MEM_EVAL_BINDING_SHA256") != "" {
			return "", nil, errors.New("unexpected hop binding on ordinary split")
		}
		if binding.Trial == rerankwire.Trial {
			workflowRunID, _, _ := strings.Cut(binding.RunID, "-")
			j := binding.RerankBinding
			if scope == nil || !j.ValidFor(workflowRunID, binding.Source) {
				return "", nil, errors.New("invalid native rerank job binding")
			}
			*scope = rerankwire.CallScope{WorkflowRunID: j.WorkflowRunID, RunAttempt: j.RunAttempt,
				JobID: j.JobID, Dataset: binding.Dataset, Strategy: strategy}
		}
		expected := strategy == "generation_hop" || strategy == rerankwire.StrategyDecisionHop
		return "", &expected, nil
	}
	if err != nil || len(match) != 3 || len(data) > 1024 || jsonstrict.Decode(bytes.NewReader(data), &job, 1024) != nil || job.RunID != runID || string(job.Profile) != match[1] || !job.Profile.Valid() || expansion != job.Profile.Expansion() {
		return "", nil, errors.New("invalid CI Recall profile or job binding")
	}
	expected := false
	return job.Profile, &expected, nil
}

func verifyRerankProvider(c DecisionProviderConfig, embedKey, readerKey string) error {
	if !c.Configured() || c.AuthMode != DecisionAPIKey || c.Provider != rerankwire.DecisionProvider ||
		c.APIURL != rerankwire.DecisionEndpoint || c.Model != rerankwire.DecisionModel ||
		c.MaxInputTokens != rerankwire.DecisionInputTokens || c.MaxQuestionInputTokens != rerankwire.DecisionQuestionTokens ||
		c.TimeoutSeconds != rerankwire.DecisionTimeoutSeconds || c.MaxConcurrency != rerankwire.DecisionConcurrency ||
		c.LongContextEnabled || c.QuestionInputInheritsRequest || c.APIKey == "" || c.APIKey == embedKey || c.APIKey == readerKey {
		return errors.New("bound evaluation requires its dedicated Decision route and exact budgets")
	}
	return nil
}
