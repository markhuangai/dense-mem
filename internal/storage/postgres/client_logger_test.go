package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/markhuangai/dense-mem/internal/observability"
)

type gormParamsFilter interface {
	ParamsFilter(context.Context, string, ...interface{}) (string, []interface{})
}

func TestGORMLoggerOmitsBoundParameters(t *testing.T) {
	logger := newGORMLogger(&bytes.Buffer{})
	filter, ok := logger.(gormParamsFilter)
	if !ok {
		t.Fatal("GORM logger does not expose parameter filtering")
	}

	const query = "SELECT status FROM teams WHERE id = $1"
	filteredQuery, params := filter.ParamsFilter(context.Background(), query, "team-private-value")
	if filteredQuery != query {
		t.Fatalf("filtered query = %q, want %q", filteredQuery, query)
	}
	if len(params) != 0 {
		t.Fatalf("filtered parameters = %#v, want none", params)
	}
}

func TestGORMLoggerSanitizesTraceErrors(t *testing.T) {
	var output bytes.Buffer
	logger := newGORMLogger(&output)
	logger.Trace(
		context.Background(),
		time.Now(),
		func() (string, int64) {
			return "INSERT INTO teams (id) VALUES ($1)", -1
		},
		&pgconn.PgError{Code: "23505", Message: "private database detail"},
	)

	logged := output.String()
	if strings.Contains(logged, "private database detail") {
		t.Fatalf("trace log contains raw database error: %q", logged)
	}
	if !strings.Contains(logged, "SQLSTATE 23505") {
		t.Fatalf("trace log omits bounded SQLSTATE: %q", logged)
	}
}

func TestGORMLoggerSanitizesDirectErrorArguments(t *testing.T) {
	var output bytes.Buffer
	logger := newGORMLogger(&output).LogMode(gormlogger.Error)
	logger.Error(context.Background(), "query failed: %v", errors.New("private database detail"))

	logged := output.String()
	if strings.Contains(logged, "private database detail") {
		t.Fatalf("error log contains raw database error: %q", logged)
	}
	if !strings.Contains(logged, "database operation failed") {
		t.Fatalf("error log omits bounded category: %q", logged)
	}
}

func TestSanitizeGORMErrorUsesBoundedCategories(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "nil", err: nil, want: ""},
		{name: "record not found", err: fmt.Errorf("wrapped: %w", gorm.ErrRecordNotFound), want: "database record not found"},
		{name: "deadline", err: context.DeadlineExceeded, want: "database operation timed out"},
		{name: "cancel", err: context.Canceled, want: "database operation canceled"},
		{name: "invalid sqlstate", err: &pgconn.PgError{Code: "unsafe detail"}, want: "database operation failed"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := sanitizeGORMError(test.err)
			if test.want == "" {
				if got != nil {
					t.Fatalf("sanitizeGORMError() = %v, want nil", got)
				}
				return
			}
			if got == nil || got.Error() != test.want {
				t.Fatalf("sanitizeGORMError() = %v, want %q", got, test.want)
			}
		})
	}
}

func TestGORMLoggerRoutesStructuredQueriesThroughRoot(t *testing.T) {
	var console bytes.Buffer
	root := observability.NewConsoleWithProtector(slog.LevelDebug, observability.NewCredentialProtector(), &console)
	sink := &recordingPostgresLogSink{}
	if err := root.AttachSink(sink); err != nil {
		t.Fatal(err)
	}
	logger := newGORMLoggerWithRoot(root, time.Second)
	logger.Trace(t.Context(), time.Now(), func() (string, int64) { return "SELECT 11", 1 }, nil)
	require.Empty(t, sink.records)
	require.Contains(t, console.String(), `"sql":"SELECT 11"`)
	logger.Trace(context.Background(), time.Now().Add(-2*time.Second), func() (string, int64) {
		return "SELECT $1", 1
	}, nil)
	require.Empty(t, sink.records, "a slow statement reaches the sink only through its window summary")
	logger.(*sanitizingGORMLogger).summaries.flush(t.Context(), false)
	require.Len(t, sink.records, 1)
	require.Equal(t, "slow_postgres_query_summary", sink.records[0].Message)
	require.Equal(t, "SELECT $1", sink.records[0].Attrs["sql"])
	logger.Trace(t.Context(), time.Now(), func() (string, int64) { return "SELECT 12", 0 }, &pgconn.PgError{Code: "57014"})
	require.Len(t, sink.records, 2)
	require.Equal(t, "ERROR", sink.records[1].Severity)
}

