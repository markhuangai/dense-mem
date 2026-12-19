package main

import (
	"bytes"
	"encoding/json"
	"errors"
	w "github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/markhuangai/dense-mem/internal/config"
	h "github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/provider/structured"
	"github.com/markhuangai/dense-mem/internal/recall"
	"github.com/markhuangai/dense-mem/internal/service/generation"
)

type hopClue struct {
	Option string `json:"id"`
	ID     string `json:"evidence_id,omitempty"`
	Space  string `json:"space_id,omitempty"`
	Text   string `json:"text,omitempty"`
	Start  int    `json:"start"`
	End    int    `json:"end"`
}

type hopAssessmentItem struct {
	ID    string `json:"evidence_id"`
	Space string `json:"space_id"`
	Text  string `json:"text"`
}

type hopAttempt struct {
	Recall     string `json:"recall_id"`
	Operation  string `json:"operation_id"`
	Assessment string `json:"assessment_id"`
	Exchange   string `json:"exchange_id"`
	Attempt    int    `json:"attempt"`
	Round      int    `json:"round"`
	Lookup     *int   `json:"lookup"`
	Route      string `json:"route"`
	Model      string `json:"model"`
	Settings   string `json:"settings_revision"`
	InputHash  string `json:"input_sha256"`
	Outcome    string `json:"outcome"`
	Selected   string `json:"selected_option"`
}

type hopAssessmentPacket struct {
	Round    int                 `json:"round"`
	Question string              `json:"question"`
	Items    []hopAssessmentItem `json:"items"`
	Options  []hopClue           `json:"options"`
}

type hopAttemptCapture struct {
	identity hopAttempt
	marker   bool
	packet   *hopAssessmentPacket
}

type hopWireIdentity struct {
	Operation   string `json:"operation_id"`
	Assessment  string `json:"assessment_id"`
	Exchange    string `json:"exchange_id"`
	Attempt     int    `json:"attempt"`
	Correlation string `json:"correlation_id"`
}

type hopWireAttempt struct {
	hopWireIdentity
	Capture     string `json:"transport_capture_state"`
	requestHash string
}

type hopWireChoice struct {
	Round  int    `json:"round"`
	Option string `json:"option"`
}

type hopWireReply struct {
	identity     hopWireIdentity
	Choice       hopWireChoice
	Complete     bool
	Parsed       bool
	OverBudget   bool
	outputTokens int
	observed     int
	repairText   string
	failure      string
	PromptTokens int64
	Status       int
	Captured     bool
	NoResponse   bool
}

const hopTrialOutputTokens = config.HopEvaluationOutputTokens
const hopTrialTokenizer = config.HopEvaluationTokenizer

func readWireChoice(status int, capture string, body []byte) hopWireReply {
	r := hopWireReply{Status: status, Captured: capture == "captured", NoResponse: capture == "no_response" && status == 0 && len(body) == 0}
	if !r.Captured {
		return r
	}
	if status < 100 || status > 599 {
		r.Captured = false
		return r
	}
	if status != 200 {
		// An upstream HTTP error, including a gateway timeout, is not a local context timeout.
		r.failure = "assessment_unavailable"
		return r
	}
	// Decode usage before judging a choice, in the same order as the transport.
	var usage struct {
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			TotalTokens      int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &usage) != nil {
		r.failure = recall.HopProviderFailureReason(modelprovider.ProviderFailureClassProtocol)
		return r
	}
	content, err := structured.CompletedOpenAIChoice(status, body)
	if err != nil {
		r.failure = recall.HopProviderFailureReason(modelprovider.ProviderFailureDetails(err).Class)
		return r
	}
	if strings.Contains(content, observability.CredentialProtectionRedacted) {
		// A protected replacement is not evidence of the original assistant bytes.
		r.Captured = false
		return r
	}
	r.PromptTokens = usage.Usage.PromptTokens
	// Short text cannot exceed the BPE limit; for larger text, the exact local count also determines the correction.
	if len(content) > hopTrialOutputTokens {
		r.outputTokens, err = modelprovider.CountTokens(content, hopTrialTokenizer)
		if err != nil {
			r.Captured = false
			return r
		}
	}
	r.Complete = true
	r.observed = max(r.outputTokens, int(usage.Usage.CompletionTokens))
	r.OverBudget = r.observed > hopTrialOutputTokens
	if r.outputTokens <= hopTrialOutputTokens {
		r.repairText = content
	}
	raw, issues := jsonstrict.ValidateResponseObject([]byte(content), "", []string{"round", "option"}, nil, nil)
	if len(issues) != 0 || json.Unmarshal(raw["round"], &r.Choice.Round) != nil || json.Unmarshal(raw["option"], &r.Choice.Option) != nil {
		return r
	}
	r.Parsed = true
	if len(r.Choice.Option) > 128 {
		// Valid option IDs are bounded; never retain unbounded provider prose.
		r.Choice.Option = ""
	}
	return r
}

