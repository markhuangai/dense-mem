package handler

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/sse"
	"github.com/markhuangai/dense-mem/internal/storage/inmem"
	"github.com/markhuangai/dense-mem/internal/tools/registry"
	"github.com/stretchr/testify/require"
)

func TestMCPHandlerIdlePostHeartbeat(t *testing.T) {
	for _, outcome := range []string{"success", "rpc_error", "tool_error", "disconnect", "disabled", "json", "default"} {
		t.Run(outcome, func(t *testing.T) {
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			entered := make(chan struct{})
			cancelled := make(chan struct{})
			var logs progressLogBuffer
			logger := observability.NewWithHandler(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
			reg := registry.New()
			tool := mcpContractTool(t, registry.ToolRecallMemory)
			tool.Invoke = func(ctx context.Context, _ string, _ map[string]any) (map[string]any, error) {
				close(entered)
				select {
				case <-ctx.Done():
					close(cancelled)
					logger.ContextSlog().ErrorContext(ctx, "heartbeat_fixture_failure", "error", heartbeatTestSecret)
					return nil, registry.NewToolResultError(map[string]any{"reason_code": "request_cancelled"})
				case <-release:
				}
				if outcome == "rpc_error" || outcome == "tool_error" {
					logger.ContextSlog().ErrorContext(ctx, "heartbeat_fixture_failure", "error", heartbeatTestSecret)
					if outcome == "rpc_error" {
						return nil, &registry.ContractValidationFailure{Result: registry.ContractValidationResult{
							Issues: []registry.ContractValidationIssue{{Path: "/query", Code: "unavailable", Message: "query unavailable"}},
						}}
					}
					return nil, errors.New("provider unavailable")
				}
				return map[string]any{"completed": true}, nil
			}
			require.NoError(t, reg.Register(tool))
			teamID := uuid.New()
			limiter := inmem.NewInMemoryConcurrencyLimiter(1, time.Hour)
			h := NewMCPHandlerWithLifecycle(reg, logger.ContextSlog(), sse.NewStreamLifecycle(limiter))
			interval := 20 * time.Millisecond
			if outcome == "disabled" {
				interval = -1
			}
			if outcome == "default" {
				interval = 0
			}
			h.SetStreamKeepAlive(interval)
			clientConn, finished := heartbeatPipe(t, h, teamID)
			require.NoError(t, clientConn.SetDeadline(time.Now().Add(3*time.Second)))
			accept := "text/event-stream"
			if outcome == "json" {
				accept = "application/json"
			}
			req := heartbeatRequest(t, `{"jsonrpc":"2.0","id":9007199254740993,"method":"tools/call","params":{"name":"recall_memory","arguments":{"query":"wait"},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`, accept, "2026-07-28")
			require.NoError(t, req.Write(clientConn))
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("tool did not start")
			}
			if outcome == "disabled" || outcome == "json" || outcome == "default" {
				require.NoError(t, clientConn.SetReadDeadline(time.Now().Add(80*time.Millisecond)))
				var first [1]byte
				n, readErr := clientConn.Read(first[:])
				require.Zero(t, n, "disabled/default keepalive and JSON must produce no premature bytes while work is held")
				var timeout net.Error
				require.ErrorAs(t, readErr, &timeout)
				require.True(t, timeout.Timeout())
				require.NoError(t, clientConn.SetReadDeadline(time.Now().Add(3*time.Second)))
				unblock()
			}
			response, err := http.ReadResponse(bufio.NewReader(clientConn), req)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, response.StatusCode)
			if outcome == "json" {
				require.Equal(t, "application/json", response.Header.Get("Content-Type"))
			} else {
				require.Contains(t, response.Header.Get("Content-Type"), "text/event-stream")
			}
			reader := bufio.NewReader(response.Body)
			if outcome != "disabled" && outcome != "json" && outcome != "default" {
				for range 2 {
					line, err := reader.ReadString('\n')
					require.NoError(t, err)
					require.Equal(t, ":\n", line, "held work without a progress token must flush a comment")
					line, err = reader.ReadString('\n')
					require.NoError(t, err)
					require.Equal(t, "\n", line, "heartbeat must be a complete comment frame")
				}
				require.Empty(t, logs.String(), "idle heartbeat ticks must not emit INFO logs")
			}
			if outcome == "disconnect" {
				require.NoError(t, clientConn.Close())
				select {
				case <-cancelled:
				case <-time.After(time.Second):
					t.Fatal("idle POST disconnect did not cancel the operation")
				}
			} else {
				unblock()
				body, err := io.ReadAll(reader)
				require.NoError(t, err)
				require.NotContains(t, string(body), heartbeatTestSecret)
				var terminals []map[string]json.RawMessage
				if outcome == "json" {
					var terminal map[string]json.RawMessage
					require.NoError(t, json.Unmarshal(body, &terminal))
					terminals = append(terminals, terminal)
				}
				for _, line := range strings.Split(string(body), "\n") {
					if strings.HasPrefix(line, "data: ") {
						var terminal map[string]json.RawMessage
						require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &terminal))
						terminals = append(terminals, terminal)
					}
				}
				require.Len(t, terminals, 1, "comments cannot substitute for the single terminal response")
				require.Equal(t, "9007199254740993", string(terminals[0]["id"]))
				if outcome == "rpc_error" {
					require.Empty(t, terminals[0]["result"])
					var rpcError struct {
						Code int             `json:"code"`
						Data json.RawMessage `json:"data"`
					}
					require.NoError(t, json.Unmarshal(terminals[0]["error"], &rpcError))
					require.Equal(t, -32602, rpcError.Code)
					require.NotEmpty(t, rpcError.Data)
				} else if outcome == "tool_error" {
					require.Empty(t, terminals[0]["error"])
					require.Contains(t, string(terminals[0]["result"]), `"isError":true`)
					require.Contains(t, string(terminals[0]["result"]), `"reason_code":"read_unavailable"`)
					require.NotContains(t, string(body), "provider unavailable")
				} else {
					require.Empty(t, terminals[0]["error"])
					require.Contains(t, string(terminals[0]["result"]), `"completed":true`)
				}
			}
			select {
			case <-finished:
			case <-time.After(time.Second):
				t.Fatal("idle POST handler did not release its stream")
			}
			expectedOutcome := outcome
			if outcome == "disabled" || outcome == "json" || outcome == "default" {
				expectedOutcome = "success"
			}
			if outcome == "disconnect" {
				expectedOutcome = "cancelled"
			}
			assertHeartbeatOutcomeLog(t, logs.String(), expectedOutcome)
			releaseSlot, err := limiter.Acquire(t.Context(), teamID.String())
			require.NoError(t, err, "terminal response and disconnect must release the stream slot")
			releaseSlot()
		})
	}
}

