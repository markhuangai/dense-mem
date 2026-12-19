package decisionprovider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"golang.org/x/sync/errgroup"
)

const (
	completeAttempts = 2
	bpeBoundarySlack = 16
)

type Provider struct {
	adapter   adapter
	config    config.DecisionProviderConfig
	client    *http.Client
	gate      modelprovider.ConcurrencyGate
	tokenizer string
	counter   *modelprovider.TokenCounter
	logger    observability.LogProvider
	protector observability.DiagnosticProtector
	metrics   observability.DiscoverabilityMetrics
	endpoint  string
}

var _ modelprovider.DecisionProvider = (*Provider)(nil)

func New(cfg config.DecisionProviderConfig, tokenizer string, client *http.Client, logger observability.LogProvider, protector observability.DiagnosticProtector, metrics observability.DiscoverabilityMetrics) (*Provider, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	counter, err := modelprovider.NewTokenCounter(tokenizer)
	if err != nil {
		return nil, fmt.Errorf("decision tokenizer: %w", err)
	}
	if logger == nil || protector == nil {
		return nil, fmt.Errorf("decision logging and credential protection are required")
	}
	if client == nil {
		client = &http.Client{}
	}
	copyClient := *client
	// Redirects must not replay a private credential or an admitted evidence body.
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if cfg.AuthMode == "" {
		cfg.AuthMode = config.DecisionAPIKey
	}
	a, err := newAdapter(cfg)
	if err != nil {
		return nil, err
	}
	return &Provider{adapter: a, config: cfg, client: &copyClient, gate: modelprovider.NewConcurrencyGate(cfg.MaxConcurrency), tokenizer: tokenizer, counter: counter, logger: logger, protector: protector, metrics: metrics, endpoint: strings.TrimRight(cfg.APIURL, "/") + a.route()}, nil
}

type batch struct {
	body      []byte
	questions []modelprovider.DecisionQuestion
	groups    []rerankwire.GroupRef // versioned receipts only, in actual wire question order
	tokens    int
}

