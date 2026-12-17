package main

import (
	"context"
	"errors"

	h "github.com/markhuangai/dense-mem/internal/evalharness"
)

// finishTrial joins the stopped server's authenticated packets directly. It
// does not freeze vectors, rerun ranking, or reuse a different reader's calls.
func (r *retrievalReplay) finishTrial(ctx context.Context, report h.Report, emit func(string, any) error) error {
	n := len(r.expected)
	id := report.Identity
	if n == 0 || n != len(r.initial) || n != len(r.requests) || n != len(report.Scores) || r.trialLogs == nil ||
		id.TrialIdentity != r.manifest.TrialIdentity || id.RunID != r.manifest.RunID || id.MappingHash == "" || id.CanonicalHash == "" {
		return errors.New("incomplete_split_capture")
	}
	measured := make([]h.CaseScore, n)
	seen := map[string]bool{}
	for i, score := range report.Scores {
		if err := ctx.Err(); err != nil {
			return err
		}
		if seen[score.QuestionID] || !r.expected[score.QuestionID] || score.Policy != id.ReaderPolicy || score.Condition != "off" ||
			score.TrialObservation == nil || score.TrialObservation.QuestionID != score.QuestionID || len(score.TrialObservation.Hosts) != 1 || score.TrialObservation.Hosts[0].Policy != score.Policy {
			return errors.New("invalid_split_score")
		}
		seen[score.QuestionID] = true
		row, err := r.row(r.seed.Scope, r.seed.Canonical, score)
		if err != nil {
			return err
		}
		if row.Correlation != score.TrialObservation.Initial.CorrelationID {
			return errors.New("mismatched_split_call")
		}
		score.Membership, err = r.membership(score, row)
		if err != nil {
			return err
		}
		timing, err := r.trialLogs.scoreTiming(*score.TrialObservation)
		if err != nil {
			return err
		}
		if err = timing.Validate(score); err != nil {
			return err
		}
		if err := r.emitSplitRanking(score.QuestionID, row, emit); err != nil {
			return err
		}
		score.Timing = &timing
		score.TrialObservation = nil
		measured[i] = score
	}
	if len(r.trialLogs.calls) != 0 {
		return errors.New("unmatched_split_call")
	}
	if err := emit("split_capture_verified", map[string]any{"run_id": id.RunID, "reader_policy": id.ReaderPolicy, "questions": n, "mapping_sha256": id.MappingHash}); err != nil {
		return err
	}
	copy(report.Scores, measured)
	return nil
}

func (r *retrievalReplay) membership(score h.CaseScore, row replayRow) (*h.SourceMembership, error) {
	var union []string
	selected := map[string]int{}
	for _, p := range row.Spaces {
		if p.Filtered || p.Degraded || len(p.Known) != 0 || !p.TextRun || !p.VectorRun || p.ExpansionEnabled || p.ExpansionRun || len(p.Expansion) != 0 {
			return nil, errors.New("invalid_ordinary_initial_search")
		}
		union = append(union, hitIDs(p.Text)...)
		union = append(union, hitIDs(p.Vector)...)
		if p.OrganizationRun {
			union = append(union, hitIDs(p.Organization)...)
		}
		selection := p.Selected
		if p.DecisionOrder != nil {
			selection = p.DecisionOrder
		}
		for _, id := range selection {
			selected[id]++
		}
	}
	var returned []h.ReplayHit
	for _, v := range r.initial[score.QuestionID].Call.Result.Results {
		if selected[v.ID] != 1 {
			return nil, errors.New("unattributed_final_hit")
		}
		returned = append(returned, h.ReplayHit{ID: v.ID, Context: v.Context})
	}
	return r.seed.MeasureSources(r.questions[score.QuestionID], score, union, returned)
}
