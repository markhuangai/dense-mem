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
