package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	h "github.com/markhuangai/dense-mem/internal/evalharness"
	w "github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"github.com/stretchr/testify/require"
)

func makeRerankTimingRoster() (*retrievalReplay, h.Report, []string) {
	m := h.Manifest{Version: 4, TrialIdentity: h.TrialIdentity{RecallTrial: "rerank", ReaderPolicy: "multi_turn"},
		RunID: "timing-fixture", Strategy: "ordinary", Condition: "off"}
	questions := []h.Question{{ID: "synthetic:0"}, {ID: "synthetic:1"}}
	r := newRetrievalReplay(m, questions)
	r.seed = &h.RetrievalSeed{Scope: h.Scope{TeamID: uuid.NewString(), OwnerID: uuid.NewString(), CredentialID: uuid.NewString()}}
	r.rerank.ownedSettings = "verified-fixture-revision"
	r.trialLogs = &searchLogs{scope: r.seed.Scope, replay: r, rerank: true, split: true, calls: map[string]*callRecords{}}
	ids := []string{uuid.NewString(), uuid.NewString(), uuid.NewString()}
	calls := make([]h.MemoryCall, 0, len(ids))
	for _, id := range ids {
		calls = append(calls, h.MemoryCall{CorrelationID: id, Tool: "recall_memory", ElapsedMS: 3})
		r.trialLogs.calls[id] = &callRecords{identity: callIdentity{Correlation: id, Tool: "recall_memory", Team: r.seed.Scope.TeamID,
			Credential: r.seed.Scope.CredentialID, Profile: r.seed.Scope.OwnerID}, measured: &h.CallTiming{
			Tool: "recall_memory", Successful: true, ServerUS: 2000, Residual: 2000, Statements: 1,
		}}
	}
	r.trialLogs.calls[ids[1]].unavailable = true
	r.trialLogs.calls[ids[1]].measured = nil
	failed := h.MemoryCall{Tool: "recall_memory", Error: "fixture SDK transport failure"}
	report := h.NewReport(m, 2, 2)
	report.Identity.CanonicalHash = strings.Repeat("a", 64)
	report.Identity.MappingHash = strings.Repeat("b", 64)
	for i, row := range [][]h.MemoryCall{calls, {failed}} {
		id := questions[i].ID
		o := &h.Observation{QuestionID: id, Condition: "off", Initial: row[0], Hosts: []h.HostResult{{Policy: "multi_turn", Calls: row}}}
		in := replayInitial{Question: id, Condition: "off", Correlation: row[0].CorrelationID}
		in.Call.Error, in.Call.Tool = row[0].Error, row[0].Tool
		r.initial[id] = in
		score := h.CaseScore{QuestionID: id, Policy: "multi_turn", Condition: "off", InitialMS: row[0].ElapsedMS, MemoryCalls: len(row),
			TrialObservation: o, TrialOutcome: &h.TrialOutcome{Version: 1}}
		if i == 1 {
			score.TrialOutcome.Failure = "initial_recall"
		}
		report.Scores = append(report.Scores, score)
	}
	return r, report, ids
}

func TestRerankTimingGapRetiresAllClaimsAndEmitsSanitizedRoster(t *testing.T) {
	r, report, ids := makeRerankTimingRoster()
	timing, gap, err := r.trialLogs.joinRerankTiming(*report.Scores[0].TrialObservation, r.trialLogs.calls, false)
	require.NoError(t, err)
	require.True(t, gap)
	require.Len(t, timing.Calls, 1)
	require.Len(t, r.trialLogs.calls, 3, "read-only lookup never consumes claims")
	events := 0
	err = r.finishRerank(t.Context(), report, func(event string, value any) error {
		events++
		require.Equal(t, w.SummaryEvent, event)
		out, e := json.Marshal(value)
		require.NoError(t, e)
		require.Contains(t, string(out), "\"questions\":2")
		require.Contains(t, string(out), "\"timing_unavailable\":1")
		require.Contains(t, string(out), "\"initial_recall_failed\":1")
		for _, id := range ids {
			require.NotContains(t, string(out), id)
		}
		return nil
	})
	require.ErrorContains(t, err, "unavailable_rerank_proof_for_committed_questions")
	require.Equal(t, 1, events)
	require.Empty(t, r.trialLogs.calls)
	require.Equal(t, "timing_unavailable", report.Scores[0].RerankUnavailable)
	require.Nil(t, report.Scores[0].Timing)
	require.Equal(t, "initial_recall_failed", report.Scores[1].RerankUnavailable)
}

