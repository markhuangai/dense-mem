package main

import (
	"encoding/json"
	h "github.com/markhuangai/dense-mem/internal/evalharness"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	w "github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"maps"
	"slices"
	"strings"
)

// Never count an attempted or abandoned target as a completed lookup. It may
// still incur physical work. Final Recall and the actual reader answer belong
// to the executed strategy, not to an invented answer from the pre-score order.
func (r *retrievalReplay) measureRerankCall(q h.Question, call h.MemoryCall, c *rerankCall, req *replayRequest, index int, t h.CallTiming) (out h.RerankCall, final []string, verified bool, initial *int64, optional bool, err error) {
	bad := func() (h.RerankCall, []string, bool, *int64, bool, error) {
		return h.RerankCall{}, nil, false, nil, false, errDecisionProof
	}
	p := req.Hop
	if p == nil || p.stop == nil || p.stop.Lookups == nil || p.stop.Rounds == nil || p.stop.Attempted == nil || p.stop.Recall != req.Recall || len(c.lookups) != 1+*p.stop.Lookups || *p.stop.Lookups > 2 || len(c.packets) != len(c.summaries) {
		return bad()
	}
	out = h.RerankCall{Call: index, Stop: p.stop.Reason, Rounds: *p.stop.Rounds, AttemptedLookups: *p.stop.Attempted}
	used, tasks := map[string]bool{}, map[string]bool{}
	var union []string
	for i := 0; i < len(c.lookups); i++ {
		l, ok := c.lookups[i]
		if !ok {
			return bad()
		}
		v, d, u, e := r.measureLookup(q, call, c, req, l, used, tasks)
		if e != nil {
			return h.RerankCall{}, nil, false, nil, false, e
		}
		out.Lookups = append(out.Lookups, v)
		out.Reranking.Add(d)
		union = append(union, u...)
	}
	if len(c.orders)+len(c.packets) != len(used) {
		a := out.AttemptedLookups
		if a < 1 || a > 2 || a != len(out.Lookups) || p.steps[a].terminal == nil || p.steps[a].terminal.Completed == nil || *p.steps[a].terminal.Completed {
			return bad()
		}
		for cid, o := range c.orders {
			if used[cid] {
				continue
			}
			raw, ok := c.packets[o.CandidateCaptureID]
			if !ok || used[o.CandidateCaptureID] || o.Lookup != a || o.SpaceID != p.steps[a].terminal.Space || r.orderPhysical(o, raw) != nil {
				return bad()
			}
			d, e := matchRerankTask(o, raw, c.tasks[o.TaskID], policyFilter(nil))
			if e != nil || o.TaskID != "" && tasks[o.TaskID] {
				return bad()
			}
			if o.TaskID != "" {
				tasks[o.TaskID] = true
			}
			if out.AbandonedReranking.Tasks != 0 {
				return bad()
			}
			if o.Status == w.OrderScored {
				d.ValidatedTasks = 1
			} else {
				d = certifyDecisionTaskAccounting(d, c.tasks[o.TaskID])
			}
			out.AbandonedReranking = d
			if attachRerankBranch(p, o, raw) != nil {
				return bad()
			}
			used[cid], used[o.CandidateCaptureID] = true, true
		}
		if len(used) != len(c.orders)+len(c.packets) {
			return bad()
		}
	}
	var ds []hopMCPDegradation
	b, _ := json.Marshal(call.Result["degradations"])
	if json.Unmarshal(b, &ds) != nil {
		return bad()
	}
	var state rc.RecallSearchStates
	b, _ = json.Marshal(call.Result["search_states"])
	if json.Unmarshal(b, &state) != nil || !knownHopSearchState(state.Evidence) {
		return bad()
	}
	if hopProjectionDegraded(state.Evidence) {
		return h.RerankCall{}, nil, false, nil, false, errRerankProjectionUnavailable
	}
	var ranks []w.EvidenceRank
	initial = c.firstLookupUS
	if initial == nil || *initial < 0 || *initial > t.ServerUS {
		return bad()
	}
	switch r.manifest.Strategy {
	case w.StrategyOrdinary:
		if p.stop.Reason != "off" || out.Rounds != 0 || out.AttemptedLookups != 0 || len(p.attempts) != 0 || c.route.RecallHopEnabled {
			return bad()
		}
		ranks = c.lookups[0].After
		final = union
		verified = true
	case w.StrategyDecisionHop:
		if index != 0 || p.final == nil || p.final.InitialUS == nil || p.final.Round == nil || p.final.Lookup == nil || p.final.Attempted == nil || p.final.Reason != out.Stop || *p.final.Round != out.Rounds || *p.final.Lookup != *p.stop.Lookups || *p.final.Attempted != out.AttemptedLookups || *p.final.InitialUS > t.ServerUS || *initial > *p.final.InitialUS {
			return bad()
		}
		admitted := map[string]string{}
		base, ok := p.steps[0].branches[r.seed.Scope.SpaceID]
		if !ok {
			return bad()
		}
		for i := range out.Lookups {
			step := p.steps[i]
			if step.rank == nil || step.rank.InitialUS == nil || *step.rank.InitialUS != *p.final.InitialUS || len(step.branches) != len(step.summaries) {
				return bad()
			}
			for space, branch := range step.branches {
				if branch.summary != step.summaries[space] || !maps.Equal(branch.expected, base.expected) || branch.summary.Generation != base.expected[space] || branch.summary.Index != base.summary.Index || branch.summary.IndexGeneration != base.summary.IndexGeneration {
					return bad()
				}
				for id := range branch.hydrated {
					admitted[id] = space
				}
			}
			if _, _, e := r.proveHopRank(p, step.rank); e != nil {
				return bad()
			}
			if i == 0 && (!sameLookupRanks(step.rank.Items, c.lookups[0].After) || step.search != nil || step.terminal != nil) {
				return bad()
			}
			if i > 0 && (step.search == nil || !r.validHopSearch(strings.TrimSpace(q.Query), step, p.assessments[i-1])) {
				return bad()
			}
		}
		if _, e := verifyHopStop(p, state.Evidence, ds); e != nil {
			return bad()
		}
		if r.verifyHopPreAssessmentStop(q, p, admitted) != nil || r.verifyDecisionAssessments(q, c, p, admitted, tasks, &out.Assessment) != nil {
			return bad()
		}
		var e error
		final, verified, e = r.proveHopRank(p, p.final)
		if e != nil {
			return bad()
		}
		for _, x := range p.final.Items {
			ranks = append(ranks, w.EvidenceRank{SpaceID: x.Space, EvidenceID: x.ID, Rank: x.Rank, SHA256: x.Hash, Truncated: x.Truncated})
		}
	default:
		return bad()
	}
	if len(tasks) != len(c.tasks) {
		return bad()
	}
	rows, ok := call.Result["results"].([]map[string]any)
	if !ok || rows == nil || len(rows) != len(ranks) || len(rows) != len(req.Selected) {
		return bad()
	}
	for i, v := range ranks {
		if v.SpaceID != r.seed.Scope.SpaceID || v.Rank != i+1 || rows[i]["id"] != v.EvidenceID || rows[i]["sha256"] != v.SHA256 || rows[i]["space_kind"] != "team_shared" || rows[i]["exact"] != true || rows[i]["rank"] != v.Rank || req.Selected[i] != v.EvidenceID || v.Truncated {
			return bad()
		}
	}
	out.TargetDecisionFallback = out.Stop == "search_degraded" && targetOnlyDecisionFallback(p, out)
	optional = len(ds) > 0
	initialFallbacks := 0
	for _, d := range ds {
		initialDecision := d.Code == "decision_reranking_unavailable"
		if initialDecision {
			initialFallbacks++
			if !d.Optional || d.Required || d.Frontier != "evidence" || out.Lookups[0].Degraded == 0 {
				return bad()
			}
		}
		if !d.Optional || d.Required || d.Frontier != "evidence" {
			optional = false
			continue
		}
		if initialDecision {
			continue
		}
		if p.final != nil && strings.HasPrefix(d.Code, "recall_hop_") &&
			(out.Stop == "assessment_unavailable" || out.Stop == "deadline" || out.TargetDecisionFallback) {
			continue
		}
		optional = false
	}
	if initialFallbacks > 1 || (initialFallbacks > 0) != (out.Lookups[0].Degraded > 0) || out.Stop == "initial_degraded" && !optional {
		return bad()
	}
	return out, final, verified, initial, optional, nil
}
func certifyDecisionTaskAccounting(n h.DecisionWork, rows []*certifiedExchange) h.DecisionWork {
	if n.Tasks == 1 && n.Requests > 0 && n.Validated > 0 && n.Failed == 0 && n.NotDispatched == 0 && decisionTerminalInterrupted(rows) {
		n.InterruptedTasks = 1
	}
	return n
}

