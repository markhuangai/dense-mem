package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"

	h "github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	decision "github.com/markhuangai/dense-mem/internal/provider/decision"
	"github.com/markhuangai/dense-mem/internal/recall"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	w "github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
)

var errDecisionProof = errors.New("invalid_or_unavailable_decision_proof")
var errDecisionExchangeCustody = errors.New("ambiguous_decision_exchange_custody")
var errRerankProjectionUnavailable = errors.New("unavailable_initial_projection")

type decisionPayloadPair struct {
	task, call, binding string
	req, resp           []byte
}
type numericInput struct {
	evidence, query, text, filters string
	rank                           int
	score                          float64
	truncated                      bool
}
type certifiedExchange struct {
	receipt     w.ExchangeReceipt
	inputs      map[string]numericInput
	answers     map[string]modelprovider.DecisionAnswer
	packetHash  string
	timed       bool
	httpFrom    int64
	httpUntil   int64
	httpKind    string
	unavailable bool
	terminal    *decision.EvaluationTaskTerminal
	taskClock   *decisionTaskClock
	usage       [4]*int64
}
type rerankPacket struct {
	scope                        w.LookupScope
	branch                       hopBranch
	channels, hydrated, refined  []string
	textRun, vectorRun, filtered bool
	candidateScores              []float64
}
type rerankFetchSummary struct {
	Requested    int    `json:"requested_limit"`
	Selection    int    `json:"selection_limit"`
	Lexical      *int   `json:"lexical_read_limit"`
	Vector       *int   `json:"vector_read_limit"`
	Prepared     *int   `json:"prepared_read_limit"`
	PreparedUsed *bool  `json:"prepared_used"`
	Round        *int   `json:"round"`
	Lookup       *int   `json:"lookup"`
	State        string `json:"search_state"`
}
type rerankCall struct {
	route         *w.RouteReceipt
	orders        map[string]w.OrderReceipt
	lookups       map[int]w.LookupReceipt
	fetch         map[string]rerankFetchSummary
	summaries     map[string]hopBranchSummary
	packets       map[string]rerankPacket
	tasks         map[string][]*certifiedExchange
	firstLookupUS *int64
	unavailable   bool
}
type rerankReplay struct {
	ownedSettings string
	cells         map[string]*rerankCall
	pending       map[string]*decisionPayloadPair
	wire          map[string]*certifiedExchange
	completions   map[string]struct{}
	custodyFailed bool
	taskOwners    map[string]string
	bytes         int
}

func newRerankReplay() *rerankReplay {
	return &rerankReplay{cells: map[string]*rerankCall{}, pending: map[string]*decisionPayloadPair{}, wire: map[string]*certifiedExchange{}, completions: map[string]struct{}{}, taskOwners: map[string]string{}}
}
func (s *searchLogs) pendingDecisionGroups() int {
	if !s.rerank {
		return 0
	}
	return len(s.replay.rerank.pending)
}
func (s *searchLogs) pendingDecisionBytes() int {
	if !s.rerank {
		return 0
	}
	return s.replay.rerank.bytes
}
func (r *retrievalReplay) cell(corr string) (*rerankCall, error) {
	if timingCorrelation(corr) == "" {
		return nil, errDecisionProof
	}
	c := r.rerank.cells[corr]
	if c == nil {
		if len(r.rerank.cells) >= maxTimingCalls {
			return nil, errDecisionProof
		}
		c = &rerankCall{orders: map[string]w.OrderReceipt{}, lookups: map[int]w.LookupReceipt{}, fetch: map[string]rerankFetchSummary{}, summaries: map[string]hopBranchSummary{}, packets: map[string]rerankPacket{}, tasks: map[string][]*certifiedExchange{}}
		r.rerank.cells[corr] = c
	}
	return c, nil
}
func (r *retrievalReplay) scope(s w.CallScope) bool {
	m, b := r.manifest, r.manifest.RerankBinding
	if r.seed == nil {
		return false
	}
	g := r.seed.Scope
	return b.ValidFor(m.WorkflowRunID, m.SourceRevision) && s.WorkflowRunID == b.WorkflowRunID && s.RunAttempt == 1 && s.JobID == b.JobID && s.Dataset == m.Dataset && s.Strategy == m.Strategy && timingCorrelation(s.CorrelationID) != "" && timingCorrelation(s.OperationID) != "" && strings.HasPrefix(s.RecallID, "rec_") && timingCorrelation(strings.TrimPrefix(s.RecallID, "rec_")) != "" && s.TeamID == g.TeamID && s.ProfileID == g.OwnerID && s.CredentialID == g.CredentialID && s.TeamID != "" && s.ProfileID != "" && s.CredentialID != ""
}
func exactDecisionObject(data []byte, out any) error {
	if len(data) == 0 || len(data) > maxReplayPacket || jsonstrict.Decode(bytes.NewReader(data), out, maxReplayPacket) != nil {
		return errDecisionProof
	}
	enc, e := json.Marshal(out)
	if e != nil || !h.ExactRerankJSONShape(data, enc) {
		return errDecisionProof
	}
	return nil
}

