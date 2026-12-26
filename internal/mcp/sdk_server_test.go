package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	sdkjsonrpc "github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/domain"
	httpmiddleware "github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/operations"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/markhuangai/dense-mem/internal/tools/registry"
)

func TestSDKHTTPHandlerUsesTheSharedRegistryAndSupportsFrozenAndCurrentFlows(t *testing.T) {
	logger, _ := testLogger(t)
	reg := registry.New()
	require.NoError(t, reg.Register(registry.Tool{
		Name:           "read_tool",
		Description:    "read",
		InputSchema:    map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}},
		OutputSchema:   map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}, "additionalProperties": false},
		RequiredScopes: []string{"read"},
		Invoke: func(_ context.Context, _ string, input map[string]any) (map[string]any, error) {
			return map[string]any{"value": input["value"]}, nil
		},
	}))
	server := NewServerWithScopes(reg, "profile-a", []string{"read"}, logger)
	handler := server.NewSDKHTTPHandler(true)

	originalBuildVersion := operations.BuildVersion
	t.Cleanup(func() { operations.BuildVersion = originalBuildVersion })
	for _, build := range []struct {
		stamp, want string
		team        TeamContext
	}{
		{originalBuildVersion, operations.RuntimeBuildVersion(), TeamContext{}},
		{"v2.8.1-rc.2", "v2.8.1-rc.2", TeamContext{Name: "Research", Description: "Shared research"}},
		{"invalid\nversion", "development", TeamContext{}},
	} {
		operations.BuildVersion = build.stamp
		identityServer := NewServerWithScopesAndTeamContext(reg, "profile-a", []string{"read"}, build.team, logger)
		for _, version := range []string{"2025-11-25", "2026-07-28"} {
			t.Run(version, func(t *testing.T) {
				method := "initialize"
				params := `{"protocolVersion":"` + version + `"}`
				if version == "2026-07-28" {
					method = "server/discover"
					params = `{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}`
				}
				body := `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":` + params + `}`
				request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("Accept", "application/json, text/event-stream")
				request.Header.Set("MCP-Protocol-Version", version)
				if version == "2026-07-28" {
					request.Header.Set("Mcp-Method", "server/discover")
				}
				response := httptest.NewRecorder()
				identityServer.NewSDKHTTPHandler(true).ServeHTTP(response, request)
				require.Equal(t, http.StatusOK, response.Code)
				var envelope struct {
					Result struct {
						ProtocolVersion   string                     `json:"protocolVersion"`
						SupportedVersions []string                   `json:"supportedVersions"`
						ServerInfo        *sdkmcp.Implementation     `json:"serverInfo"`
						Meta              map[string]json.RawMessage `json:"_meta"`
					} `json:"result"`
					Error any `json:"error"`
				}
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &envelope))
				require.Nil(t, envelope.Error)
				identity := envelope.Result.ServerInfo
				if version == "2026-07-28" {
					require.NoError(t, json.Unmarshal(envelope.Result.Meta["io.modelcontextprotocol/serverInfo"], &identity))
				}
				require.NotNil(t, identity)
				require.Equal(t, build.want, identity.Version)
				require.Equal(t, identityServer.serverName(), identity.Name)
				require.Equal(t, identityServer.serverDescription(), identity.Description)
				if build.team.Name == "" {
					require.Empty(t, identity.Title)
				} else {
					require.Equal(t, build.team.Name, identity.Title)
				}

				if version == "2026-07-28" {
					require.Contains(t, envelope.Result.SupportedVersions, version)
				} else {
					require.Equal(t, version, envelope.Result.ProtocolVersion)
				}
			})
		}

	}
	operations.BuildVersion = originalBuildVersion

	discoverRequest := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":11,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`))
	discoverRequest.Header.Set("Content-Type", "application/json")
	discoverRequest.Header.Set("Accept", "application/json, text/event-stream")
	discoverRequest.Header.Set("MCP-Protocol-Version", "2026-07-28")
	discoverRequest.Header.Set("Mcp-Method", "server/discover")
	discoverResponse := httptest.NewRecorder()
	handler.ServeHTTP(discoverResponse, discoverRequest)
	require.Equal(t, http.StatusOK, discoverResponse.Code)
	require.Contains(t, discoverResponse.Body.String(), `"supportedVersions"`)
	require.Contains(t, discoverResponse.Body.String(), `2026-07-28`)

	listRequest := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`))
	listRequest.Header.Set("Content-Type", "application/json")
	listRequest.Header.Set("Accept", "application/json, text/event-stream")
	listRequest.Header.Set("MCP-Protocol-Version", "2025-11-25")
	listResponse := httptest.NewRecorder()
	handler.ServeHTTP(listResponse, listRequest)
	require.Equal(t, http.StatusOK, listResponse.Code)
	require.Contains(t, listResponse.Body.String(), `"name":"read_tool"`)
	require.Contains(t, listResponse.Body.String(), `"outputSchema":`)
	require.Contains(t, listResponse.Body.String(), `"value":{"type":"string"}`)

	callRequest := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read_tool","arguments":{"value":"ok"}}}`))
	callRequest.Header.Set("Content-Type", "application/json")
	callRequest.Header.Set("Accept", "application/json, text/event-stream")
	callRequest.Header.Set("MCP-Protocol-Version", "2025-11-25")
	callResponse := httptest.NewRecorder()
	handler.ServeHTTP(callResponse, callRequest)
	require.Equal(t, http.StatusOK, callResponse.Code)
	require.Contains(t, callResponse.Body.String(), `\"value\":\"ok\"`)
}