// A completed target with healthy projection can degrade solely because the
// optional reranker fell back. A target projection or SQL failure is not a
// healthy optional-only timing sample.
func targetOnlyDecisionFallback(p *hopRequest, c h.RerankCall) bool {
	if len(c.Lookups) < 2 || c.AttemptedLookups != len(c.Lookups)-1 {
		return false
	}
	last := p.steps[c.AttemptedLookups]
	if last.terminal == nil || last.search == nil || last.rank == nil || last.terminal.Disposition != "search_degraded" {
		return false
	}
	branch, ok := last.branches[last.terminal.Space]
	return ok && branch.decisionFallback && !branch.degraded && !hopProjectionDegraded(branch.searchState) && !hopProjectionDegraded(last.rank.SearchState)
}

func cloneRerankRequest(req *replayRequest) *replayRequest {
	copy := *req
	if req.Hop != nil {
		sequence := *req.Hop
		for i := range sequence.steps {
			sequence.steps[i].branches = maps.Clone(sequence.steps[i].branches)
			sequence.steps[i].summaries = maps.Clone(sequence.steps[i].summaries)
		}
		copy.Hop = &sequence
	}
	return &copy
}

// Each prefix lookup independently proves its actual initial or targeted
// order, authorization and validated parent. No invented final or stop is
// attached to this prefix if a subsequent protected stage is unavailable.
func (r *retrievalReplay) prefixRerankCall(q h.Question, call h.MemoryCall, cell *rerankCall, req *replayRequest, index int, t h.CallTiming) h.RerankCall {
	out := h.RerankCall{Call: index, Stop: "prefix_only"}
	if r.manifest.Strategy != w.StrategyDecisionHop || index != 0 || req.Hop == nil || cell.route == nil ||
		req.Hop.id != cell.route.OperationID || req.Hop.recall != cell.route.RecallID ||
		cell.firstLookupUS == nil || *cell.firstLookupUS < 0 || *cell.firstLookupUS > t.ServerUS {
		return out
	}
	req = cloneRerankRequest(req)
	p := req.Hop
	used, tasks := map[string]bool{}, map[string]bool{}
	admitted := map[string]string{}
	seen := map[string]bool{normalizedHopQuery(q.Query): true}
	for i := 0; i <= 2; i++ {
		l, ok := cell.lookups[i]
		step := p.steps[i]
		if !ok || step.rank == nil || step.rank.InitialUS == nil || *step.rank.InitialUS < *cell.firstLookupUS || *step.rank.InitialUS > t.ServerUS ||
			(i > 0 && *step.rank.InitialUS != *p.steps[0].rank.InitialUS) {
			break
		}
		lookup, work, _, err := r.measureLookup(q, call, cell, req, l, used, tasks)
		if err != nil {
			break
		}
		step = p.steps[i]
		if _, _, err := r.proveHopRank(p, step.rank); err != nil {
			break
		}
		if i == 0 {
			if !sameLookupRanks(step.rank.Items, l.After) || step.search != nil || step.terminal != nil {
				break
			}
		} else {
			assessment, err := r.verifyDecisionAssessment(q, cell, p, admitted, i)
			clueIndex := slices.IndexFunc(assessment.options, func(c hopClue) bool { return c.Option == assessment.selected })
			if err != nil || tasks[assessment.task] || clueIndex < 2 || step.search == nil || !r.validHopSearch(strings.TrimSpace(q.Query), step, p.assessments[i-1]) ||
				r.verifyKnownHopLookup(q, p, i, assessment.options[clueIndex], seen, true) != nil {
				break
			}
			tasks[assessment.task] = true
			out.Assessment.Add(assessment.work)
			out.Rounds++
			out.AttemptedLookups++
		}
		out.Lookups = append(out.Lookups, lookup)
		out.Reranking.Add(work)
		for space, branch := range step.branches {
			for id := range branch.hydrated {
				admitted[id] = space
			}
		}
	}
	return out
}

