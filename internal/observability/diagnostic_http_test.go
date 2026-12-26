package observability

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/stretchr/testify/require"
)

func TestDiagnosticHTTPClientPreservesCompleteExchanges(t *testing.T) {
	const secret = "known-operational-credential"
	requestBody := `{"secret":"admitted user fact","messages":"` + strings.Repeat("α", 5000) + secret + `"}`
	responseBody := ` {"error":"unknown deployment ` + secret + `"} {malformed second object}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.Equal(t, requestBody, string(body))
		require.Equal(t, "Bearer "+secret, r.Header.Get("Authorization"))
		w.Header().Set("X-Request-Id", "provider-conflict-1")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, responseBody)
	}))
	defer server.Close()
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug}))
	client := DiagnosticHTTPClient(server.Client(), logger, NewCredentialProtector(secret))
	ctx := WithExchangeScope(context.Background(), ExchangeScope{TeamID: "team", RunID: "run", BatchID: "batch"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader(requestBody))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+secret)
	response, err := client.Do(req)
	require.NoError(t, err)
	got, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusConflict, response.StatusCode)
	require.Equal(t, responseBody, string(got))
	require.NotContains(t, output.String(), secret)
	require.NotContains(t, output.String(), "Authorization")
	bodies := map[string]string{}
	digests := map[string]string{}
	for _, line := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n")) {
		var record struct {
			RunID             string              `json:"run_id"`
			StartedAt         time.Time           `json:"started_at"`
			ElapsedMS         *int64              `json:"elapsed_ms"`
			StatusCode        int                 `json:"status_code"`
			Direction         string              `json:"direction"`
			TeamID            string              `json:"team_id"`
			ProviderRequestID string              `json:"provider_request_id"`
			Chunk             DiagnosticBodyChunk `json:"payload_chunk"`
		}
		require.NoError(t, json.Unmarshal(line, &record))
		require.Equal(t, "team", record.TeamID)
		require.Equal(t, "run", record.RunID)
		require.False(t, record.StartedAt.IsZero())
		require.NotNil(t, record.ElapsedMS)
		require.Equal(t, http.StatusConflict, record.StatusCode)
		digests[record.Direction] = record.Chunk.SHA256
		require.Equal(t, "captured", record.Chunk.State)
		if record.Direction == "response" {
			require.Equal(t, "provider-conflict-1", record.ProviderRequestID)
		} else {
			require.Empty(t, record.ProviderRequestID)
		}
		bodies[record.Direction] += record.Chunk.Body
	}
	for direction, body := range bodies {
		digest := sha256.Sum256([]byte(body))
		require.Equal(t, hex.EncodeToString(digest[:]), digests[direction])
	}
	require.Equal(t, strings.ReplaceAll(requestBody, secret, CredentialProtectionRedacted), bodies["request"])
	require.Equal(t, strings.ReplaceAll(responseBody, secret, CredentialProtectionRedacted), bodies["response"])
}

func TestDiagnosticHTTPClientDeadlineBeforeResponse(t *testing.T) {
	var received atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		received.Store(true)
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer server.Close()

	var output bytes.Buffer
	protector := NewCredentialProtector()
	logger := NewConsoleWithProtector(slog.LevelDebug, protector, &output)
	client := DiagnosticHTTPClient(server.Client(), logger.ContextSlog(), protector)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	ctx = WithExchangeScope(ctx, ExchangeScope{RunID: "deadline", ExchangeID: "blocked"})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader("admitted text"))
	require.NoError(t, err)
	_, err = client.Do(req)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.True(t, received.Load())

	var events []string
	for _, line := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n")) {
		var record struct {
			RunID      string              `json:"run_id"`
			ExchangeID string              `json:"exchange_id"`
			Direction  string              `json:"direction"`
			State      string              `json:"transport_capture_state"`
			Chunk      DiagnosticBodyChunk `json:"payload_chunk"`
		}
		require.NoError(t, json.Unmarshal(line, &record))
		require.Equal(t, "deadline", record.RunID)
		require.Equal(t, "blocked", record.ExchangeID)
		events = append(events, record.Direction)
		switch record.Direction {
		case "request":
			require.Equal(t, "admitted text", record.Chunk.Body)
		case "response":
			require.Equal(t, "no_response", record.State)
		case "transport_error":
			require.Contains(t, record.Chunk.Body, context.DeadlineExceeded.Error())
		}
	}
	require.Equal(t, []string{"request", "response", "transport_error"}, events)
}

func TestDiagnosticHTTPClientPreservesTransportFailuresAndDebugFiltering(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo} {
		var output bytes.Buffer
		failure := errors.New("upstream unavailable")
		transport := diagnosticTestTransport(func(*http.Request) (*http.Response, error) { return nil, failure })
		client := DiagnosticHTTPClient(&http.Client{Transport: transport}, slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: level})), NewCredentialProtector())
		req, err := http.NewRequest(http.MethodPost, "http://provider.invalid", strings.NewReader(`{"request":"kept"}`))
		require.NoError(t, err)
		_, err = client.Do(req)
		require.ErrorIs(t, err, failure)
		if level == slog.LevelDebug {
			require.Contains(t, output.String(), "no_response")
			require.NotContains(t, output.String(), "provider_request_id")
		} else {
			require.Empty(t, output.String())
		}
	}
}

func TestDiagnosticHTTPClientMarksInterruptedAndOversizedBodies(t *testing.T) {
	for _, mode := range []string{"interrupted", "oversized", "invalid_utf8"} {
		var output bytes.Buffer
		body := "partial"
		if mode == "oversized" {
			body = strings.Repeat("x", modelprovider.MaxProviderDiagnosticBodyBytes+1)
		}
		if mode == "invalid_utf8" {
			body = string([]byte{0xff})
		}
		transport := diagnosticTestTransport(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
		})
		client := DiagnosticHTTPClient(&http.Client{Transport: transport}, slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})), NewCredentialProtector())
		req, err := http.NewRequest(http.MethodPost, "http://provider.invalid", nil)
		require.NoError(t, err)
		response, err := client.Do(req)
		require.NoError(t, err)
		if mode != "interrupted" {
			var received []byte
			received, err = io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Equal(t, body, string(received))
		} else {
			_, err = response.Body.Read(make([]byte, 3))
			require.NoError(t, err)
		}
		require.NoError(t, response.Body.Close())
		if mode != "interrupted" {
			require.Contains(t, output.String(), `"state":"unavailable"`)
			if mode == "invalid_utf8" {
				require.Contains(t, output.String(), `"reason":6`)
			}
		} else {
			require.Contains(t, output.String(), `"transport_capture_state":"interrupted"`)
		}
	}
}

func TestDiagnosticResponseReadAndCloseCanRunConcurrently(t *testing.T) {
	for range 32 {
		reader, writer := io.Pipe()
		var captures atomic.Int32
		body := &diagnosticResponseBody{ReadCloser: reader, expected: -1, done: func([]byte, string) { captures.Add(1) }}
		var workers sync.WaitGroup
		workers.Add(2)
		go func() { defer workers.Done(); _, _ = io.Copy(io.Discard, body) }()
		go func() {
			defer workers.Done()
			_, _ = writer.Write([]byte("observed provider bytes"))
			_ = writer.Close()
		}()
		_ = body.Close()
		workers.Wait()
		require.EqualValues(t, 1, captures.Load())
	}
}

func TestDiagnosticHTTPClientReadsResponseBeforeBlockedPayloadLogging(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"result":"complete"}`)
	}))
	defer server.Close()
	output := &blockedDiagnosticWriter{started: make(chan struct{}), release: make(chan struct{})}
	base := server.Client()
	base.Timeout = 2 * time.Second
	client := DiagnosticHTTPClient(base, slog.New(slog.NewJSONHandler(output, &slog.HandlerOptions{Level: slog.LevelDebug})), NewCredentialProtector())
	type readResult struct {
		body string
		err  error
	}
	read := make(chan readResult, 1)
	closed := make(chan error, 1)
	go func() {
		response, err := client.Post(server.URL, "application/json", strings.NewReader(`{"request":"kept"}`))
		if err != nil {
			read <- readResult{err: err}
			closed <- err
			return
		}
		body, err := io.ReadAll(response.Body)
		read <- readResult{body: string(body), err: err}
		closed <- response.Body.Close()
	}()
	defer func() {
		close(output.release)
		select {
		case err := <-closed:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("provider response did not close after logging was released")
		}
	}()
	select {
	case <-output.started:
	case <-time.After(5 * time.Second):
		t.Fatal("diagnostic writer was not reached")
	}
	select {
	case result := <-read:
		require.NoError(t, result.err)
		require.Equal(t, `{"result":"complete"}`, result.body)
	default:
		t.Fatal("payload logging blocked the provider request or response read")
	}
}

