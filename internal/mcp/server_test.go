package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/markhuangai/dense-mem/internal/tools/registry"
	"github.com/stretchr/testify/require"
)

type recallFeedbackConfigStub struct {
	enabled bool
	calls   *int
}

func (s recallFeedbackConfigStub) RecallFeedbackRuntimeConfig(context.Context) (domain.RecallFeedbackRuntimeConfig, error) {
	if s.calls != nil {
		(*s.calls)++
	}
	return domain.RecallFeedbackRuntimeConfig{Enabled: s.enabled}, nil
}

// testLogger returns a LogProvider that writes to a bytes.Buffer.
func testLogger(t *testing.T) (*slog.Logger, *bytes.Buffer) {
	return testLoggerWithLevel(t, slog.LevelDebug)
}

func testLoggerWithLevel(t *testing.T, level slog.Level) (*slog.Logger, *bytes.Buffer) {
	t.Helper()
	buf := &bytes.Buffer{}
	h := slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: level})
	return observability.NewWithHandler(h).ContextSlog(), buf
}

// runRPC feeds one frozen protocol fixture through the official SDK transport.
func runRPC(t *testing.T, s *Server, request string) string {
	t.Helper()
	return runRPCResponse(t, s, request).Body.String()
}

func testMemoryContext(ctx context.Context, grants []string) context.Context {
	actor, _ := requestctx.ActorFromContext(ctx)
	if grants == nil {
		grants = []string{"read", "write"}
	}
	actor.Grants = grants
	actor.AllowedSpaces = []domain.MemorySpaceAccess{
		{ID: uuid.New(), Kind: domain.MemorySpacePrivate, Generation: 1},
		{ID: uuid.New(), Kind: domain.MemorySpaceTeamShared, Generation: 1},
	}
	return requestctx.WithActor(ctx, actor)
}

func runRPCResponse(t *testing.T, s *Server, request string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(request))
	req = req.WithContext(testMemoryContext(req.Context(), s.scopes))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", ProtocolVersion)
	recorder := httptest.NewRecorder()
	s.NewSDKHTTPHandler(true).ServeHTTP(recorder, req)
	return recorder
}

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

func TestMCP_Initialize(t *testing.T) {
	logger, _ := testLogger(t)
	reg := registry.New()
	s := NewServer(reg, "pA", logger)

	out := runRPC(t, s, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`)
	var resp rpcResp
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &resp); err != nil {
		t.Fatalf("unmarshal: %v — out=%q", err, out)
	}
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	var result map[string]any
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("result unmarshal: %v", err)
	}
	if result["protocolVersion"] != ProtocolVersion {
		t.Errorf("protocolVersion = %v; want %v", result["protocolVersion"], ProtocolVersion)
	}
	caps, ok := result["capabilities"].(map[string]any)
	if !ok || caps["tools"] == nil {
		t.Errorf("capabilities.tools missing: %v", result["capabilities"])
	}
	if _, advertised := caps["prompts"]; advertised {
		t.Errorf("capabilities.prompts advertised after the prompt catalog was retired: %v", result["capabilities"])
	}
	info, _ := result["serverInfo"].(map[string]any)
	if info["name"] != ServerName {
		t.Errorf("serverInfo.name = %v; want %v", info["name"], ServerName)
	}
	if _, ok := result["instructions"]; ok {
		t.Errorf("legacy initialize unexpectedly included team instructions: %v", result["instructions"])
	}
}

func TestMCP_PromptSurfaceIsRetired(t *testing.T) {
	logger, _ := testLogger(t)
	s := NewServer(registry.New(), "pA", logger)

	listOut := runRPC(t, s, `{"jsonrpc":"2.0","id":1,"method":"prompts/list","params":{}}`)
	var listResp rpcResp
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(listOut)), &listResp))
	require.Nil(t, listResp.Error)
	var listPayload struct {
		Prompts []json.RawMessage `json:"prompts"`
	}
	require.NoError(t, json.Unmarshal(listResp.Result, &listPayload))
	require.Empty(t, listPayload.Prompts)

	getOut := runRPC(t, s, `{"jsonrpc":"2.0","id":2,"method":"prompts/get","params":{"name":"export_memory_as_agent_skill","arguments":{"topic":"review workflows"}}}`)
	var getResp rpcResp
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(getOut)), &getResp))
	require.NotNil(t, getResp.Error)
	require.Equal(t, errCodeInvalidParams, getResp.Error.Code)
	require.Empty(t, getResp.Result)
}

func TestMCP_InitializeIncludesTeamContext(t *testing.T) {
	logger, _ := testLogger(t)
	reg := registry.New()
	s := NewServerWithScopesAndTeamContext(reg, "pA", nil, TeamContext{
		Name:        "Dense-Mem Project",
		Description: "Project memory only",
	}, logger)

	out := runRPC(t, s, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`)
	var resp rpcResp
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &resp); err != nil {
		t.Fatalf("unmarshal: %v — out=%q", err, out)
	}
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	var result map[string]any
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("result unmarshal: %v", err)
	}

	info, _ := result["serverInfo"].(map[string]any)
	if info["name"] != "dense-mem-dense-mem-project" {
		t.Errorf("serverInfo.name = %v; want dense-mem-dense-mem-project", info["name"])
	}
	if info["title"] != "Dense-Mem Project" {
		t.Errorf("serverInfo.title = %v", info["title"])
	}
	description, _ := info["description"].(string)
	if !strings.Contains(description, "Project memory only") {
		t.Errorf("serverInfo.description missing team description: %q", description)
	}
	instructions, _ := result["instructions"].(string)
	for _, want := range []string{"Dense-Mem Project", "personal memory MCP", "ask before writing"} {
		if !strings.Contains(instructions, want) {
			t.Errorf("instructions missing %q: %q", want, instructions)
		}
	}
}