func (p *Provider) Decide(ctx context.Context, request modelprovider.DecisionRequest) (result modelprovider.DecisionResult, err error) {
	effective := *p
	if request.MaxInputTokens != 0 || request.MaxQuestionInputTokens != 0 || request.ConfigurationError != "" {
		effective.config.MaxInputTokens = request.MaxInputTokens
		effective.config.MaxQuestionInputTokens = request.MaxQuestionInputTokens
	}
	p = &effective
	started := time.Now()
	parentCtx := ctx
	ctx, cancel := context.WithTimeout(ctx, time.Duration(p.config.TimeoutSeconds)*time.Second)
	defer cancel()
	ctx = requestctx.WithSynchronizedProgress(ctx)
	task, trial := rerankwire.TaskFromContext(ctx)
	if trial {
		ctx = modelprovider.WithAdmissionPayloadProtection(ctx)
		// Use the actual authenticated adapter key as well as the caller's
		// existing protected values. Never place headers in captures.
		ctx = observability.WithAuthenticationSecrets(ctx, append(observability.AuthenticationSecretsFromContext(ctx), p.config.APIKey)...)
	}
	attrs := p.attributes(request)
	if trial {
		attrs = append(attrs, attr("task_id", task.TaskID), attr("decision_receipt_version", task.Version))
		ctx = observability.WithSinkSuppressed(ctx)
	}
	p.log(ctx, slog.LevelInfo, "decision.task.started", append(attrs, attr("action", "evaluate"))...)
	var trialBatches, trialWaves int
	defer func() {
		level, action := slog.LevelInfo, "return_complete_answers"
		if err != nil {
			level, action = slog.LevelError, "fail_task"
		}
		fields := append(append([]observability.LogAttr{}, attrs...), attr("action", action), attr("total_ms", time.Since(started).Milliseconds()), attr("receipt_count", len(result.Receipts)))
		if trial {
			n := 0
			for _, receipt := range result.Receipts {
				if receipt.ExchangeID != "" {
					n++
				}
			}
			fields = append(fields, attr("dispatched_count", n))
			ended := time.Now()
			observability.RecordMCPDecisionTaskInterval(ctx, started, ended, err, EvaluationDecisionTaskBinding(task))
			terminal := EvaluationTaskTerminal{Task: task, BatchCount: trialBatches, AttemptLimit: completeAttempts, StartedWaves: trialWaves,
				ReceiptCount: len(result.Receipts), DispatchedCount: n, ElapsedUS: ended.Sub(started).Microseconds(), Outcome: "validated", Reason: "ok"}
			if err != nil {
				terminal.Outcome, terminal.Reason = "failed", failureReason(err)
				if len(result.Receipts) == 0 {
					terminal.Reason = evaluationUnstartedReason(err)
					p.recordTrialNotStarted(ctx, task, err)
				}
			}
			numeric, _ := json.Marshal(terminal)
			fields = append(fields, attr("decision_task_terminal", json.RawMessage(numeric)))
		}
		if err != nil {
			fields = append(fields, attr("reason_code", failureReason(err)))
			if !modelprovider.AdmissionPayloadProtection(ctx) {
				fields = append(fields, attr("error", err.Error()))
			}
		}
		p.log(ctx, level, "decision.task.completed", fields...)
	}()
	if err = ctx.Err(); err != nil {
		return result, err
	}
	if trial && (!validTrialDecision(task, request, p.config) || p.endpoint != rerankwire.DecisionEndpoint+"/decisions") {
		return result, p.failure("Decision task does not match its authenticated route and frozen settings", "request_invalid", 0, nil)
	}
	if err = modelprovider.ValidateDecisionRequest(request); err != nil {
		return result, p.failure("invalid decision request", "request_invalid", 0, err)
	}
	if err = config.ValidateDecisionTokenBudgets(p.config.Provider, p.config.LongContextEnabled, p.config.MaxInputTokens, p.config.MaxQuestionInputTokens); err != nil || request.ConfigurationError != "" {
		if err == nil {
			err = errors.New(request.ConfigurationError)
		}
		reason := "exceeds_provider_ceiling"
		if p.config.MaxQuestionInputTokens > p.config.MaxInputTokens {
			reason = "question_exceeds_request"
		}
		p.log(ctx, slog.LevelError, "decision.configuration.invalid", append(attrs, attr("reason_code", reason), attr("error", err.Error()))...)
		return result, p.failure("invalid effective decision token budgets", "request_invalid", 0, err)
	}
	packAttrs := attrs
	if trial {
		// A denied shortlist must not leave candidate references or questions
		// in the console before the transport's fresh admission succeeds.
		packAttrs = nil
	}
	batches, err := p.pack(ctx, request.Groups, packAttrs)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		fields := append(attrs, attr("action", "reject_before_dispatch"), attr("reason_code", "configured_context_limit"))
		if !trial {
			fields = append(fields, attr("error", err.Error()))
		}
		p.log(ctx, slog.LevelWarn, "decision.context.rejected", fields...)
		return result, p.failure("decision request exceeds configured limits or cannot be encoded", "request_invalid", 0, err)
	}
	attrs = append(attrs, attr("batch_count", len(batches)))
	trialBatches = len(batches)
	for attempt := 1; attempt <= completeAttempts; attempt++ {
		trialWaves = attempt
		type batchResult struct {
			result  modelprovider.DecisionResult
			receipt modelprovider.DecisionReceipt
			err     error
			started bool
		}
		batchResults := make([]batchResult, len(batches))
		queueCtx, stopPending := context.WithCancel(ctx)
		var group errgroup.Group
		group.SetLimit(p.config.MaxConcurrency)
		for index, item := range batches {
			if queueCtx.Err() != nil {
				break
			}
			if index >= p.config.MaxConcurrency {
				requestctx.ReportProgress(ctx, requestctx.ProgressUpdate{Stage: "provider_wait", Batch: index + 1, Batches: len(batches)})
			}
			group.Go(func() error {
				started := time.Now()
				wait := observability.StartMCPStage(queueCtx, "provider_wait")
				acquireErr := modelprovider.AcquireConcurrency(queueCtx, p.gate)
				wait.Finish(acquireErr)
				if acquireErr != nil {
					return nil
				}
				defer modelprovider.ReleaseConcurrency(p.gate)
				if queueCtx.Err() != nil {
					return nil
				}
				providerTiming := observability.StartMCPStage(ctx, "provider_attempt")
				partial, receipt, callErr := p.call(ctx, item, attrs, index+1, attempt, started, request.Workload)
				providerTiming.Finish(callErr)
				batchResults[index] = batchResult{partial, receipt, callErr, true}
				if callErr != nil && !onlyMalformed(callErr) {
					stopPending()
				}
				return nil
			})
		}
		_ = group.Wait()
		stopPending()
		answers := make(map[string]modelprovider.DecisionAnswer)
		var attemptErr, interruptedErr error
		for _, item := range batchResults {
			if !item.started {
				continue
			}
			result.Receipts = append(result.Receipts, item.receipt)
			if item.err != nil {
				if onlyInterruption(item.err) {
					if interruptedErr == nil {
						interruptedErr = item.err
					}
				} else if attemptErr == nil || onlyMalformed(attemptErr) && !onlyMalformed(item.err) {
					attemptErr = item.err
				}
			}
			for name, answer := range item.result.Answers {
				answers[name] = answer
			}
		}
		if err = parentCtx.Err(); err != nil {
			return result, err
		}
		if attemptErr != nil && !onlyMalformed(attemptErr) {
			return result, attemptErr
		}
		if err = ctx.Err(); err != nil {
			return result, err
		}
		if interruptedErr != nil {
			return result, interruptedErr
		}
		if attemptErr == nil {
			result.Answers = answers
			return result, nil
		}
		if attempt == completeAttempts {
			return result, attemptErr
		}
		requestctx.ReportProgress(ctx, requestctx.ProgressUpdate{Stage: "provider_regeneration", Attempt: attempt + 1, Total: completeAttempts})
		p.log(ctx, slog.LevelWarn, "decision.validation.regenerate", append(attrs, attr("attempt", attempt), attr("action", "regenerate_complete_task"), attr("reason_code", "invalid_complete_response"), attr("error", attemptErr.Error()))...)
	}
	return result, p.failure("decision attempts exhausted", "provider_protocol", 0, nil)
}

