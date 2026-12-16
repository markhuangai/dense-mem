package operations

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	operationscontract "github.com/markhuangai/dense-mem/internal/operations/contract"
)

type operationLogRepoStub struct {
	appended        []domain.OperationLog
	filters         []domain.OperationLogFilter
	prunedAt        *time.Time
	appendErr       error
	probeErr        error
	probeCalls      int
	listErr         error
	pruneErr        error
	appendCalls     int
	appendDeadlines []time.Time
}

type shutdownRetryRepo struct {
	operationLogRepoStub
	failFirstAppend bool
}

type ambiguousGapRepo struct {
	operationLogRepoStub
	failFirstAppend bool
}

func (s *operationLogRepoStub) ProbeOperationLogSink(context.Context) error {
	s.probeCalls++
	return s.probeErr
}

func (s *operationLogRepoStub) AppendBatch(ctx context.Context, logs []domain.OperationLog) error {
	s.appendCalls++
	if s.appendErr != nil {
		return s.appendErr
	}
	if deadline, ok := ctx.Deadline(); ok {
		s.appendDeadlines = append(s.appendDeadlines, deadline)
	}
	s.appended = append(s.appended, logs...)
	return nil
}

func (s *shutdownRetryRepo) AppendBatch(ctx context.Context, logs []domain.OperationLog) error {
	if s.failFirstAppend {
		s.failFirstAppend = false
		return errors.New("transient shutdown append failure")
	}
	return s.operationLogRepoStub.AppendBatch(ctx, logs)
}

func (s *ambiguousGapRepo) AppendBatch(ctx context.Context, logs []domain.OperationLog) error {
	if s.failFirstAppend {
		s.failFirstAppend = false
		s.appended = append(s.appended, logs...)
		return errors.New("ambiguous commit")
	}
	return s.operationLogRepoStub.AppendBatch(ctx, logs)
}

func (s *operationLogRepoStub) List(_ context.Context, filter domain.OperationLogFilter) (*domain.OperationLogPage, error) {
	s.filters = append(s.filters, filter)
	if s.listErr != nil {
		return nil, s.listErr
	}
	return &domain.OperationLogPage{
		Items: s.appended,
		Total: int64(len(s.appended)),
	}, nil
}

func (s *operationLogRepoStub) PruneBefore(_ context.Context, cutoff time.Time) (int64, error) {
	s.prunedAt = &cutoff
	return 0, s.pruneErr
}

type operationLogRetentionStub struct {
	cfg domain.OperationLogRuntimeConfig
	err error
}

func (s operationLogRetentionStub) OperationLogRuntimeConfig(context.Context) (domain.OperationLogRuntimeConfig, error) {
	return s.cfg, s.err
}

func TestOperationLogServiceWriteFlushListAndPrune(t *testing.T) {
	ctx := context.Background()
	repo := &operationLogRepoStub{}
	retention := operationLogRetentionStub{cfg: domain.OperationLogRuntimeConfig{RetentionDays: 7}}
	svc := NewOperationLogService(repo, retention)
	teamID := uuid.New()
	profileID := uuid.New()

	require.NoError(t, svc.WriteLog(ctx, observability.LogRecord{
		Severity:      " warn ",
		Message:       "dream cycle completed",
		Source:        "scheduler",
		TeamID:        teamID.String(),
		ProfileID:     profileID.String(),
		CorrelationID: "corr-1",
		Error:         "boom",
		Attrs:         map[string]any{"phase": "dream"},
	}))

	require.NoError(t, svc.Flush(ctx))
	require.Len(t, repo.appended, 1)
	got := repo.appended[0]
	assert.False(t, got.Timestamp.IsZero())
	assert.Equal(t, "WARN", got.Severity)
	assert.Equal(t, 30, got.SeverityRank)
	assert.Equal(t, "dream cycle completed", got.Message)
	assert.Equal(t, "scheduler", got.Source)
	require.NotNil(t, got.TeamID)
	require.NotNil(t, got.ProfileID)
	assert.Equal(t, teamID, *got.TeamID)
	assert.Equal(t, profileID, *got.ProfileID)
	assert.Equal(t, "corr-1", got.CorrelationID)
	assert.Equal(t, "boom", got.Error)
	assert.Equal(t, "dream", got.Attrs["phase"])

	page, err := svc.ListOperationLogs(ctx, domain.OperationLogFilter{Limit: 5, Severity: "WARN"})
	require.NoError(t, err)
	assert.Equal(t, int64(1), page.Total)
	require.Len(t, repo.filters, 1)
	assert.Equal(t, 5, repo.filters[0].Limit)
	assert.Equal(t, "WARN", repo.filters[0].Severity)

	before := time.Now().UTC().AddDate(0, 0, -7).Add(-time.Second)
	require.NoError(t, svc.Prune(ctx))
	require.NotNil(t, repo.prunedAt)
	after := time.Now().UTC().AddDate(0, 0, -7).Add(time.Second)
	assert.True(t, repo.prunedAt.After(before), "cutoff %s should be after %s", repo.prunedAt, before)
	assert.True(t, repo.prunedAt.Before(after), "cutoff %s should be before %s", repo.prunedAt, after)
}