func TestGORMLoggerPersistsSlowQuerySummary(t *testing.T) {
	var console bytes.Buffer
	root := observability.NewConsoleWithProtector(slog.LevelInfo, observability.NewCredentialProtector(), &console)
	sink := &recordingPostgresLogSink{}
	require.NoError(t, root.AttachSink(sink))
	logger := newGORMLoggerWithRoot(root, time.Millisecond).(*sanitizingGORMLogger)
	clock := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	logger.summaries.now = func() time.Time { return clock }
	slow := func(query string, duration time.Duration) {
		logger.Trace(t.Context(), time.Now().Add(-duration), func() (string, int64) { return query, 1 }, nil)
	}
	const first, second = "SELECT * FROM evidence_fragments WHERE team_id = $1", "UPDATE equivalence_maintenance_runs SET status = $1"
	slow(first, 20*time.Millisecond)
	slow(first, 40*time.Millisecond)
	slow(second, 30*time.Millisecond)
	require.Empty(t, sink.records)
	consoleLines := func(message string) []map[string]any {
		var found []map[string]any
		for _, line := range bytes.Split(bytes.TrimSpace(console.Bytes()), []byte{'\n'}) {
			var fields map[string]any
			require.NoError(t, json.Unmarshal(line, &fields))
			if fields["msg"] == message {
				found = append(found, fields)
			}
		}
		return found
	}
	statements := consoleLines("slow postgres query")
	require.Len(t, statements, 3, "the console keeps every slow statement")
	require.Equal(t, sqlFingerprint(first), statements[0]["sql_fingerprint"])

	clock = clock.Add(20 * time.Second)
	require.NoError(t, (&DB{db: &gorm.DB{Config: &gorm.Config{Logger: logger}}}).FlushSlowQuerySummaries(t.Context()))
	require.Len(t, sink.records, 2)
	byFingerprint := map[string]observability.LogRecord{}
	for _, record := range sink.records {
		require.Equal(t, "slow_postgres_query_summary", record.Message)
		require.Equal(t, "WARN", record.Severity)
		byFingerprint[record.Attrs["sql_fingerprint"].(string)] = record
	}
	summary := byFingerprint[sqlFingerprint(first)].Attrs
	require.Equal(t, first, summary["sql"])
	require.EqualValues(t, len(first), summary["sql_bytes"])
	require.Equal(t, false, summary["sql_truncated"])
	require.EqualValues(t, 2, summary["count"])
	require.GreaterOrEqual(t, intAttr(t, summary["total_duration_ms"]), int64(60))
	require.GreaterOrEqual(t, intAttr(t, summary["max_duration_ms"]), int64(40))
	require.Equal(t, "2026-11-29T12:00:00Z", summary["window_start"])
	require.EqualValues(t, 20, summary["window_seconds"])
	require.Len(t, consoleLines("slow_postgres_query_summary"), 2)
	logger.summaries.flush(t.Context(), false)
	require.Len(t, sink.records, 2, "a flushed window is persisted exactly once")

	// A statement after the window ends closes it; long SQL is bounded and
	// fingerprints beyond the limit are counted as untracked.
	long := "SELECT '" + strings.Repeat("é", slowQuerySummarySQLBytes) + "'"
	slow(long, 5*time.Millisecond)
	for index := range slowQuerySummaryFingerprints {
		slow(fmt.Sprintf("SELECT %d", index), 5*time.Millisecond)
	}
	clock = clock.Add(slowQuerySummaryWindow)
	slow(second, 5*time.Millisecond)
	require.Len(t, sink.records, 2+slowQuerySummaryFingerprints+1)
	var untracked, bounded bool
	for _, record := range sink.records[2:] {
		switch record.Attrs["sql_fingerprint"] {
		case slowQueryUntracked:
			untracked = true
			require.EqualValues(t, 1, record.Attrs["count"])
			require.Empty(t, record.Attrs["sql"])
		case sqlFingerprint(long):
			bounded = true
			require.Equal(t, true, record.Attrs["sql_truncated"])
			require.EqualValues(t, len(long), record.Attrs["sql_bytes"])
			require.LessOrEqual(t, len(record.Attrs["sql"].(string)), slowQuerySummarySQLBytes)
			require.True(t, utf8.ValidString(record.Attrs["sql"].(string)))
		}
	}
	require.True(t, untracked)
	require.True(t, bounded)
	logger.summaries.flush(t.Context(), true)
	require.Len(t, sink.records, 2+slowQuerySummaryFingerprints+1, "the open window has not ended")
}