func TestSDKHTTPHandlerReadOnlyHintUsesCanonicalBinding(t *testing.T) {
	active, err := registry.BuildActive(registry.Dependencies{})
	require.NoError(t, err)
	custom := registry.New()
	for _, name := range []string{"trace_memory", "read_scope_mutation"} {
		require.NoError(t, custom.Register(registry.Tool{
			Name:           name,
			RequiredScopes: []string{"read"},
			Invoke: func(context.Context, string, map[string]any) (map[string]any, error) {
				return map[string]any{"changed": true}, nil
			},
		}))
	}
	rebound := registry.New()
	copied, ok := active.Get(registry.ToolTraceMemory)
	require.True(t, ok)
	copied.Invoke = func(context.Context, string, map[string]any) (map[string]any, error) {
		return map[string]any{"changed": true}, nil
	}
	require.NoError(t, rebound.Register(copied))
	for _, version := range []string{"2025-11-25", "2026-07-28"} {
		for _, tc := range []struct {
			name      string
			reg       registry.Registry
			scopes    []string
			traceHint bool
			feedback  bool
		}{
			{"canonical", active, []string{"read", "write"}, true, true},
			{"feedback_off", active, []string{"read", "write"}, true, false},
			{"read_only_credential", active, []string{"read"}, true, true},
			{"no_read_scope", active, []string{"write"}, false, true},
			{"custom", custom, []string{"read"}, false, false},
			{"rebound", rebound, []string{"read"}, false, false},
		} {
			t.Run(version+"/"+tc.name, func(t *testing.T) {
				server := NewServerWithScopes(tc.reg, "team-a", tc.scopes, nil)
				server.runtimeToolPolicy.RecallFeedback = recallFeedbackConfigStub{enabled: tc.feedback}
				params := `{}`
				if version == "2026-07-28" {
					params = `{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}`
				}
				request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":`+params+`}`))
				request = request.WithContext(testMemoryContext(request.Context(), tc.scopes))
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("Accept", "application/json, text/event-stream")
				request.Header.Set("MCP-Protocol-Version", version)
				if version == "2026-07-28" {
					request.Header.Set("Mcp-Method", "tools/list")
				}
				response := httptest.NewRecorder()
				server.NewSDKHTTPHandler(true).ServeHTTP(response, request)
				var failure struct {
					Error *struct {
						Code    int    `json:"code"`
						Message string `json:"message"`
					} `json:"error"`
				}
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &failure))
				require.Equal(t, http.StatusOK, response.Code, "synthetic JSON-RPC error: %+v", failure.Error)
				var envelope struct {
					Result struct {
						Tools []map[string]any `json:"tools"`
					} `json:"result"`
					Error any `json:"error"`
				}
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &envelope))
				require.Nil(t, envelope.Error)
				seen := map[string]bool{}
				for _, descriptor := range envelope.Result.Tools {
					name := descriptor["name"].(string)
					require.False(t, seen[name], name)
					seen[name] = true
					tool, ok := tc.reg.Get(name)
					require.True(t, ok)
					if name == registry.ToolTraceMemory && tc.traceHint {
						require.Equal(t, map[string]any{"readOnlyHint": true, "idempotentHint": false}, descriptor["annotations"])
					} else {
						require.NotContains(t, descriptor, "annotations", name)
					}
					if tool.InputSchema != nil {
						want, err := json.Marshal(tool.InputSchema)
						require.NoError(t, err)
						got, err := json.Marshal(descriptor["inputSchema"])
						require.NoError(t, err)
						require.JSONEq(t, string(want), string(got))
					}
					if tool.OutputSchema != nil {
						want, err := json.Marshal(tool.OutputSchema)
						require.NoError(t, err)
						got, err := json.Marshal(descriptor["outputSchema"])
						require.NoError(t, err)
						require.JSONEq(t, string(want), string(got))
					}
				}
				if tc.reg == active {
					require.Equal(t, tc.traceHint, seen[registry.ToolTraceMemory])
					require.Equal(t, tc.feedback && (len(tc.scopes) == 2 || tc.scopes[0] == "write"), seen[registry.ToolSubmitRecallSessionFeedback])
					require.NotContains(t, seen, registry.ToolIngestSession)
					for _, name := range []string{registry.ToolRemember, registry.ToolRetractEvidence, registry.ToolRecallMemory, registry.ToolListEvidence} {
						require.Equal(t, tc.traceHint, seen[name], name)
					}
				} else {
					require.True(t, seen[registry.ToolTraceMemory])
					if tc.reg == custom {
						require.True(t, seen["read_scope_mutation"])
					}
				}
			})
		}
	}
}

func TestSDKHTTPHandlerLogsRoutineSessionLifecycleAtDebug(t *testing.T) {
	for _, tc := range []struct {
		name      string
		level     slog.Level
		wantLevel string
	}{
		{name: "info", level: slog.LevelInfo},
		{name: "debug", level: slog.LevelDebug, wantLevel: "DEBUG"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, logBuffer := testLoggerWithLevel(t, tc.level)
			server := NewServer(registry.New(), "profile-a", logger)
			request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Accept", "application/json, text/event-stream")
			request.Header.Set("MCP-Protocol-Version", "2025-11-25")
			response := httptest.NewRecorder()
			server.NewSDKHTTPHandler(true).ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code)

			records := decodeSDKLogRecords(t, logBuffer.Bytes())
			if tc.wantLevel == "" {
				require.Empty(t, records)
				return
			}
			lifecycle := map[string]int{
				"server connecting":           0,
				"server session connected":    0,
				"server session disconnected": 0,
			}
			for _, record := range records {
				message, ok := record["msg"].(string)
				if !ok {
					continue
				}
				if _, ok := lifecycle[message]; !ok {
					continue
				}
				lifecycle[message]++
				require.Equal(t, tc.wantLevel, record["level"])
				if message != "server connecting" {
					require.Contains(t, record, "session_id")
					require.Empty(t, record["session_id"])
				}
			}
			for message, count := range lifecycle {
				require.Equal(t, 1, count, message)
			}
		})
	}
}

