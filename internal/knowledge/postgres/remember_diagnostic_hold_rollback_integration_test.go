//go:build integration

package postgres

import (
	"context"
	"errors"
	accesspostgres "github.com/markhuangai/dense-mem/internal/access/postgres"

	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
)

func TestRememberAttemptDiagnosticHoldTransactionRollback(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()

	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "remember-primitives-hold-rollback")
	identityID := createLedgerSSOIdentity(t, adminDB, rls, uuid.MustParse(teamID))
	credentialRepo := accesspostgres.NewCredentialRepository(appDB, rls, nil)
	credential := createOwnedCredential(t, appDB, rls, credentialRepo, uuid.MustParse(teamID), identityID, "remember-primitives-hold-rollback")
	ownerID := credential.ID.String()
	repo := NewStore(appDB, rls)

	attemptID, diagnosticID := uuid.NewString(), uuid.NewString()
	require.NoError(t, repo.RecordRememberFailure(ctx, RememberFailureRecordInput{
		Attempt: RememberAttemptRecordInput{
			TeamID: teamID, OwnerProfileID: ownerID, AttemptID: attemptID,
			SpaceID: credential.MemorySpaceID.String(), SpaceGeneration: credential.MemorySpaceGeneration,
			IdempotencyKey: "remember-primitives-hold-rollback", RequestHash: "remember-primitives-hold-rollback-hash",
			ContractVersion: domain.ContractVersion, SubmissionKind: "remember", Outcome: "failed",
			FailedPhase: "preflight", ErrorCode: "provider_unavailable", PublicResult: map[string]any{},
		},
		Diagnostics: []RememberAttemptDiagnosticInput{{
			DiagnosticID: diagnosticID, SequenceNo: 1, Kind: "original_request", Component: "remember",
			RequestBody: []byte(`{"rollback":true}`), RequestContentType: "application/json",
			CapturedAt: time.Now().UTC().Add(-48 * time.Hour), ExpiresAt: time.Now().UTC().Add(-24 * time.Hour),
		}},
	}))
	err := rls.WithSystemTx(ctx, appDB, func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec("SELECT set_config('app.remember_attempt_diagnostic_purge','true',true)").Error)
		result := tx.Exec("DELETE FROM remember_attempt_diagnostics WHERE diagnostic_id=?::uuid", diagnosticID)
		require.NoError(t, result.Error)
		require.EqualValues(t, 1, result.RowsAffected)
		return errors.New("force rollback")
	})
	require.ErrorContains(t, err, "force rollback")
	var body []byte
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw("SELECT request_bytes FROM remember_attempt_diagnostics WHERE diagnostic_id=?::uuid", diagnosticID).Row().Scan(&body)
	}))
	require.JSONEq(t, `{"rollback":true}`, string(body))
	deleted, err := repo.PurgeExpiredRememberAttemptDiagnostics(ctx, 100)
	require.NoError(t, err)
	require.Equal(t, 1, deleted)
}
