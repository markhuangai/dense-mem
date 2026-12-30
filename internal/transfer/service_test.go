package transfer

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	semantic "github.com/markhuangai/dense-mem/internal/semanticwrite/contract"
	semanticservice "github.com/markhuangai/dense-mem/internal/service/semanticwrite"
	"github.com/stretchr/testify/require"
)

type transferAuthorityFunc func(context.Context, Actor) error

func (f transferAuthorityFunc) CheckControlAuthority(ctx context.Context, actor Actor) error {
	return f(ctx, actor)
}

type transferPeerFunc func(context.Context, string, WireRequest) (*WireReply, time.Duration, error)

func (f transferPeerFunc) Exchange(ctx context.Context, address string, request WireRequest) (*WireReply, time.Duration, error) {
	return f(ctx, address, request)
}

type transferFinishedAttempt struct {
	Claim  Job
	Next   time.Time
	Reason string
	Retry  bool
}
type transferServiceRepository struct {
	Repository
	identity               *PrivateIdentity
	pairing                Pairing
	review                 Review
	job                    Job
	receipt                *Job
	inventory              Inventory
	destinationFingerprint string
	nonces                 map[uuid.UUID]bool
	confirmCalls           int
	resumeCalls            int
	renewCalls             int
	pauseCalls             int
	releaseCalls           int
	partReads              int
	partOrdinals           []int
	partSnapshots          []uuid.UUID
	peerStates             []Job
	buildError             error
	choiceReads            int
	comparisonReads        int
	compare                func(Comparison) (*Comparison, error)
	finishes               []transferFinishedAttempt
}

func (r *transferServiceRepository) Identity(context.Context) (*PrivateIdentity, error) {
	return r.identity, nil
}
func (r *transferServiceRepository) GetPairing(_ context.Context, id uuid.UUID) (*Pairing, error) {
	if id != r.pairing.Request.ID {
		return nil, ErrNotFound
	}
	value := r.pairing
	return &value, nil
}
func (r *transferServiceRepository) GetReview(_ context.Context, id uuid.UUID) (*Review, error) {
	if id != r.review.ID {
		return nil, ErrNotFound
	}
	value := r.review
	return &value, nil
}
func (r *transferServiceRepository) GetJob(_ context.Context, id uuid.UUID) (*Job, error) {
	if id != r.job.ID {
		return nil, ErrNotFound
	}
	value := r.job
	return &value, nil
}
func (r *transferServiceRepository) ConfirmationReceipt(context.Context, Actor, Confirmation) (*Job, error) {
	return r.receipt, nil
}
func (r *transferServiceRepository) InspectDestination(context.Context, Inventory, string, string) (string, []ProviderMapping, []Finding, error) {
	return r.destinationFingerprint, nil, nil, nil
}
func (r *transferServiceRepository) InspectSource(_ context.Context, team uuid.UUID, _ string) (*Inventory, error) {
	if team != r.inventory.TeamID {
		return nil, ErrDenied
	}
	value := r.inventory
	return &value, nil
}
func (r *transferServiceRepository) ResolveChoice(_ context.Context, id uuid.UUID, choice string) (uuid.UUID, error) {
	r.choiceReads++
	if id != r.pairing.Request.ID || choice != r.review.Choice {
		return uuid.Nil, ErrDenied
	}
	return r.inventory.TeamID, nil
}
func (r *transferServiceRepository) Confirm(_ context.Context, actor Actor, review Review, confirmation Confirmation) (*Job, error) {
	r.confirmCalls++
	value := r.job
	value.Actor = actor
	value.Review = review
	return &value, nil
}
func (r *transferServiceRepository) Resume(context.Context, Actor, uuid.UUID) (*Job, error) {
	r.resumeCalls++
	value := r.job
	return &value, nil
}
func (r *transferServiceRepository) Renew(context.Context, Actor, uuid.UUID) (*Job, error) {
	r.renewCalls++
	value := r.job
	return &value, nil
}
func (r *transferServiceRepository) ApprovePause(context.Context, Actor, uuid.UUID, string) (*Job, error) {
	r.pauseCalls++
	value := r.job
	return &value, nil
}
func (r *transferServiceRepository) Release(_ context.Context, _ Actor, id uuid.UUID, version, proof string) (*Job, error) {
	r.releaseCalls++
	r.job.Phase = Released
	r.job.Decision = proof
	value := r.job
	return &value, nil
}
func (r *transferServiceRepository) SourceInvalidated(context.Context, uuid.UUID) (bool, error) {
	return false, nil
}
func (r *transferServiceRepository) AbortInvalidated(context.Context, Job, string) (*Job, error) {
	return nil, ErrConflict
}
func (r *transferServiceRepository) AcceptNonce(_ context.Context, _ uuid.UUID, id uuid.UUID, _ time.Time) error {
	if r.nonces[id] {
		return ErrDenied
	}
	r.nonces[id] = true
	return nil
}
func (r *transferServiceRepository) BuildSnapshotBatch(context.Context, Job) error {
	return r.buildError
}
func (r *transferServiceRepository) FinishAttempt(_ context.Context, claim Job, next *time.Time, reason string, retry bool) error {
	r.finishes = append(r.finishes, transferFinishedAttempt{Claim: claim, Next: *next, Reason: reason, Retry: retry})
	return nil
}
func (r *transferServiceRepository) ReadPart(_ context.Context, _ uuid.UUID, snapshot uuid.UUID, ordinal int) (*Part, error) {
	r.partReads++
	r.partOrdinals = append(r.partOrdinals, ordinal)
	r.partSnapshots = append(r.partSnapshots, snapshot)
	return nil, ErrIntegrity
}
func (r *transferServiceRepository) SavePeerState(_ context.Context, _ Job, peer Job) error {
	r.peerStates = append(r.peerStates, peer)
	return nil
}

func (r *transferServiceRepository) CheckpointPeerStep(context.Context, Job) error {
	return nil
}

type transferServiceFixture struct {
	A, B         *Service
	ARepo, BRepo *transferServiceRepository
	Actor        Actor
	Confirmation Confirmation
	Now          time.Time
}

func newTransferServiceFixture(t *testing.T) transferServiceFixture {
	t.Helper()
	actor, review, confirmation, now := transferReviewFixture(t)
	a, err := GenerateIdentity()
	require.NoError(t, err)
	b, err := GenerateIdentity()
	require.NoError(t, err)
	review.Source, review.Destination = a.Public, b.Public
	review.Inventory.Fingerprint, err = InventoryFingerprint(review.Inventory)
	require.NoError(t, err)
	review.ScopeFingerprint, err = ScopeFingerprint(review)
	require.NoError(t, err)
	review.Version, err = ReviewVersion(review)
	require.NoError(t, err)
	confirmation.Version = review.Version
	request := PairingRequest{Protocol: Protocol, ID: review.PairingID, Destination: b.Public, SourceBase: "https://source.example.test", Challenge: "bounded-local-pairing-challenge", Purpose: "preview", ExpiresAt: now.Add(PairingTTL)}
	job := Job{ID: uuid.New(), PairingID: review.PairingID, Direction: "destination", Actor: actor, Review: review, Phase: AwaitingSource, ExpiresAt: now.Add(GrantTTL)}
	left := &transferServiceRepository{identity: a, pairing: Pairing{Request: request, Source: &a.Public, Actor: actor, Direction: "source", Verified: true, ExpiresAt: now.Add(GrantTTL)}, review: review, job: job, inventory: review.Inventory, nonces: map[uuid.UUID]bool{}}
	left.job.Direction = "source"
	right := &transferServiceRepository{identity: b, pairing: Pairing{Request: request, Source: &a.Public, Actor: actor, Direction: "destination", Verified: true, ExpiresAt: now.Add(GrantTTL)}, review: review, job: job, inventory: review.Inventory, destinationFingerprint: review.DestinationFingerprint, nonces: map[uuid.UUID]bool{}}
	authority := transferAuthorityFunc(func(_ context.Context, current Actor) error {
		if !SameActor(actor, current) {
			return ErrDenied
		}
		return nil
	})
	source := NewService(left, nil, authority, nil, nil)
	destination := NewService(right, transferPeerFunc(func(ctx context.Context, _ string, wire WireRequest) (*WireReply, time.Duration, error) {
		reply, err := source.HandlePeer(ctx, wire)
		return reply, 0, err
	}), authority, nil, nil)
	source.now = func() time.Time { return now }
	destination.now = func() time.Time { return now }
	return transferServiceFixture{A: source, B: destination, ARepo: left, BRepo: right, Actor: actor, Confirmation: confirmation, Now: now}
}

