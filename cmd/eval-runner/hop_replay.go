package main

import (
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	h "github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	"github.com/markhuangai/dense-mem/internal/recall"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
)

const (
	maxHopLookups             = 2
	hopPreAssessmentStopPhase = "pre_assessment_stop"
)

type hopItem struct {
	Space     string `json:"space_id"`
	ID        string `json:"evidence_id"`
	Hash      string `json:"sha256"`
	Rank      int    `json:"rank"`
	Truncated bool   `json:"truncated"`
}

type hopProjectionStop struct {
	Phase          string `json:"phase"`
	Round          *int   `json:"round"`
	Lookup         *int   `json:"lookup"`
	SearchState    string `json:"search_state"`
	SearchDegraded *bool  `json:"search_degraded"`
}

type hopRank struct {
	Version        int                `json:"version"`
	Operation      string             `json:"operation_id"`
	Recall         string             `json:"recall_id"`
	Phase          string             `json:"phase"`
	Round          *int               `json:"round"`
	Lookup         *int               `json:"lookup"`
	Attempted      *int               `json:"attempted_lookups"`
	InitialUS      *int64             `json:"initial_us"`
	SearchState    string             `json:"search_state"`
	SearchDegraded *bool              `json:"search_degraded"`
	ProjectionStop *hopProjectionStop `json:"projection_stop,omitempty"`
	Items          []hopItem          `json:"items"`
	Reason         string             `json:"reason"`
	UnionVerified  *bool              `json:"candidate_union_verified"`
	Candidates     []string           `json:"candidate_ids"`
	Limit          int                `json:"limit"`
	Spaces         []hopRankSpace     `json:"spaces"`
}

type hopSearch struct {
	Round   *int `json:"round"`
	Lookup  *int `json:"lookup"`
	Request struct {
		Query      string          `json:"query"`
		Limit      int             `json:"limit"`
		TopicLimit *int            `json:"topic_limit"`
		Known      []string        `json:"known_evidence_ids"`
		Topics     []string        `json:"topic_ids"`
		Metadata   json.RawMessage `json:"metadata_filter"`
		ValidAt    *string         `json:"valid_at"`
		KnownAt    *string         `json:"known_at"`
	} `json:"request"`
	Before         []string `json:"before"`
	After          []string `json:"after"`
	Recovered      []string `json:"recovered"`
	Displaced      []string `json:"displaced"`
	Remaining      *int     `json:"remaining_lookups"`
	FilterHash     string   `json:"filter_sha256"`
	Generation     int64    `json:"space_generation"`
	TargetState    string   `json:"target_search_state"`
	TargetDegraded *bool    `json:"target_degraded"`
}

type hopSearchReceipt struct {
	hopSearch
	Clue hopClue `json:"clue"`
}

type hopStop struct {
	Reason    string `json:"reason"`
	Rounds    *int   `json:"rounds"`
	Lookups   *int   `json:"lookups"`
	Attempted *int   `json:"attempted_lookups"`
	Recall    string `json:"recall_id"`
}

type hopLookupTerminal struct {
	Version     int    `json:"version"`
	Space       string `json:"space_id"`
	Completed   *bool  `json:"completed"`
	Disposition string `json:"disposition"`
	QueryHash   string `json:"query_sha256"`
	KnownHash   string `json:"known_evidence_sha256"`
	FilterHash  string `json:"filter_sha256"`
}

type hopBranchSummary struct {
	rankingSummary
	weight                              float64
	reason                              string
	text, vector, limit, candidateLimit int
}

type hopBranch struct {
	rerankSpace           string
	rerankStages          *recall.RerankRankingStages
	rerankOrganizationRun bool
	summary               hopBranchSummary
	expected              map[string]int64
	query                 string
	known                 []string
	hydrated              map[string]string
	refinement            recall.HopReplayRefinement
	selected              []string
	degraded              bool
	decisionFallback      bool // independently replayed typed order; always false in legacy trials
	searchState           string
}

type hopRound struct {
	branches  map[string]hopBranch
	summaries map[string]hopBranchSummary
	rank      *hopRank
	search    *hopSearchReceipt
	terminal  *hopLookupTerminal
}

