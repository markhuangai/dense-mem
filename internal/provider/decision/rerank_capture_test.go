package decisionprovider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"github.com/stretchr/testify/require"
)

const syntheticDecisionKey = "synthetic-dedicated-test-key"

type trialWireLimit struct{ adapter }

func (trialWireLimit) wireLimit() int { return 2900 }

func trialFixture(t *testing.T, phase string, level slog.Level, rt http.RoundTripper) (*Provider, context.Context, modelprovider.DecisionRequest, *bytes.Buffer, *slog.Logger) {
	t.Helper()
	task := rerankwire.Task{Version: 1, Phase: phase, TaskID: uuid.NewString(), SettingsRevision: "fixture-revision", LookupScope: rerankwire.LookupScope{CallScope: rerankwire.CallScope{
		WorkflowRunID: "123", RunAttempt: 1, JobID: "987", Dataset: "musique", Strategy: rerankwire.StrategyDecisionHop, CorrelationID: uuid.NewString(), OperationID: uuid.NewString(),
		RecallID: uuid.NewString(), TeamID: "team-A", ProfileID: "profile", CredentialID: "credential"}}}
	req := modelprovider.DecisionRequest{OperationID: task.OperationID, SettingsVersion: task.SettingsRevision}
	if phase == rerankwire.PhaseRerank {
		task.SpaceID, task.SpaceKind, task.SpaceGeneration = "space-A", "team_shared", 1
		req.Workload = observability.AIOperationRecallReranking
		for i := range 2 {
			name := fmt.Sprintf("evidence_%d", i)
			q := modelprovider.DecisionQuestion{Name: name, Type: modelprovider.DecisionScore, Instructions: "Score the authorized fixture.", Levels: []modelprovider.DecisionLevel{{Label: "low"}, {Label: "high"}}}
			// Each group fits the fake adapter's bound, but the pair cannot.
			input := map[string]any{"evidence": map[string]string{"EvidenceID": name, "TeamID": task.TeamID, "Context": strings.Repeat("x", 2100), "password": "admitted fixture text"}}
			req.Groups = append(req.Groups, modelprovider.DecisionGroup{ID: name, Reference: name, Input: input, Questions: []modelprovider.DecisionQuestion{q}})
		}
	} else {
		req.Workload = observability.AIOperationRecallAssessment
		q := modelprovider.DecisionQuestion{Name: "action", Type: modelprovider.DecisionChoice, Instructions: "Select a supplied option.", Choices: []modelprovider.DecisionOption{{Value: "sufficient", Description: "enough"}, {Value: "no_clue", Description: "none"}}}
		req.Groups = []modelprovider.DecisionGroup{{ID: "packet", Input: map[string]any{"question": "fixture"}, Questions: []modelprovider.DecisionQuestion{q}}}
	}
	cfg := config.DecisionProviderConfig{Provider: rerankwire.DecisionProvider, AuthMode: config.DecisionAPIKey, Model: rerankwire.DecisionModel, APIURL: rerankwire.DecisionEndpoint,
		APIKey: syntheticDecisionKey, MaxInputTokens: rerankwire.DecisionInputTokens, MaxQuestionInputTokens: rerankwire.DecisionQuestionTokens,
		MaxConcurrency: rerankwire.DecisionConcurrency, TimeoutSeconds: rerankwire.DecisionTimeoutSeconds}
	var out bytes.Buffer
	pr := observability.NewCredentialProtector()
	log := observability.NewConsoleWithProtector(level, pr, &out)
	p, err := New(cfg, "cl100k_base", &http.Client{Transport: rt}, log, pr, nil)
	require.NoError(t, err)
	p.adapter = trialWireLimit{p.adapter}
	ctx := modelprovider.WithAdmissionCallback(t.Context(), func(context.Context) error { return nil })
	return p, rerankwire.WithTask(ctx, task), req, &out, log.ContextSlog()
}

type physicalRows struct {
	Exchanges []rerankwire.ExchangeReceipt
	Bodies    map[string]map[string][]byte
	Intervals map[string]int
	ElapsedUS map[string]int64
}

