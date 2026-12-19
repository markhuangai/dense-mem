package main

import (
	"context"
	"encoding/json"
	"errors"
	h "github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/recall"
	w "github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	sc "github.com/markhuangai/dense-mem/internal/search/contract"
	"maps"
	"reflect"
	"slices"
	"strings"
)

// Correlation includes later Recall calls: a lookup numbered zero is local to a
// call, and is not necessarily the question's first search.
func (r *retrievalReplay) observeRerank(event string, line, body []byte) error {
	var x decisionLogHeader
	if jsonstrict.RejectDuplicateFields(line) != nil || json.Unmarshal(line, &x) != nil || r.seed == nil || timingCorrelation(x.Correlation) == "" || x.Team != r.seed.Scope.TeamID || x.Owner != r.seed.Scope.OwnerID || x.Credential != r.seed.Scope.CredentialID {
		return errDecisionProof
	}
	c, e := r.cell(x.Correlation)
	if e != nil {
		return e
	}
	req := r.requests[x.Correlation]
	if req == nil {
		if len(r.requests) >= maxTimingCalls {
			return errDecisionProof
		}
		req = &replayRequest{Team: x.Team, Owner: x.Owner, Credential: x.Credential}
		r.requests[x.Correlation] = req
	}
	if req.Team != x.Team || req.Owner != x.Owner || req.Credential != x.Credential {
		return errDecisionProof
	}
	outer := func(s w.CallScope) bool {
		return r.scope(s) && x.Correlation == s.CorrelationID && x.Team == s.TeamID && x.Owner == s.ProfileID && x.Credential == s.CredentialID && x.Recall == s.RecallID && x.OperationID == s.OperationID
	}
	if event == w.RouteEvent || event == w.OrderEvent && len(body) > 0 || event == w.LookupEvent {
		if timingCorrelation(x.Capture) == "" || r.captures[x.Capture] {
			return errDecisionProof
		}
		r.captures[x.Capture] = true
	}
	switch event {
	case w.RouteEvent:
		var p w.RouteReceipt
		if exactDecisionObject(body, &p) != nil || c.route != nil || !outer(p.CallScope) || p.Version != w.ReceiptVersion || p.SettingsRevision == "" || p.SettingsRevision != r.rerank.ownedSettings || p.PolicyRevision != modelprovider.DecisionPolicyRevision || p.Provider != w.DecisionProvider || p.RequestedModel != w.DecisionModel || p.MaxInputTokens != w.DecisionInputTokens || p.MaxQuestionInputTokens != w.DecisionQuestionTokens || !p.RecallRerankingEnabled || p.Reason != "provider_enabled" || p.RecallHopEnabled != (r.manifest.Strategy == w.StrategyDecisionHop) || p.RecallHopEnabled && p.AssessmentRoute != "decision" || !p.RecallHopEnabled && p.AssessmentRoute != "off" {
			return errDecisionProof
		}
		if prev := r.hopOperations[p.OperationID]; prev != "" && prev != p.CorrelationID {
			return errDecisionProof
		}
		r.hopOperations[p.OperationID] = p.CorrelationID
		c.route = &p
		return nil
	case w.OrderEvent:
		if body == nil {
			return nil
		}
		var p w.OrderReceipt
		if exactDecisionObject(body, &p) != nil || c.route == nil || !outer(p.CallScope) || p.CallScope != c.route.CallScope || p.Version != w.ReceiptVersion || p.SettingsRevision != r.rerank.ownedSettings || p.RankingPolicy != modelprovider.DecisionPolicyRevision || p.Round != p.Lookup || p.Lookup < 0 || p.Lookup > 2 || p.SpaceID != x.Space || c.packets[p.CandidateCaptureID].branch.summary.Capture == "" || len(c.orders) >= 6 {
			return errDecisionProof
		}
		f, ok := c.fetch[p.CandidateCaptureID]
		if !ok || f.Round == nil || f.Lookup == nil || *f.Round != p.Round || *f.Lookup != p.Lookup || f.Requested != p.RequestedLimit || f.Selection != p.SelectionLimit || f.Lexical == nil || f.Vector == nil || f.Prepared == nil || f.PreparedUsed == nil || *f.Lexical != p.LexicalReadLimit || *f.Vector != p.VectorReadLimit || *f.Prepared != p.PreparedReadLimit || *f.PreparedUsed != p.PreparedUsed || f.State != c.packets[p.CandidateCaptureID].branch.searchState {
			return errDecisionProof
		}
		c.orders[x.Capture] = p
		return nil
	case w.LookupEvent:
		var p w.LookupReceipt
		if exactDecisionObject(body, &p) != nil || c.route == nil || !outer(p.CallScope) || p.CallScope != c.route.CallScope || p.Version != w.ReceiptVersion || p.Round != p.Lookup || p.Lookup < 0 || p.Lookup > 2 || p.Limit != 10 || len(p.Branches) < 1 || len(p.Branches) > 2 || p.Lookup > 0 && len(p.Branches) != 1 || p.Before == nil || p.After == nil || c.lookups[p.Lookup].Version != 0 {
			return errDecisionProof
		}
		for _, b := range p.Branches {
			if o, ok := c.orders[b.CaptureID]; !ok || o.SpaceID != b.SpaceID || o.LookupScope != p.LookupScope {
				return errDecisionProof
			}
		}
		if p.Lookup == 0 {
			if x.FirstLookupUS == nil || *x.FirstLookupUS < 0 {
				return errDecisionProof
			}
			c.firstLookupUS = x.FirstLookupUS
		} else if x.FirstLookupUS != nil {
			return errDecisionProof
		}
		c.lookups[p.Lookup] = p
		return nil
	case "recall_selected":
		if req.Recall != "" || x.Recall == "" || c.route == nil || x.Recall != c.route.RecallID || r.correlations[x.Recall] != "" || x.Selected == nil || len(x.Selected) > 10 || !uniqueStrings(x.Selected) {
			return errDecisionProof
		}
		req.Recall = x.Recall
		req.Selected = x.Selected
		r.correlations[x.Recall] = x.Correlation
		return nil
	case "recall_ranking", "recall_ranked_candidates":
		if c.route == nil || timingCorrelation(x.Capture) == "" || x.Space == "" {
			return errDecisionProof
		}
		if event == "recall_ranking" {
			if len(c.summaries) >= 6 || c.summaries[x.Capture].Capture != "" {
				return errDecisionProof
			}
			summary, e := readHopBranchSummary(x.replayLogIdentity, line)
			var f rerankFetchSummary
			if e != nil || json.Unmarshal(line, &f) != nil || x.OperationID != c.route.OperationID || x.Recall != c.route.RecallID {
				return errDecisionProof
			}
			c.fetch[x.Capture] = f
			c.summaries[x.Capture] = summary
			return nil
		}
		if r.captures[x.Capture] || len(c.packets) >= 6 {
			return errDecisionProof
		}
		r.captures[x.Capture] = true
		p, e := r.verifyRerankPacket(x, body)
		if e != nil || p.branch.summary != c.summaries[x.Capture] {
			return errDecisionProof
		}
		c.packets[x.Capture] = p
		return nil
	case "recall_hop_assessment", "recall_hop_assessment_attempt":
		return r.observeHopAttempt(req, event, line, body)
	}
	if strings.HasPrefix(event, "recall_hop_") {
		return r.observeHop(req, x.replayLogIdentity, event, line, body)
	}
	return errDecisionProof
}
func (r *retrievalReplay) verifyRerankPacket(x decisionLogHeader, raw []byte) (rerankPacket, error) {
	var p replayPacket
	bad := func() (rerankPacket, error) { return rerankPacket{}, errDecisionProof }
	if exactDecisionObject(raw, &p) != nil {
		return bad()
	}
	if p.RerankScope == nil || p.RerankScope.CallScope != r.rerank.cells[x.Correlation].route.CallScope || p.RerankScope.Round != p.RerankScope.Lookup || p.RerankScope.Lookup < 0 || p.RerankScope.Lookup > 2 || p.Capture != x.Capture || p.Space != x.Space || !p.Decision || p.DecisionOrder != nil || p.ExpansionEnabled || p.ExpansionRun || p.OrganizationEnabled || len(p.Expansion)+len(p.Groups)+len(p.Suppressed) > 0 || p.Limit != 10 || p.CandidateLimit != 60 || p.Generation <= 0 || p.Expected[p.Space] != p.Generation || len(p.Expected) < 1 || len(p.Expected) > 2 || p.IndexID == "" || p.IndexGeneration < 1 || len(p.Known) > 200 || !uniqueStrings(p.Known) || p.Hydrated == nil || len(p.Selected) > 50 || p.Selected == nil || !uniqueStrings(p.Selected) || !uniqueStrings(p.Pool) || !uniqueStrings(p.Order) || len(p.Order) != len(p.Pool) || p.Query != strings.TrimSpace(p.Query) || p.Query != "" && !reflect.DeepEqual(p.Plan, recall.HopReplayTextPlan(p.Query)) || !knownHopSearchState(p.SearchState) {
		return bad()
	}
	if p.RerankStages == nil || p.RerankStages.Grouping != "disabled" || !slices.Equal(p.RerankStages.AfterRefinement, p.Selected) ||
		p.Query == "" && (p.TextRun || p.VectorRun || !p.OrganizationRun) || p.Query != "" && (!p.TextRun || p.OrganizationRun) {
		return bad()
	}
	g := r.seed.Scope
	if p.Expected[g.SpaceID] != g.Generation {
		return bad()
	}
	channels := map[string]bool{}
	for _, hits := range [][]sc.SearchHit{p.Text, p.Vector, p.Organization} {
		if len(hits) > p.CandidateLimit {
			return bad()
		}
		seen := map[string]bool{}
		for _, v := range hits {
			if v.TeamID != g.TeamID || v.SourceKind != "evidence" || !canonicalHopEvidenceID(v.SourceID) || seen[v.SourceID] || p.Space != g.SpaceID || p.Generation != g.Generation || r.seed.Canonical[v.SourceID].SourceID == "" {
				return bad()
			}
			seen[v.SourceID] = true
			channels[v.SourceID] = true
		}
	}
	for _, id := range p.Pool {
		if !channels[id] {
			return bad()
		}
	}
	for _, id := range p.Known {
		if !canonicalHopEvidenceID(id) || r.seed.Canonical[id].SourceID == "" {
			return bad()
		}
	}
	text := map[string]string{}
	for id, sha := range p.Hydrated {
		z := r.seed.Canonical[id]
		if !channels[id] || z.SourceID == "" || hashBytes([]byte(z.Content)) != sha {
			return bad()
		}
		text[id] = z.Content
	}
	if recall.VerifyRerankReplayFusion(p) != nil || recall.VerifyRerankReplaySelection(p, text) != nil {
		return bad()
	}
	b := hopBranch{rerankSpace: p.Space, rerankStages: p.RerankStages, rerankOrganizationRun: p.OrganizationRun, summary: hopBranchSummary{rankingSummary: rankingSummary{x.Capture, p.Strict, p.Generation, p.IndexID, p.IndexGeneration}, weight: p.RelaxedWeight, reason: p.WeightReason, text: len(p.Text), vector: len(p.Vector), limit: p.Limit, candidateLimit: p.CandidateLimit}, expected: p.Expected, query: p.Query, known: p.Known, hydrated: p.Hydrated, refinement: p.HopReplayRefinement(), selected: p.Selected, degraded: p.Degraded || p.TextRun && !p.VectorRun, searchState: p.SearchState}
	return rerankPacket{scope: *p.RerankScope, branch: b, channels: slices.Sorted(maps.Keys(channels)), hydrated: slices.Sorted(maps.Keys(p.Hydrated)), refined: p.RerankStages.AfterRefinement, textRun: p.TextRun, vectorRun: p.VectorRun, filtered: p.Filtered, candidateScores: p.Scores}, nil
}
func (r *retrievalReplay) orderPhysical(o w.OrderReceipt, p rerankPacket) error {
	if o.LookupScope != p.scope || o.SpaceID != p.branch.rerankSpace || o.SpaceGeneration <= 0 || o.SpaceGeneration != p.branch.summary.Generation || o.SpaceKind != "team_shared" && o.SpaceKind != "private" || (o.SpaceID == r.seed.Scope.SpaceID) != (o.SpaceKind == "team_shared") || o.IndexID != p.branch.summary.Index || o.IndexGeneration != int64(p.branch.summary.IndexGeneration) || o.RequestedLimit != p.branch.summary.limit || o.CandidateLimit != p.branch.summary.candidateLimit || o.SelectionLimit != 50 || o.PreparedReadLimit != 0 && o.PreparedReadLimit != o.CandidateLimit || o.PreparedUsed && (o.PreparedReadLimit != o.CandidateLimit || !p.textRun) || o.LexicalReadLimit != physicalDepth(p.textRun, o.CandidateLimit) || o.VectorReadLimit != physicalDepth(p.vectorRun, o.CandidateLimit) || o.Before == nil || o.After == nil || o.ExchangeIDs == nil || o.Scores == nil || o.Status == w.OrderFailed || len(p.branch.selected) != len(o.Before) || len(o.After) != len(o.Before) || !uniqueStrings(o.After) {
		return errDecisionProof
	}
	for i, b := range o.Before {
		if b.GroupID != namedGroup(i) || b.QuestionName != b.GroupID || b.EvidenceID != p.branch.selected[i] || b.Rank != i+1 || p.branch.hydrated[b.EvidenceID] != b.SHA256 || b.Truncated {
			return errDecisionProof
		}
	}
	return nil
}
func physicalDepth(ran bool, n int) int {
	if ran {
		return n
	}
	return 0
}
func policyFilter(t any) string { return hashJSONValue([]any{t, nil, nil}) }
func rerankArgs(v any) []string {
	switch a := v.(type) {
	case nil:
		return nil
	case []string:
		return a
	case []any:
		b := make([]string, 0, len(a))
		for _, x := range a {
			s, ok := x.(string)
			if !ok {
				return []string{"invalid"}
			}
			b = append(b, s)
		}
		return b
	}
	return []string{"invalid"}
}
func (r *retrievalReplay) rerankOrder(q h.Question, union []string, ranks []w.EvidenceRank) (h.RerankOrder, error) {
	var out h.RerankOrder
	hits := make([]h.ReplayHit, 0, len(ranks))
	seen := map[string]bool{}
	for i, x := range ranks {
		z := r.seed.Canonical[x.EvidenceID]
		if seen[x.EvidenceID] || z.SourceID == "" || x.SpaceID != r.seed.Scope.SpaceID || x.Rank != i+1 || x.Truncated || hashBytes([]byte(z.Content)) != x.SHA256 {
			return out, errDecisionProof
		}
		hits = append(hits, h.ReplayHit{ID: x.EvidenceID, Context: z.Content})
		seen[x.EvidenceID] = true
	}
	score, e := r.seed.ScoreReplay(q, hits)
	if e != nil {
		return out, e
	}
	m, e := r.seed.MeasureSources(q, score, union, hits)
	if e != nil {
		return out, e
	}
	return h.RerankOrder{Recall: [3]float64{score.Recall1, score.Recall5, score.Recall10}, TextCoverage: score.InitialTextCoverage, Membership: m}, nil
}
func (r *retrievalReplay) mask(q h.Question, ids []string) ([]uint32, error) {
	o, e := r.rerankOrder(q, ids, nil)
	if e != nil {
		return nil, e
	}
	return o.Membership.CandidateUnion, nil
}
func attachRerankBranch(p *hopRequest, o w.OrderReceipt, raw rerankPacket) error {
	if p == nil || o.Lookup < 0 || o.Lookup > 2 || p.id != o.OperationID || p.recall != o.RecallID {
		return errDecisionProof
	}
	s := &p.steps[o.Lookup]
	if s.branches == nil {
		s.branches = map[string]hopBranch{}
	}
	if s.summaries == nil {
		s.summaries = map[string]hopBranchSummary{}
	}
	if _, ok := s.branches[o.SpaceID]; ok {
		return errDecisionProof
	}
	b := raw.branch
	b.selected = slices.Clone(o.After)
	b.decisionFallback = o.Status == w.OrderDegraded
	s.branches[o.SpaceID] = b
	s.summaries[o.SpaceID] = b.summary
	return nil
}
func (r *retrievalReplay) measureLookup(q h.Question, host h.MemoryCall, c *rerankCall, req *replayRequest, l w.LookupReceipt, used, tasks map[string]bool) (h.RerankLookup, h.DecisionWork, []string, error) {
	out := h.RerankLookup{Lookup: l.Lookup, Reasons: map[string]int{}}
	var cost h.DecisionWork
	bad := func() (h.RerankLookup, h.DecisionWork, []string, error) { return out, cost, nil, errDecisionProof }
	var all, hydrated, beforeGrouping, afterGrouping, refined, preselection, pool []string
	var orders []w.OrderReceipt
	var expected map[string]int64
	var idx string
	var gen int
	seenSpace := map[string]bool{}
	for _, ref := range l.Branches {
		o, ok := c.orders[ref.CaptureID]
		p := c.packets[o.CandidateCaptureID]
		if !ok || seenSpace[o.SpaceID] || used[ref.CaptureID] || used[o.CandidateCaptureID] || o.LookupScope != l.LookupScope || o.SpaceID != ref.SpaceID || r.orderPhysical(o, p) != nil {
			return bad()
		}
		seenSpace[o.SpaceID] = true
		stages := p.branch.rerankStages
		if stages == nil || stages.Grouping != "disabled" {
			return bad()
		}
		if r.trialLogs == nil || !r.trialLogs.rerankChannelsBound(l.CorrelationID, p.branch.query, p.textRun, p.vectorRun, p.branch.rerankOrganizationRun) {
			return out, cost, nil, errRerankProjectionUnavailable
		}
		out.Grouping = stages.Grouping
		if l.Lookup == 0 && (p.branch.degraded || hopProjectionDegraded(p.branch.searchState)) {
			return out, cost, nil, errRerankProjectionUnavailable
		}
		if expected == nil {
			expected = p.branch.expected
			idx = p.branch.summary.Index
			gen = p.branch.summary.IndexGeneration
		} else if !maps.Equal(expected, p.branch.expected) || idx != p.branch.summary.Index || gen != p.branch.summary.IndexGeneration {
			return bad()
		}
		used[ref.CaptureID], used[o.CandidateCaptureID] = true, true
		topics := host.Arguments["topic_ids"]
		filter := policyFilter(nil)
		if l.Lookup == 0 {
			query, _ := host.Arguments["query"].(string)
			limit, _ := json.Marshal(host.Arguments["limit"])
			if string(limit) != "10" || p.branch.query != strings.TrimSpace(query) || p.branch.query == "" && len(rerankArgs(topics)) == 0 || !slices.Equal(p.branch.known, rerankArgs(host.Arguments["known_evidence_ids"])) || p.filtered != (len(rerankArgs(topics)) > 0) || host.Arguments["valid_at"] != nil || host.Arguments["known_at"] != nil {
				return bad()
			}
			filter = policyFilter(topics)
		}
		d, e := matchRerankTask(o, p, c.tasks[o.TaskID], filter)
		if e != nil || o.TaskID != "" && tasks[o.TaskID] {
			return bad()
		}
		if o.TaskID != "" {
			tasks[o.TaskID] = true
		}
		if o.Status == w.OrderScored {
			d.ValidatedTasks = 1
		} else {
			d = certifyDecisionTaskAccounting(d, c.tasks[o.TaskID])
		}
		cost.Add(d)
		switch o.Status {
		case w.OrderScored:
			out.Scored++
		case w.OrderDegraded:
			out.Degraded++
		case w.OrderSkipped:
			out.Skipped++
		default:
			return bad()
		}
		out.Reasons[o.Reason]++
		all = append(all, p.channels...)
		hydrated = append(hydrated, p.hydrated...)
		beforeGrouping = append(beforeGrouping, stages.BeforeGrouping...)
		afterGrouping = append(afterGrouping, stages.AfterGrouping...)
		refined = append(refined, p.refined...)
		preselection = append(preselection, stages.Preselection...)
		pool = append(pool, p.branch.selected...)
		orders = append(orders, o)
		if r.manifest.Strategy == w.StrategyDecisionHop && attachRerankBranch(req.Hop, o, p) != nil {
			return bad()
		}
	}
	if l.Lookup == 0 && len(orders) != len(expected) && !(len(rerankArgs(host.Arguments["topic_ids"])) > 0 && len(orders) == 1 && orders[0].SpaceID == r.seed.Scope.SpaceID) {
		return bad()
	}
	before, after, e := recall.MergeRerankOrders(orders, l.Limit)
	if e != nil || !slices.Equal(before, l.Before) || !slices.Equal(after, l.After) {
		return bad()
	}
	out.Before, e = r.rerankOrder(q, all, before)
	if e != nil {
		return bad()
	}
	out.After, e = r.rerankOrder(q, all, after)
	if e != nil {
		return bad()
	}
	out.Reranking = cost
	out.Channels = out.Before.Membership.CandidateUnion
	out.Hydrated, e = r.mask(q, hydrated)
	if e != nil {
		return bad()
	}
	for _, stage := range []struct {
		dst *[]uint32
		ids []string
	}{
		{&out.BeforeGrouping, beforeGrouping}, {&out.AfterGrouping, afterGrouping},
		{&out.AfterRefinement, refined}, {&out.Preselection, preselection},
	} {
		*stage.dst, e = r.mask(q, stage.ids)
		if e != nil {
			return out, cost, nil, e
		}
	}
	out.Shortlist, e = r.mask(q, pool)
	return out, cost, all, e
}
func sameLookupRanks(a []hopItem, b []w.EvidenceRank) bool {
	return slices.EqualFunc(a, b, func(x hopItem, y w.EvidenceRank) bool {
		return x.Space == y.SpaceID && x.ID == y.EvidenceID && x.Rank == y.Rank && x.Hash == y.SHA256 && x.Truncated == y.Truncated
	})
}

