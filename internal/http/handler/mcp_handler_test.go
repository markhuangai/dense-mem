package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/recall"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/mcp"
	"github.com/markhuangai/dense-mem/internal/sse"
	"github.com/markhuangai/dense-mem/internal/tools/registry"
	"github.com/stretchr/testify/require"
)

func TestMCPHandlerPostInitializeJSON(t *testing.T) {
	h := NewMCPHandler(registry.New(), testMCPLogger())
	e := echo.New()
	profileID := uuid.New()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	req = req.WithContext(mcpTestContext(req.Context(), profileID, []string{"read"}))
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	err := h.HandlePost(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "application/json", rec.Header().Get(echo.HeaderContentType))
	require.Empty(t, rec.Result().Header.Get("X-Accel-Buffering"))

	var resp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, "2.0", resp["jsonrpc"])
	result := resp["result"].(map[string]any)
	require.Equal(t, "2025-11-25", result["protocolVersion"])
}

func TestMCPHandlerPostInitializeUsesResolvedTeamContext(t *testing.T) {
	h := NewMCPHandler(registry.New(), testMCPLogger())
	e := echo.New()
	profileID := uuid.New()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	ctx := middleware.SetResolvedTeamContextForTest(req.Context(), middleware.ResolvedTeamContext{
		ID:          profileID,
		Name:        "Dense-Mem Project",
		Description: "Project memory only",
	})
	ctx = middleware.SetPrincipalForTest(ctx, &middleware.Principal{TeamID: profileID, Grants: []string{"read"}})
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	err := h.HandlePost(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	result := resp["result"].(map[string]any)
	serverInfo := result["serverInfo"].(map[string]any)
	require.Equal(t, "dense-mem-dense-mem-project", serverInfo["name"])
	require.Contains(t, serverInfo["description"], "Project memory only")
	require.Contains(t, result["instructions"], "Dense-Mem Project")
}

func TestMCPHandlerPostToolCallUsesAuthenticatedProfile(t *testing.T) {
	reg := registry.New()
	profileID := uuid.New()
	var gotProfile string
	require.NoError(t, reg.Register(registry.Tool{
		Name:           "probe",
		Description:    "captures profile",
		InputSchema:    map[string]any{"type": "object"},
		RequiredScopes: []string{"read"},
		Invoke: func(ctx context.Context, pid string, input map[string]any) (map[string]any, error) {
			gotProfile = pid
			_, hasOverride := input["team_id"]
			return map[string]any{"has_override": hasOverride}, nil
		},
	}))

	h := NewMCPHandler(reg, testMCPLogger())
	e := echo.New()
	body := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"probe","arguments":{"team_id":"attacker"}}}`
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	req = req.WithContext(mcpTestContext(req.Context(), profileID, []string{"read"}))
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	err := h.HandlePost(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, profileID.String(), gotProfile)
	require.Contains(t, rec.Body.String(), `\"has_override\":false`)
}

func TestMCPHandlerPostSSE(t *testing.T) {
	h := NewMCPHandler(registry.New(), testMCPLogger())
	e := echo.New()
	profileID := uuid.New()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	req.Header.Set(echo.HeaderAccept, "text/event-stream")
	req = req.WithContext(mcpTestContext(req.Context(), profileID, []string{"read"}))
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	err := h.HandlePost(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "text/event-stream", rec.Header().Get(echo.HeaderContentType))
	require.Equal(t, "no", rec.Result().Header.Get("X-Accel-Buffering"))
	require.Contains(t, rec.Body.String(), "event: message\n")
	require.Contains(t, rec.Body.String(), "data: {")
}

func TestMCPHandlerPostNotificationAcceptedWithSSEAccept(t *testing.T) {
	h := NewMCPHandler(registry.New(), testMCPLogger())
	e := echo.New()
	profileID := uuid.New()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	req.Header.Set(echo.HeaderAccept, "text/event-stream, application/json")
	req = req.WithContext(mcpTestContext(req.Context(), profileID, []string{"read"}))
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	err := h.HandlePost(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusAccepted, rec.Code)
	require.Empty(t, rec.Result().Header.Get("X-Accel-Buffering"))
	require.Empty(t, rec.Body.String())
}

