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
	"time"
	"unicode/utf8"

	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"golang.org/x/sync/semaphore"
)

const maxAnswerTransportRetries = 2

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

// A question owns its slot until completion except while parked on a 524.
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
}

func (e answerExchange) complete(ctx context.Context, request modelprovider.StructuredRequest, result *HostResult, regeneration int, retries *int) (modelprovider.StructuredResult, error) {
	var response modelprovider.StructuredResult
	var callErr error
	operation := e.condition + ":" + result.Policy + ":" + e.questionID
	capture := e.client.Capture
	for {
		if err := e.client.answerAdmission.wait(ctx, time.Time{}); err != nil {
			return response, errors.Join(callErr, err)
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
		if err := e.client.answerAdmission.wait(ctx, time.Time{}); err != nil {
			return response, errors.Join(callErr, err)
		}
		called := time.Now()
		callCtx := observability.WithExchangeScope(ctx, observability.ExchangeScope{RunID: e.runID, OperationID: operation, Attempt: number})
		backoff := time.Duration(min(*retries+1, maxAnswerTransportRetries)) * time.Second
		callCtx = context.WithValue(callCtx, answerRateLimitKey{}, func(retryAt time.Time) time.Time {
			return e.holdRateLimit(retryAt, backoff)
		})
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
		limit := maxAnswerTransportRetries
		if status == 524 {
			limit++
		}
		reason := "scheduled"
		deadline, bounded := ctx.Deadline()
		switch {
		case ctx.Err() != nil:
			reason = ctx.Err().Error()
		case *retries >= limit:
			reason = "exhausted"
		case bounded && !retryAt.Before(deadline):
			reason = "deadline"
		}
		retry := !retryAt.IsZero() && reason == "scheduled"
		result.Attempts = append(result.Attempts, attempt)
		if !retryAt.IsZero() {
			var statusErr *HTTPStatusError
			var hint string
			var ignoredHeader bool
			if errors.As(callErr, &statusErr) {
				hint, ignoredHeader = statusErr.hintSource, statusErr.ignoredHeader
			}
			var planned int64
			if retry {
				planned = max(0, time.Until(retryAt).Milliseconds())
			}
			if err := capture.EmitTerminal(ctx, "answer_transport_retry", map[string]any{
				"operation_id": operation, "attempt": number, "http_status": status,
				"network_failure": network, "wait_ms": planned, "due_at": retryAt.UTC(), "reason": reason,
				"retry_limit": limit, "retries_remaining": max(0, limit-*retries),
				"hint_source": hint, "ignored_header": ignoredHeader, "retrying": retry,
			}); err != nil {
				return response, err
			}
		}
		event["attempt"], event["diagnostics"] = attempt, response.Diagnostics
		if err := capture.EmitTerminal(ctx, "answer_response", event); err != nil {
			return response, err
		}
		if !retry {
			return response, callErr
		}
		*retries = *retries + 1
		started := time.Now()
		waitErr := e.readmit(ctx, retryAt, status)
		outcome := "admitted"
		if waitErr != nil {
			outcome = waitErr.Error()
		}
		if err := capture.EmitTerminal(ctx, "answer_retry_wait", map[string]any{
			"operation_id": operation, "attempt": number, "actual_wait_ms": float64(time.Since(started)) / float64(time.Millisecond), "outcome": outcome,
		}); err != nil {
			return response, err
		}
		if waitErr != nil {
			return response, errors.Join(callErr, waitErr)
		}
	}
}

func (e answerExchange) readmit(ctx context.Context, due time.Time, status int) error {
	if status == 524 && e.slot != nil {
		e.slot.release()
		if err := waitUntil(ctx, due); err != nil {
			return err
		}
		if err := e.slot.acquire(ctx); err != nil {
			return err
		}
	}
	return e.client.answerAdmission.wait(ctx, due)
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
