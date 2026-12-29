package http

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/observability"
	operations "github.com/markhuangai/dense-mem/internal/operations"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
)

type controlOperationLogReaderStub struct {
	page    *domain.OperationLogPage
	filter  domain.OperationLogFilter
	listErr error
}

func (s *controlOperationLogReaderStub) ListOperationLogs(_ context.Context, filter domain.OperationLogFilter) (*domain.OperationLogPage, error) {
	s.filter = filter
	if s.listErr != nil {
		return nil, s.listErr
	}
	if s.page != nil {
		return s.page, nil
	}
	return &domain.OperationLogPage{}, nil
}

func TestControlPortalObservabilityRoutes(t *testing.T) {
	teamID := uuid.New()
	now := time.Date(2026, 6, 14, 12, 0, 0, 0, time.UTC)
	logs := &controlOperationLogReaderStub{page: &domain.OperationLogPage{
		Items: []domain.OperationLog{{
			ID:        uuid.New(),
			Timestamp: now,
			Severity:  "WARN",
			Message:   "Evidence assessment completed",
		}},
		Total: 1,
	}}
	var console strings.Builder
	logger := observability.NewConsoleWithProtector(slog.LevelInfo, observability.NewCredentialProtector(), &console)
	profiles := &controlProfileSvc{profiles: []*domain.Team{{ID: teamID, Name: "Default"}}}
	server, err := NewControlPortalServerWithServices(&config.Config{
		ControlHTTPAddr:    "127.0.0.1:8090",
		ControlPortalToken: "secret",
	}, profiles, &controlKeySvc{}, nil, ControlPortalServices{
		Logs: logs,
	}, HealthConfig{}, logger)
	require.NoError(t, err)

	do := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer secret")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}

	require.Equal(t, http.StatusOK, do("/control/api/logs?message=private-marker").Code)
	require.NotContains(t, console.String(), "private-marker")
	require.NotContains(t, console.String(), "message=")
	for _, part := range []string{"control_http_request", "/control/api/logs", "duration_ms", `"status":200`} {
		require.Contains(t, console.String(), part)
	}
	for _, term := range []string{"\x00", "\xff", strings.Repeat("界", 129)} {
		invalid := do("/control/api/logs?message=" + url.QueryEscape(term))
		require.Equal(t, http.StatusUnprocessableEntity, invalid.Code)
	}
	for _, term := range []string{"  ", "  %_\\  ", strings.Repeat("界", 128)} {
		r := do("/control/api/logs?message=" + url.QueryEscape(term))
		require.Equal(t, http.StatusOK, r.Code)
		require.Equal(t, strings.TrimSpace(term), logs.filter.Message)
	}
	logs.listErr = operations.ErrOperationLogSearchTimeout
	timeout := do("/control/api/logs?message=partial")
	require.Equal(t, http.StatusServiceUnavailable, timeout.Code)
	require.Contains(t, timeout.Body.String(), "operation_log_search_timeout")
	logs.listErr = nil
	logFrom := "2026-06-01T00:00:00Z"
	logTo := "2026-06-23T00:00:00Z"
	rec := do("/control/api/logs?limit=5&offset=2&severity=warn&sort=severity&direction=asc&event=submission_failed&team_id=" + teamID.String() + "&reference_type=submission&reference_id=submission-1&from=" + logFrom + "&to=" + logTo + "&correlation_id=corr-1&invocation_id=inv-1&request_hash=hash-1&attempt_id=attempt-1&classification=replay&retryable=true")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "Evidence assessment completed")
	expectedLogFrom, expectedLogTo := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 6, 23, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, domain.OperationLogFilter{
		Limit:          5,
		Offset:         2,
		Severity:       "WARN",
		Sort:           "severity",
		Direction:      "asc",
		Event:          "submission_failed",
		CorrelationID:  "corr-1",
		InvocationID:   "inv-1",
		RequestHash:    "hash-1",
		AttemptID:      "attempt-1",
		Classification: "replay",
		Retryable:      boolPtr(true),
		TeamID:         &teamID,
		ReferenceType:  "submission",
		ReferenceID:    "submission-1",
		From:           &expectedLogFrom,
		To:             &expectedLogTo,
	}, logs.filter)

	for _, path := range []string{"/control/api/recall-feedback-events", "/control/api/recall-feedback-events/rec_1", "/control/api/config/recall-feedback"} {
		require.Equal(t, http.StatusNotFound, do(path).Code)
	}

}

func boolPtr(value bool) *bool { return &value }

