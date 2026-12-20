package main

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	h "github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/recall"
)

func normalizedHopQuery(q string) string {
	return strings.ToLower(strings.Join(strings.Fields(q), " "))
}

func normalizedKnown(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if value, err := uuid.Parse(id); err == nil {
			id = value.String()
		}
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func expectedHopKnown(p *hopRequest, space string, lookup int) []string {
	original := p.steps[0].branches[space]
	known := slices.Clone(original.known)
	for i := 0; i < lookup; i++ {
		branch := p.steps[i].branches[space]
		selected := branch.selected
		// Reranking retains the full order for measurement, but hopRun.seen only sees the returned branch hits.
		if branch.rerankSpace != "" {
			selected = selected[:min(len(selected), branch.summary.limit)]
		}
		known = append(known, selected...)
	}
	return normalizedKnown(known)
}

func hashJSONValue(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return hashBytes(encoded)
}

func (r *retrievalReplay) verifyHopLookup(q h.Question, p *hopRequest, lookup int, clue hopClue, seenQueries map[string]bool) error {
	return r.verifyKnownHopLookup(q, p, lookup, clue, seenQueries, lookup <= *p.stop.Lookups)
}

func (r *retrievalReplay) verifyKnownHopLookup(q h.Question, p *hopRequest, lookup int, clue hopClue, seenQueries map[string]bool, completed bool) error {
	bad := errors.New("unbound_hop_lookup_terminal")
	step := p.steps[lookup]
	t := step.terminal
	initial, present := p.steps[0].branches[clue.Space]
	if t == nil || t.Completed == nil || !present || clue.Option == "" || clue.Text == "" || clue.ID == "" || t.Space != clue.Space {
		return bad
	}
	query := strings.TrimSpace(q.Query) + " " + clue.Text
	normalized := normalizedHopQuery(query)
	expected := expectedHopKnown(p, t.Space, lookup)
	filter := hashJSONValue([]any{nil, nil, nil, nil, normalizedKnown(initial.known)})
	if utf8.RuneCountInString(query) > 512 || len(expected) > 200 || seenQueries[normalized] ||
		t.QueryHash != hashBytes([]byte(query)) || t.KnownHash != hashJSONValue(expected) || t.FilterHash != filter {
		return bad
	}
	seenQueries[normalized] = true

	if completed {
		if !*t.Completed || step.rank == nil || step.search == nil || step.search.Clue != clue ||
			step.search.FilterHash != filter || step.search.Generation != initial.summary.Generation ||
			!slices.Equal(step.search.Request.Known, expected) {
			return bad
		}
		if !validCompletedHopLookup(step, lookup, expected) {
			return bad
		}
	} else if p.stop == nil || p.stop.Attempted == nil || *t.Completed || lookup != *p.stop.Attempted || step.rank != nil || step.search != nil ||
		!h.ValidIncompleteLookup(t.Disposition, p.stop.Reason) {
		return bad
	}

	// A stopped target can leave no SQL ranking, a summary alone, or a
	// branch packet. It never gets a synthetic stage or candidate credit.
	for space, summary := range step.summaries {
		if space != t.Space || summary.Generation != initial.summary.Generation || summary.Index != initial.summary.Index ||
			summary.IndexGeneration != initial.summary.IndexGeneration {
			return bad
		}
	}
	for space, raw := range step.branches {
		if space != t.Space || raw.summary != step.summaries[space] || !maps.Equal(raw.expected, initial.expected) ||
			raw.query != query || !slices.Equal(raw.known, expected) {
			return bad
		}
	}
	return nil
}

// Compare the actual target shortlist to its independently revalidated lookup
// order. Global top-ten changes are neither necessary nor sufficient progress.
func validCompletedHopLookup(step hopRound, lookup int, known []string) bool {
	space := step.terminal.Space
	raw, present := step.branches[space]
	// The locked non-Decision, ungrouped branch reports the ordinary
	// vector-failure degradation when its returned projection failed.
	branchDegraded := raw.decisionFallback || raw.degraded || raw.searchState == string(domain.SearchProjectionFailed)
	if !present || step.search == nil || step.search.TargetDegraded == nil || step.rank.SearchDegraded == nil ||
		step.search.TargetState != raw.searchState || *step.search.TargetDegraded != branchDegraded {
		return false
	}
	var order *hopRankLookup
	for _, branch := range step.rank.Spaces {
		if branch.Space != space {
			continue
		}
		for _, l := range branch.Lookups {
			if l.Lookup != nil && *l.Lookup == lookup {
				if order != nil {
					return false
				}
				order = &l
			}
		}
	}
	if order == nil || order.Eligible == nil {
		return false
	}
	newEligible := false
	for _, hit := range order.Eligible {
		if hit.Space != space || hit.Rank < 1 || hit.Rank > len(raw.selected) ||
			raw.selected[hit.Rank-1] != hit.ID || raw.hydrated[hit.ID] == "" || raw.hydrated[hit.ID] != hit.Hash {
			return false
		}
		newEligible = newEligible || !slices.Contains(known, hit.ID)
	}
	// A healthy-looking terminal is not progress if the targeted branch
	// or the authorized refreshed lookup observed a degraded projection.
	if hopProjectionDegraded(raw.searchState) || *step.search.TargetDegraded ||
		hopProjectionDegraded(step.rank.SearchState) || *step.rank.SearchDegraded {
		return step.terminal.Disposition == "search_degraded"
	}
	switch {
	case newEligible:
		return step.terminal.Disposition == "completed"
	case len(raw.selected) == 0:
		return step.terminal.Disposition == "no_result"
	default:
		return step.terminal.Disposition == "no_progress"
	}
}

type hopMCPDegradation struct {
	Code     string `json:"code"`
	Frontier string `json:"frontier"`
	Optional bool   `json:"optional"`
	Required bool   `json:"required_failure"`
}

func verifyHopStop(p *hopRequest, searchState string, degradations []hopMCPDegradation) (bool, error) {
	bad := errors.New("contradictory_hop_stop_state")
	stop := p.stop
	var returned string
	initial := p.steps[0].rank
	if len(degradations) > 10 || !slices.Contains(domain.SearchProjectionStates(), searchState) ||
		initial == nil || initial.SearchDegraded == nil || p.final.SearchDegraded == nil ||
		searchState != p.final.SearchState || *p.final.SearchDegraded != (len(degradations) > 0) {
		return false, bad
	}
	initialDegraded := hopProjectionDegraded(initial.SearchState) || *initial.SearchDegraded
	ordinary := false
	for _, d := range degradations {
		if !strings.HasPrefix(d.Code, "recall_hop_") {
			ordinary = true
			continue
		}
		if returned != "" || d.Frontier != "evidence" || !d.Optional || d.Required {
			return false, bad
		}
		returned = d.Code
	}
	switch stop.Reason {
	case "deadline":
		if returned != "recall_hop_provider_timeout" || *p.final.UnionVerified {
			return false, bad
		}
	case "search_degraded":
		if returned != "recall_hop_search_degraded" {
			return false, bad
		}
	case "assessment_unavailable":
		switch returned {
		case "recall_hop_assessment_unavailable", "recall_hop_provider_timeout", "recall_hop_invalid_choice", "recall_hop_refusal", "recall_hop_size":
		default:
			return false, bad
		}
	default:
		if returned != "" {
			return false, bad
		}
	}
	// An ordinary degradation does not become a hop fallback merely by
	// appearing next to one. Original ordinary degradations are kept on
	// the wire, but their cause belongs to the independent initial receipt.
	if ordinary != *initial.SearchDegraded {
		return false, bad
	}
	for _, raw := range p.steps[0].branches {
		if (raw.degraded || raw.searchState == string(domain.SearchProjectionFailed)) && !*initial.SearchDegraded {
			return false, bad
		}
	}
	if !validHopStopTransition(p, initialDegraded) {
		return false, bad
	}
	// Never turn a mixed, unknown, required or ordinary degradation into
	// an optional-only measurement. No provider messages enter the flag.
	return returned != "" && len(degradations) == 1 && !initialDegraded, nil
}

func validHopStopTransition(p *hopRequest, initialDegraded bool) bool {
	stop := p.stop
	rounds, done, attempted := *stop.Rounds, *stop.Lookups, *stop.Attempted
	if initialDegraded {
		if stop.Reason != "initial_degraded" || rounds != 0 || attempted != 0 {
			return false
		}
		return true
	}
	if len(p.steps[0].rank.Items) == 0 {
		if stop.Reason != "empty" || rounds != 0 || attempted != 0 {
			return false
		}
		return true
	}
	var last string
	for i := 1; i <= attempted; i++ {
		t := p.steps[i].terminal
		if t == nil || t.Completed == nil || *t.Completed != (i <= done) || i < attempted && t.Disposition != "completed" {
			return false
		}
		last = t.Disposition
	}
	if !validHopProjectionStop(p, last) {
		return false
	}
	if done < attempted {
		if rounds != attempted || !h.ValidIncompleteLookup(last, stop.Reason) {
			return false
		}
		return true
	}
	switch last {
	case "no_result", "no_progress":
		if stop.Reason == "no_progress" && rounds == done {
			return true
		}
		return false
	case "search_degraded":
		if stop.Reason == "search_degraded" && rounds == done {
			return true
		}
		return false
	case "completed":
		if done == maxHopLookups {
			if stop.Reason == "exhausted" && rounds == done {
				return true
			}
			return false
		}
	case "":
	default:
		return false
	}
	// The next round may stop before any assessor work, or after a fresh
	// assessment but before a target attempt. Neither is another lookup.
	switch stop.Reason {
	case "search_degraded":
		return p.final.ProjectionStop != nil
	case "repeat_query", "exclusion_limit", "query_limit", "no_clue":
		if stop.Reason == "no_clue" && rounds == done+1 {
			// A provider choice needs a validated exchange, not a server stop.
			return p.preAssessmentStop == nil
		}
		return rounds == done && done < maxHopLookups && p.preAssessmentStop != nil
	case "deadline":
		return rounds == done || rounds == done+1
	case "sufficient", "assessment_unavailable", "stale_evidence":
		if rounds == done+1 {
			return true
		}
	}
	return false
}

// A completed degraded target attests its own causal stop. A transient
// pre-provider/recheck stop needs the distinct protected observation and
// cannot be inferred from a later final snapshot.
func validHopProjectionStop(p *hopRequest, last string) bool {
	stop, w := p.stop, p.final.ProjectionStop
	if stop.Reason != "search_degraded" {
		return w == nil
	}
	rounds, done, attempted := *stop.Rounds, *stop.Lookups, *stop.Attempted
	if last == "search_degraded" {
		return w == nil && done > 0 && attempted == done && rounds == done
	}
	if w == nil {
		// The existing isolated private-branch fallback can also stop a
		// target for an ordinary backend outage, without a projection read.
		if last == "search_unavailable" && attempted == done+1 && len(p.steps[0].rank.Spaces) > 1 {
			target := p.steps[attempted].terminal.Space
			return slices.ContainsFunc(p.steps[0].rank.Spaces, func(space hopRankSpace) bool {
				return space.Space == target && space.Kind == string(domain.MemorySpacePrivate)
			})
		}
		return false
	}
	if w.Round == nil || *w.Round != rounds || w.Lookup == nil || *w.Lookup != done || w.SearchDegraded == nil ||
		!knownHopSearchState(w.SearchState) || !hopProjectionDegraded(w.SearchState) && !*w.SearchDegraded {
		return false
	}
	switch w.Phase {
	case "pre_assessment":
		return attempted == done && rounds == done && done < maxHopLookups
	case "assessment_recheck":
		return attempted == done && rounds == done+1
	case "pre_target_search":
		return last == "search_unavailable" && attempted == done+1 && rounds == attempted
	default:
		return false
	}
}

func isHopPreAssessmentStop(reason string) bool {
	return reason == "no_clue" || reason == "repeat_query" || reason == "exclusion_limit" || reason == "query_limit"
}

// Only the freshly revalidated order at the policy decision can prove no
// eligible clue remained. Initial, last-lookup, and final orders cannot.
func (r *retrievalReplay) verifyHopPreAssessmentStop(q h.Question, p *hopRequest, admitted map[string]string) error {
	stop, basis := p.stop, p.preAssessmentStop
	completed := *stop.Lookups
	required := isHopPreAssessmentStop(stop.Reason) && (stop.Reason != "no_clue" || *stop.Rounds == completed)
	if !required && basis == nil {
		return nil
	}
	bad := errors.New("unproven_hop_pre_assessment_stop")
	if !required || basis == nil || completed >= maxHopLookups ||
		*stop.Rounds != completed || *stop.Attempted != completed ||
		*basis.Round != completed || *basis.Lookup != completed || *basis.Attempted != completed ||
		basis.Reason != stop.Reason || *basis.InitialUS != *p.final.InitialUS {
		return bad
	}
	if _, _, err := r.proveHopRank(p, basis); err != nil {
		return err
	}
	_, reason, err := r.replayHopPolicy(q, p, basis, admitted)
	if err != nil {
		return err
	}
	if reason != stop.Reason {
		return bad
	}
	return nil
}

// The caller has independently replayed the exact ordered basis and verified
// every preceding targeted lookup against its physical assessment/exclusions.
func (r *retrievalReplay) replayHopPolicy(q h.Question, p *hopRequest, basis *hopRank, admitted map[string]string) (packet []byte, reason string, err error) {
	completed := *basis.Lookup
	hits, err := r.hopHits(basis.Items, admitted)
	if err != nil {
		return nil, "", err
	}
	bad := errors.New("unbound_hop_policy_history")
	query := strings.TrimSpace(q.Query)
	seen := map[string]bool{normalizedHopQuery(query): true}
	used := make([]string, 0, completed)
	for i := 1; i <= completed; i++ {
		search := p.steps[i].search
		if search == nil {
			return nil, "", bad
		}
		next := normalizedHopQuery(search.Request.Query)
		if next != normalizedHopQuery(query+" "+search.Clue.Text) || seen[next] {
			return nil, "", bad
		}
		seen[next] = true
		used = append(used, search.Clue.Text)
	}
	items := make([]recall.RecallResultItem, len(hits))
	spaces := make(map[string]string, len(hits))
	for i, hit := range hits {
		spaces[hit.ID] = basis.Items[i].Space
		items[i] = recall.RecallResultItem{EvidenceID: hit.ID, Context: hit.Context, ContextTruncated: basis.Items[i].Truncated}
	}
	exclusions := make(map[string]int, len(basis.Spaces))
	for _, scope := range basis.Spaces {
		exclusions[scope.Space] = len(expectedHopKnown(p, scope.Space, completed+1))
	}
	packet, reason, err = recall.ReplayHopPolicy(completed+1, query, items, spaces, used, exclusions)
	if err != nil {
		return nil, "", errors.New("unserializable_hop_policy_packet")
	}
	return packet, reason, nil
}