func assessWireVerdict(a hopAttempt, packet *hopAssessmentPacket, reply hopWireReply, http hopHTTPReceipt, inputLimit int) bool {
	valid := reply.Parsed && reply.Choice.Round == a.Round && slices.ContainsFunc(packet.Options, func(c hopClue) bool {
		return c.Option == reply.Choice.Option
	})
	localInputOverrun := inputLimit > 0 && reply.PromptTokens > int64(inputLimit) && http.Delivered
	switch a.Outcome {
	case "validated":
		return http.Delivered && !http.LocalDeadline && !localInputOverrun && reply.Complete && valid &&
			!reply.OverBudget && reply.Choice.Option == a.Selected
	case "invalid":
		// A refusal or incomplete response does not establish a schema rejection.
		// A complete invalid choice is repairable unless a distinct local gate stopped it.
		return http.Delivered && !localInputOverrun && reply.Complete && (!valid || reply.OverBudget)
	case "failed":
		// A complete physical response does not prove local success. But it
		// cannot be relabeled a failure without independent evidence of a
		// post-transport deadline or the attested prompt-token gate.
		if reply.Complete {
			return http.LocalDeadline || localInputOverrun
		}
		return !http.Delivered && (reply.Captured || reply.NoResponse)
	}
	return false
}

func hopPhysicalIdentity(line []byte) (hopWireAttempt, bool) {
	var wire hopWireAttempt
	ok := jsonstrict.RejectDuplicateFields(line) == nil && json.Unmarshal(line, &wire) == nil &&
		timingCorrelation(wire.Exchange) != "" && timingCorrelation(wire.Assessment) != "" &&
		timingCorrelation(wire.Correlation) != "" && timingCorrelation(wire.Operation) != "" &&
		wire.Attempt >= 1 && wire.Attempt <= modelprovider.StructuredResponseLimit
	return wire, ok
}

func readHopWire(line, body []byte) (hopWireAttempt, error) {
	wire, ok := hopPhysicalIdentity(line)
	if !ok || wire.Capture != "captured" || len(body) == 0 || len(body) > maxReplayPacket ||
		bytes.Contains(body, []byte(observability.CredentialProtectionRedacted)) {
		return wire, errors.New("invalid_hop_assessment_wire_identity")
	}
	wire.requestHash = hashBytes(body)
	return wire, nil
}

type hopTranscriptTurn struct {
	requestHash string
	reply       hopWireReply
	invalid     bool
}