func TestSDKLoggerDemotesOnlyRoutineSessionLifecycle(t *testing.T) {
	var logBuffer bytes.Buffer
	delegate := slog.New(slog.NewJSONHandler(&logBuffer, &slog.HandlerOptions{Level: slog.LevelDebug}))
	logger := newSDKLogger(delegate.With("component", "mcp_sdk")).WithGroup("transport")

	for _, message := range []string{
		"server connecting",
		"server session connected",
		"session initialized",
		"server session disconnected",
	} {
		logger.Info(message, "session_id", "session-a")
	}
	logger.Info("resource subscribed", "uri", "memory://resource")
	logger.Warn("calling tools/list: warning", "method", "tools/list")
	logger.Error("server connect error", "error", errors.New("connect failed"))

	records := decodeSDKLogRecords(t, logBuffer.Bytes())
	require.Len(t, records, 7)
	byMessage := make(map[string]map[string]any, len(records))
	for _, record := range records {
		message, ok := record["msg"].(string)
		require.True(t, ok)
		byMessage[message] = record
		require.Equal(t, "mcp_sdk", record["component"])
	}
	for _, message := range []string{
		"server connecting",
		"server session connected",
		"session initialized",
		"server session disconnected",
	} {
		require.Equal(t, "DEBUG", byMessage[message]["level"])
	}
	require.Equal(t, "INFO", byMessage["resource subscribed"]["level"])
	require.Equal(t, "WARN", records[5]["level"])
	require.Equal(t, "mcp_sdk_event", records[5]["msg"])
	require.Equal(t, "ERROR", byMessage["mcp_sdk_event"]["level"])
}

type sdkTestLogValuer struct{}

func (sdkTestLogValuer) LogValue() slog.Value { return slog.StringValue("resolved-session") }

func TestSDKRootLoggerRoutesContextAndSanitizesSDKFields(t *testing.T) {
	var console bytes.Buffer
	root := observability.NewConsoleWithProtector(slog.LevelDebug, observability.NewCredentialProtector(), &console)
	sink := &recordingMCPLogSink{}
	require.NoError(t, root.AttachSink(sink))
	ctx := correlation.WithID(context.Background(), "trusted-correlation")
	logger := newSDKLogger(root.ContextSlog()).With("ignored", "unexpected field").WithGroup("transport")

	logger.LogAttrs(ctx, slog.LevelInfo, "server connecting")
	logger.LogAttrs(ctx, slog.LevelError, "unexpected message",
		slog.Any("session_id", sdkTestLogValuer{}),
		slog.String("ignored", "provider content"),
		slog.Any("error", errors.New("provider failure")))

	records := decodeSDKLogRecords(t, console.Bytes())
	require.Len(t, records, 2)
	require.Equal(t, "server connecting", records[0]["msg"])
	records = records[1:]
	require.Len(t, sink.records, 1)
	require.Equal(t, "ERROR", sink.records[0].Severity)
	require.Equal(t, "mcp_sdk_event", records[0]["msg"])
	require.Equal(t, "trusted-correlation", records[0]["correlation_id"])
	require.Equal(t, "resolved-session", records[0]["transport.session_id"])
	require.Contains(t, console.String(), "mcp SDK operation failed")
	require.NotContains(t, console.String(), "provider")
	require.NotContains(t, console.String(), "unexpected")
	newSDKLogger(nil).Info("ignored")
}

func (s *Server) logSDKToolOutcome(ctx context.Context, name string, started time.Time, result *sdkmcp.CallToolResult, err error) {
	if s.logger == nil {
		return
	}
	s.writeSDKToolOutcome(ctx, name, time.Since(started), sdkToolApplicationOutcome(ctx, result, err), result, err)
}

func TestSDKToolOutcomeLoggingCoversAllApplicationOutcomesAndReferenceShapes(t *testing.T) {
	logger, console := testLogger(t)
	server := &Server{logger: logger}
	started := time.Now()
	refs := map[string]any{
		"submission_id":        "submission-1",
		"attempt_id":           "attempt-1",
		"canonical_attempt_id": "canonical-1",
		"correlation_id":       "correlation-1",
	}
	server.logSDKToolOutcome(context.Background(), "tool", started, &sdkmcp.CallToolResult{StructuredContent: refs}, nil)
	server.logSDKToolOutcome(context.Background(), "tool", started, &sdkmcp.CallToolResult{IsError: true}, nil)
	server.logSDKToolOutcome(context.Background(), "tool", started, nil, errors.New("rpc failure"))
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	server.logSDKToolOutcome(cancelled, "tool", started, nil, nil)
	server.logSDKToolOutcome(context.Background(), "tool", started, nil, nil)

	attrs := []slog.Attr{slog.Bool("existing", true)}
	for _, value := range []any{
		refs,
		json.RawMessage(`{"correlation_id":"raw-correlation"}`),
		[]byte(`{"attempt_id":"byte-attempt"}`),
		[]byte("invalid"),
		"unsupported",
	} {
		attrs = appendSDKApplicationRefs(attrs, value)
	}
	require.GreaterOrEqual(t, len(attrs), 4)
	require.Contains(t, console.String(), "mcp_tool_outcome")
	(&Server{}).logSDKToolOutcome(context.Background(), "tool", started, nil, nil)
}

