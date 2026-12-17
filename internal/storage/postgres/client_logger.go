package postgres

import (
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/markhuangai/dense-mem/internal/observability"
)

type parameterFilteringGORMLogger interface {
	ParamsFilter(context.Context, string, ...interface{}) (string, []interface{})
}

type sanitizingGORMLogger struct {
	delegate       gormlogger.Interface
	operatorLogger observability.LogProvider
	slowThreshold  time.Duration
	// summaries, when set, receives slow statements for the persisted
	// per-fingerprint summary; each statement then logs to the console only.
	summaries *slowQuerySummarizer
}

func newGORMLogger(output io.Writer) gormlogger.Interface {
	return newSanitizingGORMLogger(output, nil, 200*time.Millisecond, gormlogger.Warn)
}

func newGORMLoggerWithRoot(logger observability.LogProvider, threshold time.Duration) gormlogger.Interface {
	if threshold <= 0 {
		threshold = 200 * time.Millisecond
	}
	gormLogger := newSanitizingGORMLogger(io.Discard, logger, threshold, gormlogger.Silent).(*sanitizingGORMLogger)
	if contextual, ok := logger.(observability.ContextLogProvider); ok {
		gormLogger.summaries = newSlowQuerySummarizer(contextual)
	}
	return gormLogger
}

func newSanitizingGORMLogger(output io.Writer, logger observability.LogProvider, threshold time.Duration, level gormlogger.LogLevel) gormlogger.Interface {
	delegate := gormlogger.New(
		log.New(output, "\r\n", log.LstdFlags),
		gormlogger.Config{
			SlowThreshold:             threshold,
			LogLevel:                  level,
			IgnoreRecordNotFoundError: false,
			ParameterizedQueries:      true,
			Colorful:                  false,
		},
	)
	return &sanitizingGORMLogger{delegate: delegate, operatorLogger: logger, slowThreshold: threshold}
}

func (l *sanitizingGORMLogger) LogMode(level gormlogger.LogLevel) gormlogger.Interface {
	return &sanitizingGORMLogger{delegate: l.delegate.LogMode(level), operatorLogger: l.operatorLogger, slowThreshold: l.slowThreshold, summaries: l.summaries}
}

func (l *sanitizingGORMLogger) Info(ctx context.Context, message string, args ...interface{}) {
	l.delegate.Info(ctx, message, sanitizeGORMLogArgs(args)...)
}

func (l *sanitizingGORMLogger) Warn(ctx context.Context, message string, args ...interface{}) {
	l.delegate.Warn(ctx, message, sanitizeGORMLogArgs(args)...)
}

func (l *sanitizingGORMLogger) Error(ctx context.Context, message string, args ...interface{}) {
	l.delegate.Error(ctx, message, sanitizeGORMLogArgs(args)...)
}

func (l *sanitizingGORMLogger) Trace(
	ctx context.Context,
	begin time.Time,
	sql func() (string, int64),
	err error,
) {
	end := time.Now()
	observability.RecordSQLInterval(ctx, begin, end)
	query, rows := sql()
	duration := end.Sub(begin)
	observability.RecordReadSQLStatement(ctx)
	suppressed := observability.SinkSuppressed(ctx)
	if suppressed {
		if _, contextual := l.operatorLogger.(observability.ContextLogProvider); !contextual || (err == nil && duration < l.slowThreshold) {
			return
		}
	}
	if l.operatorLogger != nil {
		attrs := []observability.LogAttr{
			observability.String("sql", query),
			observability.Int("rows", int(rows)),
			observability.Int("duration_ms", int(duration/time.Millisecond)),
		}
		if err != nil {
			attrs = append(attrs, postgresErrorAttrs(ctx, query, err)...)
			logWithContext(l.operatorLogger, ctx, slogLevelError, "postgres query", sanitizeGORMError(err), attrs...)
		} else if duration >= l.slowThreshold {
			fingerprint := sqlFingerprint(query)
			attrs = append(attrs, observability.String("sql_fingerprint", fingerprint))
			if l.summaries != nil && !suppressed {
				// The console keeps every slow statement; the sink receives
				// the window summary instead.
				logWithContext(l.operatorLogger, observability.WithSinkSuppressed(ctx), slogLevelWarn, "slow postgres query", nil, attrs...)
				l.summaries.record(query, fingerprint, duration)
			} else {
				logWithContext(l.operatorLogger, ctx, slogLevelWarn, "slow postgres query", nil, attrs...)
			}
		} else {
			logWithContext(l.operatorLogger, observability.WithSinkSuppressed(ctx), slogLevelDebug, "postgres query", nil, attrs...)
		}
	}
	if !suppressed {
		l.delegate.Trace(ctx, begin, sql, sanitizeGORMError(err))
	}
}

