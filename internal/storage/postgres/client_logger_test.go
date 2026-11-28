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
	root := observability.New(slog.LevelDebug)
	sink := &recordingPostgresLogSink{}
	if err := root.AttachSink(sink); err != nil {
		t.Fatal(err)
	}
	logger := newGORMLoggerWithRoot(root, time.Millisecond)
	logger.Trace(context.Background(), time.Now().Add(-10*time.Millisecond), func() (string, int64) {
		return "SELECT $1", 1
	}, nil)
	if len(sink.records) != 1 {
		t.Fatalf("structured query records = %d, want 1", len(sink.records))
	}
	if sink.records[0].Message != "slow postgres query" {
		t.Fatalf("message = %q, want slow postgres query", sink.records[0].Message)
	}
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

type recordingPostgresLogSink struct {
	records []observability.LogRecord
}

func (s *recordingPostgresLogSink) WriteLog(_ context.Context, record observability.LogRecord) error {
	s.records = append(s.records, record)
	return nil
}
