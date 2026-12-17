package main

import (
	"errors"
	"maps"
	"math"
	"slices"

	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
)

// These protected DEBUG events describe the diagnosed initial call, not a
// replay. Rankings contain zero-based indexes into EvidenceSHA256, in order;
// neither private identifiers nor the original server packet leave this join.
type splitRankingReceipt struct {
	Version         int       `json:"version"`
	QuestionID      string    `json:"question_id"`
	Dataset         string    `json:"dataset"`
	ReaderPolicy    string    `json:"reader_policy"`
	CorrelationHash string    `json:"correlation_sha256"`
	RecallHash      string    `json:"recall_sha256"`
	SpaceHash       string    `json:"space_sha256"`
	CaptureHash     string    `json:"capture_sha256"`
	IndexHash       string    `json:"index_sha256"`
	Generation      int64     `json:"space_generation"`
	IndexGeneration int       `json:"index_generation"`
	CandidateLimit  int       `json:"candidate_limit"`
	SelectionLimit  int       `json:"selection_limit"`
	Shared          bool      `json:"shared"`
	OrganizationRun bool      `json:"organization_ran"`
	SkipRefinement  bool      `json:"skip_refinement"`
	DecisionEnabled bool      `json:"decision_enabled"`
	EvidenceSHA256  []string  `json:"evidence_sha256"`
	Strict          []int     `json:"strict_text"`
	Relaxed         []int     `json:"relaxed_text"`
	Vector          []int     `json:"vector"`
	Organization    []int     `json:"organization"`
	Fused           []int     `json:"fused"`
	FusedScores     []float64 `json:"fused_scores"`
	Pool            []int     `json:"pool"`
	Omitted         []int     `json:"omitted"`
	Suppressed      []int     `json:"suppressed"`
	Refined         []int     `json:"refined_order"`
	Selected        []int     `json:"selected"`
	SelectedScores  []float64 `json:"selected_scores"`
	Decision        []int     `json:"decision_order"` // nil only if no decision ran
	Returned        []int     `json:"returned"`       // final slots delivered from this space
	ReturnedSlots   []int     `json:"returned_slots"` // 1-based, across all spaces
}

func (r *retrievalReplay) emitSplitRanking(qid string, row replayRow, emit func(string, any) error) error {
	for _, space := range slices.Sorted(maps.Keys(row.Spaces)) {
		receipt, err := r.splitRanking(qid, row, space, row.Spaces[space])
		if err != nil {
			return err
		}
		if err := emit("split_ranking_verified", receipt); err != nil {
			return err
		}
	}
	return nil
}

func (r *retrievalReplay) splitRanking(qid string, row replayRow, space string, p replayPacket) (splitRankingReceipt, error) {
	const branchBound = rc.MaxRecallCandidateCount
	const unionBound = 3 * branchBound
	bad := errors.New("invalid_split_ranking_projection")
	if p.Strict < 0 || p.Strict > len(p.Text) || max(len(p.Text), len(p.Vector), len(p.Organization)) > branchBound ||
		max(len(p.Fused), len(p.Pool), len(p.Order), len(p.Omitted), len(p.Suppressed)) > unionBound ||
		max(len(p.Selected), len(p.DecisionOrder)) > branchBound || len(p.Selected) != len(p.Scores) ||
		p.Decision && len(p.Selected) > 0 && len(p.DecisionOrder) == 0 ||
		p.CandidateLimit < 0 || p.CandidateLimit > branchBound || p.Limit < 0 || p.Limit > branchBound ||
		!p.OrganizationRun && len(p.Organization) != 0 || len(qid) > 128 {
		return splitRankingReceipt{}, bad
	}
	hash := func(v string) string { return hashBytes([]byte(v)) }
	in := r.initial[qid]
	out := splitRankingReceipt{
		Version: 1, QuestionID: qid, Dataset: r.manifest.Dataset, ReaderPolicy: r.manifest.ReaderPolicy,
		CorrelationHash: hash(row.Correlation), RecallHash: hash(in.Call.Result.ID), SpaceHash: hash(space),
		CaptureHash: hash(p.Capture), IndexHash: hash(p.IndexID), Generation: p.Generation, IndexGeneration: p.IndexGeneration,
		CandidateLimit: p.CandidateLimit, SelectionLimit: p.Limit, Shared: space == r.seed.Scope.SpaceID,
		OrganizationRun: p.OrganizationRun, SkipRefinement: p.SkipRefinement, DecisionEnabled: p.Decision,
	}
	ordinals := map[string]int{}
	rank := func(ids []string, add bool) ([]int, error) {
		if ids == nil {
			return nil, nil
		}
		order := make([]int, len(ids))
		for i, id := range ids {
			ordinal, ok := ordinals[id]
			if !ok {
				if !add || id == "" || r.seed.Canonical[id].SourceID == "" || len(ordinals) >= unionBound {
					return nil, bad
				}
				ordinal = len(ordinals)
				ordinals[id] = ordinal
				out.EvidenceSHA256 = append(out.EvidenceSHA256, hash(id))
			}
			order[i] = ordinal
		}
		return order, nil
	}
	// The dictionary is made only from channels already reconciled with the
	// authorized seed. Every later rank must refer to one of those candidates.
	fused := make([]string, len(p.Fused))
	for i, c := range p.Fused {
		fused[i] = c.ID
		out.FusedScores = append(out.FusedScores, c.Score)
	}
	for _, score := range append(slices.Clone(p.Scores), out.FusedScores...) {
		if math.IsNaN(score) || math.IsInf(score, 0) {
			return splitRankingReceipt{}, bad
		}
	}
	out.SelectedScores = p.Scores
	stages := []struct {
		ids []string
		dst *[]int
		add bool
	}{
		{hitIDs(p.Text[:p.Strict]), &out.Strict, true},
		{hitIDs(p.Text[p.Strict:]), &out.Relaxed, true},
		{hitIDs(p.Vector), &out.Vector, true},
		{hitIDs(p.Organization), &out.Organization, true},
		{fused, &out.Fused, false},
		{p.Pool, &out.Pool, false},
		{p.Omitted, &out.Omitted, false},
		{p.Suppressed, &out.Suppressed, false},
		{p.Order, &out.Refined, false},
		{p.Selected, &out.Selected, false},
		{p.DecisionOrder, &out.Decision, false},
	}
	for _, stage := range stages {
		order, err := rank(stage.ids, stage.add)
		if err != nil {
			return splitRankingReceipt{}, err
		}
		*stage.dst = order
	}
	selected := p.Selected
	if p.DecisionOrder != nil {
		selected = p.DecisionOrder
	}
	for i, hit := range row.Delivered {
		if slices.Contains(selected, hit.ID) {
			out.Returned = append(out.Returned, ordinals[hit.ID])
			out.ReturnedSlots = append(out.ReturnedSlots, i+1)
		}
	}
	return out, nil
}
