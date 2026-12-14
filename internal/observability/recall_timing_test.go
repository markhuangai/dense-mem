package observability

import (
	"bytes"
	"github.com/stretchr/testify/require"
	"log/slog"
	"testing"
)

func TestRecallLocalTimingWithoutTelemetry(t *testing.T) {
	ctx, timing := WithReadTimings(t.Context())
	scoped, stage := StartReadStage(ctx, ReadOperationEvidenceRecall, ReadStageFullText)
	require.True(t, stage.Active())
	RecordReadSQLStatement(scoped)
	stage.Finish(nil, 1)
	require.Equal(t, 1, timing.Statements())
	snapshot := timing.Durations()
	require.Len(t, snapshot, 1)
	clear(snapshot)
	require.Len(t, timing.Durations(), 1)
}

func TestRecallLocalConsoleLevels(t *testing.T) {
	for _, level := range []slog.Level{LevelTrace, slog.LevelDebug, slog.LevelInfo} {
		var out bytes.Buffer
		protector := NewCredentialProtector("fixture-credential-value")
		logger := NewConsoleWithProtector(level, protector, &out)
		LogDiagnosticBody(t.Context(), logger.ContextSlog(), protector, "recall_ranked_candidates", []byte(`{"query":{"secret":"admitted phrase","value":"fixture-credential-value"}}`), 1<<20)
		require.NotContains(t, out.String(), "fixture-credential-value")
		if level <= slog.LevelDebug {
			require.Contains(t, out.String(), "admitted phrase")
		} else {
			require.Empty(t, out.String())
		}
	}
}
