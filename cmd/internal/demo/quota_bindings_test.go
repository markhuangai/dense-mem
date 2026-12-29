package demo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/require"

	demoservice "github.com/markhuangai/dense-mem/cmd/internal/demo/service"
	httpmw "github.com/markhuangai/dense-mem/internal/http/middleware"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/mcp"
	"github.com/markhuangai/dense-mem/internal/tools/registry"
)

func TestWrapRegistryPreservesActiveCatalog(t *testing.T) {
	active, err := registry.BuildActive(registry.Dependencies{})
	require.NoError(t, err)
	wrapped, err := WrapRegistry(active, demoservice.NewQuotaManager(&fakeCounterStore{}, demoservice.DefaultQuotas()))
	require.NoError(t, err)
	want := []string{"ingest_session", "list_evidence", "recall_memory", "remember", "retract_evidence", "submit_recall_session_feedback", "trace_memory"}
	for _, reg := range []registry.Registry{active, wrapped} {
		tools := reg.List()
		require.Len(t, tools, len(want))
		for i, tool := range tools {
			require.Equal(t, want[i], tool.Name)
			require.NotNil(t, tool.Invoke, tool.Name)
		}
	}
}

func TestWrapRegistryConsumesRememberQuotaBeforeInvoke(t *testing.T) {
	q := demoservice.DefaultQuotas()
	q.WriteAttempts = 1
	q.EvidenceAttempts = 1
	q.EvidenceBytes = 4
	q.VerifierAttempts = 1
	manager := demoservice.NewQuotaManager(&fakeCounterStore{}, q)
	reg := registry.New()
	calls := 0
	require.NoError(t, reg.Register(registry.Tool{
		Name: "remember",
		Invoke: func(context.Context, string, map[string]any) (map[string]any, error) {
			calls++
			return map[string]any{"ok": true}, nil
		},
	}))

	wrapped, err := WrapRegistry(reg, manager)
	require.NoError(t, err)
	remember, ok := wrapped.Get("remember")
	require.True(t, ok)

	input := map[string]any{"evidence": []any{map[string]any{"content": "demo"}}}
	out, err := remember.Invoke(context.Background(), "team-1", input)
	require.NoError(t, err)
	require.Equal(t, true, out["ok"])

	_, err = remember.Invoke(context.Background(), "team-1", input)
	requireAPIErrorCode(t, err, httperr.RATE_LIMITED)
	require.Equal(t, 1, calls)
}

func TestQuotaLimitsUseEvidenceFieldNames(t *testing.T) {
	payload, err := json.Marshal(demoservice.DefaultQuotas().Limits())
	require.NoError(t, err)

	var values map[string]any
	require.NoError(t, json.Unmarshal(payload, &values))
	require.Contains(t, values, "evidence_attempts")
	require.Contains(t, values, "evidence_bytes")
	require.NotContains(t, values, "fragment_attempts")
	require.NotContains(t, values, "fragment_bytes")
}

