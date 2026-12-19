package evalharness

import (
	"errors"
	"slices"
)

// TrialOutcome records the bounded numeric/boolean observations exclusive to
// the hop trial. It can be committed before stopped-server replay.
type TrialOutcome struct {
	Version                      int    `json:"version"`
	Hit1                         bool   `json:"hit_at_1"`
	Hit5                         bool   `json:"hit_at_5"`
	Hit10                        bool   `json:"hit_at_10"`
	All1                         bool   `json:"all_at_1"`
	ExactMatchWithAllValidQuotes bool   `json:"exact_match_with_all_valid_quotes"`
	ReaderTimedOut               bool   `json:"reader_timed_out"`
	Failure                      string `json:"failure,omitempty"`
}

func makeTrialOutcome(s CaseScore, initial MemoryCall, host HostResult) *TrialOutcome {
	o := &TrialOutcome{
		Version: 1, Hit1: s.Recall1 > 0, Hit5: s.Recall5 > 0, Hit10: s.Recall10 > 0,
		All1: s.Recall1 == 1, ExactMatchWithAllValidQuotes: s.Completed && s.EM == 1 && s.CitedGoldCoverage == 1,
		ReaderTimedOut: host.ReaderWait.Timeouts > 0,
	}
	if initial.Error != "" {
		o.Failure = "initial_recall"
	} else if !s.Completed {
		o.Failure = "reader_error"
	}
	return o
}

type HopStage struct {
	Lookup                 int               `json:"lookup"`
	Recall                 [3]float64        `json:"recall"`
	TextCoverage           float64           `json:"text_coverage"`
	Membership             *SourceMembership `json:"membership"`
	CandidateUnionVerified bool              `json:"candidate_union_verified"`
}

// HopMeasurement includes only scores, source ordinals, bounded stop/lookup
// information, and durations. No retrieval queries, private IDs or text leave replay.
type HopMeasurement struct {
	Version                int                `json:"version"`
	InitialSearchUS        int64              `json:"initial_search_us"`
	StopReason             string             `json:"stop_reason"`
	OptionalDegradation    bool               `json:"optional_degradation"`
	FirstRankChanged       bool               `json:"first_rank_changed"`
	Rounds                 int                `json:"rounds"`
	Lookups                int                `json:"lookups"`
	AttemptedLookups       int                `json:"attempted_lookups"`
	IncompleteLookup       string             `json:"incomplete_lookup,omitempty"`
	Assessment             *HopAssessmentWork `json:"assessment"`
	CandidateUnionVerified bool               `json:"candidate_union_verified"`
	Stages                 []HopStage         `json:"stages"`
	RecoveredTop10         []uint32           `json:"recovered_top10"`
	DisplacedTop10         []uint32           `json:"displaced_top10"`
}

// HopAssessmentWork counts only attributable assessment HTTP attempts. A
// missing timeout classification is different from an observed zero.
type HopAssessmentWork struct {
	Attempts int  `json:"attempts"`
	Retries  int  `json:"retries"`
	Timeouts *int `json:"timeouts"`
}

func ValidIncompleteLookup(disposition, stop string) bool {
	return disposition == "stale_parent" && stop == "stale_evidence" ||
		disposition == "deadline" && stop == "deadline" ||
		disposition == "search_unavailable" && stop == "search_degraded"
}

func ValidHopStop(reason string) bool {
	switch reason {
	case "limit_one", "empty", "topic_only", "initial_degraded", "sufficient", "no_clue", "no_progress",
		"repeat_query", "exclusion_limit", "query_limit", "exhausted", "deadline", "assessment_unavailable", "stale_evidence", "search_degraded":
		return true
	default:
		return false
	}
}

func optionalHopStop(reason string) bool {
	switch reason {
	case "deadline", "assessment_unavailable", "search_degraded":
		return true
	default:
		return false
	}
}

// Only stopped-server replay can produce an optional-only flag. A measured
// Recall may have returned safely even when the separate reader later failed.
func (s CaseScore) hasAttestedOptionalHopDegradation() bool {
	return s.Degraded && s.Policy == "single" && s.Hop != nil && s.Hop.OptionalDegradation &&
		optionalHopStop(s.Hop.StopReason) && s.Hop.Assessment != nil && s.Membership != nil &&
		s.TrialOutcome != nil && s.TrialOutcome.Failure != "initial_recall" &&
		s.Timing != nil && len(s.Timing.Calls) == 1 && s.Timing.Calls[0].Successful
}

