package transfer

import (
	"context"
	"encoding/json"
	"testing"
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
