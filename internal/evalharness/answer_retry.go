package evalharness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"golang.org/x/sync/semaphore"
)

const maxAnswerTransportRetries = 2

const maxScoringAttempts = 4
const scoringRetryFallback = time.Minute

func (m Manifest) liveScoringRetries() bool {
	// Until the independent trials are retired, their replay and fixture
	// proofs still own their existing transport behavior.
	return m.Mode == "live" && m.RecallTrial == "" &&
		(m.Phase == "" || m.Phase == "answers")
}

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

func (a *answerAdmission) readyAt() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.until
}

func (a *answerAdmission) wait(ctx context.Context, retryAt time.Time) error {
	for {
		readyAt := a.readyAt()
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

func scoringHTTPFailure(status int) bool {
	return status >= 400 && status <= 599
}

func scoringRetryHeader(values []string, received time.Time) (due time.Time, source string, ignored bool) {
	if len(values) == 1 {
		if due := answerRetryAfter(values[0], received); !due.IsZero() {
			return due, "header", false
		}
	}
	// A fallback starts when the failed attempt returns, after the
	// transport has handled the error body and its protected capture.
	return time.Time{}, "fallback", len(values) != 0
}

// Live scoring retries only observed, typed network failures. In particular a
// refused/unreachable connection is not a local, protocol or credential error.
func scoringNetworkFailure(err error) string {
	if errors.Is(err, context.Canceled) {
		return ""
	}
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection_refused"
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH),
		errors.Is(err, syscall.EHOSTDOWN), errors.Is(err, syscall.ENETDOWN):
		return "network_unreachable"
	case errors.Is(err, syscall.ENETRESET):
		return modelprovider.NetworkConnectionReset
	default:
		return modelprovider.TransientNetworkFailure(err)
	}
}

func scoringRetryTime(err error) (due time.Time, status int, network string) {
	var httpErr *HTTPStatusError
	if errors.As(err, &httpErr) {
		due, status = httpErr.retryAt, httpErr.StatusCode
	}
	var networkErr *httpNetworkError
	if errors.As(err, &networkErr) {
		network = networkErr.kind
	}
	if network == "" && !scoringHTTPFailure(status) {
		return time.Time{}, status, ""
	}
	if due.IsZero() {
		due = time.Now().Add(scoringRetryFallback)
	}
	return due, status, network
}

func retryReason(ctx context.Context, due time.Time, remaining int) string {
	if err := ctx.Err(); err != nil {
		return err.Error()
	}
	if due.IsZero() {
		return "not_retryable"
	}
	if remaining <= 0 {
		return "exhausted"
	}
	if deadline, ok := ctx.Deadline(); ok && !due.Before(deadline) {
		return "deadline"
	}
	return "scheduled"
}

func scoringCompletionError(ctx context.Context, reason string, cause error) error {
	if err := ctx.Err(); err != nil {
		return errors.Join(cause, err)
	}
	switch reason {
	case "deadline":
		return errors.Join(cause, context.DeadlineExceeded)
	case "exhausted":
		return errors.Join(cause, errScoringAttemptsExhausted)
	default:
		return cause
	}
}

func cloudflareRetry(data []byte, received time.Time) (time.Time, string) {
	if len(data) == 0 {
		return time.Time{}, "absent"
	}
	var fields map[string]json.RawMessage
	if !utf8.Valid(data) || jsonstrict.Decode(bytes.NewReader(data), &fields, 16<<20) != nil || string(fields["status"]) != "524" || string(fields["retryable"]) != "true" {
		return time.Time{}, "invalid_body"
	}
	seconds := string(fields["retry_after"])
	if seconds == "" || strings.Trim(seconds, "0123456789") != "" {
		return time.Time{}, "invalid_delay"
	}
	return answerRetryAfter(seconds, received), "body"
}

// A question owns its slot until completion except while parked for a retry.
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
	slot       *answerSlot
	client     *HTTPClient
	transport  modelprovider.StructuredTransport
	runID      string
	questionID string
	condition  string
	dataset    string
	live       bool
	turnStart  int
}

var errScoringAttemptsExhausted = errors.New("scoring attempt limit exhausted")