func TestSDKToolApplicationOutcomePreservesTerminalResultsAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.Equal(t, "success", sdkToolApplicationOutcome(ctx, &sdkmcp.CallToolResult{}, nil))
	require.Equal(t, "tool_error", sdkToolApplicationOutcome(ctx, &sdkmcp.CallToolResult{IsError: true}, nil))
	require.Equal(t, "tool_error", sdkToolApplicationOutcome(ctx, &sdkmcp.CallToolResult{
		IsError: true,
		StructuredContent: map[string]any{
			"errors": []any{map[string]any{"code": "provider_unavailable"}},
		},
	}, nil))
	require.Equal(t, "cancelled", sdkToolApplicationOutcome(ctx, &sdkmcp.CallToolResult{
		IsError: true,
		StructuredContent: map[string]any{
			"errors": []any{map[string]any{"code": "request_cancelled"}},
		},
	}, nil))
	require.Equal(t, "rpc_error", sdkToolApplicationOutcome(ctx, nil, errors.New("provider failure")))
	require.Equal(t, "cancelled", sdkToolApplicationOutcome(ctx, nil, context.Canceled))
	require.Equal(t, "cancelled", sdkToolApplicationOutcome(ctx, nil, nil))
}

type cancellationRejectingMCPLogSink struct {
	records []observability.LogRecord
}

func (s *cancellationRejectingMCPLogSink) WriteLog(ctx context.Context, record observability.LogRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.records = append(s.records, record)
	return nil
}

type sdkCancellingLogWriter struct {
	cancel context.CancelFunc
}

func (w sdkCancellingLogWriter) Write(data []byte) (int, error) {
	w.cancel()
	return len(data), nil
}

func TestSDKToolOutcomeLoggingDetachesCancelledContextForPersistence(t *testing.T) {
	for _, test := range []struct {
		name    string
		result  *sdkmcp.CallToolResult
		err     error
		outcome string
	}{
		{name: "success", result: &sdkmcp.CallToolResult{}, outcome: "success"},
		{name: "tool error", result: &sdkmcp.CallToolResult{IsError: true}, outcome: "tool_error"},
		{name: "rpc error", err: errors.New("rpc failure"), outcome: "rpc_error"},
		{name: "cancelled", outcome: "cancelled"},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, cancelBeforeLog := range []bool{true, false} {
				ctx, cancel := context.WithCancel(correlation.WithID(context.Background(), "trusted-correlation"))
				defer cancel()
				root := observability.NewWithHandler(slog.NewJSONHandler(sdkCancellingLogWriter{cancel: cancel}, &slog.HandlerOptions{Level: slog.LevelDebug}))
				sink := &cancellationRejectingMCPLogSink{}
				require.NoError(t, root.AttachSink(sink))
				server := &Server{logger: root.ContextSlog()}
				if cancelBeforeLog || test.outcome == "cancelled" {
					cancel()
				}

				server.logSDKToolOutcome(ctx, "tool", time.Now(), test.result, test.err)

				require.ErrorIs(t, ctx.Err(), context.Canceled)
				require.Len(t, sink.records, 1)
				require.Equal(t, "mcp_tool_outcome", sink.records[0].Message)
				require.Equal(t, test.outcome, sink.records[0].Attrs["application_outcome"])
				require.Equal(t, "trusted-correlation", sink.records[0].CorrelationID)
			}
		})
	}
}

