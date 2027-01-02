package recall

import (
	"context"
	"log/slog"
	"sort"

	"github.com/markhuangai/dense-mem/internal/domain"
	equivalence "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/markhuangai/dense-mem/internal/observability"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
)

const maxEquivalentEvidenceIDs = 20

func organizationDegradation(frontier, code string) []RecallDegradationResult {
	if code == "" {
		return nil
	}
	message := "Equivalence metadata was unavailable. Ordinary eligible retrieval was used."
	switch code {
	case "equivalence_temporal_not_supported":
		message = "Temporal Recall omits current equivalence metadata."
	case "equivalence_stale":
		message = "Stale equivalence metadata was omitted. Ordinary eligible retrieval remains available."
	case "equivalence_bound_exceeded":
		message = "Equivalence metadata exceeded its read bound. Ordinary eligible retrieval was used."
	case "equivalence_group_overlap":
		message = "Overlapping equivalence groups were omitted. Ordinary eligible retrieval was used."
	}
	return []RecallDegradationResult{{Frontier: frontier, Optional: true, Code: code, Message: message}}
}

func eligibleEvidenceGroups(groups []equivalence.RecallEvidenceGroup, hits map[string]recallcontract.RecallEvidenceHit, knownIDs []string) (map[string]equivalence.RecallEvidenceGroup, map[string]bool, bool) {
	known, membership, overlap := map[string]bool{}, map[string]string{}, map[string]bool{}
	for _, id := range knownIDs {
		if _, eligible := hits[id]; eligible {
			known[id] = true
		}
	}
	for _, group := range groups {
		for _, id := range group.Members {
			if _, eligible := hits[id]; !eligible {
				continue
			}
			if previous, exists := membership[id]; exists && previous != group.ID {
				overlap[previous], overlap[group.ID] = true, true
			}
			membership[id] = group.ID
		}
	}
	byID, suppressed := map[string]equivalence.RecallEvidenceGroup{}, map[string]bool{}
	for _, group := range groups {
		if overlap[group.ID] {
			continue
		}
		eligible := equivalence.RecallEvidenceGroup{ID: group.ID}
		knownGroup := false
		for _, id := range group.Members {
			if _, ok := hits[id]; ok {
				eligible.Members = append(eligible.Members, id)
				knownGroup = knownGroup || known[id]
			}
		}
		eligible.Members = domain.NormalizeReadIDList(eligible.Members)
		for _, id := range eligible.Members {
			byID[id] = eligible
			if knownGroup {
				suppressed[id] = true
			}
		}
	}
	return byID, suppressed, len(overlap) > 0
}

func selectRecallEvidence(candidates []recallCandidate, hydration *recallcontract.EvidenceHydration, input recallcontract.RecallEvidenceInput) ([]recallcontract.RecallEvidenceHit, []recallcontract.RecallEvidenceHit, string) {
	groups, suppressed, overlap := eligibleEvidenceGroups(hydration.Groups, hydration.Hits, input.KnownEvidenceIDs)
	seenGroups := map[string]bool{}
	results, conflicts := []recallcontract.RecallEvidenceHit{}, []recallcontract.RecallEvidenceHit{}
	for _, candidate := range candidates {
		hit, eligible := hydration.Hits[candidate.ID]
		if !eligible || suppressed[candidate.ID] {
			continue
		}
		group := groups[candidate.ID]
		if group.ID != "" && seenGroups[group.ID] {
			continue
		}
		seenGroups[group.ID] = true
		hit.EquivalentEvidenceIDs = []string{}
		for _, id := range group.Members {
			if id != hit.EvidenceID {
				hit.EquivalentEvidenceIDs = append(hit.EquivalentEvidenceIDs, id)
			}
		}
		sort.Strings(hit.EquivalentEvidenceIDs)
		hit.EquivalentsTruncated = len(hit.EquivalentEvidenceIDs) > maxEquivalentEvidenceIDs
		if hit.EquivalentsTruncated {
			hit.EquivalentEvidenceIDs = hit.EquivalentEvidenceIDs[:maxEquivalentEvidenceIDs]
		}
		for _, id := range hit.EquivalentEvidenceIDs {
			alternate := hydration.Hits[id]
			hit.SearchState = domain.CombineSearchProjectionStates(hit.SearchState, alternate.SearchState)
			conflicts = append(conflicts, alternate)
		}
		hit.Score, hit.SpaceKind, hit.Rank = candidate.Score, input.SpaceKind, len(results)+1
		hit.SearchState = domain.CombineSearchProjectionStates(candidate.SearchState, hit.SearchState)
		results = append(results, hit)
		conflicts = append(conflicts, hit)
		if len(results) == input.Limit {
			break
		}
	}
	code := hydration.OrganizationDegradation
	if overlap {
		code = "equivalence_group_overlap"
	}
	return results, conflicts, code
}

func (s *recallService) logRecall(ctx context.Context, level slog.Level, event string, attrs []observability.LogAttr) {
	if s.logger == nil {
		return
	}
	if contextual, ok := s.logger.(observability.ContextLogProvider); ok {
		contextual.LogContext(ctx, level, event, attrs...)
	} else if level >= slog.LevelError {
		s.logger.Error(event, nil, attrs...)
	} else if level >= slog.LevelWarn {
		s.logger.Warn(event, attrs...)
	} else if level >= slog.LevelInfo {
		s.logger.Info(event, attrs...)
	} else {
		s.logger.Debug(event, attrs...)
	}
}