func (e answerExchange) complete(ctx context.Context, request modelprovider.StructuredRequest, result *HostResult, regeneration int, retries *int) (modelprovider.StructuredResult, error) {
	var response modelprovider.StructuredResult
	var callErr error
	operation := e.condition + ":" + result.Policy + ":" + e.questionID
	capture := e.client.Capture
	retrying := false
	admit := func() error {
		start := time.Now()
		defer func() { result.ReaderWait.QueueUS += time.Since(start).Microseconds() }()
		admission := &e.client.answerAdmission
		if !e.live || e.slot == nil {
			return admission.wait(ctx, time.Time{})
		}
		for time.Now().Before(admission.readyAt()) {
			e.slot.release()
			if err := admission.wait(ctx, time.Time{}); err != nil {
				return err
			}
			if err := e.slot.acquire(ctx); err != nil {
				return err
			}
		}
		return ctx.Err()
	}
	for {
		if err := admit(); err != nil {
			return response, errors.Join(callErr, err)
		}
		turnAttempt := len(result.Attempts) - e.turnStart + 1
		if e.live && turnAttempt > maxScoringAttempts {
			return response, errScoringAttemptsExhausted
		}
		number := len(result.Attempts) + 1
		event := map[string]any{"question_id": e.questionID, "condition": e.condition, "policy": result.Policy, "turn": len(result.Calls), "regeneration": regeneration}
		event["attempt"] = number
		event["operation_id"] = operation
		event["model"] = request.Model
		event["schema_name"] = request.SchemaName
		event["input_limit"], event["output_limit"] = request.MaxInputTokens, request.MaxOutputTokens
		event["temperature"] = request.Temperature
		if e.live {
			event["dataset"], event["turn_attempt"] = e.dataset, turnAttempt
		}
		if err := capture.EmitContext(ctx, "answer_request", event); err != nil {
			return response, err
		}
		if err := admit(); err != nil {
			return response, errors.Join(callErr, err)
		}
		called := time.Now()
		callCtx := observability.WithExchangeScope(ctx, observability.ExchangeScope{RunID: e.runID, OperationID: operation, Attempt: number})
		backoff := time.Duration(min(*retries+1, maxAnswerTransportRetries)) * time.Second
		if e.live {
			callCtx = context.WithValue(callCtx, scoringHTTPKey{}, &scoringHTTP{})
		}
		callCtx = context.WithValue(callCtx, answerRateLimitKey{}, func(retryAt time.Time) time.Time {
			if e.live {
				e.client.answerAdmission.hold(retryAt)
				return retryAt
			}
			return e.holdRateLimit(retryAt, backoff)
		})
		callCtx = context.WithValue(callCtx, readerHTTPKey{}, &result.ReaderWait)
		if retrying {
			result.ReaderWait.Retries++
		}
		response, callErr = e.transport.Complete(callCtx, request)
		attempt := ProviderAttempt{Number: number, ElapsedMS: float64(time.Since(called)) / float64(time.Millisecond), UsageState: "unavailable"}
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
		retryAt, status, network := e.retryTime(callErr, backoff)
		var failureStatus *HTTPStatusError
		if status == 524 || status == http.StatusGatewayTimeout || errors.As(callErr, &failureStatus) && failureStatus.StatusCode == http.StatusRequestTimeout || network == modelprovider.NetworkTimeout || errors.Is(callErr, context.DeadlineExceeded) {
			result.ReaderWait.Timeouts++
		}
		limit := maxAnswerTransportRetries
		remaining := limit - *retries
		if e.live {
			limit = maxScoringAttempts - 1
			remaining = maxScoringAttempts - turnAttempt
		} else if status == 524 {
			limit++
			remaining++
		}
		reason := retryReason(ctx, retryAt, remaining)
		retry := reason == "scheduled"
		result.Attempts = append(result.Attempts, attempt)
		if !retryAt.IsZero() {
			var statusErr *HTTPStatusError
			var hint string
			var ignoredHeader bool
			if errors.As(callErr, &statusErr) {
				hint, ignoredHeader = statusErr.hintSource, statusErr.ignoredHeader
			}
			if e.live && hint == "" {
				hint = "fallback"
			}
			var planned int64
			if retry {
				planned = max(0, time.Until(retryAt).Milliseconds())
			}
			decision := map[string]any{
				"operation_id": operation, "attempt": number, "http_status": status,
				"network_failure": network, "wait_ms": planned, "due_at": retryAt.UTC(), "reason": reason,
				"retry_limit": limit, "retries_remaining": max(0, remaining),
				"hint_source": hint, "ignored_header": ignoredHeader, "retrying": retry,
			}
			if e.live {
				decision["dataset"], decision["question_id"], decision["policy"] = e.dataset, e.questionID, result.Policy
				decision["turn"], decision["turn_attempt"] = len(result.Calls), turnAttempt
			}
			if err := capture.EmitTerminal(ctx, "answer_transport_retry", decision); err != nil {
				return response, err
			}
		}
		event["attempt"], event["diagnostics"] = attempt, response.Diagnostics
		if err := capture.EmitTerminal(ctx, "answer_response", event); err != nil {
			return response, err
		}
		if !retry {
			if e.live {
				callErr = scoringCompletionError(ctx, reason, callErr)
			}
			return response, callErr
		}
		*retries = *retries + 1
		wait, waitErr := e.readmit(ctx, retryAt, status)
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
			return response, errors.Join(callErr, waitErr)
		}
	}
}