func (c codec) prepareState(wire []byte) ([]byte, error) {
	if !c.stringInput {
		return wire, nil
	}
	encoded, err := json.Marshal(string(wire))
	if err != nil {
		return nil, err
	}
	return encoded[1 : len(encoded)-1], nil
}

func (p *Provider) pack(ctx context.Context, groups []modelprovider.DecisionGroup, attrs []observability.LogAttr) ([]batch, error) {
	emptyBody, emptyPrefix, _, _, err := p.adapter.encodePreparedBatch(p.config.Model, nil)
	if err != nil {
		return nil, err
	}
	basePrefixTokens, err := p.inputTokens(ctx, emptyPrefix)
	if err != nil {
		return nil, err
	}
	baseSuffixTokens, err := p.inputTokens(ctx, emptyBody[len(emptyPrefix):])
	if err != nil {
		return nil, err
	}
	prepared := make([]preparedDecisionGroup, 0, len(groups))
	for _, group := range groups {
		input, err := json.Marshal(group.Input)
		if err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry, err := json.Marshal(map[string]json.RawMessage{group.ID: input})
		if err != nil {
			return nil, err
		}
		wire, err := p.adapter.prepareState(entry[1 : len(entry)-1])
		if err != nil {
			return nil, err
		}
		item := preparedDecisionGroup{id: group.ID, reference: group.Reference, wire: wire}
		_, prefix, _, _, err := p.adapter.encodePreparedBatch(p.config.Model, []preparedDecisionGroup{item})
		if err != nil {
			return nil, err
		}
		prefixTokens, err := p.inputTokens(ctx, prefix)
		if err != nil {
			return nil, err
		}
		item.prefixTokens = prefixTokens - basePrefixTokens
		for _, question := range group.Questions {
			preparedQuestion, err := p.adapter.encodePreparedQuestion(group.ID, question)
			if err != nil {
				return nil, err
			}
			preparedQuestion.suffixTokens, err = p.inputTokens(ctx, preparedQuestion.suffix)
			if err != nil {
				return nil, err
			}
			item.questionTokens += preparedQuestion.suffixTokens - baseSuffixTokens
			item.questionBytes += len(preparedQuestion.wire)
			item.maxSuffixTokens = max(item.maxSuffixTokens, preparedQuestion.suffixTokens)
			item.questions = append(item.questions, preparedQuestion)
			if attrs != nil {
				fields := append(append([]observability.LogAttr{}, attrs...), attr("group_id", group.ID), attr("candidate_reference", group.Reference), attr("question", observability.DecisionLogValue(question)))
				p.log(observability.WithSinkSuppressed(ctx), slog.LevelDebug, "decision.question.prepared", fields...)
			}
		}
		alone, err := p.encodePreparedBatch(ctx, []preparedDecisionGroup{item})
		if err != nil {
			return nil, fmt.Errorf("decision group %q: %w", group.ID, err)
		}
		if len(groups) == 1 {
			return []batch{alone}, nil
		}
		prepared = append(prepared, item)
	}
	var batches []batch
	for len(prepared) > 0 {
		count, questionCount := 0, 0
		wireBytes, prefixEstimate, questionEstimate, maxSuffix := len(emptyBody), basePrefixTokens, 0, 0
		for _, item := range prepared {
			nextQuestions := questionCount + len(item.questions)
			nextWire := wireBytes + len(item.wire) + item.questionBytes + max(0, nextQuestions-1) - max(0, questionCount-1)
			nextPrefix := prefixEstimate + item.prefixTokens
			if count > 0 {
				nextWire++
				nextPrefix++
			}
			nextQuestionEstimate := questionEstimate + item.questionTokens + max(0, nextQuestions-1) - max(0, questionCount-1)
			nextMaxSuffix := max(maxSuffix, item.maxSuffixTokens)
			requestEstimate := nextPrefix + baseSuffixTokens + nextQuestionEstimate
			questionLimitEstimate := nextPrefix + nextMaxSuffix
			exceeds := nextQuestions > modelprovider.DecisionMaxBatchQuestions || nextWire > p.adapter.wireLimit() ||
				requestEstimate > p.config.MaxInputTokens && requestEstimate-p.config.MaxInputTokens > bpeBoundarySlack ||
				questionLimitEstimate > p.config.MaxQuestionInputTokens && questionLimitEstimate-p.config.MaxQuestionInputTokens > bpeBoundarySlack
			if exceeds && count > 0 {
				break
			}
			count++
			questionCount, wireBytes, prefixEstimate, questionEstimate, maxSuffix = nextQuestions, nextWire, nextPrefix, nextQuestionEstimate, nextMaxSuffix
			if exceeds {
				break
			}
		}
		var encoded batch
		for {
			encoded, err = p.encodePreparedBatch(ctx, prepared[:count])
			if err == nil {
				break
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if count == 1 {
				return nil, err
			}
			count--
		}
		batches = append(batches, encoded)
		prepared = prepared[count:]
	}
	return batches, nil
}

func (p *Provider) encodePreparedBatch(ctx context.Context, groups []preparedDecisionGroup) (batch, error) {
	if err := ctx.Err(); err != nil {
		return batch{}, err
	}
	body, prefix, questions, largest, err := p.adapter.encodePreparedBatch(p.config.Model, groups)
	if err != nil {
		return batch{}, err
	}
	if len(body) > p.adapter.wireLimit() {
		return batch{}, fmt.Errorf("decision batch exceeds body or question limit")
	}
	tokens, err := p.inputTokens(ctx, body)
	if err != nil {
		return batch{}, err
	}
	if tokens > p.config.MaxInputTokens {
		return batch{}, &modelprovider.DecisionInputBudgetError{Scope: "request", Observed: tokens, Limit: p.config.MaxInputTokens}
	}
	prefixTokens, err := p.inputTokens(ctx, prefix)
	if err != nil {
		return batch{}, err
	}
	single := bytes.Clone(prefix)
	single = append(single, largest.suffix...)
	count, err := p.inputTokens(ctx, single)
	if err != nil {
		return batch{}, err
	}
	if count != prefixTokens+largest.suffixTokens {
		for _, group := range groups {
			for _, question := range group.questions {
				single = append(single[:0], prefix...)
				single = append(single, question.suffix...)
				measured, err := p.inputTokens(ctx, single)
				if err != nil {
					return batch{}, err
				}
				count = max(count, measured)
			}
		}
	}
	if count > p.config.MaxQuestionInputTokens {
		return batch{}, &modelprovider.DecisionInputBudgetError{Scope: "shared state plus question", Observed: count, Limit: p.config.MaxQuestionInputTokens}
	}
	b := batch{body: body, questions: questions, tokens: tokens}
	if _, trial := rerankwire.TaskFromContext(ctx); trial {
		for _, g := range groups {
			for _, q := range g.questions {
				b.groups = append(b.groups, rerankwire.GroupRef{GroupID: g.id, QuestionName: q.question.Name, EvidenceID: g.reference})
			}
		}
	}
	return b, nil
}

func (p *Provider) inputTokens(ctx context.Context, body []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	count, err := p.counter.Count(string(body))
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	return count, err
}

func (p *Provider) call(ctx context.Context, batch batch, common []observability.LogAttr, index, attempt int, started time.Time, workload string) (result modelprovider.DecisionResult, receipt modelprovider.DecisionReceipt, err error) {
	diagnostics := &modelprovider.CallDiagnostics{}
	receipt = modelprovider.DecisionReceipt{Provider: p.config.Provider, RequestedModel: p.config.Model, RequestHash: digest(batch.body), Batch: index, Attempt: attempt, QuestionCount: len(batch.questions), EstimatedInputTokens: batch.tokens, Tokenizer: p.tokenizer, Diagnostics: diagnostics}
	fields := append(append([]observability.LogAttr{}, common...), attr("batch", index), attr("attempt", attempt), attr("question_count", len(batch.questions)), attr("request_wire_bytes", len(batch.body)), attr("estimated_input_tokens", batch.tokens), attr("tokenizer", p.tokenizer), attr("token_count_kind", "estimate"))
	httpStage := "rerank_http"
	hop := workload == observability.AIOperationRecallAssessment
	task, trial := rerankwire.TaskFromContext(ctx)
	privateAdmission := hop || trial || modelprovider.AdmissionPayloadProtection(ctx)
	if hop {
		httpStage = "assessment_http"
	}
	if hop && !trial {
		scope := observability.ExchangeScopeFromContext(ctx)
		scope.Attempt, scope.ExchangeID = attempt, uuid.NewString()
		receipt.ExchangeID = scope.ExchangeID
		ctx = observability.WithExchangeScope(ctx, scope)
		fields = append(fields, attr("exchange_id", scope.ExchangeID), attr("assessment_id", scope.AssessmentID))
	}
	admitted, dispatched := false, false
	var httpStarted, httpFinished time.Time
	exchange := modelprovider.ProviderExchange{Component: "decision", Model: p.config.Model, RequestBody: batch.body, RequestContentType: "application/json", StartedAt: started, CaptureState: "captured"}
	if len(batch.body) > modelprovider.MaxProviderDiagnosticBodyBytes {
		exchange.CaptureState, exchange.CaptureReason = "unavailable", "body_budget_exceeded"
	}
	defer func() {
		exchange.CompletedAt = time.Now()
		level := slog.LevelInfo
		if err != nil {
			if exchange.Outcome == "" {
				exchange.Outcome = "error"
			}
			level = slog.LevelError
		} else {
			exchange.Outcome = "ok"
		}
		if exchange.StatusCode == http.StatusOK {
			if receipt.Usage == nil {
				p.log(ctx, slog.LevelWarn, "decision.usage.unavailable", append(fields, attr("action", "record_unpriced"), attr("reason_code", "missing_usage"))...)
				observability.RecordAIOperationUnpriced(ctx, p.metrics, observability.AIComponentDecision, receipt.Model, "missing_usage")
			} else {
				observability.RecordAIOperationUsage(ctx, p.metrics, observability.AIOperationUsage{Component: observability.AIComponentDecision, Model: receipt.Model, InputTokens: int64(receipt.Usage.InputTokens), OutputTokens: int64(receipt.Usage.OutputTokens), Source: observability.AITokenSourceProvider})
			}
		}
		if privateAdmission && !dispatched {
			exchange.RequestBody, exchange.ResponseBody = nil, nil
			exchange.CaptureState, exchange.CaptureReason = "unavailable", "not_admitted"
			receipt.ExchangeID, receipt.RequestHash = "", ""
		} else {
			receipt.ResponseHash = digest(exchange.ResponseBody)
		}
		if recorder := modelprovider.ExchangeRecorderFromContext(ctx); recorder != nil {
			recorder.RecordProviderExchange(ctx, exchange)
		}
		var typedReceipt json.RawMessage
		if trial {
			typed := p.trialExchange(ctx, task, batch, receipt, exchange, httpStarted, httpFinished, admitted, dispatched, err)
			typedReceipt, _ = json.Marshal(typed) // closed scalar fields and server-owned group identities
		} else if hop && dispatched {
			if root, ok := p.logger.(interface{ ContextSlog() *slog.Logger }); ok {
				attrs := make([]slog.Attr, 0, len(fields)+3)
				for _, f := range fields {
					attrs = append(attrs, slog.Any(f.Key, f.Value))
				}
				attrs = append(attrs, slog.String("transport_capture_state", exchange.CaptureState), slog.String("diagnostic_capture_id", receipt.ExchangeID))
				for _, part := range []struct {
					direction string
					body      []byte
				}{{"request", exchange.RequestBody}, {"response", exchange.ResponseBody}} {
					observability.LogDiagnosticBody(ctx, root.ContextSlog(), p.protector, "decision.exchange.payload", part.body, modelprovider.MaxProviderDiagnosticBodyBytes, append(attrs, slog.String("direction", part.direction))...)
				}
			}
		} else if !hop && (!privateAdmission || dispatched) {
			p.payload(ctx, "request", exchange.RequestBody, fields)
			p.payload(ctx, "response", exchange.ResponseBody, fields)
		}
		finished := append(append([]observability.LogAttr{}, fields...), attr("action", "complete_exchange"), attr("status", exchange.StatusCode), attr("resolved_model", receipt.Model), attr("resolved_model_available", receipt.Model != ""), attr("provider_request_id", receipt.ProviderRequestID), attr("usage", observability.DecisionLogValue(receipt.Usage)), attr("diagnostics", observability.DecisionLogValue(diagnostics)), attr("total_ms", time.Since(started).Milliseconds()), attr("capture_state", exchange.CaptureState), attr("capture_reason", exchange.CaptureReason))
		if err != nil {
			if privateAdmission && !dispatched {
				finished = append(finished, attr("reason_code", "not_admitted"))
			} else if trial {
				finished = append(finished, attr("reason_code", failureReason(err)))
			} else {
				finished = append(finished, attr("error", err.Error()), attr("reason_code", failureReason(err)))
			}
		}
		if trial {
			finished = append(finished, attr("decision_receipt", typedReceipt))
			if dispatched {
				finished = append(finished, attr("exchange_id", receipt.ExchangeID))
			}
			ctx = observability.WithSinkSuppressed(ctx)
		}
		p.log(ctx, level, rerankwire.DecisionExchangeEvent, finished...)
	}()
	queueMS := time.Since(started).Milliseconds()
	diagnostics.QueueMS = &queueMS
	diagnostics.FailurePhase = "prepare"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(batch.body))
	if err != nil {
		return result, receipt, p.failure("decision request construction failed", "request_invalid", 0, err)
	}
	request.Header.Set("Content-Type", "application/json")
	diagnostics.FailurePhase = "authentication"
	authStart := time.Now()
	token, authErr := p.adapter.authenticate(request, p.config)
	fields = append(fields, attr("authentication_ms", time.Since(authStart).Milliseconds()))
	if ctx.Err() != nil {
		return result, receipt, ctx.Err()
	}
	if authErr != nil {
		return result, receipt, p.failure(authErr.Error(), "authentication", 0, nil)
	}
	if token != "" {
		ctx = observability.WithAuthenticationSecrets(ctx, append(observability.AuthenticationSecretsFromContext(ctx), token)...)
	}
	diagnostics.FailurePhase = "admission"
	admission := time.Now()
	accounting := modelprovider.DecisionAccountingFromContext(ctx)
	if accounting != nil {
		admissionCtx, admissionErr := accounting.BeforeDecisionExchange(ctx, receipt)
		if admissionErr != nil {
			return result, receipt, admissionErr
		}
		ctx = admissionCtx
	}
	finishAdmission := func() {
		admitted = true
		observability.RecordMCPStage(ctx, "provider_admission", admission, nil)
		ms := time.Since(admission).Milliseconds()
		diagnostics.AdmissionMS = &ms
	}
	if trial {
		if modelprovider.AdmissionCallbackFromContext(ctx) == nil {
			return result, receipt, p.failure("Decision trial has no active authorization check", "request_invalid", 0, nil)
		}
	} else {
		if err = modelprovider.NotifyAdmission(ctx); err != nil {
			return result, receipt, err
		}
		finishAdmission()
	}
	if accounting != nil {
		defer func() {
			if accountingErr := accounting.AfterDecisionExchange(ctx, receipt, err == nil); accountingErr != nil {
				err = errors.Join(err, accountingErr)
			}
		}()
	}
	if err = ctx.Err(); err != nil {
		return result, receipt, err
	}
	diagnostics.FailurePhase = "request"
	requestctx.ReportProgress(ctx, requestctx.ProgressUpdate{Stage: "provider_request", Attempt: attempt, Total: completeAttempts, Batch: index})
	client := p.client
	var recheckErr error
	if trial {
		// No payload leaves a versioned task until the real outgoing call
		// rechecks authorization. A client/guard rejection before the base
		// transport is entered has no exchange ID and is not a request.
		copyClient := *p.client
		base := copyClient.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		copyClient.Transport = decisionTransportFunc(func(r *http.Request) (*http.Response, error) {
			stop := func(e error) (*http.Response, error) {
				if r.Body != nil {
					_ = r.Body.Close()
				}
				return nil, e
			}
			if e := r.Context().Err(); e != nil {
				return stop(e)
			}
			if e := modelprovider.NotifyAdmission(r.Context()); e != nil {
				recheckErr = e
				return stop(e)
			}
			finishAdmission()
			if e := r.Context().Err(); e != nil {
				return stop(e)
			}
			scope := observability.ExchangeScopeFromContext(ctx)
			scope.Attempt, scope.ExchangeID = attempt, uuid.NewString()
			receipt.ExchangeID = scope.ExchangeID
			ctx = observability.WithExchangeScope(ctx, scope)
			httpStarted, dispatched = time.Now(), true
			// Preserve net/http cancellation and propagation of the client's timeout.
			return base.RoundTrip(r.WithContext(observability.WithExchangeScope(r.Context(), scope)))
		})
		client = &copyClient
		request = request.WithContext(ctx)
	} else {
		httpStarted, dispatched = time.Now(), true
	}
	response, err := client.Do(request)
	if dispatched && !trial {
		httpMS := time.Since(httpStarted).Milliseconds()
		diagnostics.HTTPMS = &httpMS
	}
	finishHTTP := func(outcome error, status int, disposition string) {
		if !dispatched {
			return
		}
		httpFinished = time.Now()
		if trial {
			ms := httpFinished.Sub(httpStarted).Milliseconds()
			diagnostics.HTTPMS = &ms
			observability.RecordMCPDecisionInterval(ctx, httpStage, httpStarted, httpFinished, outcome, observability.DecisionHTTPProof{
				BindingSHA256: EvaluationDecisionBinding(task, receipt.ExchangeID, index, attempt, batch.groups), Status: status, Disposition: disposition,
			})
			return
		}
		observability.RecordMCPStage(ctx, httpStage, httpStarted, outcome)
	}
	if err != nil {
		if recheckErr != nil {
			return result, receipt, recheckErr
		}
		finishHTTP(err, 0, observability.DecisionHTTPNoResponse)
		if trial && dispatched {
			exchange.CaptureState, exchange.CaptureReason = "no_response", "transport"
		}
		if kind := modelprovider.TransientNetworkFailure(err); kind != "" {
			exchange.Outcome, exchange.CaptureState = kind, "no_response"
		}
		if ctx.Err() != nil {
			return result, receipt, ctx.Err()
		}
		return result, receipt, p.failure("decision HTTP transport failed", "transport", 0, p.safeCause(ctx, err))
	}
	defer response.Body.Close()
	exchange.StatusCode, exchange.ResponseContentType = response.StatusCode, p.safeText(ctx, response.Header.Get("Content-Type"))
	receipt.ProviderRequestID = p.safeText(ctx, p.adapter.requestID(response.Header))
	diagnostics.FailurePhase = "response_body"
	body, readErr := io.ReadAll(io.LimitReader(response.Body, modelprovider.MaxProviderDiagnosticBodyBytes+1))
	if trial && readErr == nil && response.ContentLength >= 0 && int64(len(body)) != response.ContentLength && len(body) <= modelprovider.MaxProviderDiagnosticBodyBytes {
		readErr = io.ErrUnexpectedEOF
	}
	timingErr, disposition := readErr, observability.DecisionHTTPComplete
	if trial {
		switch {
		case len(body) > modelprovider.MaxProviderDiagnosticBodyBytes:
			timingErr, disposition = errors.New("body capture limit reached"), observability.DecisionHTTPBodyLimit
		case readErr != nil:
			disposition = observability.DecisionHTTPBodyInterrupted
		case response.StatusCode != http.StatusOK:
			timingErr = errors.New("upstream HTTP status")
		}
	}
	finishHTTP(timingErr, response.StatusCode, disposition)
	exchange.ResponseBodySize = len(body)
	if len(body) > modelprovider.MaxProviderDiagnosticBodyBytes {
		exchange.CaptureState, exchange.CaptureReason = "unavailable", "body_limit"
		if hop {
			return result, receipt, p.failure("assessment response exceeds transport limit", "response_too_large", response.StatusCode, nil)
		}
		return result, receipt, p.malformed("response exceeds transport limit", attempt)
	}
	exchange.ResponseBody = body
	var observedInput *int
	if trial && readErr == nil && (response.StatusCode != http.StatusOK || ctx.Err() != nil) {
		// A failed HTTP exchange may still report independent model/usage data.
		// Never fill a missing model from the requested one.
		model, usage, _ := observedDecisionMetadata(body)
		receipt.Model, receipt.Usage = p.safeText(ctx, model), usage
	}
	if readErr != nil {
		if trial {
			exchange.CaptureState, exchange.CaptureReason = "interrupted", "body_incomplete"
		}
		if kind := modelprovider.TransientNetworkFailure(readErr); kind != "" {
			exchange.Outcome, exchange.CaptureState = kind, "interrupted"
		}
		if ctx.Err() != nil {
			return result, receipt, ctx.Err()
		}
		return result, receipt, p.failure("decision response read failed", "transport", response.StatusCode, p.safeCause(ctx, readErr))
	}
	if err = ctx.Err(); err != nil {
		return result, receipt, err
	}
	diagnostics.FailurePhase = "response_status"
	if p.adapter.refused(response.StatusCode, body) {
		return result, receipt, p.refused(ctx, fields, response.StatusCode)
	}
	if response.StatusCode != http.StatusOK {
		return result, receipt, p.statusError(ctx, response, fields)
	}
	diagnostics.FailurePhase = "response_decode"
	var resolved string
	var usage *modelprovider.DecisionUsage
	result, resolved, usage, err = p.adapter.decodeResponse(p.config.Model, body, batch.questions)
	if trial && (resolved == "" || usage == nil) {
		// A missing envelope field does not erase valid, separately reported
		// counters. Only the slow/partial path re-parses.
		reported, complete, observation := observedDecisionMetadata(body)
		if resolved == "" {
			resolved = reported
		}
		if usage == nil {
			usage = complete
		}
		observedInput = observation.InputTokens
	}
	receipt.Model, receipt.Usage = p.safeText(ctx, resolved), usage
	if errors.Is(err, errGeminiBlocked) {
		return modelprovider.DecisionResult{}, receipt, p.refused(ctx, fields, response.StatusCode)
	}
	if err != nil {
		reason := p.safeText(ctx, err.Error())
		if hop {
			reason = "invalid complete assessment choice; inspect protected exchange"
		} else if trial {
			reason = "invalid complete Decision response; inspect protected exchange"
		}
		p.log(ctx, slog.LevelDebug, "decision.validation.discrepancy", append(fields, attr("error", reason), attr("action", "reject_complete_response"))...)
		return modelprovider.DecisionResult{}, receipt, p.malformed(reason, attempt)
	}
	diagnostics.FailurePhase = "validation"
	if receipt.Usage != nil {
		observedInput = &receipt.Usage.InputTokens
	}
	if observedInput != nil && *observedInput > p.config.MaxInputTokens {
		p.log(ctx, slog.LevelWarn, "decision.context.rejected", append(fields, attr("reported_input_tokens", *observedInput), attr("reason_code", "reported_context_limit"), attr("action", "fail_task"))...)
		if hop {
			return modelprovider.DecisionResult{}, receipt, p.failure("reported assessment input exceeds its token limit", "input_budget", 200, nil)
		}
		return modelprovider.DecisionResult{}, receipt, p.failure("reported decision input exceeds configured limit", "request_invalid", 200, nil)
	}
	for name, answer := range result.Answers {
		p.log(ctx, slog.LevelDebug, "decision.answer.validated", append(fields, attr("question_id", name), attr("answer", observability.DecisionLogValue(answer)))...)
		if answer.Type == modelprovider.DecisionRefusal {
			return modelprovider.DecisionResult{}, receipt, p.refused(ctx, fields, response.StatusCode)
		}
	}
	diagnostics.FailurePhase = ""
	return result, receipt, nil
}

