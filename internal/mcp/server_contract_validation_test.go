package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/markhuangai/dense-mem/internal/tools/registry"
)

type recordingMCPLogSink struct {
	records []observability.LogRecord
}

func (s *recordingMCPLogSink) WriteLog(_ context.Context, record observability.LogRecord) error {
	s.records = append(s.records, record)
	return nil
}

func TestServerRejectsTenantOverridesBeforeInvocation(t *testing.T) {
	logger, logs := testLogger(t)
	reg := registry.New()
	calls := 0
	registerContractTool(t, reg, registry.ToolRecallMemory, func(_ context.Context, team string, input map[string]any) (map[string]any, error) {
		calls++
		require.Equal(t, "team-a", team)
		require.Equal(t, "hello", input["query"])
		return map[string]any{"ok": true}, nil
	})
	s := NewServer(reg, "team-a", logger)
	for _, extra := range []string{`,"team_id":"other"`, `,"profile_id":"peer"`, `,"team_id":"other","profile_id":"peer"`} {
		resp := conformanceRPC(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"recall_memory","arguments":{"query":"hello"`+extra+`}}}`)
		require.NotNil(t, resp.Error)
		require.Equal(t, errCodeInvalidParams, resp.Error.Code)
		data, err := json.Marshal(resp.Error.Data)
		require.NoError(t, err)
		require.Contains(t, string(data), `"code":"tenant_override"`)
	}
	require.Zero(t, calls)
	require.Equal(t, 3, strings.Count(logs.String(), `"reason_code":"tenant_override_rejected"`))
	control := conformanceRPC(t, s, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"recall_memory","arguments":{"query":"hello"}}}`)
	require.Nil(t, control.Error)
	require.Equal(t, 1, calls)
}

