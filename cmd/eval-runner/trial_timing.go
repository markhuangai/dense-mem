package main

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	"github.com/markhuangai/dense-mem/internal/observability"
)

type callIdentity struct {
	Version     int    `json:"timing_version"`
	Clock       string `json:"clock"`
	Correlation string `json:"correlation_id"`
	Team        string `json:"team_id"`
	Profile     string `json:"profile_id"`
	Credential  string `json:"credential_id"`
	Tool        string `json:"tool"`
	Statements  int    `json:"statements"`
	SQLOmitted  int    `json:"sql_omitted"`
}

type stageInterval struct {
	Stage              string                           `json:"stage"`
	Outcome            string                           `json:"outcome"`
	Offset             int64                            `json:"offset_us"`
	Duration           int64                            `json:"duration_us"`
	Exchange           string                           `json:"exchange_id,omitempty"`
	DecisionHTTP       *observability.DecisionHTTPProof `json:"decision_http,omitempty"`
	DecisionTaskSHA256 string                           `json:"decision_task_sha256,omitempty"`
}

type timingRecord struct {
	callIdentity
	Count     int             `json:"interval_count"`
	Elapsed   int64           `json:"elapsed_us"`
	Outcome   string          `json:"application_outcome"`
	Intervals []stageInterval `json:"intervals"`
	Omitted   int             `json:"omitted"`
	SQL       [][]int64       `json:"sql_offsets_us"`
}

const maxTimingCalls = 8000

type callRecords struct {
	decision       *rerankReplay
	identity       callIdentity
	mcp            *timingRecord
	rerankClock    *timingRecord // exact private envelope retained for collision detection despite other local loss
	sql            [][]int64
	measured       *evalharness.CallTiming
	unavailable    bool
	sawMCP, sawSQL bool // v4 directional ownership, even when an authenticated body is unusable
	embeddingWires map[string]*rerankEmbeddingWire
	provenQueries  map[string]bool
}

func (s *searchLogs) invalidTiming(id, question, reason string) error {
	if c := s.capture; c != nil {
		c.RecordRuntimeLogFailure(evalharness.CaptureFailure{Kind: "eval_call_timing", Reason: reason})
		if c.Logger != nil {
			c.Logger.ErrorContext(observability.WithSinkSuppressed(context.Background()), "eval_cell_invalid", "run_id", c.RunID, "question_id", question, "correlation_id", id, "expected", "one complete call with matching statement and HTTP intervals", "observed", reason, "capture", "unavailable", "action", "inspect protected MCP, SQL and provider records for this run; do not compare")
		}
	}
	return errors.New("evaluation timing unavailable: " + reason)
}

func timingCorrelation(id string) string {
	parsed, err := uuid.Parse(id)
	if err != nil || parsed == uuid.Nil || parsed.String() != id {
		return ""
	}
	return id
}

func (s *searchLogs) unavailableTiming(ctx context.Context, c *evalharness.Capture, id, reason string) error {
	if s.rerank {
		p := s.calls[id]
		if p == nil || !s.ownsRerankTiming(id, p.identity) {
			return s.invalidTiming(id, "", reason)
		}
		// A local evidence gap does not invalidate the stopped server console.
		// The final roster join still rejects each unclaimed group.
		p.unavailable, p.measured, p.mcp, p.sql = true, nil, nil, nil
		return nil
	}
	if s.split {
		err := s.invalidTiming(id, "", reason)
		if !s.hop && !s.rerank {
			return err
		}
		// Bad evidence affects its own authenticated group, not other rows.
		if id != "" && (s.calls[id] != nil || len(s.calls) < maxTimingCalls) {
			if s.calls == nil {
				s.calls = map[string]*callRecords{}
			}
			s.calls[id] = &callRecords{unavailable: true}
		}
		return nil
	}
	// Shared runs can still score answers, but a later matching record cannot repair a rejected group.
	if id != "" && (s.calls[id] != nil || len(s.calls) < maxTimingCalls) {
		if s.calls == nil {
			s.calls = map[string]*callRecords{}
		}
		s.calls[id] = &callRecords{unavailable: true}
	}
	return c.EmitContext(ctx, "eval_call_timing", map[string]string{"correlation_id": id, "state": "unavailable", "reason": reason})
}