type decisionLogHeader struct {
	replayLogIdentity
	FirstLookupUS *int64          `json:"first_lookup_us"`
	OperationID   string          `json:"operation_id"`
	Task          string          `json:"task_id"`
	Exchange      string          `json:"exchange_id"`
	Direction     string          `json:"direction"`
	Version       int             `json:"decision_receipt_version"`
	Decision      json.RawMessage `json:"decision_receipt"`
	Binding       string          `json:"decision_binding_sha256"`
	Terminal      json.RawMessage `json:"decision_task_terminal"`
}

func (r *retrievalReplay) decisionPayload(line, body []byte) error {
	var x decisionLogHeader
	if json.Unmarshal(line, &x) != nil || r.seed == nil || x.Team != r.seed.Scope.TeamID || x.Owner != r.seed.Scope.OwnerID || x.Credential != r.seed.Scope.CredentialID || x.Version != w.ReceiptVersion || timingCorrelation(x.Correlation) == "" || timingCorrelation(x.Exchange) == "" || x.Capture != x.Exchange || timingCorrelation(x.Task) == "" || len(x.Binding) != 64 || len(body) > maxReplayPacket || r.rerank.wire[x.Exchange] != nil {
		return errDecisionProof
	}
	p := r.rerank.pending[x.Exchange]
	if p == nil {
		if len(r.rerank.pending) >= 256 {
			return errDecisionProof
		}
		p = &decisionPayloadPair{task: x.Task, call: x.Correlation, binding: x.Binding}
		r.rerank.pending[x.Exchange] = p
	}
	if p.task != x.Task || p.call != x.Correlation || p.binding != x.Binding || r.rerank.bytes+len(body) > 128<<20 {
		return errDecisionProof
	}
	switch x.Direction {
	case "request":
		if p.req != nil || p.resp != nil {
			return errDecisionProof
		}
		p.req = body
	case "response":
		if p.req == nil || p.resp != nil {
			return errDecisionProof
		}
		p.resp = body
	default:
		return errDecisionProof
	}
	r.rerank.bytes += len(body)
	return nil
}

// Only the measured Recall paths can produce these private task scopes.
func observedDecisionTask(t w.Task) bool {
	if t.Version != w.ReceiptVersion || timingCorrelation(t.TaskID) == "" || t.SettingsRevision == "" || t.Lookup < 0 || t.Lookup > 2 {
		return false
	}
	switch t.Phase {
	case w.PhaseRerank:
		return t.Round == t.Lookup && (t.Strategy == w.StrategyDecisionHop || t.Strategy == w.StrategyOrdinary && t.Lookup == 0) &&
			t.SpaceID != "" && t.SpaceGeneration > 0 && (t.SpaceKind == "private" || t.SpaceKind == "team_shared")
	case w.PhaseAssessment:
		return t.Strategy == w.StrategyDecisionHop && t.Round == t.Lookup+1 && t.Round <= 2 && t.SpaceID == "" && t.SpaceKind == "" && t.SpaceGeneration == 0
	default:
		return false
	}
}

func (r *retrievalReplay) decisionHeader(line []byte) (decisionLogHeader, error) {
	var x decisionLogHeader
	if jsonstrict.RejectDuplicateFields(line) != nil || json.Unmarshal(line, &x) != nil || r.seed == nil ||
		x.Team != r.seed.Scope.TeamID || x.Owner != r.seed.Scope.OwnerID || x.Credential != r.seed.Scope.CredentialID ||
		x.Version != w.ReceiptVersion || timingCorrelation(x.Correlation) == "" || timingCorrelation(x.Task) == "" || timingCorrelation(x.OperationID) == "" {
		return x, errDecisionProof
	}
	return x, nil
}

func (d *rerankReplay) failExchangeCustody() error {
	d.custodyFailed = true
	return errDecisionExchangeCustody
}

