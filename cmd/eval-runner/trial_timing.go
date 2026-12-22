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
	Stage    string `json:"stage"`
	Outcome  string `json:"outcome"`
	Offset   int64  `json:"offset_us"`
	Duration int64  `json:"duration_us"`
	Exchange string `json:"exchange_id,omitempty"`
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
	identity    callIdentity
	mcp         *timingRecord
	sql         [][]int64
	unavailable bool
}

func timingCorrelation(id string) string {
	parsed, err := uuid.Parse(id)
	if err != nil || parsed == uuid.Nil || parsed.String() != id {
		return ""
	}
	return id
}

func (s *searchLogs) unavailableTiming(ctx context.Context, c *evalharness.Capture, id, reason string) error {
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
	var r timingRecord
	if json.Unmarshal(line, &r) != nil {
		return s.unavailableTiming(ctx, c, timingCorrelation(r.Correlation), "malformed_timing")
	}
	if r.Tool != "recall_memory" && r.Tool != "trace_memory" {
		return nil
	}
	// Historical logs without explicit clocks cannot furnish independent-job evidence.
	if r.Version == 0 {
		return nil
	}
	id := timingCorrelation(r.Correlation)
	maxIntervals, maxSQL := 64, observability.MaxSQLIntervals
	if s.multiHop && r.Tool == "recall_memory" {
		maxIntervals, maxSQL = observability.MaxRecallHopIntervals, observability.MaxRecallHopSQLIntervals
	}
	if r.Version != 1 || r.Clock != "server_monotonic" || id == "" || jsonstrict.RejectDuplicateFields(line) != nil ||
		r.Statements < 0 || r.Statements > maxSQL || len(r.SQL) > maxSQL || len(r.Intervals) > maxIntervals {
		return s.unavailableTiming(ctx, c, id, "invalid_timing_identity_or_bounds")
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
	for id, pair := range s.calls {
		if pair.unavailable {
			continue
		}
		result, err := pair.partition()
		if err != nil {
			if err := s.unavailableTiming(ctx, c, id, err.Error()); err != nil {
				return err
			}
			continue
		}
		if c.ServerTimings == nil {
			c.ServerTimings = map[string]evalharness.CallTiming{}
		}
		c.ServerTimings[hashBytes([]byte(id))] = result
		for _, span := range pair.mcp.Intervals {
			switch span.Stage {
			case "embedding_http", "rerank_http", "assessment_http", "provider_wait", "provider_admission", "backoff", "evidence_recall.fusion", "evidence_recall.selection", "space_merge":
				observation := evalharness.StageObservation{Stage: span.Stage, ElapsedUS: &span.Duration, Failed: span.Outcome != "success"}
				if span.Exchange != "" {
					observation.Exchange = hashBytes([]byte(span.Exchange))
				}
				c.RecordStage(id, observation)
			}
		}
		pair.sql = nil
		pair.mcp = nil
		server := struct {
			evalharness.CallTiming
			ClientUS *int64 `json:"client_us"`
		}{CallTiming: result}
		if err := c.EmitContext(ctx, "eval_call_timing", map[string]any{"correlation_id": id, "clock": "server_monotonic", "version": 1, "timing": server}); err != nil {
			return err
		}
	}
	return nil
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

func (p *callRecords) partition() (evalharness.CallTiming, error) {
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
	for _, span := range r.Intervals {
		if span.Stage == "" || span.Outcome == "" || span.Offset < 0 || span.Duration < 0 || span.Offset > r.Elapsed || span.Duration > r.Elapsed-span.Offset {
			return t, errors.New("invalid_mcp_interval")
		}
		var kind intervalKind
		switch span.Stage {
		case "embedding_http", "assessment_http":
			kind = embedding
			if span.Stage == "assessment_http" {
				kind = assessment
			}
			t.ProviderAttempts++
		case "rerank_http":
			kind = reranking
			t.ProviderAttempts++
		case "provider_wait", "provider_admission":
			kind = providerWait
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
