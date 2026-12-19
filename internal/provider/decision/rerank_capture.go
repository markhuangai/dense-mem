package decisionprovider

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
)

type decisionTransportFunc func(*http.Request) (*http.Response, error)

func (f decisionTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// EvaluationTaskTerminal closes one scoped task after the workers finish.
// These private scalars alone cannot authorize scores or provider usage.
type EvaluationTaskTerminal struct {
	rerankwire.Task
	BatchCount      int    `json:"batch_count"`
	AttemptLimit    int    `json:"attempt_limit"`
	StartedWaves    int    `json:"started_waves"`
	ReceiptCount    int    `json:"receipt_count"`
	DispatchedCount int    `json:"dispatched_count"`
	ElapsedUS       int64  `json:"elapsed_us"`
	Outcome         string `json:"outcome"`
	Reason          string `json:"reason_code"`
}

// EvaluationDecisionAttemptLimit exposes the adapter's actual retry policy to
// the independent offline verifier without changing that policy.
func EvaluationDecisionAttemptLimit() int { return completeAttempts }

// EvaluationDecisionTaskBinding joins the private logical time window to
// the same exact task without exporting any task, scope or group identifier.
func EvaluationDecisionTaskBinding(t rerankwire.Task) string {
	encoded, _ := json.Marshal(t)
	return digest(encoded)
}

// EvaluationDecisionBinding binds both private console streams without exposing
// scope or group identities again in the timing row, labels or exporters.
func EvaluationDecisionBinding(t rerankwire.Task, exchange string, batch, attempt int, groups []rerankwire.GroupRef) string {
	v := struct {
		Task           rerankwire.Task
		Exchange       string
		Batch, Attempt int
		Groups         []rerankwire.GroupRef
	}{t, exchange, batch, attempt, groups}
	encoded, _ := json.Marshal(v) // fixed typed scalars and ordered server group identities
	return digest(encoded)
}

// The caller derives Task from the verified disposable runtime, never from a
// client-selected label. Recheck what this adapter will actually send. Normal
// production, fixtures and old evaluation versions never receive that context.
func validTrialDecision(t rerankwire.Task, req modelprovider.DecisionRequest, cfg config.DecisionProviderConfig) bool {
	if t.Version != rerankwire.ReceiptVersion || t.TaskID == "" || t.OperationID == "" || t.OperationID != req.OperationID ||
		t.SettingsRevision == "" || t.SettingsRevision != req.SettingsVersion || t.RecallID == "" || t.JobID == "" ||
		t.WorkflowRunID == "" || t.RunAttempt != 1 || t.CorrelationID == "" || t.TeamID == "" || t.CredentialID == "" ||
		t.ProfileID == "" || t.Dataset == "" || t.Round < 0 || t.Lookup < 0 || req.ConfigurationError != "" ||
		cfg.Provider != rerankwire.DecisionProvider || cfg.AuthMode != config.DecisionAPIKey ||
		strings.TrimRight(cfg.APIURL, "/") != rerankwire.DecisionEndpoint || cfg.Model != rerankwire.DecisionModel ||
		cfg.MaxInputTokens != rerankwire.DecisionInputTokens || cfg.MaxQuestionInputTokens != rerankwire.DecisionQuestionTokens ||
		cfg.TimeoutSeconds != rerankwire.DecisionTimeoutSeconds || cfg.MaxConcurrency != rerankwire.DecisionConcurrency {
		return false
	}
	switch t.Phase {
	case rerankwire.PhaseAssessment:
		return req.Workload == observability.AIOperationRecallAssessment && t.Strategy == rerankwire.StrategyDecisionHop &&
			len(req.Groups) == 1 && req.Groups[0].ID == "packet" && req.Groups[0].Reference == "" &&
			len(req.Groups[0].Questions) == 1 && req.Groups[0].Questions[0].Name == "action" && req.Groups[0].Questions[0].Type == modelprovider.DecisionChoice
	case rerankwire.PhaseRerank:
		if req.Workload != observability.AIOperationRecallReranking || (t.Strategy != rerankwire.StrategyDecisionHop && t.Strategy != rerankwire.StrategyOrdinary) ||
			t.SpaceID == "" || t.SpaceGeneration <= 0 || (t.SpaceKind != "private" && t.SpaceKind != "team_shared") || len(req.Groups) == 0 || len(req.Groups) > 50 {
			return false
		}
		seen := make(map[string]bool, len(req.Groups))
		for _, g := range req.Groups {
			if g.Reference == "" || seen[g.Reference] || len(g.Questions) != 1 || g.Questions[0].Type != modelprovider.DecisionScore || g.Questions[0].Name != g.ID {
				return false
			}
			seen[g.Reference] = true
		}
		return true
	}
	return false
}

func evaluationUnstartedReason(err error) string {
	switch reason := failureReason(err); reason {
	case "canceled", "deadline", "input_budget":
		return reason
	}
	if errors.Is(err, modelprovider.ErrDecisionInputBudgetExceeded) {
		return "input_budget"
	}
	return "request_invalid"
}

// For a failure before any batch begins, record one content-free task-level
// proof, not a made-up provider attempt. If one or more batches began, their
// actual receipts (including empty-ID admission failures) are the evidence.
func (p *Provider) recordTrialNotStarted(ctx context.Context, t rerankwire.Task, err error) {
	reason := evaluationUnstartedReason(err)
	r := rerankwire.ExchangeReceipt{Task: t, Provider: p.config.Provider, RequestedModel: p.config.Model,
		Outcome: "not_dispatched", Reason: reason, CaptureState: "unavailable", CaptureReason: reason}
	body, _ := json.Marshal(r) // closed scalar fields; no inputs, groups, or headers
	p.log(observability.WithSinkSuppressed(ctx), slog.LevelError, rerankwire.DecisionExchangeEvent, attr("decision_receipt", json.RawMessage(body)),
		attr("decision_receipt_version", t.Version), attr("task_id", t.TaskID), attr("operation_id", t.OperationID), attr("reason_code", reason), attr("action", "reject_before_dispatch"))
}

func (p *Provider) trialExchange(ctx context.Context, t rerankwire.Task, b batch, d modelprovider.DecisionReceipt, ex modelprovider.ProviderExchange, start, end time.Time, admitted, dispatched bool, callErr error) rerankwire.ExchangeReceipt {
	r := rerankwire.ExchangeReceipt{Task: t, ExchangeID: d.ExchangeID, Batch: d.Batch, Attempt: d.Attempt, Admitted: admitted, Dispatched: dispatched,
		Provider: d.Provider, RequestedModel: d.RequestedModel, ResolvedModel: d.Model, Status: ex.StatusCode, CaptureState: ex.CaptureState, CaptureReason: ex.CaptureReason}
	if !dispatched {
		r.Outcome, r.Reason, r.CaptureState, r.CaptureReason = "not_dispatched", "not_admitted", "unavailable", "not_admitted"
		if admitted {
			r.Reason, r.CaptureReason = "not_dispatched", "not_dispatched"
		}
		return r
	}
	r.Groups = b.groups
	r.ElapsedUS = end.Sub(start).Microseconds()
	r.Outcome, r.Reason = "validated", "ok"
	if callErr != nil {
		r.Outcome, r.Reason = "failed", failureReason(callErr)
	}
	if d.Usage != nil {
		u := rerankwire.DecisionUsage(*d.Usage)
		r.Usage = &u
	}
	if r.ResolvedModel == "unavailable" {
		r.ResolvedModel = ""
		r.CaptureState, r.CaptureReason = "unavailable", "protected_replacement"
	}
	var log *slog.Logger
	if root, ok := p.logger.(interface{ ContextSlog() *slog.Logger }); ok {
		log = root.ContextSlog()
	}
	attrs := []slog.Attr{slog.Int("decision_receipt_version", t.Version), slog.String("task_id", t.TaskID), slog.String("exchange_id", r.ExchangeID),
		slog.String("diagnostic_capture_id", r.ExchangeID), slog.String("transport_capture_state", ex.CaptureState),
		slog.String("decision_binding_sha256", EvaluationDecisionBinding(t, r.ExchangeID, r.Batch, r.Attempt, r.Groups))}
	capture := func(dir string, raw []byte) string {
		proof := observability.LogDiagnosticBodyProof(ctx, log, p.protector, rerankwire.DecisionPayloadEvent, raw, modelprovider.MaxProviderDiagnosticBodyBytes,
			append(attrs, slog.String("direction", dir))...)
		if !proof.Exact {
			r.CaptureState, r.CaptureReason = "unavailable", proof.Reason
		}
		return proof.SHA256
	}
	r.RequestSHA256 = capture("request", ex.RequestBody)
	r.RequestPresent = r.RequestSHA256 != ""
	// No invented empty response on transport rejection or oversized bodies.
	// An interrupted body can have protected diagnostic bytes, but is never complete.
	if ex.StatusCode != 0 && ex.CaptureReason != "body_limit" {
		r.ResponseSHA256 = capture("response", ex.ResponseBody)
		r.ResponsePresent = r.ResponseSHA256 != ""
	}
	return r
}

// observedDecisionMetadata preserves a provider's independently reported usage
// even when the complete answer/model cannot be validated. It never accepts an
// answer or produces usage from estimates, local token counts, or error text.
func observedDecisionMetadata(body []byte) (string, *modelprovider.DecisionUsage, EvaluationUsageObservation) {
	var fields map[string]json.RawMessage
	var observation EvaluationUsageObservation
	if strict(body, &fields) != nil {
		return "", nil, observation
	}
	var model string
	if v := fields["model"]; v != nil && (json.Unmarshal(v, &model) != nil || strings.TrimSpace(model) == "" || len(model) > 256) {
		model = ""
	}
	var wire *wireUsage
	if b := fields["usage"]; b == nil || strict(b, &wire) != nil || wire == nil {
		return model, nil, observation
	}
	u, err := normalizeUsage(true, wire)
	if err != nil {
		return model, nil, observation
	}
	// normalizeUsage intentionally has no aggregate if either total is absent.
	// Still preserve the presence of every independently validated counter.
	// Never report a negative value or a cache partition larger than a known input.
	if (wire.InputTokens != nil && *wire.InputTokens < 0) || (wire.OutputTokens != nil && *wire.OutputTokens < 0) {
		return model, nil, observation
	}
	cache := func(key string) *int {
		var n *int
		if b := wire.InputDetails[key]; b != nil {
			_ = json.Unmarshal(b, &n) // normalizeUsage validated the integer
		}
		return n
	}
	cached, write := cache("cached_tokens"), cache("cache_write_tokens")
	if wire.InputTokens != nil {
		left := *wire.InputTokens
		if cached != nil {
			left -= *cached
		}
		if left < 0 || (write != nil && left < *write) {
			return model, nil, observation
		}
	}
	observation = EvaluationUsageObservation{InputTokens: wire.InputTokens, OutputTokens: wire.OutputTokens, CachedTokens: cached, CacheWriteTokens: write}
	return model, u, observation
}
