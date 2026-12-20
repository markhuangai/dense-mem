package main

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"strings"

	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	"github.com/markhuangai/dense-mem/internal/observability"
)

func (s *searchLogs) ownsRerankTiming(id string, i callIdentity) bool {
	return timingCorrelation(id) != "" && i.Correlation == id &&
		i.Team != "" && i.Team == s.scope.TeamID && i.Profile != "" && i.Profile == s.scope.OwnerID &&
		i.Credential != "" && i.Credential == s.scope.CredentialID &&
		(i.Tool == "recall_memory" || i.Tool == "trace_memory")
}

func rerankTimingScopeFields(line []byte) map[string]json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(line, &fields) != nil {
		return nil
	}
	for key := range fields {
		switch lower := strings.ToLower(key); lower {
		case "correlation_id", "team_id", "profile_id", "credential_id", "tool", "timing_version", "clock", "statements", "sql_omitted", "interval_count", "elapsed_us", "application_outcome", "intervals", "omitted", "sql_offsets_us":
			if key != lower {
				return nil
			}
		}
	}
	for _, key := range []string{"correlation_id", "team_id", "profile_id", "credential_id", "tool"} {
		var s string
		if json.Unmarshal(fields[key], &s) != nil || s == "" {
			return nil
		}
	}
	return fields
}

func presentTimingInt(v json.RawMessage) bool {
	var n int64
	return len(v) > 0 && string(v) != "null" && json.Unmarshal(v, &n) == nil
}

func exactRerankRuntimeTiming(fields map[string]json.RawMessage, sql bool) bool {
	for _, key := range []string{"timing_version", "statements", "sql_omitted"} {
		if !presentTimingInt(fields[key]) {
			return false
		}
	}
	if sql {
		var offsets [][]json.RawMessage
		if json.Unmarshal(fields["sql_offsets_us"], &offsets) != nil || offsets == nil {
			return false
		}
		for _, pair := range offsets {
			if len(pair) != 2 || !presentTimingInt(pair[0]) || !presentTimingInt(pair[1]) {
				return false
			}
		}
		return true
	}
	for _, key := range []string{"interval_count", "elapsed_us", "omitted"} {
		if !presentTimingInt(fields[key]) {
			return false
		}
	}
	var intervals []json.RawMessage
	if json.Unmarshal(fields["intervals"], &intervals) != nil || intervals == nil {
		return false
	}
	for _, raw := range intervals {
		var span stageInterval
		if jsonstrict.Decode(bytes.NewReader(raw), &span, 1<<20) != nil {
			return false
		}
		expected, err := json.Marshal(span)
		if err != nil || !evalharness.ExactRerankJSONShape(raw, expected) {
			return false
		}
	}
	return true
}

func (s *searchLogs) captureRerankTiming(ctx context.Context, c *evalharness.Capture, event string, line []byte) error {
	var record timingRecord
	err := json.Unmarshal(line, &record)
	i := record.callIdentity
	if err == nil && i.Tool != "recall_memory" && i.Tool != "trace_memory" {
		return nil
	}
	id := i.Correlation
	fields := rerankTimingScopeFields(line)
	if fields == nil || !s.ownsRerankTiming(id, i) || jsonstrict.RejectDuplicateFields(line) != nil {
		return s.invalidTiming(id, "", "invalid_or_mixed_rerank_timing_scope")
	}
	p := s.calls[id]
	if p == nil {
		if len(s.calls) >= maxTimingCalls {
			return s.invalidTiming(id, "", "timing_call_limit")
		}
		if s.calls == nil {
			s.calls = map[string]*callRecords{}
		}
		p = &callRecords{identity: i}
		if s.replay != nil {
			p.decision = s.replay.rerank
		}
		s.calls[id] = p
	} else if p.identity.Tool != i.Tool || !s.ownsRerankTiming(id, p.identity) {
		return s.invalidTiming(id, "", "conflicting_rerank_timing_scope")
	}
	sql := event == "eval_sql_intervals"
	if sql && p.sawSQL || !sql && p.sawMCP {
		return s.invalidTiming(id, "", "duplicate_rerank_timing_group")
	}
	if sql {
		p.sawSQL = true
	} else {
		p.sawMCP = true
	}
	if sql && p.unavailable {
		return nil
	}
	maxIntervals, maxSQL := 64, observability.MaxSQLIntervals
	if i.Tool == "recall_memory" {
		maxIntervals, maxSQL = observability.MaxRecallHopIntervals, observability.MaxRecallHopSQLIntervals
	}
	if err != nil || !exactRerankRuntimeTiming(fields, sql) || i.Version != 1 || i.Clock != "server_monotonic" ||
		i.Statements < 0 || i.Statements > maxSQL || len(record.SQL) > maxSQL || len(record.Intervals) > maxIntervals ||
		sql && (len(record.SQL) != i.Statements || i.Statements == 0 || len(record.Intervals) != 0) ||
		!sql && (len(record.SQL) != 0 || record.Count != len(record.Intervals)) {
		return s.unavailableTiming(ctx, c, id, "unavailable_rerank_timing_body")
	}
	if !sql {
		// An otherwise closed MCP envelope still names competing physical
		// IDs when an unrelated SQL receipt has already failed locally.
		p.rerankClock = &record
	}
	if i != p.identity {
		return s.unavailableTiming(ctx, c, id, "unavailable_rerank_timing_body")
	}
	if p.unavailable {
		return nil
	}
	if sql {
		p.sql = record.SQL
	} else {
		p.mcp = &record
	}
	return c.EmitContext(ctx, event, record)
}

