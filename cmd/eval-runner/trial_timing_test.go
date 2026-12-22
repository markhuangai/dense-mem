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
	r, err := p.partition()
	require.NoError(t, err)
	require.EqualValues(t, 20000, r.SQLOnly)
	require.EqualValues(t, 30000, r.ProviderOnly)
	require.EqualValues(t, 50000, r.Overlap)
	require.EqualValues(t, 100000, r.SQLOnly+r.ProviderOnly+r.Overlap)
	require.Zero(t, r.Application)
	p.mcp.Elapsed = 130000
	p.mcp.Intervals = append(p.mcp.Intervals, stageInterval{Stage: "backoff", Outcome: "success", Offset: 97000, Duration: 8000}, stageInterval{Stage: "provider_wait", Outcome: "success", Offset: 104000, Duration: 11000}, stageInterval{Stage: "evidence_recall.selection", Outcome: "success", Offset: 115000, Duration: 10000})
	r, err = p.partition()
	require.NoError(t, err)
	require.EqualValues(t, 5000, r.Backoff)
	require.EqualValues(t, 10000, r.Queue)
	require.EqualValues(t, 10000, r.Application)
	require.EqualValues(t, 5000, r.Residual)
	p.mcp.Omitted = 1
	_, err = p.partition()
	require.ErrorContains(t, err, "overflow")
	p.mcp.Omitted = 0
	p.sql[0][1] = 130001
	_, err = p.partition()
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
			capture := evalharness.NewConsoleCapture(&output, logger.ContextSlog(), protector, "123-hotpotqa-off")
			capture.InitialRecalls = map[string]*evalharness.InitialHops{}
			s := &searchLogs{answers: true}
			err = logReader(context.WithValue(t.Context(), searchLogKey{}, s), strings.NewReader(tc.input), capture, map[string]evalharness.UsageTotals{})
			require.NotContains(t, output.String(), runtimeLogKeyCanary)
			if tc.reason != "" {
				require.NoError(t, err)
				protected := runtimeCapturePayloads(t, output.Bytes())
				require.Contains(t, protected, tc.reason)
				require.Contains(t, protected, `"state":"unavailable"`)
				require.NotContains(t, protected, `"timing":`)
				continue
			}
			require.NoError(t, err)
			require.Contains(t, output.String(), admitted)
			ref := hashBytes([]byte(id))
			require.Equal(t, "recall_memory", capture.ServerTimings[ref].Tool)
			evidence := capture.RuntimeEvidence[ref]
			require.NotNil(t, evidence)
			var seenUsage, seenTime bool
			for _, stage := range evidence.Stages {
				if stage.Stage == "embedding" {
					require.Equal(t, 1, *stage.Input)
					seenUsage = true
				}
				if stage.Stage == "embedding_http" {
					require.EqualValues(t, 80000, *stage.ElapsedUS)
					seenTime = true
				}
			}
			require.True(t, seenUsage && seenTime)
			protected := runtimeCapturePayloads(t, output.Bytes())
			require.Contains(t, protected, `"overlap_us":50000`)
			require.Contains(t, protected, `"embedding_http_us":80000`)
			require.Contains(t, protected, `"residual_us":3000`)
		}

		// A shared run still needs the provider exchange following a rejected timing group.
		var output bytes.Buffer
		capture := evalharness.NewConsoleCapture(&output, nil, protector, "123-hotpotqa-shared")
		shared := &searchLogs{answers: true}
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

