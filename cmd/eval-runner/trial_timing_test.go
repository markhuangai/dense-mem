package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/stretchr/testify/require"
)

func TestRecallTrialTimingUnionAndResidual(t *testing.T) {
	p := &callRecords{sql: [][]int64{{0, 70000}, {1000, 3000}}, mcp: &timingRecord{
		callIdentity: callIdentity{Statements: 2, Tool: "recall_memory"}, Outcome: "success", Elapsed: 100000,
		Intervals: []stageInterval{{Stage: "embedding_http", Outcome: "success", Offset: 20000, Duration: 80000}, {Stage: "invoke", Outcome: "success", Duration: 100000}},
	}}
	r, err := p.partition(nil, false)
	require.NoError(t, err)
	require.EqualValues(t, 20000, r.SQLOnly)
	require.EqualValues(t, 30000, r.ProviderOnly)
	require.EqualValues(t, 50000, r.Overlap)
	require.EqualValues(t, 100000, r.SQLOnly+r.ProviderOnly+r.Overlap)
	require.Zero(t, r.Application)
	p.mcp.Elapsed = 130000
	p.mcp.Intervals = append(p.mcp.Intervals, stageInterval{Stage: "backoff", Outcome: "success", Offset: 97000, Duration: 8000}, stageInterval{Stage: "provider_wait", Outcome: "success", Offset: 104000, Duration: 11000}, stageInterval{Stage: "evidence_recall.selection", Outcome: "success", Offset: 115000, Duration: 10000})
	r, err = p.partition(nil, false)
	require.NoError(t, err)
	require.EqualValues(t, 5000, r.Backoff)
	require.EqualValues(t, 10000, r.Queue)
	require.EqualValues(t, 10000, r.Application)
	require.EqualValues(t, 5000, r.Residual)
	p.mcp.Omitted = 1
	_, err = p.partition(nil, false)
	require.ErrorContains(t, err, "overflow")
	p.mcp.Omitted = 0
	p.sql[0][1] = 130001
	_, err = p.partition(nil, false)
	require.ErrorContains(t, err, "invalid_sql_interval")
}

type timingTransport func(*http.Request) (*http.Response, error)