// Reconstruct requests in response order; a matching receipt for an individual attempt cannot attest its repair history.
func verifyHopTranscript(cfg recall.HopConfig, input []byte, packet *hopAssessmentPacket, turns [modelprovider.StructuredResponseLimit]hopTranscriptTurn) bool {
	ids := make([]string, 0, len(packet.Options))
	for _, o := range packet.Options {
		ids = append(ids, o.Option)
	}
	request := recall.HopGenerationRequest(cfg, input, packet.Round, ids)
	initialMessages := len(request.Messages)
	for i, turn := range turns {
		if turn.requestHash == "" {
			break
		}
		body, err := modelprovider.MarshalStructuredRequest(request)
		if err != nil {
			return false
		}
		if len(body) > cfg.MaxInputTokens {
			count, err := generation.FitHistory(&request, cfg.Tokenizer, cfg.MaxInputTokens, initialMessages)
			if err != nil || count > cfg.MaxInputTokens {
				return false
			}
			body, err = modelprovider.MarshalStructuredRequest(request)
			if err != nil {
				return false
			}
		}
		if hashBytes(body) != turn.requestHash {
			return false
		}
		if i+1 < len(turns) && turns[i+1].requestHash != "" {
			r := turn.reply
			if !turn.invalid || !r.Complete || r.repairText == "" && r.outputTokens <= cfg.MaxOutputTokens {
				return false
			}
			validation := recall.HopInvalidChoice()
			if r.OverBudget {
				validation = generation.OutputLimitValidation(cfg.MaxOutputTokens, r.observed)
			}
			if generation.AppendRepair(&request, r.repairText, r.outputTokens, jsonstrict.BoundIssues(validation.Errors), recall.HopGenerationCorrection) != nil {
				return false
			}
		}
	}
	return true
}

// Match only the terminal cause implied by the physical exchange; a later undispatched repair can fail independently.
func hopAssessmentCauseMatches(a hopAttempt, reply hopWireReply, http hopHTTPReceipt, inputLimit int, stop string, actual []hopMCPDegradation) bool {
	has := func(cause string) bool {
		return slices.ContainsFunc(actual, func(d hopMCPDegradation) bool { return d.Code == "recall_hop_"+cause })
	}
	cause := ""
	switch a.Outcome {
	case "failed":
		switch {
		case reply.Complete && http.LocalDeadline:
			return stop == "deadline" && has("provider_timeout")
		case reply.Complete && http.Delivered && reply.PromptTokens > int64(inputLimit):
			cause = "size"
		case reply.Captured && reply.failure != "":
			cause = reply.failure
		case reply.NoResponse:
			// Without a typed timeout, no response cannot distinguish transport failure from timeout.
			return stop == "deadline" && has("provider_timeout") ||
				stop == "assessment_unavailable" && (has("provider_timeout") || !http.TimedOut && has("assessment_unavailable"))
		}
	case "invalid":
		if a.Attempt == modelprovider.StructuredResponseLimit {
			cause = "invalid_choice"
			if reply.OverBudget {
				cause = "size"
			}
		}
	}
	return cause == "" || stop == "assessment_unavailable" && has(cause)
}

