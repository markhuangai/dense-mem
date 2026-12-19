package main

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	h "github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/recall"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
)

// finishTrial joins the stopped server's authenticated packets directly. It
// replays only the single reader’s own initial ranking after shutdown.
func (r *retrievalReplay) finishTrial(ctx context.Context, report h.Report, emit func(string, any) error) error {
	if r.manifest.RecallTrial == "rerank" {
		return r.finishRerank(ctx, report, emit)
	}
	n := len(r.expected)
	id := report.Identity
	hop := r.manifest.RecallTrial == "hop"
	if hop && id.Strategy != r.manifest.Strategy {
		return errors.New("swapped_hop_measurement_strategy")
	}
	if n == 0 || n != len(r.initial) || n != len(r.requests) || n != len(report.Scores) || r.trialLogs == nil ||
		id.TrialIdentity != r.manifest.TrialIdentity || id.RunID != r.manifest.RunID || id.MappingHash == "" || id.CanonicalHash == "" {
		return errors.New("incomplete_split_capture")
	}
	measured := make([]h.CaseScore, n)
	seen := map[string]bool{}
	groups := map[string]int{}
	matched := 0
	for i, score := range report.Scores {
		if err := ctx.Err(); err != nil {
			return err
		}
		if seen[score.QuestionID] || !r.expected[score.QuestionID] || score.Policy != id.ReaderPolicy || score.Condition != "off" ||
			score.TrialObservation == nil || score.TrialObservation.QuestionID != score.QuestionID || len(score.TrialObservation.Hosts) != 1 || score.TrialObservation.Hosts[0].Policy != score.Policy {
			return errors.New("invalid_split_score")
		}
		seen[score.QuestionID] = true
		in := r.initial[score.QuestionID]
		if hop && in.Call.Error != "" {
			return errors.New("unscored_failed_initial_recall")
		}
		if in.Correlation != score.TrialObservation.Initial.CorrelationID {
			return errors.New("mismatched_independent_call")
		}
		if hop && (in.NeutralReaderDigest != score.FirstReaderDigest || score.ReaderDigest != "" && in.ReaderDigest != score.ReaderDigest) {
			return errors.New("hop_first_reader_input_does_not_match_returned_recall")
		}
		timing, err := r.trialLogs.scoreTiming(*score.TrialObservation)
		if err != nil {
			return err
		}
		if err = timing.Validate(score); err != nil {
			return err
		}
		req := r.requests[in.Correlation]
		if hop && id.Strategy == "generation_hop" {
			scope := r.seed.Scope
			if req == nil || r.correlations[in.Call.Result.ID] != in.Correlation ||
				req.Team != scope.TeamID || req.Credential != scope.CredentialID || req.Owner != scope.OwnerID {
				return errors.New("missing_or_stale_hop_request")
			}
			score.Hop, score.Membership, err = r.measureHop(r.questions[score.QuestionID], score, req, timing)
			if err != nil {
				return err
			}
			if err := emit("hop_ranking_verified", map[string]any{"question_id": score.QuestionID, "policy": score.Policy, "measurement": score.Hop}); err != nil {
				return err
			}
			score.Timing, score.TrialObservation = &timing, nil
			measured[i] = score
			continue
		}
		if hop {
			if req == nil || req.Hop == nil || req.Hop.stop == nil || req.Hop.stop.Reason != "off" || req.Hop.stop.Recall != in.Call.Result.ID {
				return errors.New("ordinary_control_without_hop_off_receipt")
			}
			for _, call := range timing.Calls {
				if call.Assessment != 0 || call.Rerank != 0 {
					return errors.New("unexpected_provider_work_in_ordinary_control")
				}
			}
		}
		row, err := r.row(r.seed.Scope, r.seed.Canonical, score)
		if err != nil {
			return err
		}
		score.Membership, err = r.membership(score, row)
		if err != nil {
			return err
		}
		if err := r.emitSplitRanking(score.QuestionID, row, emit); err != nil {
			return err
		}
		if !hop && score.Policy == "single" {
			query := strings.TrimSpace(r.questions[score.QuestionID].Query)
			if groups[query] == 0 {
				groups[query] = len(groups) + 1
			}
			score.WeightReplay, err = r.compareWeights(score, row, groups[query], emit)
			if err != nil {
				return err
			}
			if score.WeightReplay.Excluded == "" {
				matched++
			}
		}
		score.Timing = &timing
		score.TrialObservation = nil
		measured[i] = score
	}
	if len(r.trialLogs.calls) != 0 {
		return errors.New("unmatched_split_call")
	}
	if len(r.trialLogs.hopWires) != 0 || len(r.trialLogs.hopChoices) != 0 {
		return errors.New("unmatched_hop_assessment_wire")
	}
	if !hop && id.ReaderPolicy == "single" {
		if err := emit("retrieval_weight_coverage", map[string]any{"dataset": r.manifest.Dataset, "matched": matched, "excluded": n - matched}); err != nil {
			return err
		}
	}
	receipt := map[string]any{"run_id": id.RunID, "reader_policy": id.ReaderPolicy, "questions": n, "mapping_sha256": id.MappingHash}
	event := "split_capture_verified"
	if hop {
		event = "hop_capture_verified"
		receipt["retrieval_strategy"] = id.Strategy
	}
	if err := emit(event, receipt); err != nil {
		return err
	}
	copy(report.Scores, measured)
	return nil
}

