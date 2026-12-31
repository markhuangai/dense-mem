package evalharness

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// InitialOutcome contains only roster IDs, opaque references and measurements.
// A missing result has no latency. An empty validated result has a latency.
type InitialOutcome struct {
	Sources      *InitialSources    `json:"sources,omitempty"`
	Assignment   string             `json:"assignment_sha256,omitempty"`
	Digest       string             `json:"initial_sha256,omitempty"`
	Transport    []TransportAttempt `json:"transport,omitempty"`
	Server       *CallTiming        `json:"server_timing"`
	Ordinal      int                `json:"ordinal"`
	Question     string             `json:"question_id"`
	Status       string             `json:"status"`
	Correlation  string             `json:"correlation_sha256,omitempty"`
	Recall       string             `json:"recall_sha256,omitempty"`
	WorkerWaitNS int64              `json:"worker_wait_ns"`
	ElapsedNS    int64              `json:"elapsed_ns"`
	Attempts     int                `json:"attempts"`
	Hits         int                `json:"hits"`
	Degraded     bool               `json:"degraded"`
	Support      *SentenceCoverage  `json:"support"`
}
type SentenceCoverage struct {
	Delivered int `json:"delivered"`
	Mapped    int `json:"mapped"`
}
type InitialMeasurements struct {
	Version  int              `json:"version"`
	Roster   string           `json:"roster_sha256"`
	Outcomes []InitialOutcome `json:"outcomes"`
	Summary  InitialSummary   `json:"summary"`
}
type InitialSummary struct {
	Late         int            `json:"late"`
	Empty        int            `json:"empty"`
	Degraded     int            `json:"degraded"`
	Under500Rate *float64       `json:"under_500_rate"`
	Statuses     map[string]int `json:"statuses"`
	Distribution map[string]int `json:"distribution"`
	Assigned     int            `json:"assigned"`
	Validated    int            `json:"validated"`
	Under500     int            `json:"under_500_ms"`
	TimelyAny    *int           `json:"timely_any_support"`
	TimelyAll    *int           `json:"timely_all_support"`
	Unmeasured   int            `json:"support_unavailable"`
	P50          *int64         `json:"p50_ns"`
	P95          *int64         `json:"p95_ns"`
}

// AssignInitial records the ordered question roster and any known run identity.
// The scoring checkpoint binds the final seed and settings after preparation.
func (r *Report) AssignInitial(questions []Question) error {
	roster, err := initialRoster(questions)
	if err != nil {
		return err
	}
	roster.bind(r)
	r.Initial = roster
	return nil
}

func initialRoster(questions []Question) (*InitialMeasurements, error) {
	m := &InitialMeasurements{Version: 1, Outcomes: make([]InitialOutcome, len(questions))}
	ids := make([]string, len(questions))
	seen := map[string]bool{}
	for i, q := range questions {
		if q.ID == "" || seen[q.ID] {
			return nil, errors.New("invalid or duplicate initial assignment")
		}
		seen[q.ID] = true
		m.Outcomes[i] = InitialOutcome{Ordinal: i, Question: q.ID, Status: "unissued"}
		ids[i] = q.ID
	}
	hash, err := rosterHash(ids)
	m.Roster = hash
	return m, err
}

func rosterHash(ids []string) (string, error) {
	b, err := json.Marshal(ids)
	return bytesHash(b), err
}

// Keep this ordered projection in sync with initialAssignment in evaluation-policy.mjs.
// It uses only settings verified before scoring, never post-run observations.
func initialAssignment(r *Report, roster string) func(int) string {
	id, s := r.Identity, r.ServerSettings
	if id.DecisionProvider == "" || s == nil {
		return func(int) string { return "" }
	}
	prepared := ""
	if r.Headings != nil {
		prepared = r.Headings.Digest
	}
	projection := []any{id.WorkflowRunID, id.RunID, id.Job, id.RunAttempt, id.SourceRevision, id.Image, id.RegistryHash, id.Dataset, id.SeedImage, id.CanonicalHash, id.HeadingPolicy, prepared, id.ReaderMode, id.DecisionProvider, id.MultiHop, s.DecisionRoute, s.DecisionConfigured, s.RecallReranking, s.MultiHop, id.Model, id.EmbeddingModel, id.EmbeddingDimensions, id.PromptHash, roster}
	if r.PreparedTopics != nil {
		projection = append(projection, id.Condition, r.PreparedTopics.Digest)
	}
	b, _ := json.Marshal(projection)
	header := bytesHash(b)
	return func(i int) string { return bytesHash(fmt.Appendf(nil, "%s:%d", header, i)) }
}