func (r *retrievalReplay) observeHopAttempt(req *replayRequest, event string, line, body []byte) error {
	bad := errors.New("invalid_hop_assessment_receipt")
	var a hopAttempt
	route, model := "generation", r.manifest.Model
	if r.rerank != nil {
		route = "decision"
		model = w.DecisionModel
	}
	if r.manifest.Strategy != "generation_hop" && !(r.rerank != nil && r.manifest.Strategy == "decision_hop") || json.Unmarshal(line, &a) != nil ||
		timingCorrelation(a.Operation) == "" || timingCorrelation(a.Assessment) == "" || timingCorrelation(a.Exchange) == "" ||
		a.Round < 1 || a.Round > 2 || a.Lookup == nil || *a.Lookup != a.Round-1 ||
		a.Recall == "" || len(a.Recall) > 128 || a.Attempt < 1 || a.Attempt > 3 || a.Route != route ||
		a.Model != model || len(a.Settings) > 128 || len(a.InputHash) != 64 ||
		a.Outcome != "validated" && a.Outcome != "invalid" && a.Outcome != "failed" ||
		(a.Outcome == "validated") != (a.Selected != "") || len(a.Selected) > 128 {
		return bad
	}
	if req.Hop == nil {
		req.Hop = &hopRequest{id: a.Operation, recall: a.Recall}
	}
	p := req.Hop
	if p.id != a.Operation || p.recall != a.Recall {
		return bad
	}
	// Compare the validated numeric value, not the address decoded for each record.
	lookup := *a.Lookup
	a.Lookup = nil
	if p.attempts == nil {
		p.attempts = map[string]*hopAttemptCapture{}
	}
	c := p.attempts[a.Exchange]
	if c == nil && len(p.attempts) < 6 {
		c = &hopAttemptCapture{identity: a}
		p.attempts[a.Exchange] = c
	}
	if c == nil || c.identity != a {
		return bad
	}
	if event == "recall_hop_assessment_attempt" {
		if c.marker {
			return bad
		}
		c.marker = true
		return nil
	}
	var packet hopAssessmentPacket
	if c.packet != nil || len(body) > maxReplayPacket || jsonstrict.RejectDuplicateFields(body) != nil ||
		hashBytes(body) != a.InputHash || json.Unmarshal(body, &packet) != nil || packet.Round != a.Round ||
		lookup != packet.Round-1 || len(packet.Items) == 0 || len(packet.Items) > 10 ||
		len(packet.Options) < 3 || len(packet.Options) > 102 || packet.Options[0].Option != "sufficient" || packet.Options[1].Option != "no_clue" {
		return bad
	}
	choices := map[string]bool{}
	for i, option := range packet.Options {
		if option.Option == "" || len(option.Option) > 128 || choices[option.Option] ||
			i > 1 && (option.ID == "" || option.Space == "" || option.Text == "" || utf8.RuneCountInString(option.Text) > 64 ||
				option.Start < 0 || option.End <= option.Start) {
			return bad
		}
		choices[option.Option] = true
	}
	if a.Selected != "" && !choices[a.Selected] {
		return bad
	}
	// Item bytes were bound by the packet hash. Keep only the choices and
	// typed decision metadata needed to verify the actual wire response.
	packet.Items = nil
	c.packet = &packet
	return nil
}