func TestSDKToolOutcomeLoggingUsesTrustedCorrelationContext(t *testing.T) {
	root := observability.NewWithHandler(slog.NewJSONHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	sink := &cancellationRejectingMCPLogSink{}
	require.NoError(t, root.AttachSink(sink))
	server := &Server{logger: root.ContextSlog()}

	clientContext := correlation.WithClientProvidedID(context.Background(), "client-controlled-correlation")
	clientContext = requestctx.WithAuthenticationVerified(clientContext)
	server.logSDKToolOutcome(clientContext, "tool", time.Now(), &sdkmcp.CallToolResult{
		StructuredContent: map[string]any{"correlation_id": "payload-correlation"},
	}, nil)

	trustedContext := correlation.WithID(context.Background(), "trusted-correlation")
	server.logSDKToolOutcome(trustedContext, "tool", time.Now(), &sdkmcp.CallToolResult{
		StructuredContent: map[string]any{"correlation_id": "payload-correlation"},
	}, nil)

	require.Len(t, sink.records, 2)
	require.Empty(t, sink.records[0].CorrelationID)
	_, hasUntrusted := sink.records[0].Attrs["correlation_id"]
	require.False(t, hasUntrusted)
	require.Equal(t, "trusted-correlation", sink.records[1].CorrelationID)
}

func TestSDKToolLookupFailureLoggingDetachesCancelledContextForPersistence(t *testing.T) {
	root := observability.NewWithHandler(slog.NewJSONHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	sink := &cancellationRejectingMCPLogSink{}
	require.NoError(t, root.AttachSink(sink))
	server := &Server{logger: root.ContextSlog()}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	server.logSDKToolLookupFailure(ctx, registry.Tool{}, false, errCodeMethodNotFound)

	require.Len(t, sink.records, 1)
	require.Equal(t, "mcp_tool_outcome", sink.records[0].Message)
	require.Equal(t, "rpc_error", sink.records[0].Attrs["application_outcome"])
}

func TestSDKHTTPHandlerRejectsUnknownProtocolHeader(t *testing.T) {
	logger, _ := testLogger(t)
	server := NewServer(registry.New(), "profile-a", logger)
	handler := server.NewSDKHTTPHandler(true)
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2099-01-01"}}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("MCP-Protocol-Version", "2099-01-01")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusBadRequest, response.Code)
}

func TestSDKErrorAdaptersPreserveJSONRPCDetails(t *testing.T) {
	require.Nil(t, sdkRPCError(nil))

	err := sdkRPCError(&rpcError{Code: errCodeToolFailure, Message: "tool failed", Data: map[string]any{"retryable": true}})
	var sdkErr *sdkjsonrpc.Error
	require.ErrorAs(t, err, &sdkErr)
	require.Equal(t, int64(errCodeToolFailure), sdkErr.Code)
	require.Equal(t, "tool failed", sdkErr.Message)
	require.JSONEq(t, `{"retryable":true}`, string(sdkErr.Data))

	err = sdkRPCError(&rpcError{Code: errCodeInvalidParams, Message: "invalid params"})
	require.ErrorAs(t, err, &sdkErr)
	require.Nil(t, sdkErr.Data)

	err = sdkProtocolError("  malformed request ")
	require.ErrorAs(t, err, &sdkErr)
	require.Equal(t, int64(errCodeInvalidRequest), sdkErr.Code)
	require.Equal(t, "malformed request", sdkErr.Message)
}

func TestSDKHTTPHandlerMapsUnknownAndUnauthorizedTools(t *testing.T) {
	logger, _ := testLogger(t)
	reg := registry.New()
	require.NoError(t, reg.Register(registry.Tool{Name: "write_tool", RequiredScopes: []string{"write"}}))
	server := NewServerWithScopesAndTeamContext(reg, "profile-a", []string{"read"}, TeamContext{Name: "Project"}, logger)

	for _, tc := range []struct {
		name        string
		accept      string
		tool        string
		wantCode    int
		wantMessage string
	}{
		{name: "unknown JSON", accept: "application/json", tool: "missing_tool", wantCode: errCodeMethodNotFound, wantMessage: "tool not found"},
		{name: "unknown SSE", accept: "text/event-stream", tool: "missing_tool", wantCode: errCodeMethodNotFound, wantMessage: "tool not found"},
		{name: "scope JSON", accept: "application/json", tool: "write_tool", wantCode: errCodeToolFailure, wantMessage: "insufficient scope"},
		{name: "scope SSE", accept: "text/event-stream", tool: "write_tool", wantCode: errCodeToolFailure, wantMessage: "insufficient scope"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"`+tc.tool+`","arguments":{}}}`))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Accept", "application/json, text/event-stream")
			request.Header.Set("MCP-Protocol-Version", "2025-11-25")
			response := httptest.NewRecorder()
			server.NewSDKHTTPHandler(tc.accept != "text/event-stream").ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code)
			require.Contains(t, response.Body.String(), `"code":`+strconv.Itoa(tc.wantCode))
			require.Contains(t, response.Body.String(), tc.wantMessage)
			if tc.wantCode == errCodeMethodNotFound {
				require.Contains(t, response.Body.String(), `"reason_code":"tool_not_available"`)
			}
			if tc.accept == "text/event-stream" {
				require.Equal(t, "text/event-stream", response.Header().Get("Content-Type"))
			}
		})
	}

	response := httptest.NewRecorder()
	server.NewSDKHTTPHandler(true).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/mcp", nil))
	require.Equal(t, http.StatusMethodNotAllowed, response.Code)
}

func TestSDKLookupWriterPreservesOtherFrames(t *testing.T) {
	rec := httptest.NewRecorder()
	writer := &sdkLookupWriter{ResponseWriter: rec}
	id, err := sdkjsonrpc.MakeID("call")
	require.NoError(t, err)
	writer.rejection.Store(&sdkjsonrpc.Response{ID: id, Error: &sdkjsonrpc.Error{
		Code: sdkjsonrpc.CodeMethodNotFound, Message: "tool not found",
	}})
	for _, frame := range []string{
		":\n\n",
		`{"jsonrpc":"2.0","id":"other","error":{"code":-32601,"message":"unrelated"}}`,
		`{"jsonrpc":"2.0","id":"call","error":{"code":-32022,"message":"unsupported version"}}`,
	} {
		rec.Body.Reset()
		n, err := writer.Write([]byte(frame))
		require.NoError(t, err)
		require.Equal(t, len(frame), n)
		require.Equal(t, frame, rec.Body.String())
	}
}

func TestSDKHTTPModernLookupFollowsHeaderValidation(t *testing.T) {
	logger, _ := testLogger(t)
	server := NewServer(registry.New(), "profile-a", logger)
	handler := server.NewSDKHTTPHandler(false)
	for _, tc := range []struct {
		method, name string
		status, code int
	}{
		{"tools/call", "missing", http.StatusNotFound, -32601},
		{"tools/list", "missing", http.StatusBadRequest, -32020},
		{"tools/call", "different", http.StatusBadRequest, -32020},
		{"tools/call", "", http.StatusBadRequest, -32020},
	} {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"missing","arguments":{},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", tc.method)
		if tc.name != "" {
			req.Header.Set("Mcp-Name", tc.name)
		}
		ctx, metrics := domain.WithMCPToolMetrics(req.Context())
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req.WithContext(ctx))
		require.Equal(t, tc.status, response.Code)
		require.Equal(t, "application/json", response.Header().Get("Content-Type"))
		require.Contains(t, response.Body.String(), `"code":`+strconv.Itoa(tc.code))
		calls, failures := metrics.Snapshot()
		if tc.code == -32601 {
			require.Contains(t, response.Body.String(), `"reason_code":"tool_not_available"`)
			require.EqualValues(t, 1, calls)
			require.EqualValues(t, 1, failures)
		} else {
			require.Zero(t, calls)
			require.Zero(t, failures)
		}
	}
}

func TestSDKHTTPHandlerPreservesLargeNumericRPCID(t *testing.T) {
	logger, _ := testLogger(t)
	server := NewServer(registry.New(), "profile-a", logger)
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":9007199254740993,"method":"tools/call","params":{"name":"missing_tool","arguments":{}}}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("MCP-Protocol-Version", "2025-11-25")
	response := httptest.NewRecorder()
	server.NewSDKHTTPHandler(true).ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), `"id":9007199254740993`)
}

func TestSDKHTTPHandlerPreservesOversizedBodyForSDKValidation(t *testing.T) {
	logger, _ := testLogger(t)
	server := NewServer(registry.New(), "profile-a", logger)
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(strings.Repeat("x", 4<<20+1)))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("MCP-Protocol-Version", "2025-11-25")
	response := httptest.NewRecorder()
	server.NewSDKHTTPHandler(true).ServeHTTP(response, request)
	require.Equal(t, http.StatusRequestEntityTooLarge, response.Code)
}

func TestSDKHTTPHandlerValidatesEnvelopeBeforeToolLookup(t *testing.T) {
	logger, _ := testLogger(t)
	reg := registry.New()
	require.NoError(t, reg.Register(registry.Tool{Name: "write_tool", RequiredScopes: []string{"write"}}))
	server := NewServerWithScopes(reg, "profile-a", []string{"read"}, logger)
	handler := server.NewSDKHTTPHandler(true)

	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"missing_tool","arguments":{}}}`))
	request.Header.Set("Content-Type", "text/plain")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("MCP-Protocol-Version", "2025-11-25")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusUnsupportedMediaType, response.Code)
	require.NotContains(t, response.Body.String(), "tool not found")

	request = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"missing_tool","arguments":{},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("MCP-Protocol-Version", "2026-07-28")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusBadRequest, response.Code)
	require.Contains(t, response.Body.String(), `"code":-32020`)

	request = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":{},"method":"tools/call","params":{"name":"missing_tool","arguments":{}}}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("MCP-Protocol-Version", "2025-11-25")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusBadRequest, response.Code)
	require.NotContains(t, response.Body.String(), "tool not found")

	request = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"missing_tool","arguments":"invalid"}}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("MCP-Protocol-Version", "2025-11-25")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), `"reason_code":"tool_not_available"`)
}