func (m *InitialMeasurements) bind(r *Report) {
	assignment := initialAssignment(r, m.Roster)
	for i := range m.Outcomes {
		m.Outcomes[i].Assignment = assignment(i)
	}
}

func (m *InitialMeasurements) summarize() error {
	s := InitialSummary{Assigned: len(m.Outcomes), Statuses: map[string]int{"missing": 0, "unissued": 0, "failed": 0, "invalid": 0, "interrupted": 0}, Distribution: map[string]int{}}
	seen := map[string]bool{}
	var latency []int64
	for i, r := range m.Outcomes {
		if r.Ordinal != i || r.ElapsedNS < 0 || r.WorkerWaitNS < 0 || r.Attempts < 0 || r.Hits < 0 || r.Hits > 10 {
			return errors.New("invalid initial measurement")
		}
		if r.Support == nil {
			s.Unmeasured++
		} else if r.Support.Mapped <= 0 || r.Support.Delivered < 0 || r.Support.Delivered > r.Support.Mapped {
			return errors.New("invalid support measurement")
		}
		if r.Correlation != "" {
			if seen[r.Correlation] {
				return errors.New("duplicate initial correlation")
			}
			seen[r.Correlation] = true
		}
		switch r.Status {
		case "missing", "unissued", "failed", "invalid", "interrupted":
			if r.Support != nil {
				return errors.New("failed call reported support")
			}
			s.Statuses[r.Status]++
			continue
		case "validated":
		default:
			return errors.New("invalid initial status")
		}
		latency = append(latency, r.ElapsedNS)
		s.Validated++
		if r.Hits == 0 {
			s.Empty++
		}
		if r.Degraded {
			s.Degraded++
		}
		if r.Support != nil {
			if s.TimelyAny == nil {
				s.TimelyAny, s.TimelyAll = new(int), new(int)
			}
			s.Distribution[fmt.Sprintf("%d/%d", r.Support.Delivered, r.Support.Mapped)]++
		}
		if r.ElapsedNS >= int64(500*time.Millisecond) {
			s.Late++
			continue
		}
		s.Under500++
		if !r.Degraded && r.Support != nil && r.Support.Delivered > 0 {
			(*s.TimelyAny)++
			if r.Support.Delivered == r.Support.Mapped {
				(*s.TimelyAll)++
			}
		}
	}
	slices.Sort(latency)
	if n := len(latency); n > 0 {
		s.P50 = new(latency[(n-1)/2])
		s.P95 = new(latency[(95*n-1)/100])
	}
	if s.Assigned > 0 {
		s.Under500Rate = new(float64(s.Under500) / float64(s.Assigned))
	}
	m.Summary = s
	return nil
}

func sentenceCoverage(facts []SupportFact, rows []any, mapping KnowledgeMapping, canonical map[string]CanonicalEvidence) *SentenceCoverage {
	if len(facts) == 0 {
		return nil
	}
	delivered := map[string]string{}
	for _, raw := range rows[:min(10, len(rows))] {
		row, _ := raw.(map[string]any)
		text, _ := row["context"].(string)
		delivered[stringValue(row["evidence_id"])] = text
	}
	distinct := map[SupportFact]bool{}
	coverage := &SentenceCoverage{}
	for _, f := range facts {
		if distinct[f] {
			continue
		}
		distinct[f] = true
		if f.Source == "" || f.Start < 0 || f.End <= f.Start {
			return nil
		}
		coverage.Mapped++
		mapped, covered := f.Start, f.Start
		for _, p := range mapping.Partitions[f.Source] {
			if p.SpanEnd <= f.Start || p.SpanStart >= f.End {
				continue
			}
			e, ok := canonical[p.EvidenceID]
			if !ok || e.SourceID != f.Source || utf8.RuneCountInString(e.Content) != p.SpanEnd-p.SpanStart || p.SpanStart > mapped {
				return nil
			}
			mapped = p.SpanEnd
			text := delivered[p.EvidenceID]
			if text == "" {
				continue
			}
			start := strings.Index(e.Content, text)
			if start < 0 || start != strings.LastIndex(e.Content, text) {
				return nil
			}
			offset := p.SpanStart + utf8.RuneCountInString(e.Content[:start])
			if offset <= covered {
				covered = max(covered, offset+utf8.RuneCountInString(text))
			}
		}
		if mapped < f.End {
			return nil
		}
		if covered >= f.End {
			coverage.Delivered++
		}
	}
	return coverage
}

type initialRecord struct {
	Seed    string         `json:"verified_seed_sha256"`
	Outcome InitialOutcome `json:"outcome"`
	Hash    string         `json:"sha256"`
}

