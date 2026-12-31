package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestMigrationProgressFailureDoesNotExposeDatabasePayload(t *testing.T) {
	original := &pgconn.PgError{Code: "22P02", Message: "private-canary legal hold retained fingerprint mismatch", Detail: "credential-canary", InternalQuery: "private-canary"}
	failure := &MigrationFailure{Cause: original, Reason: MigrationFailureReason(original)}
	require.NotContains(t, failure.Error(), "canary")
	require.Contains(t, failure.Error(), "SQLSTATE 22P02")
	var pgErr *pgconn.PgError
	require.ErrorAs(t, failure, &pgErr)
	require.Same(t, original, pgErr)
	require.True(t, errors.Is(&MigrationFailure{Cause: context.Canceled, Reason: "canceled"}, context.Canceled))
}

func TestMigrationProgressFailureReasons(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want string
	}{
		{"unrecognized guard", &pgconn.PgError{Code: "P0001", Message: "private-canary"}, "database operation failed (SQLSTATE P0001)"},
		{"native lock timeout", &pgconn.PgError{Code: "55P03", Message: "canceling statement due to lock timeout", Where: "private-canary"}, "lock timeout"},
		{"other lock failure", &pgconn.PgError{Code: "55P03", Message: "private-canary lock timeout"}, "database operation failed (SQLSTATE 55P03)"},
		{"wrong lock code", &pgconn.PgError{Code: "P0001", Message: "canceling statement due to lock timeout"}, "database operation failed (SQLSTATE P0001)"},
		{"canceled", context.Canceled, "canceled"},
		{"expired", context.DeadlineExceeded, "deadline_exceeded"},
		{"closed", sql.ErrConnDone, "database connection closed"},
		{"invalid code", &pgconn.PgError{Code: "private-canary"}, "database operation failed; invalid SQLSTATE omitted"},
	} {
		t.Run(test.name, func(t *testing.T) {
			original := fmt.Errorf("startup: %w", test.err)
			failure := &MigrationFailure{Cause: original, Reason: MigrationFailureReason(original)}
			require.Equal(t, test.want, failure.Reason)
			require.NotContains(t, failure.Error(), "canary")
			require.ErrorIs(t, failure, test.err)
			var pgErr *pgconn.PgError
			if errors.As(test.err, &pgErr) {
				var preserved *pgconn.PgError
				require.ErrorAs(t, failure, &preserved)
				require.Same(t, pgErr, preserved)
			}
		})
	}
}