type hopRequest struct {
	id, recall        string
	steps             [maxHopLookups + 1]hopRound
	stop              *hopStop
	final             *hopRank
	preAssessmentStop *hopRank
	attempts          map[string]*hopAttemptCapture
	assessments       [maxHopLookups]*hopRank
}

func (r *retrievalReplay) observeHop(req *replayRequest, x replayLogIdentity, event string, line, body []byte) error {
	bad := errors.New("invalid_hop_diagnostic_identity")
	if timingCorrelation(x.Correlation) == "" || x.Recall == "" || len(x.Recall) > 128 {
		return bad
	}
	p := req.Hop
	if p == nil {
		p = &hopRequest{id: x.Operation, recall: x.Recall}
		req.Hop = p
	}
	if p.recall != x.Recall || p.id != x.Operation || len(x.Operation) > 128 {
		return bad
	}
	if r.manifest.Strategy == "ordinary" {
		if event != "recall_hop_finished" || p.stop != nil {
			return bad
		}
		var stop hopStop
		if json.Unmarshal(line, &stop) != nil || stop.Reason != "off" || stop.Rounds == nil || stop.Lookups == nil || stop.Attempted == nil || *stop.Rounds != 0 || *stop.Lookups != 0 || *stop.Attempted != 0 {
			return errors.New("ordinary_recall_did_not_attest_hops_off")
		}
		p.stop = &stop
		return nil
	}
	if r.manifest.Strategy != "generation_hop" && !(r.rerank != nil && r.manifest.Strategy == "decision_hop") || x.Operation == "" {
		return bad
	}
	if prev, exists := r.hopOperations[x.Operation]; exists && prev != x.Correlation {
		return bad
	}
	r.hopOperations[x.Operation] = x.Correlation
	if event == "recall_hop_finished" {
		var stop hopStop
		if p.stop != nil || json.Unmarshal(line, &stop) != nil || !h.ValidHopStop(stop.Reason) || stop.Rounds == nil || stop.Lookups == nil || stop.Attempted == nil ||
			*stop.Rounds < 0 || *stop.Rounds > maxHopLookups || *stop.Lookups < 0 || *stop.Attempted < *stop.Lookups ||
			*stop.Attempted > *stop.Rounds || *stop.Attempted-*stop.Lookups > 1 {
			return errors.New("invalid_hop_terminal_receipt")
		}
		p.stop = &stop
		return nil
	}
	if x.Round == nil || x.Lookup == nil || *x.Round < 0 || *x.Round > maxHopLookups || *x.Lookup < 0 || *x.Lookup > *x.Round {
		return bad
	}
	step := &p.steps[*x.Lookup]
	switch event {
	case "recall_hop_lookup_terminal":
		var terminal hopLookupTerminal
		if *x.Lookup < 1 || *x.Round != *x.Lookup || step.terminal != nil || json.Unmarshal(line, &terminal) != nil ||
			terminal.Version != 1 || terminal.Space == "" || terminal.Space != x.Space || terminal.Completed == nil ||
			len(terminal.QueryHash) != 64 || len(terminal.KnownHash) != 64 || len(terminal.FilterHash) != 64 {
			return errors.New("invalid_hop_lookup_terminal")
		}
		step.terminal = &terminal
	case "recall_ranking", "recall_ranked_candidates":
		if x.Space == "" || x.Capture == "" || *x.Round != *x.Lookup {
			return bad
		}
		if event == "recall_ranking" {
			if step.summaries[x.Space].Capture != "" || len(step.summaries) >= 2 {
				return errors.New("duplicate_or_missing_hop_ranking_summary")
			}
			summary, err := readHopBranchSummary(x, line)
			if err != nil {
				return err
			}
			if step.summaries == nil {
				step.summaries = map[string]hopBranchSummary{}
			}
			step.summaries[x.Space] = summary
			return nil
		}
		if step.branches[x.Space].summary.Capture != "" || len(step.branches) >= 2 || r.captures[x.Capture] {
			return errors.New("duplicate_hop_candidate_packet")
		}
		branch, err := readHopBranch(x, body)
		if err != nil {
			return err
		}
		if step.branches == nil {
			step.branches = map[string]hopBranch{}
		}
		step.branches[x.Space] = branch
		r.captures[x.Capture] = true
	case "recall_hop_ranking":
		if x.Capture == "" || r.captures[x.Capture] {
			return errors.New("duplicate_hop_rank_packet")
		}
		var rank hopRank
		if len(body) > maxReplayPacket || jsonstrict.RejectDuplicateFields(body) != nil || json.Unmarshal(body, &rank) != nil ||
			rank.Version != 1 || rank.Operation != x.Operation || rank.Recall != x.Recall || rank.Round == nil || *rank.Round != *x.Round ||
			rank.Lookup == nil || *rank.Lookup != *x.Lookup || rank.Attempted == nil || *rank.Attempted < *rank.Lookup ||
			*rank.Attempted > *rank.Round || *rank.Attempted-*rank.Lookup > 1 || rank.InitialUS == nil || *rank.InitialUS < 0 || rank.Items == nil || len(rank.Items) > 10 ||
			!knownHopSearchState(rank.SearchState) || rank.SearchDegraded == nil || rank.Limit != 10 || rank.Phase != "final" && rank.Phase != hopPreAssessmentStopPhase && rank.Reason != "" || rank.Spaces == nil || len(rank.Spaces) > 2 || rank.UnionVerified == nil || rank.Candidates == nil ||
			len(rank.Candidates) > 2*(maxHopLookups+2)*rc.MaxRecallCandidateCount || !*rank.UnionVerified && len(rank.Candidates) != 0 {
			return errors.New("invalid_hop_rank_packet")
		}
		if w := rank.ProjectionStop; w != nil && (rank.Phase != "final" || rank.Reason != "search_degraded" ||
			w.Round == nil || *w.Round != *rank.Round || w.Lookup == nil || *w.Lookup != *rank.Lookup ||
			w.SearchDegraded == nil || !knownHopSearchState(w.SearchState) ||
			!hopProjectionDegraded(w.SearchState) && !*w.SearchDegraded) {
			return errors.New("invalid_hop_projection_stop")
		}
		if rank.Phase == "final" {
			if p.final != nil || rank.UnionVerified == nil || *rank.UnionVerified && rank.Candidates == nil ||
				!*rank.UnionVerified && len(rank.Candidates) != 0 {
				return errors.New("missing_or_ambiguous_hop_final_union")
			}
			p.final = &rank
		} else if rank.Phase == hopPreAssessmentStopPhase {
			if p.preAssessmentStop != nil || !isHopPreAssessmentStop(rank.Reason) || *x.Round != *x.Lookup || *x.Lookup >= maxHopLookups || *rank.Attempted != *x.Lookup ||
				*rank.UnionVerified || hopProjectionDegraded(rank.SearchState) || *rank.SearchDegraded {
				return errors.New("invalid_hop_pre_assessment_basis")
			}
			p.preAssessmentStop = &rank
		} else if rank.Phase == "assessment" {
			if *x.Round < 1 || *x.Lookup != *x.Round-1 || *rank.Attempted != *rank.Lookup ||
				p.assessments[*x.Round-1] != nil || *rank.UnionVerified || hopProjectionDegraded(rank.SearchState) || *rank.SearchDegraded {
				return errors.New("missing_or_ambiguous_assessment_ranking")
			}
			p.assessments[*x.Round-1] = &rank
		} else {
			lookup := *x.Lookup
			if step.rank != nil || *x.Round != lookup || *rank.Attempted != lookup || (lookup == 0 && rank.Phase != "initial") || (lookup > 0 && rank.Phase != "lookup") {
				return errors.New("duplicate_or_unordered_hop_stage")
			}
			step.rank = &rank
		}
		r.captures[x.Capture] = true
	case "recall_hop_search":
		if x.Capture == "" || r.captures[x.Capture] || *x.Round != *x.Lookup || *x.Lookup < 1 || step.search != nil {
			return errors.New("duplicate_or_unordered_hop_search")
		}
		var found hopSearchReceipt
		if len(body) > maxReplayPacket || jsonstrict.RejectDuplicateFields(body) != nil || json.Unmarshal(body, &found) != nil ||
			found.Round == nil || *found.Round != *x.Round || found.Lookup == nil || *found.Lookup != *x.Lookup ||
			!knownHopSearchState(found.TargetState) || found.TargetDegraded == nil ||
			found.Clue.Space == "" || found.Clue.ID == "" || found.Clue.Text == "" || found.Clue.Option == "" || found.Clue.Start < 0 || found.Clue.End <= found.Clue.Start ||
			found.Remaining == nil || *found.Remaining != maxHopLookups-*x.Lookup || len(found.Before) > 10 || len(found.After) > 10 {
			return errors.New("invalid_hop_search_payload")
		}
		step.search = &found
		r.captures[x.Capture] = true
	default:
		return bad
	}
	return nil
}

