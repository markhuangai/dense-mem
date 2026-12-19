package evalharness

import (
	"encoding/json"
	"errors"
	"math"
	"math/bits"
	"reflect"
	"slices"
	"strconv"
)

// Only numeric, boolean and closed vocabulary data is allowed outside the owned console.
type RerankMeasurement struct {
	Version              int          `json:"version"`
	FinalUnion           string       `json:"final_union"`
	Complete             bool         `json:"complete"`
	InitialSearchUS      *int64       `json:"initial_search_us"`
	OptionalFallbackOnly bool         `json:"optional_fallback_only"`
	Calls                []RerankCall `json:"calls"`
}
type RerankCall struct {
	Call                   int            `json:"call"`
	Stop                   string         `json:"stop"`
	TargetDecisionFallback bool           `json:"target_decision_fallback"`
	Rounds                 int            `json:"rounds"`
	AttemptedLookups       int            `json:"attempted_lookups"`
	Lookups                []RerankLookup `json:"lookups"`
	Reranking              DecisionWork   `json:"reranking"`
	Assessment             DecisionWork   `json:"assessment"`
	AbandonedReranking     DecisionWork   `json:"abandoned_reranking"`
}
type DecisionWork struct {
	ValidatedTasks    int   `json:"validated_tasks"`
	InterruptedTasks  int   `json:"interrupted_tasks"`
	Tasks             int   `json:"tasks"`
	Batches           int   `json:"batches"`
	Requests          int   `json:"requests"`
	Retries           int   `json:"retries"`
	NotDispatched     int   `json:"not_dispatched"`
	Validated         int   `json:"validated"`
	Failed            int   `json:"failed"`
	Timeouts          int   `json:"timeouts"`
	ModelReported     int   `json:"model_reported"`
	ModelConfigured   int   `json:"model_configured"`
	ModelOther        int   `json:"model_other"`
	InputReports      int   `json:"input_reports"`
	OutputReports     int   `json:"output_reports"`
	CachedReports     int   `json:"cached_reports"`
	CacheWriteReports int   `json:"cache_write_reports"`
	InputTokens       int64 `json:"input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	CachedTokens      int64 `json:"cached_tokens"`
	CacheWriteTokens  int64 `json:"cache_write_tokens"`
}
type RerankLookup struct {
	Lookup          int            `json:"lookup"`
	Reasons         map[string]int `json:"reasons"`
	Scored          int            `json:"scored"`
	Degraded        int            `json:"degraded"`
	Skipped         int            `json:"skipped"`
	Failed          int            `json:"failed"`
	Reranking       DecisionWork   `json:"reranking"`
	Unscored        int            `json:"unscored"`
	Channels        []uint32       `json:"channels"`
	Hydrated        []uint32       `json:"hydrated"`
	Grouping        string         `json:"grouping"`
	BeforeGrouping  []uint32       `json:"before_grouping"`
	AfterGrouping   []uint32       `json:"after_grouping"`
	AfterRefinement []uint32       `json:"after_refinement"`
	Preselection    []uint32       `json:"preselection"`
	Shortlist       []uint32       `json:"shortlist"`
	Before          RerankOrder    `json:"before"`
	After           RerankOrder    `json:"after"`
}
type RerankOrder struct {
	Recall       [3]float64        `json:"recall"`
	TextCoverage float64           `json:"text_coverage"`
	Membership   *SourceMembership `json:"membership"`
}

// A lower bound is separate from the complete measurement. It retains only
// independently checked lookup/work prefixes; unknown work is never zero.
type RerankPartialMeasurement struct {
	Version int                 `json:"version"`
	Scope   string              `json:"scope"`
	Calls   []RerankPartialCall `json:"calls"`
}

type RerankPartialCall struct {
	RerankCall
	Timing CallTiming `json:"timing"`
}

// Add accumulates already-attributed work; checkpoint validation independently
// checks the aggregate against its constituent completed lookups.
func (w *DecisionWork) Add(v DecisionWork) {
	w.Tasks += v.Tasks
	w.ValidatedTasks += v.ValidatedTasks
	w.InterruptedTasks += v.InterruptedTasks
	w.Batches += v.Batches
	w.Requests += v.Requests
	w.Retries += v.Retries
	w.NotDispatched += v.NotDispatched
	w.Validated += v.Validated
	w.Failed += v.Failed
	w.Timeouts += v.Timeouts
	w.ModelReported += v.ModelReported
	w.ModelConfigured += v.ModelConfigured
	w.ModelOther += v.ModelOther
	w.InputReports += v.InputReports
	w.OutputReports += v.OutputReports
	w.CachedReports += v.CachedReports
	w.CacheWriteReports += v.CacheWriteReports
	w.InputTokens += v.InputTokens
	w.OutputTokens += v.OutputTokens
	w.CachedTokens += v.CachedTokens
	w.CacheWriteTokens += v.CacheWriteTokens
}

func (w DecisionWork) prepack() int {
	return w.Requests + w.NotDispatched - w.Batches - w.Retries
}

func (w DecisionWork) valid() bool {
	if w.Tasks == 0 {
		return w == (DecisionWork{})
	}
	for _, n := range []int{w.Tasks, w.ValidatedTasks, w.InterruptedTasks, w.Batches, w.Requests, w.Retries, w.NotDispatched, w.Validated, w.Failed, w.Timeouts, w.ModelReported, w.ModelConfigured, w.ModelOther, w.InputReports, w.OutputReports, w.CachedReports, w.CacheWriteReports} {
		if n < 0 || n > 4096 {
			return false
		}
	}
	prepack := w.prepack()
	if prepack < 0 || prepack > min(w.NotDispatched, w.Tasks-w.ValidatedTasks-w.InterruptedTasks) ||
		w.Tasks > w.Batches+prepack || w.Retries > w.Batches || w.Validated > w.Requests ||
		w.ValidatedTasks+w.InterruptedTasks > min(w.Tasks, w.Validated) || w.Tasks-w.ValidatedTasks-w.InterruptedTasks > w.Failed ||
		w.Requests+w.NotDispatched != w.Validated+w.Failed || w.Timeouts > w.Failed ||
		w.Tasks == w.InterruptedTasks && w.Failed != 0 || w.ModelReported > w.Requests || w.ModelReported != w.ModelConfigured+w.ModelOther {
		return false
	}
	ns := []int{w.InputReports, w.OutputReports, w.CachedReports, w.CacheWriteReports}
	ts := []int64{w.InputTokens, w.OutputTokens, w.CachedTokens, w.CacheWriteTokens}
	for i, n := range ns {
		if n > w.Requests || ts[i] < 0 || ts[i] > int64(n)*(1<<31) {
			return false
		}
	}
	return true
}

// ValidRerankRecall checks the complete bounded monotonic partition for an
// individual authenticated SDK call even when another call's timing is absent.
func (t CallTiming) ValidRerankRecall(score CaseScore, index int) bool {
	if t.Tool != "recall_memory" || !t.Successful || t.ClientUS < 0 || t.ClientUS > 21600000000 {
		return false
	}
	elapsed := float64(t.ClientUS) / 1000
	if index == 0 {
		elapsed = score.InitialMS
	}
	one := TrialTiming{Version: 2, Calls: []CallTiming{t}}
	return one.Validate(CaseScore{MemoryCalls: 1, InitialMS: elapsed}) == nil
}

func discreteRerankRecall(recall [3]float64, gold int) bool {
	n := float64(gold)
	if gold <= 0 {
		return false
	}
	// Each newly available rank can add at most one canonical source.
	var previousHits float64
	var previousCutoff int
	for i, cutoff := range [3]int{1, 5, 10} {
		x := recall[i]
		hits := math.Round(x * n)
		if !(0 <= x && x <= 1) || hits/n != x || hits < previousHits || hits-previousHits > float64(cutoff-previousCutoff) {
			return false
		}
		previousHits, previousCutoff = hits, cutoff
	}
	return true
}

func validRerankLookup(l RerankLookup, index int, basis *SourceMembership) bool {
	if basis == nil || l.Lookup != index || l.Scored < 0 || l.Scored > 2 || l.Degraded < 0 || l.Degraded > 2 || l.Skipped < 0 || l.Skipped > 2 ||
		l.Failed != 0 || l.Unscored != 0 || l.Scored+l.Degraded+l.Skipped < 1 || l.Scored+l.Degraded+l.Skipped > 2 ||
		!l.Reranking.valid() || l.Reranking.Tasks != l.Scored+l.Degraded || l.Reranking.ValidatedTasks != l.Scored {
		return false
	}
	for k, n := range l.Reasons {
		if n < 1 || n > 2 || k != "complete_valid_score_distribution" && k != "optional_provider_failure" && k != "empty_shortlist" && k != "projection_unhealthy" {
			return false
		}
	}
	if l.Reasons["complete_valid_score_distribution"] != l.Scored || l.Reasons["optional_provider_failure"] != l.Degraded ||
		l.Reasons["empty_shortlist"]+l.Reasons["projection_unhealthy"] != l.Skipped || index == 0 && l.Reasons["projection_unhealthy"] != 0 ||
		l.Scored == 0 && !reflect.DeepEqual(l.Before, l.After) {
		return false
	}
	for _, order := range []RerankOrder{l.Before, l.After} {
		x, m := order.Recall, order.Membership
		if m == nil || !discreteRerankRecall(x, m.GoldCount) ||
			!(0 <= order.TextCoverage && order.TextCoverage <= 1) || m.OrdinalHash != basis.OrdinalHash || m.GoldCount != basis.GoldCount ||
			m.validate(CaseScore{Recall10: x[2], AllSupport: x[2] == 1}, nil) != nil || !slices.Equal(m.CandidateUnion, l.Channels) {
			return false
		}
	}
	if l.Grouping != "disabled" || !slices.Equal(l.BeforeGrouping, l.AfterGrouping) || !slices.Equal(l.AfterRefinement, l.Shortlist) {
		return false
	}
	for _, stage := range [][]uint32{l.Hydrated, l.BeforeGrouping, l.AfterGrouping, l.AfterRefinement, l.Preselection, l.Shortlist} {
		if len(stage) != len(l.Channels) {
			return false
		}
	}
	beforeGrouping, refined := 0, 0
	for k, mask := range l.Channels {
		beforeGrouping += bits.OnesCount32(l.BeforeGrouping[k])
		refined += bits.OnesCount32(l.AfterRefinement[k])
		if l.Hydrated[k]&^mask != 0 || l.BeforeGrouping[k]&^l.Hydrated[k] != 0 || l.AfterGrouping[k]&^l.Hydrated[k] != 0 ||
			l.Preselection[k]&^l.Hydrated[k] != 0 || l.AfterRefinement[k]&^l.Preselection[k] != 0 ||
			l.Before.Membership.Returned[k]&^l.Shortlist[k] != 0 || l.After.Membership.Returned[k]&^l.Shortlist[k] != 0 {
			return false
		}
	}
	bound := 50 * (l.Scored + l.Degraded + l.Skipped)
	return beforeGrouping <= bound && refined <= bound
}

func validRerankCall(c RerankCall, t CallTiming, s CaseScore, strategy string, basis *SourceMembership, prefix bool) bool {
	if !t.ValidRerankRecall(s, c.Call) || !c.Assessment.valid() || !c.Reranking.valid() || !c.AbandonedReranking.valid() ||
		c.Assessment.Requests+c.Reranking.Requests+c.AbandonedReranking.Requests > t.ProviderAttempts ||
		!prefix && (t.Rerank > 0 && c.Reranking.Requests+c.AbandonedReranking.Requests == 0 || t.Assessment > 0 && c.Assessment.Requests == 0) ||
		c.Rounds < 0 || c.Rounds > 2 || c.AttemptedLookups < 0 || c.AttemptedLookups > c.Rounds ||
		len(c.Lookups) < 1 || len(c.Lookups) > 1+c.AttemptedLookups || 1+c.AttemptedLookups-len(c.Lookups) > 1 {
		return false
	}
	var expected DecisionWork
	for j, l := range c.Lookups {
		if !validRerankLookup(l, j, basis) || j > 0 && l.Scored+l.Degraded+l.Skipped != 1 {
			return false
		}
		expected.Add(l.Reranking)
	}
	if expected != c.Reranking {
		return false
	}
	if strategy == "ordinary" {
		return !prefix && !c.TargetDecisionFallback && c.Stop == "off" && c.Rounds == 0 && c.Assessment == (DecisionWork{}) && c.AbandonedReranking == (DecisionWork{})
	}
	completed := len(c.Lookups) - 1
	a := c.Assessment
	if a.Tasks != c.Rounds || a.Batches+a.prepack() != a.Tasks || (a.Validated < a.ValidatedTasks+a.InterruptedTasks || a.Validated > a.Tasks-a.prepack()) || a.ValidatedTasks < c.AttemptedLookups ||
		c.Rounds-c.AttemptedLookups > 1 || c.AbandonedReranking.Tasks > 1 {
		return false
	}
	if prefix {
		return !c.TargetDecisionFallback && c.Stop == "prefix_only" && c.Rounds == completed && c.AttemptedLookups == completed && a.ValidatedTasks == completed && c.AbandonedReranking == (DecisionWork{})
	}
	if c.TargetDecisionFallback {
		last := c.Lookups[completed]
		if c.Stop != "search_degraded" || completed < 1 || c.AttemptedLookups != completed || c.Rounds != completed ||
			last.Degraded != 1 || last.Reasons["optional_provider_failure"] != 1 || last.Reasons["projection_unhealthy"] != 0 ||
			c.AbandonedReranking != (DecisionWork{}) {
			return false
		}
	}
	if !ValidHopStop(c.Stop) {
		return false
	}
	if c.AttemptedLookups > completed {
		return c.Rounds == c.AttemptedLookups && a.ValidatedTasks == c.Rounds &&
			(c.Stop == "deadline" || c.Stop == "stale_evidence" || c.Stop == "search_degraded")
	}
	if c.AbandonedReranking != (DecisionWork{}) {
		return false
	}
	extraAssessment := c.Rounds > c.AttemptedLookups
	switch c.Stop {
	case "limit_one", "empty", "topic_only", "initial_degraded":
		return c.Rounds == 0
	case "no_progress":
		return completed > 0 && !extraAssessment
	case "repeat_query", "exclusion_limit", "query_limit":
		return !extraAssessment && completed < 2
	case "exhausted":
		return completed == 2 && !extraAssessment
	case "sufficient":
		return extraAssessment && a.ValidatedTasks == c.Rounds
	case "no_clue":
		return completed < 2 && a.ValidatedTasks == c.Rounds
	case "assessment_unavailable":
		return extraAssessment && a.ValidatedTasks == c.Rounds-1
	case "deadline", "search_degraded":
		return true // before admission, during the final assessment, or after a successful verdict
	case "stale_evidence":
		return extraAssessment
	default:
		return false
	}
}

func validateRerankPartial(s CaseScore, q *Question, strategy string) error {
	p := s.RerankPartial
	bad := errors.New("invalid partial rerank proof")
	if p == nil {
		return nil
	}
	if p.Version != 1 || p.Scope != "certified_lower_bound" || s.RerankUnavailable == "" || s.Rerank != nil || s.Membership != nil ||
		s.TrialOutcome == nil || s.TrialOutcome.Failure == "initial_recall" || len(p.Calls) == 0 || len(p.Calls) > s.MemoryCalls || p.Calls[0].Call != 0 || len(p.Calls[0].Lookups) == 0 {
		return bad
	}
	basis := p.Calls[0].Lookups[0].Before.Membership
	if basis == nil {
		return bad
	}
	if q != nil {
		ordinals, hash, err := ordinalKey(*q)
		if err != nil || q.ID != s.QuestionID || basis.OrdinalHash != hash || basis.GoldCount != len(ordinals) {
			return bad
		}
	}
	prior := -1
	for i, c := range p.Calls {
		prefix := c.Stop == "prefix_only"
		if c.Call <= prior || c.Call >= s.MemoryCalls || prefix && i != len(p.Calls)-1 ||
			!validRerankCall(c.RerankCall, c.Timing, s, strategy, basis, prefix) {
			return bad
		}
		if s.Timing != nil {
			for j := prior + 1; j < c.Call; j++ {
				if s.Timing.Calls[j].Tool == "recall_memory" {
					return bad
				}
			}
			if c.Timing != s.Timing.Calls[c.Call] {
				return bad
			}
		}
		prior = c.Call
	}
	return nil
}

func validateRerankScore(s CaseScore, strategy string) error {
	return validateRerankScoreForQuestion(s, strategy, nil)
}

func validateRerankScoreForQuestion(s CaseScore, strategy string, q *Question) error {
	bad := errors.New("invalid rerank measurements")
	o := s.TrialOutcome
	if o == nil || s.MemoryCalls < 1 || s.MemoryCalls > 8 || s.WeightReplay != nil || s.Hop != nil || strategy != "decision_hop" && strategy != "ordinary" || strategy == "decision_hop" && (s.Policy != "single" || s.MemoryCalls != 1) || strategy == "ordinary" && s.Policy != "multi_turn" {
		return bad
	}
	base := s
	base.Policy = "multi_turn"
	base.Rerank, base.RerankPartial = nil, nil
	base.Membership, base.Timing = nil, nil
	if validateHopScore(base, "ordinary") != nil {
		return bad
	}
	if s.Timing != nil && (s.Timing.Version != 2 || s.Timing.Validate(s) != nil || o.ReaderTimedOut != (s.Timing.Timeouts > 0) || o.Failure == "initial_recall" && s.Timing.Calls[0].Successful) {
		return bad
	}
	switch s.RerankUnavailable {
	case "":
	case "initial_recall_failed", "call_failed", "timing_unavailable", "projection_unavailable", "authorization_changed", "physical_capture_unavailable", "replay_conflict":
		if s.Rerank != nil {
			return bad
		}
	default:
		return bad
	}
	if err := validateRerankPartial(s, q, strategy); err != nil {
		return err
	}
	m := s.Rerank
	if m == nil {
		if s.Membership != nil {
			return bad
		}
		return nil
	}
	if s.Membership == nil || s.Membership.validate(s, q) != nil ||
		!discreteRerankRecall([3]float64{s.Recall1, s.Recall5, s.Recall10}, s.Membership.GoldCount) || m.FinalUnion != "verified" && m.FinalUnion != "lower_bound" ||
		m.FinalUnion == "lower_bound" && !slices.Equal(s.Membership.CandidateUnion, s.Membership.Returned) ||
		!m.Complete || m.Version != 1 || s.Timing == nil || len(m.Calls) == 0 || len(m.Calls) > len(s.Timing.Calls) ||
		m.OptionalFallbackOnly && !s.Degraded || m.InitialSearchUS == nil || *m.InitialSearchUS < 0 || *m.InitialSearchUS > s.Timing.Calls[0].ServerUS {
		return bad
	}
	calls := 0
	for i, t := range s.Timing.Calls {
		if t.Tool != "recall_memory" {
			continue
		}
		if calls >= len(m.Calls) || m.Calls[calls].Call != i || !validRerankCall(m.Calls[calls], t, s, strategy, s.Membership, false) {
			return bad
		}
		calls++
	}
	if calls != len(m.Calls) {
		return bad
	}
	if strategy == "decision_hop" {
		first := m.Calls[0]
		initialFallback := first.Lookups[0].Degraded > 0
		if first.Stop == "initial_degraded" && (!initialFallback || !m.OptionalFallbackOnly) {
			return bad
		}
		switch first.Stop {
		case "initial_degraded", "assessment_unavailable", "deadline", "search_degraded":
			if !s.Degraded || m.OptionalFallbackOnly && first.Stop == "search_degraded" && !first.TargetDecisionFallback {
				return bad
			}
		default:
			if m.OptionalFallbackOnly {
				return bad
			}
		}
		if m.FinalUnion == "verified" {
			for i, word := range s.Membership.CandidateUnion {
				var admitted uint32
				for _, l := range first.Lookups {
					admitted |= l.Hydrated[i]
				}
				if word&^admitted != 0 {
					return bad
				}
			}
		}
	}
	if strategy == "ordinary" {
		actual := m.Calls[0].Lookups[0]
		if m.FinalUnion != "verified" || actual.After.Recall != [3]float64{s.Recall1, s.Recall5, s.Recall10} ||
			actual.After.TextCoverage != s.InitialTextCoverage || !reflect.DeepEqual(actual.After.Membership, s.Membership) ||
			m.OptionalFallbackOnly && actual.Degraded == 0 {
			return bad
		}
	}
	return nil
}

// Queries stay in private memory; observations store digest-only context.
func rerankObservation(q string, host HostResult) *Observation {
	o := timingObservation(q, host)
	for i, c := range host.Calls {
		if c.Tool != "recall_memory" {
			continue
		}
		z := &o.Hosts[0].Calls[i]
		z.Arguments = map[string]any{}
		for _, k := range []string{"query", "limit", "known_evidence_ids", "topic_ids", "valid_at", "known_at"} {
			z.Arguments[k] = c.Arguments[k]
		}
		var result []map[string]any
		if rows, ok := c.Result["results"].([]any); ok && len(rows) <= 50 {
			result = make([]map[string]any, 0, len(rows))
			for i, raw := range rows {
				v, _ := raw.(map[string]any)
				eq, ok := v["equivalent_evidence_ids"].([]any)
				if raw, p := v["equivalent_evidence_ids"]; p && raw == nil {
					ok = true
				}
				trunc, tok := v["context_truncated"].(bool)
				if _, p := v["context_truncated"]; !p {
					tok = true
				}
				ec, eok := v["equivalents_truncated"].(bool)
				context, cok := v["context"].(string)
				// Public Recall Evidence is ordered; its rows do not declare ranks.
				rank, rankOK := i+1, true
				if explicit, present := v["rank"]; present {
					encoded, err := json.Marshal(explicit)
					rankOK = err == nil && intValue(explicit) == rank && string(encoded) == strconv.Itoa(rank)
				}
				result = append(result, map[string]any{"id": v["evidence_id"], "sha256": bytesHash([]byte(context)), "space_kind": v["space_kind"], "rank": rank, "exact": cok && rankOK && tok && !trunc && eok && !ec && ok && len(eq) == 0})
			}
		}
		z.Result = map[string]any{"recall_id": c.Result["recall_id"], "results": result, "degradations": c.Result["degradations"], "search_states": c.Result["search_states"]}
	}
	if len(o.Hosts) > 0 && len(o.Hosts[0].Calls) > 0 {
		o.Initial = o.Hosts[0].Calls[0]
	}
	return o
}
