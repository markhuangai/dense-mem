package observability

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

type exchangeScopeKey struct{}

type ExchangeScope struct {
	Lookup                                                        int
	SpaceID                                                       string
	TeamID, RunID, BatchID, OperationID, AssessmentID, ExchangeID string
	Attempt                                                       int
	SourceOwnerIDs                                                []string
}

func WithExchangeScope(ctx context.Context, scope ExchangeScope) context.Context {
	return context.WithValue(ctx, exchangeScopeKey{}, scope)
}

func ExchangeScopeFromContext(ctx context.Context) ExchangeScope {
	scope, _ := ctx.Value(exchangeScopeKey{}).(ExchangeScope)
	return scope
}

// DiagnosticHTTPClient preserves transport behavior and only observes bodies
// already admitted by the caller and a protected provider response request ID.
func DiagnosticHTTPClient(client *http.Client, logger *slog.Logger, protector DiagnosticProtector) *http.Client {
	if client == nil {
		client = &http.Client{}
	}
	copyClient := *client
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	copyClient.Transport = &diagnosticTransport{base: base, logger: logger, protector: protector}
	return &copyClient
}

type diagnosticTransport struct {
	base      http.RoundTripper
	logger    *slog.Logger
	protector DiagnosticProtector
}

func (t *diagnosticTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	ctx := request.Context()
	if t.logger == nil || !t.logger.Enabled(ctx, slog.LevelDebug) {
		return t.base.RoundTrip(request)
	}
	scope := ExchangeScopeFromContext(ctx)
	exchangeID := scope.ExchangeID
	if exchangeID == "" {
		exchangeID = uuid.NewString()
	}
	attrs := []slog.Attr{slog.String("exchange_id", exchangeID), slog.String("invocation_id", requestctx.RememberInvocationIDFromContext(ctx))}
	if _, ok := ctx.Value(exchangeScopeKey{}).(ExchangeScope); ok {
		if scope.TeamID != "" {
			attrs = append(attrs, slog.String("team_id", scope.TeamID))
		}
		attrs = append(attrs, slog.String("run_id", scope.RunID), slog.String("batch_id", scope.BatchID), slog.String("operation_id", scope.OperationID), slog.String("assessment_id", scope.AssessmentID), slog.Int("attempt", scope.Attempt), slog.Any("source_owner_ids", scope.SourceOwnerIDs))
	}
	var body []byte
	state := "captured"
	if request.Body != nil && request.GetBody != nil {
		copyBody, err := request.GetBody()
		if err == nil {
			body, err = io.ReadAll(io.LimitReader(copyBody, modelprovider.MaxProviderDiagnosticBodyBytes+1))
			_ = copyBody.Close()
		}
		if err != nil {
			state = "unavailable"
			body = nil
		}
	} else if request.Body != nil {
		state = "unavailable"
	}
	started := time.Now()
	attrs = append(attrs, slog.Time("started_at", started.UTC()))
	response, err := t.base.RoundTrip(request)
	measure := func(end time.Time, state string) {
		call, _ := ctx.Value(mcpTimingKey{}).(*MCPCall)
		if call == nil || (call.tool != "recall_memory" && call.tool != "trace_memory") {
			return
		}
		stage := "assessment_http"
		if strings.HasSuffix(request.URL.Path, "/embeddings") {
			stage = "embedding_http"
		}
		outcome := "success"
		if state != "captured" || response == nil || response.StatusCode < 200 || response.StatusCode >= 300 {
			outcome = "error"
		}
		call.recordExchange(stage, outcome, started, end, exchangeID)
	}
	if err != nil {
		measure(time.Now(), "no_response")
		attrs = append(attrs, slog.Int64("elapsed_ms", time.Since(started).Milliseconds()))
		t.log(ctx, "request", body, state, attrs)
		t.log(ctx, "response", nil, "no_response", attrs)
		t.log(ctx, "transport_error", []byte(err.Error()), "captured", attrs)
		return response, err
	}
	attrs = append(attrs, slog.Int("status_code", response.StatusCode))
	providerRequestID := ""
	if values := response.Header.Values("X-Request-Id"); len(values) == 1 && modelprovider.ValidProviderRequestID(values[0]) {
		providerRequestID = values[0]
	}
	if response.Body == nil {
		measure(time.Now(), "no_response")
		attrs = append(attrs, slog.Int64("elapsed_ms", time.Since(started).Milliseconds()))
		t.log(ctx, "request", body, state, attrs)
		t.logResponse(ctx, providerRequestID, nil, "no_response", attrs)
		return response, nil
	}
	response.Body = &diagnosticResponseBody{ReadCloser: response.Body, expected: response.ContentLength, measure: measure, done: func(observed []byte, responseState string) {
		attrs = append(attrs, slog.Int64("elapsed_ms", time.Since(started).Milliseconds()))
		t.log(ctx, "request", body, state, attrs)
		t.logResponse(ctx, providerRequestID, observed, responseState, attrs)
	}}
	return response, nil
}

func (t *diagnosticTransport) logResponse(ctx context.Context, providerRequestID string, body []byte, state string, attrs []slog.Attr) {
	var eventAttrs []slog.Attr
	if providerRequestID != "" {
		protected, reason := ProtectDiagnosticText(ctx, t.protector, []byte(providerRequestID), 128)
		if reason == CredentialProtectionAvailable && string(protected) == providerRequestID {
			eventAttrs = append(eventAttrs, slog.String("provider_request_id", providerRequestID))
		}
	}
	attrs = append(append([]slog.Attr{}, attrs...), slog.String("direction", "response"), slog.String("transport_capture_state", state))
	logDiagnosticBody(ctx, t.logger, t.protector, "ai_exchange_payload", body, modelprovider.MaxProviderDiagnosticBodyBytes, eventAttrs, attrs...)
}

func (t *diagnosticTransport) log(ctx context.Context, direction string, body []byte, state string, attrs []slog.Attr) {
	attrs = append(append([]slog.Attr{}, attrs...), slog.String("direction", direction), slog.String("transport_capture_state", state))
	LogDiagnosticBody(ctx, t.logger, t.protector, "ai_exchange_payload", body, modelprovider.MaxProviderDiagnosticBodyBytes, attrs...)
}

type diagnosticResponseBody struct {
	io.ReadCloser
	body     []byte
	observed int64
	expected int64
	readEOF  bool
	readErr  bool
	mu       sync.Mutex
	once     sync.Once
	done     func([]byte, string)
	measure  func(time.Time, string)
	lastRead time.Time
}

func (b *diagnosticResponseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lastRead = time.Now()
	b.observed += int64(n)
	if remaining := modelprovider.MaxProviderDiagnosticBodyBytes + 1 - len(b.body); remaining > 0 {
		b.body = append(b.body, p[:min(n, remaining)]...)
	}
	b.readEOF = b.readEOF || err == io.EOF
	b.readErr = b.readErr || (err != nil && err != io.EOF)
	return n, err
}

func (b *diagnosticResponseBody) Close() error {
	err := b.ReadCloser.Close()
	b.mu.Lock()
	defer b.mu.Unlock()
	state := "interrupted"
	if !b.readErr && (b.readEOF || (err == nil && b.expected >= 0 && b.observed == b.expected)) {
		state = "captured"
	}
	// EOF must reach the HTTP client before diagnostic work can consume its timeout.
	b.once.Do(func() {
		// Close may be deferred until after decoding; don't charge that work to HTTP.
		if b.measure != nil {
			if b.lastRead.IsZero() {
				b.lastRead = time.Now()
			}
			b.measure(b.lastRead, state)
		}
		b.done(b.body, state)
	})
	return err
}