func TestOperationLogServiceBatchesAndPropagatesErrors(t *testing.T) {
	ctx := context.Background()
	repo := &operationLogRepoStub{}
	svc := NewOperationLogService(repo, nil)
	for i := 0; i < operationLogBatchSize+1; i++ {
		require.NoError(t, svc.WriteLog(ctx, observability.LogRecord{
			Severity: "debug",
			Message:  "queued",
		}))
	}
	require.NoError(t, svc.Flush(ctx))
	assert.Equal(t, 2, repo.appendCalls)
	assert.Len(t, repo.appended, operationLogBatchSize+1)
	assert.Equal(t, "DEBUG", repo.appended[0].Severity)
	assert.Equal(t, 10, repo.appended[0].SeverityRank)

	repo = &operationLogRepoStub{appendErr: errors.New("append failed")}
	svc = NewOperationLogService(repo, nil)
	require.NoError(t, svc.WriteLog(ctx, observability.LogRecord{Severity: "error", Message: "queued"}))
	require.ErrorContains(t, svc.Flush(ctx), "append failed")
	assert.Empty(t, repo.appended)
	repo.appendErr = nil
	time.Sleep(operationLogRetryInterval)
	require.NoError(t, svc.Flush(ctx))
	require.Len(t, repo.appended, 1)
	assert.Equal(t, "queued", repo.appended[0].Message)

	repo = &operationLogRepoStub{listErr: errors.New("list failed")}
	svc = NewOperationLogService(repo, nil)
	_, err := svc.ListOperationLogs(ctx, domain.OperationLogFilter{})
	require.ErrorContains(t, err, "list failed")

	repo = &operationLogRepoStub{pruneErr: errors.New("prune failed")}
	svc = NewOperationLogService(repo, operationLogRetentionStub{err: errors.New("config unavailable")})
	require.ErrorContains(t, svc.Prune(ctx), "config unavailable")
	require.Nil(t, repo.prunedAt)
}

func TestOperationLogPersistedReadKeepsFlushFailureVisible(t *testing.T) {
	ctx := context.Background()
	repo := &operationLogRepoStub{}
	service := NewOperationLogService(repo, nil)
	require.NoError(t, service.WriteLog(ctx, observability.LogRecord{Severity: "INFO", Message: "saved"}))
	require.NoError(t, service.Flush(ctx))
	repo.appendErr = errors.New("writer unavailable")
	require.NoError(t, service.WriteLog(ctx, observability.LogRecord{Severity: "ERROR", Message: "pending"}))
	page, err := service.ListOperationLogs(ctx, domain.OperationLogFilter{AllowPersisted: true})
	require.NoError(t, err)
	require.True(t, page.RecentEventsMayBeMissing)
	require.Len(t, page.Items, 1)
	require.Equal(t, "saved", page.Items[0].Message)
	repo.listErr = errors.New("reader unavailable")
	_, err = service.ListOperationLogs(ctx, domain.OperationLogFilter{AllowPersisted: true})
	require.ErrorContains(t, err, "reader unavailable")
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = service.ListOperationLogs(cancelled, domain.OperationLogFilter{AllowPersisted: true})
	require.Error(t, err)
	repo.listErr = nil
	repo.appendErr = nil
	time.Sleep(operationLogRetryInterval)
	page, err = service.ListOperationLogs(ctx, domain.OperationLogFilter{AllowPersisted: true})
	require.NoError(t, err)
	require.False(t, page.RecentEventsMayBeMissing)
	require.Len(t, page.Items, 2)
}

func TestOperationLogServiceReportsQueueBackpressure(t *testing.T) {
	ctx := context.Background()
	svc := NewOperationLogService(&operationLogRepoStub{}, nil)
	for i := 0; i < operationLogQueueSize; i++ {
		require.NoError(t, svc.WriteLog(ctx, observability.LogRecord{Message: "queued"}))
	}

	err := svc.WriteLog(ctx, observability.LogRecord{Message: "overflow"})

	require.ErrorIs(t, err, ErrOperationLogQueueFull)
}