func (s *searchLogs) captureTiming(ctx context.Context, c *evalharness.Capture, event string, line []byte) error {
	if s.rerank {
		return s.captureRerankTiming(ctx, c, event, line)
	}
	var r timingRecord
	if json.Unmarshal(line, &r) != nil {
		return s.unavailableTiming(ctx, c, timingCorrelation(r.Correlation), "malformed_timing")
	}
	if r.Tool != "recall_memory" && r.Tool != "trace_memory" {
		return nil
	}
	// Historical logs without explicit clocks cannot furnish independent-job evidence.
	if r.Version == 0 && !s.split {
		return nil
	}
	id := timingCorrelation(r.Correlation)
	maxIntervals, maxSQL := 64, observability.MaxSQLIntervals
	if (s.rerank || s.hop && s.replay != nil && s.replay.manifest.Strategy == "generation_hop") && r.Tool == "recall_memory" {
		maxIntervals, maxSQL = observability.MaxRecallHopIntervals, observability.MaxRecallHopSQLIntervals
	}
	if r.Version != 1 || r.Clock != "server_monotonic" || id == "" || jsonstrict.RejectDuplicateFields(line) != nil ||
		r.Statements < 0 || r.Statements > maxSQL || len(r.SQL) > maxSQL || len(r.Intervals) > maxIntervals {
		return s.unavailableTiming(ctx, c, id, "invalid_timing_identity_or_bounds")
	}
	if s.split && (r.Team == "" || r.Profile == "" || r.Credential == "" || r.Team != s.scope.TeamID || r.Credential != s.scope.CredentialID || s.scope.OwnerID != "" && r.Profile != s.scope.OwnerID) {
		return s.unavailableTiming(ctx, c, r.Correlation, "mixed_timing_scope")
	}
	if s.calls == nil {
		s.calls = map[string]*callRecords{}
	}
	pair := s.calls[r.Correlation]
	if pair == nil {
		if len(s.calls) >= maxTimingCalls {
			return s.unavailableTiming(ctx, c, r.Correlation, "timing_call_limit")
		}
		pair = &callRecords{identity: r.callIdentity}
		if s.rerank && s.replay != nil {
			pair.decision = s.replay.rerank
		}
		s.calls[r.Correlation] = pair
	}
	if pair.unavailable {
		return nil
	}
	if pair.identity != r.callIdentity {
		return s.unavailableTiming(ctx, c, r.Correlation, "inconsistent_timing_identity")
	}
	if event == "eval_sql_intervals" {
		if pair.sql != nil || len(r.SQL) != r.Statements || r.Statements == 0 || len(r.Intervals) != 0 {
			return s.unavailableTiming(ctx, c, r.Correlation, "duplicate_or_inconsistent_sql_group")
		}
		pair.sql = r.SQL
	} else {
		if pair.mcp != nil || len(r.SQL) != 0 || r.Count != len(r.Intervals) {
			return s.unavailableTiming(ctx, c, r.Correlation, "duplicate_or_inconsistent_mcp_group")
		}
		pair.mcp = &r
	}
	return c.EmitContext(ctx, event, r)
}

