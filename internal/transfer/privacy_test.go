package transfer

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	"github.com/stretchr/testify/require"
)

func TestTeamTransferPrivacyPeerWaitPreservesVerifiedAndRejectedExchanges(t *testing.T) {
	now := time.Unix(1800000000, 0)
	verified := now.Add(90 * time.Second)
	rejected := fmt.Errorf("exchange: %w", &PeerFailure{Status: 429, RetryAfter: time.Minute})
	for _, test := range []struct {
		name  string
		next  time.Time
		err   error
		until time.Time
	}{
		{"verified response", verified, nil, verified},
		{"rejected request", time.Time{}, rejected, now.Add(time.Minute)},
		{"longer verified wait", verified, rejected, verified},
		{"policy failure after exchange", verified, ErrBlocked, verified},
		{"failure before exchange", time.Time{}, ErrDenied, time.Time{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.until, privacyPeerAvailableAt(&peerPacing{Next: test.next}, test.err, now))
		})
	}
}

func TestTeamTransferPrivacyRetryShowsPeerAvailabilityWithoutChangingQueueAge(t *testing.T) {
	due := time.Unix(1800000000, 0)
	available := due.Add(time.Minute)
	record := PrivacyRecord{NextAttemptAt: &due, LeaseUntil: &available}
	require.Equal(t, &available, PublicPrivacy(record).NextAttemptAt)
	require.Equal(t, &due, record.NextAttemptAt)
	record.WorkerID = "active-worker"
	require.Equal(t, &due, PublicPrivacy(record).NextAttemptAt)
}

func transferPrivacyFixture(t *testing.T) (*PrivateIdentity, *PrivateIdentity, Job, PrivacyRecord) {
	t.Helper()
	source, err := GenerateIdentity()
	require.NoError(t, err)
	destination, err := GenerateIdentity()
	require.NoError(t, err)
	space, owner, operation := uuid.New(), uuid.New(), uuid.New()
	job := Job{ID: uuid.New(), Direction: "source", Review: Review{Version: Digest([]byte("approved move")), Source: source.Public, Destination: destination.Public, Inventory: Inventory{TeamID: uuid.New()}}}
	record := PrivacyRecord{Scope: privacycontract.TransferPrivacyScope{ID: uuid.New(), JobID: job.ID, TeamID: job.Review.Inventory.TeamID,
		Kind: privacycontract.TransferErasure, SpaceID: &space, OwnerMembershipID: &owner, Generation: 1, LocalOperationID: &operation, RequestHash: Digest([]byte("erase"))},
		LocalActor:     Actor{Reference: "private local actor reference", Class: "token_session", AuthorityVersion: Digest([]byte("private authority proof"))},
		LocalInventory: &privacycontract.TransferPrivacyInventory{Fingerprint: Digest([]byte("source inventory")), CanonicalRows: 2, Copies: 4},
		PeerInventory:  &privacycontract.TransferPrivacyInventory{Fingerprint: Digest([]byte("destination inventory")), CanonicalRows: 3, Copies: 4},
		PeerPageDone:   true, LocalApproved: true, PeerApproved: true, Phase: "checking_holds"}
	record.Version, err = PrivacyReviewVersion(record.LocalActor, record)
	require.NoError(t, err)
	return source, destination, job, record
}

func TestTeamTransferPrivacyApprovalBindsBothInventoriesAndActor(t *testing.T) {
	_, _, _, record := transferPrivacyFixture(t)
	require.NoError(t, ValidatePrivacyApproval(record.LocalActor, record, record.Version))
	tests := []struct {
		name   string
		change func(*PrivacyRecord)
		want   error
	}{
		{"local equal-count drift", func(value *PrivacyRecord) { value.LocalInventory.Fingerprint = Digest([]byte("changed local row")) }, ErrStale},
		{"peer equal-count drift", func(value *PrivacyRecord) { value.PeerInventory.Fingerprint = Digest([]byte("changed peer row")) }, ErrStale},
		{"missing authority", func(value *PrivacyRecord) { value.LocalActor.Reference = "" }, ErrDenied},
		{"changed authority", func(value *PrivacyRecord) { value.LocalActor.AuthorityVersion = Digest([]byte("revoked authority")) }, ErrStale},
		{"incomplete copy pages", func(value *PrivacyRecord) { value.PeerPageDone = false }, ErrBlocked},
		{"held local copy", func(value *PrivacyRecord) { value.LocalInventory.Held = true }, ErrBlocked},
		{"held peer copy", func(value *PrivacyRecord) { value.PeerInventory.Held = true }, ErrBlocked},
		{"already purged", func(value *PrivacyRecord) { value.LocalPurged = true }, ErrConflict},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			value := record
			local, peer := *record.LocalInventory, *record.PeerInventory
			value.LocalInventory = &local
			value.PeerInventory = &peer
			test.change(&value)
			require.ErrorIs(t, ValidatePrivacyApproval(value.LocalActor, value, record.Version), test.want)
		})
	}
	generated := record
	next := uuid.New()
	generated.Scope.LocalOperationID = &next
	version, err := PrivacyReviewVersion(generated.LocalActor, generated)
	require.NoError(t, err)
	require.Equal(t, record.Version, version)
}

