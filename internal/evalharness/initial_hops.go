package evalharness

import (
	"slices"
	"strings"
)

// InitialHops is populated once per question, before either reader starts.
// Runtime log collection happens after the question workers have joined.
type InitialHops struct {
	union             *SourceMembership
	QuestionID        string         `json:"question_id"`
	Disabled          bool           `json:"disabled"`
	Attempted         int            `json:"attempted"`
	Recall            [2]*[3]float64 `json:"recall"`
	gold              map[string]bool
	finished, invalid bool
	seen              [2]bool
}

func (c *Capture) RegisterInitial(id string, q Question) {
	if c == nil || c.InitialRecalls == nil || id == "" {
		return
	}
	if _, exists := c.InitialRecalls[id]; exists {
		c.InitialRecalls[id] = nil
		return
	}
	h := &InitialHops{QuestionID: q.ID, gold: make(map[string]bool)}
	for _, source := range q.GoldSources {
		h.gold[source] = true
	}
	c.InitialRecalls[id] = h
}

func (h *InitialHops) Finish(disabled bool, attempts int) {
	if h.finished || attempts < 0 || attempts > 2 || disabled && attempts != 0 {
		h.invalid = true
		return
	}
	h.finished, h.Disabled, h.Attempted = true, disabled, attempts
}

func (h *InitialHops) Measure(lookup int, ranks map[int]string, canonical map[string]CanonicalEvidence) {
	if lookup < 1 || lookup > 2 {
		return
	}
	index := lookup - 1
	if h.seen[index] || ranks == nil || len(h.gold) == 0 {
		h.Recall[index] = nil
		return
	}
	h.seen[index] = true
	found := map[string]bool{}
	var rates [3]float64
	for i, k := range []int{1, 5, 10} {
		for rank, id := range ranks {
			evidence, ok := canonical[id]
			if !ok || rank < 1 {
				return
			}
			if rank <= k && h.gold[evidence.SourceID] {
				found[evidence.SourceID] = true
			}
		}
		rates[i] = float64(len(found)) / float64(len(h.gold))
	}
	h.Recall[index] = &rates
}

func (c *Capture) initialHops() []InitialHops {
	var rows []InitialHops
	for _, h := range c.InitialRecalls {
		if h != nil && h.finished && !h.invalid && !slices.Contains(h.seen[h.Attempted:], true) {
			rows = append(rows, *h)
		}
	}
	slices.SortFunc(rows, func(a, b InitialHops) int { return strings.Compare(a.QuestionID, b.QuestionID) })
	return rows
}
