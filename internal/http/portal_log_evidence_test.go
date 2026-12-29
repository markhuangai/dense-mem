package http

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	nethttp "net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/observability"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) records(t *testing.T, event string) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(b.buf.String()), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record), line)
		if record["msg"] == event {
			out = append(out, record)
		}
	}
	return out
}

// TestPortalLogEvidence proves the section 9 diagnostics from the real request
// loggers: an operator can tell an invalid metrics window, a stale chunk
// request and a cancelled readiness poll apart from the logs alone.
func TestPortalLogEvidence(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "web", "dist", "assets"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "web", "dist", "index.html"), []byte("<!doctype html>"), 0o644))
	t.Chdir(dir)

	controlLogs := &lockedBuffer{}
	reader := blockingSearchConvergenceReader{started: make(chan struct{})}
	control, err := NewControlPortalServerWithServices(&config.Config{
		ControlHTTPAddr:    "127.0.0.1:8090",
		ControlPortalToken: "secret",
	}, &controlProfileSvc{}, &controlKeySvc{}, &controlMetricsSvc{}, ControlPortalServices{
		Convergence: reader,
	}, HealthConfig{}, observability.NewWithHandler(slog.NewJSONHandler(controlLogs, &slog.HandlerOptions{Level: observability.LevelTrace})))
	require.NoError(t, err)
	serve := func(req *nethttp.Request) *httptest.ResponseRecorder {
		req.Header.Set("Authorization", "Bearer secret")
		rec := httptest.NewRecorder()
		control.ServeHTTP(rec, req)
		return rec
	}

	// Row 1: an invalid metrics window.
	rec := serve(httptest.NewRequest(nethttp.MethodGet, "/control/api/metrics?window_minutes=0", nil))
	require.Equal(t, nethttp.StatusUnprocessableEntity, rec.Code)
	requestID := rec.Header().Get("X-Correlation-ID")
	require.NotEmpty(t, requestID)
	records := controlLogs.records(t, "control_http_request")
	require.Len(t, records, 1)
	requireLogRecord(t, records, map[string]any{
		"level": "ERROR", "method": "GET", "route": "/control/api/metrics", "status": float64(422),
		"correlation_id": requestID,
	}, "delivery_stage")
	require.Contains(t, records[0], "duration_ms")
	require.NotContains(t, fmt.Sprint(records[0]), "secret")

	// Row 2, control listener: stale HTML asks for a chunk that no longer exists.
	rec = serve(httptest.NewRequest(nethttp.MethodGet, "/assets/index-Stale000.js", nil))
	require.Equal(t, nethttp.StatusNotFound, rec.Code)
	require.NotContains(t, rec.Header().Get("Cache-Control"), "immutable")
	requireLogRecord(t, controlLogs.records(t, "control_http_request"), map[string]any{
		"level": "ERROR", "status": float64(404),
	}, "route")

	// Row 3: the browser cancels a readiness poll.
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-reader.started
		cancel()
	}()
	rec = serve(httptest.NewRequest(nethttp.MethodGet, "/control/api/search/convergence", nil).WithContext(ctx))
	require.Equal(t, nethttp.StatusOK, rec.Code)
	requireLogRecord(t, controlLogs.records(t, "control_http_request"), map[string]any{
		"level": "INFO", "route": "/control/api/search/convergence", "status": float64(200),
		"delivery_stage": "disconnect_observed", "write_bytes": float64(0),
	})
	require.Empty(t, controlLogs.records(t, "control_search_convergence_failed"))

	// Row 2, main listener: the user portal's static route reports the 404 with the client address.
	userLogs := &lockedBuffer{}
	userStatic := filepath.Join(dir, "user-dist")
	require.NoError(t, os.MkdirAll(filepath.Join(userStatic, "assets"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(userStatic, "user.html"), []byte("<!doctype html>"), 0o644))
	user := NewServer(nil, observability.NewWithHandler(slog.NewJSONHandler(userLogs, &slog.HandlerOptions{Level: slog.LevelInfo})), HealthConfig{})
	registerUserPortalStatic(user, userStatic)
	rec = httptest.NewRecorder()
	user.ServeHTTP(rec, httptest.NewRequest(nethttp.MethodGet, "/ui/assets/index-Stale000.js", nil))
	require.Equal(t, nethttp.StatusNotFound, rec.Code)
	requireLogRecord(t, userLogs.records(t, "http_request"), map[string]any{
		"level": "ERROR", "status": float64(404),
	}, "route", "remote_ip")
}

func requireLogRecord(t *testing.T, records []map[string]any, want map[string]any, present ...string) {
	t.Helper()
	for _, record := range records {
		matched := true
		for key, value := range want {
			if record[key] != value {
				matched = false
				break
			}
		}
		if !matched {
			continue
		}
		for _, key := range present {
			require.NotEmpty(t, record[key], "log record %v lacks %s", record, key)
		}
		return
	}
	t.Fatalf("no log record matched %v among %v", want, records)
}