func readPhysicalRows(t *testing.T, out *bytes.Buffer) physicalRows {
	t.Helper()
	rows := physicalRows{Bodies: map[string]map[string][]byte{}, Intervals: map[string]int{}, ElapsedUS: map[string]int64{}}
	counts := map[string]int{}
	parts := map[string]int{}
	d := json.NewDecoder(bytes.NewReader(out.Bytes()))
	for d.More() {
		var e struct {
			Msg       string                            `json:"msg"`
			Receipt   *rerankwire.ExchangeReceipt       `json:"decision_receipt"`
			Capture   string                            `json:"diagnostic_capture_id"`
			Exchange  string                            `json:"exchange_id"`
			Task      string                            `json:"task_id"`
			Version   int                               `json:"decision_receipt_version"`
			Direction string                            `json:"direction"`
			Chunk     observability.DiagnosticBodyChunk `json:"payload_chunk"`
			Intervals []struct {
				Stage    string `json:"stage"`
				Exchange string `json:"exchange_id"`
				Duration int64  `json:"duration_us"`
			} `json:"intervals"`
		}
		require.NoError(t, d.Decode(&e))
		switch e.Msg {
		case rerankwire.DecisionExchangeEvent:
			require.NotNil(t, e.Receipt)
			rows.Exchanges = append(rows.Exchanges, *e.Receipt)
		case rerankwire.DecisionPayloadEvent:
			require.Equal(t, 1, e.Version)
			require.NotEmpty(t, e.Task)
			require.NotEmpty(t, e.Capture)
			require.Equal(t, e.Capture, e.Exchange)
			if rows.Bodies[e.Exchange] == nil {
				rows.Bodies[e.Exchange] = map[string][]byte{}
			}
			k := e.Exchange + "/" + e.Direction
			require.Equal(t, parts[k], e.Chunk.Index)
			parts[k]++
			counts[k] = e.Chunk.Count
			rows.Bodies[e.Exchange][e.Direction] = append(rows.Bodies[e.Exchange][e.Direction], []byte(e.Chunk.Body)...)
		case "mcp_tool_timing":
			for _, interval := range e.Intervals {
				if interval.Stage == "rerank_http" || interval.Stage == "assessment_http" {
					require.NotEmpty(t, interval.Exchange)
					rows.Intervals[interval.Exchange]++
					rows.ElapsedUS[interval.Exchange] = interval.Duration
				}
			}
		}
	}
	require.Equal(t, counts, parts)
	return rows
}

func trialFixtureResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, ContentLength: int64(len(body)), Body: io.NopCloser(strings.NewReader(body))}
}

type trialLogSink struct{ calls atomic.Int32 }

func (s *trialLogSink) WriteLog(context.Context, observability.LogRecord) error {
	s.calls.Add(1)
	return nil
}