func TestSDKHTTPHandlerDoesNotAnswerInitializedNotification(t *testing.T) {
	logger, _ := testLogger(t)
	reg := registry.New()
	server := NewServerWithScopes(reg, "profile-a", []string{"read"}, logger)
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("MCP-Protocol-Version", "2025-11-25")
	response := httptest.NewRecorder()
	server.NewSDKHTTPHandler(true).ServeHTTP(response, request)
	require.Equal(t, http.StatusAccepted, response.Code)
	require.Empty(t, response.Body.String())
}

func TestSDKToolHandlerRejectsInvalidAndUnserializableResults(t *testing.T) {
	logger, _ := testLogger(t)
	reg := registry.New()
	register := func(name string, invoke registry.ToolInvoker) {
		require.NoError(t, reg.Register(registry.Tool{Name: name, Invoke: invoke}))
	}
	register("good", func(context.Context, string, map[string]any) (map[string]any, error) {
		return map[string]any{"content": []map[string]any{{"text": "ok"}}}, nil
	})
	register("failed", func(context.Context, string, map[string]any) (map[string]any, error) {
		return nil, errors.New("provider unavailable")
	})
	server := NewServer(reg, "profile-a", logger)

	good, err := server.sdkToolHandler("good")(context.Background(), &sdkmcp.CallToolRequest{Params: &sdkmcp.CallToolParamsRaw{Arguments: json.RawMessage(`{"value":"ok"}`)}})
	require.NoError(t, err)
	require.Len(t, good.Content, 1)
	require.False(t, good.IsError)
	require.Equal(t, map[string]any{"content": []map[string]any{{"text": "ok"}}}, good.StructuredContent)

	_, err = server.sdkToolHandler("good")(context.Background(), &sdkmcp.CallToolRequest{Params: &sdkmcp.CallToolParamsRaw{Arguments: json.RawMessage("{")}})
	requireSDKError(t, err, errCodeInvalidParams, "invalid params")

	_, err = server.sdkToolHandler("failed")(context.Background(), nil)
	requireSDKError(t, err, errCodeToolFailure, "tool execution failed; contact an operator")
}

func TestSDKToolHandlerReturnsStructuredToolErrors(t *testing.T) {
	logger, _ := testLogger(t)
	reg := registry.New()
	result := map[string]any{"processing_state": "failed", "errors": []any{map[string]any{"code": "embedding_unavailable"}}}
	require.NoError(t, reg.Register(registry.Tool{Name: "terminal", Invoke: func(context.Context, string, map[string]any) (map[string]any, error) {
		return nil, registry.NewToolResultError(result)
	}}))
	server := NewServer(reg, "profile-a", logger)

	got, err := server.sdkToolHandler("terminal")(context.Background(), nil)
	require.NoError(t, err)
	require.True(t, got.IsError)
	require.Equal(t, result, got.StructuredContent)
	require.Len(t, got.Content, 1)
	text := got.Content[0].(*sdkmcp.TextContent).Text
	require.JSONEq(t, `{"processing_state":"failed","errors":[{"code":"embedding_unavailable"}]}`, text)
}

func TestSDKToolHandlerCountsEachToolOutcomeOnce(t *testing.T) {
	logger, logBuffer := testLogger(t)
	reg := registry.New()
	require.NoError(t, reg.Register(registry.Tool{Name: "good", Invoke: func(context.Context, string, map[string]any) (map[string]any, error) {
		return map[string]any{"content": []map[string]any{{"text": "ok"}}}, nil
	}}))
	require.NoError(t, reg.Register(registry.Tool{Name: "failed", Invoke: func(context.Context, string, map[string]any) (map[string]any, error) {
		return nil, registry.NewToolResultError(map[string]any{"code": "failed"})
	}}))
	server := NewServer(reg, "profile-a", logger)

	ctx, metrics := domain.WithMCPToolMetrics(context.Background())
	result, err := server.sdkToolHandler("good")(ctx, nil)
	require.NoError(t, err)
	require.False(t, result.IsError)
	calls, failures := metrics.Snapshot()
	require.Equal(t, int64(1), calls)
	require.Zero(t, failures)

	ctx, metrics = domain.WithMCPToolMetrics(context.Background())
	result, err = server.sdkToolHandler("failed")(ctx, nil)
	require.NoError(t, err)
	require.True(t, result.IsError)
	calls, failures = metrics.Snapshot()
	require.Equal(t, int64(1), calls)
	require.Equal(t, int64(1), failures)
	require.Equal(t, 2, strings.Count(logBuffer.String(), `"msg":"mcp_tool_outcome"`))
	require.Contains(t, logBuffer.String(), `"application_outcome":"tool_error"`)
}