func TestOperationLogServiceLifecycleAndUnavailableBranches(t *testing.T) {
	ctx := context.Background()
	var nilSvc *OperationLogServiceImpl
	require.NoError(t, nilSvc.WriteLog(ctx, observability.LogRecord{}))
	require.NoError(t, nilSvc.Flush(ctx))
	require.NoError(t, nilSvc.Prune(ctx))
	require.NoError(t, nilSvc.Shutdown(ctx))
	_, err := nilSvc.ListOperationLogs(ctx, domain.OperationLogFilter{})
	require.ErrorContains(t, err, "unavailable")

	svc := NewOperationLogService(nil, nil)
	require.NoError(t, svc.WriteLog(ctx, observability.LogRecord{TeamID: "not-a-uuid", ProfileID: " "}))
	require.NoError(t, svc.Flush(ctx))
	require.NoError(t, svc.Prune(ctx))
	svc.Start(ctx)
	require.NoError(t, svc.Shutdown(ctx))

	repo := &operationLogRepoStub{}
	svc = NewOperationLogService(repo, operationLogRetentionStub{cfg: domain.OperationLogRuntimeConfig{RetentionDays: 1}})
	svc.Start(ctx)
	svc.Start(ctx)
	require.NoError(t, svc.WriteLog(ctx, observability.LogRecord{Message: "started"}))
	require.NoError(t, svc.Shutdown(ctx))
	require.Len(t, repo.appended, 1)
	require.NotEmpty(t, repo.appendDeadlines)
	assert.WithinDuration(t, time.Now().UTC().Add(operationLogShutdownFlushTimeout), repo.appendDeadlines[0], time.Second)
}

func TestOperationLogServiceRetainsFailedBatchUntilRetrySucceeds(t *testing.T) {
	repo := &operationLogRepoStub{appendErr: errors.New("append failed")}
	svc := NewOperationLogService(repo, nil)
	require.NoError(t, svc.WriteLog(context.Background(), observability.LogRecord{Message: "retry"}))
	require.Error(t, svc.Flush(context.Background()))
	require.Error(t, svc.Flush(context.Background()))
	repo.appendErr = nil
	time.Sleep(operationLogRetryInterval)
	require.NoError(t, svc.Flush(context.Background()))
	require.Len(t, repo.appended, 1)
}

func TestOperationLogServiceShutdownDoesNotMarkRecoveredBatchAsDropped(t *testing.T) {
	repo := &shutdownRetryRepo{failFirstAppend: true}
	svc := NewOperationLogService(repo, nil)
	svc.Start(context.Background())
	require.NoError(t, svc.WriteLog(context.Background(), observability.LogRecord{Message: "shutdown retry", Contextual: true}))

	require.NoError(t, svc.Shutdown(context.Background()))
	require.Len(t, repo.appended, 1)
	assert.Equal(t, "shutdown retry", repo.appended[0].Message)
	assert.Zero(t, svc.DroppedEvents())
	for _, entry := range repo.appended {
		assert.NotEqual(t, "operation log gap recovered", entry.Message)
	}
}

func TestOperationLogServiceShutdownDropsRetainedBatchAfterFinalFailure(t *testing.T) {
	repo := &operationLogRepoStub{appendErr: errors.New("persistent shutdown append failure")}
	svc := NewOperationLogService(repo, nil)
	svc.Start(context.Background())
	require.NoError(t, svc.WriteLog(context.Background(), observability.LogRecord{Message: "shutdown drop", Contextual: true}))

	require.Error(t, svc.Shutdown(context.Background()))
	assert.EqualValues(t, 1, svc.DroppedEvents())
	assert.Empty(t, repo.appended)
}

func TestOperationLogServiceTriggersFlushAtBatchCapacity(t *testing.T) {
	svc := NewOperationLogService(&operationLogRepoStub{}, nil)
	for i := 0; i < operationLogBatchSize; i++ {
		require.NoError(t, svc.WriteLog(context.Background(), observability.LogRecord{Message: "capacity"}))
	}
	select {
	case <-svc.flushRequests:
	default:
		t.Fatal("batch capacity did not request an immediate flush")
	}
}

func TestOperationLogServiceContextualAdmissionHonorsCancellation(t *testing.T) {
	svc := NewOperationLogService(&operationLogRepoStub{}, nil)
	for i := 0; i < operationLogQueueSize; i++ {
		require.NoError(t, svc.WriteLog(context.Background(), observability.LogRecord{Message: "queued"}))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := svc.WriteLog(ctx, observability.LogRecord{Message: "canceled", Contextual: true})
	require.ErrorIs(t, err, ErrOperationLogAdmissionCanceled)
	assert.EqualValues(t, 1, svc.DroppedEvents())
}

func TestOperationLogServiceBoundsServiceAddedCallerMetadata(t *testing.T) {
	repo := &operationLogRepoStub{}
	svc := NewOperationLogService(repo, nil)
	teamID, profileID := uuid.New(), uuid.New()
	attrs := map[string]any{
		"ordinary":        strings.Repeat("x", observability.MaxOperationMetadataBytes*2),
		"team_id":         teamID.String(),
		"profile_id":      profileID.String(),
		"caller_function": "forged.Function",
	}
	require.NoError(t, svc.WriteLog(context.Background(), observability.LogRecord{
		Message: "bounded", TeamID: teamID.String(), ProfileID: profileID.String(), Function: "producer.Function", Attrs: attrs,
	}))
	require.NoError(t, svc.Flush(context.Background()))
	require.Len(t, repo.appended, 1)
	encoded, err := json.Marshal(repo.appended[0].Attrs)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(encoded), observability.MaxOperationMetadataBytes)
	assert.Equal(t, teamID, *repo.appended[0].TeamID)
	assert.Equal(t, profileID, *repo.appended[0].ProfileID)
	assert.Equal(t, "producer.Function", repo.appended[0].Attrs["caller_function"])
	assert.Equal(t, "forged.Function", attrs["caller_function"], "the service must not mutate the caller's metadata")
}