// PreserveTimings never runs a model, replays a rank, or licenses completion.
func (r *retrievalReplay) PreserveTimings(ctx context.Context, report h.Report) {
	if r.manifest.RecallTrial != "hop" && r.manifest.RecallTrial != "rerank" ||
		r.rerank != nil && r.rerank.custodyFailed || r.trialLogs == nil || len(r.trialLogs.preserved) == 0 {
		return
	}
	claims := map[string]int{}
	for _, s := range report.Scores {
		if o := s.TrialObservation; o != nil && len(o.Hosts) == 1 {
			for _, call := range o.Hosts[0].Calls {
				claims[call.CorrelationID]++
			}
		}
	}
	for i, s := range report.Scores {
		if ctx.Err() != nil {
			return
		}
		o := s.TrialObservation
		if s.Timing != nil || !r.expected[s.QuestionID] || s.TrialOutcome == nil || o == nil ||
			o.QuestionID != s.QuestionID || o.Condition != "off" || len(o.Hosts) != 1 || o.Hosts[0].Policy != s.Policy ||
			o.Initial.CorrelationID == "" || (o.Initial.Error != "") != (s.TrialOutcome.Failure == "initial_recall") {
			continue
		}
		if slices.ContainsFunc(o.Hosts[0].Calls, func(call h.MemoryCall) bool { return claims[call.CorrelationID] != 1 }) {
			continue
		}
		timing, err := r.trialLogs.joinScoreTiming(*o, r.trialLogs.preserved, false)
		if err != nil || timing.Validate(s) != nil || (timing.Timeouts > 0) != s.TrialOutcome.ReaderTimedOut ||
			s.TrialOutcome.Failure == "initial_recall" && timing.Calls[0].Successful {
			continue
		}
		report.Scores[i].Timing = &timing
	}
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

func (r *retrievalReplay) compareWeights(score h.CaseScore, row replayRow, group int, emit func(string, any) error) (*h.WeightReplay, error) {
	q := r.questions[score.QuestionID]
	p := row.Spaces[r.seed.Scope.SpaceID]
	result := &h.WeightReplay{Version: 1}
	exclude := func(reason string) (*h.WeightReplay, error) {
		result.Excluded = reason
		return result, emit("retrieval_weight_excluded", map[string]any{"dataset": r.manifest.Dataset, "question_id": q.ID, "reason": reason})
	}
	diverged := func(stage string, want, got any) (*h.WeightReplay, error) {
		err := emit("retrieval_replay_divergence", map[string]any{"dataset": r.manifest.Dataset, "question_id": q.ID,
			"capture_sha256": hashBytes([]byte(p.Capture)), "stage": stage, "expected": want, "observed": got,
			"action": "verify the initial ranking packet and seed before comparing weights"})
		return nil, errors.Join(errors.New("relaxed_vote_divergence"), err)
	}
	for _, space := range slices.Sorted(maps.Keys(row.Spaces)) {
		branch := row.Spaces[space]
		if space != p.Space && len(branch.Text)+len(branch.Vector)+len(branch.Fused)+len(branch.Organization) > 0 {
			return exclude("multiple_spaces")
		}
		if branch.Decision || branch.DecisionOrder != nil {
			return exclude("reranking")
		}
		if branch.OrganizationEnabled || len(branch.Groups)+len(branch.Suppressed)+len(branch.Organization) != 0 {
			return exclude("organization")
		}
		if branch.Filtered || branch.Degraded || branch.ExpansionEnabled || branch.ExpansionRun || len(branch.Expansion)+len(branch.Known) > 0 {
			return exclude("unsupported_branch")
		}
	}
	if score.Degraded || p.SkipRefinement || p.LengthFirst || p.Limit != 10 {
		return exclude("incomplete_default")
	}
	if len(p.Omitted) > 0 || len(p.Pool) != len(p.Hydrated) || len(p.Pool) != len(p.Fused) {
		return exclude("missing_hydration")
	}
	for _, channel := range [][]search.SearchHit{p.Text, p.Vector} {
		seen := map[string]bool{}
		for _, hit := range channel {
			if hit.SourceKind != "evidence" || hit.SourceID == "" || seen[hit.SourceID] {
				return diverged("channel", "distinct Evidence", "invalid identity")
			}
			seen[hit.SourceID] = true
		}
	}
	weight, reason := recall.RelaxedTextWeight, "usable_vector"
	if len(p.Vector) == 0 {
		weight, reason = 1, "no_usable_vector"
	}
	if p.RelaxedWeight != weight || p.WeightReason != reason {
		return diverged("vote", []any{weight, reason}, []any{p.RelaxedWeight, p.WeightReason})
	}
	text := make(map[string]string, len(p.Pool))
	for i, id := range p.Pool {
		if i >= len(p.Fused) || p.Fused[i].ID != id {
			return diverged("pool", "fused candidate order", i)
		}
		item, ok := r.seed.Canonical[id]
		if !ok || p.Hydrated[id] != hashBytes([]byte(item.Content)) {
			return diverged("hydration", p.Hydrated[id], hashBytes([]byte(item.Content)))
		}
		text[id] = item.Content
	}
	var original []h.ReplayHit
	for _, v := range r.initial[q.ID].Call.Result.Results {
		original = append(original, h.ReplayHit{ID: v.ID, Context: v.Context})
	}
	result.QueryGroup = group
	result.Arms = make(map[string]h.WeightScore, 4)
	for _, phrase := range p.Plan.Phrases {
		sources := sourceSet{}
		for id, content := range text {
			if recall.ContainsRankingPhrase(content, phrase) {
				sources[r.seed.Canonical[id].SourceID] = true
			}
		}
		if len(sources) == 1 {
			result.RareName = true
			break
		}
	}
	for _, arm := range []weightArm{{"reduced", weight, false}, {"full", 1, false}, {"zero", 0, false}, {"removed", 0, true}} {
		if len(p.Vector) == 0 && !arm.remove {
			arm.weight = 1
		}
		order, err := recall.ReplayRanking(p, text, arm.weight, arm.remove)
		if err != nil {
			return diverged("ranking", "verified", err.Error())
		}
		var hits []h.ReplayHit
		for _, id := range order.Selected {
			hits = append(hits, h.ReplayHit{ID: id, Context: text[id]})
		}
		scored, err := r.seed.ScoreReplay(q, hits)
		if err != nil {
			return nil, err
		}
		if arm.name == "reduced" {
			for _, check := range []struct {
				stage     string
				want, got any
				ok        bool
			}{
				{"fusion", p.Fused, order.Fused, slices.Equal(p.Fused, order.Fused)},
				{"refinement", p.Order, order.Refined, slices.Equal(p.Order, order.Refined)},
				{"selection", p.Selected, order.Selected, slices.Equal(p.Selected, order.Selected)},
				{"scores", p.Scores, order.Scores, slices.Equal(p.Scores, order.Scores)},
				{"contexts", score.InitialDigest, scored.InitialDigest, slices.Equal(original, hits) && score.InitialDigest == scored.InitialDigest},
				{"metrics", metrics(score), metrics(scored), metrics(score) == metrics(scored)},
			} {
				if !check.ok {
					want, err := replayHash(check.want)
					if err != nil {
						return nil, err
					}
					got, err := replayHash(check.got)
					if err != nil {
						return nil, err
					}
					return diverged(check.stage, want, got)
				}
			}
		}
		m, err := r.seed.MeasureSources(q, scored, p.Pool, hits)
		if err != nil || m.OrdinalHash != score.Membership.OrdinalHash || !slices.Equal(m.CandidateUnion, score.Membership.CandidateUnion) ||
			arm.name == "reduced" && !slices.Equal(m.Returned, score.Membership.Returned) {
			return diverged("membership", "verified ordinal mapping", "mismatch")
		}
		result.Arms[arm.name] = h.WeightScore{Recall: [3]float64{scored.Recall1, scored.Recall5, scored.Recall10}, Text: scored.InitialTextCoverage, Returned: m.Returned}
		if err := emit("retrieval_weight_replay", map[string]any{
			"policy": "relaxed_vote_v1", "dataset": r.manifest.Dataset, "question_id": q.ID, "reader_policy": score.Policy,
			"capture_sha256": hashBytes([]byte(p.Capture)), "correlation_sha256": hashBytes([]byte(row.Correlation)),
			"recall_sha256": hashBytes([]byte(r.initial[q.ID].Call.Result.ID)), "arm": arm.name, "digest": scored.InitialDigest,
			"metrics": metrics(scored), "strict": p.Strict, "relaxed_weight": arm.weight, "removed": arm.remove, "weight_reason": reason,
		}); err != nil {
			return nil, err
		}
	}
	return result, nil
}
