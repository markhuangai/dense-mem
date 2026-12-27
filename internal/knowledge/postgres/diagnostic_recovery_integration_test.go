//go:build integration

package postgres

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
)

func TestRememberDiagnosticRecovery(t *testing.T) {
	admin, db, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	team := createLedgerTeam(t, admin, rls, "diagnostic-recovery")
	owner := createLedgerProfile(t, admin, rls, team, "owner")
	other := createLedgerProfile(t, admin, rls, team, "other")
	repo := func(d *gorm.DB) *Store { return NewStore(d, rls) }
	space, err := ensurePrivateSpaceForOwner(t, db, rls, ctx, uuid.MustParse(team), uuid.MustParse(owner))
	require.NoError(t, err)
	attempt := RememberAttemptRecordInput{TeamID: team, SpaceID: space.ID.String(), SpaceGeneration: 1, OwnerProfileID: owner, AttemptID: uuid.NewString(), IdempotencyKey: "early-failure", RequestHash: sha256Hex("request"), ContractVersion: domain.ContractVersion, SubmissionKind: "remember", Outcome: "failed", PublicResult: map[string]any{"processing_state": "failed"}}
	items := []RememberAttemptDiagnosticInput{
		{SequenceNo: 1, Kind: "original_request", Component: "remember", RequestBody: []byte(`{"name":"remember"}`)},
		{SequenceNo: 2, Kind: "provider_exchange", Component: "assessor", RequestBody: []byte(`{"request":"fixture"}`), ResponseBody: []byte(`{"error":"offline"}`)},
		{SequenceNo: 3, Kind: "caller_response", Component: "mcp", ResponseBody: []byte(`{"isError":true}`)},
	}
	for _, tc := range []struct {
		want   string
		change func(*RememberAttemptDiagnosticInput)
	}{
		{"sequence", func(i *RememberAttemptDiagnosticInput) { i.SequenceNo = 0 }},
		{"kind", func(i *RememberAttemptDiagnosticInput) { i.Kind = "unknown" }},
		{"capture state", func(i *RememberAttemptDiagnosticInput) { i.CaptureState = "invented" }},
		{"expiry", func(i *RememberAttemptDiagnosticInput) { i.ExpiresAt = time.Now().Add(-time.Hour) }},
		{"diagnostic ID", func(i *RememberAttemptDiagnosticInput) { i.DiagnosticID = "invalid" }},
	} {
		input := RememberFailureRecordInput{Attempt: attempt, Diagnostics: append([]RememberAttemptDiagnosticInput(nil), items...)}
		tc.change(&input.Diagnostics[2])
		require.ErrorContains(t, repo(db).RecordRememberFailure(ctx, input), tc.want)
	}
	require.NoError(t, repo(db).RecordRememberFailure(ctx, RememberFailureRecordInput{Attempt: attempt, Diagnostics: items}))
	invocation := knowledge.RememberInvocationDiagnosticInput{TeamID: team, OwnerProfileID: owner, InvocationID: attempt.AttemptID, CanonicalAttemptID: attempt.AttemptID, SpaceID: attempt.SpaceID, SpaceGeneration: attempt.SpaceGeneration, UsesAttemptCapture: true, Outcome: "failed", Retryable: true}
	require.NoError(t, repo(db).RecordRememberInvocationDiagnostic(ctx, invocation))
	// Synchronizing the hold runs after commit. A retry must preserve both records.
	testfixture.AfterInterruptions(t, db, func(d *gorm.DB) error { return repo(d).synchronizeRememberAttemptDiagnosticHold(ctx, attempt.SpaceID) })
	stored := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*RememberAttempt, error) {
		return repo(d).LoadRememberAttempt(ctx, RememberAttemptLookupInput{TeamID: team, OwnerProfileID: owner, SpaceID: attempt.SpaceID, SpaceGeneration: attempt.SpaceGeneration, IdempotencyKey: attempt.IdempotencyKey})
	})
	require.Equal(t, attempt.AttemptID, stored.AttemptID)
	page := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*knowledge.RememberInvocationDiagnosticRecordPage, error) {
		return repo(d).ListRememberInvocationDiagnostics(ctx, knowledge.RememberInvocationDiagnosticFilter{TeamID: team, CanonicalAttemptID: attempt.AttemptID, Retryable: &invocation.Retryable, Offset: -1})
	})
	require.Len(t, page.Records, 1)
	require.Empty(t, page.Records[0].RequestBody)
	detail := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*knowledge.RememberInvocationDiagnosticRecord, error) {
		return repo(d).GetRememberInvocationDiagnostic(ctx, team, invocation.InvocationID)
	})
	require.Equal(t, items[0].RequestBody, detail.RequestBody)
	require.Len(t, detail.ProviderExchanges, 1)
	require.Equal(t, items[1].ResponseBody, detail.ProviderExchanges[0].ResponseBody)
	require.Equal(t, items[2].ResponseBody, detail.CallerResponse)
	// A foreign profile cannot recover the capture even if it knows the attempt ID.
	foreign := knowledge.RememberInvocationDiagnosticRecord{TeamID: team, OwnerProfileID: other, SpaceID: attempt.SpaceID, SpaceGeneration: attempt.SpaceGeneration, CanonicalAttemptID: attempt.AttemptID}
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error { return loadInvocationAttemptCapture(ctx, tx, &foreign) }))
	require.Equal(t, "attempt_capture_unavailable", foreign.RequestCaptureReason)
	require.Empty(t, foreign.RequestBody)
	require.Empty(t, foreign.ProviderExchanges)

	old := time.Now().UTC().Add(-8 * 24 * time.Hour)
	expired := knowledge.RememberInvocationDiagnosticInput{TeamID: team, OwnerProfileID: owner, InvocationID: uuid.NewString(), RequestBody: items[0].RequestBody, ProviderExchanges: items[1:2], CallerResponse: items[2].ResponseBody, CreatedAt: old, CompletedAt: old, ExpiresAt: old.Add(time.Hour)}
	require.NoError(t, repo(db).RecordRememberInvocationDiagnostic(ctx, expired))
	hidden, err := repo(db).GetRememberInvocationDiagnostic(ctx, team, expired.InvocationID)
	require.NoError(t, err)
	require.Empty(t, hidden.RequestBody)
	require.Empty(t, hidden.CallerResponse)
	require.Len(t, hidden.ProviderExchanges, 1)
	require.Equal(t, "expired", hidden.ProviderExchanges[0].CaptureState)
	require.Empty(t, hidden.ProviderExchanges[0].ResponseBody)
	n := testfixture.RetriedResult(t, db, func(d *gorm.DB) (int, error) { return repo(d).purgeExpiredRememberInvocationDiagnostics(ctx, 0) })
	require.Equal(t, 1, n)
	_, err = repo(db).GetRememberInvocationDiagnostic(ctx, team, expired.InvocationID)
	require.ErrorIs(t, err, ErrRememberInvocationDiagnosticNotFound)
}