func TestDefaultSlogBridgeRetainsNonblockingLegacyAdmission(t *testing.T) {
	svc := NewOperationLogService(&operationLogRepoStub{}, nil)
	root := observability.New(observability.LevelTrace)
	require.NoError(t, root.AttachSink(svc))
	for i := 0; i < operationLogQueueSize; i++ {
		require.NoError(t, svc.WriteLog(context.Background(), observability.LogRecord{Message: "queued"}))
	}
	started := time.Now()
	root.Slog().Info("legacy overflow")
	assert.Less(t, time.Since(started), 250*time.Millisecond)
	assert.EqualValues(t, 1, svc.DroppedEvents())
}

func TestOperationLogServiceReadinessRecoversAfterPersistenceFailure(t *testing.T) {
	repo := &operationLogRepoStub{appendErr: errors.New("database unavailable")}
	svc := NewOperationLogService(repo, nil)
	require.NoError(t, svc.WriteLog(context.Background(), observability.LogRecord{Message: "pending"}))
	require.ErrorIs(t, svc.CheckReadiness(context.Background()), ErrOperationLogSinkUnavailable)
	repo.appendErr = nil
	time.Sleep(operationLogRetryInterval)
	require.NoError(t, svc.CheckReadiness(context.Background()))
	require.Len(t, repo.appended, 1)
	assert.NotEqual(t, uuid.Nil, repo.appended[0].ID)
	assert.Equal(t, 1, repo.probeCalls)
	repo.probeErr = errors.New("sink outage")
	require.ErrorIs(t, svc.CheckReadiness(context.Background()), ErrOperationLogSinkUnavailable)
	repo.probeErr = nil
	time.Sleep(operationLogRetryInterval)
	require.NoError(t, svc.CheckReadiness(context.Background()))
}

func TestOperationLogServiceReadinessProbeUsesDirectPingWhenInfoIsFiltered(t *testing.T) {
	for _, level := range []slog.Level{observability.LevelTrace, slog.LevelInfo, slog.LevelError} {
		t.Run(level.String(), func(t *testing.T) {
			repo := &operationLogRepoStub{probeErr: errors.New("rejected insert")}
			svc := NewOperationLogService(repo, nil)
			svc.SetMinimumLevel(level)
			require.ErrorIs(t, svc.CheckReadiness(t.Context()), ErrOperationLogSinkUnavailable)
			repo.probeErr = nil
			time.Sleep(operationLogRetryInterval)
			require.NoError(t, svc.CheckReadiness(t.Context()))
			assert.Equal(t, 2, repo.probeCalls)
			assert.Empty(t, repo.appended)
		})
	}
}

func TestOperationLogServicePersistsGapRecoveryMarker(t *testing.T) {
	repo := &operationLogRepoStub{}
	svc := NewOperationLogService(repo, nil)
	for i := 0; i < operationLogQueueSize; i++ {
		require.NoError(t, svc.WriteLog(context.Background(), observability.LogRecord{Message: "queued"}))
	}
	require.ErrorIs(t, svc.WriteLog(context.Background(), observability.LogRecord{Message: "overflow"}), ErrOperationLogQueueFull)
	require.NoError(t, svc.Flush(context.Background()))
	found := false
	for _, entry := range repo.appended {
		if entry.Message == "operation log gap recovered" {
			found = true
			assert.EqualValues(t, 1, entry.Attrs["dropped_events"])
		}
	}
	assert.True(t, found)
	require.NoError(t, svc.CheckReadiness(context.Background()))
}

func TestOperationLogServiceGapRecoveryUsesEnabledSeverity(t *testing.T) {
	repo := &operationLogRepoStub{}
	svc := NewOperationLogService(repo, nil)
	svc.SetMinimumLevel(slog.LevelError)
	for i := 0; i < operationLogQueueSize; i++ {
		require.NoError(t, svc.WriteLog(context.Background(), observability.LogRecord{Message: "queued"}))
	}
	require.ErrorIs(t, svc.WriteLog(context.Background(), observability.LogRecord{Message: "overflow"}), ErrOperationLogQueueFull)
	require.NoError(t, svc.Flush(context.Background()))
	for _, entry := range repo.appended {
		if entry.Message == "operation log gap recovered" {
			assert.Equal(t, "ERROR", entry.Severity)
			assert.Equal(t, 40, entry.SeverityRank)
			return
		}
	}
	t.Fatal("missing recovery marker")
}