func registerContractTool(t *testing.T, reg registry.Registry, name string, invoke registry.ToolInvoker) {
	t.Helper()
	tool := contractToolByName(t, name)
	tool.Invoke = invoke
	require.NoError(t, reg.Register(tool))
}

func TestMCP_ToolsListMirrorsRegistry(t *testing.T) {
	reg := registry.New()
	for _, name := range []string{registry.ToolRemember, registry.ToolRecallMemory} {
		registerContractTool(t, reg, name, nil)
	}
	resp := conformanceRPC(t, NewServer(reg, "pA", nil), `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	require.Nil(t, resp.Error)
	var payload struct {
		Tools []map[string]any `json:"tools"`
	}
	require.NoError(t, json.Unmarshal(resp.Result, &payload))
	require.Len(t, payload.Tools, 2)
	for i, want := range []string{registry.ToolRecallMemory, registry.ToolRemember} {
		require.Equal(t, want, payload.Tools[i]["name"])
		require.Contains(t, payload.Tools[i], "inputSchema")
	}
}

const feedbackCall = `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"submit_recall_session_feedback","arguments":{"recalls":[{"recall_event_id":"event","used":true,"answer_supported":true,"quality":"high"}]}}}`

func TestMCP_ToolsCallMapsDisabledInvokeToNotFound(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		reg := registry.New()
		calls := 0
		registerContractTool(t, reg, registry.ToolSubmitRecallSessionFeedback, func(context.Context, string, map[string]any) (map[string]any, error) {
			calls++
			return nil, registry.ErrToolDisabled
		})
		s := NewServerWithScopesTeamContextAndRuntimeConfig(reg, "pA", []string{"write"}, TeamContext{}, nil, recallFeedbackConfigStub{enabled: enabled})
		list := conformanceRPC(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
		require.Nil(t, list.Error)
		require.Equal(t, enabled, strings.Contains(string(list.Result), registry.ToolSubmitRecallSessionFeedback))
		call := conformanceRPC(t, s, feedbackCall)
		require.NotNil(t, call.Error)
		require.Equal(t, errCodeMethodNotFound, call.Error.Code)
		if enabled {
			require.Equal(t, 1, calls)
		} else {
			require.Zero(t, calls)
		}
	}
}

func TestMCP_ToolsListIncludesTeamContextWithoutMutatingRegistry(t *testing.T) {
	logger, _ := testLogger(t)
	reg := registry.New()
	original := contractToolByName(t, registry.ToolRemember)
	require.NoError(t, reg.Register(original))
	s := NewServerWithScopesAndTeamContext(reg, "pA", nil, TeamContext{
		Name:        "Dense-Mem Project",
		Description: "Project memory only",
	}, logger)

	out := runRPC(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	var resp rpcResp
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var payload struct {
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal(resp.Result, &payload); err != nil {
		t.Fatalf("result unmarshal: %v", err)
	}
	if len(payload.Tools) != 1 {
		t.Fatalf("tools count = %d; want 1", len(payload.Tools))
	}

	description, _ := payload.Tools[0]["description"].(string)
	for _, want := range []string{"Dense-Mem team scope: Dense-Mem Project", "Project memory only", original.Description} {
		if !strings.Contains(description, want) {
			t.Errorf("tool description missing %q: %q", want, description)
		}
	}

	tool, ok := reg.Get("remember")
	if !ok {
		t.Fatal("remember not registered")
	}
	if tool.Description != original.Description {
		t.Fatalf("registry description was mutated: %q", tool.Description)
	}
}

func TestMCP_ToolsCallInvokesRegistry(t *testing.T) {
	logger, _ := testLogger(t)
	reg := registry.New()
	var gotTeam string
	var gotArgs map[string]any
	registerContractTool(t, reg, registry.ToolRemember, func(_ context.Context, team string, input map[string]any) (map[string]any, error) {
		gotTeam, gotArgs = team, input
		return map[string]any{"id": "abc", "status": "created"}, nil
	})
	s := NewServer(reg, "pA", logger)
	out := runRPC(t, s, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"remember","arguments":{"target_space":"private","idempotency_key":"hello","evidence":[{"content":"hello"}]}}}`)
	require.Equal(t, "pA", gotTeam)
	require.Equal(t, []any{map[string]any{"content": "hello"}}, gotArgs["evidence"])

	var resp rpcResp
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	var result struct {
		Content []map[string]any `json:"content"`
	}
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatalf("result unmarshal: %v", err)
	}
	if len(result.Content) != 1 || result.Content[0]["type"] != "text" {
		t.Fatalf("content: %+v", result.Content)
	}
	text, _ := result.Content[0]["text"].(string)
	if !strings.Contains(text, `"id":"abc"`) || !strings.Contains(text, `"status":"created"`) {
		t.Errorf("text payload missing fields: %s", text)
	}
}