func (p *Provider) refused(ctx context.Context, fields []observability.LogAttr, status int) error {
	p.log(ctx, slog.LevelWarn, "decision.refused", append(fields, attr("action", "fail_task"), attr("reason_code", "refusal"))...)
	return p.failure("decision provider refused a required answer", "refusal", status, nil)
}

func (p *Provider) statusError(ctx context.Context, response *http.Response, fields []observability.LogAttr) error {
	status := response.StatusCode
	reason, class := decisionStatusFailure(status, p.adapter.contextRejected(status))
	if status == 429 || status == 529 || status == 503 || status == 413 || status == 422 {
		p.log(ctx, slog.LevelWarn, "decision.provider.rejected", append(fields, attr("status", status), attr("reason_code", reason), attr("action", "fail_task"))...)
	}
	if status == 429 {
		return &modelprovider.RateLimitError{Provider: p.config.Provider, Message: "decision request rate limited", RetryAfter: modelprovider.RetryAfterSeconds(response.Header.Get("Retry-After"), time.Now())}
	}
	return p.failure("decision provider rejected request: "+reason, class, status, nil)
}

func decisionStatusFailure(status int, contextRejected bool) (string, string) {
	reason, class := "unexpected_status", modelprovider.ProviderFailureClassHTTPUnexpected
	switch {
	case status == 401 || status == 403:
		reason, class = "authentication", modelprovider.ProviderFailureClassHTTPClient
	case status == 429:
		reason, class = "rate_limited", modelprovider.ProviderFailureClassRateLimited
	case status == 529 || status == 503:
		reason, class = "overloaded", modelprovider.ProviderFailureClassHTTPServer
	case contextRejected:
		reason, class = "context_rejected", modelprovider.ProviderFailureClassHTTPClient
	case status >= 500:
		reason, class = "provider_server", modelprovider.ProviderFailureClassHTTPServer
	case status >= 400:
		reason, class = "provider_request", modelprovider.ProviderFailureClassHTTPClient
	}
	return reason, class
}

