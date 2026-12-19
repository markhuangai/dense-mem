package main

import (
	"errors"
	"maps"
	"slices"
	"sort"

	"github.com/markhuangai/dense-mem/internal/domain"
)

const unavailableHopSearchState = "unavailable"

func knownHopSearchState(state string) bool {
	return state == unavailableHopSearchState || slices.Contains(domain.SearchProjectionStates(), state)
}

func foldHopSearchState(a, b string) string {
	switch {
	case a == unavailableHopSearchState:
		return b
	case b == unavailableHopSearchState:
		return a
	default:
		return domain.CombineSearchProjectionStates(a, b)
	}
}

func hopProjectionDegraded(state string) bool {
	return state != unavailableHopSearchState && state != string(domain.SearchProjectionCurrent)
}

type hopRankSpace struct {
	Space               string          `json:"space_id"`
	Kind                string          `json:"space_kind"`
	Lookups             []hopRankLookup `json:"lookups"`
	Selected            []hopItem       `json:"selected"`
	UnionProof          *bool           `json:"candidate_union_verified"`
	Candidates          []string        `json:"candidate_ids"`
	SearchState         string          `json:"search_state"`
	RetainedSearchState string          `json:"retained_search_state"`
}

type hopRankLookup struct {
	Lookup      *int      `json:"lookup"`
	Eligible    []hopItem `json:"eligible_ranks"`
	SearchState string    `json:"search_state"`
}

type hopVote struct {
	item    hopItem
	score   float64
	first   int
	rawRank int
}