func TestTeamTransferServiceRequiresCurrentScopeBeforeConfirmation(t *testing.T) {
	tests := []struct {
		name   string
		change func(*transferServiceFixture)
		want   error
	}{
		{"missing compatibility", func(f *transferServiceFixture) { f.Confirmation.CompatibilityAccepted = false }, ErrDenied},
		{"missing full scope", func(f *transferServiceFixture) { f.Confirmation.ScopeAccepted = false }, ErrDenied},
		{"missing warning", func(f *transferServiceFixture) { f.Confirmation.Warnings = nil }, ErrDenied},
		{"stale version", func(f *transferServiceFixture) { f.Confirmation.Version = Digest([]byte("stale")) }, ErrStale},
		{"expired review", func(f *transferServiceFixture) { f.B.now = func() time.Time { return f.BRepo.review.ExpiresAt } }, ErrStale},
		{"source equal-count drift", func(f *transferServiceFixture) {
			f.ARepo.inventory.TeamName = "Engineering renamed"
			var err error
			f.ARepo.inventory.Fingerprint, err = InventoryFingerprint(f.ARepo.inventory)
			require.NoError(t, err)
		}, ErrStale},
		{"unverified source fingerprint", func(f *transferServiceFixture) {
			f.ARepo.inventory.Fingerprint = Digest([]byte("unverified source row"))
		}, ErrIntegrity},
		{"destination equal-count drift", func(f *transferServiceFixture) {
			f.BRepo.destinationFingerprint = Digest([]byte("changed destination row"))
		}, ErrStale},
		{"revoked operator", func(f *transferServiceFixture) {
			f.B.authority = transferAuthorityFunc(func(context.Context, Actor) error { return ErrDenied })
		}, ErrDenied},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newTransferServiceFixture(t)
			test.change(&f)
			_, err := f.B.Confirm(t.Context(), f.Actor, f.Confirmation)
			require.ErrorIs(t, err, test.want)
			require.Zero(t, f.BRepo.confirmCalls)
		})
	}
	f := newTransferServiceFixture(t)
	job, err := f.B.Confirm(t.Context(), f.Actor, f.Confirmation)
	require.NoError(t, err)
	require.Equal(t, f.BRepo.job.ID, job.ID)
	require.Equal(t, f.Confirmation.Version, job.Review.Version)
	require.Equal(t, 1, f.BRepo.confirmCalls)
	f.BRepo.receipt = job
	f.B.peer = transferPeerFunc(func(context.Context, string, WireRequest) (*WireReply, time.Duration, error) {
		t.Fatal("a stored matching confirmation must not contact the peer")
		return nil, 0, ErrDenied
	})
	replayed, err := f.B.Confirm(t.Context(), f.Actor, f.Confirmation)
	require.NoError(t, err)
	require.Equal(t, job.ID, replayed.ID)
	require.Equal(t, 1, f.BRepo.confirmCalls)
}

func TestTeamTransferServiceRecoveryChecksBothCurrentAndDelegatedAuthority(t *testing.T) {
	for _, operation := range []string{"resume", "renew"} {
		t.Run(operation, func(t *testing.T) {
			f := newTransferServiceFixture(t)
			fresh := f.Actor
			fresh.Reference = "fresh-current-control-session"
			checked := []string{}
			f.B.authority = transferAuthorityFunc(func(_ context.Context, current Actor) error {
				checked = append(checked, current.Reference)
				if current.Reference == f.Actor.Reference {
					return ErrDenied
				}
				return nil
			})
			var err error
			if operation == "resume" {
				_, err = f.B.Resume(t.Context(), fresh, f.BRepo.job.ID)
			} else {
				_, err = f.B.Renew(t.Context(), fresh, f.BRepo.job.ID)
			}
			require.ErrorIs(t, err, ErrDenied)
			require.Equal(t, []string{fresh.Reference, f.Actor.Reference}, checked)
			require.Zero(t, f.BRepo.resumeCalls+f.BRepo.renewCalls)
			checked = nil
			f.B.authority = transferAuthorityFunc(func(_ context.Context, current Actor) error { checked = append(checked, current.Reference); return nil })
			var result *Job
			if operation == "resume" {
				result, err = f.B.Resume(t.Context(), fresh, f.BRepo.job.ID)
			} else {
				result, err = f.B.Renew(t.Context(), fresh, f.BRepo.job.ID)
			}
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, []string{fresh.Reference, f.Actor.Reference}, checked)
			require.Equal(t, 1, f.BRepo.resumeCalls+f.BRepo.renewCalls)
		})
	}
}

func TestTeamTransferServicePauseAndReleaseRequireCurrentAuthorityAndPreparedProof(t *testing.T) {
	f := newTransferServiceFixture(t)
	f.A.authority = transferAuthorityFunc(func(context.Context, Actor) error { return ErrDenied })
	_, err := f.A.Pause(t.Context(), f.Actor, f.ARepo.job.ID, f.ARepo.review.Version)
	require.ErrorIs(t, err, ErrDenied)
	require.Zero(t, f.ARepo.pauseCalls)
	f.A.authority = transferAuthorityFunc(func(context.Context, Actor) error { return nil })
	_, err = f.A.Pause(t.Context(), f.Actor, f.ARepo.job.ID, f.ARepo.review.Version)
	require.NoError(t, err)
	require.Equal(t, 1, f.ARepo.pauseCalls)
	_, err = f.A.Release(t.Context(), f.Actor, f.ARepo.job.ID, f.ARepo.review.Version)
	require.ErrorIs(t, err, ErrConflict)
	part := Part{SnapshotID: uuid.New(), Ordinal: 0, Data: []byte("x"), Spans: []PartSpan{{Section: 0, CopyID: Digest([]byte("row")), Bytes: 1, RowBytes: 1}}}
	part.Digest = PartDigest(part)
	f.ARepo.job.Manifest = &Manifest{SnapshotID: part.SnapshotID, TeamID: f.ARepo.review.Inventory.TeamID, ReviewVersion: f.ARepo.review.Version,
		Fingerprint: f.ARepo.review.Inventory.Fingerprint, Schema: f.ARepo.review.Inventory.Schema, Rows: f.ARepo.review.Inventory.Rows, Bytes: 1, Parts: []PartDescriptor{{Ordinal: 0, Bytes: 1, Digest: part.Digest}}}
	prepared, err := ReceiptFor(f.ARepo.job, Digest([]byte("prepared destination")), "prepared")
	require.NoError(t, err)
	f.ARepo.job.PreparedReceipt, err = Sign(f.BRepo.identity, prepared)
	require.NoError(t, err)
	f.ARepo.job.Phase = AwaitingHandoff
	wrong := prepared
	wrong.TeamID = uuid.New()
	f.ARepo.job.PreparedReceipt, err = Sign(f.BRepo.identity, wrong)
	require.NoError(t, err)
	_, err = f.A.Release(t.Context(), f.Actor, f.ARepo.job.ID, f.ARepo.review.Version)
	require.ErrorIs(t, err, ErrIntegrity)
	require.Zero(t, f.ARepo.releaseCalls)
	f.ARepo.job.PreparedReceipt, err = Sign(f.BRepo.identity, prepared)
	require.NoError(t, err)
	released, err := f.A.Release(t.Context(), f.Actor, f.ARepo.job.ID, f.ARepo.review.Version)
	require.NoError(t, err)
	proof := released.Decision
	require.NotEmpty(t, proof)
	var receipt ReadyReceipt
	require.NoError(t, Verify(f.ARepo.identity.Public, proof, &receipt))
	require.NoError(t, ValidateReceipt(*released, receipt, "release"))
	replayed, err := f.A.Release(t.Context(), f.Actor, f.ARepo.job.ID, f.ARepo.review.Version)
	require.NoError(t, err)
	require.Equal(t, proof, replayed.Decision)
	require.Equal(t, 1, f.ARepo.releaseCalls)
	f.ARepo.pairing.Revoked = true
	f.ARepo.job.ExpiresAt = f.Now
	f.BRepo.job.Manifest = f.ARepo.job.Manifest
	f.BRepo.job.Phase = AwaitingHandoff
	recovered, err := f.B.sourceStatus(t.Context(), f.BRepo.pairing, f.BRepo.job)
	require.NoError(t, err)
	require.Equal(t, proof, recovered.Decision)
	require.Equal(t, Released, recovered.Job.Phase)
	require.Nil(t, recovered.Job.Manifest)
}