const heartbeatTestSecret = "heartbeat-operational-credential"

func heartbeatPipe(t *testing.T, h *MCPHandler, teamID uuid.UUID) (net.Conn, <-chan struct{}) {
	t.Helper()
	e := echo.New()
	e.POST("/mcp", h.HandlePost)
	serverConn, clientConn := net.Pipe()
	listener := &progressPipeListener{connection: serverConn, closed: make(chan struct{})}
	finished := make(chan struct{})
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(finished)
		ctx := mcpTestContext(r.Context(), teamID, []string{"read"})
		ctx = correlation.WithID(ctx, "heartbeat-request")
		ctx = observability.WithAuthenticationSecrets(ctx, heartbeatTestSecret)
		e.ServeHTTP(w, r.WithContext(ctx))
	})}
	serveDone := make(chan struct{})
	go func() { defer close(serveDone); _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = server.Close()
		select {
		case <-serveDone:
		case <-time.After(time.Second):
			t.Error("HTTP serving did not stop")
		}
	})
	require.NoError(t, clientConn.SetDeadline(time.Now().Add(3*time.Second)))
	return clientConn, finished
}

func assertHeartbeatOutcomeLog(t *testing.T, logs, expected string) {
	t.Helper()
	require.NotContains(t, logs, heartbeatTestSecret)
	var outcomes []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record))
		if record["msg"] == "mcp_tool_outcome" {
			outcomes = append(outcomes, record)
		}
	}
	require.Len(t, outcomes, 1)
	require.Equal(t, "heartbeat-request", outcomes[0]["correlation_id"])
	require.Equal(t, expected, outcomes[0]["application_outcome"])
	if expected != "success" {
		require.Contains(t, logs, "heartbeat_fixture_failure")
		require.Contains(t, logs, "[REDACTED]")
		require.Equal(t, "ERROR", outcomes[0]["level"])
	}
}