func TestRerankPhysicalBatchesRetriesAndProtectedWireAreJoinedOnce(t *testing.T) {
	var attempts, authorizations atomic.Int32
	p, ctx, req, out, log := trialFixture(t, rerankwire.PhaseRerank, slog.LevelDebug, decisionRoundTripper(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		attempts.Add(1)
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		var w struct {
			Questions []modelprovider.DecisionQuestion `json:"questions"`
		}
		if err = json.Unmarshal(b, &w); err != nil {
			return nil, err
		}
		if len(w.Questions) != 1 {
			return nil, errors.New("expected one group per fixture batch")
		}
		sc := observability.ExchangeScopeFromContext(r.Context())
		if sc.ExchangeID == "" {
			return nil, errors.New("unscoped actual transport")
		}
		q := w.Questions[0].Name
		answer := fmt.Sprintf(`{"name":%q,"type":"score","score":1,"confidence":0.75,"probabilities":[{"value":0,"label":"low","probability":0},{"value":1,"label":"high","probability":1}]}`, q)
		usage := `,"usage":{"input_tokens":100,"output_tokens":9}`
		if sc.Attempt == 1 && q == "evidence_0" {
			answer = ""
		}
		if sc.Attempt == 2 && q == "evidence_1" {
			usage = ""
		}
		return trialFixtureResponse(200, `{"model":"observed-alias","answers":[`+answer+`]`+usage+`}`), nil
	}))
	ctx = modelprovider.WithAdmissionCallback(ctx, func(context.Context) error { authorizations.Add(1); return nil })
	var sink trialLogSink
	require.NoError(t, p.logger.(*observability.Logger).AttachSink(&sink))
	start := time.Now()
	ctx, timing := observability.NewMCPObserver([]string{"recall_memory"}, nil, nil).Start(ctx, "recall_memory", start, log)
	got, err := p.Decide(ctx, req)
	require.NoError(t, err)
	timing.Finish(ctx, time.Now(), "success")
	require.EqualValues(t, 4, attempts.Load())
	require.EqualValues(t, 4, authorizations.Load())
	require.Len(t, got.Answers, 2)
	require.Len(t, got.Receipts, 4)
	require.Zero(t, sink.calls.Load())
	rows := readPhysicalRows(t, out)
	require.Len(t, rows.Exchanges, 4)
	require.Len(t, rows.Intervals, 4)
	require.NotContains(t, out.String(), syntheticDecisionKey)
	missing, malformed := 0, 0
	ids := map[string]bool{}
	for _, r := range rows.Exchanges {
		require.True(t, r.Admitted && r.Dispatched)
		require.False(t, ids[r.ExchangeID])
		ids[r.ExchangeID] = true
		require.Equal(t, 1, rows.Intervals[r.ExchangeID])
		require.Equal(t, r.ElapsedUS, rows.ElapsedUS[r.ExchangeID])
		require.Equal(t, "observed-alias", r.ResolvedModel)
		require.Equal(t, rerankwire.DecisionModel, r.RequestedModel)
		b := rows.Bodies[r.ExchangeID]
		require.Contains(t, string(b["request"]), "admitted fixture text")
		verified, e := ReplayDecisionExchange(r, b["request"], b["response"])
		require.NoError(t, e)
		require.Len(t, verified.Inputs, 1)
		require.Len(t, verified.Questions, 1)
		require.Equal(t, "Score the authorized fixture.", verified.Questions[0].Instructions)
		require.Nil(t, verified.ObservedUsage.CachedTokens)
		require.Nil(t, verified.ObservedUsage.CacheWriteTokens)
		if r.Usage == nil {
			missing++
			require.Nil(t, verified.ObservedUsage.InputTokens)
			require.Nil(t, verified.ObservedUsage.OutputTokens)
		} else {
			require.Equal(t, 100, r.Usage.InputTokens)
			require.NotNil(t, verified.ObservedUsage.InputTokens)
			require.NotNil(t, verified.ObservedUsage.OutputTokens)
			require.Equal(t, 100, *verified.ObservedUsage.InputTokens)
			require.Equal(t, 9, *verified.ObservedUsage.OutputTokens)
		}
		if !verified.Validated {
			malformed++
			require.Empty(t, verified.Answers)
			require.Equal(t, "malformed_response", r.Reason)
		}
		bad := r
		bad.Groups = append([]rerankwire.GroupRef(nil), r.Groups...)
		bad.Groups[0].EvidenceID = "other"
		_, e = ReplayDecisionExchange(bad, b["request"], b["response"])
		require.Error(t, e)
		_, e = ReplayDecisionExchange(r, b["request"], append([]byte(" "), b["response"]...))
		require.Error(t, e)
	}
	for _, receipt := range got.Receipts {
		require.True(t, ids[receipt.ExchangeID])
	}
	require.Equal(t, 1, missing)
	require.Equal(t, 1, malformed)
}

func TestRerankInitialRejectionIsNotPhysicalAndIsContentFree(t *testing.T) {
	var attempted atomic.Int32
	p, ctx, req, out, _ := trialFixture(t, rerankwire.PhaseRerank, slog.LevelDebug, decisionRoundTripper(func(*http.Request) (*http.Response, error) {
		attempted.Add(1)
		return nil, errors.New("unexpected transport")
	}))
	req.Groups = req.Groups[:1]
	ctx = modelprovider.WithAdmissionCallback(ctx, func(context.Context) error { return errors.New("fixture permission changed") })
	res, err := p.Decide(ctx, req)
	require.Error(t, err)
	require.Zero(t, attempted.Load())
	require.Empty(t, res.Answers)
	rows := readPhysicalRows(t, out)
	require.Len(t, rows.Exchanges, 1)
	require.Empty(t, rows.Bodies)
	r := rows.Exchanges[0]
	require.False(t, r.Dispatched)
	require.False(t, r.Admitted)
	require.Equal(t, "not_admitted", r.Reason)
	require.Empty(t, r.Groups)
	require.Empty(t, r.ExchangeID)
	_, err = ReplayDecisionExchange(r, nil, nil)
	require.NoError(t, err)
	for _, text := range []string{"admitted fixture text", "evidence_0", syntheticDecisionKey} {
		require.NotContains(t, out.String(), text)
	}
}