func TestDiagnosticHTTPClientDoesNotMarkReadErrorsCompleteOnClose(t *testing.T) {
	var output bytes.Buffer
	transport := diagnosticTestTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF)), Header: http.Header{}, ContentLength: 0}, nil
	})
	client := DiagnosticHTTPClient(&http.Client{Transport: transport}, slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})), NewCredentialProtector())
	response, err := client.Get("http://provider.invalid")
	require.NoError(t, err)
	_, err = io.ReadAll(response.Body)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.NoError(t, response.Body.Close())
	require.Contains(t, output.String(), `"transport_capture_state":"interrupted"`)
}

type blockedDiagnosticWriter struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *blockedDiagnosticWriter) Write(body []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.release
	return len(body), nil
}

type diagnosticTestTransport func(*http.Request) (*http.Response, error)

func (f diagnosticTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDiagnosticHTTPClientProviderRequestID(t *testing.T) {
	for _, test := range []struct {
		name             string
		values           []string
		secret           string
		requestSecret    string
		responseBody     string
		withoutProtector bool
		want             string
	}{
		{name: "bodyless failure", values: []string{"provider-429:a/b.c_1"}, want: "provider-429:a/b.c_1"},
		{name: "maximum", values: []string{strings.Repeat("a", 128)}, want: strings.Repeat("a", 128)},
		{name: "unavailable response capture", values: []string{"safe-response-id"}, responseBody: string([]byte{0xff}), want: "safe-response-id"},
		{name: "missing"},
		{name: "empty", values: []string{""}},
		{name: "duplicate", values: []string{"one", "two"}},
		{name: "duplicate identical", values: []string{"one", "one"}},
		{name: "combined", values: []string{"one,two"}},
		{name: "invalid", values: []string{"unsafe identity"}},
		{name: "non ASCII", values: []string{"identité"}},
		{name: "oversized", values: []string{strings.Repeat("a", 129)}},
		{name: "configured credential", values: []string{"configured-credential"}, secret: "configured-credential"},
		{name: "request credential", values: []string{"presented-credential"}, requestSecret: "presented-credential"},
		{name: "percent encoded configured credential", values: []string{"configured%2Dcredential"}, secret: "configured-credential"},
		{name: "JSON escaped request credential", values: []string{`presented\u002dcredential`}, requestSecret: "presented-credential"},
		{name: "unavailable protection", values: []string{"safe-id"}, withoutProtector: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for _, value := range test.values {
					w.Header().Add("X-Request-Id", value)
				}
				w.Header().Set("Set-Cookie", "private-cookie-value")
				w.Header().Set("X-Other-Header", "private-other-value")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, test.responseBody)
			}))
			defer server.Close()
			var output bytes.Buffer
			var protector DiagnosticProtector = NewCredentialProtector(test.secret)
			if test.withoutProtector {
				protector = nil
			}
			client := DiagnosticHTTPClient(server.Client(), slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})), protector)
			ctx := WithExchangeScope(WithAuthenticationSecrets(t.Context(), test.requestSecret), ExchangeScope{ExchangeID: "local-exchange"})
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader("admitted request"))
			require.NoError(t, err)
			response, err := client.Do(req)
			require.NoError(t, err)
			require.Equal(t, http.StatusTooManyRequests, response.StatusCode)
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Equal(t, test.responseBody, string(body))
			require.NoError(t, response.Body.Close())
			var directions []string
			warnings := 0
			for _, line := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n")) {
				var row map[string]any
				require.NoError(t, json.Unmarshal(line, &row))
				if row["msg"] != "ai_exchange_payload" {
					require.NotContains(t, row, "provider_request_id")
					if row["msg"] == "diagnostic_body_unavailable" && row["direction"] == "response" {
						warnings++
					}
					continue
				}
				require.Equal(t, "local-exchange", row["exchange_id"])
				direction := row["direction"].(string)
				directions = append(directions, direction)
				if direction == "response" && test.want != "" {
					require.Equal(t, test.want, row["provider_request_id"])
				} else {
					require.NotContains(t, row, "provider_request_id")
				}
			}
			require.ElementsMatch(t, []string{"request", "response"}, directions)
			if test.responseBody != "" {
				require.Equal(t, 1, warnings)
			}
			require.NotContains(t, output.String(), "private-cookie-value")
			require.NotContains(t, output.String(), "private-other-value")
			if test.secret != "" {
				require.NotContains(t, output.String(), test.secret)
			}
			if test.requestSecret != "" {
				require.NotContains(t, output.String(), test.requestSecret)
			}
		})
	}
}