func TestMCPHandlerRejectedStreamsDoNotDisableProxyBuffering(t *testing.T) {
	for _, tc := range []struct {
		name        string
		version     string
		contentType string
		lifecycle   sse.StreamLifecycle
	}{
		{name: "protocol", version: "2099-01-01", contentType: "application/json"},
		{name: "content type", contentType: "text/plain"},
		{name: "capacity", contentType: "application/json", lifecycle: &mockStreamLifecycle{
			startFunc: func(context.Context, string, sse.SSEWriter, func(context.Context) error) error {
				return sse.ErrTooManyStreams
			},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewMCPHandlerWithLifecycle(registry.New(), testMCPLogger(), tc.lifecycle)
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
			req.Header.Set("Accept", "text/event-stream")
			req.Header.Set("Content-Type", tc.contentType)
			req.Header.Set("MCP-Protocol-Version", tc.version)
			req = req.WithContext(mcpTestContext(req.Context(), uuid.New(), []string{"read"}))
			rec := httptest.NewRecorder()
			c := echo.New().NewContext(req, rec)
			if err := h.HandlePost(c); err != nil {
				require.Contains(t, err.Error(), "RATE_LIMITED")
				c.Response().WriteHeader(http.StatusTooManyRequests)
			}
			require.GreaterOrEqual(t, rec.Code, http.StatusBadRequest)
			require.Empty(t, rec.Result().Header.Get("X-Accel-Buffering"))
		})
	}
}

func TestMCPHandlerToolsListFiltersByScope(t *testing.T) {
	reg := registry.New()
	require.NoError(t, reg.Register(registry.Tool{Name: "read_tool", Description: "read", RequiredScopes: []string{"read"}}))
	require.NoError(t, reg.Register(registry.Tool{Name: "write_tool", Description: "write", RequiredScopes: []string{"write"}}))

	h := NewMCPHandler(reg, testMCPLogger())
	e := echo.New()
	profileID := uuid.New()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	req = req.WithContext(mcpTestContext(req.Context(), profileID, []string{"read"}))
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	err := h.HandlePost(c)
	require.NoError(t, err)
	require.Contains(t, rec.Body.String(), "read_tool")
	require.NotContains(t, rec.Body.String(), "write_tool")
}

func TestMCPHandlerPostValidationBranches(t *testing.T) {
	h := NewMCPHandler(registry.New(), testMCPLogger())
	e := echo.New()

	t.Run("missing profile", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
		req = req.WithContext(middleware.SetPrincipalForTest(req.Context(), &middleware.Principal{Grants: []string{"read"}}))
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		err := h.HandlePost(c)

		require.Error(t, err)
		require.Contains(t, err.Error(), "PROFILE_ID_REQUIRED")
	})

	t.Run("missing principal", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
		req = req.WithContext(middleware.SetResolvedTeamIDForTest(req.Context(), uuid.New()))
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		err := h.HandlePost(c)

		require.Error(t, err)
		require.Contains(t, err.Error(), "AUTH_MISSING")
	})

	t.Run("empty body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`   `))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		req = req.WithContext(mcpTestContext(req.Context(), uuid.New(), []string{"read"}))
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		require.NoError(t, h.HandlePost(c))
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.NotEmpty(t, rec.Body.String())
	})
}

