package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	h "github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	decision "github.com/markhuangai/dense-mem/internal/provider/decision"
	w "github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"github.com/stretchr/testify/require"
)

func physicalProofTask() w.Task {
	s := w.CallScope{WorkflowRunID: "123", RunAttempt: 1, JobID: "456", Dataset: "musique", Strategy: w.StrategyOrdinary,
		CorrelationID: uuid.NewString(), OperationID: uuid.NewString(), RecallID: "rec_" + uuid.NewString(),
		TeamID: uuid.NewString(), ProfileID: uuid.NewString(), CredentialID: uuid.NewString()}
	return w.Task{LookupScope: w.LookupScope{CallScope: s}, Version: w.ReceiptVersion, TaskID: uuid.NewString(), Phase: w.PhaseRerank,
		SettingsRevision: "fixture-revision", SpaceID: uuid.NewString(), SpaceKind: "team_shared", SpaceGeneration: 1}
}

func physicalProofExchange(task w.Task, wave, batch int, group string, reason string) *certifiedExchange {
	verdict := "failed"
	if reason == "ok" {
		verdict = "validated"
	}
	return &certifiedExchange{receipt: w.ExchangeReceipt{Task: task, Batch: batch, Attempt: wave, ExchangeID: uuid.NewString(),
		Provider: w.DecisionProvider, RequestedModel: w.DecisionModel, Admitted: true, Dispatched: true, Status: 200, Outcome: verdict,
		Reason: reason, CaptureState: "captured", ElapsedUS: 20, Groups: []w.GroupRef{{GroupID: group, QuestionName: group, EvidenceID: group + "_id"}}}}
}

func physicalProofSpan(e w.ExchangeReceipt, start int64, disposition, outcome string) stageInterval {
	return stageInterval{Stage: e.Phase + "_http", Exchange: e.ExchangeID, Duration: e.ElapsedUS, Outcome: outcome, Offset: start,
		DecisionHTTP: &observability.DecisionHTTPProof{Status: e.Status, Disposition: disposition,
			BindingSHA256: decision.EvaluationDecisionBinding(e.Task, e.ExchangeID, e.Batch, e.Attempt, e.Groups)}}
}

func physicalProofClose(d *rerankReplay, rows []*certifiedExchange, close decision.EvaluationTaskTerminal, outcome string) bool {
	for _, x := range rows {
		x.terminal = &close
	}
	d.cells[close.CorrelationID] = &rerankCall{tasks: map[string][]*certifiedExchange{close.TaskID: rows}}
	return d.matchTaskClock(close.CorrelationID, stageInterval{Stage: "decision_task", Duration: close.ElapsedUS, Outcome: outcome,
		DecisionTaskSHA256: decision.EvaluationDecisionTaskBinding(close.Task)})
}

func physicalProofVerify(rows []*certifiedExchange, task w.Task) ([]*certifiedExchange, h.DecisionWork, error) {
	return verifyDecisionTask(rows, task.TaskID, task.LookupScope, task.Phase, task.SpaceID, task.SpaceKind, task.SpaceGeneration, task.SettingsRevision)
}

