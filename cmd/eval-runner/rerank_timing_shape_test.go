package main

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	h "github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/stretchr/testify/require"
)

func TestRerankProtectedTimingDistinguishesMeasuredZeroFromLoss(t *testing.T) {
	changes := []struct {
		name   string
		mutate func(map[string]any)
		gap    bool
	}{
		{name: "observed zeros"},
		{name: "missing omitted", mutate: func(f map[string]any) { delete(f, "omitted") }, gap: true},
		{name: "null sql_omitted", mutate: func(f map[string]any) { f["sql_omitted"] = nil }, gap: true},
		{name: "missing elapsed", mutate: func(f map[string]any) { delete(f, "elapsed_us") }, gap: true},
		{name: "missing interval duration", mutate: func(f map[string]any) {
			delete(f["intervals"].([]map[string]any)[0], "duration_us")
		}, gap: true},
		{name: "null interval duration", mutate: func(f map[string]any) {
			f["intervals"].([]map[string]any)[0]["duration_us"] = nil
		}, gap: true},
	}
	for _, c := range changes {
		t.Run(c.name, func(t *testing.T) {
			r, _, _ := makeRerankTimingRoster()
			logs := r.trialLogs
			capture := h.NewConsoleCapture(&bytes.Buffer{}, nil, h.NewRunnerCredentialProtector("synthetic_key"), "timing-fixture")
			id := uuid.NewString()
			f := map[string]any{"timing_version": 1, "clock": "server_monotonic", "correlation_id": id, "tool": "recall_memory",
				"team_id": logs.scope.TeamID, "profile_id": logs.scope.OwnerID, "credential_id": logs.scope.CredentialID,
				"statements": 1, "sql_omitted": 0, "omitted": 0, "elapsed_us": 0, "interval_count": 1,
				"application_outcome": "success", "intervals": []map[string]any{{"stage": "invoke", "outcome": "success", "offset_us": 0, "duration_us": 0}}}
			if c.mutate != nil {
				c.mutate(f)
			}
			raw, err := json.Marshal(f)
			require.NoError(t, err)
			require.NoError(t, logs.captureTiming(t.Context(), capture, "mcp_tool_timing", raw))
			p := logs.calls[id]
			require.NotNil(t, p)
			require.Equal(t, c.gap, p.unavailable)
			require.Nil(t, capture.FirstFailure())
			if c.gap {
				require.Nil(t, p.mcp)
			} else {
				require.NotNil(t, p.mcp)
				require.Zero(t, p.mcp.Omitted)
				require.Zero(t, p.mcp.SQLOmitted)
				require.Zero(t, p.mcp.Intervals[0].Duration)
			}
		})
	}
}

func TestRerankPrivateTimingDirectionsRetainScopeAndChannelIdentity(t *testing.T) {
	r, _, _ := makeRerankTimingRoster()
	logs := r.trialLogs
	logs.calls = nil
	capture := h.NewConsoleCapture(&bytes.Buffer{}, nil, h.NewRunnerCredentialProtector("synthetic_key"), "timing-fixture")
	id := uuid.NewString()
	fields := func(call string) map[string]any {
		return map[string]any{"timing_version": 1, "clock": "server_monotonic", "correlation_id": call, "tool": "recall_memory",
			"team_id": logs.scope.TeamID, "profile_id": logs.scope.OwnerID, "credential_id": logs.scope.CredentialID,
			"statements": 1, "sql_omitted": 0, "omitted": 0, "elapsed_us": 100, "interval_count": 1,
			"application_outcome": "success", "intervals": []map[string]any{{"stage": "invoke", "outcome": "success", "offset_us": 10, "duration_us": 5}}}
	}
	take := func(event string, f map[string]any) error {
		return logs.captureRerankTiming(t.Context(), capture, event, encodeRerankFixture(t, f))
	}
	sql := func(call string) map[string]any {
		f := fields(call)
		delete(f, "intervals")
		f["interval_count"] = 0
		f["sql_offsets_us"] = [][]int64{{10, 15}}
		return f
	}
	unsupported := fields(uuid.NewString())
	unsupported["tool"] = "list_evidence"
	require.NoError(t, take("mcp_tool_timing", unsupported))
	require.Empty(t, logs.calls, "non-Recall/Trace traffic does not claim an evaluation clock")
	require.NoError(t, take("mcp_tool_timing", fields(id)))
	f := sql(id)
	f["tool"] = "trace_memory"
	require.ErrorContains(t, take("eval_sql_intervals", f), "conflicting_rerank_timing_scope")
	require.NotNil(t, logs.calls[id].mcp, "the conflicting scope is rejected before it changes the authenticated clock")
	f = fields(uuid.NewString())
	f["PROFILE_ID"] = f["profile_id"]
	delete(f, "profile_id")
	require.ErrorContains(t, take("mcp_tool_timing", f), "invalid_or_mixed_rerank_timing_scope")

	newID := uuid.NewString()
	require.NoError(t, take("mcp_tool_timing", fields(newID)))
	f = sql(newID)
	f["statements"] = 2
	f["sql_offsets_us"] = [][]int64{{10, 15}, {30, 35}}
	require.NoError(t, take("eval_sql_intervals", f), "authenticated incoherent counters cause a local coverage gap")
	require.True(t, logs.calls[newID].unavailable)
	require.Nil(t, logs.calls[newID].mcp)
	require.NotNil(t, logs.calls[newID].rerankClock, "the retired authenticated interval still excludes a contradictory physical match")

	lost := uuid.NewString()
	f = fields(lost)
	delete(f, "elapsed_us")
	require.NoError(t, take("mcp_tool_timing", f))
	require.NoError(t, take("eval_sql_intervals", sql(lost)))
	require.True(t, logs.calls[lost].unavailable, "late SQL never supplies a missing whole-call envelope")
	require.Nil(t, logs.calls[lost].sql)
}
