package modelprovider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	NetworkConnectionReset     = "connection_reset"
	NetworkTemporaryDNS        = "temporary_dns"
	NetworkInterruptedResponse = "interrupted_response"
	NetworkTimeout             = "network_timeout"
)

// TransientNetworkFailure returns a bounded classification from the observed transport error.
func TransientNetworkFailure(err error) string {
	if err == nil || errors.Is(err, context.Canceled) {
		return ""
	}
	var provider *ProviderError
	if errors.As(err, &provider) && IsTransientNetworkFailure(provider.NetworkFailure) {
		return provider.NetworkFailure
	}
	var dns *net.DNSError
	var timeout net.Error
	switch {
	case errors.As(err, &dns) && (dns.IsTemporary || dns.IsTimeout):
		return NetworkTemporaryDNS
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout():
		return NetworkTimeout
	case errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE):
		return NetworkConnectionReset
	case errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF):
		return NetworkInterruptedResponse
	default:
		return ""
	}
}

func IsTransientNetworkFailure(outcome string) bool {
	switch outcome {
	case NetworkConnectionReset, NetworkTemporaryDNS, NetworkInterruptedResponse, NetworkTimeout:
		return true
	default:
		return false
	}
}

const (
	ProviderFailureClassTimeout             = "timeout"
	ProviderFailureClassRateLimited         = "rate_limited"
	ProviderFailureClassHTTPClient          = "http_4xx"
	ProviderFailureClassHTTPServer          = "http_5xx"
	ProviderFailureClassHTTPUnexpected      = "http_unexpected"
	ProviderFailureClassTransport           = "transport"
	ProviderFailureClassProtocol            = "provider_protocol"
	ProviderFailureClassRequestInvalid      = "request_invalid"
	ProviderFailureClassProviderUnavailable = "provider_unavailable"

	providerFailureMaxRetryAfter = 5 * time.Minute
)

var ErrCreditBalanceExhausted = errors.New("credit_balance_exhausted")

// CreditBalanceExhausted distinguishes a billing failure from a temporary
// throttle. Provider message text never controls retry policy.
func CreditBalanceExhausted(status int, body []byte) bool {
	if status != http.StatusTooManyRequests {
		return false
	}
	var response struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	return json.Unmarshal(body, &response) == nil && (response.Error.Code == "credit_balance_exhausted" || response.Error.Code == "insufficient_quota")
}

// ErrVerifierTimeout is returned when a verifier request times out.
var ErrVerifierTimeout = errors.New("verifier request timed out")

// ErrVerifierProvider is returned when the verifier provider encounters an error.
var ErrVerifierProvider = errors.New("verifier provider error")

// ErrVerifierRateLimit is returned when the verifier provider rate limits the request.
var ErrVerifierRateLimit = errors.New("verifier request rate limited")

// ErrVerifierMalformedResponse is returned when the verifier provider returns a response
// that cannot be parsed or does not conform to the expected schema.
var ErrVerifierMalformedResponse = errors.New("verifier malformed response")

// TimeoutError wraps ErrVerifierTimeout with additional context.
type TimeoutError struct {
	Provider string
	Message  string
}

// Error implements the error interface.
func (e *TimeoutError) Error() string {
	return fmt.Sprintf("%s: %s: %s", ErrVerifierTimeout, e.Provider, e.Message)
}

// Is allows errors.Is to match ErrVerifierTimeout.
func (e *TimeoutError) Is(target error) bool {
	return target == ErrVerifierTimeout
}

// ProviderError wraps ErrVerifierProvider with additional context.
type ProviderError struct {
	ContextRejected bool
	Provider        string
	Message         string
	Cause           error
	FailureClass    string
	StatusCode      int
	NetworkFailure  string
	RetryAfter      time.Duration
}

// Error implements the error interface.
func (e *ProviderError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s: %s: %v", ErrVerifierProvider, e.Provider, e.Message, e.Cause)
	}
	return fmt.Sprintf("%s: %s: %s", ErrVerifierProvider, e.Provider, e.Message)
}

// Is allows errors.Is to match ErrVerifierProvider.
func (e *ProviderError) Is(target error) bool {
	return target == ErrVerifierProvider
}

// Unwrap returns the underlying cause.
func (e *ProviderError) Unwrap() error {
	return e.Cause
}

