package evalharness

import (
	"encoding/json"
	"errors"
	"math/bits"
	"slices"
	"sort"
)

// Membership bits refer to sorted, distinct gold source IDs within one
// question. Raw identifiers never leave the scoring process in this receipt.
type SourceMembership struct {
	Version   int      `json:"version"`
	GoldCount int      `json:"gold_count"`
	Digest    string   `json:"ordinal_sha256"`
	Returned  []uint32 `json:"returned_top10"`
	Union     []uint32 `json:"candidate_union,omitempty"`
}

func membership(gold map[string]bool, sources []string) *SourceMembership {
	ids := make([]string, 0, len(gold))
	for id := range gold {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	raw, _ := json.Marshal(ids)
	m := &SourceMembership{Version: 1, GoldCount: len(ids), Digest: bytesHash(raw), Returned: make([]uint32, (len(ids)+31)/32)}
	for _, source := range sources {
		if i, ok := slices.BinarySearch(ids, source); ok {
			m.Returned[i/32] |= 1 << uint(i%32)
		}
	}
	return m
}

// Only the final eligibility recheck proves which lookup candidates survived.
// A missing receipt is unavailable, never inferred from the returned ten.
func (h *InitialHops) MeasureUnion(candidates, returned []string, canonical map[string]CanonicalEvidence) {
	if h.union != nil {
		h.invalid = true
		return
	}
	eligible := map[string]bool{}
	var union, top []string
	for _, id := range candidates {
		e, ok := canonical[id]
		if !ok || e.SourceID == "" {
			h.invalid = true
			return
		}
		eligible[id] = true
		union = append(union, e.SourceID)
	}
	for _, id := range returned {
		if !eligible[id] || len(top) >= 10 {
			h.invalid = true
			return
		}
		top = append(top, canonical[id].SourceID)
	}
	h.union = membership(h.gold, top)
	h.union.Union = membership(h.gold, union).Returned
}

func (m *SourceMembership) valid(rate float64, full bool) bool {
	if m == nil || m.Version != 1 || m.GoldCount < 1 || m.GoldCount > 16384 || len(m.Digest) != 64 || len(m.Returned) != (m.GoldCount+31)/32 {
		return false
	}
	if full && m.Union == nil || m.Union != nil && len(m.Union) != len(m.Returned) {
		return false
	}
	n := 0
	for i, w := range m.Returned {
		n += bits.OnesCount32(w)
		used := min(32, m.GoldCount-i*32)
		if w>>used != 0 || (m.Union != nil && (m.Union[i]>>used != 0 || w&^m.Union[i] != 0)) {
			return false
		}
	}
	return n <= 10 && float64(n)/float64(m.GoldCount) == rate
}

func (c *Capture) attachMembership(report *Report, checkpoint *scoreCheckpoint, questions []Question) error {
	byID := map[string]*SourceMembership{}
	for _, h := range c.InitialRecalls {
		if h != nil && h.finished && !h.invalid {
			byID[h.QuestionID] = h.union
		}
	}
	ord := map[string]int{}
	for i, q := range questions {
		ord[q.ID] = i
	}
	for i := range report.Scores {
		score := &report.Scores[i]
		m := byID[score.QuestionID]
		if m == nil {
			continue
		}
		if score.Membership == nil || score.Membership.Digest != m.Digest || !slices.Equal(score.Membership.Returned, m.Returned) || !m.valid(score.Recall10, true) {
			return errors.New("initial source membership disagrees with returned Evidence")
		}
		score.Membership = m
		if checkpoint != nil {
			if err := checkpoint.save(ord[score.QuestionID], *score); err != nil {
				return err
			}
		}
	}
	return nil
}

func matchesOrdinals(score CaseScore, q Question) bool {
	gold := map[string]bool{}
	for _, s := range q.GoldSources {
		gold[s] = true
	}
	m := score.Membership
	return m != nil && m.GoldCount == len(gold) && m.Digest == membership(gold, nil).Digest && m.valid(score.Recall10, false)
}
