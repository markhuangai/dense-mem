package decisionprovider

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
)

// ErrEvaluationCaptureUnavailable means a real attempt is not complete proof
// of its submitted/returned content. Never infer a score or price from it.
var ErrEvaluationCaptureUnavailable = errors.New("decision exchange has incomplete protected capture")

// EvaluationExchange is for private after-shutdown replay. Inputs/Questions
// must still match the authorized shortlist or the offered assessment packet;
// server-reported ordering and physical metadata are not an independent oracle.
type EvaluationExchange struct {
	Inputs    map[string]json.RawMessage
	Questions []modelprovider.DecisionQuestion
	Answers   map[string]modelprovider.DecisionAnswer
	Validated bool
	// Present only for counters explicitly observed in this protected response.
	ObservedUsage EvaluationUsageObservation
}

// EvaluationUsageObservation preserves unknown vs an explicitly reported zero.
// Missing input, output or cache counts are not provider billing evidence.
type EvaluationUsageObservation struct {
	InputTokens, OutputTokens, CachedTokens, CacheWriteTokens *int
}

var errTrialReceipt = errors.New("decision receipt does not match its protected exchange")

// ReplayDecisionExchange checks a single physical call (or a specifically
// identified zero-dispatch rejection) without network, credentials or service
// initialization. The caller owns full run linkage, timing, complete groups
// across batches and independent source/option/prompt checks.
func ReplayDecisionExchange(r rerankwire.ExchangeReceipt, request, response []byte) (EvaluationExchange, error) {
	var out EvaluationExchange
	if r.Version != rerankwire.ReceiptVersion || r.Provider != rerankwire.DecisionProvider || r.RequestedModel != rerankwire.DecisionModel ||
		r.TaskID == "" || r.OperationID == "" || r.SettingsRevision == "" || r.Batch < 0 || r.Attempt < 0 || r.Attempt > completeAttempts ||
		(r.Phase != rerankwire.PhaseAssessment && r.Phase != rerankwire.PhaseRerank) || r.ElapsedUS < 0 {
		return out, errTrialReceipt
	}
	if !r.Dispatched {
		if r.Outcome != "not_dispatched" || r.CaptureState != "unavailable" || r.CaptureReason != r.Reason ||
			r.Status != 0 || r.ElapsedUS != 0 || r.Usage != nil || r.ResolvedModel != "" || r.ExchangeID != "" || len(r.Groups) != 0 ||
			r.RequestPresent || r.ResponsePresent || r.RequestSHA256 != "" || r.ResponseSHA256 != "" || len(request)+len(response) != 0 {
			return out, errTrialReceipt
		}
		if r.Batch == 0 && r.Attempt == 0 && !r.Admitted {
			switch r.Reason {
			case "request_invalid", "input_budget", "canceled", "deadline":
				return out, nil
			}
			return out, errTrialReceipt
		}
		want := "not_admitted"
		if r.Admitted {
			want = "not_dispatched"
		}
		if r.Batch < 1 || r.Attempt < 1 || r.Reason != want {
			return out, errTrialReceipt
		}
		return out, nil
	}
	id, e := uuid.Parse(r.ExchangeID)
	if !r.Admitted || r.Batch < 1 || r.Attempt < 1 || e != nil || id == uuid.Nil || id.String() != r.ExchangeID || len(r.Groups) == 0 || len(r.Groups) > 50 {
		return out, errTrialReceipt
	}
	if r.CaptureState != "captured" && r.CaptureState != "no_response" {
		if r.CaptureState == "unavailable" || r.CaptureState == "interrupted" {
			return out, ErrEvaluationCaptureUnavailable
		}
		return out, errTrialReceipt
	}
	if len(request) > modelprovider.MaxProviderDiagnosticBodyBytes || len(response) > modelprovider.MaxProviderDiagnosticBodyBytes ||
		!r.RequestPresent || r.RequestSHA256 != digest(request) {
		return out, errTrialReceipt
	}
	var w struct {
		Model     string                           `json:"model"`
		Input     string                           `json:"input"`
		Questions []modelprovider.DecisionQuestion `json:"questions"`
	}
	if strict(request, &w) != nil || w.Model != r.RequestedModel || len(w.Questions) != len(r.Groups) || strict([]byte(w.Input), &out.Inputs) != nil || len(out.Inputs) != len(r.Groups) {
		return out, errTrialReceipt
	}
	out.Questions = make([]modelprovider.DecisionQuestion, 0, len(w.Questions))
	var req modelprovider.DecisionRequest
	req.Workload = r.Phase
	seenEvidence := map[string]bool{}
	for i, g := range r.Groups {
		q := w.Questions[i]
		input, ok := out.Inputs[g.GroupID]
		prefix := normalizeDecisionQuestion(g.GroupID, modelprovider.DecisionQuestion{}).Instructions
		if !ok || g.QuestionName != q.Name || !strings.HasPrefix(q.Instructions, prefix) || len(q.Instructions) == len(prefix) {
			return out, errTrialReceipt
		}
		if r.Phase == rerankwire.PhaseRerank {
			var item struct {
				Evidence struct{ EvidenceID, TeamID string } `json:"evidence"`
			}
			if g.GroupID != q.Name || q.Type != modelprovider.DecisionScore || g.EvidenceID == "" || seenEvidence[g.EvidenceID] ||
				json.Unmarshal(input, &item) != nil || item.Evidence.EvidenceID != g.EvidenceID || item.Evidence.TeamID != r.TeamID {
				return out, errTrialReceipt
			}
			seenEvidence[g.EvidenceID] = true
		} else if len(r.Groups) != 1 || g.GroupID != "packet" || g.QuestionName != "action" || g.EvidenceID != "" || q.Type != modelprovider.DecisionChoice {
			return out, errTrialReceipt
		}
		// Callers compare questions to the independently constructed source-level
		// question; remove only the adapter's verified exact group fence.
		q.Instructions = strings.TrimPrefix(q.Instructions, prefix)
		out.Questions = append(out.Questions, q)
		req.Groups = append(req.Groups, modelprovider.DecisionGroup{ID: g.GroupID, Questions: []modelprovider.DecisionQuestion{q}})
	}
	if modelprovider.ValidateDecisionRequest(req) != nil {
		return out, errTrialReceipt
	}
	if r.CaptureState == "no_response" {
		if r.Status != 0 || r.ResponsePresent || r.ResponseSHA256 != "" || len(response) != 0 || r.Usage != nil || r.ResolvedModel != "" ||
			r.Outcome != "failed" || r.CaptureReason != "transport" || (r.Reason != "transport" && r.Reason != "canceled" && r.Reason != "deadline") {
			return out, errTrialReceipt
		}
		return out, nil
	}
	if !r.ResponsePresent || r.ResponseSHA256 != digest(response) || r.Status < 100 || r.Status > 599 || r.CaptureReason != "" {
		return out, errTrialReceipt
	}
	reported, u, observation := observedDecisionMetadata(response)
	codec := openAIAdapter{codec{array: true, stringInput: true}}
	var got modelprovider.DecisionResult
	var parseErr error
	if r.Status == http.StatusOK && r.Reason != "canceled" && r.Reason != "deadline" {
		var wireModel string
		var wireUsage *modelprovider.DecisionUsage
		got, wireModel, wireUsage, parseErr = codec.decodeResponse(w.Model, response, w.Questions)
		// Use the same precedence as the live adapter (even on typed failure).
		if wireModel != "" {
			reported = wireModel
		}
		if wireUsage != nil {
			u = wireUsage
		}
	}
	if reported != r.ResolvedModel || !sameDecisionUsage(r.Usage, u) {
		return out, errTrialReceipt
	}
	out.ObservedUsage = observation
	if r.Reason == "canceled" || r.Reason == "deadline" {
		// A complete-looking body cannot alone prove cancellation timing.
		if r.Outcome != "failed" {
			return out, errTrialReceipt
		}
		return out, ErrEvaluationCaptureUnavailable
	}
	if r.Status != http.StatusOK {
		_, c := decisionStatusFailure(r.Status, codec.contextRejected(r.Status))
		if r.Outcome != "failed" || r.Reason != c {
			return out, errTrialReceipt
		}
		return out, nil
	}
	input := observation.InputTokens
	if u != nil {
		input = &u.InputTokens
	}
	reason := "ok"
	switch {
	case parseErr != nil:
		reason = "malformed_response"
	case input != nil && *input > rerankwire.DecisionInputTokens:
		reason = "request_invalid"
		if r.Phase == rerankwire.PhaseAssessment {
			reason = "input_budget"
		}
	default:
		if e := modelprovider.ValidateDecisionResult(req, got); e != nil {
			reason = failureReason(e)
		}
	}
	if reason != r.Reason || (reason == "ok" && r.Outcome != "validated") || (reason != "ok" && r.Outcome != "failed") {
		return out, errTrialReceipt
	}
	if reason == "ok" {
		out.Answers = got.Answers
		out.Validated = true
	}
	return out, nil
}

func sameDecisionUsage(w *rerankwire.DecisionUsage, u *modelprovider.DecisionUsage) bool {
	if w == nil || u == nil {
		return w == nil && u == nil
	}
	return *w == rerankwire.DecisionUsage(*u)
}