func TestTeamTransferServicePeerRejectsForgedExpiredAndReplayedMessages(t *testing.T) {
	f := newTransferServiceFixture(t)
	_, err := f.B.Preview(t.Context(), f.Actor, f.BRepo.pairing.Request.ID, Selection{})
	require.ErrorIs(t, err, ErrInvalid)
	_, err = f.B.call(t.Context(), f.BRepo.pairing, uuid.Nil, "inventory", Selection{Choice: "not-authorized"}, &Inventory{})
	require.ErrorIs(t, err, ErrDenied)
	message, err := newMessage(f.BRepo.identity, f.ARepo.identity.Public.ID, f.ARepo.pairing.Request.ID, uuid.Nil, "inventory", Selection{Choice: f.ARepo.review.Choice}, f.Now)
	require.NoError(t, err)
	message.Schema = f.BRepo.inventory.Schema
	envelope, err := Seal(f.BRepo.identity, f.ARepo.identity.Public, message)
	require.NoError(t, err)
	_, err = f.A.HandlePeer(t.Context(), WireRequest{PairingID: f.ARepo.pairing.Request.ID, Envelope: envelope})
	require.NoError(t, err)
	_, err = f.A.HandlePeer(t.Context(), WireRequest{PairingID: f.ARepo.pairing.Request.ID, Envelope: envelope})
	require.ErrorIs(t, err, ErrDenied)
	message.Nonce = uuid.New()
	message.ExpiresAt = f.Now
	envelope, err = Seal(f.BRepo.identity, f.ARepo.identity.Public, message)
	require.NoError(t, err)
	_, err = f.A.HandlePeer(t.Context(), WireRequest{PairingID: f.ARepo.pairing.Request.ID, Envelope: envelope})
	require.ErrorIs(t, err, ErrDenied)
	third, err := GenerateIdentity()
	require.NoError(t, err)
	message.ExpiresAt = f.Now.Add(time.Minute)
	message.Nonce = uuid.New()
	envelope, err = Seal(third, f.ARepo.identity.Public, message)
	require.NoError(t, err)
	_, err = f.A.HandlePeer(t.Context(), WireRequest{PairingID: f.ARepo.pairing.Request.ID, Envelope: envelope})
	require.ErrorIs(t, err, ErrDenied)
}

func TestTeamTransferExpiredDownloadGrantRetainsOnlyDecisionRecovery(t *testing.T) {
	f := newTransferServiceFixture(t)
	f.ARepo.job.Phase = Snapshotting
	f.ARepo.job.ExpiresAt = f.Now
	f.ARepo.pairing.Revoked = true
	_, err := f.B.sourceStatus(t.Context(), f.BRepo.pairing, f.BRepo.job)
	require.ErrorIs(t, err, ErrDenied)
	abort := ReadyReceipt{Protocol: Protocol, JobID: f.ARepo.job.ID, SourceID: f.ARepo.review.Source.ID, DestinationID: f.ARepo.review.Destination.ID,
		TeamID: f.ARepo.review.Inventory.TeamID, ReviewVersion: f.ARepo.review.Version, Decision: "abort"}
	f.ARepo.job.Decision, err = Sign(f.ARepo.identity, abort)
	require.NoError(t, err)
	f.ARepo.job.Phase = Aborted
	status, err := f.B.sourceStatus(t.Context(), f.BRepo.pairing, f.BRepo.job)
	require.NoError(t, err)
	require.Equal(t, f.ARepo.job.Decision, status.Decision)
	require.Equal(t, Aborted, status.Job.Phase)
	require.Nil(t, status.Job.Manifest)
	require.Empty(t, status.Job.Actor.Reference)
	require.Equal(t, uuid.Nil, status.Job.Review.Inventory.TeamID)
	require.Zero(t, status.Job.Review.Inventory.Rows)
	raw, err := json.Marshal(status)
	require.NoError(t, err)
	require.NotContains(t, string(raw), f.Actor.Reference)
	require.NotContains(t, string(raw), f.Actor.AuthorityVersion)
	require.Zero(t, f.ARepo.partReads)
}

func TestTeamTransferWorkerClockExpiryLeaseLossAndRetryLimit(t *testing.T) {
	f := newTransferServiceFixture(t)
	f.BRepo.job.Phase = Downloading
	f.BRepo.job.Attempts = MaxRetries - 1
	f.B.peer = transferPeerFunc(func(context.Context, string, WireRequest) (*WireReply, time.Duration, error) {
		return nil, 0, &PeerFailure{Reason: "connection_failed", Transient: true, RetryAfter: 7 * time.Second}
	})
	f.B.runClaim(t.Context(), f.BRepo.job)
	require.Len(t, f.BRepo.finishes, 1)
	finished := f.BRepo.finishes[0]
	require.True(t, finished.Retry)
	require.Equal(t, "connection_failed", finished.Reason)
	require.False(t, finished.Next.Before(f.Now.Add(7*time.Second)))
	require.False(t, finished.Next.After(f.Now.Add(time.Minute)))
	state := ApplyAttemptOutcome(f.BRepo.job, finished.Claim, finished.Reason, finished.Retry)
	require.Equal(t, Interrupted, state.Phase)
	require.Equal(t, Downloading, state.ResumePhase)
	require.Equal(t, MaxRetries, state.Attempts)
	f.BRepo.finishes = nil
	f.BRepo.job.ExpiresAt = f.Now.Add(5 * time.Second)
	f.B.runClaim(t.Context(), f.BRepo.job)
	require.Len(t, f.BRepo.finishes, 1)
	finished = f.BRepo.finishes[0]
	require.False(t, finished.Retry)
	require.Equal(t, "authorization_expired", finished.Reason)
	require.Equal(t, Attention, ApplyAttemptOutcome(f.BRepo.job, finished.Claim, finished.Reason, finished.Retry).Phase)
	f.ARepo.job.Phase = Snapshotting
	f.ARepo.buildError = ErrLeaseLost
	f.A.runClaim(t.Context(), f.ARepo.job)
	require.Empty(t, f.ARepo.finishes, "a worker that lost its lease must not release a newer claim")
	claim := Job{Phase: Downloading, Attempts: MaxRetries - 1, VerifiedParts: 3, LastReason: "connection_failed"}
	progressed := claim
	progressed.VerifiedParts++
	reset := ApplyAttemptOutcome(progressed, claim, "", false)
	require.Zero(t, reset.Attempts)
	require.Empty(t, reset.LastReason)
	for _, attempts := range []int{0, MaxRetries - 2} {
		current := claim
		current.Attempts = attempts
		require.Equal(t, Downloading, ApplyAttemptOutcome(current, current, "connection_failed", true).Phase)
	}
}