func TestWrapRegistryConsumesRecallQuota(t *testing.T) {
	q := demoservice.DefaultQuotas()
	q.RecallCalls = 1
	manager := demoservice.NewQuotaManager(&fakeCounterStore{}, q)
	active, err := registry.BuildActive(registry.Dependencies{})
	require.NoError(t, err)
	tool, ok := active.Get(registry.ToolRecallMemory)
	require.True(t, ok)
	calls := 0
	tool.Invoke = func(context.Context, string, map[string]any) (map[string]any, error) {
		calls++
		return map[string]any{"ok": true}, nil
	}
	reg := registry.New()
	require.NoError(t, reg.Register(tool))
	wrapped, err := WrapRegistry(reg, manager)
	require.NoError(t, err)
	handler := mcp.NewServerWithScopes(wrapped, "team-1", []string{"read"}, nil).NewSDKHTTPHandler(true)
	rpc := func(method, params string) string {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+`}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("MCP-Protocol-Version", mcp.ProtocolVersion)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		return rec.Body.String()
	}
	require.Contains(t, rpc("tools/list", `{}`), `"name":"recall_memory"`)
	require.Contains(t, rpc("tools/call", `{"name":"unknown","arguments":{}}`), `"code":-32601`)
	require.Contains(t, rpc("tools/call", `{"name":"recall_memory","arguments":{"query":"demo","team_id":"other"}}`), `"code":"tenant_override"`)
	require.Zero(t, calls)
	const valid = `{"name":"recall_memory","arguments":{"query":"demo"}}`
	require.Contains(t, rpc("tools/call", valid), `"ok":true`)
	require.Contains(t, rpc("tools/call", valid), `"reason_code":"rate_limited"`)
	require.Equal(t, 1, calls)
}

func TestWrapRegistryConsumesRetractEvidenceQuota(t *testing.T) {
	q := demoservice.DefaultQuotas()
	q.WriteAttempts = 1
	manager := demoservice.NewQuotaManager(&fakeCounterStore{}, q)
	reg := registry.New()
	calls := 0
	require.NoError(t, reg.Register(registry.Tool{
		Name: registry.ToolRetractEvidence,
		Invoke: func(context.Context, string, map[string]any) (map[string]any, error) {
			calls++
			return map[string]any{"ok": true}, nil
		},
	}))

	wrapped, err := WrapRegistry(reg, manager)
	require.NoError(t, err)
	retract, ok := wrapped.Get(registry.ToolRetractEvidence)
	require.True(t, ok)

	_, err = retract.Invoke(context.Background(), "team-1", nil)
	require.NoError(t, err)
	_, err = retract.Invoke(context.Background(), "team-1", nil)
	requireAPIErrorCode(t, err, httperr.RATE_LIMITED)
	require.Equal(t, 1, calls)
}

func TestDemoRequestCannotOutliveCredential(t *testing.T) {
	manager := demoservice.NewQuotaManager(&fakeCounterStore{}, demoservice.DefaultQuotas())
	e := echo.New()
	deadline := time.Now().Add(time.Minute)
	called := false
	handler := RequestQuotaMiddleware(manager)(func(c *echo.Context) error {
		called = true
		at, ok := c.Request().Context().Deadline()
		require.True(t, ok)
		require.Equal(t, deadline, at)
		return nil
	})
	request := func() error {
		ctx := httpmw.SetPrincipalForTest(t.Context(), &httpmw.Principal{TeamID: uuid.New(), CredentialExpiry: &deadline})
		return handler(e.NewContext(httptest.NewRequestWithContext(ctx, "POST", "/mcp", nil), httptest.NewRecorder()))
	}
	require.NoError(t, request())
	require.True(t, called)
	called = false
	deadline = time.Now().Add(-time.Second)
	requireAPIErrorCode(t, request(), httperr.AUTH_INVALID)
	require.False(t, called)
}

func TestRequestQuotaMiddlewareConsumesResolvedTeam(t *testing.T) {
	q := demoservice.DefaultQuotas()
	q.TotalRequests = 1
	manager := demoservice.NewQuotaManager(&fakeCounterStore{}, q)
	e := echo.New()
	e.HTTPErrorHandler = httperr.ErrorHandler
	e.Use(RequestQuotaMiddleware(manager))
	e.GET("/", func(c *echo.Context) error {
		return c.NoContent(http.StatusNoContent)
	})
	teamID := uuid.New()

	for i, want := range []int{http.StatusNoContent, http.StatusTooManyRequests} {
		rec := httptest.NewRecorder()
		ctx := httpmw.SetResolvedTeamIDForTest(context.Background(), teamID)
		req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
		e.ServeHTTP(rec, req)
		require.Equal(t, want, rec.Code, "request %d", i+1)
	}
}

type fakeCounterStore struct {
	mu     sync.Mutex
	values map[string]int64
}

func (s *fakeCounterStore) IncrWithExpire(ctx context.Context, key string, expireSeconds int64) (int64, error) {
	return s.AddWithExpire(ctx, key, 1, expireSeconds)
}

func (s *fakeCounterStore) AddWithExpire(_ context.Context, key string, delta int64, _ int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.values == nil {
		s.values = map[string]int64{}
	}
	s.values[key] += delta
	return s.values[key], nil
}

func requireAPIErrorCode(t *testing.T, err error, code httperr.ErrorCode) {
	t.Helper()
	var apiErr *httperr.APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, code, apiErr.Code)
}