func TestRerankTaskRejectionHasZeroDispatchWithoutInventingBatch(t *testing.T) {
	for _, reason := range []string{"request_invalid", "input_budget", "canceled"} {
		t.Run(reason, func(t *testing.T) {
			var calls atomic.Int32
			p, ctx, req, out, _ := trialFixture(t, rerankwire.PhaseRerank, slog.LevelDebug, decisionRoundTripper(func(*http.Request) (*http.Response, error) {
				calls.Add(1)
				return nil, errors.New("unexpected transport")
			}))
			req.Groups = req.Groups[:1]
			switch reason {
			case "request_invalid":
				req.Groups[0].Reference = ""
			case "input_budget":
				// Exercise the real tokenizer limit, rather than the fake
				// boundary used to make small physical batches elsewhere.
				p.adapter = p.adapter.(trialWireLimit).adapter
				req.Groups[0].Input = map[string]string{"fixture": strings.Repeat(" word", 34000)}
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			got, err := p.Decide(ctx, req)
			require.Error(t, err)
			require.Zero(t, calls.Load())
			require.Empty(t, got.Receipts)
			rows := readPhysicalRows(t, out)
			require.Len(t, rows.Exchanges, 1)
			require.Empty(t, rows.Bodies)
			r := rows.Exchanges[0]
			require.Equal(t, reason, r.Reason)
			require.Zero(t, r.Batch)
			require.Zero(t, r.Attempt)
			require.False(t, r.Dispatched || r.Admitted)
			verified, err := ReplayDecisionExchange(r, nil, nil)
			require.NoError(t, err)
			require.False(t, verified.Validated)
			require.NotContains(t, out.String(), "evidence_0")
			r.Attempt = 1
			_, err = ReplayDecisionExchange(r, nil, nil)
			require.Error(t, err)
		})
	}
}

const trialGoodChoices = `[{"name":"action","type":"choice","choice":"sufficient","confidence":0.9,"probabilities":[{"value":"sufficient","probability":1},{"value":"no_clue","probability":0}]}]`

func TestRerankAssessmentRefusalOmissionAndProtection(t *testing.T) {
	for _, test := range []struct {
		name, body, reason string
		status             int
		level              slog.Level
		expectedUsage      bool
	}{
		{"refusal", `{"model":"alias","answers":[{"name":"action","type":"refusal"}],"usage":{"input_tokens":20,"output_tokens":1}}`, "refusal", 200, slog.LevelDebug, true},
		{"missing model", `{"answers":[],"usage":{"input_tokens":20,"output_tokens":3}}`, "malformed_response", 200, slog.LevelDebug, true},
		{"over budget", `{"model":"alias","answers":` + trialGoodChoices + `,"usage":{"input_tokens":32001,"output_tokens":1}}`, "input_budget", 200, slog.LevelDebug, true},
		{"unknown usage", `{"model":"alias","answers":` + trialGoodChoices + `}`, "ok", 200, slog.LevelDebug, false},
		{"reported HTTP error", `{"model":"error-alias","error":"synthetic","usage":{"input_tokens":29,"output_tokens":0}}`, modelprovider.ProviderFailureClassHTTPServer, 503, slog.LevelDebug, true},
		{"suppressed", `{"model":"alias","answers":[]}`, "malformed_response", 200, slog.LevelInfo, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			p, ctx, req, out, _ := trialFixture(t, rerankwire.PhaseAssessment, test.level, decisionRoundTripper(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				return trialFixtureResponse(test.status, test.body), nil
			}))
			got, err := p.Decide(ctx, req)
			if test.reason == "ok" {
				require.NoError(t, err)
				require.Equal(t, "sufficient", got.Answers["action"].Choice)
			} else {
				require.Error(t, err)
			}
			rows := readPhysicalRows(t, out)
			require.NotEmpty(t, rows.Exchanges)
			for _, r := range rows.Exchanges {
				require.Equal(t, test.expectedUsage, r.Usage != nil)
				require.Equal(t, test.reason, r.Reason)
				if test.name == "missing model" {
					require.Empty(t, r.ResolvedModel)
				}
				b := rows.Bodies[r.ExchangeID]
				x, e := ReplayDecisionExchange(r, b["request"], b["response"])
				if test.level == slog.LevelInfo {
					require.ErrorIs(t, e, ErrEvaluationCaptureUnavailable)
					require.Empty(t, rows.Bodies)
				} else {
					require.NoError(t, e)
					require.Equal(t, test.reason == "ok", x.Validated)
				}
			}
		})
	}
}

