package migrationapp

import (
	"bytes"
	"encoding/json"
	"log/slog"

	"context"
	"errors"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/stretchr/testify/require"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
)

type logEntry struct {
	message string
	attrs   map[string]any
}

type recordingLogger struct {
	mu      sync.Mutex
	entries []logEntry
	notify  chan struct{}
}

type contextRecordingLogger struct {
	*recordingLogger
	seen context.Context
}

func (l *contextRecordingLogger) InfoContext(ctx context.Context, message string, args ...any) {
	l.seen = ctx
	l.recordingLogger.Info(message, args...)
}

func newRecordingLogger() *recordingLogger {
	return &recordingLogger{notify: make(chan struct{}, 32)}
}

func (l *recordingLogger) Info(message string, args ...any) {
	attrs := make(map[string]any, len(args)/2)
	for index := 0; index+1 < len(args); index += 2 {
		key, ok := args[index].(string)
		if ok {
			attrs[key] = args[index+1]
		}
	}

	l.mu.Lock()
	l.entries = append(l.entries, logEntry{message: message, attrs: attrs})
	l.mu.Unlock()
	select {
	case l.notify <- struct{}{}:
	default:
	}
}

func (l *recordingLogger) Error(message string, args ...any) { l.Info(message, args...) }

func (l *recordingLogger) entriesSnapshot() []logEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]logEntry(nil), l.entries...)
}

func TestRunReportsHeartbeatAndStopsBeforeReturn(t *testing.T) {
	logger := newRecordingLogger()
	started := make(chan struct{})
	release := make(chan struct{})
	result := make(chan error, 1)

	go func() {
		result <- runWithInterval(context.Background(), nil, 5*time.Second, "up", logger, 5*time.Millisecond, func(context.Context, *gorm.DB) error {
			close(started)
			<-release
			return nil
		})
	}()

	<-started
	waitForMessage(t, logger, "evidence_only_migration_heartbeat")
	close(release)
	if err := <-result; err != nil {
		t.Fatalf("runWithInterval() error = %v", err)
	}

	before := len(logger.entriesSnapshot())
	time.Sleep(20 * time.Millisecond)
	after := len(logger.entriesSnapshot())
	if after != before {
		t.Fatalf("heartbeat logged after return: before=%d after=%d", before, after)
	}

	entries := logger.entriesSnapshot()
	if entries[0].message != "running postgres migrations" {
		t.Fatalf("first message = %q, want start message", entries[0].message)
	}
	if entries[0].attrs["direction"] != "up" {
		t.Fatalf("start direction = %v, want up", entries[0].attrs["direction"])
	}
	if entries[0].attrs["timeout_seconds"] != int64(5) {
		t.Fatalf("start timeout_seconds = %v, want 5", entries[0].attrs["timeout_seconds"])
	}
	if entries[len(entries)-1].message != "postgres migrations completed" {
		t.Fatalf("last message = %q, want completion message", entries[len(entries)-1].message)
	}
	for _, entry := range entries {
		if entry.message == "postgres migrations still running" {
			t.Fatal("unexpected generic heartbeat alongside structured progress")
		}
		if entry.message != "evidence_only_migration_heartbeat" {
			continue
		}
		if entry.attrs["migration_execution_id"] == nil || entry.attrs["migration_execution_id"] == "" {
			t.Fatal("structured heartbeat is missing its migration execution ID")
		}
	}
}

func TestRunCompletesBeforeHeartbeat(t *testing.T) {
	logger := newRecordingLogger()

	err := runWithInterval(context.Background(), nil, time.Second, "up", logger, 25*time.Millisecond, func(context.Context, *gorm.DB) error {
		return nil
	})
	if err != nil {
		t.Fatalf("runWithInterval() error = %v", err)
	}

	for _, entry := range logger.entriesSnapshot() {
		if entry.message == "evidence_only_migration_heartbeat" {
			t.Fatal("unexpected heartbeat for immediate completion")
		}
	}
}

func TestRunForwardsMigrationContextToRootLogger(t *testing.T) {
	type contextKey struct{}
	parent := context.WithValue(context.Background(), contextKey{}, "migration")
	logger := &contextRecordingLogger{recordingLogger: newRecordingLogger()}
	err := runWithInterval(parent, nil, time.Second, "up", logger, time.Hour, func(context.Context, *gorm.DB) error {
		return nil
	})
	if err != nil {
		t.Fatalf("runWithInterval() error = %v", err)
	}
	if logger.seen == nil || logger.seen.Value(contextKey{}) != "migration" {
		t.Fatalf("migration logger context = %v, want parent marker", logger.seen)
	}
}

func TestRunMigrationControlRetirementRejectsInvalidTimeout(t *testing.T) {
	err := RunMigrationControlRetirement(context.Background(), nil, -time.Second, newRecordingLogger())
	if err == nil || !strings.Contains(err.Error(), "migration timeout must not be negative") {
		t.Fatalf("RunMigrationControlRetirement() error = %v, want invalid timeout error", err)
	}
}