func (s *searchLogs) joinTimings(ctx context.Context, c *evalharness.Capture) error {
	var emitErr error
	for id, pair := range s.calls {
		if pair.unavailable {
			continue
		}
		if s.rerank {
			pair.embeddingWires = s.rerankEmbeddingWire
		}
		result, err := pair.partition(s.wires, s.split)
		pair.embeddingWires = nil
		if err != nil {
			if err := s.unavailableTiming(ctx, c, id, err.Error()); err != nil {
				return err
			}
			continue
		}
		if s.hop && pair.mcp != nil && pair.mcp.Tool == "recall_memory" {
			if s.hopHTTP == nil {
				s.hopHTTP = map[string]map[string]hopHTTPReceipt{}
			}
			s.hopHTTP[id] = assessmentHTTPReceipts(pair.mcp.Intervals)
		}
		pair.measured = &result
		if s.rerank && len(pair.provenQueries) > 0 {
			if s.rerankQueryProof == nil {
				s.rerankQueryProof = map[string]map[string]bool{}
			}
			s.rerankQueryProof[id] = pair.provenQueries
		}
		pair.sql = nil
		pair.mcp = nil
		// This stage has only the server clock. Client elapsed is attached by scoreTiming.
		server := struct {
			evalharness.CallTiming
			ClientUS *int64 `json:"client_us"`
		}{CallTiming: result}
		if emitErr == nil {
			emitErr = c.EmitContext(ctx, "eval_call_timing", map[string]any{"correlation_id": id, "clock": "server_monotonic", "version": 1, "timing": server})
			if emitErr != nil && !s.hop && !s.rerank {
				return emitErr
			}
		}
	}
	if s.split {
		for _, id := range s.wires {
			if s.calls[id] != nil {
				if err := s.unavailableTiming(ctx, c, id, "unmatched_provider_exchange"); err != nil {
					return err
				}
			}
		}
	}
	if s.rerank {
		s.rerankEmbeddingWire = nil
	}
	if s.hop || s.rerank {
		s.preserved = make(map[string]*callRecords, len(s.calls))
		for id, p := range s.calls {
			if !p.unavailable && p.measured != nil {
				s.preserved[id] = p
			}
		}
	}
	return emitErr
}

func (s *searchLogs) scoreTiming(o evalharness.Observation) (evalharness.TrialTiming, error) {
	return s.joinScoreTiming(o, s.calls, true)
}

func (s *searchLogs) joinScoreTiming(o evalharness.Observation, records map[string]*callRecords, consume bool) (evalharness.TrialTiming, error) {
	if s.rerank {
		t, gap, err := s.joinRerankTiming(o, records, consume)
		if err != nil {
			return evalharness.TrialTiming{}, err
		}
		if gap {
			return evalharness.TrialTiming{}, errors.New("no_independently_verified_call_timing")
		}
		return t, nil
	}
	var t evalharness.TrialTiming
	if len(o.Hosts) != 1 || len(o.Hosts[0].Calls) == 0 || o.Hosts[0].Calls[0].CorrelationID != o.Initial.CorrelationID {
		return t, s.invalidTiming("", o.QuestionID, "initial_correlation_unavailable")
	}
	host := o.Hosts[0]
	t.Version = 1
	t.ReaderWaitTiming = host.ReaderWait
	if t.Attempts != len(host.Attempts) {
		return t, s.invalidTiming("", o.QuestionID, "reader_http_unavailable")
	}
	for index, call := range host.Calls {
		id := call.CorrelationID
		pair := records[id]
		if pair == nil || pair.measured == nil || pair.measured.Tool != call.Tool {
			if consume {
				return t, s.invalidTiming(id, o.QuestionID, "missing_or_reused_call")
			}
			return t, errors.New("no_independently_verified_call_timing")
		}
		row := *pair.measured
		row.ClientUS = int64(call.ElapsedMS * 1000)
		row.Successful = row.Successful && call.Error == ""
		t.Calls = append(t.Calls, row)
		if consume {
			delete(records, id)
		}
		if c := s.capture; consume && c != nil && c.Logger != nil {
			c.Logger.DebugContext(observability.WithSinkSuppressed(context.Background()), "eval_call_timing", "run_id", c.RunID, "question_id", o.QuestionID, "policy", host.Policy, "call_index", index, "tool", call.Tool, "correlation_id", id, "server_us", row.ServerUS, "client_us", row.ClientUS, "reader_http_us", t.HTTPUS, "reader_queue_us", t.QueueUS, "reader_backoff_us", t.BackoffUS, "reader_retries", t.Retries, "reader_timeouts", t.Timeouts)
		}
	}
	return t, nil
}