func TestRerankTimingCannotRetireForeignDuplicateOrWrongScope(t *testing.T) {
	for _, variant := range []string{"orphan", "duplicate", "scope", "tool"} {
		t.Run(variant, func(t *testing.T) {
			r, report, ids := makeRerankTimingRoster()
			switch variant {
			case "orphan":
				id := uuid.NewString()
				orphan := *r.trialLogs.calls[ids[0]]
				orphan.identity.Correlation = id
				r.trialLogs.calls[id] = &orphan
			case "duplicate":
				report.Scores[0].TrialObservation.Hosts[0].Calls[2].CorrelationID = ids[0]
			case "scope":
				r.trialLogs.calls[ids[2]].identity.Profile = uuid.NewString()
			case "tool":
				r.trialLogs.calls[ids[2]].identity.Tool = "trace_memory"
			}
			before := len(r.trialLogs.calls)
			err := r.finishRerank(t.Context(), report, func(string, any) error {
				t.Fatal("an invalid ownership roster must not emit a summarized cell")
				return nil
			})
			require.ErrorIs(t, err, errDecisionProof)
			require.Len(t, r.trialLogs.calls, before)
			require.Empty(t, report.Scores[0].RerankUnavailable)
		})
	}
}

func TestRerankTimingLocalBodyLossDoesNotSuppressStoppedReplay(t *testing.T) {
	r, _, _ := makeRerankTimingRoster()
	logs := r.trialLogs
	capture := h.NewConsoleCapture(&bytes.Buffer{}, nil, h.NewRunnerCredentialProtector("synthetic_key"), "timing-fixture")
	i := callIdentity{Version: 1, Clock: "server_monotonic", Correlation: uuid.NewString(), Tool: "recall_memory",
		Team: logs.scope.TeamID, Profile: logs.scope.OwnerID, Credential: logs.scope.CredentialID, Statements: 1}
	line, err := json.Marshal(timingRecord{callIdentity: i, Count: 1})
	require.NoError(t, err)
	require.NoError(t, logs.captureTiming(t.Context(), capture, "mcp_tool_timing", line))
	require.True(t, logs.calls[i.Correlation].unavailable)
	require.Nil(t, capture.FirstFailure(), "authenticated local timing loss must leave sanitized replay enabled")
	err = logs.captureTiming(t.Context(), capture, "mcp_tool_timing", line)
	require.ErrorContains(t, err, "duplicate_rerank_timing_group")
}

func TestRetiredRerankClockCannotHideRivalEmbeddingExchange(t *testing.T) {
	for _, retireFirst := range []bool{false, true} {
		name := "sql_loss_after_mcp"
		if retireFirst {
			name = "sql_loss_before_mcp"
		}
		t.Run(name, func(t *testing.T) {
			r, _, _ := makeRerankTimingRoster()
			logs := r.trialLogs
			logs.calls = nil
			capture := h.NewConsoleCapture(&bytes.Buffer{}, nil, h.NewRunnerCredentialProtector("synthetic_key"), "timing-fixture")
			rc := func() callIdentity {
				return callIdentity{Version: 1, Clock: "server_monotonic", Correlation: uuid.NewString(), Tool: "recall_memory",
					Team: logs.scope.TeamID, Profile: logs.scope.OwnerID, Credential: logs.scope.CredentialID, Statements: 1}
			}
			first, lost := rc(), rc()
			shared, intact := uuid.NewString(), uuid.NewString()
			read := func(event string, r timingRecord) {
				t.Helper()
				data, err := json.Marshal(r)
				require.NoError(t, err)
				require.NoError(t, logs.captureRerankTiming(t.Context(), capture, event, data))
			}
			mcp := func(id callIdentity, exchanges ...string) timingRecord {
				clock := timingRecord{callIdentity: id, Count: len(exchanges), Elapsed: 100, Outcome: "success"}
				for _, ex := range exchanges {
					clock.Intervals = append(clock.Intervals, stageInterval{
						Stage: "embedding_http", Outcome: "success", Exchange: ex, Offset: 1, Duration: 5})
				}
				return clock
			}
			read("mcp_tool_timing", mcp(first, shared, intact))
			if retireFirst {
				read("eval_sql_intervals", timingRecord{callIdentity: lost}) // no SQL offsets
			}
			read("mcp_tool_timing", mcp(lost, shared))
			if !retireFirst {
				read("eval_sql_intervals", timingRecord{callIdentity: lost})
			}
			require.True(t, logs.calls[lost.Correlation].unavailable)
			require.Nil(t, logs.calls[lost.Correlation].mcp)
			require.NotNil(t, logs.calls[lost.Correlation].rerankClock)
			h := &rerankWireHeader{correlation: first.Correlation}
			clocks := logs.indexRerankEmbeddingClocks(map[string]*rerankWireHeader{shared: h, intact: h})
			require.Empty(t, clocks[shared].correlation, "a rival still voids the claimed physical identity")
			require.Equal(t, first.Correlation, clocks[intact].correlation, "the independently unambiguous sibling remains attested")
		})
	}
}