func TestControlPortalObservabilityValidation(t *testing.T) {
	e := echo.New()
	rec := httptest.NewRecorder()

	req := httptest.NewRequest(http.MethodGet, "/control/api/logs?limit=501", nil)
	c := e.NewContext(req, rec)
	_, err := controlOperationLogsFilter(c)
	require.ErrorContains(t, err, "limit must be between 1 and 500")

	req = httptest.NewRequest(http.MethodGet, "/control/api/telemetry?scope=unsupported", nil)
	c = e.NewContext(req, rec)
	_, err = controlTelemetryFilter(c)
	require.ErrorContains(t, err, "scope must be one of system, team, profile")

	req = httptest.NewRequest(http.MethodGet, "/control/api/logs?severity=verbose", nil)
	c = e.NewContext(req, rec)
	_, err = controlOperationLogsFilter(c)
	require.ErrorContains(t, err, "severity must be one of")

	req = httptest.NewRequest(http.MethodGet, "/control/api/logs?sort=message", nil)
	c = e.NewContext(req, rec)
	_, err = controlOperationLogsFilter(c)
	require.ErrorContains(t, err, "sort must be timestamp or severity")

	req = httptest.NewRequest(http.MethodGet, "/control/api/logs?direction=sideways", nil)
	c = e.NewContext(req, rec)
	_, err = controlOperationLogsFilter(c)
	require.ErrorContains(t, err, "direction must be asc or desc")

	req = httptest.NewRequest(http.MethodGet, "/control/api/logs?classification=unknown", nil)
	c = e.NewContext(req, rec)
	_, err = controlOperationLogsFilter(c)
	require.ErrorContains(t, err, "classification")

	req = httptest.NewRequest(http.MethodGet, "/control/api/logs?retryable=maybe", nil)
	c = e.NewContext(req, rec)
	_, err = controlOperationLogsFilter(c)
	require.ErrorContains(t, err, "retryable")
	for _, literal := range []string{"1", "0", "t", "f", "TRUE", "False"} {
		req = httptest.NewRequest(http.MethodGet, "/control/api/logs?retryable="+literal, nil)
		c = e.NewContext(req, rec)
		_, err = controlOperationLogsFilter(c)
		require.ErrorContains(t, err, "retryable must be true or false", literal)
	}

	req = httptest.NewRequest(http.MethodGet, "/control/api/logs?team_id=bad", nil)
	c = e.NewContext(req, rec)
	_, err = controlOperationLogsFilter(c)
	require.ErrorContains(t, err, "team ID must be a valid UUID")

	req = httptest.NewRequest(http.MethodGet, "/control/api/logs?from=bad", nil)
	c = e.NewContext(req, rec)
	_, err = controlOperationLogsFilter(c)
	require.ErrorContains(t, err, "from must be RFC3339")

	req = httptest.NewRequest(http.MethodGet, "/control/api/logs?from=2026-06-24T00:00:00Z&to=2026-06-23T00:00:00Z", nil)
	c = e.NewContext(req, rec)
	_, err = controlOperationLogsFilter(c)
	require.ErrorContains(t, err, "from must be before or equal to to")

}

func TestControlPortalRequestLogURIOmitsCallbackCredentials(t *testing.T) {
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/control/auth/callback?state=oauth-state&code=authorization-code", nil)
	c := e.NewContext(req, httptest.NewRecorder())
	assert.Equal(t, "/control/auth/callback", requestLogURI(c))
}

func TestControlPortalObservabilityUnavailableAndNotFound(t *testing.T) {
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	h := &controlDiagnosticsHandler{}

	require.ErrorContains(t, h.listOperationLogs(c), "operation logs unavailable")
}

func TestControlDependencySnapshotErrorAndDegraded(t *testing.T) {
	snapshot := controlDependencySnapshot(context.Background(), HealthConfig{
		Checks: []HealthCheck{
			{Name: "postgres", Check: func(context.Context) error { return assert.AnError }},
			{Name: "missing"},
		},
		Degraded: true,
	})

	require.Len(t, snapshot, 2)
	assert.Equal(t, "postgres", snapshot[0].Name)
	assert.Equal(t, "error", snapshot[0].Status)
	require.NotNil(t, snapshot[0].Message)
	assert.Equal(t, "Dependency check failed.", *snapshot[0].Message)
	require.NotNil(t, snapshot[0].ReasonCode)
	assert.Equal(t, "check_failed", *snapshot[0].ReasonCode)
	assert.Equal(t, "redis", snapshot[1].Name)
	assert.Equal(t, "degraded", snapshot[1].Status)
	require.NotNil(t, snapshot[1].ReasonCode)
	assert.Equal(t, "single_node_mode", *snapshot[1].ReasonCode)
}

var _ operations.OperationLogReader = (*controlOperationLogReaderStub)(nil)