func readHopBranchSummary(x replayLogIdentity, line []byte) (hopBranchSummary, error) {
	var vote struct {
		Weight         *float64 `json:"relaxed_weight"`
		Reason         string   `json:"weight_reason"`
		Text           *int     `json:"text_hit_count"`
		Vector         *int     `json:"vector_hit_count"`
		Limit          int      `json:"limit"`
		CandidateLimit int      `json:"candidate_limit"`
	}
	if json.Unmarshal(line, &vote) != nil || x.Strict == nil || *x.Strict < 0 ||
		x.Generation < 1 || x.Index == "" || x.IndexGeneration < 1 || vote.Weight == nil ||
		vote.Text == nil || vote.Vector == nil || *vote.Text < *x.Strict || *vote.Vector < 0 ||
		vote.Limit != 10 || vote.CandidateLimit <= 0 || vote.CandidateLimit > rc.MaxRecallCandidateCount ||
		*vote.Text > vote.CandidateLimit || *vote.Vector > vote.CandidateLimit {
		return hopBranchSummary{}, errors.New("invalid_hop_ranking_summary")
	}
	switch {
	case vote.Reason == "usable_vector" && *vote.Weight == recall.RelaxedTextWeight && *vote.Vector > 0:
	case vote.Reason == "no_usable_vector" && *vote.Weight == 1:
	default:
		// For an interrupted branch there may be a summary but no complete
		// body. Record only supported observations; they prove no candidates.
		return hopBranchSummary{}, errors.New("invalid_hop_summary_vote")
	}
	return hopBranchSummary{
		rankingSummary: rankingSummary{x.Capture, *x.Strict, x.Generation, x.Index, x.IndexGeneration},
		weight:         *vote.Weight, reason: vote.Reason, text: *vote.Text, vector: *vote.Vector,
		limit: vote.Limit, candidateLimit: vote.CandidateLimit,
	}, nil
}

