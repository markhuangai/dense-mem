package postgres_test

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	privacypostgres "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	"github.com/stretchr/testify/require"
)

func TestWrapPrivateMemoryErrorBoundsUnexpectedDetails(t *testing.T) {
	raw := errors.New("pq: password=secret connection details")

	err := privacypostgres.WrapError("list operations", raw)

	require.ErrorIs(t, err, privacypostgres.ErrPrivateMemoryInternal)
	require.NotContains(t, err.Error(), raw.Error())
}

func TestWrapPrivateMemoryErrorPreservesKnownSentinels(t *testing.T) {
	err := privacypostgres.WrapError("claim erasure", privacypostgres.ErrPrivateMemoryClaimLost)

	require.ErrorIs(t, err, privacypostgres.ErrPrivateMemoryClaimLost)
}

// TestRenewClaimMapsLockTimeoutToBoundedError drives RenewClaim's real error
// path: SQLSTATE 55P03 from lock_timeout becomes ErrPrivateMemoryLockTimeout
// without the driver message, other PostgreSQL errors stay internal, and a
// fenced update that matches no row is ClaimLost.
func TestRenewClaimMapsLockTimeoutToBoundedError(t *testing.T) {
	operationID := uuid.New()
	for _, test := range []struct {
		name      string
		updateErr error
		rows      int64
		want      error
	}{
		{name: "lock timeout", updateErr: &pgconn.PgError{Code: "55P03", Message: "canceling statement due to lock timeout"}, want: privacypostgres.ErrPrivateMemoryLockTimeout},
		{name: "other sqlstate", updateErr: &pgconn.PgError{Code: "40001", Message: "could not serialize access"}, want: privacypostgres.ErrPrivateMemoryInternal},
		{name: "fence mismatch", rows: 0, want: privacypostgres.ErrPrivateMemoryClaimLost},
		{name: "renewed", rows: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			db, mock := newPrivacySQLMockDB(t)
			mock.ExpectExec(regexp.QuoteMeta(`SELECT set_config('lock_timeout', $1, true)`)).
				WithArgs("5000ms").WillReturnResult(sqlmock.NewResult(0, 1))
			team := uuid.New()
			mock.ExpectExec("SELECT pg_advisory_xact_lock_shared").WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectQuery("SELECT team_id FROM private_memory_erasure_operations").WithArgs(operationID).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(team.String()))
			mock.ExpectExec("SELECT set_config").WithArgs(team.String()).WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectQuery("SELECT deleted_at IS NULL FROM teams").WithArgs(team.String()).WillReturnRows(sqlmock.NewRows([]string{"active"}).AddRow(true))
			mock.ExpectExec("SELECT set_config").WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectExec("SELECT pg_advisory_xact_lock_shared").WithArgs(team.String()).WillReturnResult(sqlmock.NewResult(0, 1))
			update := mock.ExpectExec(regexp.QuoteMeta(`UPDATE private_memory_erasure_operations`)).
				WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), operationID, "worker-a", int64(7))
			if test.updateErr != nil {
				update.WillReturnError(test.updateErr)
			} else {
				update.WillReturnResult(sqlmock.NewResult(0, test.rows))
			}

			err := privacypostgres.NewStore(db, passthroughRLS{}).RenewClaim(context.Background(), operationID, "worker-a", 7, time.Minute)
			require.NoError(t, mock.ExpectationsWereMet())
			if test.want == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, test.want)
			if test.updateErr != nil {
				require.NotContains(t, err.Error(), test.updateErr.(*pgconn.PgError).Message)
			}
			if test.want != privacypostgres.ErrPrivateMemoryLockTimeout {
				require.NotErrorIs(t, err, privacypostgres.ErrPrivateMemoryLockTimeout)
			}
		})
	}
}
