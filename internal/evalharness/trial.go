package evalharness

import (
	"encoding/json"
	"errors"
	"math/bits"
	"sort"
)

// QueryGroup is a dataset-local ordinal. Equal trimmed queries share uncertainty,
// while the score and its source ordinals remain bound to the individual question.
type WeightReplay struct {
	Version    int                    `json:"version"`
	Excluded   string                 `json:"excluded,omitempty"`
	QueryGroup int                    `json:"query_group,omitempty"`
	RareName   bool                   `json:"rare_name,omitempty"`
	Arms       map[string]WeightScore `json:"arms,omitempty"`
}

type WeightScore struct {
	Recall   [3]float64 `json:"recall"`
	Text     float64    `json:"text"`
	Returned []uint32   `json:"returned"`
}

// SourceMembership uses little-endian 32-bit words so each JSON number is exact
// in both Go and the report renderer. The enclosing identity pins the seed map.
type SourceMembership struct {
	Version        int      `json:"version"`
	OrdinalHash    string   `json:"ordinal_sha256"`
	GoldCount      int      `json:"gold_count"`
	CandidateUnion []uint32 `json:"candidate_union"`
	Returned       []uint32 `json:"returned_top10"`
}

func ordinalKey(q Question) (map[string]int, string, error) {
	seen := map[string]bool{}
	var ordered []string
	for _, source := range q.GoldSources {
		if source == "" {
			return nil, "", errors.New("empty gold source ordinal")
		}
		if !seen[source] {
			seen[source] = true
			ordered = append(ordered, source)
		}
	}
	if len(ordered) == 0 {
		return nil, "", errors.New("missing gold source ordinals")
	}
	// Canonical IDs come from the locked seed; adapter map iteration is not a wire order.
	sort.Strings(ordered)
	ordinals := make(map[string]int, len(ordered))
	for i, source := range ordered {
		ordinals[source] = i
	}
	data, err := json.Marshal(ordered)
	return ordinals, bytesHash(data), err
}

// MeasureSources runs after shutdown, never in the Recall or reader request.
func (s *RetrievalSeed) MeasureSources(q Question, score CaseScore, union []string, returned []ReplayHit) (*SourceMembership, error) {
	official, err := s.ScoreReplay(q, returned)
	if err != nil || len(returned) > 10 || q.ID != score.QuestionID ||
		official.InitialDigest != score.InitialDigest || official.Recall1 != score.Recall1 || official.Recall5 != score.Recall5 ||
		official.Recall10 != score.Recall10 || official.InitialTextCoverage != score.InitialTextCoverage {
		return nil, errors.New("returned Recall does not match official score")
	}
	ordinals, hash, err := ordinalKey(q)
	if err != nil {
		return nil, err
	}
	for source := range ordinals {
		if len(s.Mapping.Partitions[source]) == 0 {
			return nil, errors.New("gold source absent from verified seed mapping")
		}
	}
	words := (len(ordinals) + 31) / 32
	m := &SourceMembership{Version: 1, OrdinalHash: hash, GoldCount: len(ordinals), CandidateUnion: make([]uint32, words), Returned: make([]uint32, words)}
	add := func(id string, mask []uint32) error {
		source := s.Canonical[id].SourceID
		if source == "" {
			return errors.New("missing candidate Evidence mapping")
		}
		if ordinal, gold := ordinals[source]; gold {
			mask[ordinal/32] |= 1 << (ordinal % 32)
		}
		return nil
	}
	candidates := make(map[string]bool, len(union))
	for _, id := range union {
		if err := add(id, m.CandidateUnion); err != nil {
			return nil, err
		}
		candidates[id] = true
	}
	for _, hit := range returned {
		if !candidates[hit.ID] {
			return nil, errors.New("returned Evidence missing from initial candidate union")
		}
		if err := add(hit.ID, m.Returned); err != nil {
			return nil, err
		}
	}
	return m, m.validate(score, nil)
}

func (m *SourceMembership) validate(score CaseScore, q *Question) error {
	if m.Version != 1 || m.GoldCount <= 0 || m.GoldCount > 16384 || !digestPattern.MatchString(m.OrdinalHash) || len(m.Returned) != (m.GoldCount+31)/32 || len(m.CandidateUnion) != len(m.Returned) {
		return errors.New("invalid source ordinal contract")
	}
	if q != nil {
		ordinals, hash, err := ordinalKey(*q)
		if err != nil || q.ID != score.QuestionID || m.OrdinalHash != hash || m.GoldCount != len(ordinals) {
			return errors.New("wrong question or gold ordinal mapping")
		}
	}
	hits := 0
	for i, word := range m.Returned {
		if word&^m.CandidateUnion[i] != 0 || bits.Len32(m.CandidateUnion[i])+32*i > m.GoldCount {
			return errors.New("invalid source membership bitset")
		}
		hits += bits.OnesCount32(word)
	}
	if hits > 10 || float64(hits)/float64(m.GoldCount) != score.Recall10 || (hits == m.GoldCount) != score.AllSupport {
		return errors.New("membership diverges from official source credit")
	}
	return nil
}

func validateTrialScore(score CaseScore, q *Question) error {
	if score.WeightReplay != nil && (score.Policy != "single" || score.Membership == nil || score.Timing == nil) {
		return errors.New("unbound weight replay")
	}
	if score.FirstReaderVersion != firstReaderVersion || !digestPattern.MatchString(score.FirstReaderDigest) ||
		!digestPattern.MatchString(score.InitialDigest) || score.Completed && (score.ReaderVersion != readerVersion || !digestPattern.MatchString(score.ReaderDigest)) {
		return errors.New("invalid first reader receipt")
	}
	if score.Membership == nil {
		if score.Timing == nil {
			// A preserved score can predate the stopped server's measurements.
			return nil
		}
		if score.TrialOutcome != nil && score.Hop == nil && score.WeightReplay == nil {
			return score.Timing.Validate(score)
		}
	}
	if score.Membership == nil || score.Timing == nil {
		return errors.New("incomplete score measurements")
	}
	if err := score.Membership.validate(score, q); err != nil {
		return err
	}
	return score.Timing.Validate(score)
}

func timingObservation(q string, host HostResult) *Observation {
	host.Answer, host.Citations = "", nil
	calls := make([]MemoryCall, len(host.Calls))
	for i, c := range host.Calls {
		c.Arguments, c.Result = nil, nil
		calls[i] = c
	}
	host.Calls = calls
	return &Observation{QuestionID: q, Condition: scoringCondition, Initial: calls[0], Hosts: []HostResult{host}}
}
