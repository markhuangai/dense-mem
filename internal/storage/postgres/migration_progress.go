package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

type migrationProgressKey struct{}

// MigrationProgress shares the last reported V3 stage with the command's
// heartbeat. It never samples a second connection or reads driver notices.
type MigrationProgress struct {
	current atomic.Pointer[migrationStep]
}

type migrationStep struct {
	execution, stage, object, outcome string
	version                           int64
	checkpoint                        string
}

func (s migrationStep) attrs() []any {
	return []any{"migration_execution_id", s.execution, "stage", s.stage, "object", s.object,
		"migration_version", s.version, "checkpoint", s.checkpoint, "transaction_outcome", s.outcome}
}

func ObserveMigration(ctx context.Context) (context.Context, *MigrationProgress) {
	p := &MigrationProgress{}
	p.current.Store(&migrationStep{execution: uuid.NewString(), stage: "prepare", object: "migration",
		version: V3EntryVersion, outcome: "not_started", checkpoint: "unverified"})
	return context.WithValue(ctx, migrationProgressKey{}, p), p
}

func (p *MigrationProgress) Attributes() []any {
	return p.current.Load().attrs()
}

// MigrationFailure keeps the original cause available to errors.Is/As without printing database payloads upstream.
type MigrationFailure struct {
	Cause  error
	Reason string
}

func (e *MigrationFailure) Error() string { return e.Reason }
func (e *MigrationFailure) Unwrap() error { return e.Cause }

func MigrationFailureReason(err error) string {
	var bounded *MigrationFailure
	if errors.As(err, &bounded) {
		return bounded.Reason
	}
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if pgErr.Code == "55P03" && pgErr.Message == "canceling statement due to lock timeout" {
			return "lock timeout"
		}
		if validSQLState(pgErr.Code) {
			return fmt.Sprintf("database operation failed (SQLSTATE %s)", pgErr.Code)
		}
		return "database operation failed; invalid SQLSTATE omitted"
	}
	if errors.Is(err, sql.ErrConnDone) || strings.Contains(err.Error(), "sql: database is closed") {
		return "database connection closed"
	}
	return "migration operation failed; database payload omitted"
}