func TestMigrationCommandsRejectMissingDependencies(t *testing.T) {
	ctx := t.Context()
	logs := newRecordingLogger()
	require.ErrorContains(t, RunUp(ctx, nil, 0, nil), "logger is required")
	require.ErrorContains(t, runWithInterval(ctx, nil, 0, "up", logs, 0, nil), "heartbeat interval")
	require.Empty(t, logs.entriesSnapshot())
	for _, command := range []func(context.Context, *gorm.DB, time.Duration, infoLogger) error{
		RunUp, RunDown, RunMigrationControlRetirement,
	} {
		require.ErrorContains(t, command(ctx, nil, 0, logs), "database is required")
	}
	require.ErrorContains(t, RunPrivateMemoryMigration(ctx, nil, "", logs), "database is required")
	for _, entry := range logs.entriesSnapshot() {
		require.NotEqual(t, "postgres migrations completed", entry.message)
	}
}

func TestRunPropagatesMigrationError(t *testing.T) {
	logger := newRecordingLogger()
	want := context.DeadlineExceeded

	err := runWithInterval(context.Background(), nil, time.Second, "up", logger, 25*time.Millisecond, func(context.Context, *gorm.DB) error {
		return want
	})
	if err != want {
		t.Fatalf("runWithInterval() error = %v, want %v", err, want)
	}
	for _, entry := range logger.entriesSnapshot() {
		if entry.message == "postgres migrations completed" {
			t.Fatal("unexpected completion message after migration error")
		}
	}
}

func TestRunRejectsInvalidTimeout(t *testing.T) {
	err := runWithInterval(context.Background(), nil, -time.Second, "up", newRecordingLogger(), time.Millisecond, func(context.Context, *gorm.DB) error {
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "migration timeout must not be negative") {
		t.Fatalf("runWithInterval() error = %v, want invalid timeout error", err)
	}
}

func TestRunEnforcesMigrationTimeout(t *testing.T) {
	logger := newRecordingLogger()
	err := runWithInterval(context.Background(), nil, 5*time.Millisecond, "up", logger, time.Millisecond, func(ctx context.Context, _ *gorm.DB) error {
		<-ctx.Done()
		return ctx.Err()
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("runWithInterval() error = %v, want context deadline exceeded", err)
	}
}

func TestRunWithoutTimeoutPreservesProcessCancellation(t *testing.T) {
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := runWithInterval(parent, nil, 0, "up", newRecordingLogger(), time.Hour, func(ctx context.Context, _ *gorm.DB) error {
		if deadline, ok := ctx.Deadline(); ok {
			t.Fatalf("default migration context has deadline %v", deadline)
		}
		if err := ctx.Err(); err != nil {
			t.Fatalf("default migration context already canceled: %v", err)
		}
		cancel()
		<-ctx.Done()
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("migration error = %v, want process cancellation", err)
	}
}

func waitForMessage(t *testing.T, logger *recordingLogger, message string) {
	t.Helper()
	timeout := time.NewTimer(time.Second)
	defer timeout.Stop()
	for {
		for _, entry := range logger.entriesSnapshot() {
			if entry.message == message {
				return
			}
		}
		select {
		case <-logger.notify:
		case <-timeout.C:
			t.Fatalf("timed out waiting for log message %q", message)
		}
	}
}

func TestOperationLogPartitionObserverReportsReclaimedStorage(t *testing.T) {
	var output bytes.Buffer
	logger := observability.NewConsoleWithProtector(slog.LevelInfo, observability.NewCredentialProtector(), &output)
	ctx, progress := postgres.ObserveMigration(t.Context(), nil)
	defer progress.Close()
	reportOperationLogPartitionMigration(ctx, logger.ContextSlog(), postgres.OperationLogPartitionMigrationSummary{
		Phase: "completed", State: "populated", LegacyBytes: 3000, RetainedBytes: 2000, ReclaimedBytes: 3000, MaxBytes: 1500,
		BudgetOmitted: true, CopiedRows: 5,
	})
	var record map[string]any
	require.NoError(t, json.Unmarshal(output.Bytes(), &record))
	require.Equal(t, "operation_log_partition_migration_completed", record["event"])
	require.Equal(t, progress.Snapshot().ExecutionID, record["migration_execution_id"])
	require.EqualValues(t, 3000, record["reclaimed_bytes"])
	require.EqualValues(t, 500, record["overage_bytes"])
	require.Equal(t, true, record["budget_omitted_rows"])
}

func TestMigrationInterruptedPartitionObservationDoesNotInventByteCounts(t *testing.T) {
	logs := newRecordingLogger()
	reportOperationLogPartitionMigration(t.Context(), logs, postgres.OperationLogPartitionMigrationSummary{
		Phase: "failed", State: "already_partitioned", Err: context.Canceled,
	})
	entries := logs.entriesSnapshot()
	require.Len(t, entries, 1)
	require.Equal(t, "operation_log_partition_migration_failed", entries[0].message)
	for _, field := range []string{"legacy_bytes", "reclaimed_bytes", "retained_bytes", "overage_bytes"} {
		require.Contains(t, entries[0].attrs, field)
		require.Nil(t, entries[0].attrs[field])
	}
	require.Equal(t, "verify_backup_and_quiescence_then_resume", entries[0].attrs["recovery_action"])
}
