package evalharness

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"golang.org/x/sync/semaphore"
)

const maxScoringAttempts = 5

type answerRateLimitKey struct{}

type answerAdmission struct {
	mu    sync.Mutex
	until time.Time
}

func (a *answerAdmission) hold(until time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if until.After(a.until) {
		a.until = until
	}
}

func (a *answerAdmission) wait(ctx context.Context, retryAt time.Time) error {
	for {
		a.mu.Lock()
		readyAt := a.until
		a.mu.Unlock()
		if retryAt.After(readyAt) {
			readyAt = retryAt
		}
		if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
			return context.DeadlineExceeded
		}
		if !time.Now().Before(readyAt) {
			return ctx.Err()
		}
		if err := waitUntil(ctx, readyAt); err != nil {
			return err
		}
	}
}

func waitUntil(ctx context.Context, readyAt time.Time) error {
	if deadline, ok := ctx.Deadline(); ok && !readyAt.Before(deadline) {
		return context.DeadlineExceeded
	}
	timer := time.NewTimer(time.Until(readyAt))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

func answerRetryAfter(value string, receivedAt time.Time) time.Time {
	value = strings.TrimSpace(value)
	if value != "" && strings.Trim(value, "0123456789") == "" {
		seconds, err := strconv.ParseInt(value, 10, 64)
		const maximum = time.Duration(1<<63 - 1)
		if errors.Is(err, strconv.ErrRange) || seconds > int64(maximum/time.Second) {
			return receivedAt.Add(maximum)
		}
		if err == nil {
			return receivedAt.Add(time.Duration(seconds) * time.Second)
		}
	}
	if retryAt, err := http.ParseTime(value); err == nil {
		return retryAt
	}
	return time.Time{}
}

// One dispatch budget covers a logical memory call or an entire answer turn.
type scoringRetry struct {
	due                   time.Time
	status                int
	network, hint, reason string
	ignoredHeader         bool
}

func planScoringRetry(ctx context.Context, err error, attempts int) scoringRetry {
	var r scoringRetry
	var status *HTTPStatusError
	var network *httpNetworkError
	switch {
	case errors.As(err, &status) && status.StatusCode >= 400 && status.StatusCode <= 599:
		r.due, r.status = scoringDue(status.retryAt), status.StatusCode
		r.hint, r.ignoredHeader = status.hintSource, status.ignoredHeader
	case errors.As(err, &network):
		r.due, r.network = scoringDue(network.retryAt), network.kind
		if !network.retryAt.IsZero() {
			r.hint = "header"
		}
	default:
		return r
	}
	if r.hint == "" {
		r.hint = "fallback"
	}
	deadline, bounded := ctx.Deadline()
	switch {
	case ctx.Err() != nil:
		r.reason = ctx.Err().Error()
	case attempts >= maxScoringAttempts:
		r.reason = "exhausted"
	case bounded && !r.due.Before(deadline):
		r.reason = "deadline"
	default:
		r.reason = "scheduled"
	}
	return r
}

func (r scoringRetry) waitMS() int64 {
	if r.reason != "scheduled" {
		return 0
	}
	return max(0, time.Until(r.due).Milliseconds())
}

func scoringDue(hint time.Time) time.Time {
	if hint.IsZero() {
		return time.Now().Add(time.Minute)
	}
	return hint
}

// A parked question retains its resident permit but releases its active slot.
type answerSlot struct {
	active *semaphore.Weighted
	held   bool
}

func (s *answerSlot) acquire(ctx context.Context) error {
	if err := s.active.Acquire(ctx, 1); err != nil {
		return err
	}
	s.held = true
	return nil
}

func (s *answerSlot) release() {
	if s.held {
		s.held = false
		s.active.Release(1)
	}
}

type answerExchange struct {
	live       bool
	slot       *answerSlot
	client     *HTTPClient
	transport  modelprovider.StructuredTransport
	runID      string
	questionID string
	condition  string
}

func (e answerExchange) complete(ctx context.Context, request modelprovider.StructuredRequest, result *HostResult, regeneration int, dispatches *int) (modelprovider.StructuredResult, error) {
	var response modelprovider.StructuredResult
	var callErr error
	operation := e.condition + ":" + result.Policy + ":" + e.questionID
	capture := e.client.Capture
	retrying := false
	admit := func() error {
		start := time.Now()
		err := e.admit(ctx)
		result.ReaderWait.QueueUS += time.Since(start).Microseconds()
		return err
	}
	for {
		if *dispatches >= maxScoringAttempts {
			return response, errors.New("answer turn transport budget exhausted")
		}
		if err := admit(); err != nil {
			return response, err
		}
		number := len(result.Attempts) + 1
		event := map[string]any{"question_id": e.questionID, "condition": e.condition, "policy": result.Policy, "turn": len(result.Calls), "regeneration": regeneration}
		event["attempt"] = number
		event["operation_id"] = operation
		event["model"] = request.Model
		event["schema_name"] = request.SchemaName
		event["input_limit"], event["output_limit"] = request.MaxInputTokens, request.MaxOutputTokens
		event["temperature"] = request.Temperature
		if err := capture.EmitContext(ctx, "answer_request", event); err != nil {
			return response, err
		}
		if err := admit(); err != nil {
			return response, err
		}
		called := time.Now()
		callCtx := observability.WithExchangeScope(ctx, observability.ExchangeScope{RunID: e.runID, OperationID: operation, Attempt: number})
		if e.live {
			callCtx = context.WithValue(callCtx, answerRateLimitKey{}, func(hint time.Time) time.Time {
				due := scoringDue(hint)
				e.client.answerAdmission.hold(due)
				return due
			})
		}
		callCtx = context.WithValue(callCtx, readerHTTPKey{}, &result.ReaderWait)
		var reportedCost *float64
		if capture != nil && capture.Topics != nil {
			callCtx = context.WithValue(callCtx, readerCostKey{}, &reportedCost)
		}
		before := result.ReaderWait.Attempts
		response, callErr = e.transport.Complete(callCtx, request)
		switch e.transport.(type) {
		case AnswerTransport, *AnswerTransport:
			if result.ReaderWait.Attempts == before {
				return response, callErr
			}
		}
		*dispatches++
		if retrying {
			result.ReaderWait.Retries++
		}
		attempt := ProviderAttempt{Turn: len(result.Calls), Regeneration: regeneration, Number: number, ElapsedMS: float64(time.Since(called)) / float64(time.Millisecond), UsageState: "unavailable"}
		if response.UsageAvailable {
			attempt.Input, attempt.Output, attempt.Total = response.PromptTokens, response.CompletionTokens, response.TotalTokens
			attempt.UsageState = "observed"
			if attempt.Input < 0 || attempt.Output < 0 || attempt.Total < 0 || attempt.Input+attempt.Output != attempt.Total {
				attempt.UsageState = "unreconciled"
			}
		}
		if callErr != nil {
			attempt.Error = capture.ProtectError(callErr)
		}
		var plan scoringRetry
		if e.live {
			plan = planScoringRetry(ctx, callErr, *dispatches)
		}
		if plan.status == 524 || plan.status == http.StatusGatewayTimeout || plan.status == http.StatusRequestTimeout || plan.network == modelprovider.NetworkTimeout || errors.Is(callErr, context.DeadlineExceeded) {
			result.ReaderWait.Timeouts++
			attempt.Timeout = capture != nil && capture.Topics != nil
		}
		retry := plan.reason == "scheduled"
		if capture != nil && capture.Topics != nil {
			attempt.CostUSD = reportedCost
			attempt.Retry = retrying
			if response.Diagnostics != nil && response.Diagnostics.Cache != nil {
				attempt.Cached = response.Diagnostics.Cache.CachedTokens
			}
		}
		result.Attempts = append(result.Attempts, attempt)
		if !plan.due.IsZero() {
			if err := capture.EmitTerminal(ctx, "answer_transport_retry", map[string]any{
				"operation_id": operation, "attempt": number, "http_status": plan.status,
				"network_failure": plan.network, "wait_ms": plan.waitMS(), "due_at": plan.due.UTC(), "reason": plan.reason,
				"retry_limit": maxScoringAttempts - 1, "retries_remaining": max(0, maxScoringAttempts-*dispatches),
				"hint_source": plan.hint, "ignored_header": plan.ignoredHeader, "retrying": retry,
			}); err != nil {
				return response, err
			}
		}
		event["attempt"], event["diagnostics"] = attempt, response.Diagnostics
		if err := capture.EmitTerminal(ctx, "answer_response", event); err != nil {
			return response, err
		}
		if !retry {
			if ctx.Err() != nil {
				return response, ctx.Err()
			}
			if plan.reason == "deadline" {
				return response, context.DeadlineExceeded
			}
			return response, callErr
		}

		wait, waitErr := e.readmit(ctx, plan.due)
		retrying = true
		result.ReaderWait.BackoffUS += wait.backoff.Microseconds()
		result.ReaderWait.QueueUS += wait.queue.Microseconds()
		outcome := "admitted"
		if waitErr != nil {
			outcome = waitErr.Error()
		}
		if err := capture.EmitTerminal(ctx, "answer_retry_wait", map[string]any{
			"operation_id": operation, "attempt": number, "actual_wait_ms": wait.total, "outcome": outcome,
			"timer_ms": wait.timer, "slot_ms": wait.slot, "admission_ms": wait.admission,
			"overhead_ms": wait.overhead, "interrupted_stage": wait.interrupted,
		}); err != nil {
			return response, err
		}
		if waitErr != nil {
			return response, waitErr
		}
	}
}

type retryWait struct {
	backoff, queue         time.Duration
	timer, slot, admission *float64
	total, overhead        float64
	interrupted            string
}

func (e answerExchange) readmit(ctx context.Context, due time.Time) (wait retryWait, err error) {
	started := time.Now()
	var measured time.Duration
	measure := func(stage string, dst **float64, run func() error) error {
		start := time.Now()
		err := run()
		elapsed := time.Since(start)
		measured += elapsed
		// A shared admission hold can extend the caller's own retry deadline.
		backoff := time.Duration(0)
		if stage == "timer" {
			backoff = elapsed
		} else if stage == "admission" {
			backoff = min(elapsed, max(0, due.Sub(start)))
		}
		wait.backoff += backoff
		wait.queue += elapsed - backoff
		ms := float64(elapsed) / float64(time.Millisecond)
		*dst = &ms
		if err != nil {
			wait.interrupted = stage
		}
		return err
	}
	defer func() {
		elapsed := time.Since(started)
		wait.total = float64(elapsed) / float64(time.Millisecond)
		wait.overhead = float64(elapsed-measured) / float64(time.Millisecond)
	}()
	if e.slot != nil {
		e.slot.release()
		if err = measure("timer", &wait.timer, func() error { return waitUntil(ctx, due) }); err != nil {
			return
		}
		if err = measure("slot", &wait.slot, func() error { return e.slot.acquire(ctx) }); err != nil {
			return
		}
	}
	if e.slot == nil {
		err = measure("admission", &wait.admission, func() error { return e.client.answerAdmission.wait(ctx, due) })
		return
	}
	err = measure("admission", &wait.admission, func() error { return e.admit(ctx) })
	return
}

func (e answerExchange) admit(ctx context.Context) error {
	a := &e.client.answerAdmission
	for {
		a.mu.Lock()
		due := a.until
		a.mu.Unlock()
		if !time.Now().Before(due) {
			if e.slot != nil && !e.slot.held {
				return e.slot.acquire(ctx)
			}
			return ctx.Err()
		}
		if e.slot != nil {
			e.slot.release()
		}
		if err := a.wait(ctx, due); err != nil {
			return err
		}
		if e.slot != nil {
			if err := e.slot.acquire(ctx); err != nil {
				return err
			}
		}
	}
}