func (p *Provider) failure(message, class string, status int, cause error) error {
	return &modelprovider.ProviderError{Provider: p.config.Provider, Message: message, FailureClass: class, StatusCode: status, Cause: cause}
}

func (p *Provider) malformed(message string, attempts int) error {
	return &modelprovider.MalformedResponseError{Provider: p.config.Provider, Message: message, Attempts: attempts, FailureClass: modelprovider.ProviderFailureClassProtocol, ValidationStage: "decision_complete_response"}
}

func digest(body []byte) string { return fmt.Sprintf("%x", sha256.Sum256(body)) }
func attr(key string, value any) observability.LogAttr {
	return observability.LogAttr{Key: key, Value: value}
}

func boundedIdentity(value string) string {
	if value != "" && !modelprovider.ValidProviderRequestID(value) {
		return "unavailable"
	}
	return value
}

func failureReason(err error) string {
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "deadline"
	}
	if onlyMalformed(err) {
		return "malformed_response"
	}
	return modelprovider.ProviderFailureDetails(err).Class
}

func onlyMalformed(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range joined.Unwrap() {
			if !onlyMalformed(cause) {
				return false
			}
		}
		return true
	}
	if cause := errors.Unwrap(err); cause != nil {
		return onlyMalformed(cause)
	}
	return errors.Is(err, modelprovider.ErrVerifierMalformedResponse)
}