func TestRecallTrialTimingLiveBounds(t *testing.T) {
	for _, tc := range []struct {
		name, tool         string
		hop                bool
		stages, statements int
		valid              bool
	}{
		{"multi-hop at maximum", "recall_memory", true, observability.MaxRecallHopIntervals, observability.MaxRecallHopSQLIntervals, true},
		{"multi-hop excess stages", "recall_memory", true, observability.MaxRecallHopIntervals + 1, 1, false},
		{"multi-hop excess SQL", "recall_memory", true, 1, observability.MaxRecallHopSQLIntervals + 1, false},
		{"ordinary at maximum", "recall_memory", false, 64, observability.MaxSQLIntervals, true},
		{"ordinary excess stages", "recall_memory", false, 65, 1, false},
		{"ordinary excess SQL", "recall_memory", false, 1, observability.MaxSQLIntervals + 1, false},
		{"trace at maximum", "trace_memory", true, 64, observability.MaxSQLIntervals, true},
		{"trace excess stages", "trace_memory", true, 65, 1, false},
		{"trace excess SQL", "trace_memory", true, 1, observability.MaxSQLIntervals + 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			capture := evalharness.NewConsoleCapture(&output, nil, evalharness.NewRunnerCredentialProtector(), "42-hotpotqa-off")
			s := &searchLogs{answers: true, multiHop: tc.hop}
			id := callIdentity{Tool: tc.tool, Correlation: uuid.NewString(), Version: 1, Clock: "server_monotonic", Statements: tc.statements}
			sql := timingRecord{callIdentity: id, SQL: make([][]int64, tc.statements)}
			for i := range sql.SQL {
				sql.SQL[i] = []int64{0, 1}
			}
			mcp := timingRecord{callIdentity: id, Count: tc.stages, Intervals: make([]stageInterval, tc.stages), Elapsed: 1, Outcome: "success"}
			for i := range mcp.Intervals {
				mcp.Intervals[i] = stageInterval{Stage: "invoke", Outcome: "success", Duration: 1}
			}
			for event, record := range map[string]timingRecord{"eval_sql_intervals": sql, "mcp_tool_timing": mcp} {
				body, err := json.Marshal(record)
				require.NoError(t, err)
				require.NoError(t, s.captureTiming(t.Context(), capture, event, body))
			}
			require.NoError(t, s.joinTimings(t.Context(), capture))
			events := runtimeCaptureEvents(t, output.Bytes())
			last := events[len(events)-1]
			require.Equal(t, "eval_call_timing", last.Kind)
			if tc.valid {
				require.Contains(t, string(last.Payload), `"timing":`)
			} else {
				require.Contains(t, string(last.Payload), "invalid_timing_identity_or_bounds")
			}
		})
	}
}

func TestRuntimeEvidenceTransportFailure(t *testing.T) {
	for _, firstStatus := range []int{0, 302, 503} {
		var logs bytes.Buffer
		id := uuid.NewString()
		protector := evalharness.NewRunnerCredentialProtector()
		logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &logs)
		ctx := correlation.WithID(t.Context(), id)
		expected := map[string]bool{}
		for _, status := range []int{firstStatus, 200} {
			exchange := uuid.NewString()
			expected[hashBytes([]byte(exchange))] = status != 200
			call := observability.WithExchangeScope(ctx, observability.ExchangeScope{ExchangeID: exchange})
			client := observability.DiagnosticHTTPClient(&http.Client{Transport: timingTransport(func(*http.Request) (*http.Response, error) {
				if status == 0 {
					return nil, io.ErrUnexpectedEOF
				}
				return &http.Response{StatusCode: status, ContentLength: -1, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			})}, logger.ContextSlog(), protector)
			req, err := http.NewRequestWithContext(call, "POST", "https://fixture.invalid/embeddings", strings.NewReader(`{"input":["example"]}`))
			require.NoError(t, err)
			res, err := client.Do(req)
			if status == 0 {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				_, err = io.Copy(io.Discard, res.Body)
				require.NoError(t, err)
				require.NoError(t, res.Body.Close())
			}
		}
		c := evalharness.NewConsoleCapture(io.Discard, nil, protector, "fixture")
		c.InitialRecalls = map[string]*evalharness.InitialHops{}
		require.NoError(t, logReader(context.WithValue(ctx, searchLogKey{}, &searchLogs{answers: true}), &logs, c, map[string]evalharness.UsageTotals{}))
		evidence := c.RuntimeEvidence[hashBytes([]byte(id))]
		require.NotNil(t, evidence)
		require.Len(t, evidence.Stages, 2)
		require.NotEqual(t, evidence.Stages[0].Exchange, evidence.Stages[1].Exchange)
		for _, stage := range evidence.Stages {
			require.Contains(t, expected, stage.Exchange)
			require.Equal(t, expected[stage.Exchange], stage.Failed)
		}
	}
}