func TestRerankPhysicalHTTPBindsActualStatusDispositionAndExactScope(t *testing.T) {
	task := physicalProofTask()
	x := physicalProofExchange(task, 1, 1, "evidence_0", modelprovider.ProviderFailureClassHTTPServer)
	x.receipt.Status = http.StatusServiceUnavailable
	d := newRerankReplay()
	d.wire[x.receipt.ExchangeID] = x
	for name, change := range map[string]func(*stageInterval){
		"other generic error status": func(s *stageInterval) { s.DecisionHTTP.Status = http.StatusBadGateway },
		"other disposition":          func(s *stageInterval) { s.DecisionHTTP.Disposition = observability.DecisionHTTPBodyInterrupted },
		"not an actual HTTP error":   func(s *stageInterval) { s.Outcome = "success" },
		"other scope": func(s *stageInterval) {
			other := task
			other.Lookup++
			s.DecisionHTTP.BindingSHA256 = decision.EvaluationDecisionBinding(other, x.receipt.ExchangeID, 1, 1, x.receipt.Groups)
		},
		"wrong batch or wave": func(s *stageInterval) {
			s.DecisionHTTP.BindingSHA256 = decision.EvaluationDecisionBinding(task, x.receipt.ExchangeID, 2, 2, x.receipt.Groups)
		},
		"other authenticated group": func(s *stageInterval) {
			refs := slices.Clone(x.receipt.Groups)
			refs[0].EvidenceID = "unrelated_synthetic"
			s.DecisionHTTP.BindingSHA256 = decision.EvaluationDecisionBinding(task, x.receipt.ExchangeID, 1, 1, refs)
		},
		"wrong stage":          func(s *stageInterval) { s.Stage = "assessment_http" },
		"missing actual proof": func(s *stageInterval) { s.DecisionHTTP = nil },
		"invalid start":        func(s *stageInterval) { s.Offset = -1 },
		"wrong elapsed":        func(s *stageInterval) { s.Duration++ },
	} {
		t.Run(name, func(t *testing.T) {
			s := physicalProofSpan(x.receipt, 5, observability.DecisionHTTPComplete, "error")
			change(&s)
			require.False(t, d.matchHTTP(task.CorrelationID, task.Phase, s))
		})
	}
	s := physicalProofSpan(x.receipt, 5, observability.DecisionHTTPComplete, "error")
	require.False(t, d.matchHTTP(uuid.NewString(), task.Phase, s))
	require.True(t, d.matchHTTP(task.CorrelationID, task.Phase, s))
	require.False(t, d.matchHTTP(task.CorrelationID, task.Phase, s))
}

func TestRerankPhysicalReplayRequiresSequentialCompleteMalformedWaves(t *testing.T) {
	for _, variant := range []string{"concurrent batches", "retry overlaps", "arrival reversed", "premature malformed", "missing final batch", "extra wave", "outside task"} {
		t.Run(variant, func(t *testing.T) {
			task := physicalProofTask()
			a := physicalProofExchange(task, 1, 1, "evidence_0", "ok")
			b := physicalProofExchange(task, 1, 2, "evidence_1", "malformed_response")
			c := physicalProofExchange(task, 2, 1, "evidence_0", "ok")
			e := physicalProofExchange(task, 2, 2, "evidence_1", "malformed_response")
			rows := []*certifiedExchange{b, a, e, c} // normal completion order within each wave can vary.
			start := map[*certifiedExchange]int64{a: 10, b: 15, c: 36, e: 44}
			terminal := decision.EvaluationTaskTerminal{Task: task, BatchCount: 2, AttemptLimit: decision.EvaluationDecisionAttemptLimit(),
				StartedWaves: 2, ReceiptCount: 4, DispatchedCount: 4, ElapsedUS: 80, Outcome: "failed", Reason: "malformed_response"}
			switch variant {
			case "retry overlaps":
				start[c] = 29
			case "arrival reversed":
				rows = []*certifiedExchange{b, e, a, c}
			case "premature malformed":
				rows, terminal.StartedWaves = rows[:2], 1
			case "missing final batch":
				rows = rows[:3]
			case "extra wave":
				excess := physicalProofExchange(task, 3, 1, "evidence_0", "ok")
				start[excess] = 65
				rows = append(rows, excess)
			case "outside task":
				start[e] = 90
			}
			terminal.ReceiptCount, terminal.DispatchedCount = len(rows), len(rows)
			d := newRerankReplay()
			require.True(t, physicalProofClose(d, rows, terminal, "error"))
			for _, x := range rows {
				d.wire[x.receipt.ExchangeID] = x
				require.True(t, d.matchHTTP(task.CorrelationID, task.Phase, physicalProofSpan(x.receipt, start[x], observability.DecisionHTTPComplete, "success")))
			}
			observed, work, err := physicalProofVerify(rows, task)
			if variant != "concurrent batches" {
				require.ErrorIs(t, err, errDecisionProof)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 4, work.Requests)
			require.Equal(t, 2, work.Retries)
			require.Equal(t, []*certifiedExchange{a, b, c, e}, observed)
		})
	}
}