func TestOperationLogServiceRetriesFailedGapRecoveryMarkerWithoutNewTraffic(t *testing.T) {
	repo := &operationLogRepoStub{appendErr: errors.New("sink unavailable")}
	svc := NewOperationLogService(repo, nil)
	for i := 0; i < operationLogQueueSize; i++ {
		require.NoError(t, svc.WriteLog(context.Background(), observability.LogRecord{Message: "queued"}))
	}
	require.ErrorIs(t, svc.WriteLog(context.Background(), observability.LogRecord{Message: "overflow"}), ErrOperationLogQueueFull)
	require.Error(t, svc.Flush(context.Background()))
	repo.appendErr = nil
	time.Sleep(operationLogRetryInterval)
	require.NoError(t, svc.Flush(context.Background()))
	var markers []domain.OperationLog
	for _, entry := range repo.appended {
		if entry.Message == "operation log gap recovered" {
			markers = append(markers, entry)
		}
	}
	require.Len(t, markers, 1)
	assert.EqualValues(t, 1, markers[0].Attrs["dropped_events"])
}

func TestOperationLogServicePreservesAmbiguousGapMarkerCount(t *testing.T) {
	repo := &ambiguousGapRepo{failFirstAppend: true}
	svc := NewOperationLogService(repo, nil)
	svc.markGapCount(1)
	require.Error(t, svc.Flush(context.Background()))
	svc.markGapCount(2)
	time.Sleep(operationLogRetryInterval)
	require.NoError(t, svc.Flush(context.Background()))
	require.Len(t, repo.appended, 2)
	assert.EqualValues(t, 1, repo.appended[0].Attrs["dropped_events"])
	assert.EqualValues(t, 1, repo.appended[1].Attrs["dropped_events"])
	assert.EqualValues(t, 2, svc.gapPending)

	require.NoError(t, svc.Flush(context.Background()))
	require.Len(t, repo.appended, 3)
	assert.EqualValues(t, 2, repo.appended[2].Attrs["dropped_events"])
}

func TestOperationLogServiceSeverityAndContextualAdmission(t *testing.T) {
	for _, test := range []struct {
		severity string
		want     int
	}{
		{severity: "fatal", want: 50},
		{severity: "error", want: 40},
		{severity: "warn", want: 30},
		{severity: "debug", want: 10},
		{severity: "trace", want: 0},
		{severity: "info", want: 20},
	} {
		assert.Equal(t, test.want, operationLogSeverityRank(test.severity))
	}

	repo := &operationLogRepoStub{}
	svc := NewOperationLogService(repo, nil)
	var nilCtx context.Context
	require.NoError(t, svc.WriteLog(nilCtx, observability.LogRecord{Message: "contextual", Contextual: true}))
	require.NoError(t, svc.Flush(nilCtx))
	require.Len(t, repo.appended, 1)

	var nilSvc *OperationLogServiceImpl
	assert.Zero(t, nilSvc.DroppedEvents())
	svc.markGapCount(0)
	require.NoError(t, svc.Shutdown(nilCtx))
	assert.ErrorIs(t, svc.WriteLog(context.Background(), observability.LogRecord{}), ErrOperationLogShutdown)
}

func TestParseLogUUIDBoundsInvalidAndValidValues(t *testing.T) {
	assert.Nil(t, parseLogUUID(""))
	assert.Nil(t, parseLogUUID("not-a-uuid"))
	want := uuid.New()
	got := parseLogUUID("  " + want.String() + " ")
	require.NotNil(t, got)
	assert.Equal(t, want, *got)
}

func TestOperationLogContextualWriterBoundsQueueAdmissionAndShutdownClosesAdmission(t *testing.T) {
	svc := NewOperationLogService(&operationLogRepoStub{}, nil)
	for i := 0; i < operationLogQueueSize; i++ {
		require.NoError(t, svc.WriteLog(context.Background(), observability.LogRecord{Message: "queued"}))
	}

	started := time.Now()
	require.ErrorIs(t, svc.WriteLog(context.Background(), observability.LogRecord{Message: "bounded", Contextual: true}), ErrOperationLogQueueFull)
	assert.Less(t, time.Since(started), 250*time.Millisecond)
	assert.EqualValues(t, 1, svc.DroppedEvents())

	repo := &operationLogRepoStub{}
	svc = NewOperationLogService(repo, nil)
	for i := 0; i < operationLogQueueSize; i++ {
		require.NoError(t, svc.WriteLog(context.Background(), observability.LogRecord{Message: "queued"}))
	}
	require.NoError(t, svc.Shutdown(context.Background()))
	require.ErrorIs(t, svc.WriteLog(context.Background(), observability.LogRecord{Message: "shutdown", Contextual: true}), ErrOperationLogShutdown)
	assert.Len(t, repo.appended, operationLogQueueSize)
}

type sinkVisibilityRecord struct {
	level      slog.Level
	message    string
	suppressed bool
	attrs      map[string]any
}

type sinkVisibilityHandler struct {
	records *[]sinkVisibilityRecord
}