func (f timingTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRecallTrialTimingProtectedSinkLateSQLAndLoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const admitted = "This exact phrase is admitted.  "
		var raw bytes.Buffer
		key := uuid.New()
		id := uuid.NewString()
		a := requestctx.Actor{TeamID: uuid.New(), OwnerID: uuid.New(), CredentialID: &key}
		ctx := correlation.WithID(requestctx.WithActor(t.Context(), a), id)
		protector := evalharness.NewRunnerCredentialProtector(runtimeLogKeyCanary)
		logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &raw)
		start := time.Now()
		ctx, call := observability.NewMCPObserver([]string{"recall_memory"}, nil, nil).Start(ctx, "recall_memory", start, logger.ContextSlog())
		for _, name := range []string{"decode", "validation", "provider_wait"} {
			observability.StartMCPStage(ctx, name).Finish(nil)
		}
		invoke := observability.StartMCPStage(ctx, "invoke")
		attempt := observability.StartMCPStage(ctx, "provider_attempt")
		upstream := observability.DiagnosticHTTPClient(&http.Client{Transport: timingTransport(func(*http.Request) (*http.Response, error) {
			time.Sleep(70 * time.Millisecond)
			return &http.Response{StatusCode: 200, ContentLength: -1, Body: io.NopCloser(strings.NewReader(`{"usage":{"prompt_tokens":1,"completion_tokens":0,"total_tokens":1}}`))}, nil
		})}, logger.ContextSlog(), protector)
		time.Sleep(20 * time.Millisecond)
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://fixture/embeddings", strings.NewReader(`{"input":["`+admitted+`"],"other":"`+runtimeLogKeyCanary+`"}`))
		require.NoError(t, err)
		response, err := upstream.Do(request)
		require.NoError(t, err)
		observability.RecordSQLInterval(ctx, start, start.Add(70*time.Millisecond))
		time.Sleep(10 * time.Millisecond)
		_, err = io.ReadAll(response.Body)
		require.NoError(t, err)
		time.Sleep(3 * time.Millisecond)
		require.NoError(t, response.Body.Close())
		attempt.Finish(nil)
		_, fusionStage := observability.StartReadStage(ctx, observability.ReadOperationEvidenceRecall, observability.ReadStageFusion)
		fusionStage.Finish(nil, 1)
		invoke.Finish(nil)
		observability.StartMCPStage(ctx, "encode").Finish(nil)
		call.Finish(ctx, time.Now(), "success")
		require.NotContains(t, raw.String(), runtimeLogKeyCanary)
		lines := strings.Split(strings.TrimSpace(raw.String()), "\n")
		var ordered, sql string
		for i := len(lines) - 1; i >= 0; i-- {
			if strings.Contains(lines[i], "eval_sql_intervals") {
				sql = lines[i] + "\n"
				continue
			}
			ordered += lines[i] + "\n"
		}
		require.NotEmpty(t, sql)
		for _, tc := range []struct{ input, reason string }{
			{ordered + sql, ""},
			{ordered, "missing_sql_intervals"},
			{ordered + sql + sql, "duplicate_or_inconsistent_sql_group"},
		} {
			var output bytes.Buffer
			logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &output)
			capture := evalharness.NewConsoleCapture(&output, logger.ContextSlog(), protector, "123-hotpotqa-ordinary-single")
			s := &searchLogs{answers: true, split: true, capture: capture, scope: evalharness.Scope{TeamID: a.TeamID.String(), OwnerID: a.OwnerID.String(), CredentialID: key.String()}}
			err = logReader(context.WithValue(t.Context(), searchLogKey{}, s), strings.NewReader(tc.input), capture, map[string]evalharness.UsageTotals{})
			require.NotContains(t, output.String(), runtimeLogKeyCanary)
			if tc.reason != "" {
				require.ErrorContains(t, err, tc.reason)
				for _, detail := range []string{"eval_cell_invalid", id, tc.reason, capture.RunID, "do not compare"} {
					require.Contains(t, output.String(), detail)
				}
				continue
			}
			require.NoError(t, err)
			require.Contains(t, output.String(), admitted)
			initial := evalharness.MemoryCall{Tool: "recall_memory", CorrelationID: id, ElapsedMS: 105}
			obs := evalharness.Observation{QuestionID: "q1", Initial: initial, Hosts: []evalharness.HostResult{{Policy: "single", Calls: []evalharness.MemoryCall{initial}}}}
			timing, err := s.scoreTiming(obs)
			require.NoError(t, err)
			row := timing.Calls[0]
			require.EqualValues(t, 50000, row.Overlap)
			require.EqualValues(t, 80000, row.Embedding)
			require.EqualValues(t, 3000, row.Residual)
			require.EqualValues(t, 105000, row.ClientUS)
			data, err := json.Marshal(timing)
			require.NoError(t, err)
			for _, value := range []string{id, admitted, a.TeamID.String(), key.String()} {
				require.NotContains(t, string(data), value)
			}
			_, err = s.scoreTiming(obs)
			require.ErrorContains(t, err, "missing_or_reused_call")
		}

		// A shared run still needs the provider exchange following a rejected timing group.
		var output bytes.Buffer
		capture := evalharness.NewConsoleCapture(&output, nil, protector, "123-hotpotqa-shared")
		shared := &searchLogs{answers: true, capture: capture}
		usage := map[string]evalharness.UsageTotals{}
		err = logReader(context.WithValue(t.Context(), searchLogKey{}, shared), strings.NewReader(sql+sql+ordered), capture, usage)
		require.NoError(t, err)
		require.Nil(t, capture.FirstFailure())
		require.EqualValues(t, 1, usage["embedding"].Available)
		protected := runtimeCapturePayloads(t, output.Bytes())
		require.Contains(t, protected, `"reason":"duplicate_or_inconsistent_sql_group"`)
		require.Contains(t, protected, `"state":"unavailable"`)
		require.NotContains(t, protected, `"timing":`)
		require.NotContains(t, protected, runtimeLogKeyCanary)
	})
}