func TestMCPHandlerSDKPostInitialize(t *testing.T) {
	h := NewMCPHandlerWithLifecycleAndRuntimeConfig(registry.New(), testMCPLogger(), nil, nil)
	e := echo.New()
	profileID := uuid.New()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	req.Header.Set(echo.HeaderAccept, echo.MIMEApplicationJSON)
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	req = req.WithContext(mcpTestContext(req.Context(), profileID, []string{"read"}))
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	require.NoError(t, h.HandlePost(c))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"protocolVersion":"2025-11-25"`)
}

func TestMCPHandlerSDKPostValidationBranches(t *testing.T) {
	h := NewMCPHandlerWithLifecycleAndRuntimeConfig(registry.New(), testMCPLogger(), nil, nil)
	e := echo.New()
	profileID := uuid.New()
	newContext := func(body string) (*echo.Context, *httptest.ResponseRecorder) {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		req = req.WithContext(mcpTestContext(req.Context(), profileID, []string{"read"}))
		rec := httptest.NewRecorder()
		return e.NewContext(req, rec), rec
	}

	t.Run("unsupported header", func(t *testing.T) {
		c, rec := newContext(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
		c.Request().Header.Set(echo.HeaderAccept, echo.MIMEApplicationJSON)
		c.Request().Header.Set("MCP-Protocol-Version", "2099-01-01")
		require.NoError(t, h.HandlePost(c))
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Contains(t, rec.Body.String(), "unsupported MCP protocol version")
	})

	t.Run("unsupported accept", func(t *testing.T) {
		c, rec := newContext(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
		c.Request().Header.Set(echo.HeaderAccept, "text/plain")
		c.Request().Header.Set("MCP-Protocol-Version", "2025-11-25")
		require.NoError(t, h.HandlePost(c))
		require.Equal(t, http.StatusNotAcceptable, rec.Code)
		require.Contains(t, rec.Body.String(), "unsupported Accept header")
	})

	t.Run("unsupported initialize payload preserves id", func(t *testing.T) {
		c, rec := newContext(`{"jsonrpc":"2.0","id":"init-1","method":"initialize","params":{"protocolVersion":"2099-01-01"}}`)
		c.Request().Header.Set(echo.HeaderAccept, echo.MIMEApplicationJSON)
		c.Request().Header.Set("MCP-Protocol-Version", "2025-11-25")
		require.NoError(t, h.HandlePost(c))
		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Contains(t, rec.Body.String(), `"id":"init-1"`)
	})

	t.Run("request body limit", func(t *testing.T) {
		c, rec := newContext(strings.Repeat("x", 4<<20+1))
		c.Request().Header.Set(echo.HeaderAccept, echo.MIMEApplicationJSON)
		c.Request().Header.Set("MCP-Protocol-Version", "2025-11-25")
		require.NoError(t, h.HandlePost(c))
		require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		require.Contains(t, rec.Body.String(), `"code":-32600`)
		require.Contains(t, rec.Body.String(), `"message":"request body exceeds limit"`)
	})
}

func TestMCPHandlerSDKHeaderHelpers(t *testing.T) {
	require.True(t, sdkSupportedProtocolVersion(" 2025-11-25 "))
	require.False(t, sdkSupportedProtocolVersion("2099-01-01"))
	require.NoError(t, validateSDKProtocolHeader(""))
	require.Error(t, validateSDKProtocolHeader("2099-01-01"))

	for _, value := range []string{"", "application/json", "text/event-stream", "application/json; charset=utf-8, text/plain"} {
		require.True(t, acceptsSDKResponse(value), "Accept %q", value)
	}
	require.False(t, acceptsSDKResponse("text/plain"))
}

func TestMCPHandlerSDKInitializePayloadAndProtocolError(t *testing.T) {
	prepareInitialize := func(payload []byte) (json.RawMessage, string, bool) {
		request := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(payload))
		require.NoError(t, mcp.PrepareSDKRequest(request))
		return mcp.SDKInitializeVersion(request)
	}
	id, version, ok := prepareInitialize([]byte(`{"jsonrpc":"2.0","id":7,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`))
	require.True(t, ok)
	require.Equal(t, "7", string(id))
	require.Equal(t, "2025-11-25", version)
	for _, payload := range []string{
		"{",
		`{"jsonrpc":"2.0","method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","method":"initialize","params":{"protocolVersion":""}}`,
	} {
		_, _, ok = prepareInitialize([]byte(payload))
		require.False(t, ok)
	}

	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	require.NoError(t, writeSDKProtocolError(c, http.StatusBadRequest, json.RawMessage(`"request-1"`), " bad request "))
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), `"id":"request-1"`)
	require.Contains(t, rec.Body.String(), `"message":"bad request"`)
}

func TestMCPHandlerSDKUsesStreamLifecycleForEventStreams(t *testing.T) {
	e := echo.New()
	profileID := uuid.New()
	started := false
	lifecycle := &mockStreamLifecycle{startFunc: func(ctx context.Context, gotProfileID string, writer sse.SSEWriter, work func(context.Context) error) error {
		started = true
		require.Equal(t, profileID.String(), gotProfileID)
		return work(ctx)
	}}
	h := NewMCPHandlerWithLifecycleAndRuntimeConfig(registry.New(), testMCPLogger(), lifecycle, nil)
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	req = req.WithContext(mcpTestContext(req.Context(), profileID, []string{"read"}))
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	require.NoError(t, h.HandlePost(c))
	require.True(t, started)
	require.Equal(t, http.StatusOK, rec.Code)
}

func TestMCPHandlerGetBranches(t *testing.T) {
	e := echo.New()
	profileID := uuid.New()

	t.Run("non SSE accept is method not allowed", func(t *testing.T) {
		h := NewMCPHandlerWithLifecycle(registry.New(), testMCPLogger(), &mockStreamLifecycle{})
		req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		req.Header.Set(echo.HeaderAccept, "application/json")
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		require.NoError(t, h.HandleGet(c))
		require.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	})

	t.Run("missing lifecycle", func(t *testing.T) {
		h := NewMCPHandler(registry.New(), testMCPLogger())
		req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		req.Header.Set(echo.HeaderAccept, "text/event-stream")
		req = req.WithContext(middleware.SetResolvedTeamIDForTest(req.Context(), profileID))
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		err := h.HandleGet(c)

		require.Error(t, err)
		require.Contains(t, err.Error(), "SERVICE_UNAVAILABLE")
	})

	t.Run("missing profile", func(t *testing.T) {
		h := NewMCPHandlerWithLifecycle(registry.New(), testMCPLogger(), &mockStreamLifecycle{})
		req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		req.Header.Set(echo.HeaderAccept, "text/event-stream")
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		err := h.HandleGet(c)

		require.Error(t, err)
		require.Contains(t, err.Error(), "PROFILE_ID_REQUIRED")
	})

	t.Run("too many streams", func(t *testing.T) {
		h := NewMCPHandlerWithLifecycle(registry.New(), testMCPLogger(), &mockStreamLifecycle{
			startFunc: func(ctx context.Context, profileID string, writer sse.SSEWriter, work func(context.Context) error) error {
				return sse.ErrTooManyStreams
			},
		})
		req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		req.Header.Set(echo.HeaderAccept, "text/event-stream")
		req = req.WithContext(middleware.SetResolvedTeamIDForTest(req.Context(), profileID))
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		err := h.HandleGet(c)

		require.Error(t, err)
		require.Contains(t, err.Error(), "RATE_LIMITED")
		c.Response().WriteHeader(http.StatusTooManyRequests)
		require.Empty(t, rec.Result().Header.Get("X-Accel-Buffering"))
	})

	t.Run("stream terminated is clean", func(t *testing.T) {
		h := NewMCPHandlerWithLifecycle(registry.New(), testMCPLogger(), &mockStreamLifecycle{
			startFunc: func(ctx context.Context, profileID string, writer sse.SSEWriter, work func(context.Context) error) error {
				return sse.ErrStreamTerminated
			},
		})
		req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		req.Header.Set(echo.HeaderAccept, "text/event-stream")
		req = req.WithContext(middleware.SetResolvedTeamIDForTest(req.Context(), profileID))
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		require.NoError(t, h.HandleGet(c))
	})

	t.Run("writes ready comment", func(t *testing.T) {
		h := NewMCPHandlerWithLifecycle(registry.New(), testMCPLogger(), &mockStreamLifecycle{
			startFunc: func(ctx context.Context, profileID string, writer sse.SSEWriter, work func(context.Context) error) error {
				workCtx, cancel := context.WithCancel(ctx)
				cancel()
				return work(workCtx)
			},
		})
		req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		req.Header.Set(echo.HeaderAccept, "text/event-stream")
		req = req.WithContext(middleware.SetResolvedTeamIDForTest(req.Context(), profileID))
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		require.NoError(t, h.HandleGet(c))
		require.Contains(t, rec.Body.String(), ": dense-mem MCP stream ready")
		require.Equal(t, "no", rec.Result().Header.Get("X-Accel-Buffering"))
		require.True(t, rec.Flushed)
	})
}

func mcpTestContext(ctx context.Context, profileID uuid.UUID, scopes []string) context.Context {
	ctx = middleware.SetResolvedTeamIDForTest(ctx, profileID)
	return middleware.SetPrincipalForTest(ctx, &middleware.Principal{TeamID: profileID, OwnerID: profileID, Grants: scopes})
}

func testMCPLogger() *slog.Logger {
	return slog.New(slog.DiscardHandler)
}

func TestMCPStageTimingHTTPCorrelation(t *testing.T) {
	reg, err := registry.BuildActive(registry.Dependencies{RecallBindings: registry.RecallBindings{Inventory: recall.NewInventoryService(inventoryProgressRepository{}, nil)}})
	require.NoError(t, err)
	names := registry.ContractToolNames()
	require.Len(t, names, 7)
	for _, name := range names {
		_, ok := reg.Get(name)
		require.True(t, ok, name)
	}
	var logs bytes.Buffer
	logger := observability.NewConsoleWithProtector(slog.LevelDebug, observability.NewCredentialProtector(), &logs)
	h := NewMCPHandler(reg, logger.ContextSlog())
	h.SetOperationObserver(observability.NewMCPObserver(names, nil, nil))
	actor := requestctx.Actor{TeamID: uuid.New(), OwnerID: uuid.New(), Grants: []string{"read"}, AllowedSpaces: []domain.MemorySpaceAccess{{ID: uuid.New(), Kind: domain.MemorySpacePrivate, Generation: 1}}}
	ctx := correlation.WithID(requestctx.WithActor(t.Context(), actor), "timing-http")
	ctx = middleware.SetResolvedTeamIDForTest(ctx, actor.TeamID)
	ctx = middleware.SetPrincipalForTest(ctx, &middleware.Principal{TeamID: actor.TeamID, OwnerID: actor.OwnerID, AllowedSpaces: actor.AllowedSpaces, Grants: actor.Grants})
	req := httptest.NewRequestWithContext(ctx, "POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_evidence","arguments":{"space":"private"}}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	require.NoError(t, h.HandlePost(echo.New().NewContext(req, rec)))
	require.Contains(t, rec.Body.String(), "inventory-preview-must-stay-in-result")
	count := 0
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if !strings.Contains(line, "mcp_tool_timing") {
			continue
		}
		count++
		for _, value := range []string{"timing-http", actor.TeamID.String(), actor.OwnerID.String(), "page_read", "list_evidence"} {
			require.Contains(t, line, value)
		}
		require.NotContains(t, line, "inventory-preview")
	}
	require.Equal(t, 1, count)
}