func (h sinkVisibilityHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h sinkVisibilityHandler) Handle(ctx context.Context, record slog.Record) error {
	attrs := map[string]any{}
	record.Attrs(func(attr slog.Attr) bool {
		attrs[attr.Key] = attr.Value.Any()
		return true
	})
	*h.records = append(*h.records, sinkVisibilityRecord{level: record.Level, message: record.Message, suppressed: observability.SinkSuppressed(ctx), attrs: attrs})
	return nil
}
func (h sinkVisibilityHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h sinkVisibilityHandler) WithGroup(string) slog.Handler      { return h }

func TestOperationLogServiceLogsPersistFailureEpisodeOnce(t *testing.T) {
	var records []sinkVisibilityRecord
	repo := &operationLogRepoStub{appendErr: errors.New("append failed")}
	svc := NewOperationLogService(repo, nil)
	svc.SetPruneLogger(slog.New(sinkVisibilityHandler{records: &records}))
	events := func(message string) []sinkVisibilityRecord {
		var found []sinkVisibilityRecord
		for _, record := range records {
			if record.message == message {
				found = append(found, record)
			}
		}
		return found
	}
	ctx := context.Background()
	require.NoError(t, svc.WriteLog(ctx, observability.LogRecord{Message: "retry"}))
	require.Error(t, svc.Flush(ctx))
	time.Sleep(operationLogRetryInterval)
	require.Error(t, svc.Flush(ctx))
	failed := events("operation_log_persist_failed")
	require.Len(t, failed, 1, "one failure episode is reported once")
	require.Equal(t, slog.LevelWarn, failed[0].level)
	require.Contains(t, failed[0].attrs["error"].(error).Error(), "append failed")
	require.EqualValues(t, 1, failed[0].attrs["batch_size"])
	require.EqualValues(t, 1, failed[0].attrs["retained_rows"])
	require.Contains(t, failed[0].attrs, "queued")
	require.EqualValues(t, operationLogRetryInterval.Milliseconds(), failed[0].attrs["retry_after_ms"])
	require.Empty(t, events("operation_log_persist_recovered"))

	repo.appendErr = nil
	time.Sleep(operationLogRetryInterval)
	require.NoError(t, svc.Flush(ctx))
	require.NoError(t, svc.Flush(ctx))
	recovered := events("operation_log_persist_recovered")
	require.Len(t, recovered, 1)
	require.Equal(t, slog.LevelInfo, recovered[0].level)
	require.GreaterOrEqual(t, recovered[0].attrs["failure_duration_ms"], int64(operationLogRetryInterval.Milliseconds()))

	for range operationLogQueueSize {
		require.NoError(t, svc.WriteLog(ctx, observability.LogRecord{Message: "queued"}))
	}
	require.ErrorIs(t, svc.WriteLog(ctx, observability.LogRecord{Message: "overflow"}), ErrOperationLogQueueFull)
	require.ErrorIs(t, svc.WriteLog(ctx, observability.LogRecord{Message: "overflow"}), ErrOperationLogQueueFull)
	dropped := events("operation_log_events_dropped")
	require.Len(t, dropped, 1, "one drop episode is reported once")
	require.Equal(t, slog.LevelWarn, dropped[0].level)
	require.Equal(t, "queue_full", dropped[0].attrs["reason"])
	require.NoError(t, svc.Flush(ctx))
	gap := events("operation_log_gap_recovered")
	require.Len(t, gap, 1)
	require.EqualValues(t, 2, gap[0].attrs["dropped_events"])
	require.Equal(t, true, gap[0].attrs["drop_episode_closed"])

	for range operationLogQueueSize {
		require.NoError(t, svc.WriteLog(ctx, observability.LogRecord{Message: "queued"}))
	}
	require.ErrorIs(t, svc.WriteLog(ctx, observability.LogRecord{Message: "overflow"}), ErrOperationLogQueueFull)
	require.Len(t, events("operation_log_events_dropped"), 2, "a new drop after recovery starts a new episode")
	for _, record := range records {
		require.True(t, record.suppressed, "%s must not queue back into the sink", record.message)
	}
}

type recordingOperationSink struct{ records []observability.LogRecord }

func (s *recordingOperationSink) WriteLog(_ context.Context, record observability.LogRecord) error {
	s.records = append(s.records, record)
	return nil
}

// TestOperationLogServiceSinkEventsStayOnProtectedConsole runs the sink
// episode events through the real root logger at INFO: they reach the console
// as JSON with configured credentials protected, and never the sink.
func TestOperationLogServiceSinkEventsStayOnProtectedConsole(t *testing.T) {
	const secret = "synthetic-sink-credential"
	var console strings.Builder
	root := observability.NewConsoleWithProtector(slog.LevelInfo, observability.NewCredentialProtector(secret), &console)
	sink := &recordingOperationSink{}
	require.NoError(t, root.AttachSink(sink))
	repo := &operationLogRepoStub{appendErr: errors.New("append failed for " + secret)}
	svc := NewOperationLogService(repo, nil)
	svc.SetPruneLogger(root.Slog())
	require.NoError(t, svc.WriteLog(context.Background(), observability.LogRecord{Message: "retry"}))
	require.Error(t, svc.Flush(context.Background()))
	repo.appendErr = nil
	time.Sleep(operationLogRetryInterval)
	require.NoError(t, svc.Flush(context.Background()))

	require.Empty(t, sink.records, "sink episode events must not queue back into the sink")
	require.NotContains(t, console.String(), secret)
	var messages []string
	for _, line := range strings.Split(strings.TrimSpace(console.String()), "\n") {
		var fields map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &fields))
		messages = append(messages, fields["msg"].(string))
	}
	require.Equal(t, []string{"operation_log_persist_failed", "operation_log_persist_recovered"}, messages)
}