const (
	slogLevelDebug slog.Level = slog.LevelDebug
	slogLevelWarn  slog.Level = slog.LevelWarn
	slogLevelError slog.Level = slog.LevelError
)

func logWithContext(logger observability.LogProvider, ctx context.Context, level slog.Level, message string, err error, attrs ...observability.LogAttr) {
	if contextual, ok := logger.(observability.ContextLogProvider); ok {
		contextual.LogContext(ctx, level, message, attrsWithError(err, attrs...)...)
		return
	}
	if err != nil {
		logger.Error(message, err, attrs...)
		return
	}
	switch level {
	case slogLevelWarn:
		logger.Warn(message, attrs...)
	case slogLevelDebug:
		logger.Debug(message, attrs...)
	default:
		logger.Info(message, attrs...)
	}
}

func attrsWithError(err error, attrs ...observability.LogAttr) []observability.LogAttr {
	if err == nil {
		return attrs
	}
	return append([]observability.LogAttr{{Key: "error", Value: err.Error()}}, attrs...)
}

func (l *sanitizingGORMLogger) ParamsFilter(
	ctx context.Context,
	query string,
	params ...interface{},
) (string, []interface{}) {
	if filter, ok := l.delegate.(parameterFilteringGORMLogger); ok {
		return filter.ParamsFilter(ctx, query, params...)
	}
	return query, nil
}

func sanitizeGORMLogArgs(args []interface{}) []interface{} {
	sanitized := make([]interface{}, len(args))
	for index, arg := range args {
		if err, ok := arg.(error); ok {
			sanitized[index] = sanitizeGORMError(err)
			continue
		}
		sanitized[index] = arg
	}
	return sanitized
}

func sanitizeGORMError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		return errors.New("database record not found")
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("database operation timed out")
	case errors.Is(err, context.Canceled):
		return errors.New("database operation canceled")
	}
	var postgresError *pgconn.PgError
	if errors.As(err, &postgresError) && validSQLState(postgresError.Code) {
		return errors.New("database operation failed (SQLSTATE " + postgresError.Code + ")")
	}
	return errors.New("database operation failed")
}

// rlsPolicyTablePattern reads the table from an RLS WITH CHECK violation,
// whose PostgreSQL error leaves TableName empty.
var rlsPolicyTablePattern = regexp.MustCompile(`row-level security policy for table "([^"]+)"`)

// writeTargetPattern reads the target table of a write statement, the call
// site's table when the error names none.
var writeTargetPattern = regexp.MustCompile(`(?is)^\s*(?:WITH\s.*?\)\s*)?(?:INSERT\s+INTO|UPDATE|DELETE\s+FROM)\s+(?:ONLY\s+)?"?([a-z_][a-z0-9_]*)"?`)

// postgresErrorAttrs adds the SQLSTATE of a PostgreSQL error and, for an RLS
// denial (42501) or a policy RAISE (P0001), the table and the transaction's
// team and authorized-space count.
func postgresErrorAttrs(ctx context.Context, query string, err error) []observability.LogAttr {
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) || !validSQLState(postgresError.Code) {
		return nil
	}
	attrs := []observability.LogAttr{observability.String("db_sqlstate", postgresError.Code)}
	if postgresError.Code != "42501" && postgresError.Code != "P0001" {
		return attrs
	}
	table := postgresError.TableName
	if table == "" {
		if match := rlsPolicyTablePattern.FindStringSubmatch(postgresError.Message); match != nil {
			table = match[1]
		} else if match := writeTargetPattern.FindStringSubmatch(query); match != nil {
			table = match[1]
		}
	}
	attrs = append(attrs, observability.String("table", table))
	if scope, ok := rlsScopeFromContext(ctx); ok {
		attrs = append(attrs, observability.String("team_id", scope.teamID), observability.Int("allowed_space_count", scope.allowedSpaces))
	}
	return attrs
}

func validSQLState(code string) bool {
	if len(code) != 5 {
		return false
	}
	for _, character := range code {
		if (character < '0' || character > '9') && (character < 'A' || character > 'Z') {
			return false
		}
	}
	return true
}