func TestMCP_ToolsCallUnknownToolReturnsError(t *testing.T) {
	logger, _ := testLogger(t)
	reg := registry.New()
	s := NewServer(reg, "pA", logger)

	out := runRPC(t, s, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ghost","arguments":{}}}`)
	var resp rpcResp
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Error == nil {
		t.Fatalf("expected error, got result: %s", resp.Result)
	}
	if resp.Error.Code != errCodeMethodNotFound {
		t.Errorf("code = %d; want %d", resp.Error.Code, errCodeMethodNotFound)
	}
}

func TestMCP_ToolErrorSurfacesWithoutLeak(t *testing.T) {
	logger, logBuf := testLogger(t)
	reg := registry.New()
	registerContractTool(t, reg, registry.ToolRecallMemory, func(context.Context, string, map[string]any) (map[string]any, error) {
		return nil, errors.New("private upstream failure detail")
	})
	out := runRPC(t, NewServer(reg, "pA", logger), `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"recall_memory","arguments":{"query":"hello"}}}`)
	require.Contains(t, out, `"isError":true`)
	require.Contains(t, out, `"reason_code":"read_unavailable"`)
	require.Contains(t, out, `"code":"provider_unavailable"`)
	require.Contains(t, logBuf.String(), "mcp: tool invocation failed")
	require.NotContains(t, out+logBuf.String(), "private upstream failure detail")
}

func TestSDKMalformedPayloadReturnsBoundedHTTPError(t *testing.T) {
	logger, _ := testLogger(t)
	reg := registry.New()
	s := NewServer(reg, "pA", logger)

	response := runRPCResponse(t, s, `this is not json`)
	require.Equal(t, http.StatusBadRequest, response.Code)
	require.Contains(t, response.Body.String(), "malformed payload")
}

func TestSDKUnknownMethodReturnsBoundedHTTPError(t *testing.T) {
	logger, _ := testLogger(t)
	reg := registry.New()
	s := NewServer(reg, "pA", logger)

	response := runRPCResponse(t, s, `{"jsonrpc":"2.0","id":7,"method":"does/not/exist"}`)
	require.GreaterOrEqual(t, response.Code, http.StatusBadRequest)
	require.NotEmpty(t, strings.TrimSpace(response.Body.String()))
}

func TestMCP_HandlePayloadResultNotifications(t *testing.T) {
	logger, logBuf := testLogger(t)
	reg := registry.New()
	s := NewServer(reg, "pA", logger)

	notification := runRPCResponse(t, s, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	require.Equal(t, http.StatusAccepted, notification.Code)
	require.Empty(t, notification.Body.String())
	if strings.Contains(logBuf.String(), "method not found") {
		t.Fatalf("initialized notification logged as unknown method: %s", logBuf.String())
	}

	invalid := runRPCResponse(t, s, `{"jsonrpc":"2.0"}`)
	require.GreaterOrEqual(t, invalid.Code, http.StatusBadRequest)
	require.NotEmpty(t, strings.TrimSpace(invalid.Body.String()))
}

func TestSDKProtocolFixturesFollowOfficialDecoder(t *testing.T) {
	logger, _ := testLogger(t)
	s := NewServer(registry.New(), "pA", logger)
	for _, test := range []struct {
		name      string
		body      string
		httpError bool
		rpcError  bool
	}{
		{"malformed JSON", `{"jsonrpc":"2.0"`, true, false},
		{"non-object", `[]`, true, false},
		{"wrong JSON-RPC revision", `{"jsonrpc":"1.0","id":1,"method":"tools/list"}`, true, false},
		{"boolean ID", `{"jsonrpc":"2.0","id":true,"method":"tools/list"}`, true, false},
		{"unknown envelope member", `{"jsonrpc":"2.0","id":1,"method":"tools/list","extra":true}`, false, false},
		{"missing initialize params", `{"jsonrpc":"2.0","id":1,"method":"initialize"}`, true, false},
		{"empty initialize revision", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":""}}`, false, false},
		{"whitespace initialize revision", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":" "}}`, false, false},
		{"non-string initialize revision", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":42}}`, false, true},
		{"exact initialize revision", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := runRPCResponse(t, s, test.body)
			out := response.Body.String()
			if test.httpError {
				require.GreaterOrEqual(t, response.Code, http.StatusBadRequest)
				require.NotEmpty(t, strings.TrimSpace(out))
				return
			}
			var resp rpcResp
			require.NoError(t, json.Unmarshal([]byte(out), &resp))
			if test.rpcError {
				require.NotNil(t, resp.Error)
				return
			}
			require.Nil(t, resp.Error)
		})
	}
}

func TestMCP_HandlePayloadProducesOnlyJSONRPC(t *testing.T) {
	reg := registry.New()
	registerContractTool(t, reg, registry.ToolRecallMemory, func(context.Context, string, map[string]any) (map[string]any, error) {
		return map[string]any{"ok": true}, nil
	})
	s := NewServer(reg, "pA", nil)

	requests := []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"recall_memory","arguments":{"query":"ok"}}}`,
	}
	for _, request := range requests {
		out := runRPC(t, s, request)
		var probe rpcResp
		if err := json.Unmarshal([]byte(out), &probe); err != nil {
			t.Fatalf("response is not valid JSON-RPC: %q — %v", out, err)
		}
		if probe.JSONRPC != "2.0" {
			t.Errorf("jsonrpc = %q; want 2.0", probe.JSONRPC)
		}
	}

}

func TestMCP_ToolsListDefaultsNilSchemaAndFiltersScopes(t *testing.T) {
	reg := registry.New()
	tool := contractToolByName(t, registry.ToolTraceMemory)
	tool.InputSchema = nil
	require.NoError(t, reg.Register(tool))
	registerContractTool(t, reg, registry.ToolSubmitRecallSessionFeedback, nil)
	s := NewServerWithScopesTeamContextAndRuntimeConfig(reg, "pA", []string{"read"}, TeamContext{}, nil, recallFeedbackConfigStub{enabled: true})
	out := runRPC(t, s, `{"jsonrpc":"2.0","id":8,"method":"tools/list"}`)
	require.Contains(t, out, `"name":"trace_memory"`)
	require.NotContains(t, out, registry.ToolSubmitRecallSessionFeedback)
	require.Contains(t, out, `"inputSchema":{"type":"object"}`)
}

func TestMCP_ToolsCallRejectsInvalidParamsAndScope(t *testing.T) {
	logger, _ := testLogger(t)
	reg := registry.New()
	registerContractTool(t, reg, registry.ToolSubmitRecallSessionFeedback, nil)
	registerContractTool(t, reg, registry.ToolRecallMemory, func(context.Context, string, map[string]any) (map[string]any, error) {
		t.Fatal("invalid request reached invocation")
		return nil, nil
	})
	s := NewServerWithScopesTeamContextAndRuntimeConfig(reg, "pA", []string{"read"}, TeamContext{}, logger, recallFeedbackConfigStub{enabled: true})

	cases := []struct {
		name string
		req  string
		code int
	}{
		{"missing params", `{"jsonrpc":"2.0","id":1,"method":"tools/call"}`, errCodeInvalidParams},
		{"invalid params", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":42}`, errCodeInvalidParams},
		{"missing tool name", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"arguments":{}}}`, errCodeInvalidParams},
		{"insufficient scope", feedbackCall, errCodeToolFailure},
		{"validation error", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"recall_memory","arguments":{}}}`, errCodeInvalidParams},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := runRPCResponse(t, s, tc.req)
			out := response.Body.String()
			var resp rpcResp
			if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &resp); err != nil {
				if tc.name == "missing params" {
					require.GreaterOrEqual(t, response.Code, http.StatusBadRequest)
					require.NotEmpty(t, strings.TrimSpace(out))
					return
				}
				t.Fatalf("unmarshal: %v", err)
			}
			if resp.Error == nil || resp.Error.Code != tc.code {
				t.Fatalf("error = %+v; want code %d", resp.Error, tc.code)
			}
		})
	}
}