func initialFilename(i int) string { return fmt.Sprintf("initial-%06d.json", i) }
func (c *scoreCheckpoint) saveInitial(outcome InitialOutcome) error {
	outcome.Assignment = c.initial.Outcomes[outcome.Ordinal].Assignment
	body, err := json.Marshal(outcome)
	if err != nil {
		return err
	}
	record := initialRecord{Seed: c.hash, Outcome: outcome, Hash: bytesHash(body)}
	if err = writeScoreFile(filepath.Join(c.directory, initialFilename(outcome.Ordinal)), record); err != nil {
		return err
	}
	// Each worker owns its roster slot until all question workers join.
	c.initial.Outcomes[outcome.Ordinal] = outcome
	return nil
}
func (m *InitialMeasurements) restore(dir, name, seed string) error {
	var r initialRecord
	if err := readJSON(filepath.Join(dir, name), &r); err != nil {
		return err
	}
	i := r.Outcome.Ordinal
	body, err := json.Marshal(r.Outcome)
	if err != nil || m == nil || r.Seed != seed || r.Hash != bytesHash(body) || i < 0 || i >= len(m.Outcomes) || name != initialFilename(i) || m.Outcomes[i].Assignment != r.Outcome.Assignment || m.Outcomes[i].Question != r.Outcome.Question || m.Outcomes[i].Status != "missing" {
		return errors.New("initial checkpoint differs from verified assignment")
	}
	m.Outcomes[i] = r.Outcome
	return nil
}

type TransportAttempt struct {
	Timeout     bool          `json:"timeout,omitempty"`
	Evidence    *CallEvidence `json:"evidence"`
	Server      *CallTiming   `json:"server_timing"`
	Number      int           `json:"attempt"`
	Correlation string        `json:"correlation_sha256,omitempty"`
	ElapsedMS   float64       `json:"elapsed_ms"`
	Failed      bool          `json:"failed"`
	HTTPStatus  int           `json:"http_status,omitempty"`
	Retry       bool          `json:"retry"`
}

type FollowupMeasurement struct {
	Index       int                `json:"call_index"`
	Tool        string             `json:"tool"`
	Correlation string             `json:"correlation_sha256,omitempty"`
	ElapsedMS   float64            `json:"elapsed_ms"`
	Failed      bool               `json:"failed"`
	Transport   []TransportAttempt `json:"transport,omitempty"`
}

func opaqueReference(s string) string {
	if s == "" {
		return ""
	}
	return bytesHash([]byte(s))
}

func initialDigest(rows []any, canonical map[string]CanonicalEvidence) string {
	ordered := make([][]string, 0, len(rows))
	for _, raw := range rows {
		row, _ := raw.(map[string]any)
		id := stringValue(row["evidence_id"])
		// Fixed retrieval replay uses the original normalized digest. Sentence
		// coverage reads the exact returned text independently.
		ordered = append(ordered, []string{canonical[id].SourceID, id, stringValue(row["context"])})
	}
	body, _ := json.Marshal(ordered)
	return bytesHash(body)
}

type StageObservation struct {
	Space string `json:"space_sha256,omitempty"`

	Reason    string `json:"reason,omitempty"`
	Stage     string `json:"stage"`
	Operation string `json:"operation_sha256,omitempty"`
	Exchange  string `json:"exchange_sha256,omitempty"`
	Route     string `json:"route,omitempty"`
	Attempt   int    `json:"attempt,omitempty"`
	Batch     int    `json:"batch,omitempty"`
	Lookup    int    `json:"lookup,omitempty"`
	ElapsedUS *int64 `json:"elapsed_us"`
	Input     *int   `json:"input_tokens"`
	Output    *int   `json:"output_tokens"`
	Failed    bool   `json:"failed"`
}
type CallEvidence struct {
	Stages  []StageObservation `json:"stages"`
	Omitted int                `json:"omitted"`
}

func (c *Capture) RecordStage(correlation string, stage StageObservation) {
	if c == nil || correlation == "" || c.InitialRecalls == nil {
		return
	}
	if c.RuntimeEvidence == nil {
		c.RuntimeEvidence = map[string]*CallEvidence{}
	}
	ref := opaqueReference(correlation)
	evidence := c.RuntimeEvidence[ref]
	if evidence == nil {
		evidence = &CallEvidence{}
		c.RuntimeEvidence[ref] = evidence
	}
	if len(evidence.Stages) >= 256 {
		evidence.Omitted++
		return
	}
	evidence.Stages = append(evidence.Stages, stage)
}
func (c *Capture) attachAttempts(attempts []TransportAttempt) {
	for i, a := range attempts {
		attempts[i].Evidence = c.RuntimeEvidence[a.Correlation]
		if timing, ok := c.ServerTimings[a.Correlation]; ok {
			timing.ClientUS = int64(a.ElapsedMS * 1000)
			attempts[i].Server = &timing
		}
	}
}