func onlyInterruption(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range joined.Unwrap() {
			if !onlyInterruption(cause) {
				return false
			}
		}
		return true
	}
	if cause := errors.Unwrap(err); cause != nil {
		return onlyInterruption(cause)
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (p *Provider) attributes(request modelprovider.DecisionRequest) []observability.LogAttr {
	endpoint, _ := url.Parse(p.endpoint)
	return []observability.LogAttr{attr("workload", request.Workload), attr("operation_id", request.OperationID), attr("settings_revision", request.SettingsVersion), attr("provider", p.config.Provider), attr("auth_mode", p.config.AuthMode), attr("configured_model", p.config.Model), attr("endpoint", endpoint.Scheme+"://"+endpoint.Host+endpoint.Path), attr("group_count", len(request.Groups)), attr("max_input_tokens", p.config.MaxInputTokens), attr("max_question_input_tokens", p.config.MaxQuestionInputTokens), attr("timeout_seconds", p.config.TimeoutSeconds), attr("max_concurrency", p.config.MaxConcurrency), attr("long_context_enabled", p.config.LongContextEnabled)}
}

func (p *Provider) log(ctx context.Context, level slog.Level, event string, fields ...observability.LogAttr) {
	fields = append(fields, attr("event", event))
	if logger, ok := p.logger.(observability.ContextLogProvider); ok {
		logger.LogContext(ctx, level, event, fields...)
		return
	}
	switch level {
	case slog.LevelDebug:
		p.logger.Debug(event, fields...)
	case slog.LevelWarn:
		p.logger.Warn(event, fields...)
	case slog.LevelError:
		p.logger.Error(event, nil, fields...)
	default:
		p.logger.Info(event, fields...)
	}
}

func (p *Provider) payload(ctx context.Context, direction string, body []byte, common []observability.LogAttr) {
	if root, ok := p.logger.(interface{ ContextSlog() *slog.Logger }); ok && !root.ContextSlog().Enabled(ctx, slog.LevelDebug) {
		return
	}
	ctx = observability.WithSinkSuppressed(ctx)
	for _, chunk := range observability.CaptureDiagnosticBody(ctx, p.protector, body, modelprovider.MaxProviderDiagnosticBodyBytes) {
		fields := append(append([]observability.LogAttr{}, common...), attr("direction", direction), attr("payload_chunk", chunk))
		p.log(ctx, slog.LevelDebug, "decision.exchange.payload", fields...)
	}
}

func (p *Provider) safeText(ctx context.Context, value string) string {
	protected, reason := observability.ProtectDiagnosticText(ctx, p.protector, []byte(value), 4096)
	if reason != observability.CredentialProtectionAvailable || string(protected) != value {
		return "unavailable"
	}
	return value
}

func (p *Provider) safeCause(ctx context.Context, err error) error {
	if p.safeText(ctx, err.Error()) != err.Error() {
		return nil
	}
	return err
}