// A failed SDK transport without an echoed ID claims no server record.
func (s *searchLogs) claimRerankCalls(o evalharness.Observation, records map[string]*callRecords, seen map[string]bool) error {
	if len(o.Hosts) != 1 || len(o.Hosts[0].Calls) < 1 || len(o.Hosts[0].Calls) > 8 ||
		o.Initial.Tool != "recall_memory" || o.Hosts[0].Calls[0].Tool != o.Initial.Tool ||
		o.Hosts[0].Calls[0].CorrelationID != o.Initial.CorrelationID || o.Hosts[0].Calls[0].Error != o.Initial.Error {
		return errDecisionProof
	}
	for _, call := range o.Hosts[0].Calls {
		id := call.CorrelationID
		if call.Tool != "recall_memory" && call.Tool != "trace_memory" {
			return errDecisionProof
		}
		if id == "" && call.Error != "" {
			continue
		}
		if timingCorrelation(id) == "" || seen[id] {
			return errDecisionProof
		}
		if p, ok := records[id]; ok && (p == nil || !s.ownsRerankTiming(id, p.identity) || p.identity.Tool != call.Tool ||
			p.measured != nil && p.measured.Tool != call.Tool) {
			return errDecisionProof
		}
		seen[id] = true
	}
	return nil
}

// Keep only independently verified leading calls when the complete join is
// unavailable. Retire all authenticated claims, but never a foreign record.
func (s *searchLogs) joinRerankTiming(o evalharness.Observation, records map[string]*callRecords, consume bool) (evalharness.TrialTiming, bool, error) {
	var t evalharness.TrialTiming
	if err := s.claimRerankCalls(o, records, map[string]bool{}); err != nil {
		return t, false, err
	}
	host := o.Hosts[0]
	t.Version, t.ReaderWaitTiming = 2, host.ReaderWait
	missing := false
	for _, call := range host.Calls {
		id := call.CorrelationID
		p := records[id]
		if consume && p != nil {
			delete(records, id)
		}
		if p == nil || p.unavailable || p.measured == nil || math.IsNaN(call.ElapsedMS) ||
			math.IsInf(call.ElapsedMS, 0) || call.ElapsedMS < 0 || call.ElapsedMS > 21600000 {
			missing = true
		}
		if missing {
			continue
		}
		row := *p.measured
		row.ClientUS = int64(call.ElapsedMS * 1000)
		row.Successful = row.Successful && call.Error == ""
		if consume && s.capture != nil && s.capture.Logger != nil {
			s.capture.Logger.Debug("eval_call_timing", "run_id", s.capture.RunID, "question_id", o.QuestionID, "policy", host.Policy, "call_index", len(t.Calls), "successful", row.Successful,
				"client_us", row.ClientUS, "server_us", row.ServerUS, "rerank_http_us", row.Rerank, "assessment_http_us", row.Assessment, "embedding_http_us", row.Embedding,
				"reader_http_us", t.HTTPUS, "reader_queue_us", t.QueueUS, "reader_backoff_us", t.BackoffUS, "reader_retries", t.Retries, "reader_timeouts", t.Timeouts)
		}
		t.Calls = append(t.Calls, row)
	}
	return t, missing || t.Attempts != len(host.Attempts), nil
}