func TestRerankPhysicalEarlyCutoffRequiresAnActualTaskClock(t *testing.T) {
	task := physicalProofTask()
	x := physicalProofExchange(task, 1, 1, "evidence_0", "malformed_response")
	d := newRerankReplay()
	d.wire[x.receipt.ExchangeID] = x
	terminal := decision.EvaluationTaskTerminal{Task: task, BatchCount: 1, AttemptLimit: decision.EvaluationDecisionAttemptLimit(),
		StartedWaves: 2, ReceiptCount: 1, DispatchedCount: 1, ElapsedUS: 100, Outcome: "failed", Reason: "deadline"}
	rows := []*certifiedExchange{x}
	require.True(t, d.matchHTTP(task.CorrelationID, task.Phase, physicalProofSpan(x.receipt, 8, observability.DecisionHTTPComplete, "success")))
	// A terminal string alone cannot turn one malformed response into a known fallback.
	require.False(t, physicalProofClose(d, rows, terminal, "error"))
	_, _, err := physicalProofVerify(rows, task)
	require.ErrorIs(t, err, errDecisionProof)
	require.True(t, physicalProofClose(d, rows, terminal, "deadline_exceeded"))
	_, work, err := physicalProofVerify(rows, task)
	require.NoError(t, err)
	require.Equal(t, 1, work.Requests)
	require.Zero(t, work.Retries)
	require.False(t, decisionTerminalSucceeded(rows))
	require.False(t, d.matchTaskClock(task.CorrelationID, stageInterval{Stage: "decision_task", Duration: terminal.ElapsedUS,
		Outcome: "deadline_exceeded", DecisionTaskSHA256: decision.EvaluationDecisionTaskBinding(task)}))
}

func TestRerankPhysicalObservationSurvivesUnavailableBodiesWithoutInventedTotals(t *testing.T) {
	for _, explicitZero := range []bool{false, true} {
		task := physicalProofTask()
		x := physicalProofExchange(task, 1, 1, "evidence_0", "transport")
		x.receipt.Status, x.receipt.CaptureState = 0, "no_response"
		x.unavailable = true // full task/candidate proof unavailable even when actual dispatch is observable
		if explicitZero {
			n := int64(0) // models independently validated counters even if the enclosing rank proof failed
			x.usage[0] = &n
			x.receipt.Status, x.receipt.CaptureState, x.receipt.Reason = 200, "captured", "malformed_response"
		}
		d := newRerankReplay()
		d.wire[x.receipt.ExchangeID] = x
		disposition, result := observability.DecisionHTTPNoResponse, "error"
		if explicitZero {
			disposition, result = observability.DecisionHTTPComplete, "success"
		}
		s := physicalProofSpan(x.receipt, 12, disposition, result)
		require.True(t, d.matchHTTP(task.CorrelationID, task.Phase, s))
		require.False(t, d.matchHTTP(task.CorrelationID, task.Phase, s))
		for _, owner := range []map[string]string{nil, {task.CorrelationID: "trace_memory"}} {
			invalid, e := d.ownedDecisionTransport(owner)
			require.ErrorIs(t, e, errDecisionProof)
			require.Nil(t, invalid)
		}
		owned, e := d.ownedDecisionTransport(map[string]string{task.CorrelationID: "recall_memory"})
		require.NoError(t, e)
		got := owned["decision_rerank"]
		require.Equal(t, 1, got.Attempts)
		require.Zero(t, got.Input)
		if explicitZero {
			require.Equal(t, 1, got.InputAttempts)
			require.Zero(t, got.Unavailable)
		} else {
			require.Equal(t, 1, got.Unavailable)
			require.Zero(t, got.InputAttempts)
		}
		_, _, err := physicalProofVerify([]*certifiedExchange{x}, task)
		require.ErrorIs(t, err, errDecisionProof)
	}
}

func TestRerankPhysicalRejectsMissingExplicitHTTPStatus(t *testing.T) {
	digest := strings.Repeat("a", 64)
	for _, raw := range []string{
		`{"binding_sha256":"` + digest + `","disposition":"no_response"}`,
		`{"binding_sha256":"` + digest + `","status":null,"disposition":"no_response"}`,
		`{"binding_sha256":"` + digest + `","status":0,"Status":0,"disposition":"no_response"}`,
	} {
		var got observability.DecisionHTTPProof
		require.Error(t, json.Unmarshal([]byte(raw), &got))
	}
	var got observability.DecisionHTTPProof
	require.NoError(t, json.Unmarshal([]byte(`{"binding_sha256":"`+digest+`","status":0,"disposition":"no_response"}`), &got))
	require.Zero(t, got.Status)
}