type budgetRepositoryFixture struct {
	operationLogRepoStub
	usage                 operationscontract.OperationLogStorageUsage
	measures, maintenance int
	pending               bool
	reclaimThreshold      int64
}

func (r *budgetRepositoryFixture) MeasureOperationLogStorage(context.Context) (operationscontract.OperationLogStorageUsage, error) {
	r.measures++
	return r.usage, nil
}

func (r *budgetRepositoryFixture) MaintainOperationLogPartitions(_ context.Context, _ int, threshold int64) (operationscontract.OperationLogPartitionMaintenanceResult, error) {
	r.maintenance++
	r.reclaimThreshold = threshold
	return operationscontract.OperationLogPartitionMaintenanceResult{
		OperationLogStorageUsage: r.usage, LockAcquired: true, RetentionPending: r.pending,
	}, nil
}

func TestOperationLogBudgetChecksSharedFlushAndRecoversWithHysteresis(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelError, observability.LevelFatal} {
		t.Run(level.String(), func(t *testing.T) {
			ctx := t.Context()
			const limit = int64(domain.DefaultOperationLogMaxMiB) << 20
			repo := &budgetRepositoryFixture{}
			svc := NewOperationLogService(repo, nil)
			svc.SetMinimumLevel(level)
			var console strings.Builder
			root := observability.NewConsoleWithProtector(level, observability.NewCredentialProtector(), &console)
			svc.SetPruneLogger(root.ContextSlog())
			svc.MaintainAtStartup(ctx)
			require.Equal(t, 1, repo.maintenance)
			repo.usage.TotalBytes = limit
			for batch := 0; batch < operationLogBudgetBatches; batch++ {
				require.NoError(t, svc.WriteLog(ctx, observability.LogRecord{Message: "burst"}))
				_, err := svc.ListOperationLogs(ctx, domain.OperationLogFilter{})
				require.NoError(t, err)
				if batch < operationLogBudgetBatches-1 {
					require.Zero(t, repo.measures)
				}
			}
			require.Equal(t, 1, repo.measures)
			require.Equal(t, 2, repo.maintenance)
			require.ErrorIs(t, svc.WriteLog(ctx, observability.LogRecord{Message: "shed"}), ErrOperationLogStorageBudget)
			require.NoError(t, svc.CheckReadiness(ctx))
			require.Len(t, repo.appended, operationLogBudgetBatches+1)
			first := repo.appended[operationLogBudgetBatches]
			require.Equal(t, "operation_log_storage_budget_exceeded", first.Message)

			repo.usage.TotalBytes = limit * 96 / 100
			svc.budgetChecked = time.Now().Add(-operationLogBudgetInterval)
			page, err := svc.ListOperationLogs(ctx, domain.OperationLogFilter{})
			require.NoError(t, err)
			require.True(t, page.RecentEventsMayBeMissing)
			require.Len(t, repo.appended, operationLogBudgetBatches+1)
			require.Equal(t, 3, repo.maintenance)
			require.Equal(t, limit*95/100+1, repo.reclaimThreshold)
			repo.usage.TotalBytes = limit * 95 / 100
			svc.budgetChecked = time.Now().Add(-operationLogBudgetInterval)
			page, err = svc.ListOperationLogs(ctx, domain.OperationLogFilter{})
			require.NoError(t, err)
			require.False(t, page.RecentEventsMayBeMissing)
			require.Len(t, repo.appended, operationLogBudgetBatches+2)
			recovery := repo.appended[operationLogBudgetBatches+1]
			require.Equal(t, "operation_log_gap_recovered", recovery.Message)
			require.EqualValues(t, 1, recovery.Attrs["dropped_events"])
			require.Equal(t, first.Severity, recovery.Severity)
			require.Equal(t, 1, strings.Count(console.String(), `"msg":"operation_log_storage_budget_exceeded"`))
			require.Equal(t, 1, strings.Count(console.String(), `"msg":"operation_log_gap_recovered"`))
			if level == observability.LevelFatal {
				require.Equal(t, "FATAL", recovery.Severity)
			} else {
				require.Equal(t, "ERROR", recovery.Severity)
			}
		})
	}
}