// Reconcile the closed server route with every positive SDK response before
// publishing usage or consuming timing entries. A failed call may have an
// independently authenticated echoed correlation without an available body;
// it supplies no result identity, but is not contrary evidence on its own.
func (r *retrievalReplay) ownRerankRecallID(call h.MemoryCall, resultID string, owners map[string]string) bool {
	corr := call.CorrelationID
	claim := func(id string) bool {
		if id == "" {
			return true
		}
		if !strings.HasPrefix(id, "rec_") || timingCorrelation(strings.TrimPrefix(id, "rec_")) == "" ||
			timingCorrelation(corr) == "" || owners[id] != "" && owners[id] != corr ||
			r.correlations[id] != "" && r.correlations[id] != corr {
			return false
		}
		owners[id] = corr
		return true
	}
	c := r.rerank.cells[corr]
	if c == nil || c.route == nil {
		return claim(resultID)
	}
	route := c.route.CallScope
	req := r.requests[corr]
	return r.scope(route) && route.CorrelationID == corr && claim(route.RecallID) &&
		(req == nil || req.Recall == "" || req.Recall == route.RecallID) &&
		(resultID == route.RecallID || call.Error != "" && resultID == "")
}

func (r *retrievalReplay) finishRerank(ctx context.Context, report h.Report, emit func(string, any) error) error {
	id := report.Identity
	n := len(r.expected)
	if r.rerank == nil || r.rerank.custodyFailed || r.rerank.ownedSettings == "" || r.seed == nil || r.trialLogs == nil || n == 0 || len(r.initial) != n || len(report.Scores) != n || id.Version != 4 || id.RerankBinding != r.manifest.RerankBinding || id.TrialIdentity != r.manifest.TrialIdentity || id.RunID != r.manifest.RunID || id.Strategy != r.manifest.Strategy || id.CanonicalHash == "" || id.MappingHash == "" {
		return errDecisionProof
	}
	// Resolve the entire committed ownership roster before mutating any
	// measurement or retiring any records. Never convert a genuinely
	// unknown, duplicated or wrong-scope record into local timing loss.
	claims, questions := map[string]bool{}, map[string]bool{}
	tools, recallOwners := map[string]string{}, map[string]string{}
	for _, s := range report.Scores {
		if err := ctx.Err(); err != nil {
			return err
		}
		o := s.TrialObservation
		q := r.questions[s.QuestionID]
		in := r.initial[s.QuestionID]
		if !r.expected[s.QuestionID] || questions[s.QuestionID] || q.ID != s.QuestionID || o == nil || o.QuestionID != q.ID ||
			len(o.Hosts) != 1 || o.Condition != "off" || o.Hosts[0].Policy != s.Policy || s.Policy != id.ReaderPolicy ||
			s.TrialOutcome == nil || len(o.Hosts[0].Calls) != s.MemoryCalls || in.Call.Tool != "recall_memory" ||
			in.Correlation != o.Initial.CorrelationID || in.Call.Error != o.Initial.Error ||
			in.NeutralReaderDigest != s.FirstReaderDigest || s.ReaderDigest != "" && in.ReaderDigest != s.ReaderDigest ||
			r.trialLogs.claimRerankCalls(*o, r.trialLogs.calls, claims) != nil {
			return errDecisionProof
		}
		questions[q.ID] = true
		for j, call := range o.Hosts[0].Calls {
			if call.CorrelationID != "" {
				tools[call.CorrelationID] = call.Tool
			}
			if call.Tool != "recall_memory" {
				continue
			}
			raw := call.Result["recall_id"]
			resultID, isID := raw.(string)
			initialID, _ := o.Initial.Result["recall_id"].(string)
			if raw != nil && !isID || j == 0 && (resultID != in.Call.Result.ID || resultID != initialID) ||
				!r.ownRerankRecallID(call, resultID, recallOwners) {
				r.rerank.custodyFailed = true
				return errDecisionProof
			}
		}
	}
	for corr := range r.rerank.cells {
		if tools[corr] != "recall_memory" {
			return errDecisionProof
		}
	}
	for corr := range r.trialLogs.calls {
		if !claims[corr] {
			return errDecisionProof
		}
	}
	if err := r.trialLogs.publishRerankCensus(r.rerank, report.ServerUsage, tools); err != nil {
		return err
	}

	counts := map[string]int{"scored": 0, "degraded": 0, "skipped": 0, "failed": 0, "unscored": 0}
	reasons := map[string]int{}
	failed, incomplete, partialRows := 0, 0, 0
	for i, s := range report.Scores {
		if err := ctx.Err(); err != nil {
			return err
		}
		o, q, in := s.TrialObservation, r.questions[s.QuestionID], r.initial[s.QuestionID]
		host := o.Hosts[0]
		prefix := &h.RerankPartialMeasurement{Version: 1, Scope: "certified_lower_bound"}
		gap := func(reason string) {
			s.RerankUnavailable = reason
			s.TrialObservation = nil
			if len(prefix.Calls) > 0 {
				s.RerankPartial = prefix
				partialRows++
			}
			report.Scores[i] = s
			reasons[reason]++
			incomplete++
			counts["unscored"]++
			if reason == "initial_recall_failed" || reason == "call_failed" {
				failed++
				counts["failed"]++
			}
		}
		t, timingGap, e := r.trialLogs.joinRerankTiming(*o, r.trialLogs.calls, true)
		if e != nil {
			return e
		}
		timingGap = timingGap || t.Validate(s) != nil || s.TrialOutcome.ReaderTimedOut != (t.Timeouts > 0)
		if !timingGap {
			s.Timing = &t
		}
		if in.Call.Error != "" {
			gap("initial_recall_failed")
			continue
		}
		m := &h.RerankMeasurement{Version: 1, Complete: true}
		var member *h.SourceMembership
		reason := ""
		for j, call := range host.Calls {
			if j >= len(t.Calls) {
				reason = "timing_unavailable"
				break
			}
			c := r.rerank.cells[call.CorrelationID]
			if call.Tool != "recall_memory" {
				if c != nil {
					reason = "replay_conflict"
					break
				}
				continue
			}
			req := r.requests[call.CorrelationID]
			owned := c != nil && req != nil && c.route != nil && r.scope(c.route.CallScope) &&
				c.route.CorrelationID == call.CorrelationID && call.Result["recall_id"] == c.route.RecallID
			switch {
			case call.Error != "" || !t.Calls[j].Successful:
				reason = "call_failed"
			case !t.Calls[j].ValidRerankRecall(s, j):
				reason = "timing_unavailable"
			case c == nil || req == nil || c.route == nil || c.lookups[0].Version == 0:
				reason = "projection_unavailable"
			case c.unavailable:
				reason = "physical_capture_unavailable"
			case !owned || r.correlations[req.Recall] != call.CorrelationID || c.route.RecallID != req.Recall:
				reason = "replay_conflict"
			}
			if c != nil {
				for _, x := range c.orders {
					if x.Status == w.OrderFailed {
						reason = "authorization_changed"
					}
				}
			}
			recordPrefix := func() {
				if owned && t.Calls[j].ValidRerankRecall(s, j) {
					v := r.prefixRerankCall(q, call, c, req, j, t.Calls[j])
					if len(v.Lookups) != 0 {
						prefix.Calls = append(prefix.Calls, h.RerankPartialCall{RerankCall: v, Timing: t.Calls[j]})
					}
				}
			}
			if reason != "" {
				recordPrefix()
				break
			}
			v, union, verified, initial, optional, e := r.measureRerankCall(q, call, c, cloneRerankRequest(req), j, t.Calls[j])
			if e != nil {
				reason = "replay_conflict"
				if errors.Is(e, errRerankProjectionUnavailable) {
					reason = "projection_unavailable"
				}
				recordPrefix()
				break
			}
			if j == 0 {
				m.InitialSearchUS = initial
				m.OptionalFallbackOnly = optional
				m.FinalUnion = "lower_bound"
				if verified {
					m.FinalUnion = "verified"
				}
				hits := make([]h.ReplayHit, 0, len(in.Call.Result.Results))
				for _, item := range in.Call.Result.Results {
					if len(item.Equivalents) != 0 {
						reason = "replay_conflict"
						break
					}
					hits = append(hits, h.ReplayHit{ID: item.ID, Context: item.Context})
				}
				if reason == "" {
					member, e = r.seed.MeasureSources(q, s, union, hits)
					if e != nil {
						reason = "replay_conflict"
					}
				}
				if reason != "" {
					recordPrefix()
					break
				}
			}
			m.Calls = append(m.Calls, v)
			prefix.Calls = append(prefix.Calls, h.RerankPartialCall{RerankCall: v, Timing: t.Calls[j]})
		}
		if timingGap {
			reason = "timing_unavailable"
		}
		if reason == "" && member == nil {
			reason = "replay_conflict"
		}
		if reason != "" {
			gap(reason)
			continue
		}
		s.Rerank, s.Membership, s.TrialObservation = m, member, nil
		report.Scores[i] = s
		for _, c := range m.Calls {
			for _, v := range c.Lookups {
				counts["scored"] += v.Scored
				counts["degraded"] += v.Degraded
				counts["skipped"] += v.Skipped
			}
		}
	}
	if len(r.trialLogs.calls) != 0 {
		return errDecisionProof
	}
	if e := emit(w.SummaryEvent, map[string]any{"version": 1, "dataset": id.Dataset, "policy": id.ReaderPolicy, "strategy": id.Strategy, "questions": n, "unavailable_questions": incomplete, "failed_questions": failed, "partial_proof_questions": partialRows, "unavailable_reasons": reasons, "dispositions": counts}); e != nil {
		return e
	}
	if incomplete > 0 {
		return errors.New("unavailable_rerank_proof_for_committed_questions")
	}
	return nil
}