func (r *retrievalReplay) decisionComplete(line []byte) error {
	d := r.rerank
	x, err := r.decisionHeader(line)
	if err != nil {
		// An unowned or ambiguous completion does not describe local loss.
		return d.failExchangeCustody()
	}
	// Reserve the authenticated header's physical identity before inspecting
	// its payload, even if this occurrence never acquires a verified body.
	// Neither an exact duplicate nor a conflicting second receipt can prove
	// just one actual exchange. Empty pre-admission IDs are never reserved.
	if timingCorrelation(x.Exchange) != "" {
		if _, seen := d.completions[x.Exchange]; seen || len(d.completions) >= maxTimingCalls*observability.MaxRecallHopIntervals {
			return d.failExchangeCustody()
		}
		d.completions[x.Exchange] = struct{}{}
	}
	if len(x.Terminal) != 0 {
		return errDecisionProof
	}
	var e w.ExchangeReceipt
	if exactDecisionObject(x.Decision, &e) != nil {
		return errDecisionProof
	}
	if x.Exchange != e.ExchangeID {
		return d.failExchangeCustody()
	}
	if !r.scope(e.CallScope) || e.SettingsRevision != r.rerank.ownedSettings || x.Task != e.TaskID ||
		x.Correlation != e.CorrelationID || x.OperationID != e.OperationID {
		return d.failExchangeCustody()
	}
	c, err := r.cell(e.CorrelationID)
	if err != nil {
		return errDecisionProof
	}
	if owner, ok := d.taskOwners[e.TaskID]; ok && owner != e.CorrelationID {
		return d.failExchangeCustody()
	}
	if c.route == nil {
		return errDecisionProof
	}
	if c.route.CallScope != e.CallScope {
		return d.failExchangeCustody()
	}
	prepack := e.Batch == 0 && e.Attempt == 0 && !e.Dispatched
	rows := c.tasks[e.TaskID]
	for _, a := range rows {
		// One task scope and one receipt per batch/attempt. A second
		// independently identified exchange cannot occupy the same slot.
		if a.terminal != nil || a.receipt.Task != e.Task || (a.receipt.Batch == e.Batch && a.receipt.Attempt == e.Attempt) || prepack || a.receipt.Batch == 0 {
			return d.failExchangeCustody()
		}
	}
	if !observedDecisionTask(e.Task) || e.Provider != w.DecisionProvider || e.RequestedModel != w.DecisionModel ||
		len(e.Groups) > 50 || e.ElapsedUS < 0 {
		return errDecisionProof
	}
	if e.Dispatched {
		if !e.Admitted || timingCorrelation(e.ExchangeID) == "" || d.wire[e.ExchangeID] != nil || len(e.Groups) == 0 ||
			(e.Outcome != "validated" && e.Outcome != "failed") {
			return errDecisionProof
		}
	} else if e.ExchangeID != "" || len(e.Groups) != 0 || e.Outcome != "not_dispatched" {
		return errDecisionProof
	}
	limit := decision.EvaluationDecisionAttemptLimit()
	if !prepack && (e.Batch < 1 || e.Batch > 50 || e.Attempt < 1 || e.Attempt > limit) {
		return errDecisionProof
	}
	if len(rows) >= 50*limit || len(c.tasks) >= 16 && rows == nil {
		return errDecisionProof
	}
	// Retain the closed observation before decoding private bodies. It is
	// countable only after independent actual HTTP timing matches; malformed or
	// missing payloads still invalidate the task and disclose no inferred usage.
	a := &certifiedExchange{receipt: e, unavailable: true}
	if e.Dispatched {
		r.rerank.wire[e.ExchangeID] = a
	}
	r.rerank.taskOwners[e.TaskID] = e.CorrelationID
	c.tasks[e.TaskID] = append(rows, a)
	var req, resp []byte
	if p := r.rerank.pending[e.ExchangeID]; p != nil {
		req, resp = p.req, p.resp
		delete(r.rerank.pending, e.ExchangeID)
		r.rerank.bytes -= len(req) + len(resp)
		if p.task != e.TaskID || p.call != e.CorrelationID || p.binding != decision.EvaluationDecisionBinding(e.Task, e.ExchangeID, e.Batch, e.Attempt, e.Groups) {
			return errDecisionProof
		}
	}
	v, err := decision.ReplayDecisionExchange(e, req, resp)
	if err != nil || v.Validated != (e.Outcome == "validated") {
		return errDecisionProof
	}
	// These are verified response fields independently of whether the
	// candidate/packet can later be reconciled with the captured search.
	if e.Dispatched {
		obs := v.ObservedUsage
		for i, n := range []*int{obs.InputTokens, obs.OutputTokens, obs.CachedTokens, obs.CacheWriteTokens} {
			if n != nil {
				x := int64(*n)
				if x < 0 || x > 1<<31 {
					a.usage = [4]*int64{}
					return errDecisionProof
				}
				a.usage[i] = &x
			}
		}
	}
	a.inputs = map[string]numericInput{}
	if e.RequestPresent {
		if len(v.Inputs) != len(e.Groups) || len(v.Questions) != len(e.Groups) {
			return errDecisionProof
		}
		for i, g := range e.Groups {
			raw := v.Inputs[g.GroupID]
			if raw == nil || v.Questions[i].Name != g.QuestionName {
				return errDecisionProof
			}
			if e.Phase == w.PhaseAssessment {
				group, err := recall.HopDecisionRequestGroup(raw)
				if err != nil || len(e.Groups) != 1 || g.EvidenceID != "" || group.ID != g.GroupID || len(group.Questions) != 1 || !reflect.DeepEqual(group.Questions[0], v.Questions[i]) {
					return errDecisionProof
				}
				a.packetHash = hashJSONValue(group.Input)
				continue
			}
			var z struct {
				Query    string               `json:"query"`
				Topics   json.RawMessage      `json:"topic_ids"`
				Valid    json.RawMessage      `json:"valid_at"`
				Known    json.RawMessage      `json:"known_at"`
				Evidence rc.RecallEvidenceHit `json:"evidence"`
			}
			if exactDecisionObject(raw, &z) != nil || !reflect.DeepEqual(v.Questions[i], recall.RerankEvidenceQuestion(g.QuestionName, false)) {
				return errDecisionProof
			}
			b := z.Evidence
			meta, present := r.seed.RerankMetadata[g.EvidenceID]
			if !present || b.EvidenceID != g.EvidenceID || b.TeamID != e.TeamID || b.SpaceKind != e.SpaceKind || e.SpaceID != r.seed.Scope.SpaceID || e.SpaceGeneration != r.seed.Scope.Generation || b.ContextTruncated || len(b.EquivalentEvidenceIDs) != 0 || b.EquivalentsTruncated || b.Context != r.seed.Canonical[g.EvidenceID].Content || b.Source != meta.Source || b.SourceType != meta.SourceType || !b.CreatedAt.Equal(meta.CreatedAt) || !knownHopSearchState(b.SearchState) {
				return errDecisionProof
			}
			a.inputs[g.GroupID] = numericInput{evidence: b.EvidenceID, text: hashBytes([]byte(b.Context)), truncated: b.ContextTruncated, rank: b.Rank, query: z.Query, score: b.Score, filters: hashJSONValue([]json.RawMessage{z.Topics, z.Valid, z.Known})}
		}
	}
	a.answers = v.Answers
	a.unavailable = false
	return nil
}