func canonicalHopEvidenceID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && id == parsed.String()
}

func readHopBranch(x replayLogIdentity, data []byte) (hopBranch, error) {
	var p replayPacket
	var op struct {
		ID          string `json:"hop_operation"`
		Round       int    `json:"hop_round"`
		Lookup      int    `json:"hop_lookup"`
		SearchState string `json:"search_state"`
	}
	var fields map[string]json.RawMessage
	bad := errors.New("invalid_hop_candidate_packet")
	if len(data) > maxReplayPacket || jsonstrict.RejectDuplicateFields(data) != nil || json.Unmarshal(data, &p) != nil ||
		json.Unmarshal(data, &op) != nil || json.Unmarshal(data, &fields) != nil || op.ID != x.Operation ||
		op.Round != *x.Round || op.Lookup != *x.Lookup || !knownHopSearchState(op.SearchState) || p.Capture != x.Capture || p.Space != x.Space ||
		p.Strict < 0 || p.Strict > len(p.Text) || p.Generation < 1 || p.Expected[p.Space] != p.Generation ||
		p.IndexID == "" || p.IndexGeneration < 1 || p.Limit != 10 || p.CandidateLimit <= 0 || p.CandidateLimit > rc.MaxRecallCandidateCount ||
		p.Decision || p.DecisionOrder != nil || p.Filtered || p.SkipRefinement || p.LengthFirst ||
		p.ExpansionEnabled || p.OrganizationEnabled || p.ExpansionRun || p.OrganizationRun ||
		len(p.Groups)+len(p.Organization)+len(p.Expansion)+len(p.Suppressed) != 0 || !p.TextRun || !p.VectorRun && len(p.Vector) != 0 ||
		len(p.Known) > 200 || !uniqueStrings(p.Known) || !uniqueStrings(p.Pool) || !uniqueStrings(p.Omitted) ||
		len(p.Pool) > 2*rc.MaxRecallCandidateCount || p.Hydrated == nil || p.Order == nil || len(p.Order) != len(p.Pool) || !uniqueStrings(p.Order) ||
		p.Selected == nil || len(p.Selected) > p.Limit || !uniqueStrings(p.Selected) ||
		len(p.Selected) != len(p.Scores) || len(p.Expected) == 0 || len(p.Expected) > 2 ||
		p.Query == "" || p.Query != strings.TrimSpace(p.Query) || utf8.RuneCountInString(p.Query) > 512 {
		return hopBranch{}, bad
	}
	for _, key := range []string{"Strict", "TextRun", "VectorRun", "query", "known", "text", "vector", "relaxed_weight", "weight_reason", "Fused", "Pool", "Hydrated", "Omitted", "order", "selected", "Scores"} {
		if fields[key] == nil {
			return hopBranch{}, errors.New("missing_hop_candidate_field")
		}
	}
	// The protected body is the marshaled shipping plan for this exact query,
	// not merely an arbitrary plan accompanying a separately bound query.
	var planFields map[string]json.RawMessage
	if json.Unmarshal(fields["plan"], &planFields) != nil || len(planFields) != 4 ||
		planFields["Terms"] == nil || planFields["Phrases"] == nil || planFields["Pairs"] == nil || planFields["Required"] == nil ||
		!reflect.DeepEqual(p.Plan, recall.HopReplayTextPlan(p.Query)) {
		return hopBranch{}, errors.New("unbound_hop_text_plan")
	}
	for key := range fields {
		if key != "plan" && strings.EqualFold(key, "plan") || key != "query" && strings.EqualFold(key, "query") {
			return hopBranch{}, errors.New("unbound_hop_text_plan")
		}
	}
	for _, id := range p.Known {
		if !canonicalHopEvidenceID(id) {
			return hopBranch{}, errors.New("invalid_hop_known_id")
		}
	}
	// Query rows carry the PostgreSQL team's text ID. Bind it to the
	// protected request header, which finishTrial checks against the seed.
	if x.Team == "" {
		return hopBranch{}, errors.New("unbound_hop_hit_team")
	}
	// This certified PostgreSQL trial reads only Evidence channels. Never
	// turn a bare SourceID, wrong kind, or duplicate into an Evidence vote.
	for _, ch := range [2][]search.SearchHit{p.Text, p.Vector} {
		seen := make(map[string]bool, len(ch))
		for _, hit := range ch {
			if hit.SourceKind != "evidence" || !canonicalHopEvidenceID(hit.SourceID) || seen[hit.SourceID] {
				return hopBranch{}, errors.New("invalid_hop_evidence_channel")
			}
			if hit.TeamID != x.Team {
				return hopBranch{}, errors.New("unbound_hop_hit_team")
			}
			seen[hit.SourceID] = true
		}
	}
	if err := recall.VerifyHopReplayFusion(p); err != nil {
		return hopBranch{}, err
	}
	omitted := make(map[string]bool, len(p.Omitted))
	for _, id := range p.Omitted {
		omitted[id] = true
	}
	if len(p.Hydrated)+len(omitted) != len(p.Pool) {
		return hopBranch{}, bad
	}
	pool := make(map[string]bool, len(p.Pool))
	for _, id := range p.Pool {
		hash, present := p.Hydrated[id]
		if present == omitted[id] || present && len(hash) != 64 {
			return hopBranch{}, bad
		}
		pool[id] = true
	}
	// With grouping, exclusions-by-equivalence, expansion and Decisions
	// disabled, refinement only reorders the pool. The selector skips
	// unhydrated rows and takes the first limit of that exact permutation.
	selected := make([]string, 0, min(p.Limit, len(p.Hydrated)))
	for _, id := range p.Order {
		if !pool[id] {
			return hopBranch{}, bad
		}
		if len(selected) < p.Limit && p.Hydrated[id] != "" {
			selected = append(selected, id)
		}
	}
	if !slices.Equal(p.Selected, selected) {
		return hopBranch{}, bad
	}
	return hopBranch{
		summary: hopBranchSummary{
			rankingSummary: rankingSummary{x.Capture, p.Strict, p.Generation, p.IndexID, p.IndexGeneration},
			weight:         p.RelaxedWeight, reason: p.WeightReason, text: len(p.Text), vector: len(p.Vector),
			limit: p.Limit, candidateLimit: p.CandidateLimit,
		},
		expected: p.Expected, query: p.Query, known: p.Known, hydrated: p.Hydrated, refinement: p.HopReplayRefinement(),
		selected: p.Selected, degraded: p.Degraded || !p.VectorRun, searchState: op.SearchState,
	}, nil
}

