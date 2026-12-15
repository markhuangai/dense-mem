package postgres

import (
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lib/pq"
	"github.com/lib/pq/pqerror"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"github.com/stretchr/testify/require"
)

func TestTeamTransferSourceAbortValidationUsesCurrentSnapshot(t *testing.T) {
	source, err := transfer.GenerateIdentity()
	require.NoError(t, err)
	destination, err := transfer.GenerateIdentity()
	require.NoError(t, err)
	job := transfer.Job{ID: uuid.New(), Review: transfer.Review{Source: source.Public, Destination: destination.Public,
		Version: transfer.Digest([]byte("review")), Inventory: transfer.Inventory{TeamID: uuid.New()}}}
	receipt := transfer.ReadyReceipt{Protocol: transfer.Protocol, JobID: job.ID, SourceID: source.Public.ID,
		DestinationID: destination.Public.ID, TeamID: job.Review.Inventory.TeamID, ReviewVersion: job.Review.Version, Decision: "abort"}
	before, err := transfer.Sign(source, receipt)
	require.NoError(t, err)
	require.NoError(t, validateSourceAbort(job, before))
	job.Manifest = &transfer.Manifest{SnapshotID: uuid.New()}
	require.ErrorIs(t, validateSourceAbort(job, before), transfer.ErrStale)
	receipt.SnapshotID = job.Manifest.SnapshotID
	current, err := transfer.Sign(source, receipt)
	require.NoError(t, err)
	require.NoError(t, validateSourceAbort(job, current))
	forged, err := transfer.Sign(destination, receipt)
	require.NoError(t, err)
	require.ErrorIs(t, validateSourceAbort(job, forged), transfer.ErrIntegrity)
}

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
				&pq.Error{Code: pqerror.Code(test.code), Message: "private diagnostic", Detail: "private payload"},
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