func TestTeamTransferWorkerRestartPullsSavedOrdinalAndHonorsSourceAbort(t *testing.T) {
	f := newTransferServiceFixture(t)
	manifest := &Manifest{SnapshotID: uuid.New(), TeamID: f.BRepo.review.Inventory.TeamID, ReviewVersion: f.BRepo.review.Version,
		Fingerprint: f.BRepo.review.Inventory.Fingerprint, Schema: f.BRepo.review.Inventory.Schema, Rows: f.BRepo.review.Inventory.Rows, Bytes: 3,
		Parts: []PartDescriptor{{Ordinal: 0, Bytes: 1, Digest: Digest([]byte("part zero"))}, {Ordinal: 1, Bytes: 1, Digest: Digest([]byte("part one"))}, {Ordinal: 2, Bytes: 1, Digest: Digest([]byte("part two"))}}}
	f.BRepo.job.Phase = Downloading
	f.BRepo.job.Manifest = manifest
	f.BRepo.job.VerifiedParts = 2
	f.ARepo.job.Phase = Downloading
	f.ARepo.job.Manifest = manifest
	restarted := NewService(f.BRepo, f.B.peer, f.B.authority, nil, nil)
	restarted.now = func() time.Time { return f.Now }
	err := restarted.step(t.Context(), f.BRepo.job)
	require.ErrorIs(t, err, ErrIntegrity)
	require.Equal(t, []int{2}, f.ARepo.partOrdinals)
	require.Equal(t, []uuid.UUID{manifest.SnapshotID}, f.ARepo.partSnapshots)
	abort := ReadyReceipt{Protocol: Protocol, JobID: f.ARepo.job.ID, SourceID: f.ARepo.review.Source.ID, DestinationID: f.ARepo.review.Destination.ID,
		TeamID: f.ARepo.review.Inventory.TeamID, ReviewVersion: f.ARepo.review.Version, SnapshotID: manifest.SnapshotID, Decision: "abort"}
	f.ARepo.job.Decision, err = Sign(f.ARepo.identity, abort)
	require.NoError(t, err)
	f.ARepo.job.Phase = Aborted
	err = restarted.step(t.Context(), f.BRepo.job)
	require.NoError(t, err)
	require.Equal(t, []int{2}, f.ARepo.partOrdinals, "a verified source abort stops further payload requests")
	require.Len(t, f.BRepo.peerStates, 1)
	require.Equal(t, Aborted, f.BRepo.peerStates[0].Phase)
	require.Equal(t, f.ARepo.job.Decision, f.BRepo.peerStates[0].Decision)
}

func TestTeamTransferPreparedRecoveryWaitsAfterExpiryAndRetriesOnlyMetadata(t *testing.T) {
	f := newTransferServiceFixture(t)
	f.BRepo.job.Phase = AwaitingHandoff
	f.BRepo.job.PreparedReceipt = "saved-prepared-checkpoint"
	f.BRepo.job.ExpiresAt = f.Now
	f.BRepo.pairing.Revoked = true
	f.ARepo.job.Phase = AwaitingHandoff
	f.ARepo.job.ExpiresAt = f.Now
	f.B.authority = transferAuthorityFunc(func(context.Context, Actor) error { return ErrDenied })
	require.NoError(t, f.B.step(t.Context(), f.BRepo.job), "prepared custody waits for A's decision independently of spent download access")
	require.Empty(t, f.BRepo.peerStates)
	require.Zero(t, f.ARepo.partReads)
	f.B.peer = transferPeerFunc(func(context.Context, string, WireRequest) (*WireReply, time.Duration, error) {
		return nil, 0, &PeerFailure{Reason: "connection_failed", Transient: true}
	})
	f.B.runClaim(t.Context(), f.BRepo.job)
	require.Len(t, f.BRepo.finishes, 1)
	finished := f.BRepo.finishes[0]
	require.True(t, finished.Retry)
	require.Equal(t, "connection_failed", finished.Reason)
	require.Equal(t, AwaitingHandoff, ApplyAttemptOutcome(f.BRepo.job, finished.Claim, finished.Reason, finished.Retry).Phase)
	f.B.peer = transferPeerFunc(func(ctx context.Context, _ string, wire WireRequest) (*WireReply, time.Duration, error) {
		reply, err := f.A.HandlePeer(ctx, wire)
		return reply, 0, err
	})
	f.ARepo.job.Phase = Released
	f.ARepo.job.Decision = "not-a-signed-decision"
	_, err := f.B.sourceStatus(t.Context(), f.BRepo.pairing, f.BRepo.job)
	require.Error(t, err)
	require.Empty(t, f.BRepo.peerStates)
	require.Zero(t, f.ARepo.partReads)
}

func TestTeamTransferDecisionRecoveryCannotAuthorizePayloadPhases(t *testing.T) {
	for _, phase := range []Phase{AwaitingSource, Snapshotting, Downloading, Validating, Rebuilding, Preparing, AwaitingRebuild, ReviewRequired, Completed, Aborted} {
		job := Job{Direction: "destination", Phase: phase, PreparedReceipt: "stored-prepared", Decision: "stored-decision"}
		require.False(t, DecisionRecovery(job), "phase %s must not inherit receipt authority", phase)
	}
	prepared := Job{Direction: "destination", Phase: AwaitingHandoff, PreparedReceipt: "stored-prepared"}
	require.True(t, DecisionRecovery(prepared))
	prepared.Phase = Interrupted
	prepared.ResumePhase = AwaitingHandoff
	require.True(t, DecisionRecovery(prepared))
	prepared.ResumePhase = Downloading
	require.False(t, DecisionRecovery(prepared))
	prepared.Direction = "source"
	prepared.Phase = AwaitingHandoff
	require.False(t, DecisionRecovery(prepared))
	for _, phase := range []Phase{AwaitingRebuild, ReviewRequired, Snapshotting, Completed, Aborted} {
		require.False(t, ResumablePhase("destination", phase))
	}
}

func TestTeamTransferLocalRebuildRequiresAValidRelease(t *testing.T) {
	f := newTransferServiceFixture(t)
	f.BRepo.job.Phase = Rebuilding
	f.BRepo.job.Decision = "forged-release"
	called := false
	f.B.peer = transferPeerFunc(func(context.Context, string, WireRequest) (*WireReply, time.Duration, error) {
		called = true
		return nil, 0, ErrPeerUnavailable
	})
	require.ErrorIs(t, f.B.step(t.Context(), f.BRepo.job), ErrDenied)
	require.False(t, called)
}

type transferRebuildTestRepository struct {
	batch       *RebuildBatch
	beginErr    error
	completeErr error
	begins      int
	completed   []semantic.Result
	ambiguous   int
}