func validateHopScore(s CaseScore, strategy string) error {
	if s.Timing != nil && s.Timing.Version != 1 {
		return errors.New("invalid legacy timing version")
	}
	bad := errors.New("invalid hop score measurements")
	o := s.TrialOutcome
	unit := func(x float64) bool { return 0 <= x && x <= 1 }
	if o == nil || o.Version != 1 || s.WeightReplay != nil ||
		!unit(s.Recall1) || !unit(s.Recall5) || !unit(s.Recall10) || s.Recall1 > s.Recall5 || s.Recall5 > s.Recall10 ||
		o.Hit1 != (s.Recall1 > 0) || o.Hit5 != (s.Recall5 > 0) || o.Hit10 != (s.Recall10 > 0) ||
		o.All1 != (s.Recall1 == 1) || s.AllSupport5 != (s.Recall5 == 1) || s.AllSupport != (s.Recall10 == 1) ||
		o.ExactMatchWithAllValidQuotes != (s.Completed && s.EM == 1 && s.CitedGoldCoverage == 1) ||
		s.Completed && o.Failure != "" || !s.Completed && o.Failure != "initial_recall" && o.Failure != "reader_error" {
		return bad
	}
	if strategy == "ordinary" {
		if s.Policy != "multi_turn" || s.Hop != nil {
			return bad
		}
	} else if strategy != "generation_hop" || s.Policy != "single" || s.MemoryCalls != 1 {
		return bad
	}
	if s.Timing == nil && s.Membership == nil && s.Hop == nil {
		// A committed reader score precedes stopped-server measurement.
		return nil
	}
	if s.Timing == nil || s.Timing.Validate(s) != nil || o.ReaderTimedOut != (s.Timing.Timeouts > 0) ||
		o.Failure == "initial_recall" && s.Timing.Calls[0].Successful {
		return bad
	}
	if s.Membership == nil {
		// Time from an authenticated call is independent of ranking/reader parity.
		if s.Hop != nil {
			return bad
		}
		return nil
	}
	if strategy == "ordinary" {
		return nil
	}
	h := s.Hop
	if h == nil || h.Version != 1 || h.InitialSearchUS < 0 || h.InitialSearchUS > s.Timing.Calls[0].ServerUS ||
		!ValidHopStop(h.StopReason) || h.OptionalDegradation != optionalHopStop(h.StopReason) ||
		h.OptionalDegradation && !s.hasAttestedOptionalHopDegradation() || h.Rounds < 0 || h.Rounds > 2 || h.Lookups < 0 || h.AttemptedLookups < h.Lookups || h.AttemptedLookups > h.Rounds ||
		h.AttemptedLookups-h.Lookups > 1 ||
		h.AttemptedLookups == h.Lookups && h.IncompleteLookup != "" ||
		h.AttemptedLookups > h.Lookups && !ValidIncompleteLookup(h.IncompleteLookup, h.StopReason) ||
		len(h.Stages) != h.Lookups+1 || len(h.RecoveredTop10) != len(s.Membership.Returned) || len(h.DisplacedTop10) != len(s.Membership.Returned) ||
		!h.CandidateUnionVerified && !slices.Equal(s.Membership.CandidateUnion, s.Membership.Returned) {
		return bad
	}
	if a := h.Assessment; a != nil && (a.Attempts < h.AttemptedLookups || a.Attempts > 3*h.Rounds ||
		a.Retries < 0 || a.Retries > 2*h.Rounds || a.Retries > a.Attempts || a.Attempts-a.Retries > h.Rounds ||
		a.Attempts-a.Retries < h.AttemptedLookups || a.Timeouts != nil && (*a.Timeouts < 0 || *a.Timeouts > a.Attempts)) {
		return bad
	}
	for i, stage := range h.Stages {
		a, b, c := stage.Recall[0], stage.Recall[1], stage.Recall[2]
		m := stage.Membership
		if stage.Lookup != i || !unit(a) || !unit(b) || !unit(c) || a > b || b > c || !unit(stage.TextCoverage) ||
			m == nil || m.OrdinalHash != s.Membership.OrdinalHash || m.GoldCount != s.Membership.GoldCount ||
			m.validate(CaseScore{Recall10: c, AllSupport: c == 1}, nil) != nil ||
			!stage.CandidateUnionVerified && !slices.Equal(m.CandidateUnion, m.Returned) {
			return bad
		}
	}
	for i, end := range s.Membership.Returned {
		start := h.Stages[0].Membership.Returned[i]
		if h.RecoveredTop10[i] != end&^start || h.DisplacedTop10[i] != start&^end {
			return bad
		}
	}
	return nil
}