type verifiedDecisionAssessment struct {
	task, selected string
	options        []hopClue
	work           h.DecisionWork
	markers        int
}

func (r *retrievalReplay) verifyDecisionAssessment(q h.Question, c *rerankCall, p *hopRequest, admitted map[string]string, round int) (out verifiedDecisionAssessment, err error) {
	rank := p.assessments[round-1]
	if rank == nil || rank.InitialUS == nil || p.steps[0].rank == nil || p.steps[0].rank.InitialUS == nil || *rank.InitialUS != *p.steps[0].rank.InitialUS {
		return out, errDecisionProof
	}
	if _, _, e := r.proveHopRank(p, rank); e != nil {
		return out, errDecisionProof
	}
	expected, stop, e := r.replayHopPolicy(q, p, rank, admitted)
	if e != nil || stop != "" {
		return out, errDecisionProof
	}
	var packet hopAssessmentPacket
	if json.Unmarshal(expected, &packet) != nil {
		return out, errDecisionProof
	}
	out.options = packet.Options
	for id, rows := range c.tasks {
		if len(rows) > 0 && rows[0].receipt.Phase == w.PhaseAssessment && rows[0].receipt.Round == round {
			if out.task != "" {
				return out, errDecisionProof
			}
			out.task = id
		}
	}
	if out.task == "" {
		return out, errDecisionProof
	}
	scope := w.LookupScope{CallScope: c.route.CallScope, Round: round, Lookup: round - 1}
	rows, n, e := verifyDecisionTask(c.tasks[out.task], out.task, scope, w.PhaseAssessment, "", "", 0, c.route.SettingsRevision)
	if e != nil || n.Batches != 1 && !(n.Batches == 0 && n.NotDispatched == 1 && n.Requests == 0) {
		return out, errDecisionProof
	}
	out.work = certifyDecisionTaskAccounting(n, rows)
	for _, v := range rows {
		e := v.receipt
		if !e.Dispatched {
			continue
		}
		mark := p.attempts[e.ExchangeID]
		if mark == nil || !mark.marker || mark.packet == nil || mark.identity.Attempt != e.Attempt || mark.identity.Assessment != e.TaskID || mark.identity.InputHash != hashBytes(expected) || v.packetHash != mark.identity.InputHash || mark.identity.Round != round || mark.identity.Settings != c.route.SettingsRevision || mark.identity.Recall != c.route.RecallID || mark.identity.Operation != c.route.OperationID {
			return out, errDecisionProof
		}
		out.markers++
		if e.Outcome != "validated" || !decisionTerminalSucceeded(rows) {
			if mark.identity.Outcome == "validated" {
				return out, errDecisionProof
			}
			continue
		}
		a, ok := v.answers["action"]
		if !ok || out.work.ValidatedTasks != 0 {
			return out, errDecisionProof
		}
		out.selected = a.Choice
		for k, v := range a.Probabilities {
			if k != a.Choice && v == a.Probabilities[a.Choice] {
				out.selected = "no_clue"
			}
		}
		if mark.identity.Outcome != "validated" || mark.identity.Selected != out.selected {
			return out, errDecisionProof
		}
		out.work.ValidatedTasks = 1
	}
	return out, nil
}