func (r *transferRebuildTestRepository) BeginRebuildBatch(context.Context, Job, RebuildConfiguration) (*RebuildBatch, error) {
	r.begins++
	return r.batch, r.beginErr
}
func (r *transferRebuildTestRepository) CompleteRebuildBatch(_ context.Context, _ Job, _ RebuildBatch, result semantic.Result) error {
	r.completed = append(r.completed, result)
	return r.completeErr
}
func (r *transferRebuildTestRepository) MarkRebuildAmbiguous(context.Context, Job, RebuildBatch) error {
	r.ambiguous++
	return nil
}

type transferRebuildTestProvider struct {
	calls   int
	invalid bool
}

func (p *transferRebuildTestProvider) IsAvailable() bool { return true }
func (p *transferRebuildTestProvider) ModelName() string { return "model" }
func (p *transferRebuildTestProvider) Dimensions() int   { return 2 }
func (p *transferRebuildTestProvider) EmbedBatch(context.Context, []string) ([]semantic.IndexedEmbedding, string, error) {
	p.calls++
	if p.invalid {
		return nil, "model", nil
	}
	return []semantic.IndexedEmbedding{{Index: 0, Vector: []float32{1, 0}}}, "model", nil
}

func TestTeamTransferRebuilderConsentAndUnknownProviderOutcome(t *testing.T) {
	f := newTransferServiceFixture(t)
	configuration := RebuildConfiguration{Contract: SearchContract{Fingerprint: Digest([]byte("contract")), Model: "model", Dimensions: 2}, ProviderFingerprint: Digest([]byte("deployment"))}
	job := f.BRepo.job
	job.Manifest = &Manifest{SnapshotID: uuid.New()}
	job.Phase = Rebuilding
	job.RebuildReview = &RebuildReview{Version: Digest([]byte("consent")), Contract: configuration.Contract, ProviderFingerprint: configuration.ProviderFingerprint}
	plan := semantic.Plan{Fence: semantic.Fence{Model: "model", Dimensions: 2, EmbeddingContractID: "embedding", SearchGenerationID: "generation", SearchGenerationVersion: 1}, Timeout: time.Second,
		Documents: []semantic.Document{{Hash: Digest([]byte("exact source")), Text: "exact source"}}}
	repository := &transferRebuildTestRepository{batch: &RebuildBatch{ID: uuid.New(), ConsentVersion: job.RebuildReview.Version, Plan: plan}}
	provider := &transferRebuildTestProvider{}
	rebuilder := NewSearchRebuilder(repository, semanticservice.NewExecutor(provider), func(context.Context) (RebuildConfiguration, error) { return configuration, nil })
	_, err := rebuilder.RebuildBatch(t.Context(), job)
	require.ErrorIs(t, err, ErrStale)
	require.Zero(t, provider.calls)
	require.Zero(t, repository.begins)
	job.RebuildApproved = job.RebuildReview.Version
	changed := configuration
	changed.Contract.Fingerprint = Digest([]byte("changed contract"))
	stale := NewSearchRebuilder(repository, semanticservice.NewExecutor(provider), func(context.Context) (RebuildConfiguration, error) { return changed, nil })
	_, err = stale.RebuildBatch(t.Context(), job)
	require.ErrorIs(t, err, ErrStale)
	require.Zero(t, provider.calls)
	provider.invalid = true
	_, err = rebuilder.RebuildBatch(t.Context(), job)
	require.ErrorIs(t, err, ErrProviderOutcomeUnknown)
	require.ErrorIs(t, err, semanticservice.ErrProviderResponseInvalid)
	require.Equal(t, 1, provider.calls)
	require.Equal(t, 1, repository.ambiguous)
	require.Empty(t, repository.completed)
	repository.beginErr = ErrProviderOutcomeUnknown
	_, err = rebuilder.RebuildBatch(t.Context(), job)
	require.ErrorIs(t, err, ErrProviderOutcomeUnknown)
	require.Equal(t, 1, provider.calls)
	repository.beginErr = nil
	provider.invalid = false
	done, err := rebuilder.RebuildBatch(t.Context(), job)
	require.NoError(t, err)
	require.False(t, done)
	require.Len(t, repository.completed, 1)
	require.Equal(t, plan.Fence, repository.completed[0].Fence)
	require.Equal(t, plan.Documents[0].Hash, repository.completed[0].Embeddings[0].DocumentHash)
	repository.batch = nil
	done, err = rebuilder.RebuildBatch(t.Context(), job)
	require.NoError(t, err)
	require.True(t, done)
	require.Equal(t, 2, provider.calls)
	repository.batch = &RebuildBatch{ID: uuid.New(), ConsentVersion: job.RebuildReview.Version, Plan: plan}
	repository.completeErr = ErrLeaseLost
	_, err = rebuilder.RebuildBatch(t.Context(), job)
	require.ErrorIs(t, err, ErrProviderOutcomeUnknown)
	require.ErrorIs(t, err, ErrLeaseLost)
}

func (r *transferServiceRepository) ComparisonProgress(context.Context, uuid.UUID, string, string, int) (*ComparisonCheckpoint, error) {
	r.comparisonReads++
	return &ComparisonCheckpoint{}, nil
}
func (r *transferServiceRepository) CompareSource(_ context.Context, _ uuid.UUID, _ string, page Comparison) (*Comparison, error) {
	return r.compare(page)
}
func (r *transferServiceRepository) CompareDestination(context.Context, string, Comparison) ([]Finding, error) {
	return nil, nil
}

func (r *transferServiceRepository) Schema(context.Context) (string, error) {
	return r.inventory.Schema, nil
}