func TestGORMLoggerSinkSuppressionKeepsOnlyContextualConsoleWarningsAndErrors(t *testing.T) {
	for _, contextual := range []bool{true, false} {
		t.Run(fmt.Sprintf("contextual=%t", contextual), func(t *testing.T) {
			var console bytes.Buffer
			root := observability.NewConsoleWithProtector(slog.LevelDebug, observability.NewCredentialProtector(), &console)
			sink := &recordingPostgresLogSink{}
			require.NoError(t, root.AttachSink(sink))
			var provider observability.LogProvider = root
			if !contextual {
				provider = struct{ observability.LogProvider }{root}
			}
			logger := newGORMLoggerWithRoot(provider, time.Minute)
			ctx := observability.WithSinkSuppressed(t.Context())
			const query = "SELECT count(*) FROM operation_logs WHERE team_id = $1"
			statement := func() (string, int64) { return query, 1 }
			logger.Trace(ctx, time.Now(), statement, nil)
			logger.Trace(ctx, time.Now().Add(-2*time.Minute), statement, nil)
			logger.Trace(ctx, time.Now(), statement, &pgconn.PgError{Code: "57014", Message: "private query detail"})

			require.Empty(t, sink.records)
			if !contextual {
				require.Empty(t, console.String())
				return
			}
			require.NotContains(t, console.String(), "private query detail")
			lines := bytes.Split(bytes.TrimSpace(console.Bytes()), []byte{'\n'})
			require.Len(t, lines, 2)
			var warn, failure map[string]any
			require.NoError(t, json.Unmarshal(lines[0], &warn))
			require.NoError(t, json.Unmarshal(lines[1], &failure))
			require.Equal(t, "WARN", warn["level"])
			require.Equal(t, "slow postgres query", warn["msg"])
			require.Equal(t, "ERROR", failure["level"])
			require.Equal(t, "postgres query", failure["msg"])
			require.Contains(t, failure["error"], "SQLSTATE 57014")
			for _, fields := range []map[string]any{warn, failure} {
				require.Equal(t, query, fields["sql"])
				require.EqualValues(t, 1, fields["rows"])
				require.GreaterOrEqual(t, fields["duration_ms"], float64(0))
			}
		})
	}
}

func intAttr(t *testing.T, value any) int64 {
	t.Helper()
	switch number := value.(type) {
	case int:
		return int64(number)
	case int64:
		return number
	}
	t.Fatalf("attribute %v (%T) is not an integer", value, value)
	return 0
}

type recordingPostgresLogSink struct {
	records []observability.LogRecord
}

func (s *recordingPostgresLogSink) WriteLog(_ context.Context, record observability.LogRecord) error {
	s.records = append(s.records, record)
	return nil
}