type hopHTTPReceipt struct {
	TimedOut, Delivered, LocalDeadline bool
}

// A provider-attempt deadline can classify transport timeout. A deadline after
// successful HTTP needs a uniquely enclosing, locally failed hop assessment,
// and affects only that assessment's last physical attempt. The whole Recall
// deadline cannot attest either.
func assessmentHTTPReceipts(spans []stageInterval) map[string]hopHTTPReceipt {
	result := map[string]hopHTTPReceipt{}
	contains := func(outer, inner stageInterval) bool {
		return outer.Offset <= inner.Offset && outer.Offset+outer.Duration+1 >= inner.Offset+inner.Duration
	}
	for _, http := range spans {
		if http.Stage != "assessment_http" || http.Exchange == "" {
			continue
		}
		var provider, assessment stageInterval
		providerCount, assessmentCount := 0, 0
		for _, span := range spans {
			if !contains(span, http) {
				continue
			}
			switch span.Stage {
			case "provider_attempt":
				if span.Exchange == "" || span.Exchange == http.Exchange {
					providerCount++
					provider = span
				}
			case "hop_assessment":
				assessmentCount++
				assessment = span
			}
		}
		proof := hopHTTPReceipt{
			TimedOut:  http.Outcome == "deadline_exceeded" || providerCount == 1 && provider.Outcome == "deadline_exceeded",
			Delivered: http.Outcome == "success" && providerCount == 1 && provider.Outcome == "success",
		}
		if proof.Delivered && assessmentCount == 1 && assessment.Outcome == "deadline_exceeded" && contains(assessment, provider) {
			proof.LocalDeadline = true
			for _, later := range spans {
				if later.Stage == "assessment_http" && later.Exchange != http.Exchange && contains(assessment, later) &&
					later.Offset >= http.Offset {
					proof.LocalDeadline = false
					break
				}
			}
		}
		result[http.Exchange] = proof
	}
	return result
}

type intervalKind int

const (
	sqlClient intervalKind = iota
	embedding
	assessment
	reranking
	providerWait
	retry
	direct
	fusion
	selection
	merge
	kindCount
)

type timingEdge struct {
	at    int64
	kind  intervalKind
	delta int
}