func TestTeamTransferHostCompatibilityAndSelection(t *testing.T) {
	f := newTransferServiceFixture(t)
	ctx := t.Context()
	source, err := f.A.PublicIdentity(ctx, f.Actor)
	require.NoError(t, err)
	require.Equal(t, f.ARepo.identity.Public.Fingerprint, source.Fingerprint)
	_, err = f.A.PublicIdentity(ctx, Actor{})
	require.ErrorIs(t, err, ErrDenied)
	id := f.BRepo.pairing.Request.ID
	f.ARepo.pairing.Choices = []Choice{{Reference: f.ARepo.review.Choice, Name: "Engineering"}}
	peer := f.B.peer
	calls := 0
	f.B.peer = transferPeerFunc(func(ctx context.Context, address string, request WireRequest) (*WireReply, time.Duration, error) {
		calls++
		return peer.Exchange(ctx, address, request)
	})
	check, err := f.B.CheckHost(ctx, f.Actor, id)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Equal(t, f.ARepo.pairing.Choices, check.Choices)
	f.BRepo.inventory.Schema = "incompatible"
	check, err = f.B.CheckHost(ctx, f.Actor, id)
	require.NoError(t, err)
	require.Empty(t, check.Choices)
	require.Equal(t, "blocked", ReviewStatus(check.Findings))
	f.BRepo.pairing.Verified = false
	f.BRepo.pairing.Source = nil
	f.BRepo.inventory.Schema = f.ARepo.inventory.Schema
	check, err = f.B.CheckHost(ctx, f.Actor, id)
	require.NoError(t, err)
	require.Empty(t, check.Choices)
	other, err := GenerateIdentity()
	require.NoError(t, err)
	for _, identity := range []Identity{other.Public, f.BRepo.identity.Public, {}} {
		_, err := f.B.PinSource(ctx, f.Actor, id, identity)
		require.ErrorIs(t, err, ErrDenied)
	}
	f.ARepo.pairing.Revoked = true
	_, err = f.B.PinSource(ctx, f.Actor, id, *source)
	require.ErrorIs(t, err, ErrDenied)
	f.BRepo.pairing.ExpiresAt = f.Now
	_, err = f.B.CheckHost(ctx, f.Actor, id)
	require.ErrorIs(t, err, ErrDenied)
	_, err = f.B.PinSource(ctx, f.Actor, uuid.New(), *source)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestTeamTransferReviewRecoveryRequiresCurrentJobAndOwner(t *testing.T) {
	f := newTransferServiceFixture(t)
	ctx := t.Context()
	job, err := f.B.Job(ctx, f.Actor, f.BRepo.job.ID)
	require.NoError(t, err)
	review, err := f.B.Review(ctx, f.Actor, job.Review.ID)
	require.NoError(t, err)
	require.Equal(t, job.Review.Version, review.Version)
	_, err = f.B.RefreshReview(ctx, f.Actor, job.ID)
	require.ErrorIs(t, err, ErrConflict)
	f.BRepo.job.Phase = ReviewRequired
	f.BRepo.job.Actor.Reference = "different operator"
	_, err = f.B.RefreshReview(ctx, f.Actor, job.ID)
	require.ErrorIs(t, err, ErrConflict)
	_, err = f.B.RefreshRebuildReview(ctx, f.Actor, job.ID)
	require.ErrorIs(t, err, ErrDenied)
	_, err = f.B.Rebuild(ctx, f.Actor, job.ID, review.Version)
	require.ErrorIs(t, err, ErrDenied)
	f.BRepo.job.Actor = f.Actor
	f.BRepo.pairing.Revoked = true
	_, err = f.B.RefreshReview(ctx, f.Actor, job.ID)
	require.ErrorIs(t, err, ErrDenied)
	missing := uuid.New()
	for _, action := range []func(context.Context, Actor, uuid.UUID) (*Job, error){f.B.Resume, f.B.Renew, f.B.Cancel, f.B.RefreshRebuildReview} {
		_, err := action(ctx, f.Actor, missing)
		require.ErrorIs(t, err, ErrNotFound)
	}
	_, err = f.B.RefreshReview(ctx, f.Actor, missing)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = f.B.Rebuild(ctx, f.Actor, missing, review.Version)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = f.A.Release(ctx, f.Actor, missing, review.Version)
	require.ErrorIs(t, err, ErrNotFound)
	require.ErrorIs(t, f.B.RevokePairing(ctx, f.Actor, missing), ErrNotFound)
	_, err = f.B.List(ctx, f.Actor, 0, -1)
	require.ErrorIs(t, err, ErrInvalid)
	_, err = f.B.ListPrivacy(ctx, f.Actor, job.ID, 101, 0)
	require.ErrorIs(t, err, ErrInvalid)
	_, err = f.B.ListPrivacy(ctx, f.Actor, missing, 0, 0)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = f.B.Confirm(ctx, f.Actor, Confirmation{})
	require.ErrorIs(t, err, ErrInvalid)
	f.Confirmation.ReviewID = missing
	_, err = f.B.Confirm(ctx, f.Actor, f.Confirmation)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestTeamTransferPairingReviewBoundaries(t *testing.T) {
	f := newTransferServiceFixture(t)
	ctx := t.Context()
	_, err := f.B.Connect(ctx, f.Actor, "http://source.example.test")
	require.ErrorIs(t, err, ErrInvalid)
	request := f.ARepo.pairing.Request
	_, err = f.A.AllowPreview(ctx, f.Actor, request, nil)
	require.ErrorIs(t, err, ErrInvalid)
	request.Challenge, err = RandomChallenge()
	require.NoError(t, err)
	_, err = f.B.AllowPreview(ctx, f.Actor, request, nil)
	require.ErrorIs(t, err, ErrBlocked)
	_, err = f.A.AllowPreview(ctx, f.Actor, request, make([]uuid.UUID, 101))
	require.ErrorIs(t, err, ErrInvalid)
	require.ErrorIs(t, ValidatePairing(request, request.ExpiresAt), ErrInvalid)
	selection := Selection{Choice: f.BRepo.review.Choice}
	f.ARepo.inventory.Fingerprint = "stale"
	_, err = f.B.Preview(ctx, f.Actor, request.ID, selection)
	require.ErrorIs(t, err, ErrIntegrity)
	selection.Choice = "unavailable"
	_, err = f.B.Preview(ctx, f.Actor, request.ID, selection)
	require.ErrorIs(t, err, ErrDenied)
}

func TestTeamTransferWorkerRejectsInconsistentCheckpoints(t *testing.T) {
	f := newTransferServiceFixture(t)
	ctx := t.Context()
	for _, tc := range []struct {
		name   string
		change func(*Job)
		want   error
	}{
		{"operator missing", func(j *Job) { j.Actor = Actor{} }, ErrDenied},
		{"direction missing", func(j *Job) { j.Direction = "" }, ErrConflict},
		{"source not snapshotting", func(j *Job) { j.Direction = "source" }, ErrConflict},
		{"pairing missing", func(j *Job) { j.PairingID = uuid.New() }, ErrNotFound},
		{"waiting for rebuild consent", func(j *Job) { j.Phase = AwaitingRebuild }, ErrConflict},
		{"receipt missing", func(j *Job) { j.Phase = AwaitingHandoff }, ErrIntegrity},
		{"download before pause", func(j *Job) { j.Phase = Downloading }, ErrConflict},
		{"checkpoint missing manifest", func(j *Job) { j.Phase = Downloading; j.PeerStepCompleted = true }, ErrIntegrity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := f.BRepo.job
			tc.change(&job)
			require.ErrorIs(t, f.B.step(ctx, job), tc.want)
		})
	}
	job := f.BRepo.job
	job.Phase = Downloading
	f.ARepo.job.Phase = Downloading
	require.ErrorIs(t, f.B.step(ctx, job), ErrIntegrity)
	f.ARepo.job.Manifest = &Manifest{SnapshotID: uuid.New()}
	require.ErrorIs(t, f.B.step(ctx, job), ErrIntegrity)
	f.BRepo.pairing.Revoked = true
	require.ErrorIs(t, f.B.step(ctx, job), ErrDenied)
	require.Zero(t, f.ARepo.partReads)
}

func TestTeamTransferPrivacyUnavailableDoesNotReportEmptyInventory(t *testing.T) {
	f := newTransferServiceFixture(t)
	ctx := t.Context()
	id := f.BRepo.job.ID
	require.ErrorIs(t, f.B.RunPrivacy(ctx), ErrBlocked)
	_, err := f.B.ListPrivacy(ctx, f.Actor, id, 0, 0)
	require.ErrorIs(t, err, ErrBlocked)
	_, err = f.B.ReviewPrivacy(ctx, f.Actor, id)
	require.ErrorIs(t, err, ErrBlocked)
	_, err = f.B.ApprovePrivacy(ctx, f.Actor, id, "version")
	require.ErrorIs(t, err, ErrBlocked)
	_, err = f.B.SetPrivacyHold(ctx, f.Actor, id, true, "version")
	require.ErrorIs(t, err, ErrBlocked)
}

func TestTeamTransferPeerPhaseAndReviewBinding(t *testing.T) {
	f := newTransferServiceFixture(t)
	ctx := t.Context()
	job := f.BRepo.job
	for _, tc := range []struct {
		purpose string
		payload any
		want    error
	}{
		{"prepared", Selection{Choice: "not a receipt"}, ErrInvalid},
		{"prepared", map[string]string{"receipt": "missing"}, ErrIntegrity},
		{"acknowledge", map[string]string{"decision": "different"}, ErrIntegrity},
		{"part", Selection{Choice: "not a part"}, ErrInvalid},
		{"unknown", struct{}{}, ErrDenied},
		{"confirm", Job{ID: uuid.New(), Review: job.Review}, ErrInvalid},
	} {
		_, err := f.B.call(ctx, f.BRepo.pairing, job.ID, tc.purpose, tc.payload, &struct{}{})
		require.ErrorIs(t, err, tc.want, tc.purpose)
	}
	for _, tc := range []struct {
		purpose string
		payload any
		want    error
	}{
		{"hello", map[string]string{"challenge": "expired"}, ErrDenied},
		{"inventory", struct{ Extra int }{}, ErrInvalid},
		{"compare", struct{ Extra int }{}, ErrInvalid},
		{"compare", map[string]Selection{"selection": {Choice: "unavailable"}}, ErrDenied},
		{"status", struct{}{}, ErrDenied},
	} {
		_, err := f.B.call(ctx, f.BRepo.pairing, uuid.Nil, tc.purpose, tc.payload, &struct{}{})
		require.ErrorIs(t, err, tc.want, tc.purpose)
	}
	f.ARepo.job.Review.Version = "superseded"
	_, err := f.B.sourceStatus(ctx, f.BRepo.pairing, job)
	require.ErrorIs(t, err, ErrDenied)
	_, err = f.B.call(ctx, f.BRepo.pairing, job.ID, "privacy-sync", privacySyncRequest{}, &privacySync{})
	require.ErrorIs(t, err, ErrDenied)
	f.ARepo.job.Review.Version = job.Review.Version
	f.ARepo.job.Phase = Aborted
	_, err = f.B.sourceStatus(ctx, f.BRepo.pairing, job)
	require.Error(t, err)
	f.ARepo.job.Phase = Completed
	_, err = f.B.sourceStatus(ctx, f.BRepo.pairing, job)
	require.Error(t, err)
	f.ARepo.pairing.ExpiresAt = f.Now
	_, err = f.B.call(ctx, f.BRepo.pairing, uuid.Nil, "choices", struct{}{}, &[]Choice{})
	require.ErrorIs(t, err, ErrDenied)
}

func TestTeamTransferInterruptedPeerReviewNeverConfirms(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name  string
		reply func(*WireReply) *WireReply
	}{
		{"missing response", func(_ *WireReply) *WireReply { return nil }},
		{"changed source", func(reply *WireReply) *WireReply {
			other, err := GenerateIdentity()
			require.NoError(t, err)
			reply.Source = other.Public
			return reply
		}},
		{"truncated response", func(reply *WireReply) *WireReply {
			reply.Envelope = reply.Envelope[:len(reply.Envelope)/2]
			return reply
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTransferServiceFixture(t)
			f.B.peer = transferPeerFunc(func(ctx context.Context, _ string, wire WireRequest) (*WireReply, time.Duration, error) {
				reply, err := f.A.HandlePeer(ctx, wire)
				require.NoError(t, err)
				return tc.reply(reply), 0, nil
			})
			_, err := f.B.Confirm(ctx, f.Actor, f.Confirmation)
			require.ErrorIs(t, err, ErrDenied)
			require.Zero(t, f.BRepo.confirmCalls)
		})
	}
	f := newTransferServiceFixture(t)
	f.BRepo.pairing.Revoked = true
	_, err := f.B.Confirm(ctx, f.Actor, f.Confirmation)
	require.ErrorIs(t, err, ErrDenied)
	require.Zero(t, f.BRepo.confirmCalls)
}