func TestDiagnosticHTTPClientKeepsProviderRequestIDsLocalToExchange(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/headerless" {
			w.Header().Set("X-Request-Id", "provider-"+strings.TrimPrefix(r.URL.Path, "/"))
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	var output bytes.Buffer
	client := DiagnosticHTTPClient(server.Client(), slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug})), NewCredentialProtector())
	responses := make(map[string]*http.Response)
	for _, exchangeID := range []string{"first", "second", "headerless"} {
		ctx := WithExchangeScope(t.Context(), ExchangeScope{ExchangeID: exchangeID})
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/"+exchangeID, strings.NewReader("admitted request"))
		require.NoError(t, err)
		response, err := client.Do(request)
		require.NoError(t, err)
		require.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
		responses[exchangeID] = response
	}
	for _, exchangeID := range []string{"second", "headerless", "first"} {
		body, err := io.ReadAll(responses[exchangeID].Body)
		require.NoError(t, err)
		require.Empty(t, body)
		require.NoError(t, responses[exchangeID].Body.Close())
	}
	seen := make(map[string]int)
	for _, line := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n")) {
		var row map[string]any
		require.NoError(t, json.Unmarshal(line, &row))
		require.Equal(t, "ai_exchange_payload", row["msg"])
		exchangeID := row["exchange_id"].(string)
		direction := row["direction"].(string)
		seen[exchangeID+":"+direction]++
		if direction == "response" && exchangeID != "headerless" {
			require.Equal(t, "provider-"+exchangeID, row["provider_request_id"])
		} else {
			require.NotContains(t, row, "provider_request_id")
		}
	}
	require.Equal(t, map[string]int{
		"first:request": 1, "first:response": 1,
		"second:request": 1, "second:response": 1,
		"headerless:request": 1, "headerless:response": 1,
	}, seen)
}