// The provider emits this only after it has collected all started batches.
// No sorting or inference from a candidate's fallback marker can stand in
// for the single exact terminal task receipt.
func (r *retrievalReplay) decisionTaskCompleted(line []byte) error {
	x, err := r.decisionHeader(line)
	if err != nil || len(x.Decision) != 0 || x.Exchange != "" {
		return errDecisionProof
	}
	var t decision.EvaluationTaskTerminal
	if exactDecisionObject(x.Terminal, &t) != nil || !r.scope(t.CallScope) || !observedDecisionTask(t.Task) || t.SettingsRevision != r.rerank.ownedSettings ||
		x.Task != t.TaskID || x.Correlation != t.CorrelationID || x.OperationID != t.OperationID || !validDecisionTerminal(t) {
		return errDecisionProof
	}
	c := r.rerank.cells[t.CorrelationID]
	if c == nil || c.route == nil || c.route.CallScope != t.CallScope || r.rerank.taskOwners[t.TaskID] != t.CorrelationID {
		return errDecisionProof
	}
	rows := c.tasks[t.TaskID]
	if len(rows) == 0 {
		return errDecisionProof
	}
	receipts, physical := 0, 0
	for _, v := range rows {
		e := v.receipt
		if v.terminal != nil || e.Task != t.Task {
			return errDecisionProof
		}
		if e.Batch > 0 {
			receipts++
		}
		if e.Dispatched {
			physical++
		}
	}
	if receipts != t.ReceiptCount || physical != t.DispatchedCount {
		return errDecisionProof
	}
	for _, v := range rows {
		v.terminal = &t
	}
	return nil
}

func validDecisionTerminal(t decision.EvaluationTaskTerminal) bool {
	if t.BatchCount < 0 || t.BatchCount > 50 || t.AttemptLimit != decision.EvaluationDecisionAttemptLimit() ||
		t.StartedWaves < 0 || t.StartedWaves > t.AttemptLimit || (t.StartedWaves == 0) != (t.BatchCount == 0) ||
		t.ReceiptCount < 0 || t.ReceiptCount > t.StartedWaves*t.BatchCount || t.DispatchedCount < 0 || t.DispatchedCount > t.ReceiptCount || t.ElapsedUS < 0 {
		return false
	}
	if t.Outcome == "validated" {
		return t.Reason == "ok" && t.DispatchedCount > 0
	}
	if t.Outcome != "failed" {
		return false
	}
	switch t.Reason {
	case "canceled", "deadline", "malformed_response", "refusal", "authentication", "request_invalid", "input_budget", "response_too_large",
		modelprovider.ProviderFailureClassTransport, modelprovider.ProviderFailureClassRateLimited, modelprovider.ProviderFailureClassHTTPClient,
		modelprovider.ProviderFailureClassHTTPServer, modelprovider.ProviderFailureClassHTTPUnexpected, modelprovider.ProviderFailureClassProviderUnavailable:
		return true
	default:
		return false
	}
}

