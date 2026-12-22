package topics

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/service/semanticwrite"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	"github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
)

type batchMetricRepository struct {
	contract.MaintenanceRepository
	finalizationErr error
}

func (r *batchMetricRepository) CompleteMaintenanceBatch(context.Context, contract.MaintenanceClaim, contract.OrganizationResult, string, time.Time) error {
	return r.finalizationErr
}

func (*batchMetricRepository) RecordMaintenanceFailure(context.Context, string, string, time.Time) error {
	return nil
}

type failingPlainBatchProvider struct{}

func (failingPlainBatchProvider) EmbedBatch(context.Context, []string) ([][]float32, string, error) {
	return nil, "", errors.New("fixture embedding provider unavailable")
}
func (failingPlainBatchProvider) ModelName() string { return "fixture-embedding-model" }
func (failingPlainBatchProvider) Dimensions() int   { return 3 }
func (failingPlainBatchProvider) IsAvailable() bool { return true }

func topicBatchCount(t *testing.T, metrics *observability.PrometheusMetrics, stage, outcome string) float64 {
	t.Helper()
	return scrapedMetricValue(t, metrics, `densemem_topic_maintenance_batches_total{outcome="`+outcome+`",stage="`+stage+`"}`)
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

func TestTopicMaintenanceBatchMetricRecordsStageAndOutcome(t *testing.T) {
	finalization := &contract.MaintenanceFinalizationError{BatchID: "batch-1", RunID: "run-1", Phase: "complete", Cause: errors.New("deadlock detected")}
	for _, test := range []struct {
		name         string
		assignErr    error
		finalizeErr  error
		wantOutcome  string
		otherOutcome string
	}{
		{name: "completed batch", wantOutcome: observability.TopicMaintenanceBatchOK, otherOutcome: observability.TopicMaintenanceBatchFailed},
		{name: "item failure", assignErr: errors.New("one evidence item was rejected"), wantOutcome: observability.TopicMaintenanceBatchFailed, otherOutcome: observability.TopicMaintenanceBatchOK},
		{name: "operator pause", assignErr: contract.ErrMaintenancePaused, wantOutcome: observability.TopicMaintenanceBatchInterrupted, otherOutcome: observability.TopicMaintenanceBatchFailed},
		{name: "window closed", assignErr: contract.ErrWindowClosed, wantOutcome: observability.TopicMaintenanceBatchInterrupted, otherOutcome: observability.TopicMaintenanceBatchFailed},
		{name: "shutdown", assignErr: context.Canceled, wantOutcome: observability.TopicMaintenanceBatchInterrupted, otherOutcome: observability.TopicMaintenanceBatchFailed},
		{name: "pause then finalization failure", assignErr: contract.ErrMaintenancePaused, finalizeErr: finalization, wantOutcome: observability.TopicMaintenanceBatchFailed, otherOutcome: observability.TopicMaintenanceBatchInterrupted},
	} {
		t.Run(test.name, func(t *testing.T) {
			metrics := observability.NewPrometheusMetrics()
			source := &batchCacheSource{testConfig: true}
			service := NewMaintenanceService(MaintenanceDependencies{Config: source,
				Repository: &batchMetricRepository{finalizationErr: test.finalizeErr},
				Assign: func(ctx context.Context, _ contract.MaintenanceClaim, _ domain.TopicMaintenanceConfig, _ assessment.AttemptAccounting) (contract.OrganizationResult, error) {
					require.True(t, modelprovider.CachePolicy(modelprovider.FreezePromptCache(ctx, source)).Enabled)
					return contract.OrganizationResult{}, test.assignErr
				},
			}).WithMetrics(metrics)
			claim := contract.MaintenanceClaim{ID: uuid.NewString(), Kind: "assignment", RunID: uuid.NewString(), TeamID: uuid.NewString(), LeaseUntil: time.Now().Add(time.Hour)}
			err := service.executeBatch(t.Context(), maintenanceWork{claim: claim})
			require.Equal(t, 1, source.reads)
			require.Equal(t, test.assignErr == nil && test.finalizeErr == nil, err == nil, "%v", err)
			require.Equal(t, 1.0, topicBatchCount(t, metrics, "assignment", test.wantOutcome))
			require.Equal(t, 0.0, topicBatchCount(t, metrics, "assignment", test.otherOutcome))
		})
	}
}

func TestTopicMaintenanceBatchMetricStageMatchesStageNames(t *testing.T) {
	for _, test := range []struct {
		work maintenanceWork
		want string
	}{
		{work: maintenanceWork{embedding: &contract.TopicEmbeddingBatch{}}, want: "topic_embedding"},
		{work: maintenanceWork{community: &contract.CommunityInput{}}, want: "community"},
		{work: maintenanceWork{communities: []contract.CommunityInput{{}}}, want: "community"},
		{work: maintenanceWork{claim: contract.MaintenanceClaim{Kind: "consolidation"}}, want: "consolidation"},
		{work: maintenanceWork{claim: contract.MaintenanceClaim{Kind: "equivalence"}}, want: "equivalence"},
		{work: maintenanceWork{claim: contract.MaintenanceClaim{Kind: "assignment"}}, want: "assignment"},
		{work: maintenanceWork{}, want: "assignment"},
	} {
		require.Equal(t, test.want, maintenanceWorkStage(test.work))
		require.Contains(t, maintenanceStageNames, maintenanceWorkStage(test.work))
	}
}

func TestTopicMaintenanceBatchMetricRecordsThroughScheduler(t *testing.T) {
	metrics := observability.NewPrometheusMetrics()
	turn := contract.MaintenanceTurn{
		RunID: uuid.NewString(), TeamID: uuid.NewString(), SpaceID: uuid.NewString(), LeaseToken: uuid.NewString(),
		Stage: 1, Generation: 7, LeaseUntil: time.Now().Add(time.Minute),
	}
	repository := &topicEmbeddingTurnRecorder{
		maintenancePreparationRepository: maintenancePreparationRepository{turn: turn},
		batch: contract.TopicEmbeddingBatch{
			Fence:  semanticwrite.Fence{Model: "fixture-embedding-model", Dimensions: 3, EmbeddingContractID: uuid.NewString(), SearchGenerationID: uuid.NewString(), SearchGenerationVersion: 2},
			Topics: []contract.TopicEmbeddingCandidate{{ID: uuid.NewString(), Version: 1, Text: "Topic text"}},
		},
	}
	service := NewMaintenanceService(MaintenanceDependencies{
		Repository:   repository,
		Config:       testAssignmentSettings{Enabled: true, ContextWindowTokens: 500000, MaxConcurrency: 1},
		DefaultModel: "fixture-model",
		Organizer: func(model string, contextWindowTokens int64, _ assessment.AttemptAccounting) *Service {
			return NewService(nil, assessment.NewProvider(nil, model, assessor.DefaultSemanticAssessmentLimits(), int(contextWindowTokens)))
		},
	}).WithTopicEmbeddings(repository, failingPlainBatchProvider{}, time.Second).WithMetrics(metrics)

	var output bytes.Buffer
	NewMaintenanceScheduler(service, slog.New(slog.NewJSONHandler(&output, nil))).run(t.Context())

	failed := topicBatchCount(t, metrics, "topic_embedding", observability.TopicMaintenanceBatchFailed)
	require.GreaterOrEqual(t, failed, 1.0, "the scheduler path must record each executed batch")
	require.Equal(t, 0.0, topicBatchCount(t, metrics, "topic_embedding", observability.TopicMaintenanceBatchOK))
	require.Len(t, logEvents(t, &output, "topic maintenance failed"), int(failed), "every failed batch is also logged as a failure")
}

func TestMaintenanceLockWaitsRecordsSlowWait(t *testing.T) {
	require.Nil(t, MaintenanceLockWaits(nil))
	require.Nil(t, MaintenanceLockWaits(nil, nil))

	metrics := observability.NewPrometheusMetrics()
	wait := contract.LockWait{Lock: "team", Phase: "batch_completion", Stage: "assignment", Wait: 1500 * time.Millisecond}
	metricsOnly := MaintenanceLockWaits(nil, metrics)
	require.NotNil(t, metricsOnly)
	metricsOnly(t.Context(), wait)

	var output bytes.Buffer
	MaintenanceLockWaits(slog.New(slog.NewJSONHandler(&output, nil)), metrics)(t.Context(), wait)
	require.Len(t, logEvents(t, &output, "topic maintenance lock wait"), 1)
	require.Equal(t, 2.0, scrapedMetricValue(t, metrics, `densemem_topic_maintenance_slow_lock_wait_seconds_count{lock="team"}`))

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
