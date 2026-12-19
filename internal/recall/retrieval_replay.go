package recall

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"

	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	wire "github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
)

// RankingPacket contains protected observations, never hydrated passages or labels.
type RankingPacket struct {
	RerankStages                                                                                     *RerankRankingStages `json:"rerank_stages,omitempty"`
	RerankScope                                                                                      *wire.LookupScope    `json:"rerank_scope,omitempty"`
	HopOperation                                                                                     string               `json:"hop_operation,omitempty"`
	HopRound                                                                                         int                  `json:"hop_round,omitempty"`
	HopLookup                                                                                        int                  `json:"hop_lookup,omitempty"`
	SearchState                                                                                      string               `json:"search_state,omitempty"`
	RelaxedWeight                                                                                    float64              `json:"relaxed_weight"`
	WeightReason                                                                                     string               `json:"weight_reason"`
	Capture                                                                                          string               `json:"diagnostic_capture_id"`
	Space                                                                                            string               `json:"space_id"`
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

// VerifyHopReplayFusion verifies one captured shipping-profile branch. Its
// bounded SQL channels, not the database or the hydrated survivors, define
// the expected pool. Refinement may reorder these candidates but not change
// their membership or fusion scores. Legacy weight experiments are separate.
func VerifyHopReplayFusion(p RankingPacket) error {
	if p.CandidateLimit != recallOverfetchLimit(p.Limit) ||
		len(p.Text) > p.CandidateLimit || len(p.Vector) > p.CandidateLimit ||
		p.Strict < 0 || p.Strict > len(p.Text) {
		return errors.New("invalid_hop_bounded_channels")
	}
	input := rc.RecallEvidenceInput{KnownEvidenceIDs: p.Known}
	weight, reason := relaxedVote(p.Vector, input)
	if p.RelaxedWeight != weight || p.WeightReason != reason {
		return errors.New("unbound_hop_relaxed_vote")
	}
	batch := &rc.RecallCandidateBatch{TextHits: p.Text, StrictTextCount: p.Strict, VectorHits: p.Vector}
	fused := fuseRecallCandidates(batch, input)
	if !slices.Equal(p.Fused, fused) || !slices.Equal(p.Pool, recallCandidateIDs(fused)) {
		return errors.New("inexact_hop_fused_pool")
	}
	if len(p.Scores) != len(p.Selected) {
		return errors.New("unbound_hop_selection_scores")
	}
	scores := make(map[string]float64, len(fused))
	for _, candidate := range fused {
		scores[candidate.ID] = candidate.Score
	}
	for i, id := range p.Selected {
		if score, ok := scores[id]; !ok || p.Scores[i] != score {
			return errors.New("unbound_hop_selection_scores")
		}
	}
	return nil
}

// HopReplayTextPlan reconstructs the shipping profile's lexical plan from the
// exact query, including the explicit empty plan for strict-only searches.
func HopReplayTextPlan(query string) rc.TextPlan {
	return planText(query)
}

// HopReplayRefinement is the bounded part of a validated hop ranking needed
// to replay local refinement after the native seed has been loaded. It keeps
// only candidate IDs and the relevant channel positions, not search rows.
type HopReplayRefinement struct {
	plan                      rc.TextPlan
	fused, order, known, text []string
	strict                    int
	vectorLead                string
}

func (p RankingPacket) HopReplayRefinement() HopReplayRefinement {
	proof := HopReplayRefinement{plan: p.Plan, fused: p.Pool, order: p.Order, known: p.Known,
		strict: min(max(p.Strict, 0), len(p.Text))}
	// The first text row is needed even if it was relaxed and no strict rows
	// exist: a matching text/vector lead short-circuits local refinement.
	for _, hit := range p.Text[:min(len(p.Text), max(1, proof.strict))] {
		proof.text = append(proof.text, hit.SourceID)
	}
	if len(p.Vector) > 0 {
		proof.vectorLead = p.Vector[0].SourceID
	}
	return proof
}

// Matches uses the same ordering policy as Recall. The caller must supply
// only observed hydrated rows whose exact Context was verified in the seed
// scope. Missing hydration stays missing; the locked trial has no groups,
// expansion bridges, Decisions or unsupported refinement modes.
func (p HopReplayRefinement) Matches(hydratedText map[string]string) bool {
	candidates := make([]recallCandidate, len(p.fused))
	for i, id := range p.fused {
		candidates[i].ID = id
	}
	batch := &rc.RecallCandidateBatch{StrictTextCount: p.strict}
	for _, id := range p.text {
		batch.TextHits = append(batch.TextHits, search.SearchHit{SourceID: id})
	}
	if p.vectorLead != "" {
		batch.VectorHits = []search.SearchHit{{SourceID: p.vectorLead}}
	}
	hydration := &rc.EvidenceHydration{Hits: make(map[string]rc.RecallEvidenceHit, len(hydratedText))}
	for id, v := range hydratedText {
		hydration.Hits[id] = rc.RecallEvidenceHit{EvidenceID: id, Context: v}
	}
	result, _ := localOrder(candidates, batch, hydration, rc.RecallEvidenceInput{TextPlan: p.plan, KnownEvidenceIDs: p.known})
	return slices.EqualFunc(result, p.order, func(c recallCandidate, id string) bool { return c.ID == id })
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

// VerifyRerankReplayFusion reconstructs the shipping fusion over the physical
// channel responses, including a topic-only organization channel. It does not
// assert that an omitted source ever existed or that returned IDs are globally eligible.
func VerifyRerankReplayFusion(p RankingPacket) error {
	if !p.Decision || p.ExpansionEnabled || len(p.Expansion) > 0 || p.Limit <= 0 || p.Limit > maxRecallResultLimit || p.CandidateLimit != recallOverfetchLimit(p.Limit) || p.Strict < 0 || p.Strict > len(p.Text) || len(p.Text) > p.CandidateLimit || len(p.Vector) > p.CandidateLimit || len(p.Organization) > p.CandidateLimit || !p.TextRun && len(p.Text) > 0 || !p.VectorRun && len(p.Vector) > 0 || !p.OrganizationRun && len(p.Organization) > 0 {
		return errors.New("invalid_rerank_channel_bound")
	}
	in := rc.RecallEvidenceInput{KnownEvidenceIDs: p.Known}
	weight, reason := relaxedVote(p.Vector, in)
	if weight != p.RelaxedWeight || reason != p.WeightReason {
		return errors.New("unverified_rerank_channel_vote")
	}
	batch := &rc.RecallCandidateBatch{TextHits: p.Text, StrictTextCount: p.Strict, VectorHits: p.Vector, OrganizationHits: p.Organization}
	fused := fuseRecallCandidates(batch, in)
	if !slices.Equal(fused, p.Fused) || !slices.Equal(recallCandidateIDs(fused), p.Pool) {
		return errors.New("inexact_rerank_fusion")
	}
	return nil
}

// VerifyRerankReplaySelection validates the runtime's protected stage trace
// and actual shortlist against reconstruction using independently seed-bound
// passages. The two top-50 projections are not inferred from the final volume.
func VerifyRerankReplaySelection(p RankingPacket, text map[string]string) error {
	want, err := ReconstructRerankReplayStages(p, text)
	if err != nil {
		return err
	}
	if p.RerankStages == nil || !p.RerankStages.matches(want) {
		return errRerankStages
	}
	return nil
}

// ReconstructRerankReplayStages builds the expected protected stage evidence
// from the validated shipping inputs, without reading the packet's claimed
// stage arrays. The caller must bind the channel hits, scope and generation to
// its frozen seed. No independent ontology is available on the locked profile.
func ReconstructRerankReplayStages(p RankingPacket, text map[string]string) (RerankRankingStages, error) {
	var out RerankRankingStages
	if err := VerifyRerankReplayFusion(p); err != nil {
		return out, err
	}
	if p.OrganizationEnabled || len(p.Groups) > 0 || len(p.Suppressed) > 0 || p.ExpansionEnabled || p.LengthFirst || p.SkipRefinement {
		return out, errors.New("unverified_rerank_selection_policy")
	}
	if len(text) != len(p.Hydrated) {
		return out, errors.New("inexact_rerank_hydration")
	}
	h := &rc.EvidenceHydration{Hits: map[string]rc.RecallEvidenceHit{}}
	omitted := []string{}
	for _, id := range p.Pool {
		digest, admitted := p.Hydrated[id]
		if !admitted {
			omitted = append(omitted, id)
			continue
		}
		v, ok := text[id]
		if !ok || hashHopText(v) != digest {
			return out, errors.New("unverified_rerank_hydrated_content")
		}
		h.Hits[id] = rc.RecallEvidenceHit{EvidenceID: id, Context: v}
	}
	if len(h.Hits) != len(p.Hydrated) || !slices.Equal(omitted, p.Omitted) {
		return out, errors.New("inexact_rerank_hydration")
	}
	batch := &rc.RecallCandidateBatch{TextHits: p.Text, StrictTextCount: p.Strict, VectorHits: p.Vector, OrganizationHits: p.Organization}
	input := rc.RecallEvidenceInput{TextPlan: p.Plan, KnownEvidenceIDs: p.Known, Limit: maxRecallResultLimit}
	out = rerankStagesBeforeRefinement(p.Fused, h, input)
	refined, _ := localOrder(slices.Clone(p.Fused), batch, h, input)
	selected, _, _ := selectRecallEvidence(refined, h, input)
	if !slices.Equal(recallCandidateIDs(refined), p.Order) || len(selected) != len(p.Selected) || len(selected) != len(p.Scores) {
		return RerankRankingStages{}, errors.New("inexact_rerank_shortlist")
	}
	for i, hit := range selected {
		if p.Selected[i] != hit.EvidenceID || p.Scores[i] != hit.Score {
			return RerankRankingStages{}, errors.New("inexact_rerank_shortlist")
		}
	}
	out.observeRefined(refined, h, input, selected)
	return out, nil
}
