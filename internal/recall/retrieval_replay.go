package recall

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"

	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
)

// RankingPacket contains protected observations, never hydrated passages or labels.
type RankingPacket struct {
	HopOperation                                                                                     string  `json:"hop_operation,omitempty"`
	HopRound                                                                                         int     `json:"hop_round,omitempty"`
	HopLookup                                                                                        int     `json:"hop_lookup,omitempty"`
	SearchState                                                                                      string  `json:"search_state,omitempty"`
	RelaxedWeight                                                                                    float64 `json:"relaxed_weight"`
	WeightReason                                                                                     string  `json:"weight_reason"`
	Capture                                                                                          string  `json:"diagnostic_capture_id"`
	Space                                                                                            string  `json:"space_id"`
	Expected                                                                                         map[string]int64
	Generation                                                                                       int64
	IndexID                                                                                          string
	IndexGeneration, Limit, CandidateLimit                                                           int
	Query                                                                                            string             `json:"query"`
	Plan                                                                                             rc.TextPlan        `json:"plan"`
	Known                                                                                            []string           `json:"known"`
	Text                                                                                             []search.SearchHit `json:"text"`
	Vector                                                                                           []search.SearchHit `json:"vector"`
	Expansion, Organization                                                                          []search.SearchHit
	Strict                                                                                           int
	TextRun, VectorRun, ExpansionRun, OrganizationRun                                                bool
	SkipRefinement, LengthFirst, Filtered, Decision, Degraded, ExpansionEnabled, OrganizationEnabled bool
	Fused                                                                                            []recallCandidate
	Pool, Omitted, Suppressed                                                                        []string
	Hydrated                                                                                         map[string]string
	Groups                                                                                           []topic.RecallEvidenceGroup
	Order                                                                                            []string `json:"order"`
	Selected                                                                                         []string `json:"selected"`
	Scores                                                                                           []float64
	DecisionOrder                                                                                    []string
}

type ReplayOrder struct {
	Fused             []recallCandidate
	Refined, Selected []string
	Scores            []float64
}

func ReplayRanking(p RankingPacket, text map[string]string, weight float64, remove bool) (ReplayOrder, error) {
	var out ReplayOrder
	if p.Strict < 0 || p.Strict > len(p.Text) || p.Filtered || p.Degraded || p.Decision || p.OrganizationEnabled || p.ExpansionEnabled || len(p.Groups)+len(p.Known)+len(p.Organization)+len(p.Expansion)+len(p.Omitted) > 0 || len(p.Hydrated) != len(p.Pool) {
		return out, errors.New("unsupported_ranking")
	}
	batch := &rc.RecallCandidateBatch{TextHits: p.Text, StrictTextCount: p.Strict, VectorHits: p.Vector}
	if remove {
		batch.TextHits = p.Text[:p.Strict]
	} else if effective, _ := relaxedVote(p.Vector, rc.RecallEvidenceInput{}); effective == 1 {
		weight = 1
	}
	input := rc.RecallEvidenceInput{Limit: p.Limit, TextPlan: p.Plan, SkipRefinement: p.SkipRefinement}
	hydration := &rc.EvidenceHydration{Hits: map[string]rc.RecallEvidenceHit{}}
	for _, id := range p.Pool {
		v, ok := text[id]
		if !ok || fmt.Sprintf("%x", sha256.Sum256([]byte(v))) != p.Hydrated[id] {
			return out, errors.New("unverified_context")
		}
		hydration.Hits[id] = rc.RecallEvidenceHit{EvidenceID: id, Context: v}
	}
	out.Fused = fuseWithTail(batch, "evidence", nil, weight)
	for _, c := range out.Fused {
		if _, ok := hydration.Hits[c.ID]; !ok {
			return ReplayOrder{}, errors.New("missing_hydration")
		}
	}
	refined, _ := localOrder(slices.Clone(out.Fused), batch, hydration, input)
	out.Refined = recallCandidateIDs(refined)
	results, _, _ := selectRecallEvidence(refined, hydration, input)
	for _, h := range results {
		out.Selected = append(out.Selected, h.EvidenceID)
		out.Scores = append(out.Scores, h.Score)
	}
	return out, nil
}

func ContainsRankingPhrase(content, phrase string) bool {
	return strings.Contains(" "+strings.Join(splitTerms(strings.ToLower(content)), " ")+" ", " "+phrase+" ")
}