func (p *callRecords) partition(wires map[string]string, strict bool) (evalharness.CallTiming, error) {
	var t evalharness.CallTiming
	r := p.mcp
	if r == nil || len(r.Intervals) == 0 || r.Elapsed < 0 || r.Elapsed > (6*time.Hour).Microseconds() || r.Outcome == "" {
		return t, errors.New("missing_mcp_intervals")
	}
	if r.Omitted != 0 || r.SQLOmitted != 0 {
		return t, errors.New("interval_overflow")
	}
	if len(p.sql) != r.Statements || r.Outcome == "success" && len(p.sql) == 0 {
		return t, errors.New("missing_sql_intervals")
	}
	t.Tool, t.Successful, t.ServerUS, t.Statements = r.Tool, r.Outcome == "success", r.Elapsed, len(p.sql)
	edges := make([]timingEdge, 0, 2*(len(r.Intervals)+len(p.sql)))
	add := func(k intervalKind, start, end int64) {
		edges = append(edges, timingEdge{start, k, 1}, timingEdge{end, k, -1})
	}
	for _, span := range p.sql {
		if len(span) != 2 || span[0] < 0 || span[1] < span[0] || span[1] > r.Elapsed {
			return t, errors.New("invalid_sql_interval")
		}
		add(sqlClient, span[0], span[1])
	}
	attempts := 0
	seen := map[string]bool{}
	for _, span := range r.Intervals {
		if span.Stage == "" || span.Outcome == "" || span.Offset < 0 || span.Duration < 0 || span.Offset > r.Elapsed || span.Duration > r.Elapsed-span.Offset {
			return t, errors.New("invalid_mcp_interval")
		}
		seen[span.Stage] = true
		var kind intervalKind
		switch span.Stage {
		case "embedding_http", "assessment_http":
			if p.decision != nil && span.Stage == "assessment_http" {
				if !p.decision.matchHTTP(r.Correlation, "assessment", span) {
					return t, errDecisionProof
				}
				kind = assessment
				t.ProviderAttempts++
				break
			}
			if strict && (span.Exchange == "" || wires[span.Exchange] != r.Correlation) {
				return t, errors.New("missing_provider_exchange")
			}
			if p.decision != nil && span.Stage == "embedding_http" && !p.matchRerankEmbedding(span, r.Intervals) {
				return t, errors.New("unverified_rerank_embedding")
			}
			delete(wires, span.Exchange)
			kind = embedding
			if span.Stage == "assessment_http" {
				kind = assessment
			}
			t.ProviderAttempts++
		case "rerank_http":
			if p.decision != nil && !p.decision.matchHTTP(r.Correlation, "rerank", span) {
				return t, errDecisionProof
			}
			kind = reranking
			t.ProviderAttempts++
		case "decision_task":
			if p.decision != nil && !p.decision.matchTaskClock(r.Correlation, span) {
				return t, errDecisionProof
			}
			continue
		case "provider_wait", "provider_admission":
			kind = providerWait
		case "provider_attempt":
			attempts++
			continue
		case "backoff":
			kind = retry
		case "decode", "validation", "encode":
			kind = direct
		case "evidence_recall.fusion":
			kind = fusion
		case "evidence_recall.selection":
			kind = selection
		case "space_merge":
			kind = merge
		default:
			// Enclosing invoke, join, retrieval, hydration and transaction spans are not direct application work.
			continue
		}
		add(kind, span.Offset, span.Offset+span.Duration)
	}
	if strict && t.Successful && (!seen["invoke"] || !seen["encode"] || !seen["validation"] || !seen["decode"] || t.Tool == "recall_memory" && !seen["evidence_recall.fusion"] || t.Tool == "trace_memory" && !seen["trace_read"]) {
		return t, errors.New("missing_application_interval")
	}
	extra := 0
	if p.decision != nil {
		if c := p.decision.cells[r.Correlation]; c != nil {
			for _, rows := range c.tasks {
				for _, x := range rows {
					if !x.receipt.Dispatched {
						extra++
					}
				}
			}
		}
	}
	if strict && (attempts < t.ProviderAttempts || attempts > t.ProviderAttempts+extra || attempts > 0 && !seen["provider_wait"]) {
		return t, errors.New("missing_provider_interval")
	}
	partitionElapsed(&t, edges)
	return t, nil
}

// Partition one monotonic clock. HTTP and SQL have priority over nested waits;
// subtype unions are descriptive, not additional elapsed-time buckets.
func partitionElapsed(t *evalharness.CallTiming, edges []timingEdge) {
	sort.Slice(edges, func(i, j int) bool { return edges[i].at < edges[j].at })
	var active [kindCount]int
	var prior int64
	for _, edge := range edges {
		d := edge.at - prior
		if active[embedding] > 0 {
			t.Embedding += d
		}
		if active[assessment] > 0 {
			t.Assessment += d
		}
		if active[reranking] > 0 {
			t.Rerank += d
		}
		if active[fusion] > 0 {
			t.Fusion += d
		}
		if active[selection] > 0 {
			t.Selection += d
		}
		if active[merge] > 0 {
			t.Merge += d
		}
		sql := active[sqlClient] > 0
		provider := active[embedding]+active[assessment]+active[reranking] > 0
		switch {
		case sql && provider:
			t.Overlap += d
		case sql:
			t.SQLOnly += d
		case provider:
			t.ProviderOnly += d
		case active[retry] > 0:
			t.Backoff += d
		case active[providerWait] > 0:
			t.Queue += d
		case active[direct]+active[fusion]+active[selection]+active[merge] > 0:
			t.Application += d
		default:
			t.Residual += d
		}
		active[edge.kind] += edge.delta
		prior = edge.at
	}
	t.Residual += t.ServerUS - prior
}
