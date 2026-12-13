package postgres

import (
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"github.com/stretchr/testify/require"
)

func TestTeamTransferStorageFailureClassification(t *testing.T) {
	for _, test := range []struct {
		code string
		want error
	}{
		{"55P03", transfer.ErrStorageUnavailable},
		{"40P01", transfer.ErrStorageUnavailable},
		{"40001", transfer.ErrStorageUnavailable},
		{"08006", transfer.ErrStorageUnavailable},
		{"53300", transfer.ErrStorageUnavailable},
		{"57P01", transfer.ErrStorageUnavailable},
		{"57P02", transfer.ErrStorageUnavailable},
		{"57P03", transfer.ErrStorageUnavailable},
		{"23505", transfer.ErrConflict},
		{"23503", transfer.ErrConflict},
		{"23514", transfer.ErrConflict},
		{"55000", transfer.ErrConflict},
		{"42501", transfer.ErrIntegrity},
		{"28000", transfer.ErrIntegrity},
		{"08P01", transfer.ErrIntegrity},
		{"XX001", transfer.ErrIntegrity},
	} {
		t.Run(test.code, func(t *testing.T) {
			for _, original := range []error{
				&pgconn.PgError{Code: test.code, Message: "private diagnostic", Detail: "private payload"},
				&pq.Error{Code: pq.ErrorCode(test.code), Message: "private diagnostic", Detail: "private payload"},
			} {
				err := storageError(fmt.Errorf("transaction: %w", original))
				require.ErrorIs(t, err, test.want)
				require.NotContains(t, err.Error(), "private")
				if test.want != transfer.ErrStorageUnavailable {
					require.NotErrorIs(t, err, transfer.ErrStorageUnavailable)
				}
			}
		})
	}
}