func namedGroup(i int) string { return "evidence_" + strconv.Itoa(i) }

type decisionTaskClock struct {
	from, until int64
	outcome     string
}

func taskClockOutcome(t decision.EvaluationTaskTerminal) string {
	switch {
	case t.Outcome == "validated":
		return "success"
	case t.Reason == "canceled":
		return "cancellation"
	case t.Reason == "deadline":
		return "deadline_exceeded"
	default:
		return "error"
	}
}

func (d *rerankReplay) matchTaskClock(corr string, s stageInterval) bool {
	c := d.cells[corr]
	if c == nil || s.Stage != "decision_task" || s.Exchange != "" || s.DecisionHTTP != nil || len(s.DecisionTaskSHA256) != 64 ||
		s.Offset < 0 || s.Duration < 0 || s.Offset > math.MaxInt64-s.Duration {
		return false
	}
	var hit []*certifiedExchange
	for _, rows := range c.tasks {
		if len(rows) == 0 || rows[0].terminal == nil {
			continue
		}
		t := rows[0].terminal
		if decision.EvaluationDecisionTaskBinding(t.Task) != s.DecisionTaskSHA256 {
			continue
		}
		if hit != nil || rows[0].taskClock != nil || t.CorrelationID != corr || s.Duration != t.ElapsedUS || s.Outcome != taskClockOutcome(*t) {
			return false
		}
		hit = rows
	}
	if hit == nil {
		return false
	}
	clock := &decisionTaskClock{from: s.Offset, until: s.Offset + s.Duration, outcome: s.Outcome}
	for _, x := range hit {
		x.taskClock = clock
	}
	return true
}

func (d *rerankReplay) unclaimedHTTP(corr, phase string, span stageInterval) *certifiedExchange {
	x := d.wire[span.Exchange]
	if x == nil || x.timed || span.DecisionTaskSHA256 != "" || span.DecisionHTTP == nil || !span.DecisionHTTP.Valid() ||
		span.Offset < 0 || span.Duration < 0 || span.Offset > math.MaxInt64-span.Duration {
		return nil
	}
	e := x.receipt
	if !e.Dispatched || !e.Admitted || e.ExchangeID != span.Exchange || e.Phase != phase || e.CorrelationID != corr ||
		span.Stage != phase+"_http" || span.Duration != e.ElapsedUS || span.DecisionHTTP.Status != e.Status ||
		span.DecisionHTTP.BindingSHA256 != decision.EvaluationDecisionBinding(e.Task, e.ExchangeID, e.Batch, e.Attempt, e.Groups) ||
		!matchingDecisionDisposition(e, span) {
		return nil
	}
	return x
}

func (x *certifiedExchange) markHTTP(span stageInterval) {
	x.timed, x.httpFrom, x.httpUntil, x.httpKind = true, span.Offset, span.Offset+span.Duration, span.Outcome
}

func (d *rerankReplay) matchHTTP(corr, phase string, span stageInterval) bool {
	x := d.unclaimedHTTP(corr, phase, span)
	if x == nil {
		return false
	}
	x.markHTTP(span)
	return true
}

// A delivered HTTP 200 can contain a refused or invalid typed answer. Keeping
// these dispositions separate prevents both false failure and false success.
func matchingDecisionDisposition(e w.ExchangeReceipt, span stageInterval) bool {
	d := span.DecisionHTTP.Disposition
	switch e.CaptureState {
	case "captured":
		if d != observability.DecisionHTTPComplete {
			return false
		}
	case "no_response":
		if d != observability.DecisionHTTPNoResponse {
			return false
		}
	case "interrupted":
		if d != observability.DecisionHTTPBodyInterrupted {
			return false
		}
	case "unavailable":
		if e.CaptureReason == "body_limit" && d != observability.DecisionHTTPBodyLimit {
			return false
		}
	default:
		return false
	}
	if e.Outcome == "validated" && (d != observability.DecisionHTTPComplete || e.Status != http.StatusOK) {
		return false
	}
	switch d {
	case observability.DecisionHTTPComplete:
		return (e.Status == http.StatusOK && span.Outcome == "success") ||
			(e.Status != http.StatusOK && span.Outcome == "error" && e.Outcome == "failed")
	case observability.DecisionHTTPNoResponse, observability.DecisionHTTPBodyInterrupted:
		return e.Outcome == "failed" && (e.Reason == "transport" || e.Reason == "canceled" || e.Reason == "deadline") &&
			(span.Outcome == "error" || span.Outcome == "cancellation" || span.Outcome == "deadline_exceeded")
	case observability.DecisionHTTPBodyLimit:
		return e.Outcome == "failed" && span.Outcome == "error" &&
			(e.Phase == w.PhaseRerank && e.Reason == "malformed_response" || e.Phase == w.PhaseAssessment && e.Reason == "response_too_large")
	default:
		return false
	}
}