func (r *retrievalReplay) verifyDecisionAssessments(q h.Question, c *rerankCall, p *hopRequest, admitted map[string]string, used map[string]bool, work *h.DecisionWork) error {
	seen := map[string]bool{normalizedHopQuery(q.Query): true}
	markers := 0
	for round := 1; round <= 2; round++ {
		rank := p.assessments[round-1]
		if (round <= *p.stop.Rounds) != (rank != nil) {
			return errDecisionProof
		}
		if rank == nil {
			continue
		}
		v, err := r.verifyDecisionAssessment(q, c, p, admitted, round)
		if err != nil || used[v.task] {
			return errDecisionProof
		}
		work.Add(v.work)
		markers += v.markers
		used[v.task] = true
		if round <= *p.stop.Attempted {
			i := slices.IndexFunc(v.options, func(z hopClue) bool { return z.Option == v.selected })
			if i < 2 || r.verifyHopLookup(q, p, round, v.options[i], seen) != nil {
				return errDecisionProof
			}
		}
		if round == *p.stop.Rounds && round > *p.stop.Attempted {
			switch p.stop.Reason {
			case "sufficient", "no_clue":
				if v.selected != p.stop.Reason {
					return errDecisionProof
				}
			case "assessment_unavailable":
				if v.selected != "" || v.work.Failed+v.work.InterruptedTasks == 0 {
					return errDecisionProof
				}
			case "deadline", "stale_evidence", "search_degraded":
				// The already authenticated fresh-read/stop receipt can occur
				// before admission or after a validated Decision verdict.
				if v.selected == "" && v.work.Failed+v.work.InterruptedTasks == 0 {
					return errDecisionProof
				}
			default:
				return errDecisionProof
			}
		}
	}
	if markers != len(p.attempts) {
		return errDecisionProof
	}
	return nil
}
