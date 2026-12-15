package recall

import (
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"strings"
)

const recallConflictPositionLimit = 10

func recallEvidenceConflictSummaries(records []recallcontract.EvidenceConflictCaseRecord) []RecallConflictSummary {
	out := make([]RecallConflictSummary, 0, len(records))
	for _, record := range records {
		positionsTruncated := len(record.Positions) > recallConflictPositionLimit
		positionRecords := record.Positions
		var omitted []string
		if positionsTruncated {
			for _, position := range positionRecords[recallConflictPositionLimit:] {
				omitted = append(omitted, position.CanonicalEvidenceID)
			}
			positionRecords = positionRecords[:recallConflictPositionLimit]
		}
		positions := make([]RecallConflictPosition, 0, len(positionRecords))
		for _, position := range positionRecords {
			positions = append(positions, RecallConflictPosition{
				PositionID: position.PositionID, Disposition: "candidate",
				EvidenceID: position.CanonicalEvidenceID, OccurrenceID: position.OccurrenceID,
				Quote: position.Quote, SpanStart: position.SpanStart, SpanEnd: position.SpanEnd,
				Authority: position.Authority, Submitted: position.Submitted,
			})
		}
		preferred := strings.TrimSpace(record.PreferredPositionID)
		for index := range positions {
			if preferred != "" && positions[index].PositionID == preferred {
				positions[index].Disposition = "preferred"
			}
		}
		out = append(out, RecallConflictSummary{
			ConflictID: record.ConflictID, Version: record.Version, Kind: "evidence_conflict",
			Status: record.Status, PreferredPositionID: preferred, Positions: positions,
			PositionsTruncated: positionsTruncated, OmittedEvidenceIDs: omitted,
		})
	}
	return out
}

type conflictSelection struct {
	ID            string `json:"conflict_id"`
	Reason        string `json:"reason"`
	Truncated     bool   `json:"positions_truncated"`
	PositionCount int    `json:"position_count"`
}

func selectRecallConflicts(result *RecallResult, branches []*RecallResult, report func(int, []conflictSelection)) {
	selected := map[string]bool{}
	for _, id := range recallResultEvidenceIDs(result.Results) {
		selected[id] = true
	}
	kept := []RecallConflictSummary{}
	seen := map[string]bool{}
	for index, branch := range branches {
		if branch == nil {
			continue
		}
		decisions := []conflictSelection{}
		for _, c := range branch.Conflicts {
			relevant := matchesConflict(selected, c.Positions, func(p RecallConflictPosition) string { return p.EvidenceID }) ||
				matchesConflict(selected, c.OmittedEvidenceIDs, func(id string) string { return id })
			reason := "retained"
			switch {
			case !relevant:
				reason = "no_retained_evidence"
			case seen[c.ConflictID]:
				reason = "duplicate"
			case len(kept) >= 20:
				reason = "case_limit"
			default:
				seen[c.ConflictID] = true
				c.OmittedEvidenceIDs = nil
				kept = append(kept, c)
			}
			if report != nil {
				decisions = append(decisions, conflictSelection{c.ConflictID, reason, c.PositionsTruncated, len(c.Positions)})
			}
		}
		if report != nil {
			report(index, decisions)
		}
	}
	result.Conflicts = kept
}

func matchesConflict[T any](selected map[string]bool, positions []T, evidenceID func(T) string) bool {
	for _, position := range positions {
		if id := evidenceID(position); id != "" && selected[id] {
			return true
		}
	}
	return false
}