type retryWait struct {
	backoff, queue         time.Duration
	timer, slot, admission *float64
	total, overhead        float64
	interrupted            string
}

func (e answerExchange) readmit(ctx context.Context, due time.Time, status int) (retryWait, error) {
	return waitForScoringSlot(ctx, e.slot, &e.client.answerAdmission, due, e.live, status == 524)
}

// Live reads and answers release the existing slot before waiting. The
// provider's shared cooldown applies to answers only, not service reads.
func waitForScoringSlot(ctx context.Context, slot *answerSlot, admission *answerAdmission, due time.Time, live, legacy524 bool) (wait retryWait, err error) {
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
	waitAdmission := func() error {
		if admission == nil {
			return nil
		}
		return measure("admission", &wait.admission, func() error { return admission.wait(ctx, due) })
	}
	if live || legacy524 && slot != nil {
		if slot != nil {
			slot.release()
		}
		if err = measure("timer", &wait.timer, func() error { return waitUntil(ctx, due) }); err != nil {
			return
		}
		if live {
			if err = waitAdmission(); err != nil {
				return
			}
		}
		if slot != nil {
			if err = measure("slot", &wait.slot, func() error { return slot.acquire(ctx) }); err != nil {
				return
			}
		}
	}
	if !live {
		err = waitAdmission()
	}
	return
}

func (e answerExchange) holdRateLimit(retryAt time.Time, backoff time.Duration) time.Time {
	ready := time.Now().Add(backoff)
	if retryAt.After(ready) {
		ready = retryAt
	}
	e.client.answerAdmission.hold(ready)
	return ready
}

func (e answerExchange) retryTime(err error, backoff time.Duration) (time.Time, int, string) {
	if e.live {
		due, status, network := scoringRetryTime(err)
		if status == http.StatusTooManyRequests {
			// Extend the early shared hold if the fallback now starts later.
			e.client.answerAdmission.hold(due)
		}
		return due, status, network
	}
	var status *HTTPStatusError
	if errors.As(err, &status) {
		if status.StatusCode == http.StatusTooManyRequests {
			retryAt := status.retryAt
			if !status.held {
				retryAt = e.holdRateLimit(retryAt, backoff)
			}
			return retryAt, status.StatusCode, ""
		}
		if isRetryableGatewayStatus(status.StatusCode) {
			ready := time.Now().Add(backoff)
			if status.StatusCode == 524 && status.retryAt.After(ready) {
				ready = status.retryAt
			}
			return ready, status.StatusCode, ""
		}
	}
	var network *httpNetworkError
	if errors.As(err, &network) && modelprovider.IsTransientNetworkFailure(network.kind) {
		return time.Now().Add(backoff), 0, network.kind
	}
	return time.Time{}, 0, ""
}