func TestTeamTransferPrivacyDecisionRequiresBothPreparedProofs(t *testing.T) {
	source, destination, job, record := transferPrivacyFixture(t)
	prepared, err := privacyProof(job, record, "prepared")
	require.NoError(t, err)
	record.LocalPrepared, err = Sign(source, prepared)
	require.NoError(t, err)
	destinationJob := job
	destinationJob.Direction = "destination"
	destinationRecord := record
	destinationRecord.LocalInventory, destinationRecord.PeerInventory = record.PeerInventory, record.LocalInventory
	destinationRecord.LocalActor.Reference = "other private reference"
	destinationRecord.Version, err = PrivacyReviewVersion(destinationRecord.LocalActor, destinationRecord)
	require.NoError(t, err)
	prepared, err = privacyProof(destinationJob, destinationRecord, "prepared")
	require.NoError(t, err)
	record.PeerPrepared, err = Sign(destination, prepared)
	require.NoError(t, err)
	require.NoError(t, ValidatePrivacyPeerPrepared(job, record, record.PeerPrepared))
	destinationRecord.LocalPrepared, destinationRecord.PeerPrepared = record.PeerPrepared, record.LocalPrepared
	decision, err := privacyProof(destinationJob, destinationRecord, "purge_decision")
	require.NoError(t, err)
	decision.SourcePrepared, decision.DestinationPrepared = privacyPreparedDigests(destinationJob, destinationRecord)
	decision.Decision = "purge"
	encoded, err := Sign(destination, decision)
	require.NoError(t, err)
	require.NoError(t, ValidatePrivacyDecision(job, record, encoded))
	require.NoError(t, ValidatePrivacyDecision(destinationJob, destinationRecord, encoded))
	wrongSigner, err := Sign(source, decision)
	require.NoError(t, err)
	require.Error(t, ValidatePrivacyDecision(job, record, wrongSigner))
	missing := record
	missing.PeerPrepared = ""
	require.Error(t, ValidatePrivacyDecision(job, missing, encoded))
	changed := record
	space := uuid.New()
	changed.Scope.SpaceID = &space
	require.Error(t, ValidatePrivacyDecision(job, changed, encoded))
	record.Decision = encoded
	record.LocalResult = &privacycontract.TransferPrivacyPurgeResult{CanonicalRows: 2, Fragments: 4, Verification: Digest([]byte("verified absent"))}
	receipt, err := privacyProof(job, record, "purged")
	require.NoError(t, err)
	receipt.Decision = Digest([]byte(encoded))
	receipt.Result = record.LocalResult
	signedReceipt, err := Sign(source, receipt)
	require.NoError(t, err)
	require.NoError(t, ValidatePrivacyReceipt(job, record, signedReceipt, false))
	mismatched := record
	mismatched.LocalResult = nil
	require.ErrorIs(t, ValidatePrivacyReceipt(job, mismatched, signedReceipt, false), ErrIntegrity)
	mismatched = record
	mismatched.PeerInventory = nil
	require.ErrorIs(t, ValidatePrivacyReceipt(job, mismatched, signedReceipt, false), ErrBlocked)
	mismatched.PeerInventory = &privacycontract.TransferPrivacyInventory{Fingerprint: Digest([]byte("changed inventory"))}
	require.ErrorIs(t, ValidatePrivacyReceipt(job, mismatched, signedReceipt, false), ErrStale)
	withoutApproval := receipt
	withoutApproval.ApprovalVersion = ""
	unapproved, err := Sign(source, withoutApproval)
	require.NoError(t, err)
	require.ErrorIs(t, ValidatePrivacyReceipt(job, record, unapproved, false), ErrDenied)
	destinationRecord.Decision = encoded
	require.NoError(t, ValidatePrivacyReceipt(destinationJob, destinationRecord, signedReceipt, true))
	receipt.Decision = Digest([]byte("another decision"))
	wrong, err := Sign(source, receipt)
	require.NoError(t, err)
	require.Error(t, ValidatePrivacyReceipt(job, record, wrong, false))
}

func TestTeamTransferPrivacyProjectionsOmitPrivateAuthority(t *testing.T) {
	_, _, _, record := transferPrivacyFixture(t)
	record.LocalPrepared = "private prepared proof"
	record.Decision = "private decision proof"
	record.LocalReceipt = "private receipt proof"
	record.LocalInventory.LocalOperationID = record.Scope.LocalOperationID
	record.LocalInventory.LocalCopyHeld = true
	public := PublicPrivacy(record)
	require.False(t, public.LocalCopyHeld, "an overlapping hold does not grant this operation a release action")
	raw, err := json.Marshal(public)
	require.NoError(t, err)
	for _, value := range []string{record.LocalActor.Reference, record.LocalActor.AuthorityVersion, record.LocalPrepared, record.Decision, record.LocalReceipt, record.LocalInventory.Fingerprint} {
		require.NotContains(t, string(raw), value)
	}
	peer := peerPrivacy(record)
	require.Nil(t, peer.Scope.LocalOperationID)
	require.Nil(t, peer.Inventory.LocalOperationID)
	raw, err = json.Marshal(peer)
	require.NoError(t, err)
	require.NotContains(t, string(raw), record.LocalActor.Reference)
	require.NotContains(t, string(raw), record.LocalActor.AuthorityVersion)

	// A local upgrade after approval must not change the peer's signed scope.
	record.LocalRetirementUpgrade = true
	require.True(t, PublicPrivacy(record).RetireCredential)
	record.LocalRetiresMember = true
	public = PublicPrivacy(record)
	require.True(t, public.RetireSpace)
	require.False(t, public.RetireCredential)
	require.Equal(t, peer, peerPrivacy(record))
}
