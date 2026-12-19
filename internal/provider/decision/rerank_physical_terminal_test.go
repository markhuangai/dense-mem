package decisionprovider

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"github.com/stretchr/testify/require"
)

func TestRerankProviderEmitsExactPrivatePhysicalAndTaskWindows(t *testing.T) {
	for _, test := range []struct {
		name, reason, disposition, httpResult, taskResult string
		status                                            int
	}{
		{"answered with HTTP error", "http_5xx", observability.DecisionHTTPComplete, "error", "error", 503},
		{"cancel after dispatch", "canceled", observability.DecisionHTTPNoResponse, "cancellation", "cancellation", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			var cancel context.CancelFunc
			p, ctx, req, out, log := trialFixture(t, rerankwire.PhaseAssessment, slog.LevelDebug, decisionRoundTripper(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				if test.status == 0 {
					cancel()
					return nil, r.Context().Err()
				}
				return trialFixtureResponse(test.status, `{"error":"synthetic fixture"}`), nil
			}))
			ctx, cancel = context.WithCancel(ctx)
			defer cancel()
			exact, ok := rerankwire.TaskFromContext(ctx)
			require.True(t, ok)
			ctx, mcp := observability.NewMCPObserver([]string{"recall_memory"}, nil, nil).Start(ctx, "recall_memory", time.Now(), log)
			_, err := p.Decide(ctx, req)
			require.Error(t, err)
			mcp.Finish(ctx, time.Now(), "tool_error")
			type clock struct {
				Stage, Outcome string
				Exchange       string                           `json:"exchange_id"`
				Offset         int64                            `json:"offset_us"`
				Duration       int64                            `json:"duration_us"`
				HTTP           *observability.DecisionHTTPProof `json:"decision_http"`
				TaskBinding    string                           `json:"decision_task_sha256"`
			}
			var messages, completions, taskCompletions int
			var spans []clock
			var exchange rerankwire.ExchangeReceipt
			var terminal EvaluationTaskTerminal
			d := json.NewDecoder(bytes.NewReader(out.Bytes()))
			for d.More() {
				var row struct {
					Message   string                      `json:"msg"`
					Exchange  *rerankwire.ExchangeReceipt `json:"decision_receipt"`
					Terminal  *EvaluationTaskTerminal     `json:"decision_task_terminal"`
					Intervals []clock                     `json:"intervals"`
					Binding   string                      `json:"decision_binding_sha256"`
				}
				require.NoError(t, d.Decode(&row))
				switch row.Message {
				case rerankwire.DecisionExchangeEvent:
					require.NotNil(t, row.Exchange)
					exchange = *row.Exchange
					completions++
				case "decision.task.completed":
					require.NotNil(t, row.Terminal)
					terminal = *row.Terminal
					taskCompletions++
				case "mcp_tool_timing":
					spans = row.Intervals
				case rerankwire.DecisionPayloadEvent:
					require.Len(t, row.Binding, 64)
					messages++
				}
			}
			require.Positive(t, messages)
			require.Equal(t, 1, completions)
			require.Equal(t, 1, taskCompletions)
			require.Equal(t, exact, terminal.Task)
			require.Equal(t, test.reason, terminal.Reason)
			require.Equal(t, "failed", terminal.Outcome)
			require.Equal(t, 1, terminal.BatchCount)
			require.Equal(t, 1, terminal.StartedWaves)
			require.Equal(t, 1, terminal.ReceiptCount)
			require.Equal(t, 1, terminal.DispatchedCount)
			require.Equal(t, test.status, exchange.Status)
			var physicalCount, taskCount int
			for _, s := range spans {
				switch s.Stage {
				case "assessment_http":
					physicalCount++
					require.Equal(t, exchange.ExchangeID, s.Exchange)
					require.Equal(t, exchange.ElapsedUS, s.Duration)
					require.Equal(t, test.httpResult, s.Outcome)
					require.NotNil(t, s.HTTP)
					require.Equal(t, test.status, s.HTTP.Status)
					require.Equal(t, test.disposition, s.HTTP.Disposition)
					require.Equal(t, EvaluationDecisionBinding(exact, exchange.ExchangeID, exchange.Batch, exchange.Attempt, exchange.Groups), s.HTTP.BindingSHA256)
				case "decision_task":
					taskCount++
					require.Empty(t, s.Exchange)
					require.Nil(t, s.HTTP)
					require.Equal(t, terminal.ElapsedUS, s.Duration)
					require.Equal(t, test.taskResult, s.Outcome)
					require.Equal(t, EvaluationDecisionTaskBinding(exact), s.TaskBinding)
				}
			}
			require.Equal(t, 1, physicalCount)
			require.Equal(t, 1, taskCount)
			require.NotContains(t, out.String(), syntheticDecisionKey)
		})
	}
}
