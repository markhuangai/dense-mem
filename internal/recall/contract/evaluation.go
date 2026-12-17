package contract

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

type SplitBinding struct {
	RunID        string            `json:"run_id"`
	Profile      EvaluationProfile `json:"profile"`
	Trial        string            `json:"recall_trial"`
	ReaderPolicy string            `json:"reader_policy"`
	ManifestHash string            `json:"manifest_sha256"`
}