// proveHopRank replays the closed trial's ungrouped two-step selection. It does
// not reuse a fused packet as either a candidate ranking or a weight replay.
func (r *retrievalReplay) proveHopRank(p *hopRequest, rank *hopRank) (union []string, verified bool, err error) {
	bad := errors.New("incomplete_or_conflicting_hop_order_proof")
	base := p.steps[0].branches
	if rank == nil || rank.Limit != 10 || len(rank.Spaces) != len(base) || len(base) == 0 || !knownHopSearchState(rank.SearchState) {
		return nil, false, bad
	}
	type branchItem struct {
		item hopItem
		kind string
	}
	var merged []branchItem
	var reportedUnion []string
	allVerified := true
	lastSpace := ""
	combined := unavailableHopSearchState
	for _, proof := range rank.Spaces {
		initial, present := base[proof.Space]
		kind := string(domain.MemorySpacePrivate)
		if proof.Space == r.seed.Scope.SpaceID {
			kind = string(domain.MemorySpaceTeamShared)
		}
		if !present || proof.Space <= lastSpace || proof.Kind != kind || proof.Lookups == nil || proof.Selected == nil ||
			!knownHopSearchState(proof.SearchState) || !knownHopSearchState(proof.RetainedSearchState) ||
			(rank.Phase == "initial" || len(proof.Selected) == 0) && proof.RetainedSearchState != unavailableHopSearchState ||
			proof.UnionProof == nil || proof.Candidates == nil || !slices.IsSorted(proof.Candidates) || !uniqueStrings(proof.Candidates) {
			return nil, false, bad
		}
		lastSpace = proof.Space
		eligible := make(map[string]hopVote, 30)
		box := map[string]bool{}
		proofIndex := 0
		scoped := proof.RetainedSearchState
		for n := 0; n <= *rank.Lookup; n++ {
			raw, present := p.steps[n].branches[proof.Space]
			// The initially returned projection and target searches used the public
			// limit. Only a skipped hop's final fresh read may refill from the whole
			// original bounded reranking shortlist, without another provider call.
			if r.rerank != nil {
				expanded := false
				if n == 0 && rank.Phase == "final" && p.stop != nil {
					switch p.stop.Reason {
					case "limit_one", "topic_only", "initial_degraded", "empty":
						expanded = true
					}
				}
				if !expanded {
					raw.selected = raw.selected[:min(len(raw.selected), rank.Limit)]
				}
			}

			if !present {
				continue
			}
			if err := verifyHopHydrationScope(r.seed.Scope, proof.Space, raw); err != nil {
				return nil, false, err
			}
			if n > 0 {
				searched := p.steps[n].search
				if searched == nil {
					return nil, false, bad
				}
				parent, active := eligible[searched.Clue.ID]
				if !active || parent.item.Space != searched.Clue.Space || parent.item.Space != proof.Space || parent.item.Truncated {
					continue
				}
			}
			if proofIndex >= len(proof.Lookups) {
				return nil, false, bad
			}
			lookup := proof.Lookups[proofIndex]
			proofIndex++
			if lookup.Lookup == nil || *lookup.Lookup != n || lookup.Eligible == nil || len(lookup.Eligible) > len(raw.selected) ||
				!knownHopSearchState(lookup.SearchState) || lookup.SearchState != raw.searchState ||
				rank.Phase == "initial" && len(lookup.Eligible) != len(raw.selected) {
				return nil, false, bad
			}
			scoped = foldHopSearchState(scoped, lookup.SearchState)
			for id := range raw.hydrated {
				box[id] = true
			}
			last := 0
			for _, e := range lookup.Eligible {
				if e.Space != proof.Space || e.Rank <= last || e.Rank > len(raw.selected) || raw.selected[e.Rank-1] != e.ID ||
					raw.hydrated[e.ID] != e.Hash || e.Truncated {
					return nil, false, bad
				}
				last = e.Rank
				v, exists := eligible[e.ID]
				if !exists {
					v = hopVote{item: e, first: n, rawRank: e.Rank}
				}
				v.score += 1 / (60 + float64(e.Rank))
				eligible[e.ID] = v
			}
		}
		if proofIndex != len(proof.Lookups) || proofIndex == 0 || initial.summary.Generation < 1 || proof.SearchState != scoped {
			return nil, false, bad
		}
		combined = foldHopSearchState(combined, scoped)
		votes := slices.Collect(maps.Values(eligible))
		sort.Slice(votes, func(i, j int) bool {
			a, b := votes[i], votes[j]
			if a.score != b.score {
				return a.score > b.score
			}
			if a.first != b.first {
				return a.first < b.first
			}
			if a.rawRank != b.rawRank {
				return a.rawRank < b.rawRank
			}
			return a.item.ID < b.item.ID
		})
		if len(proof.Selected) != min(rank.Limit, len(votes)) {
			return nil, false, bad
		}
		for i, actual := range proof.Selected {
			want := votes[i].item
			want.Rank = i + 1
			if actual != want {
				return nil, false, bad
			}
			merged = append(merged, branchItem{actual, proof.Kind})
		}
		if *proof.UnionProof {
			for _, id := range proof.Candidates {
				if !box[id] {
					return nil, false, bad
				}
			}
			for id := range eligible {
				if _, ok := slices.BinarySearch(proof.Candidates, id); !ok {
					return nil, false, bad
				}
			}
			if rank.Phase == "initial" && len(proof.Candidates) != len(box) {
				return nil, false, bad
			}
			reportedUnion = append(reportedUnion, proof.Candidates...)
		} else {
			if len(proof.Candidates) > 0 {
				return nil, false, bad
			}
			allVerified = false
		}
	}
	// The ordinary cross-space merger defaults an all-empty state to
	// current. A single unavailable scope is not such a merge.
	if combined == unavailableHopSearchState && len(rank.Spaces) > 1 {
		combined = string(domain.SearchProjectionCurrent)
	}
	if rank.SearchState != combined {
		return nil, false, bad
	}
	sort.Slice(merged, func(i, j int) bool {
		a, b := merged[i], merged[j]
		if a.item.Rank != b.item.Rank {
			return a.item.Rank < b.item.Rank
		}
		if a.kind != b.kind {
			return a.kind != string(domain.MemorySpaceTeamShared)
		}
		return a.item.ID < b.item.ID
	})
	if len(rank.Items) != min(rank.Limit, len(merged)) {
		return nil, false, bad
	}
	for i, item := range rank.Items {
		want := merged[i].item
		want.Rank = i + 1
		if item != want {
			return nil, false, bad
		}
	}
	if *rank.UnionVerified != allVerified {
		return nil, false, bad
	}
	if allVerified {
		slices.Sort(reportedUnion)
		if !uniqueStrings(reportedUnion) || !slices.Equal(rank.Candidates, reportedUnion) {
			return nil, false, bad
		}
		return reportedUnion, true, nil
	}
	// An unavailable full union cannot be inferred from old hydrated pools.
	for _, item := range rank.Items {
		union = append(union, item.ID)
	}
	return union, false, nil
}