func TestMCPHandlerIdlePostHeartbeatEarlyResponses(t *testing.T) {
	for _, test := range []struct {
		name, payload, version, contentType string
		status, rpcCode                     int
	}{
		{name: "malformed JSON", payload: `{`, version: "2026-07-28", status: http.StatusBadRequest, contentType: "text/plain; charset=utf-8"},
		{name: "unsupported version", payload: `{"jsonrpc":"2.0","id":7,"method":"tools/list"}`, version: "2099-01-01", status: http.StatusBadRequest, contentType: "application/json", rpcCode: -32600},
		{name: "unsupported modern version", payload: `{"jsonrpc":"2.0","id":7,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2099-01-01","io.modelcontextprotocol/clientCapabilities":{}}}}`, version: "2099-01-01", status: http.StatusBadRequest, contentType: "application/json", rpcCode: -32022},
		{name: "invalid arguments", payload: `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"recall_memory","arguments":{"query":"wait","limit":"invalid"},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`, version: "2026-07-28", status: http.StatusBadRequest, contentType: "application/json", rpcCode: -32602},
		{name: "notification", payload: `{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`, version: "2026-07-28", status: http.StatusAccepted},
	} {
		t.Run(test.name, func(t *testing.T) {
			reg := registry.New()
			tool := mcpContractTool(t, registry.ToolRecallMemory)
			tool.Invoke = func(context.Context, string, map[string]any) (map[string]any, error) {
				t.Error("an early rejection or notification must not invoke a tool")
				return nil, errors.New("unexpected invocation")
			}
			require.NoError(t, reg.Register(tool))
			h := NewMCPHandler(reg, testMCPLogger())
			h.SetStreamKeepAlive(time.Minute)
			conn, finished := heartbeatPipe(t, h, uuid.New())
			req := heartbeatRequest(t, test.payload, "application/json, text/event-stream", test.version)
			require.NoError(t, req.Write(conn))
			response, err := http.ReadResponse(bufio.NewReader(conn), req)
			require.NoError(t, err)
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Equal(t, test.status, response.StatusCode)
			require.False(t, strings.HasPrefix(string(body), ":"), "early responses must not begin with an SSE comment")
			require.NotContains(t, string(body), "\n:\n")
			require.NotContains(t, string(body), "event: message")
			if test.contentType != "" {
				require.Equal(t, test.contentType, response.Header.Get("Content-Type"))
			}
			if test.rpcCode != 0 {
				var terminal struct {
					Error struct {
						Code int `json:"code"`
					} `json:"error"`
					Result json.RawMessage `json:"result"`
				}
				require.NoError(t, json.Unmarshal(body, &terminal))
				require.Equal(t, test.rpcCode, terminal.Error.Code)
				require.Empty(t, terminal.Result)
			} else if test.name == "notification" {
				require.Empty(t, body)
			} else {
				require.Contains(t, string(body), "malformed payload:")
			}
			select {
			case <-finished:
			case <-time.After(time.Second):
				t.Fatal("early response did not finish")
			}
		})
	}
}

func heartbeatRequest(t *testing.T, payload, accept, version string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://pipe/mcp", strings.NewReader(payload))
	require.NoError(t, err)
	req.Header.Set("Accept", accept)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("MCP-Protocol-Version", version)
	var envelope struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	if json.Unmarshal([]byte(payload), &envelope) == nil {
		req.Header.Set("Mcp-Method", envelope.Method)
		if envelope.Params.Name != "" {
			req.Header.Set("Mcp-Name", envelope.Params.Name)
		}
	}
	return req
}