func uniqueStrings(values []string) bool {
	seen := make(map[string]bool, len(values))
	for _, v := range values {
		if v == "" || seen[v] {
			return false
		}
		seen[v] = true
	}
	return true
}

// The native seed attests canonical Evidence only in its own team, space,
// and generation. An additional private branch may be recorded empty, but
// its self-reported generation cannot establish provenance of any Evidence.
func verifyHopHydrationScope(seed h.Scope, space string, branch hopBranch) error {
	if len(branch.hydrated) > 0 && (seed.SpaceID == "" || space != seed.SpaceID ||
		seed.Generation < 1 || branch.summary.Generation != seed.Generation) {
		return errors.New("unbound_hop_seed_hydration_scope")
	}
	return nil
}

func (r *retrievalReplay) verifyHopSeedRankings(p *hopRequest) error {
	// Inspect every raw packet, even a packet left by an interrupted target.
	// This does not admit those rows to the ranking or its candidate union.
	for _, step := range p.steps {
		for space, branch := range step.branches {
			if err := verifyHopHydrationScope(r.seed.Scope, space, branch); err != nil {
				return err
			}
			text := make(map[string]string, len(branch.hydrated))
			for id, hash := range branch.hydrated {
				item := r.seed.Canonical[id]
				if item.SourceID == "" || hashBytes([]byte(item.Content)) != hash {
					return errors.New("unbound_hop_hydration")
				}
				text[id] = item.Content
			}
			if !branch.refinement.Matches(text) {
				return errors.New("unbound_hop_refinement_order")
			}
		}
	}
	return nil
}

