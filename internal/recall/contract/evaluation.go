package contract

import "github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"

// Evaluation controls are fixed at process startup. The zero value uses normal Recall.
type EvaluationProfile string

func (p EvaluationProfile) Valid() bool {
	switch p {
	case "", "b", "l", "e", "le", "ler", "legacy", "overlap":
		return true
	}
	return false
}
func (p EvaluationProfile) Expansion() bool {
	return p == "e" || p == "le" || p == "ler" || p == "legacy"
}
func (p EvaluationProfile) Overlap() bool { return p == "" || p == "overlap" }
func (p EvaluationProfile) Refine() bool  { return p == "" || p == "ler" }
func (p EvaluationProfile) Relax() bool   { return p != "b" && p != "e" && p != "legacy" }

type TextPlan struct {
	Terms    []string
	Phrases  []string
	Pairs    []string
	Required []string
}

// SplitEvaluation is the ordinary shipping Recall route, not a ranking profile.
func SplitEvaluation(dataset, policy string) bool {
	switch dataset {
	case "hotpotqa", "musique", "2wikimultihopqa", "nq_rear", "popqa":
		return policy == "single" || policy == "multi_turn"
	}
	return false
}

// TrialStrategy is the only admitted retrieval strategy for a reader cell.
func TrialStrategy(trial, policy string) (string, bool) {
	if policy != "single" && policy != "multi_turn" {
		return "", false
	}
	switch trial {
	case "split":
	case "hop":
		if policy == "single" {
			return "generation_hop", true
		}
	case rerankwire.Trial:
		if policy == "single" {
			return rerankwire.StrategyDecisionHop, true
		}
	default:
		return "", false
	}
	return rerankwire.StrategyOrdinary, true
}

// HopPreviewBinding links independent lookup trials to immutable code and data.
// It is empty for published split-v1 receipts.
type HopPreviewBinding struct {
	Dataset     string `json:"dataset,omitempty"`
	PR          string `json:"pr_number,omitempty"`
	Source      string `json:"source_revision,omitempty"`
	Base        string `json:"base_revision,omitempty"`
	Image       string `json:"image,omitempty"`
	Registry    string `json:"registry_sha256,omitempty"`
	SeedVersion string `json:"seed_version,omitempty"`
	SeedImage   string `json:"seed_image,omitempty"`
	Mapping     string `json:"mapping_sha256,omitempty"`
	Canonical   string `json:"canonical_sha256,omitempty"`
}

type SplitBinding struct {
	HopPreviewBinding
	RunID         string                `json:"run_id"`
	Profile       EvaluationProfile     `json:"profile"`
	Trial         string                `json:"recall_trial"`
	Strategy      string                `json:"strategy,omitempty"`
	ReaderPolicy  string                `json:"reader_policy"`
	ManifestHash  string                `json:"manifest_sha256"`
	RerankBinding rerankwire.JobBinding `json:"rerank_binding,omitzero"`
}