func (r *retrievalReplay) verifyHopAssessments(q h.Question, p *hopRequest, admitted map[string]string, corr string, timing h.CallTiming, actual []hopMCPDegradation) (*h.HopAssessmentWork, error) {
	bad := errors.New("missing_or_conflicting_hop_assessment_exchange")
	var count, terminal [2]int
	var assessment, input, settings [2]string
	var valid [2]*hopAttemptCapture
	var packets [2]*hopAssessmentPacket
	var turns [2][modelprovider.StructuredResponseLimit]hopTranscriptTurn
	cfg := recall.HopConfig{Model: r.manifest.Model, Tokenizer: hopTrialTokenizer, MaxInputTokens: r.manifest.ContextWindowTokens - hopTrialOutputTokens,
		MaxOutputTokens: hopTrialOutputTokens, DisableTemperature: true}
	work := &h.HopAssessmentWork{}
	timeouts, classified := 0, true
	httpAttempts := r.trialLogs.hopHTTP[corr]
	seenQueries := map[string]bool{normalizedHopQuery(q.Query): true}
	if len(httpAttempts) != len(p.attempts) {
		return nil, bad
	}
	for exchange, c := range p.attempts {
		a, body := c.identity, c.packet
		w, ok := r.trialLogs.hopWires[exchange]
		reply, haveReply := r.trialLogs.hopChoices[exchange]
		http, haveHTTP := httpAttempts[exchange]
		i := a.Round - 1
		if !c.marker || body == nil || !ok || body.Question != strings.TrimSpace(q.Query) ||
			w.Operation != p.id || w.Assessment != a.Assessment || w.Attempt != a.Attempt || w.Correlation != corr || !haveReply || reply.identity != w.hopWireIdentity || !haveHTTP ||
			!assessWireVerdict(a, body, reply, http, cfg.MaxInputTokens) ||
			(a.Round == *p.stop.Rounds && !hopAssessmentCauseMatches(a, reply, http, cfg.MaxInputTokens, p.stop.Reason, actual)) ||
			(reply.Complete && http.LocalDeadline && p.stop.Reason != "deadline") ||
			(reply.Complete && a.Outcome == "failed" && !http.LocalDeadline && p.stop.Reason != "assessment_unavailable") ||
			a.Round > *p.stop.Rounds || count[i]&(1<<a.Attempt) != 0 ||
			assessment[i] != "" && (assessment[i] != a.Assessment || input[i] != a.InputHash || settings[i] != a.Settings) {
			return nil, bad
		}
		if a.Outcome != "invalid" {
			if terminal[i] != 0 {
				return nil, bad
			}
			terminal[i] = a.Attempt
		}
		if a.Outcome == "validated" {
			valid[i] = c
		}
		packets[i] = body
		turns[i][a.Attempt-1] = hopTranscriptTurn{w.requestHash, reply, a.Outcome == "invalid"}
		work.Attempts++
		if a.Attempt > 1 {
			work.Retries++
		}
		switch {
		case http.TimedOut || reply.Status == 408 || reply.Status == 504 || reply.Status == 524:
			timeouts++
		case reply.Captured && reply.Status >= 100 && reply.Status <= 599:
			// A captured terminal HTTP status is distinct from an interrupted response.
		default:
			classified = false
		}
		assessment[i], input[i], settings[i] = a.Assessment, a.InputHash, a.Settings
		count[i] |= 1 << a.Attempt
		delete(r.trialLogs.hopWires, exchange)
		delete(r.trialLogs.hopChoices, exchange)
	}
	if timing.Rerank != 0 || timing.Assessment > 0 && len(p.attempts) == 0 || (settings[0] != settings[1] && assessment[0] != "" && assessment[1] != "") {
		return nil, bad
	}
	if classified {
		work.Timeouts = &timeouts
	}
	for i := range count {
		mask := count[i]
		rank := p.assessments[i]
		if (i < *p.stop.Rounds) != (rank != nil) || rank == nil && mask != 0 {
			return nil, bad
		}
		if rank != nil {
			if rank.InitialUS == nil || *rank.InitialUS != *p.final.InitialUS {
				return nil, bad
			}
			if _, _, err := r.proveHopRank(p, rank); err != nil {
				return nil, err
			}
			// Walk the rounds in order, after previous target receipts are
			// verified. A wire/receipt agreement alone does not prove the
			// exact feasible items, option IDs, spans, or order.
			expected, stop, err := r.replayHopPolicy(q, p, rank, admitted)
			if err != nil {
				return nil, err
			}
			if stop != "" || mask != 0 && hashBytes(expected) != input[i] {
				return nil, errors.New("hop_assessment_does_not_match_exact_policy")
			}
			if mask != 0 && !verifyHopTranscript(cfg, expected, packets[i], turns[i]) {
				return nil, errors.New("hop_assessment_transcript_does_not_match_production")
			}
		}
		if mask != 0 && mask != 2 && mask != 6 && mask != 14 || terminal[i] != 0 && 1<<terminal[i] <= mask/2 {
			return nil, bad
		}
		lookup := i + 1
		if lookup <= *p.stop.Attempted {
			c := valid[i]
			if c == nil {
				return nil, bad
			}
			at := slices.IndexFunc(c.packet.Options, func(o hopClue) bool { return o.Option == c.identity.Selected })
			if at < 2 {
				return nil, bad
			}
			if err := r.verifyHopLookup(q, p, lookup, c.packet.Options[at], seenQueries); err != nil {
				return nil, err
			}
		} else if lookup == *p.stop.Rounds {
			switch p.stop.Reason {
			case "sufficient", "no_clue":
				if valid[i] == nil || valid[i].identity.Selected != p.stop.Reason {
					return nil, bad
				}
			case "assessment_unavailable":
				// A pre-dispatch failure can lack a physical attempt; it cannot produce a refusal or exhaust response validation.
				wireRequired := slices.ContainsFunc(actual, func(d hopMCPDegradation) bool {
					return d.Code == "recall_hop_refusal" || d.Code == "recall_hop_invalid_choice"
				})
				if valid[i] != nil || terminal[i] == 0 && mask != 14 && wireRequired {
					return nil, bad
				}
			}
		}
	}
	return work, nil
}