func (r *retrievalReplay) measureHop(q h.Question, score h.CaseScore, row *replayRequest, timing h.TrialTiming) (*h.HopMeasurement, *h.SourceMembership, error) {
	in := r.initial[q.ID]
	p := row.Hop
	bad := errors.New("incomplete_or_conflicting_hop_ranking")
	if p == nil || p.stop == nil || p.final == nil || p.recall != in.Call.Result.ID || p.recall != row.Recall ||
		score.MemoryCalls != 1 || len(timing.Calls) != 1 ||
		*p.final.Round != *p.stop.Rounds || *p.final.Lookup != *p.stop.Lookups || *p.final.Attempted != *p.stop.Attempted || p.final.Reason != p.stop.Reason ||
		*p.final.InitialUS > timing.Calls[0].ServerUS {
		return nil, nil, bad
	}
	scope := r.seed.Scope
	shared := p.steps[0].branches[scope.SpaceID]
	if scope.TeamID == "" || row.Team != scope.TeamID || scope.SpaceID == "" || scope.Generation < 1 ||
		shared.summary.Generation != scope.Generation {
		return nil, nil, bad
	}
	if err := r.verifyHopSeedRankings(p); err != nil {
		return nil, nil, err
	}
	hop := &h.HopMeasurement{
		Version: 1, StopReason: p.stop.Reason, Rounds: *p.stop.Rounds, Lookups: *p.stop.Lookups, AttemptedLookups: *p.stop.Attempted,
		InitialSearchUS: *p.final.InitialUS, CandidateUnionVerified: *p.final.UnionVerified,
	}
	admitted := map[string]string{}
	for i, step := range p.steps {
		if i > hop.Lookups {
			if step.rank != nil || step.search != nil ||
				i > hop.AttemptedLookups && (len(step.branches)+len(step.summaries) != 0 || step.terminal != nil) {
				return nil, nil, bad
			}
			continue
		}
		if step.rank == nil || *step.rank.InitialUS != hop.InitialSearchUS || len(step.summaries) != len(step.branches) {
			return nil, nil, bad
		}
		if i == 0 {
			if step.search != nil || step.terminal != nil || len(step.branches) != len(shared.expected) {
				return nil, nil, bad
			}
		} else {
			if len(step.branches) != 1 || step.search == nil || !r.validHopSearch(strings.TrimSpace(q.Query), step, p.assessments[i-1]) {
				return nil, nil, errors.New("unbound_hop_search")
			}
		}
		for space, branch := range step.branches {
			if branch.summary != step.summaries[space] || branch.summary.Generation != shared.expected[space] ||
				!maps.Equal(branch.expected, shared.expected) || branch.summary.Index != shared.summary.Index ||
				branch.summary.IndexGeneration != shared.summary.IndexGeneration ||
				i == 0 && (branch.query != strings.TrimSpace(q.Query) || len(branch.known) != 0) {
				return nil, nil, bad
			}
			for id := range branch.hydrated {
				admitted[id] = space
			}
		}
		stageUnion, stageVerified, err := r.proveHopRank(p, step.rank)
		if err != nil {
			return nil, nil, err
		}
		hits, err := r.hopHits(step.rank.Items, admitted)
		if err != nil {
			return nil, nil, err
		}
		subscore, err := r.seed.ScoreReplay(q, hits)
		if err != nil {
			return nil, nil, err
		}
		m, err := r.seed.MeasureSources(q, subscore, stageUnion, hits)
		if err != nil {
			return nil, nil, err
		}
		hop.Stages = append(hop.Stages, h.HopStage{
			Lookup: i, Recall: [3]float64{subscore.Recall1, subscore.Recall5, subscore.Recall10},
			TextCoverage: subscore.InitialTextCoverage, Membership: m, CandidateUnionVerified: stageVerified,
		})
	}

	actual := in.Call.Result.Degradations
	optional, err := verifyHopStop(p, in.Call.Result.SearchStates.Evidence, actual)
	if err != nil {
		return nil, nil, err
	}
	if score.Degraded != (len(actual) > 0) || optional && !timing.Calls[0].Successful {
		return nil, nil, errors.New("mismatched_hop_returned_degradation")
	}
	hop.Assessment, err = r.verifyHopAssessments(q, p, admitted, in.Correlation, timing.Calls[0], actual)
	if err != nil {
		return nil, nil, err
	}
	if err := r.verifyHopPreAssessmentStop(q, p, admitted); err != nil {
		return nil, nil, err
	}
	if hop.AttemptedLookups > hop.Lookups {
		hop.IncompleteLookup = p.steps[hop.AttemptedLookups].terminal.Disposition
	}
	union, verified, err := r.proveHopRank(p, p.final)
	if err != nil {
		return nil, nil, err
	}
	hop.CandidateUnionVerified = verified
	final, err := r.hopHits(p.final.Items, admitted)
	if err != nil || len(final) != len(in.Call.Result.Results) {
		return nil, nil, errors.New("hop_result_does_not_match_mcp_packet")
	}
	start, end := p.steps[0].rank.Items, p.final.Items
	hop.FirstRankChanged = (len(start) == 0) != (len(end) == 0) ||
		len(start) > 0 && len(end) > 0 && (start[0].ID != end[0].ID || start[0].Space != end[0].Space)
	var selected []string
	for i, got := range in.Call.Result.Results {
		if final[i].ID != got.ID || final[i].Context != got.Context {
			return nil, nil, errors.New("hop_result_does_not_match_exact_mcp_packet")
		}
		if len(got.Equivalents) != 0 {
			return nil, nil, errors.New("unexpected_equivalents_in_frozen_hop_profile")
		}
		selected = append(selected, got.ID)
	}
	if !slices.Equal(selected, row.Selected) {
		return nil, nil, errors.New("hop_result_does_not_match_server_selection")
	}
	m, err := r.seed.MeasureSources(q, score, union, final)
	if err != nil {
		return nil, nil, err
	}
	hop.RecoveredTop10 = make([]uint32, len(m.Returned))
	hop.DisplacedTop10 = make([]uint32, len(m.Returned))
	for i, after := range m.Returned {
		before := hop.Stages[0].Membership.Returned[i]
		hop.RecoveredTop10[i], hop.DisplacedTop10[i] = after&^before, before&^after
	}
	// Only the same fully joined raw order, client response and provider
	// timing/cost receipts may attest an optional-only degradation.
	hop.OptionalDegradation = optional
	return hop, m, nil
}

