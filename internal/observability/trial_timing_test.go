package observability

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRecallTrialTimingSeparateStatementLimit(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
		var out bytes.Buffer
		logger := NewConsoleWithProtector(level, NewCredentialProtector(), &out)
		sink := &recordingLogSink{}
		require.NoError(t, logger.AttachSink(sink))
		start := time.Now()
		ctx, call := NewMCPObserver([]string{"recall_memory"}, nil, nil).Start(t.Context(), "recall_memory", start, logger.ContextSlog())
		for range MaxSQLIntervals + 1 {
			RecordSQLInterval(ctx, start, time.Now())
		}
		for range maxMCPIntervals + 1 {
			StartMCPStage(ctx, "join").Finish(nil)
		}
		call.Finish(ctx, time.Now(), "success")
		require.Empty(t, sink.records)
		if level == slog.LevelInfo {
			require.Empty(t, out.String())
			continue
		}
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		require.Len(t, lines, 2)
		for i, line := range lines {
			var r struct {
				Message    string        `json:"msg"`
				SQL        [][2]int64    `json:"sql_offsets_us"`
				Omitted    int           `json:"omitted"`
				SQLOmitted int           `json:"sql_omitted"`
				Intervals  []mcpInterval `json:"intervals"`
			}
			require.NoError(t, json.Unmarshal([]byte(line), &r))
			require.Equal(t, 1, r.SQLOmitted)
			if i == 0 {
				require.Equal(t, "eval_sql_intervals", r.Message)
				require.Len(t, r.SQL, MaxSQLIntervals)
			} else {
				require.Equal(t, "mcp_tool_timing", r.Message)
				require.Len(t, r.Intervals, maxMCPIntervals)
				require.Equal(t, 1, r.Omitted)
			}
		}
	}
}

func TestRecallHopBoundedTimingCapacity(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		var out bytes.Buffer
		logger := NewConsoleWithProtector(slog.LevelDebug, NewCredentialProtector(), &out)
		start := time.Now()
		ctx, call := NewMCPObserver([]string{"recall_memory"}, nil, nil).Start(t.Context(), "recall_memory", start, logger.ContextSlog())
		intervals, statements := maxMCPIntervals, MaxSQLIntervals
		if enabled {
			EnableRecallHopTiming(ctx)
			intervals, statements = MaxRecallHopIntervals, MaxRecallHopSQLIntervals
		}
		for range intervals + 1 {
			StartMCPStage(ctx, "hop_assessment").Finish(nil)
		}
		for range statements + 1 {
			RecordSQLInterval(ctx, start, time.Now())
		}
		require.Len(t, call.intervals, intervals)
		require.Len(t, call.statements, statements)
		require.Equal(t, 1, call.omitted)
		require.Equal(t, 1, call.sqlOmitted)
		call.Finish(ctx, time.Now(), "success")
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		require.Len(t, lines, 2)
		var sql struct {
			Rows [][2]int64 `json:"sql_offsets_us"`
		}
		var stages struct {
			Rows []mcpInterval `json:"intervals"`
		}
		require.Less(t, len(lines[0]), 1<<20)
		require.Less(t, len(lines[1]), 1<<20)
		require.NoError(t, json.Unmarshal([]byte(lines[0]), &sql))
		require.Len(t, sql.Rows, statements)
		require.NoError(t, json.Unmarshal([]byte(lines[1]), &stages))
		require.Len(t, stages.Rows, intervals)
	}
}