func (x *certifiedExchange) countObservedHTTP(totals map[string]h.UsageTotals) {
	key := "decision_" + x.receipt.Phase
	t := totals[key]
	t.Attempts++
	if x.usage[0] == nil && x.usage[1] == nil {
		t.Unavailable++
	} else {
		t.Partial++ // No independent total token field is certified here.
	}
	if x.usage[0] != nil {
		t.Input += *x.usage[0]
		t.InputAttempts++
	}
	if x.usage[1] != nil {
		t.Output += *x.usage[1]
		t.OutputAttempts++
	}
	totals[key] = t
}

type decisionWave struct {
	batches         map[int]bool
	physical        int
	validated       int
	malformed       int
	firstUS, lastUS int64
	hasHTTP         bool
	noDispatch      bool
	failure         map[string]bool
}

func (w *decisionWave) record(x *certifiedExchange) bool {
	e := x.receipt
	if w.batches == nil {
		w.batches, w.failure = map[int]bool{}, map[string]bool{}
	}
	if w.batches[e.Batch] {
		return false
	}
	w.batches[e.Batch] = true
	if e.Dispatched {
		if x.httpFrom < 0 || x.httpUntil < x.httpFrom || x.httpUntil-x.httpFrom != e.ElapsedUS {
			return false
		}
		w.physical++
		if !w.hasHTTP {
			w.firstUS, w.lastUS, w.hasHTTP = x.httpFrom, x.httpUntil, true
		} else {
			w.firstUS, w.lastUS = min(w.firstUS, x.httpFrom), max(w.lastUS, x.httpUntil)
		}
	} else {
		w.noDispatch = true
	}
	switch e.Outcome {
	case "validated":
		if !e.Dispatched || e.Reason != "ok" {
			return false
		}
		w.validated++
	case "failed":
		if !e.Dispatched || e.Reason == "" || e.Reason == "ok" {
			return false
		}
		if e.Reason == "malformed_response" {
			w.malformed++
		} else {
			w.failure[e.Reason] = true
		}
	case "not_dispatched":
		if e.Dispatched || e.Reason != "not_admitted" && e.Reason != "not_dispatched" {
			return false
		}
	default:
		return false
	}
	return true
}

func (w decisionWave) canRegenerate(planned int) bool {
	return len(w.batches) == planned && w.physical == planned && w.malformed > 0 && w.validated+w.malformed == planned
}

func decisionTerminalSucceeded(rows []*certifiedExchange) bool {
	return len(rows) > 0 && rows[0].terminal != nil && rows[0].terminal.Outcome == "validated"
}

// Use only after task verification: a provider response may have validated
// before a real cancellation dropped the complete logical task's answers.
func decisionTerminalInterrupted(rows []*certifiedExchange) bool {
	if len(rows) == 0 || rows[0].terminal == nil || rows[0].taskClock == nil {
		return false
	}
	t := rows[0].terminal
	return t.Outcome == "failed" && (t.Reason == "deadline" || t.Reason == "canceled") &&
		rows[0].taskClock.outcome == taskClockOutcome(*t)
}