func (r *retrievalReplay) hopHits(items []hopItem, admitted map[string]string) ([]h.ReplayHit, error) {
	hits := make([]h.ReplayHit, 0, len(items))
	seen := map[string]bool{}
	for i, item := range items {
		v := r.seed.Canonical[item.ID]
		if item.Rank != i+1 || seen[item.ID] || item.Space == "" || admitted[item.ID] != item.Space ||
			hashBytes([]byte(v.Content)) != item.Hash || v.SourceID == "" {
			return nil, errors.New("hop_rank_is_not_authorized_or_exact")
		}
		seen[item.ID] = true
		hits = append(hits, h.ReplayHit{ID: item.ID, Context: v.Content})
	}
	return hits, nil
}

func (r *retrievalReplay) validHopSearch(query string, step hopRound, before *hopRank) bool {
	search := step.search
	clue := search.Clue
	branch, ok := step.branches[clue.Space]
	original := func(items []hopItem) []string {
		var ids []string
		for _, item := range items {
			ids = append(ids, item.ID)
		}
		return ids
	}
	if !ok || before == nil || !slices.Equal(search.Before, original(before.Items)) ||
		!slices.Equal(search.After, original(step.rank.Items)) ||
		search.Request.Query != query+" "+clue.Text || search.Request.Query != branch.query ||
		search.Request.Limit != 10 || search.Request.TopicLimit == nil || *search.Request.TopicLimit != 3 || len(search.Request.Topics) != 0 || search.Request.ValidAt != nil || search.Request.KnownAt != nil ||
		len(search.Request.Metadata) != 0 && string(search.Request.Metadata) != "null" && string(search.Request.Metadata) != "{}" ||
		!slices.Equal(search.Request.Known, branch.known) || utf8.RuneCountInString(clue.Text) > 64 {
		return false
	}
	if !slices.ContainsFunc(before.Items, func(item hopItem) bool { return clue.ID == item.ID && clue.Space == item.Space }) {
		return false
	}
	text := []rune(r.seed.Canonical[clue.ID].Content)
	if clue.Start < 0 || clue.End <= clue.Start || clue.End > len(text) || string(text[clue.Start:clue.End]) != clue.Text {
		return false
	}
	for _, id := range branch.known {
		if r.seed.Canonical[id].SourceID == "" {
			return false
		}
	}
	delta := func(left, right []string) []string {
		var ids []string
		for _, id := range left {
			if !slices.Contains(right, id) {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		return ids
	}
	recovered, displaced := slices.Clone(search.Recovered), slices.Clone(search.Displaced)
	slices.Sort(recovered)
	slices.Sort(displaced)
	return slices.Equal(recovered, delta(search.After, search.Before)) && slices.Equal(displaced, delta(search.Before, search.After))
}