func TestRerankProtectedReplacementsAndTransportFailuresStayUnavailable(t *testing.T) {
	for _, interrupt := range []bool{false, true} {
		p, ctx, req, out, _ := trialFixture(t, rerankwire.PhaseAssessment, slog.LevelDebug, decisionRoundTripper(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			if interrupt {
				return nil, io.ErrUnexpectedEOF
			}
			return trialFixtureResponse(401, `{"error":"`+base64.StdEncoding.EncodeToString([]byte(syntheticDecisionKey))+`"}`), nil
		}))
		if !interrupt {
			ctx = observability.WithAuthenticationSecrets(ctx, "synthetic-authenticated-input")
			req.Groups[0].Input = map[string]string{"secret": "ordinary evidence", "one": syntheticDecisionKey, "two": base64.StdEncoding.EncodeToString([]byte("synthetic-authenticated-input"))}
		}
		_, err := p.Decide(ctx, req)
		require.Error(t, err)
		rows := readPhysicalRows(t, out)
		require.Len(t, rows.Exchanges, 1)
		r := rows.Exchanges[0]
		b := rows.Bodies[r.ExchangeID]
		_, err = ReplayDecisionExchange(r, b["request"], b["response"])
		if interrupt {
			require.NoError(t, err)
			require.True(t, r.RequestPresent)
			require.False(t, r.ResponsePresent)
			require.Equal(t, "no_response", r.CaptureState)
		} else {
			require.ErrorIs(t, err, ErrEvaluationCaptureUnavailable)
			require.Equal(t, "unavailable", r.CaptureState)
			for _, key := range []string{syntheticDecisionKey, "synthetic-authenticated-input"} {
				require.NotContains(t, out.String(), key)
				require.NotContains(t, out.String(), base64.StdEncoding.EncodeToString([]byte(key)))
			}
			require.Contains(t, string(b["request"]), "ordinary evidence")
		}
	}
}

func TestRerankPartialUsageNeverBecomesZeroOrLosesExplicitInputBudget(t *testing.T) {
	for _, test := range []struct {
		name, usage, outcome string
		input                int
	}{
		{"reported zero", `{"input_tokens":0,"input_tokens_details":{"cached_tokens":0}}`, "ok", 0},
		{"partial over budget", `{"input_tokens":32001,"input_tokens_details":{"cached_tokens":0}}`, "input_budget", 32001},
	} {
		t.Run(test.name, func(t *testing.T) {
			p, ctx, req, out, _ := trialFixture(t, rerankwire.PhaseAssessment, slog.LevelDebug, decisionRoundTripper(func(r *http.Request) (*http.Response, error) {
				defer r.Body.Close()
				return trialFixtureResponse(200, `{"model":"alias","answers":`+trialGoodChoices+`,"usage":`+test.usage+`}`), nil
			}))
			_, err := p.Decide(ctx, req)
			if test.outcome == "ok" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			rows := readPhysicalRows(t, out)
			require.Len(t, rows.Exchanges, 1)
			r := rows.Exchanges[0]
			require.Nil(t, r.Usage)
			require.Equal(t, test.outcome, r.Reason)
			b := rows.Bodies[r.ExchangeID]
			got, err := ReplayDecisionExchange(r, b["request"], b["response"])
			require.NoError(t, err)
			require.NotNil(t, got.ObservedUsage.InputTokens)
			require.Equal(t, test.input, *got.ObservedUsage.InputTokens)
			require.Nil(t, got.ObservedUsage.OutputTokens)
			require.NotNil(t, got.ObservedUsage.CachedTokens)
			require.Zero(t, *got.ObservedUsage.CachedTokens)
			require.Nil(t, got.ObservedUsage.CacheWriteTokens)
		})
	}
}