func TestServerRejectsRetiredRecallDateBeforeInvocation(t *testing.T) {
	logger, logs := testLogger(t)
	reg := registry.New()
	registerContractTool(t, reg, registry.ToolRecallMemory, func(context.Context, string, map[string]any) (map[string]any, error) {
		t.Fatal("retired date reached Recall")
		return nil, nil
	})
	s := NewServer(reg, "team-a", logger)
	for _, fields := range []string{`"valid_at":null`, `"valid_at":"2025-04-01T00:00:00Z"`, `"valid_at":"private-marker","known_at":"2026-04-01T00:00:00Z"`} {
		resp := conformanceRPC(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"recall_memory","arguments":{"query":"probe",`+fields+`}}}`)
		require.NotNil(t, resp.Error)
		require.Equal(t, errCodeInvalidParams, resp.Error.Code)
		data, err := json.Marshal(resp.Error.Data)
		require.NoError(t, err)
		for _, part := range []string{`"code":"invalid_input"`, `"reason_code":"validation_failed"`, `"retryable":false`, `"next_action":"correct_and_resubmit"`, `"path":"/valid_at"`, `"code":"valid_at_retired"`} {
			require.Contains(t, string(data), part)
		}
		require.NotContains(t, string(data), "private-marker")
	}
	require.Contains(t, logs.String(), `"reason_code":"valid_at_retired"`)
	require.NotContains(t, logs.String(), "private-marker")
}

func TestServerLogsContractInputRejectionWithoutArgumentsOrValidationText(t *testing.T) {
	logger, logs := testLogger(t)
	reg := registry.New()
	tool := registry.ContractTools()[0]
	tool.Visibility = "active"
	tool.Invoke = func(context.Context, string, map[string]any) (map[string]any, error) {
		t.Fatal("invalid contract input invoked remember")
		return nil, nil
	}
	require.NoError(t, reg.Register(tool))
	teamID := uuid.New()
	ownerID := uuid.New()
	ctx := correlation.WithID(context.Background(), "corr-input-rejected")
	ctx = requestctx.WithActor(ctx, requestctx.Actor{TeamID: teamID, OwnerID: ownerID})
	server := NewServer(reg, teamID.String(), logger)

	_, rpcErr := server.invokeTool(testMemoryContext(ctx, nil), registry.ToolRemember, map[string]any{
		"evidence": []any{map[string]any{"content": "must-never-appear-in-logs"}},
	})
	require.NotNil(t, rpcErr)
	require.Equal(t, errCodeInvalidParams, rpcErr.Code)

	logged := logs.String()
	require.Contains(t, logged, `"msg":"mcp_tool_input_rejected"`)
	require.Contains(t, logged, `"reason_code":"contract_validation_failed"`)
	require.Contains(t, logged, `"reference_id":"remember"`)
	require.Contains(t, logged, `"correlation_id":"corr-input-rejected"`)
	require.NotContains(t, logged, "must-never-appear-in-logs")
	require.NotContains(t, logged, "relationships is required")
}

func TestServerInputRejectionPreservesSecretRedactionContext(t *testing.T) {
	var output bytes.Buffer
	root := observability.NewWithHandler(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelDebug}))
	sink := &recordingMCPLogSink{}
	require.NoError(t, root.AttachSink(sink))

	reg := registry.New()
	tool := registry.ContractTools()[0]
	tool.Visibility = "active"
	tool.Invoke = func(context.Context, string, map[string]any) (map[string]any, error) {
		t.Fatal("invalid contract input invoked remember")
		return nil, nil
	}
	require.NoError(t, reg.Register(tool))

	teamID := uuid.New()
	correlationSecret := "dm_live_client-b"
	authenticationSecret := "dm_live_client-a"
	ctx := correlation.WithClientProvidedID(context.Background(), correlationSecret)
	ctx = observability.WithAuthenticationSecrets(ctx, authenticationSecret)
	server := NewServer(reg, teamID.String(), root.ContextSlog())

	_, rpcErr := server.invokeTool(testMemoryContext(ctx, nil), registry.ToolRemember, map[string]any{
		"team_id": uuid.NewString(),
	})
	require.NotNil(t, rpcErr)
	require.Equal(t, errCodeInvalidParams, rpcErr.Code)
	require.Len(t, sink.records, 1)

	recordJSON, err := json.Marshal(sink.records[0])
	require.NoError(t, err)
	require.NotContains(t, string(recordJSON), correlationSecret)
	require.NotContains(t, string(recordJSON), authenticationSecret)
	require.NotContains(t, output.String(), correlationSecret)
	require.NotContains(t, output.String(), authenticationSecret)
	require.Contains(t, strings.TrimSpace(output.String()), "mcp_tool_input_rejected")
}

func TestServerProjectsDynamicRememberPreflightAsInvalidParams(t *testing.T) {
	logger, logs := testLogger(t)
	reg := registry.New()
	tool := registry.ContractTools()[0]
	tool.Visibility = "active"
	tool.Invoke = func(context.Context, string, map[string]any) (map[string]any, error) {
		return nil, &registry.ContractValidationFailure{Result: registry.ContractValidationResult{
			Issues: []registry.ContractValidationIssue{{
				Path: "/evidence/0/supersedes_evidence_ids/0", Code: "unavailable", Message: "superseded Evidence is unavailable",
			}},
		}}
	}
	require.NoError(t, reg.Register(tool))
	teamID := uuid.New()
	ownerID := uuid.New()
	ctx := correlation.WithID(context.Background(), "corr-preflight-rejected")
	ctx = requestctx.WithActor(ctx, requestctx.Actor{TeamID: teamID, OwnerID: ownerID})
	server := NewServer(reg, teamID.String(), logger)

	_, rpcErr := server.invokeTool(testMemoryContext(ctx, nil), registry.ToolRemember, map[string]any{
		"target_space":    "team_shared",
		"idempotency_key": "dynamic-preflight",
		"evidence": []any{map[string]any{
			"content": "Dense-Mem uses PostgreSQL.", "supersedes_evidence_ids": []any{uuid.NewString()},
		}},
	})
	require.NotNil(t, rpcErr)
	require.Equal(t, errCodeInvalidParams, rpcErr.Code)
	require.Equal(t, "validation_failed", rpcErr.Data.(map[string]any)["reason"])
	require.Contains(t, logs.String(), `"reason_code":"contract_preflight_failed"`)
}