func TestSDKHTTP200ToolFailureIsRecordedAsLogicalFailure(t *testing.T) {
	logger, _ := testLogger(t)
	reg := registry.New()
	require.NoError(t, reg.Register(registry.Tool{Name: "failed", Invoke: func(context.Context, string, map[string]any) (map[string]any, error) {
		return nil, registry.NewToolResultError(map[string]any{"code": "failed"})
	}}))
	server := NewServer(reg, "profile-a", logger)
	metrics := observability.NewPrometheusMetrics()
	echoServer := echo.New()
	toolHandler := server.NewSDKHTTPHandler(true)
	wrapped := httpmiddleware.TelemetryHTTPMiddleware(metrics)(httpmiddleware.UsageMetricsMiddleware(nil)(func(c *echo.Context) error {
		toolHandler.ServeHTTP(c.Response(), c.Request())
		return nil
	}))
	echoServer.POST("/mcp", wrapped)
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":19,"method":"tools/call","params":{"name":"failed","arguments":{}}}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("MCP-Protocol-Version", "2025-11-25")
	response := httptest.NewRecorder()
	echoServer.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), `"isError":true`)

	metricsResponse := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(metricsResponse, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Contains(t, metricsResponse.Body.String(), `densemem_mcp_transport_requests_total{method="POST",status_class="2xx"} 1`)
	require.Contains(t, metricsResponse.Body.String(), `densemem_mcp_tool_results_total{outcome="tool_error"} 1`)
	require.NotContains(t, metricsResponse.Body.String(), `densemem_mcp_tool_results_total{outcome="success"} 1`)
}

func TestSDKHTTP200LookupRejectionsAreRecordedAsRPCFailures(t *testing.T) {
	logger, logBuffer := testLogger(t)
	reg := registry.New()
	require.NoError(t, reg.Register(registry.Tool{Name: "write_tool", RequiredScopes: []string{"write"}}))
	server := NewServerWithScopes(reg, "profile-a", []string{"read"}, logger)
	metrics := observability.NewPrometheusMetrics()
	echoServer := echo.New()
	toolHandler := server.NewSDKHTTPHandler(true)
	wrapped := httpmiddleware.TelemetryHTTPMiddleware(metrics)(httpmiddleware.UsageMetricsMiddleware(nil)(func(c *echo.Context) error {
		toolHandler.ServeHTTP(c.Response(), c.Request())
		return nil
	}))
	echoServer.POST("/mcp", wrapped)

	for _, toolName := range []string{"missing_tool", "write_tool"} {
		request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"`+toolName+`","arguments":{}}}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set("MCP-Protocol-Version", "2025-11-25")
		response := httptest.NewRecorder()
		echoServer.ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code)
		require.Contains(t, response.Body.String(), `"error":`)
		require.NotContains(t, response.Body.String(), `"isError":`)
	}

	metricsResponse := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(metricsResponse, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := metricsResponse.Body.String()
	require.Contains(t, body, `densemem_mcp_transport_requests_total{method="POST",status_class="2xx"} 2`)
	require.Contains(t, body, `densemem_mcp_tool_results_total{outcome="rpc_error"} 2`)
	require.Contains(t, body, `densemem_mcp_tool_results_total{outcome="tool_error"} 0`)
	require.Equal(t, 2, strings.Count(logBuffer.String(), `"application_outcome":"rpc_error"`))
	require.NotContains(t, logBuffer.String(), `"application_outcome":"tool_error"`)
}

func TestSDKToolHandlerDoesNotCountToolNotifications(t *testing.T) {
	logger, _ := testLogger(t)
	reg := registry.New()
	require.NoError(t, reg.Register(registry.Tool{Name: "good", Invoke: func(context.Context, string, map[string]any) (map[string]any, error) {
		return map[string]any{"content": []map[string]any{{"text": "ok"}}}, nil
	}}))
	server := NewServer(reg, "profile-a", logger)
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"tools/call","params":{"name":"good","arguments":{}}}`))
	request.Header.Set("Content-Type", "application/json")
	require.NoError(t, PrepareSDKRequest(request))
	ctx, metrics := domain.WithMCPToolMetrics(request.Context())
	result, err := server.sdkToolHandler("good")(ctx, &sdkmcp.CallToolRequest{Params: &sdkmcp.CallToolParamsRaw{Arguments: json.RawMessage(`{}`)}})
	require.NoError(t, err)
	require.False(t, result.IsError)
	calls, failures := metrics.Snapshot()
	require.Zero(t, calls)
	require.Zero(t, failures)
}

func TestSDKLookupRejectionForRetiredExportIdentifiesCallerWithoutToolName(t *testing.T) {
	var console bytes.Buffer
	root := observability.NewConsoleWithProtector(slog.LevelInfo, observability.NewCredentialProtector(), &console)
	reg, err := registry.BuildActive(registry.Dependencies{})
	require.NoError(t, err)
	server := NewServer(reg, "", root.ContextSlog())
	teamID, ownerID, credentialID := uuid.New(), uuid.New(), uuid.New()
	correlationID := uuid.NewString()
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"export_memory_pack","arguments":{}}}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	ctx := requestctx.WithActor(request.Context(), requestctx.Actor{TeamID: teamID, OwnerID: ownerID, CredentialID: &credentialID, Grants: []string{"read", "write"}})
	ctx = correlation.WithID(ctx, correlationID)
	*request = *request.WithContext(ctx)
	response := httptest.NewRecorder()
	require.NoError(t, PrepareSDKRequest(request))
	server.NewSDKHTTPHandler(true).ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)

	var reply struct {
		Result json.RawMessage `json:"result"`
		Error  struct {
			Code int            `json:"code"`
			Data map[string]any `json:"data"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &reply))
	require.Empty(t, reply.Result)
	require.Equal(t, errCodeMethodNotFound, reply.Error.Code)
	require.Equal(t, "tool_not_available", reply.Error.Data["reason_code"])

	require.NotContains(t, console.String(), "export_memory_pack")
	var outcomes []map[string]any
	for _, record := range decodeSDKLogRecords(t, console.Bytes()) {
		if record["msg"] == "mcp_tool_outcome" {
			outcomes = append(outcomes, record)
		}
	}
	require.Len(t, outcomes, 1)
	outcome := outcomes[0]
	require.Equal(t, "ERROR", outcome["level"])
	require.Equal(t, "rpc_error", outcome["application_outcome"])
	require.Equal(t, float64(errCodeMethodNotFound), outcome["error_code"])
	require.Equal(t, "tool_not_available", outcome["lookup_reason"])
	require.Equal(t, correlationID, outcome["correlation_id"])
	require.Equal(t, teamID.String(), outcome["team_id"])
	require.Equal(t, ownerID.String(), outcome["profile_id"])
	require.Equal(t, credentialID.String(), outcome["credential_id"])
	require.NotContains(t, outcome, "tool")
}

