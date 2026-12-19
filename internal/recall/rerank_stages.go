package recall

import (
	"encoding/json"
	"errors"
	"slices"

	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
)

const (
	rerankGroupingDisabled = "disabled"
	rerankGroupingEnabled  = "enabled"
	maxRerankStageBytes    = 64 << 10
)

var errRerankStages = errors.New("invalid_rerank_rank_stages")

// RerankRankingStages is only serialized inside the protected ranking packet.
// The first three ID orders use the same cutoff. Grouping compares one frozen
// pre-refinement order with and without equivalence; it does not run Recall a
// second time. Preselection is all eligible representatives in the actual
// refined order before the shortlist boundary, not another provider slate.
type RerankRankingStages struct {
	Cutoff          int      `json:"cutoff"`
	Grouping        string   `json:"grouping"`
	BeforeGrouping  []string `json:"before_grouping"`
	AfterGrouping   []string `json:"after_grouping"`
	AfterRefinement []string `json:"after_refinement"`
	Preselection    []string `json:"preselection"`
}

func (s *RerankRankingStages) UnmarshalJSON(body []byte) error {
	// Exact keys also reject case variants and aliases of the nested proof.
	var fields map[string]json.RawMessage
	if len(body) > maxRerankStageBytes || jsonstrict.RejectDuplicateFields(body) != nil || json.Unmarshal(body, &fields) != nil || len(fields) != 6 {
		return errRerankStages
	}
	for _, k := range []string{"cutoff", "grouping", "before_grouping", "after_grouping", "after_refinement", "preselection"} {
		if _, ok := fields[k]; !ok {
			return errRerankStages
		}
	}
	type plain RerankRankingStages
	var value plain
	if err := json.Unmarshal(body, &value); err != nil || !RerankRankingStages(value).valid() {
		return errRerankStages
	}
	*s = RerankRankingStages(value)
	return nil
}

func (s RerankRankingStages) valid() bool {
	if s.Cutoff != maxRecallResultLimit || (s.Grouping != rerankGroupingDisabled && s.Grouping != rerankGroupingEnabled) {
		return false
	}
	for i, ids := range [][]string{s.BeforeGrouping, s.AfterGrouping, s.AfterRefinement, s.Preselection} {
		limit := s.Cutoff
		if i == 3 {
			// Text, vector and organization, no expansion in this profile.
			limit = 3 * rc.MaxRecallCandidateCount
		}
		if ids == nil || len(ids) > limit {
			return false
		}
		seen := make(map[string]bool, len(ids))
		for _, id := range ids {
			if id == "" || seen[id] {
				return false
			}
			seen[id] = true
		}
	}
	return (s.Grouping != rerankGroupingDisabled || slices.Equal(s.BeforeGrouping, s.AfterGrouping)) &&
		slices.Equal(s.AfterRefinement, s.Preselection[:min(s.Cutoff, len(s.Preselection))])
}

func (s RerankRankingStages) matches(want RerankRankingStages) bool {
	return s.valid() && s.Cutoff == want.Cutoff && s.Grouping == want.Grouping &&
		slices.Equal(s.BeforeGrouping, want.BeforeGrouping) && slices.Equal(s.AfterGrouping, want.AfterGrouping) &&
		slices.Equal(s.AfterRefinement, want.AfterRefinement) && slices.Equal(s.Preselection, want.Preselection)
}

func (p *RankingPacket) observeRerankBeforeRefinement(candidates []recallCandidate, h *rc.EvidenceHydration, in rc.RecallEvidenceInput) {
	if p == nil || p.RerankScope == nil {
		return
	}
	stages := rerankStagesBeforeRefinement(candidates, h, in)
	p.RerankStages = &stages
}

func (p *RankingPacket) observeRerankAfterRefinement(candidates []recallCandidate, h *rc.EvidenceHydration, in rc.RecallEvidenceInput, selected []rc.RecallEvidenceHit) {
	if p != nil && p.RerankStages != nil {
		p.RerankStages.observeRefined(candidates, h, in, selected)
	}
}

func rerankStagesBeforeRefinement(candidates []recallCandidate, h *rc.EvidenceHydration, in rc.RecallEvidenceInput) RerankRankingStages {
	s := RerankRankingStages{Cutoff: in.Limit, Grouping: rerankGroupingDisabled,
		BeforeGrouping: rerankHydratedOrder(candidates, h, in.Limit), AfterRefinement: []string{}, Preselection: []string{}}
	if in.OrganizationEnabled {
		// Enabled is a configuration observation, not independent ontology proof.
		s.Grouping = rerankGroupingEnabled
	}
	if h != nil && len(h.Groups) > 0 {
		grouped, _, _ := selectRecallEvidence(candidates, h, in)
		s.AfterGrouping = rerankSelectedOrder(grouped)
	} else {
		s.AfterGrouping = append([]string{}, s.BeforeGrouping...)
	}
	return s
}

func (s *RerankRankingStages) observeRefined(candidates []recallCandidate, h *rc.EvidenceHydration, in rc.RecallEvidenceInput, selected []rc.RecallEvidenceHit) {
	s.AfterRefinement = rerankSelectedOrder(selected)
	if h != nil && len(h.Groups) > 0 {
		// Project this exact immutable list through the same selector with a cap
		// big enough for its full membership. All passage and conflict data made
		// during projection is discarded, never sent or recorded here.
		in.Limit = max(1, len(candidates))
		eligible, _, _ := selectRecallEvidence(candidates, h, in)
		s.Preselection = rerankSelectedOrder(eligible)
	} else {
		s.Preselection = rerankHydratedOrder(candidates, h, len(candidates))
	}
}

func rerankHydratedOrder(candidates []recallCandidate, h *rc.EvidenceHydration, limit int) []string {
	ids := make([]string, 0, min(limit, len(candidates)))
	if h == nil || limit == 0 {
		return ids
	}
	for _, c := range candidates {
		if _, ok := h.Hits[c.ID]; ok {
			ids = append(ids, c.ID)
			if len(ids) == limit {
				break
			}
		}
	}
	return ids
}

func rerankSelectedOrder(hits []rc.RecallEvidenceHit) []string {
	ids := make([]string, len(hits))
	for i, h := range hits {
		ids[i] = h.EvidenceID
	}
	return ids
}