func TestMCP_ToolsCallHandlesNilArgumentsAndMarshalFailure(t *testing.T) {
	reg := registry.New()
	tool := contractToolByName(t, registry.ToolTraceMemory)
	tool.InputSchema = nil
	tool.Invoke = func(_ context.Context, _ string, args map[string]any) (map[string]any, error) {
		require.NotNil(t, args)
		require.Empty(t, args)
		return map[string]any{"bad": make(chan int)}, nil
	}
	require.NoError(t, reg.Register(tool))
	s := NewServer(reg, "pA", nil)
	out := runRPC(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"trace_memory"}}`)
	require.Contains(t, out, `"isError":true`)
	require.Contains(t, out, `"reason_code":"tool_result_serialization_failed"`)
}

func TestMCPScopeDiscoveryAndInvocationPreserveNilCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name    string
		scopes  []string
		allowed bool
	}{
		{"nil compatibility", nil, true}, {"empty constructor compatibility", []string{}, true}, {"read denied", []string{"read"}, false}, {"write allowed", []string{"write"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, _ := testLogger(t)
			reg := registry.New()
			calls := 0
			registerContractTool(t, reg, registry.ToolSubmitRecallSessionFeedback, func(context.Context, string, map[string]any) (map[string]any, error) {
				calls++
				return map[string]any{"ok": true}, nil
			})
			s := NewServerWithScopesTeamContextAndRuntimeConfig(reg, "team", tc.scopes, TeamContext{}, logger, recallFeedbackConfigStub{enabled: true})
			listed := runRPC(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
			require.Equal(t, tc.allowed, strings.Contains(listed, registry.ToolSubmitRecallSessionFeedback))
			called := runRPC(t, s, feedbackCall)
			if tc.allowed {
				require.Equal(t, 1, calls)
				require.Contains(t, called, `"ok":true`)
			} else {
				require.Zero(t, calls)
				require.Contains(t, called, `"error"`)
			}
		})
	}
}