func TestTeamTransferReplyMustMatchCurrentRequest(t *testing.T) {
	f := newTransferServiceFixture(t)
	ctx := t.Context()
	var saved *WireReply
	f.B.peer = transferPeerFunc(func(ctx context.Context, _ string, wire WireRequest) (*WireReply, time.Duration, error) {
		if saved == nil {
			reply, err := f.A.HandlePeer(ctx, wire)
			require.NoError(t, err)
			saved = reply
		}
		return saved, 0, nil
	})
	selection := Selection{Choice: f.ARepo.review.Choice}
	_, err := f.B.call(ctx, f.BRepo.pairing, uuid.Nil, "inventory", selection, &Inventory{})
	require.NoError(t, err)
	_, err = f.B.call(ctx, f.BRepo.pairing, uuid.Nil, "inventory", selection, &Inventory{})
	require.ErrorIs(t, err, ErrDenied)
	saved = nil
	_, err = f.B.call(ctx, f.BRepo.pairing, uuid.Nil, "inventory", selection, &Comparison{})
	require.ErrorIs(t, err, ErrInvalid)
}

func TestTeamTransferRebuildFailureRequiresAttention(t *testing.T) {
	f := newTransferServiceFixture(t)
	job := &f.BRepo.job
	job.Phase = Rebuilding
	f.ARepo.job.Phase = Downloading
	f.B.runClaim(t.Context(), *job)
	require.Len(t, f.BRepo.finishes, 1)
	require.Equal(t, "integrity_failed", f.BRepo.finishes[0].Reason)
	require.False(t, f.BRepo.finishes[0].Retry)

	manifest := &Manifest{SnapshotID: uuid.New(), TeamID: job.Review.Inventory.TeamID, ReviewVersion: job.Review.Version,
		Fingerprint: job.Review.Inventory.Fingerprint, Schema: job.Review.Inventory.Schema, Rows: job.Review.Inventory.Rows,
		Bytes: 1, Parts: []PartDescriptor{{Bytes: 1, Digest: Digest([]byte("x"))}}}
	job.Manifest, f.ARepo.job.Manifest = manifest, manifest
	require.ErrorIs(t, f.B.step(t.Context(), *job), ErrDenied)
	config := RebuildConfiguration{Contract: SearchContract{Fingerprint: Digest([]byte("contract"))}, ProviderFingerprint: Digest([]byte("provider"))}
	job.RebuildReview = &RebuildReview{Version: "approved", Contract: config.Contract, ProviderFingerprint: config.ProviderFingerprint}
	job.RebuildApproved = job.RebuildReview.Version
	repo := &transferRebuildTestRepository{beginErr: ErrProviderOutcomeUnknown}
	f.B.rebuilder = NewSearchRebuilder(repo, nil, func(context.Context) (RebuildConfiguration, error) { return config, nil })
	f.B.runClaim(t.Context(), *job)
	require.Len(t, f.BRepo.finishes, 2)
	outcome := f.BRepo.finishes[1]
	state := ApplyAttemptOutcome(*job, outcome.Claim, outcome.Reason, outcome.Retry)
	require.Equal(t, Attention, state.Phase)
	require.Equal(t, "provider_outcome_unknown", state.LastReason)
}