func TestRerankExhaustsIncompleteTasksWithoutAcceptingPartialAnswers(t *testing.T) {
	p, ctx, req, out, _ := trialFixture(t, rerankwire.PhaseRerank, slog.LevelDebug, decisionRoundTripper(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		return trialFixtureResponse(200, `{"model":"reported","answers":[]}`), nil
	}))
	got, err := p.Decide(ctx, req)
	require.Error(t, err)
	require.Empty(t, got.Answers)
	rows := readPhysicalRows(t, out)
	require.Len(t, rows.Exchanges, completeAttempts*len(req.Groups))
	require.Len(t, got.Receipts, len(rows.Exchanges))
	counts := map[[2]int]int{}
	for _, r := range rows.Exchanges {
		counts[[2]int{r.Attempt, r.Batch}]++
		require.Equal(t, "malformed_response", r.Reason)
		b := rows.Bodies[r.ExchangeID]
		v, e := ReplayDecisionExchange(r, b["request"], b["response"])
		require.NoError(t, e)
		require.False(t, v.Validated)
		require.Empty(t, v.Answers)
	}
	for _, n := range counts {
		require.Equal(t, 1, n)
	}
	require.Contains(t, out.String(), "decision.validation.regenerate")
}

func TestRerankInterruptionAndCancellationNeverFabricateReturnedBody(t *testing.T) {
	for _, cancelAfterDispatch := range []bool{false, true} {
		var cancel context.CancelFunc
		var calls atomic.Int32
		p, ctx, req, out, _ := trialFixture(t, rerankwire.PhaseAssessment, slog.LevelDebug, decisionRoundTripper(func(r *http.Request) (*http.Response, error) {
			defer r.Body.Close()
			calls.Add(1)
			if cancelAfterDispatch {
				cancel()
				return nil, r.Context().Err()
			}
			resp := trialFixtureResponse(200, `{"model":"truncated"`)
			resp.ContentLength += 64 // unfinished declared response, not a complete malformed answer
			return resp, nil
		}))
		ctx, cancel = context.WithCancel(ctx)
		_, err := p.Decide(ctx, req)
		cancel()
		require.Error(t, err)
		rows := readPhysicalRows(t, out)
		require.EqualValues(t, 1, calls.Load())
		require.Len(t, rows.Exchanges, 1)
		r := rows.Exchanges[0]
		require.True(t, r.Dispatched)
		require.NotEmpty(t, r.ExchangeID)
		b := rows.Bodies[r.ExchangeID]
		replay, e := ReplayDecisionExchange(r, b["request"], b["response"])
		require.False(t, replay.Validated)
		if cancelAfterDispatch {
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, "canceled", r.Reason)
			require.Equal(t, "no_response", r.CaptureState)
			require.NoError(t, e)
		} else {
			require.Equal(t, "interrupted", r.CaptureState)
			require.Equal(t, "body_incomplete", r.CaptureReason)
			require.ErrorIs(t, e, ErrEvaluationCaptureUnavailable)
		}
	}
}

