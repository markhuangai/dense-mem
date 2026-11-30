package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/operations"
	operationscontract "github.com/markhuangai/dense-mem/internal/operations/contract"
)

type seriesTelemetryQuerier struct {
	mu            sync.Mutex
	instant, rang int
}

func (q *seriesTelemetryQuerier) Instant(context.Context, string) (operationscontract.TelemetryScalar, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.instant++
	return operationscontract.TelemetryScalar{Value: 1, Available: true}, nil
}

func (q *seriesTelemetryQuerier) Range(_ context.Context, _ string, from, to time.Time, _ time.Duration) ([]operationscontract.TelemetryPoint, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.rang++
	return []operationscontract.TelemetryPoint{{Timestamp: from.Format(time.RFC3339), Value: 2}, {Timestamp: to.Format(time.RFC3339), Value: 3}}, nil
}

func TestControlTelemetrySeriesParameter(t *testing.T) {
	querier := &seriesTelemetryQuerier{}
	e, err := NewControlPortalServerWithServices(&config.Config{
		ControlHTTPAddr:    "127.0.0.1:8090",
		ControlPortalToken: "secret",
	}, &controlProfileSvc{}, &controlKeySvc{}, nil, ControlPortalServices{
		Reader: operations.NewPrometheusTelemetryService(querier, time.Second, "dense-mem", nil),
	}, HealthConfig{}, nil)
	require.NoError(t, err)
	get := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Authorization", "Bearer secret")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}

	rec := get("/control/api/telemetry?window=1h&scope=team&team_id=11111111-1111-4111-8111-111111111111&series=http_rps")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var body struct {
		Data struct {
			Status        string            `json:"status"`
			Cards         []json.RawMessage `json:"cards"`
			WindowedCards []json.RawMessage `json:"windowed_cards"`
			CurrentCards  []json.RawMessage `json:"current_cards"`
			Series        []struct {
				ID     string            `json:"id"`
				Unit   string            `json:"unit"`
				Points []json.RawMessage `json:"points"`
			} `json:"series"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Len(t, body.Data.Series, 1)
	require.Equal(t, "http_rps", body.Data.Series[0].ID)
	require.Equal(t, "rps", body.Data.Series[0].Unit)
	require.Len(t, body.Data.Series[0].Points, 2)
	require.Contains(t, rec.Body.String(), `"cards":[]`)
	require.Contains(t, rec.Body.String(), `"windowed_cards":[]`)
	require.Contains(t, rec.Body.String(), `"current_cards":[]`)
	require.Equal(t, "ready", body.Data.Status)
	require.Zero(t, querier.instant)
	require.Equal(t, 1, querier.rang)

	for _, target := range []string{
		"/control/api/telemetry?series=bogus",
		"/control/api/telemetry?series=",
		"/control/api/telemetry?series=http_errors_rps",
	} {
		rec := get(target)
		require.Equal(t, http.StatusUnprocessableEntity, rec.Code, target)
		require.Contains(t, rec.Body.String(), "series must name activity series", target)
	}
	require.Equal(t, 1, querier.rang, "rejected requests must not query Prometheus")

	rec = get("/control/api/telemetry?window=1h&scope=system")
	require.Equal(t, http.StatusOK, rec.Code)
	require.Positive(t, querier.instant, "without series the full snapshot still runs card queries")
}