func TestTeamTransferPeerAuthorizationChangesDuringReview(t *testing.T) {
	f := newTransferServiceFixture(t)
	ctx := t.Context()
	pairing := f.BRepo.pairing
	job := f.BRepo.job
	_, err := f.B.call(ctx, pairing, uuid.New(), "status", struct{}{}, &PeerStatus{})
	require.ErrorIs(t, err, ErrNotFound)
	_, err = f.B.call(ctx, pairing, job.ID, "part", Selection{Choice: "invalid"}, &Part{})
	require.ErrorIs(t, err, ErrInvalid)
	job.Review.Choice = "another team"
	_, err = f.B.call(ctx, pairing, job.ID, "confirm", PeerJob(job), &Job{})
	require.ErrorIs(t, err, ErrDenied)
	f.ARepo.job.PairingID = uuid.New()
	_, err = f.B.sourceStatus(ctx, pairing, f.BRepo.job)
	require.ErrorIs(t, err, ErrDenied)
	f.ARepo.job = Job{}
	_, err = f.B.sourceStatus(ctx, pairing, f.BRepo.job)
	require.ErrorIs(t, err, ErrDenied)
	f.ARepo.pairing.Actor.Reference = "retired"
	_, err = f.B.CheckHost(ctx, f.Actor, pairing.Request.ID)
	require.ErrorIs(t, err, ErrDenied)
	f.ARepo.pairing.Direction = "destination"
	_, err = f.B.CheckHost(ctx, f.Actor, pairing.Request.ID)
	require.ErrorIs(t, err, ErrDenied)
	pairing.Verified = false
	_, err = f.B.call(ctx, pairing, uuid.Nil, "choices", struct{}{}, &[]Choice{})
	require.ErrorIs(t, err, ErrDenied)
}

func TestTeamTransferReviewRejectsUnrepresentableEstimates(t *testing.T) {
	_, review, _, _ := transferReviewFixture(t)
	cost := math.Inf(1)
	review.Inventory.Search.EstimatedCost = &cost
	_, err := InventoryFingerprint(review.Inventory)
	require.Error(t, err)
	_, err = ScopeFingerprint(review)
	require.Error(t, err)
	_, err = ReviewVersion(review)
	require.Error(t, err)
	_, err = RebuildReviewVersion(Job{}, RebuildReview{})
	require.ErrorIs(t, err, ErrIntegrity)
	_, err = RebuildReviewVersion(Job{Manifest: &Manifest{}}, RebuildReview{EstimatedCost: &cost})
	require.Error(t, err)
}

type transferClaimOutage struct {
	Repository
	attempts []time.Time
	cancel   context.CancelFunc
}

func (r *transferClaimOutage) Claim(ctx context.Context, _ string, _ time.Duration) (*Job, error) {
	r.attempts = append(r.attempts, time.Now())
	if len(r.attempts) == 3 {
		r.cancel()
		return nil, ctx.Err()
	}
	return nil, ErrStorageUnavailable
}

func TestTeamTransferClaimBackoffWithoutBusyPolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		repo := &transferClaimOutage{cancel: cancel}
		service := NewService(repo, nil, nil, nil, nil)
		require.NoError(t, service.Run(ctx))
		require.Len(t, repo.attempts, 3)
		for i, base := range []time.Duration{time.Second, 2 * time.Second} {
			delay := repo.attempts[i+1].Sub(repo.attempts[i])
			require.GreaterOrEqual(t, delay, base/2)
			require.LessOrEqual(t, delay, base*3/2+250*time.Millisecond)
		}
	})
}

func TestTeamTransferUpgradedSourceRejectsStalePreview(t *testing.T) {
	f := newTransferServiceFixture(t)
	ctx := t.Context()
	id := f.ARepo.pairing.Request.ID
	f.ARepo.pairing.Choices = []Choice{{Reference: f.ARepo.review.Choice, Name: "Engineering"}}
	check, err := f.B.CheckHost(ctx, f.Actor, id)
	require.NoError(t, err)
	require.Len(t, check.Choices, 1)
	selected := Selection{Choice: check.Choices[0].Reference}
	f.ARepo.inventory.Schema = "after-retirement"
	for _, schema := range []string{"", check.Schema} {
		for _, purpose := range []string{"inventory", "compare"} {
			var payload any = selected
			if purpose == "compare" {
				payload = map[string]any{"selection": selected, "page": Comparison{Section: 1, Fingerprint: f.BRepo.inventory.Fingerprint}}
			}
			message, err := newMessage(f.BRepo.identity, f.ARepo.identity.Public.ID, id, uuid.Nil, purpose, payload, f.Now)
			require.NoError(t, err)
			message.Schema = schema
			envelope, err := Seal(f.BRepo.identity, f.ARepo.identity.Public, message)
			require.NoError(t, err)
			reply, err := f.A.HandlePeer(ctx, WireRequest{PairingID: id, Envelope: envelope})
			require.ErrorIs(t, err, ErrBlocked, purpose)
			require.Nil(t, reply)
		}
	}
	require.Zero(t, f.ARepo.choiceReads)
}

func TestTeamTransferPreviewRejectsChoiceAcrossSchemaChange(t *testing.T) {
	f := newTransferServiceFixture(t)
	id := f.BRepo.job.PairingID
	f.ARepo.pairing.Choices = []Choice{{Reference: f.ARepo.review.Choice, Name: "Engineering"}}
	check, err := f.B.CheckHost(t.Context(), f.Actor, id)
	require.NoError(t, err)
	require.Len(t, check.Choices, 1)
	f.ARepo.inventory.Categories = []Category{{Name: "recall_feedback_events", Rows: 1}}
	f.ARepo.inventory.Fingerprint, err = InventoryFingerprint(f.ARepo.inventory)
	require.NoError(t, err)
	f.BRepo.inventory.Schema = "after-retirement"
	// A legacy source echoes the signed schema without validating it and
	// returns its own old inventory. The destination must still reject it.
	f.B.peer = transferPeerFunc(func(ctx context.Context, _ string, wire WireRequest) (*WireReply, time.Duration, error) {
		req, err := Open(f.ARepo.identity, f.BRepo.identity.Public, wire.Envelope, f.Now)
		require.NoError(t, err)
		require.Equal(t, "inventory", req.Purpose)
		require.Equal(t, f.BRepo.inventory.Schema, req.Schema)
		response, err := newMessage(f.ARepo.identity, req.From, id, uuid.Nil, "reply:inventory", f.ARepo.inventory, f.Now)
		require.NoError(t, err)
		response.OperationID = req.OperationID
		response.RequestDigest = Digest([]byte(wire.Envelope))
		response.Schema = req.Schema
		envelope, err := Seal(f.ARepo.identity, f.BRepo.identity.Public, response)
		require.NoError(t, err)
		return &WireReply{Source: f.ARepo.identity.Public, Envelope: envelope}, 0, nil
	})
	review, err := f.B.Preview(t.Context(), f.Actor, id, Selection{Choice: check.Choices[0].Reference})
	require.ErrorIs(t, err, ErrBlocked)
	require.Nil(t, review)
	require.Zero(t, f.BRepo.comparisonReads)
}

func TestTeamTransferPreviewStopsWhenComparisonCannotAdvance(t *testing.T) {
	for _, tc := range []struct {
		name    string
		compare func(Comparison) (*Comparison, error)
		want    error
	}{
		{"lost page", func(Comparison) (*Comparison, error) { return nil, ErrStorageUnavailable }, ErrStorageUnavailable},
		{"inventory changed", func(page Comparison) (*Comparison, error) {
			page.Fingerprint = Digest([]byte("changed"))
			return &page, nil
		}, ErrStale},
		{"repeated cursor", func(page Comparison) (*Comparison, error) { page.NextCursor = "next"; return &page, nil }, ErrIntegrity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTransferServiceFixture(t)
			f.ARepo.inventory.Categories = []Category{{Name: "evidence", Rows: 1}}
			var err error
			f.ARepo.inventory.Fingerprint, err = InventoryFingerprint(f.ARepo.inventory)
			require.NoError(t, err)
			f.ARepo.compare = tc.compare
			review, err := f.B.Preview(t.Context(), f.Actor, f.BRepo.job.PairingID, Selection{Choice: f.BRepo.review.Choice})
			require.ErrorIs(t, err, tc.want)
			require.Nil(t, review)
			require.Zero(t, f.BRepo.confirmCalls)
		})
	}
}