func TestRerankPhysicalReplayRejectsMissingOrInconsistentEvidence(t *testing.T) {
	p, ctx, req, logs, _ := trialFixture(t, rerankwire.PhaseAssessment, slog.LevelDebug, decisionRoundTripper(func(r *http.Request) (*http.Response, error) {
		defer r.Body.Close()
		return trialFixtureResponse(200, `{"model":"synthetic-observed","answers":`+trialGoodChoices+`,"usage":{"input_tokens":42,"output_tokens":8}}`), nil
	}))
	_, err := p.Decide(ctx, req)
	require.NoError(t, err)
	witness := readPhysicalRows(t, logs)
	require.Len(t, witness.Exchanges, 1)
	exact := witness.Exchanges[0]
	bodies := witness.Bodies[exact.ExchangeID]
	ok, err := ReplayDecisionExchange(exact, bodies["request"], bodies["response"])
	require.NoError(t, err)
	require.True(t, ok.Validated)

	type proof struct {
		r                 rerankwire.ExchangeReceipt
		request, response []byte
	}
	setRequest := func(p *proof, b []byte) {
		p.request, p.r.RequestSHA256 = b, digest(b)
	}
	noDispatch := func(p *proof, admitted bool, batch, attempt int, reason string) {
		r := &p.r
		r.Admitted, r.Dispatched, r.Batch, r.Attempt = admitted, false, batch, attempt
		r.Outcome, r.CaptureState, r.CaptureReason, r.Reason = "not_dispatched", "unavailable", reason, reason
		r.Status, r.ElapsedUS, r.ResolvedModel, r.ExchangeID, r.Usage, r.Groups = 0, 0, "", "", nil, nil
		r.RequestPresent, r.ResponsePresent, r.RequestSHA256, r.ResponseSHA256 = false, false, "", ""
		p.request, p.response = nil, nil
	}
	for _, test := range []struct {
		name   string
		change func(*proof)
		want   error
	}{
		{"missing receipt version", func(p *proof) { p.r.Version = 0 }, errTrialReceipt},
		{"unrecognized prepack stop", func(p *proof) { noDispatch(p, false, 0, 0, "unknown") }, errTrialReceipt},
		{"admitted but not transported", func(p *proof) { noDispatch(p, true, 1, 1, "not_dispatched") }, nil},
		{"admission receipt cannot contain response bytes", func(p *proof) {
			noDispatch(p, false, 1, 1, "not_admitted")
			p.response = []byte("{}")
		}, errTrialReceipt},
		{"not an exact physical exchange", func(p *proof) { p.r.ExchangeID = "" }, errTrialReceipt},
		{"unsupported capture state", func(p *proof) { p.r.CaptureState = "pending" }, errTrialReceipt},
		{"request digest alone is not a typed request", func(p *proof) { setRequest(p, []byte("{}")) }, errTrialReceipt},
		{"request question differs from the offered question", func(p *proof) {
			p.r.Groups[0].QuestionName = "another_question"
		}, errTrialReceipt},
		{"assessment packet cannot declare a rerank evidence ID", func(p *proof) {
			p.r.Groups[0].EvidenceID = "synthetic-evidence"
		}, errTrialReceipt},
		{"assessment question has no allowed decisions", func(p *proof) {
			var packet struct {
				Model     string                           `json:"model"`
				Input     string                           `json:"input"`
				Questions []modelprovider.DecisionQuestion `json:"questions"`
			}
			require.NoError(t, json.Unmarshal(p.request, &packet))
			packet.Questions[0].Choices = nil
			raw, err := json.Marshal(packet)
			require.NoError(t, err)
			setRequest(p, raw)
		}, errTrialReceipt},
		{"claimed empty response still has physical body", func(p *proof) {
			p.r.CaptureState, p.r.CaptureReason = "no_response", "transport"
		}, errTrialReceipt},
		{"observed model must agree with the completed body", func(p *proof) {
			p.r.ResolvedModel = "other-synthetic-model"
		}, errTrialReceipt},
		{"cancellation can't be a validated result", func(p *proof) { p.r.Reason = "canceled" }, errTrialReceipt},
		{"response is not its own interruption clock", func(p *proof) {
			p.r.Reason, p.r.Outcome = "canceled", "failed"
		}, ErrEvaluationCaptureUnavailable},
		{"successful completion cannot bind an HTTP error", func(p *proof) { p.r.Status = 503 }, errTrialReceipt},
	} {
		t.Run(test.name, func(t *testing.T) {
			inspect := proof{r: exact, request: bodies["request"], response: bodies["response"]}
			inspect.r.Groups = append([]rerankwire.GroupRef(nil), exact.Groups...)
			test.change(&inspect)
			result, err := ReplayDecisionExchange(inspect.r, inspect.request, inspect.response)
			if test.want == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, test.want)
			}
			require.False(t, result.Validated)
			require.Empty(t, result.Answers)
		})
	}
}
