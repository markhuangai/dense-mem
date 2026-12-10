package operations

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/httperr"
	operationscontract "github.com/markhuangai/dense-mem/internal/operations/contract"
	"github.com/stretchr/testify/require"
)

type countingTelemetryQuerier struct {
	mu      sync.Mutex
	instant int
	ranges  []string
}

func (q *countingTelemetryQuerier) Instant(context.Context, string) (operationscontract.TelemetryScalar, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.instant++
	return operationscontract.TelemetryScalar{Value: 3, Available: true}, nil
}

func (q *countingTelemetryQuerier) Range(_ context.Context, query string, from, to time.Time, _ time.Duration) ([]operationscontract.TelemetryPoint, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.ranges = append(q.ranges, query)
	return []operationscontract.TelemetryPoint{{Timestamp: from.Format(time.RFC3339), Value: 0.5}, {Timestamp: to.Format(time.RFC3339), Value: 1.25}}, nil
}

func fixedClockTelemetryService(querier operationscontract.TelemetryQuerier) *PrometheusTelemetryService {
	service := NewPrometheusTelemetryService(querier, time.Second, "dense-mem", nil)
	service.now = func() time.Time { return time.Unix(1770000060, 0).UTC() }
	return service
}

func TestTelemetrySeriesFilterRunsOnlyRequestedSeries(t *testing.T) {
	teamID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	filter := TelemetryFilter{Window: "1h", Scope: "team", TeamID: &teamID, Audience: TelemetryAudienceOperator}

	full, err := fixedClockTelemetryService(&countingTelemetryQuerier{}).Snapshot(t.Context(), filter)
	require.NoError(t, err)
	var fullRPS *TelemetrySeries
	for index := range full.Series {
		if full.Series[index].ID == "http_rps" {
			fullRPS = &full.Series[index]
		}
	}
	require.NotNil(t, fullRPS)

	querier := &countingTelemetryQuerier{}
	filter.Series = []string{"http_rps", " http_rps "}
	only, err := fixedClockTelemetryService(querier).Snapshot(t.Context(), filter)
	require.NoError(t, err)
	require.Zero(t, querier.instant, "a series request must run no card queries")
	require.Len(t, querier.ranges, 1)
	require.Contains(t, querier.ranges[0], "densemem_http_requests_total")
	require.Equal(t, []TelemetrySeries{*fullRPS}, only.Series)
	require.Equal(t, only.Series, only.ActivitySeries)
	require.NotNil(t, only.Cards)
	require.Empty(t, only.Cards)
	require.NotNil(t, only.WindowedCards)
	require.Empty(t, only.WindowedCards)
	require.NotNil(t, only.CurrentCards)
	require.Empty(t, only.CurrentCards)
	require.Equal(t, TelemetrySnapshotReady, only.Status)
	require.True(t, only.Available)

	unconfigured, err := (*PrometheusTelemetryService)(nil).Snapshot(t.Context(), filter)
	require.NoError(t, err)
	require.Len(t, unconfigured.Series, 1)
	require.Equal(t, "http_rps", unconfigured.Series[0].ID)
	require.Empty(t, unconfigured.Cards)
}

func TestTelemetrySeriesFilterRejectsUnknownAndParentDependentSeries(t *testing.T) {
	teamID := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	for _, test := range []struct {
		name   string
		scope  string
		series []string
	}{
		{name: "unknown", scope: "system", series: []string{"bogus"}},
		{name: "empty", scope: "system", series: []string{""}},
		{name: "parent dependent", scope: "system", series: []string{"http_errors_rps"}},
		{name: "card id", scope: "system", series: []string{"http_requests"}},
		{name: "assessor at team scope", scope: "team", series: []string{"assessor_requests"}},
		{name: "one bad among good", scope: "system", series: []string{"http_rps", "embedding_errors"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			querier := &countingTelemetryQuerier{}
			filter := TelemetryFilter{Window: "1h", Scope: test.scope, Audience: TelemetryAudienceOperator, Series: test.series}
			if test.scope == "team" {
				filter.TeamID = &teamID
			}
			_, err := fixedClockTelemetryService(querier).Snapshot(t.Context(), filter)
			var apiErr *httperr.APIError
			require.True(t, errors.As(err, &apiErr), "%v", err)
			require.Equal(t, httperr.VALIDATION_ERROR, apiErr.Code)
			require.Zero(t, querier.instant)
			require.Empty(t, querier.ranges)
		})
	}

	querier := &countingTelemetryQuerier{}
	snapshot, err := fixedClockTelemetryService(querier).Snapshot(t.Context(), TelemetryFilter{Window: "1h", Scope: "system", Audience: TelemetryAudienceOperator, Series: []string{"assessor_requests"}})
	require.NoError(t, err, "a parent-free assessor series is allowed at system scope")
	require.Len(t, snapshot.Series, 1)
	require.Len(t, querier.ranges, 1)
}