func TestOperationLogBudgetRefreshesPartitionsAtUTCRollover(t *testing.T) {
	ctx := t.Context()
	repo := &budgetRepositoryFixture{pending: true}
	svc := NewOperationLogService(repo, nil)
	svc.budgetChecked = time.Now().UTC().Truncate(24 * time.Hour).Add(-operationLogBudgetInterval)
	require.NoError(t, svc.Flush(ctx))
	require.Equal(t, 1, repo.measures)
	require.Equal(t, 1, repo.maintenance)
	require.True(t, svc.retentionPending)
	repo.pending = false
	svc.budgetChecked = time.Now().Add(-operationLogBudgetInterval)
	require.NoError(t, svc.Flush(ctx))
	require.Equal(t, 2, repo.maintenance)
	require.False(t, svc.retentionPending)
}

func TestOperationLogBudgetRejectsUnavailableThreshold(t *testing.T) {
	repo := &budgetRepositoryFixture{}
	svc := NewOperationLogService(repo, operationLogRetentionStub{cfg: domain.OperationLogRuntimeConfig{RetentionDays: 30}})
	require.ErrorContains(t, svc.Prune(t.Context()), "storage threshold must be positive")
	require.Zero(t, repo.maintenance)
}

type operationLogDeadlineConfig func(context.Context) (domain.OperationLogRuntimeConfig, error)

func (load operationLogDeadlineConfig) OperationLogRuntimeConfig(ctx context.Context) (domain.OperationLogRuntimeConfig, error) {
	return load(ctx)
}

func TestOperationLogMaintenanceBoundsConfigLoad(t *testing.T) {
	repo := &budgetRepositoryFixture{}
	reads := 0
	svc := NewOperationLogService(repo, operationLogDeadlineConfig(func(ctx context.Context) (domain.OperationLogRuntimeConfig, error) {
		reads++
		deadline, bounded := ctx.Deadline()
		require.True(t, bounded)
		require.LessOrEqual(t, time.Until(deadline), operationLogPersistTimeout)
		return domain.OperationLogRuntimeConfig{}, context.DeadlineExceeded
	}))
	require.ErrorIs(t, svc.Prune(t.Context()), context.DeadlineExceeded)
	svc.budgetChecked = time.Now().Add(-operationLogBudgetInterval)
	require.NoError(t, svc.CheckReadiness(t.Context()))
	require.Equal(t, 2, reads)
	require.Zero(t, repo.measures)
	require.Zero(t, repo.maintenance)
}

type keywordReadFixture struct {
	id uuid.UUID
	operationLogRepoStub
	wait      bool
	remaining time.Duration
}

func (r *keywordReadFixture) List(ctx context.Context, _ domain.OperationLogFilter) (*domain.OperationLogPage, error) {
	if deadline, ok := ctx.Deadline(); ok {
		r.remaining = time.Until(deadline)
	}
	if r.wait {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &domain.OperationLogPage{Items: []domain.OperationLog{{ID: r.id}}, Total: 1}, nil
}

func TestOperationLogKeywordRead(t *testing.T) {
	repo := &keywordReadFixture{id: uuid.New()}
	svc := NewOperationLogService(repo, nil)
	var console strings.Builder
	root := observability.NewConsoleWithProtector(slog.LevelDebug, observability.NewCredentialProtector("synthetic-query"), &console)
	sink := &recordingOperationSink{}
	require.NoError(t, root.AttachSink(sink))
	svc.SetPruneLogger(root.Slog())
	_, err := svc.ListOperationLogs(context.Background(), domain.OperationLogFilter{Event: "exact"})
	require.NoError(t, err)
	require.Zero(t, repo.remaining)
	team, from := uuid.New(), time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	filter := domain.OperationLogFilter{Message: "partial synthetic-query", TeamID: &team, From: &from}
	_, err = svc.ListOperationLogs(context.Background(), filter)
	require.NoError(t, err)
	require.Contains(t, console.String(), team.String())
	require.Contains(t, console.String(), from.Format(time.RFC3339))
	require.Contains(t, console.String(), repo.id.String())
	require.Positive(t, repo.remaining)
	require.LessOrEqual(t, repo.remaining, 5*time.Second)
	repo.wait = true
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err = svc.ListOperationLogs(ctx, filter)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	_, err = svc.ListOperationLogs(context.Background(), filter)
	require.ErrorIs(t, err, ErrOperationLogSearchTimeout)
	require.Empty(t, sink.records)
	require.NotContains(t, console.String(), "synthetic-query")
	var info strings.Builder
	quiet := observability.NewConsoleWithProtector(slog.LevelInfo, observability.NewCredentialProtector("synthetic-query"), &info)
	require.NoError(t, quiet.AttachSink(sink))
	svc.SetPruneLogger(quiet.Slog())
	repo.wait = false
	_, err = svc.ListOperationLogs(context.Background(), filter)
	require.NoError(t, err)
	require.NotContains(t, info.String(), "operation_log_search")
	require.Empty(t, sink.records)
	for _, term := range []string{"operation_log_search", "partial", "success", "cancelled", "timeout"} {
		require.Contains(t, console.String(), term)
	}
}