const maxRetryAfterSeconds = 300

// RetryAfterSeconds parses a provider delay or HTTP date and caps the wait.
func RetryAfterSeconds(value string, now time.Time) int {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds >= maxRetryAfterSeconds {
			return int(providerFailureMaxRetryAfter / time.Second)
		}
		if seconds > 0 {
			return seconds
		}
		return 0
	}
	retryAt, err := http.ParseTime(value)
	if err != nil {
		return 0
	}
	delay := retryAt.Sub(now)
	if delay <= 0 {
		return 0
	}
	if delay >= maxRetryAfterSeconds*time.Second {
		return int(providerFailureMaxRetryAfter / time.Second)
	}
	return int((delay + time.Second - 1) / time.Second)
}

// RateLimitError wraps ErrVerifierRateLimit with additional context.
type RateLimitError struct {
	Provider   string
	Message    string
	RetryAfter int
}

// Error implements the error interface.
func (e *RateLimitError) Error() string {
	return fmt.Sprintf("%s: %s: %s", ErrVerifierRateLimit, e.Provider, e.Message)
}

// Is allows errors.Is to match ErrVerifierRateLimit.
func (e *RateLimitError) Is(target error) bool {
	return target == ErrVerifierRateLimit
}

// MalformedResponseError wraps ErrVerifierMalformedResponse with additional context.
type MalformedResponseError struct {
	Provider                string
	Message                 string
	RawJSON                 string
	FailureClass            string
	Attempts                int
	ValidationStage         string
	ValidationFieldFamilies []string
	Measurement             *FailureMeasurement
}

// FailureMeasurement is bounded numeric context for a deterministic
// validation failure. It never contains provider or evidence content.
type FailureMeasurement struct {
	Unit            string
	Observed        int
	ObservedAtLeast bool
	Limit           int
}

// Error implements the error interface.
func (e *MalformedResponseError) Error() string {
	return fmt.Sprintf("%s: %s: %s", ErrVerifierMalformedResponse, e.Provider, e.Message)
}

// Is allows errors.Is to match ErrVerifierMalformedResponse.
func (e *MalformedResponseError) Is(target error) bool {
	return target == ErrVerifierMalformedResponse
}

// ProviderFailureMetadata is safe, bounded retry data derived from a provider error.
type ProviderFailureMetadata struct {
	Class      string
	StatusCode int
	RetryAfter time.Duration
}

// ProviderFailureDetails excludes provider messages and response bodies.
func ProviderFailureDetails(err error) ProviderFailureMetadata {
	var rateLimit *RateLimitError
	if errors.As(err, &rateLimit) {
		retryAfter := time.Duration(0)
		switch {
		case rateLimit.RetryAfter >= int(providerFailureMaxRetryAfter/time.Second):
			retryAfter = providerFailureMaxRetryAfter
		case rateLimit.RetryAfter > 0:
			retryAfter = time.Duration(rateLimit.RetryAfter) * time.Second
		}
		return ProviderFailureMetadata{
			Class:      ProviderFailureClassRateLimited,
			StatusCode: 429,
			RetryAfter: retryAfter,
		}
	}
	if errors.Is(err, ErrVerifierTimeout) {
		return ProviderFailureMetadata{Class: ProviderFailureClassTimeout}
	}
	var provider *ProviderError
	if errors.As(err, &provider) {
		class := provider.FailureClass
		if class == "" {
			class = ProviderFailureClassProviderUnavailable
		}
		return ProviderFailureMetadata{
			Class:      class,
			StatusCode: provider.StatusCode,
			RetryAfter: min(max(provider.RetryAfter, 0), providerFailureMaxRetryAfter),
		}
	}
	return ProviderFailureMetadata{Class: ProviderFailureClassProviderUnavailable}
}

// DecisionInputLimit identifies the rejected exchange in an atomic task.
type DecisionInputLimit struct {
	References                           []string
	Exchange, Estimated, Reported, Limit int
}

func (e *DecisionInputLimit) Error() string {
	return fmt.Sprintf("reported_context_limit: exchange %d HTTP 200, estimated %d, reported %d, limit %d. Complete task rejected, sibling exchanges may be within limit", e.Exchange, e.Estimated, e.Reported, e.Limit)
}