func verifyDecisionTask(rows []*certifiedExchange, task string, scope w.LookupScope, phase, space, kind string, generation int64, settings string) ([]*certifiedExchange, h.DecisionWork, error) {
	var out h.DecisionWork
	bad := func() ([]*certifiedExchange, h.DecisionWork, error) { return nil, h.DecisionWork{}, errDecisionProof }
	if len(rows) == 0 || rows[0].terminal == nil {
		return bad()
	}
	t, clock := rows[0].terminal, rows[0].taskClock
	if clock == nil || clock.from < 0 || clock.until < clock.from || clock.until-clock.from != t.ElapsedUS ||
		clock.outcome != taskClockOutcome(*t) || !validDecisionTerminal(*t) || t.TaskID != task || t.LookupScope != scope || t.Phase != phase || t.SpaceID != space ||
		t.SpaceKind != kind || t.SpaceGeneration != generation || t.SettingsRevision != settings {
		return bad()
	}
	isCutoff := t.Reason == "canceled" || t.Reason == "deadline"
	out.Tasks = 1
	if t.ReceiptCount == 0 {
		e := rows[0].receipt
		if len(rows) != 1 || rows[0].unavailable || rows[0].timed || e.Task != t.Task || e.Admitted || e.Dispatched ||
			e.Batch != 0 || e.Attempt != 0 || e.Reason != t.Reason || e.Outcome != "not_dispatched" ||
			(!isCutoff && (t.StartedWaves != 0 || t.Reason != "request_invalid" && t.Reason != "input_budget")) ||
			(isCutoff && t.StartedWaves > 1) {
			return bad()
		}
		out.NotDispatched, out.Failed = 1, 1
		if t.Reason == "deadline" {
			out.Timeouts = 1
		}
		return rows, out, nil
	}
	if len(rows) != t.ReceiptCount || t.StartedWaves < 1 {
		return bad()
	}
	waves := make([]decisionWave, t.StartedWaves)
	seenGroups, seenExchanges := map[string]bool{}, map[string]bool{}
	groupsByBatch := map[int][]w.GroupRef{}
	batches := map[int]bool{}
	lastWave := 0
	for _, x := range rows {
		e := x.receipt
		if x.unavailable || x.terminal != t || x.taskClock != clock || e.Task != t.Task || e.Dispatched != x.timed || e.Batch < 1 || e.Batch > t.BatchCount ||
			e.Attempt < 1 || e.Attempt > t.StartedWaves || e.Attempt < lastWave || e.Attempt > lastWave+1 ||
			!waves[e.Attempt-1].record(x) {
			return bad()
		}
		lastWave = e.Attempt
		batches[e.Batch] = true
		if e.Attempt > 1 {
			out.Retries++
		}
		if e.Dispatched {
			// Offsets and durations are each floored to microseconds, so an
			// end reconstructed from the task window can differ by one.
			if seenExchanges[e.ExchangeID] || timingCorrelation(e.ExchangeID) == "" || len(e.Groups) == 0 ||
				x.httpFrom < clock.from || x.httpUntil-clock.until > 1 {
				return bad()
			}
			seenExchanges[e.ExchangeID] = true
			if g, ok := groupsByBatch[e.Batch]; ok {
				if !slices.Equal(g, e.Groups) {
					return bad()
				}
			} else {
				for _, g := range e.Groups {
					if g.GroupID == "" || seenGroups[g.GroupID] {
						return bad()
					}
					seenGroups[g.GroupID] = true
				}
				groupsByBatch[e.Batch] = e.Groups
			}
			out.Requests++
		} else {
			out.NotDispatched++
		}
		if e.Outcome == "validated" {
			out.Validated++
		} else {
			out.Failed++
		}
		if e.Reason == "deadline" || x.httpKind == "deadline_exceeded" || e.Status == 408 || e.Status == 504 || e.Status == 524 {
			out.Timeouts++
		}
		if e.ResolvedModel != "" {
			out.ModelReported++
			if e.ResolvedModel == e.RequestedModel {
				out.ModelConfigured++
			} else {
				out.ModelOther++
			}
		}
		counts := []*int{&out.InputReports, &out.OutputReports, &out.CachedReports, &out.CacheWriteReports}
		tokens := []*int64{&out.InputTokens, &out.OutputTokens, &out.CachedTokens, &out.CacheWriteTokens}
		for k, n := range x.usage {
			if n != nil {
				if *n < 0 || *n > 1<<31 {
					return bad()
				}
				(*counts[k])++
				*tokens[k] += *n
			}
		}
	}
	if out.Requests != t.DispatchedCount {
		return bad()
	}
	out.Batches = len(batches)
	// All previous waves must finish *completely*, even though their batches
	// can overlap and their completion order can vary within that wave.
	var previousEnd int64
	for i, wave := range waves {
		if wave.hasHTTP {
			if i > 0 && wave.firstUS < previousEnd {
				return bad()
			}
			previousEnd = wave.lastUS
		}
		if i+1 < len(waves) && !wave.canRegenerate(t.BatchCount) {
			return bad()
		}
	}
	final := waves[len(waves)-1]
	switch {
	case t.Outcome == "validated":
		if final.validated != t.BatchCount || final.physical != t.BatchCount {
			return bad()
		}
	case t.Reason == "malformed_response":
		if t.StartedWaves != t.AttemptLimit || !final.canRegenerate(t.BatchCount) {
			return bad()
		}
	case isCutoff:
		// An actual deadline or cancellation can cut a wave short, including
		// killing the queue before the final wave begins any HTTP. A task
		// receipt with the observed terminal stop is required in either case.
	default:
		admissionOnlyReason := t.Reason == "request_invalid" || t.Reason == "authentication" || t.Reason == modelprovider.ProviderFailureClassProviderUnavailable
		if !final.failure[t.Reason] && !(final.noDispatch && admissionOnlyReason) {
			return bad()
		}
	}
	// Give result-order consumers the provider's batch ordering only *after*
	// validating both encounter order and monotonic actual HTTP intervals.
	ordered := slices.Clone(rows)
	slices.SortFunc(ordered, func(a, b *certifiedExchange) int {
		if x := a.receipt.Attempt - b.receipt.Attempt; x != 0 {
			return x
		}
		return a.receipt.Batch - b.receipt.Batch
	})
	return ordered, out, nil
}
func sumDecisionWork(a *h.DecisionWork, b h.DecisionWork) {
	a.Tasks += b.Tasks
	a.Batches += b.Batches
	a.Requests += b.Requests
	a.Retries += b.Retries
	a.NotDispatched += b.NotDispatched
	a.Validated += b.Validated
	a.Failed += b.Failed
	a.Timeouts += b.Timeouts
	a.ModelReported += b.ModelReported
	a.ModelConfigured += b.ModelConfigured
	a.ModelOther += b.ModelOther
	a.InputReports += b.InputReports
	a.OutputReports += b.OutputReports
	a.CachedReports += b.CachedReports
	a.CacheWriteReports += b.CacheWriteReports
	a.InputTokens += b.InputTokens
	a.OutputTokens += b.OutputTokens
	a.CachedTokens += b.CachedTokens
	a.CacheWriteTokens += b.CacheWriteTokens
}
func matchRerankTask(o w.OrderReceipt, p rerankPacket, rows []*certifiedExchange, filter string) (h.DecisionWork, error) {
	var work h.DecisionWork
	bad := func() (h.DecisionWork, error) { return work, errDecisionProof }
	if o.Status == w.OrderSkipped {
		if o.TaskID != "" || len(o.ExchangeIDs)+len(o.Scores) != 0 || o.Reason != "empty_shortlist" && o.Reason != "projection_unhealthy" || o.Reason == "empty_shortlist" && len(o.Before) != 0 || o.Reason == "projection_unhealthy" && (!p.branch.degraded && !hopProjectionDegraded(p.branch.searchState) || o.Lookup == 0) || !slices.Equal(o.After, p.branch.selected) {
			return bad()
		}
		return work, nil
	}
	if timingCorrelation(o.TaskID) == "" || len(o.Before) == 0 || o.Status != w.OrderScored && o.Status != w.OrderDegraded {
		return bad()
	}
	sorted, cost, e := verifyDecisionTask(rows, o.TaskID, o.LookupScope, w.PhaseRerank, o.SpaceID, o.SpaceKind, o.SpaceGeneration, o.SettingsRevision)
	if e != nil {
		return bad()
	}
	work = cost
	groups := map[string]w.Candidate{}
	for _, v := range o.Before {
		groups[v.GroupID] = v
	}
	succeeded := decisionTerminalSucceeded(sorted)
	maxAttempt := sorted[0].terminal.StartedWaves
	answers := map[string]modelprovider.DecisionAnswer{}
	asked := map[string]bool{}
	var exchangeIDs []string
	lastBatches := 0
	for _, x := range sorted {
		e := x.receipt
		if e.Attempt == maxAttempt {
			lastBatches++
		}
		if e.Dispatched {
			exchangeIDs = append(exchangeIDs, e.ExchangeID)
		}
		for _, g := range e.Groups {
			b, ok := groups[g.GroupID]
			if !ok || b.GroupRef != g {
				return bad()
			}
			asked[g.GroupID] = true
			if e.RequestPresent {
				v, ok := x.inputs[g.GroupID]
				if !ok || v.evidence != b.EvidenceID || v.text != b.SHA256 || v.truncated != b.Truncated || v.rank != b.Rank || v.query != p.branch.query || v.filters != filter || b.Rank < 1 || b.Rank > len(p.candidateScores) || v.score != p.candidateScores[b.Rank-1] {
					return bad()
				}
			}
			if succeeded && e.Outcome == "validated" && e.Attempt == maxAttempt {
				a, present := x.answers[g.QuestionName]
				if !present || a.Score == nil || a.Confidence == nil {
					return bad()
				}
				if _, dup := answers[g.GroupID]; dup {
					return bad()
				}
				answers[g.GroupID] = a
			}
		}
	}
	if !slices.Equal(o.ExchangeIDs, exchangeIDs) {
		return bad()
	}
	if o.Status == w.OrderDegraded {
		if succeeded || o.Reason != "optional_provider_failure" || len(o.Scores) != 0 || !slices.Equal(o.After, p.branch.selected) {
			return bad()
		}
		return work, nil
	}
	if !succeeded || o.Reason != "complete_valid_score_distribution" || lastBatches != work.Batches || len(answers) != len(o.Before) || len(asked) != len(o.Before) || len(o.Scores) != len(o.Before) {
		return bad()
	}
	for i, b := range o.Before {
		score := o.Scores[i]
		a := answers[b.GroupID]
		if a.Score == nil || a.Confidence == nil || score.GroupID != b.GroupID || score.Score != *a.Score || score.Confidence != *a.Confidence || !maps.Equal(score.Probabilities, a.Probabilities) {
			return bad()
		}
	}
	expected := slices.Clone(o.Before)
	slices.SortStableFunc(expected, func(a, b w.Candidate) int {
		x, y := *answers[a.GroupID].Score, *answers[b.GroupID].Score
		if x > y {
			return -1
		}
		if x < y {
			return 1
		}
		return 0
	})
	if !slices.EqualFunc(expected, o.After, func(a w.Candidate, id string) bool { return a.EvidenceID == id }) {
		return bad()
	}
	return work, nil
}
