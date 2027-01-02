package equivalence

import (
	"bufio"
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/modelprovider"

	"github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
)

func equivalenceBatchCount(t *testing.T, metrics *observability.PrometheusMetrics, stage, outcome string) float64 {
	t.Helper()
	return scrapedMetricValue(t, metrics, `densemem_equivalence_maintenance_batches_total{outcome="`+outcome+`",stage="`+stage+`"}`)
}

func scrapedMetricValue(t *testing.T, metrics *observability.PrometheusMetrics, series string) float64 {
	t.Helper()
	recorder := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	scanner := bufio.NewScanner(recorder.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, series+" ") {
			value, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(line, series)), 64)
			require.NoError(t, err)
			return value
		}
	}
	t.Fatalf("series %s not exported", series)
	return 0
}

func TestMaintenanceLockWaitsRecordsSlowWait(t *testing.T) {
	require.Nil(t, MaintenanceLockWaits(nil))
	require.Nil(t, MaintenanceLockWaits(nil, nil))

	metrics := observability.NewPrometheusMetrics()
	wait := contract.LockWait{Lock: "team", Phase: "batch_completion", Stage: "equivalence", Wait: 1500 * time.Millisecond}
	metricsOnly := MaintenanceLockWaits(nil, metrics)
	require.NotNil(t, metricsOnly)
	metricsOnly(t.Context(), wait)

	var output bytes.Buffer
	MaintenanceLockWaits(slog.New(slog.NewJSONHandler(&output, nil)), metrics)(t.Context(), wait)
	require.Len(t, logEvents(t, &output, "equivalence maintenance lock wait"), 1)
	require.Equal(t, 2.0, scrapedMetricValue(t, metrics, `densemem_equivalence_maintenance_slow_lock_wait_seconds_count{lock="team"}`))

	MaintenanceLockWaits(nil, observability.NoopDiscoverabilityMetrics())(t.Context(), wait)
}

type batchCacheSource struct {
	reads int
	testConfig
}

func (s *batchCacheSource) ReadPromptCache(context.Context) modelprovider.PromptCache {
	s.reads++
	return modelprovider.PromptCache{Verified: true, Enabled: s.reads == 1, Revision: "fixture"}
}
