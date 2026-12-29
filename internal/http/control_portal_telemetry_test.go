package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
)

type controlHTTPMetricsRecorder struct {
	events []controlHTTPMetricEvent
}

type controlHTTPMetricEvent struct {
	route    string
	method   string
	status   int
	duration time.Duration
}

func (r *controlHTTPMetricsRecorder) ObserveHTTPRequest(_ context.Context, route, method string, status int, duration time.Duration) {
	r.events = append(r.events, controlHTTPMetricEvent{route: route, method: method, status: status, duration: duration})
}

func TestControlPortalServices(t *testing.T) {
	teamID := uuid.New()
	metrics := &controlMetricsSvc{snapshot: &domain.UsageMetricsSnapshot{
		System: domain.UsageMetricTotal{Requests: 3},
	}}
	scrapeHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("# HELP densemem_test metric\n"))
	})
	httpMetrics := &controlHTTPMetricsRecorder{}
	e, err := NewControlPortalServerWithServices(&config.Config{
		ControlHTTPAddr:    "127.0.0.1:8090",
		ControlPortalToken: "secret",
	}, &controlProfileSvc{}, &controlKeySvc{}, metrics, ControlPortalServices{
		Logs:          &controlOperationLogReaderStub{},
		HTTPMetrics:   httpMetrics,
		ScrapeHandler: scrapeHandler,
		ScrapeToken:   "scrape-secret",
	}, HealthConfig{}, nil)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/control/api/metrics?window_minutes=60&team_id="+teamID.String(), nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"requests":3`)
	require.Equal(t, time.Hour, metrics.filter.To.Sub(metrics.filter.From))
	require.Equal(t, &teamID, metrics.filter.TeamID)
	require.Len(t, httpMetrics.events, 1)
	require.Equal(t, "/control/api/metrics", httpMetrics.events[0].route)
	require.Equal(t, http.MethodGet, httpMetrics.events[0].method)
	require.Equal(t, http.StatusOK, httpMetrics.events[0].status)
	require.GreaterOrEqual(t, httpMetrics.events[0].duration, time.Duration(0))

	req = httptest.NewRequest(http.MethodGet, "/control/api/logs", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	for _, test := range []struct {
		path   string
		tokens []string
	}{
		{"/control/api/metrics", []string{"", "team-key", "scrape-secret"}},
		{"/control/api/logs", []string{"", "team-key", "scrape-secret"}},
		{"/metrics", []string{"", "secret"}},
	} {
		for _, token := range test.tokens {
			r := httptest.NewRequest(http.MethodGet, test.path, nil)
			if token != "" {
				r.Header.Set("Authorization", "Bearer "+token)
			}
			w := httptest.NewRecorder()
			e.ServeHTTP(w, r)
			require.Equal(t, http.StatusUnauthorized, w.Code, test.path)
		}
	}

	req = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("X-Telemetry-Scrape-Token", "scrape-secret")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "densemem_test")

	req = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer scrape-secret")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	_, err = NewControlPortalServerWithServices(&config.Config{
		ControlHTTPAddr:    "127.0.0.1:8090",
		ControlPortalToken: "secret",
	}, &controlProfileSvc{}, &controlKeySvc{}, nil, ControlPortalServices{
		ScrapeHandler: scrapeHandler,
	}, HealthConfig{}, nil)
	require.ErrorContains(t, err, "telemetry scrape token is required")
}