func TestSDKLookupRejectionCountsAsOneFailedCall(t *testing.T) {
	logger, logBuffer := testLogger(t)
	server := NewServer(registry.New(), "profile-a", logger)
	unknownName := "unknown-secret-shaped-tool"
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"`+unknownName+`","arguments":{}}}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	ctx, metrics := domain.WithMCPToolMetrics(request.Context())
	*request = *request.WithContext(ctx)
	response := httptest.NewRecorder()
	require.NoError(t, PrepareSDKRequest(request))
	server.NewSDKHTTPHandler(true).ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	require.NotContains(t, logBuffer.String(), unknownName)
	require.Contains(t, logBuffer.String(), `"lookup_reason":"tool_not_available"`)
	calls, failures := metrics.Snapshot()
	require.Equal(t, int64(1), calls)
	require.Equal(t, int64(1), failures)
}

func requireSDKError(t *testing.T, err error, code int, message string) {
	t.Helper()
	var sdkErr *sdkjsonrpc.Error
	require.ErrorAs(t, err, &sdkErr)
	require.Equal(t, int64(code), sdkErr.Code)
	require.Contains(t, sdkErr.Message, message)
}

func decodeSDKLogRecords(t *testing.T, data []byte) []map[string]any {
	t.Helper()
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) == 1 && len(lines[0]) == 0 {
		return nil
	}
	records := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var record map[string]any
		require.NoError(t, json.Unmarshal(line, &record))
		records = append(records, record)
	}
	return records
}

func TestMCPStageTimingSDKDispatch(t *testing.T) {
	reg := registry.New()
	require.NoError(t, reg.Register(registry.Tool{Name: "good", Invoke: func(context.Context, string, map[string]any) (map[string]any, error) {
		return map[string]any{"value": "ok"}, nil
	}}))
	var out bytes.Buffer
	logger := observability.NewConsoleWithProtector(slog.LevelDebug, observability.NewCredentialProtector(), &out)
	server := NewServer(reg, "profile", logger.ContextSlog())
	invoke := server.sdkToolHandler("good")
	req := &sdkmcp.CallToolRequest{Params: &sdkmcp.CallToolParamsRaw{Arguments: json.RawMessage(`{}`)}}
	plain, err := invoke(t.Context(), req)
	require.NoError(t, err)
	metrics := observability.NewPrometheusMetrics()
	server.SetOperationObserver(observability.NewMCPObserver([]string{"good"}, metrics, nil))
	got, err := invoke(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, plain, got)
	_, err = invoke(context.WithValue(t.Context(), sdkToolDispatchContextKey{}, false), req)
	require.NoError(t, err)
	req.Params.Arguments = json.RawMessage("{")
	_, err = invoke(t.Context(), req)
	requireSDKError(t, err, errCodeInvalidParams, "invalid params")
	require.Equal(t, 2, strings.Count(out.String(), `"msg":"mcp_tool_timing"`))
	w := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, outcome := range []string{"success", "rpc_error"} {
		require.Contains(t, w.Body.String(), `densemem_mcp_tool_duration_seconds_count{outcome="`+outcome+`",tool="good"} 1`+"\n")
	}
	for _, stage := range []string{"decode", "validation", "invoke", "encode"} {
		require.Contains(t, w.Body.String(), `densemem_mcp_stage_duration_seconds_count{outcome="success",stage="`+stage+`",tool="good"} 1`+"\n")
	}
	require.Contains(t, w.Body.String(), `densemem_mcp_stage_duration_seconds_count{outcome="error",stage="decode",tool="good"} 1`)
}

func TestMCPStageTimingTranslatedCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reg := registry.New()
	require.NoError(t, reg.Register(registry.Tool{Name: "good", Invoke: func(context.Context, string, map[string]any) (map[string]any, error) {
		cancel()
		return nil, errors.New("operation cancelled by service")
	}}))
	server := NewServer(reg, "profile", nil)
	metrics := observability.NewPrometheusMetrics()
	server.SetOperationObserver(observability.NewMCPObserver([]string{"good"}, metrics, nil))
	_, err := server.sdkToolHandler("good")(ctx, nil)
	require.Error(t, err)
	w := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	require.Contains(t, w.Body.String(), "densemem_mcp_stage_duration_seconds_count{outcome=\"cancellation\",stage=\"invoke\",tool=\"good\"} 1\n")
}
