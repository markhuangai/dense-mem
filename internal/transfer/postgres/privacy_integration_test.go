//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	accesspg "github.com/markhuangai/dense-mem/internal/access/postgres"
	auditcontract "github.com/markhuangai/dense-mem/internal/audit/contract"
	auditpg "github.com/markhuangai/dense-mem/internal/audit/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	privacypg "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	access "github.com/markhuangai/dense-mem/internal/service/access"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/markhuangai/dense-mem/internal/transfer"
)

type privacyHost struct {
	*transferDatabaseFixture
	owner *privacypg.Store
}

func newPrivacyHost(t *testing.T) *privacyHost {
	t.Helper()
	return privacyHostFor(t, newTransferDatabase(t))
}

func privacyHostFor(t *testing.T, f *transferDatabaseFixture) *privacyHost {
	t.Helper()
	owner := privacypg.NewPrivateMemoryRepository(f.App, f.RLS)
	require.NoError(t, owner.Prepare(t.Context()))
	f.Store.WithPrivacyOwner(owner)
	return &privacyHost{f, owner}
}

func (h *privacyHost) credential(t *testing.T, team uuid.UUID, name string) *domain.Credential {
	t.Helper()
	key := &domain.Credential{ID: uuid.New(), TeamID: team, Name: name, KeyHash: transferFixtureVerifier(t),
		KeyPrefix: strings.ReplaceAll(uuid.NewString(), "-", "")[:24], Scopes: []string{"read", "write"}}
	repo := accesspg.NewCredentialRepository(h.App, h.RLS, nil)
	require.NoError(t, repo.CreateCredential(t.Context(), key))
	loaded, err := repo.GetByIDForTeam(t.Context(), team, key.ID)
	require.NoError(t, err)
	require.NotNil(t, loaded)
	return loaded
}

func publishPrivacyMove(t *testing.T, a, b *privacyHost, team uuid.UUID) uuid.UUID {
	t.Helper()
	job := confirmTransfer(t, a.transferDatabaseFixture, b.transferDatabaseFixture, team)
	startTransferWorker(t, b.Service)
	waitTransferPhase(t, a.transferDatabaseFixture, job.ID, transfer.AwaitingSource)
	_, err := a.Service.Pause(t.Context(), a.Actor, job.ID, job.Review.Version)
	require.NoError(t, err)
	startTransferWorker(t, a.Service)
	return releasePrivacyMove(t, a, b, job)
}

func releasePrivacyMove(t *testing.T, a, b *privacyHost, job *transfer.Job) uuid.UUID {
	t.Helper()
	waitTransferPhase(t, b.transferDatabaseFixture, job.ID, transfer.AwaitingHandoff)
	waitTransferPhase(t, a.transferDatabaseFixture, job.ID, transfer.AwaitingHandoff)
	_, err := a.Service.Release(t.Context(), a.Actor, job.ID, job.Review.Version)
	require.NoError(t, err)
	require.True(t, waitTransferPhase(t, b.transferDatabaseFixture, job.ID, transfer.Completed).Activated)
	waitTransferPhase(t, a.transferDatabaseFixture, job.ID, transfer.Completed)
	return job.ID
}

type privacyTestPeer struct {
	source      *transfer.Service
	destination *transfer.PrivateIdentity
	id          uuid.UUID
	offline     atomic.Bool
	dropReply   atomic.Bool
}

func (p *privacyTestPeer) Exchange(ctx context.Context, _ string, wire transfer.WireRequest) (*transfer.WireReply, time.Duration, error) {
	if p.offline.Load() {
		return nil, 0, &transfer.PeerFailure{Reason: "peer_unreachable", Transient: true}
	}
	reply, err := p.source.HandlePeer(ctx, wire)
	if err == nil && p.dropReply.Load() {
		message, openErr := transfer.Open(p.destination, reply.Source, reply.Envelope, time.Now().UTC())
		if openErr != nil {
			return nil, 0, openErr
		}
		if message.Purpose == "reply:privacy-state" || message.Purpose == "reply:privacy-copy" {
			var state transfer.PrivacyPeerState
			var decodeErr error
			if message.Purpose == "reply:privacy-copy" {
				var reply struct {
					State transfer.PrivacyPeerState `json:"state"`
				}
				decodeErr = transfer.DecodePayload(message, &reply)
				state = reply.State
			} else {
				decodeErr = transfer.DecodePayload(message, &state)
			}
			if decodeErr != nil {
				return nil, 0, decodeErr
			}
			if state.Scope.ID == p.id && state.Receipt != "" && p.dropReply.Swap(false) {
				p.offline.Store(true)
				return nil, 0, &transfer.PeerFailure{Reason: "peer_incomplete_body", Transient: true}
			}
		}
	}
	return reply, 0, err
}

func runPrivacyWorker(t *testing.T, service *transfer.Service) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- service.RunPrivacy(ctx) }()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Fatal("privacy worker did not stop")
		}
	})
	t.Cleanup(stop)
	return stop
}

func (h *privacyHost) request(t *testing.T, job, space uuid.UUID) (uuid.UUID, *domain.PrivateMemoryErasureOperation) {
	t.Helper()
	request := uuid.NewString()
	op, created, err := h.owner.RequestControlErasure(t.Context(), space,
		privacycontract.Hash("scope", request), privacycontract.Hash("request", request), "transfer_test")
	require.NoError(t, err)
	require.True(t, created)
	require.NotNil(t, op)
	operations, err := h.Service.ListPrivacy(t.Context(), h.Actor, job, 100, 0)
	require.NoError(t, err)
	for _, item := range operations {
		if item.LocalOperationID != nil && *item.LocalOperationID == op.ID {
			require.Equal(t, privacycontract.TransferErasure, item.Kind)
			require.Equal(t, &space, item.SpaceID)
			require.Equal(t, op.TargetGeneration, &item.Generation)
			return item.ID, op
		}
	}
	t.Fatal("ordinary erasure did not register a transfer intent in the same transaction")
	return uuid.Nil, nil
}

func (h *privacyHost) privacyRecord(t *testing.T, job, id uuid.UUID) transfer.PrivacyRecord {
	t.Helper()
	records, err := h.Store.ListPrivacyRecords(t.Context(), job, 100, 0)
	require.NoError(t, err)
	for _, record := range records {
		if record.Scope.ID == id {
			return record
		}
	}
	return transfer.PrivacyRecord{}
}

func waitPrivacy(t *testing.T, a, b *privacyHost, job, id uuid.UUID, stage string,
	ready func(transfer.PrivacyRecord, transfer.PrivacyRecord) bool) (transfer.PrivacyRecord, transfer.PrivacyRecord) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		left, right := a.privacyRecord(t, job, id), b.privacyRecord(t, job, id)
		if ready(left, right) {
			return left, right
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiting for %s, source %s (%s), destination %s (%s)", stage, left.Phase, left.LastReason, right.Phase, right.LastReason)
		}
		// Make only the waiting operation due, preserving the real worker leases and authorization deadlines.
		for _, host := range []*privacyHost{a, b} {
			require.NoError(t, host.RLS.WithSystemTx(t.Context(), host.App, func(tx *gorm.DB) error {
				return tx.Exec(`UPDATE team_transfer_privacy_operations SET next_attempt_at=NULL
					WHERE id=? AND worker_id='' AND phase<>'completed' AND next_attempt_at>clock_timestamp()`, id).Error
			}))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func waitPrivacyReview(t *testing.T, a, b *privacyHost, job, id uuid.UUID, heldA, heldB bool) {
	t.Helper()
	waitPrivacy(t, a, b, job, id, "matching local and peer inventories", func(x, y transfer.PrivacyRecord) bool {
		return x.PeerPageDone && y.PeerPageDone && x.LocalInventory != nil && x.PeerInventory != nil &&
			y.LocalInventory != nil && y.PeerInventory != nil &&
			x.LocalInventory.Fingerprint == y.PeerInventory.Fingerprint && y.LocalInventory.Fingerprint == x.PeerInventory.Fingerprint &&
			x.LocalInventory.Held == heldA && y.LocalInventory.Held == heldB
	})
}

func (h *privacyHost) review(t *testing.T, id uuid.UUID) *transfer.PrivacyOperation {
	t.Helper()
	review, err := h.Service.ReviewPrivacy(t.Context(), h.Actor, id)
	require.NoError(t, err)
	require.NotEmpty(t, review.Version)
	return review
}

func (h *privacyHost) approve(t *testing.T, id uuid.UUID) {
	t.Helper()
	review := h.review(t, id)
	require.False(t, review.Held)
	approved, err := h.Service.ApprovePrivacy(t.Context(), h.Actor, id, review.Version)
	require.NoError(t, err)
	require.True(t, approved.LocalApproved)
}

func (h *privacyHost) noClaim(t *testing.T) {
	t.Helper()
	claim, err := h.owner.ClaimNext(t.Context(), "blocked-worker", time.Minute)
	require.NoError(t, err)
	require.Nil(t, claim)
}

func claimGranted(record transfer.PrivacyRecord, fence int64) bool {
	return record.Phase == "purging" && record.Decision != "" && record.Scope.LocalOperationID != nil &&
		record.ClaimFence == fence && record.ClaimAuthorizedUntil != nil && record.ClaimAuthorizedUntil.After(time.Now().Add(5*time.Second))
}

func approveErasure(t *testing.T, a, b *privacyHost, job, id uuid.UUID) (transfer.PrivacyRecord, transfer.PrivacyRecord) {
	t.Helper()
	waitPrivacyReview(t, a, b, job, id, false, false)
	a.approve(t, id)
	a.noClaim(t)
	b.noClaim(t)
	b.approve(t, id)
	x, y := waitPrivacy(t, a, b, job, id, "durable decision and fresh local authorization", func(x, y transfer.PrivacyRecord) bool {
		return claimGranted(x, 1) && claimGranted(y, 1)
	})
	require.True(t, x.Decision == y.Decision)
	require.NotEqual(t, *x.Scope.LocalOperationID, *y.Scope.LocalOperationID)
	return x, y
}

func (h *privacyHost) claim(t *testing.T, record transfer.PrivacyRecord) *domain.PrivateMemoryErasureOperation {
	t.Helper()
	op, err := h.owner.ClaimNext(t.Context(), "privacy-"+uuid.NewString(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, op)
	require.Equal(t, record.Scope.LocalOperationID, &op.ID)
	require.Equal(t, record.ClaimFence, op.Fence)
	return op
}

func (h *privacyHost) execute(t *testing.T, claim *domain.PrivateMemoryErasureOperation) {
	t.Helper()
	pending, err := h.owner.ExecuteClaim(t.Context(), claim.ID, claim.WorkerID, claim.Fence, nil)
	require.NoError(t, err)
	require.Equal(t, domain.PrivateMemoryErasureQueued, pending.Status)
	require.Equal(t, "transfer_peer_pending", pending.LastErrorCode)
	require.Nil(t, pending.CompletedAt)
	h.noClaim(t)
}

func (h *privacyHost) lifecycle(t *testing.T, space uuid.UUID, state domain.MemorySpaceLifecycleState, generation int64) {
	t.Helper()
	var actual domain.MemorySpaceLifecycleState
	var current int64
	require.NoError(t, h.RLS.WithSystemTx(t.Context(), h.App, func(tx *gorm.DB) error {
		return tx.Raw("SELECT lifecycle_state,generation FROM memory_spaces WHERE id=?", space).Row().Scan(&actual, &current)
	}))
	require.Equal(t, state, actual)
	require.Equal(t, generation, current)
}

func (h *privacyHost) evidence(t *testing.T, team uuid.UUID, fragment string, present bool) {
	t.Helper()
	var exists bool
	require.NoError(t, h.RLS.WithSystemTx(t.Context(), h.App, func(tx *gorm.DB) error {
		return tx.Raw("SELECT EXISTS(SELECT 1 FROM evidence_fragments WHERE team_id=? AND fragment_id=?)", team, fragment).Row().Scan(&exists)
	}))
	require.Equal(t, present, exists)
}

func (h *privacyHost) fragments(t *testing.T, job, space uuid.UUID) int64 {
	t.Helper()
	var count int64
	require.NoError(t, h.RLS.WithSystemTx(t.Context(), h.App, func(tx *gorm.DB) error {
		return tx.Raw("SELECT count(*) FROM team_transfer_fragments WHERE job_id=? AND space_id=?", job, space).Row().Scan(&count)
	}))
	return count
}

func verifyPrivacyCompletion(t *testing.T, a, b *privacyHost, job, id uuid.UUID) {
	t.Helper()
	left, right := waitPrivacy(t, a, b, job, id, "both signed purge receipts", func(x, y transfer.PrivacyRecord) bool {
		return x.Phase == "completed" && y.Phase == "completed" && x.WorkerID == "" && y.WorkerID == ""
	})
	require.True(t, left.LocalReceipt == right.PeerReceipt && right.LocalReceipt == left.PeerReceipt)
	for _, host := range []*privacyHost{a, b} {
		current, err := host.Store.GetPrivacyRecord(t.Context(), id)
		require.NoError(t, err)
		transferJob, err := host.Store.GetJob(t.Context(), job)
		require.NoError(t, err)
		require.True(t, current.LocalPurged && current.PeerPurged)
		require.NoError(t, transfer.ValidatePrivacyDecision(*transferJob, *current, current.Decision))
		require.NoError(t, transfer.ValidatePrivacyReceipt(*transferJob, *current, current.LocalReceipt, false))
		require.NoError(t, transfer.ValidatePrivacyReceipt(*transferJob, *current, current.PeerReceipt, true))
		require.ErrorIs(t, host.Store.SavePrivacyReceipt(t.Context(), *current, current.LocalReceipt, true), transfer.ErrDenied)
		require.NoError(t, host.Store.SavePrivacyReceipt(t.Context(), *current, current.PeerReceipt, true))
		require.NoError(t, host.Store.FinalizePrivacy(t.Context(), *current))
		if current.Scope.LocalOperationID != nil {
			op, err := host.owner.GetOperation(t.Context(), *current.Scope.LocalOperationID)
			require.NoError(t, err)
			require.Equal(t, domain.PrivateMemoryErasureCompleted, op.Status)
			require.NotNil(t, op.CompletedAt)
		}
	}
}

func TestTeamTransferPrivacyPacingSurvivesRestart(t *testing.T) {
	ctx := t.Context()
	a, b := newPrivacyHost(t), newPrivacyHost(t)
	team, key := a.team(t, "paced-privacy")
	erased := a.remember(t, key, domain.MemorySpacePrivate, "Erase retained private copies through a paced peer.")
	job := publishPrivacyMove(t, a, b, team)
	id, _ := b.request(t, job, key.MemorySpaceID)
	peer := &pacedTransferPeer{source: a.Service, limit: 1}
	b.Service = transfer.NewService(b.Store, peer, b.Authority, nil, nil)
	runPrivacyWorker(t, a.Service)
	stop := runPrivacyWorker(t, b.Service)
	_, checkpoint := waitPrivacy(t, a, b, job, id, "saved privacy inventory before copy exchange", func(x, y transfer.PrivacyRecord) bool {
		return y.PeerInventory != nil && !y.PeerPageDone
	})
	stop()
	persisted, err := b.Store.GetPrivacyRecord(ctx, id)
	require.NoError(t, err)
	require.Equal(t, checkpoint.PeerInventory.Fingerprint, persisted.PeerInventory.Fingerprint)
	_, created, err := a.owner.PlaceLegalHold(ctx, key.MemorySpaceID, "drift_before_resumed_copy_page")
	require.NoError(t, err)
	require.True(t, created)
	b.Service = transfer.NewService(b.Store, peer, b.Authority, nil, nil)
	runPrivacyWorker(t, b.Service)
	waitPrivacyReview(t, a, b, job, id, true, false)
	blocked := b.review(t, id)
	require.True(t, blocked.PeerHeld)
	_, err = b.Service.ApprovePrivacy(ctx, b.Actor, id, blocked.Version)
	require.ErrorIs(t, err, transfer.ErrBlocked)
	a.evidence(t, team, erased, true)
	b.evidence(t, team, erased, true)
	_, released, err := a.owner.ReleaseLegalHold(ctx, key.MemorySpaceID)
	require.NoError(t, err)
	require.True(t, released)
	left, right := approveErasure(t, a, b, job, id)
	a.execute(t, a.claim(t, left))
	b.execute(t, b.claim(t, right))
	verifyPrivacyCompletion(t, a, b, job, id)
	a.evidence(t, team, erased, false)
	b.evidence(t, team, erased, false)
}

func TestTeamTransferPendingPrivacyPerSpace(t *testing.T) {
	ctx := t.Context()
	a, b := newPrivacyHost(t), newPrivacyHost(t)
	team, first := a.team(t, "pending-privacy")
	second := a.credential(t, team, "second owner")
	a.remember(t, first, domain.MemorySpacePrivate, "First private inventory.")
	a.remember(t, second, domain.MemorySpacePrivate, "Second private inventory.")
	jobID := publishPrivacyMove(t, a, b, team)
	job, err := a.Store.GetJob(ctx, jobID)
	require.NoError(t, err)
	pairing, err := a.Store.GetPairing(ctx, job.PairingID)
	require.NoError(t, err)
	message := transfer.Message{JobID: job.ID, From: job.Review.Destination.ID, To: job.Review.Source.ID,
		ReviewVersion: job.Review.Version, Selection: job.Review.Choice, Schema: job.Review.Inventory.Schema, Rows: job.Review.Inventory.Rows}
	exchange := func(purpose string, body any) (any, error) {
		t.Helper()
		payload, err := json.Marshal(body)
		require.NoError(t, err)
		message.Purpose, message.Payload = purpose, payload
		reply, handled, err := a.Service.HandlePrivacyPeer(ctx, *pairing, &message)
		require.True(t, handled)
		return reply, err
	}
	for _, space := range []uuid.UUID{first.MemorySpaceID, second.MemorySpaceID} {
		id, _ := b.request(t, jobID, space)
		record, err := b.Store.GetPrivacyRecord(ctx, id)
		require.NoError(t, err)
		state := transfer.PrivacyPeerState{Scope: record.Scope}
		state.Scope.LocalOperationID = nil
		for range 2 {
			accepted, err := exchange("privacy-state", state)
			require.NoError(t, err)
			require.Equal(t, id, accepted.(transfer.PrivacyPeerState).Scope.ID)
		}
		state.Scope.ID = uuid.New()
		state.Scope.Generation++
		state.Scope.RequestHash = privacycontract.Hash("request", uuid.NewString())
		_, err = exchange("privacy-sync", map[string]any{"states": []transfer.PrivacyPeerState{state}})
		require.ErrorIs(t, err, transfer.ErrConflict)
		_, err = exchange("privacy-copy", map[string]any{"state": state})
		require.ErrorIs(t, err, transfer.ErrConflict)
	}
	records, err := a.Store.ListPrivacyRecords(ctx, jobID, 100, 0)
	require.NoError(t, err)
	require.Len(t, records, 2)
}

func TestTeamTransferPrivacyApprovalsAndRecovery(t *testing.T) {
	ctx := t.Context()
	a, b := newPrivacyHost(t), newPrivacyHost(t)
	team, key := a.team(t, "privacy-recovery")
	other := a.credential(t, team, "held unrelated credential")
	erased := a.remember(t, key, domain.MemorySpacePrivate, "Remove this owner's private evidence on both hosts.")
	kept := a.remember(t, other, domain.MemorySpacePrivate, "This other owner remains under legal hold.")
	job := publishPrivacyMove(t, a, b, team)
	_, created, err := a.owner.PlaceLegalHold(ctx, other.MemorySpaceID, "unrelated_owner")
	require.NoError(t, err)
	require.True(t, created)
	before := map[*privacyHost]int64{}
	for _, host := range []*privacyHost{a, b} {
		before[host] = host.fragments(t, job, other.MemorySpaceID)
		require.Positive(t, before[host])
		require.Positive(t, host.fragments(t, job, key.MemorySpaceID))
	}
	id, op := b.request(t, job, key.MemorySpaceID)
	inventory, err := b.Store.InspectPrivacy(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, inventory.LocalInventory)
	require.Positive(t, inventory.LocalInventory.CanonicalRows)
	require.Positive(t, inventory.LocalInventory.Copies)
	require.Positive(t, inventory.LocalInventory.HoldSpaces)
	b.lifecycle(t, key.MemorySpaceID, domain.MemorySpaceSealed, key.MemorySpaceGeneration+1)
	b.noClaim(t)
	identity, err := b.Store.Identity(ctx)
	require.NoError(t, err)
	peer := &privacyTestPeer{source: a.Service, destination: identity, id: id}
	peer.offline.Store(true)
	stopA := runPrivacyWorker(t, a.Service)
	stopB := runPrivacyWorker(t, transfer.NewService(b.Store, peer, b.Authority, nil, nil))
	waitPrivacy(t, a, b, job, id, "offline source", func(x, y transfer.PrivacyRecord) bool {
		return x.Scope.ID == uuid.Nil && y.LastReason == "peer_unreachable"
	})
	for range privacycontract.MaximumAttempts + 1 {
		b.noClaim(t)
	}
	pending, err := b.owner.GetOperation(ctx, op.ID)
	require.NoError(t, err)
	require.Zero(t, pending.AttemptCount)
	require.Nil(t, pending.CompletedAt)
	incomplete, err := b.Service.ReviewPrivacy(ctx, b.Actor, id)
	require.NoError(t, err)
	require.Empty(t, incomplete.Version)
	require.Equal(t, "peer_inventory_pending", incomplete.LastReason)
	peer.offline.Store(false)
	waitPrivacyReview(t, a, b, job, id, false, false)
	initial := b.review(t, id)
	_, err = a.Service.ApprovePrivacy(ctx, a.Actor, id, initial.Version)
	require.ErrorIs(t, err, transfer.ErrStale)
	b.approve(t, id)
	waitPrivacy(t, a, b, job, id, "destination approval only", func(x, y transfer.PrivacyRecord) bool {
		return x.PeerApproved && !x.LocalApproved && x.Scope.LocalOperationID == nil && y.LocalApproved && !y.PeerApproved
	})
	b.noClaim(t)
	a.noClaim(t)
	_, created, err = a.owner.PlaceLegalHold(ctx, key.MemorySpaceID, "retained_source")
	require.NoError(t, err)
	require.True(t, created)
	waitPrivacyReview(t, a, b, job, id, true, false)
	blocked := b.review(t, id)
	require.True(t, blocked.PeerHeld && !blocked.LocalHeld && !blocked.LocalApproved)
	_, err = b.Service.ApprovePrivacy(ctx, b.Actor, id, blocked.Version)
	require.ErrorIs(t, err, transfer.ErrBlocked)
	_, released, err := a.owner.ReleaseLegalHold(ctx, key.MemorySpaceID)
	require.NoError(t, err)
	require.True(t, released)
	waitPrivacyReview(t, a, b, job, id, false, false)
	_, err = b.Service.ApprovePrivacy(ctx, b.Actor, id, initial.Version)
	require.ErrorIs(t, err, transfer.ErrStale)

	version := b.review(t, id).Version
	start := make(chan struct{})
	approved := make(chan error, 1)
	go func() {
		<-start
		_, err := b.Service.ApprovePrivacy(ctx, b.Actor, id, version)
		approved <- err
	}()
	close(start)
	_, created, err = b.owner.PlaceLegalHold(ctx, key.MemorySpaceID, "destination_racing_approval")
	approvalErr := <-approved
	require.NoError(t, err)
	require.True(t, created)
	require.True(t, approvalErr == nil || errors.Is(approvalErr, transfer.ErrStale) || errors.Is(approvalErr, transfer.ErrBlocked))
	waitPrivacyReview(t, a, b, job, id, false, true)
	require.True(t, a.review(t, id).PeerHeld)
	require.False(t, b.review(t, id).LocalApproved)
	for _, host := range []*privacyHost{a, b} {
		host.noClaim(t)
		host.evidence(t, team, erased, true)
	}
	_, released, err = b.owner.ReleaseLegalHold(ctx, key.MemorySpaceID)
	require.NoError(t, err)
	require.True(t, released)
	left, right := approveErasure(t, a, b, job, id)
	stopA()
	_, _, err = a.owner.PlaceLegalHold(ctx, key.MemorySpaceID, "too_late_for_prepared_lineage")
	require.ErrorIs(t, err, privacypg.ErrPrivateMemoryHoldConflict)
	a.execute(t, a.claim(t, left))
	b.execute(t, b.claim(t, right))
	waitPrivacy(t, a, b, job, id, "destination receipt delivered while source signing worker is stopped", func(x, y transfer.PrivacyRecord) bool {
		return x.PeerReceipt != "" && x.LocalReceipt == "" && y.LocalReceipt != "" && y.PeerReceipt == ""
	})
	stopB()
	for _, host := range []*privacyHost{a, b} {
		host.lifecycle(t, key.MemorySpaceID, domain.MemorySpaceSealed, key.MemorySpaceGeneration+1)
		host.evidence(t, team, erased, false)
		require.Zero(t, host.fragments(t, job, key.MemorySpaceID))
		record, err := host.Store.GetPrivacyRecord(ctx, id)
		require.NoError(t, err)
		require.ErrorIs(t, host.Store.FinalizePrivacy(ctx, *record), transfer.ErrBlocked)
	}
	runPrivacyWorker(t, a.Service)
	waitPrivacy(t, a, b, job, id, "source receipt committed", func(x, y transfer.PrivacyRecord) bool {
		return x.Phase == "completed" && y.Phase == "pending_peer"
	})
	peer.dropReply.Store(true)
	stopB = runPrivacyWorker(t, transfer.NewService(b.Store, peer, b.Authority, nil, nil))
	waitPrivacy(t, a, b, job, id, "lost signed source receipt", func(_, y transfer.PrivacyRecord) bool {
		return peer.offline.Load() && !peer.dropReply.Load() && y.PeerReceipt == "" && y.Phase == "pending_peer"
	})
	stopB()
	pending, err = b.owner.GetOperation(ctx, op.ID)
	require.NoError(t, err)
	require.Equal(t, domain.PrivateMemoryErasureQueued, pending.Status)
	require.Nil(t, pending.CompletedAt)
	require.Equal(t, 1, pending.AttemptCount)
	b.lifecycle(t, key.MemorySpaceID, domain.MemorySpaceSealed, key.MemorySpaceGeneration+1)
	runPrivacyWorker(t, b.Service)
	verifyPrivacyCompletion(t, a, b, job, id)
	for _, host := range []*privacyHost{a, b} {
		host.lifecycle(t, key.MemorySpaceID, domain.MemorySpaceActive, key.MemorySpaceGeneration+1)
		host.lifecycle(t, other.MemorySpaceID, domain.MemorySpaceActive, other.MemorySpaceGeneration)
		host.evidence(t, team, kept, true)
		require.Equal(t, before[host], host.fragments(t, job, other.MemorySpaceID))
	}
	inactive, err := accesspg.NewCredentialRepository(a.App, a.RLS, nil).GetByIDForTeam(ctx, team, key.ID)
	require.NoError(t, err)
	require.Nil(t, inactive)
}

func TestTeamTransferPrivacyFailedOperationAndRetirement(t *testing.T) {
	ctx := t.Context()
	a, b := newPrivacyHost(t), newPrivacyHost(t)
	team, key := a.team(t, "privacy-retirement")
	fragment := a.remember(t, key, domain.MemorySpacePrivate, "A retry must preserve the approved purge scope.")
	job := publishPrivacyMove(t, a, b, team)
	id, original := b.request(t, job, key.MemorySpaceID)
	runPrivacyWorker(t, a.Service)
	stopB := runPrivacyWorker(t, b.Service)
	_, decision := approveErasure(t, a, b, job, id)
	scope, err := transfer.PrivacyScopeFingerprint(decision.Scope)
	require.NoError(t, err)
	require.False(t, decision.Scope.RetireSpace)
	for attempt := 1; attempt <= privacycontract.MaximumAttempts; attempt++ {
		_, current := waitPrivacy(t, a, b, job, id, "retry authorization", func(_, y transfer.PrivacyRecord) bool {
			return claimGranted(y, int64(attempt))
		})
		claim := b.claim(t, current)
		require.Equal(t, attempt, claim.AttemptCount)
		if attempt == 1 {
			stopB()
		}
		require.NoError(t, b.owner.ReleaseClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, "worker_lease_expired"))
		released, err := b.owner.GetOperation(ctx, claim.ID)
		require.NoError(t, err)
		if attempt == privacycontract.MaximumAttempts {
			require.Equal(t, domain.PrivateMemoryErasureFailed, released.Status)
			break
		}
		require.NotNil(t, released.NextAttemptAt)
		b.owner.SetNow(func() time.Time { return *released.NextAttemptAt })
		if attempt == 1 {
			previousVersion := b.review(t, id).Version
			token := uuid.NewString()
			b.Authority = access.NewControlIdentityService(accesspg.NewControlIdentityRepository(b.App, b.RLS),
				accesspg.NewSSORepository(b.App, b.RLS), access.ControlIdentityConfig{ControlToken: token})
			session, err := b.Authority.CreateTokenSession(ctx, token)
			require.NoError(t, err)
			fresh, err := b.Authority.ControlTransferActor(ctx, session.SessionToken, session.CSRFToken)
			require.NoError(t, err)
			require.Error(t, b.Authority.CheckControlAuthority(ctx, b.Actor))
			b.Actor = *fresh
			b.Service = transfer.NewService(b.Store, &transferFixturePeer{source: a.Service}, b.Authority, nil, nil)
			runPrivacyWorker(t, b.Service)
			waitPrivacy(t, a, b, job, id, "fresh destination approval after token rotation", func(_, y transfer.PrivacyRecord) bool {
				return y.LastReason == "fresh_local_approval_required"
			})
			b.noClaim(t)
			_, err = b.Service.ApprovePrivacy(ctx, b.Actor, id, previousVersion)
			require.ErrorIs(t, err, transfer.ErrStale)
			freshVersion := b.review(t, id).Version
			_, err = b.Service.SetPrivacyHold(ctx, b.Actor, id, true, freshVersion)
			require.ErrorIs(t, err, transfer.ErrConflict)
			_, err = b.Service.ApprovePrivacy(ctx, b.Actor, id, freshVersion)
			require.NoError(t, err)
			renewed, err := b.Store.GetPrivacyRecord(ctx, id)
			require.NoError(t, err)
			require.True(t, transfer.SameActor(renewed.LocalActor, b.Actor))
			require.True(t, renewed.Decision == decision.Decision && renewed.LocalPrepared == decision.LocalPrepared)
		}
	}
	b.owner.SetNow(time.Now)
	b.noClaim(t)
	b.lifecycle(t, key.MemorySpaceID, domain.MemorySpaceSealed, key.MemorySpaceGeneration+1)
	b.evidence(t, team, fragment, true)
	recoveredID, recovered := b.request(t, job, key.MemorySpaceID)
	require.Equal(t, id, recoveredID)
	require.NotEqual(t, original.ID, recovered.ID)
	require.Equal(t, original.TargetGeneration, recovered.TargetGeneration)
	left, right := waitPrivacy(t, a, b, job, id, "reauthorized replacement operation", func(x, y transfer.PrivacyRecord) bool {
		return claimGranted(x, 1) && claimGranted(y, 1)
	})
	require.Equal(t, &recovered.ID, right.Scope.LocalOperationID)
	recoveredScope, err := transfer.PrivacyScopeFingerprint(right.Scope)
	require.NoError(t, err)
	require.Equal(t, scope, recoveredScope)
	require.True(t, right.Decision == decision.Decision)
	claim := b.claim(t, right)
	count, err := privacypg.NewCredentialDeletionRepository(b.App, b.RLS).RetireCredential(ctx, team, key.ID, time.Now().UTC(), nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	retiring, err := b.owner.GetOperation(ctx, claim.ID)
	require.NoError(t, err)
	require.True(t, retiring.RetireSpace)
	require.Equal(t, &key.ID, retiring.TargetCredentialID)
	require.Equal(t, claim.Fence, retiring.Fence)
	require.Equal(t, claim.TargetGeneration, retiring.TargetGeneration)
	upgraded, err := b.Store.GetPrivacyRecord(ctx, id)
	require.NoError(t, err)
	require.True(t, upgraded.LocalRetirementUpgrade)
	require.False(t, upgraded.Scope.RetireSpace)
	require.True(t, upgraded.Decision == decision.Decision)
	upgradedScope, err := transfer.PrivacyScopeFingerprint(upgraded.Scope)
	require.NoError(t, err)
	require.Equal(t, scope, upgradedScope)
	require.True(t, b.review(t, id).RetireCredential)
	var disabled bool
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT credential.status='disabled' AND membership.status='revoked'
			FROM credentials credential JOIN team_memberships membership ON membership.team_id=credential.team_id
			AND membership.actor_identity_id=credential.actor_identity_id WHERE credential.team_id=? AND credential.id=?`, team, key.ID).Row().Scan(&disabled)
	}))
	require.True(t, disabled)
	b.execute(t, claim)
	a.execute(t, a.claim(t, left))
	verifyPrivacyCompletion(t, a, b, job, id)
	b.lifecycle(t, key.MemorySpaceID, domain.MemorySpaceRetired, key.MemorySpaceGeneration+1)
	a.lifecycle(t, key.MemorySpaceID, domain.MemorySpaceActive, key.MemorySpaceGeneration+1)
	for _, host := range []*privacyHost{a, b} {
		host.evidence(t, team, fragment, false)
	}
	failed, err := b.owner.GetOperation(ctx, original.ID)
	require.NoError(t, err)
	require.Equal(t, domain.PrivateMemoryErasureFailed, failed.Status)
}

func migratedPrivacyHost(t *testing.T) (*privacyHost, []*domain.Credential, []uuid.UUID) {
	t.Helper()
	var writers, ingests []uuid.UUID
	var team uuid.UUID
	source := newTransferDatabaseWithInstaller(t, "transfer-fixture-model", 3, func(ctx context.Context, db *gorm.DB) error {
		legacy, err := storage.NewLegacyMigrator(db)
		require.NoError(t, err)
		require.NoError(t, legacy.RunUpTo(ctx, 20261013010000))
		rls := storage.NewRLS()
		team, writers, ingests = testfixture.SeedLegacyPrivateHistory(t, db, rls, 3)
		require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			if err := testfixture.InsertLegacyAssessment(tx, team, ingests[0]); err != nil {
				return err
			}

			for _, id := range writers {
				if err := tx.Exec(`INSERT INTO membership_grants(membership_id,grant_name,source)
                 SELECT id,unnest(maximum_grants),'explicit' FROM team_memberships WHERE actor_identity_id=?`, id).Error; err != nil {
					return err
				}
				if err := tx.Exec(`INSERT INTO credentials(id,team_id,actor_identity_id,key_hash,key_prefix,key_suffix,name,scopes,memory_binding,memory_space_id)
                 SELECT ?,team_id,?,?,?,'test01',?,ARRAY['read','write'],'profile_private',id FROM memory_spaces WHERE team_id=? AND kind='profile_private'`,
					id, id, transferFixtureVerifier(t), id.String()[:24], "legacy "+id.String(), team).Error; err != nil {
					return err
				}
				if err := tx.Exec(`UPDATE ownership_aliases SET credential_id=? WHERE legacy_owner_id=?`, id, id).Error; err != nil {
					return err
				}
			}
			// The third writer cites the other two, so the converter creates
			// two independent supporting copies in the third writer's space.
			return tx.Exec(`INSERT INTO evidence_occurrences(team_id,occurrence_id,canonical_fragment_id,canonical_owner_profile_id,
                ingest_id,owner_profile_id,space_id,space_generation,evidence_index,content,content_hash)
                SELECT team_id,gen_random_uuid(),fragment_id,owner_profile_id,?,?,space_id,1,
                    row_number() OVER (ORDER BY fragment_id),content,content_hash
                FROM evidence_fragments WHERE team_id=? AND owner_profile_id<>?`, ingests[2], writers[2], team, writers[2]).Error
		}))
		require.NoError(t, legacy.PreparePrivateMemoryMigration(ctx))
		repo := privacypg.NewPrivateMemoryRepository(db, rls)
		report, err := repo.InspectPrivateMemoryMigration(ctx)
		require.NoError(t, err)
		require.NoError(t, repo.MigratePrivateMemory(ctx, report.SourceFingerprint))
		require.NoError(t, legacy.RunUpThroughEvidenceOnly(ctx))
		require.NoError(t, legacy.RunUp(ctx))
		return storage.RunUp(ctx, db)
	})

	repo := accesspg.NewCredentialRepository(source.App, source.RLS, nil)
	var keys []*domain.Credential
	for _, id := range writers {
		key, err := repo.GetByIDForTeam(t.Context(), team, id)
		require.NoError(t, err)
		require.NotNil(t, key)
		keys = append(keys, key)
	}
	copies := make([]uuid.UUID, 2)
	for i := range copies {
		copies[i] = uuid.MustParse(privacycontract.PrivateMigrationCopyID(keys[2].MemorySpaceID.String(), ingests[i].String()))
	}
	return privacyHostFor(t, source), keys, copies
}

func (h *privacyHost) verifySupport(t *testing.T, job, ingest uuid.UUID, destination *domain.Credential, generation int64, removed bool) {
	t.Helper()
	var immutable, disposed, present, liveKey, fragments, purged bool
	require.NoError(t, h.RLS.WithSystemTx(t.Context(), h.App, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT copy.current_key_hash=copy.copy_id AND copy.space_generation=? AND copy.space_id=?,
			copy.state='disposed',row.ingest_id IS NOT NULL,
			COALESCE(row.space_generation=? AND mapping.destination_generation=row.space_generation
				AND dense_mem_transfer_copy_key('knowledge_ingests',jsonb_build_array(row.team_id,row.ingest_id))=copy.current_key_hash,false),
			EXISTS(SELECT 1 FROM team_transfer_fragments f WHERE f.job_id=copy.job_id AND f.copy_id=copy.copy_id),
			mapping.purged_at IS NOT NULL
			FROM team_transfer_record_copies copy JOIN private_memory_migration_records mapping
				ON mapping.team_id=? AND mapping.source_table='knowledge_ingests'
				AND mapping.destination_key=jsonb_build_array(mapping.team_id,?::uuid)
			LEFT JOIN knowledge_ingests row ON row.team_id=mapping.team_id AND row.ingest_id=?
			WHERE copy.job_id=? AND copy.copy_id=dense_mem_transfer_copy_key(mapping.source_table,mapping.destination_key)`,
			destination.MemorySpaceGeneration, destination.MemorySpaceID, generation, destination.TeamID, ingest, ingest, job).
			Row().Scan(&immutable, &disposed, &present, &liveKey, &fragments, &purged)
	}))
	require.True(t, immutable)
	require.Equal(t, removed, disposed)
	require.Equal(t, removed, purged)
	require.Equal(t, !removed, present)
	require.Equal(t, !removed, liveKey)
	require.Equal(t, !removed, fragments)
}

func TestTeamTransferPrivacyLineageRebase(t *testing.T) {
	a, keys, copies := migratedPrivacyHost(t)
	b := newPrivacyHost(t)
	// Both origins must support current writes, transfer, erasure and
	// generation rebase even if conversion progress is unavailable.
	for _, host := range []*privacyHost{a, b} {
		require.NoError(t, host.Admin.Exec("DELETE FROM private_memory_migration_state").Error)
		require.NoError(t, storage.RunUp(t.Context(), host.App))
	}
	first, second, holder := keys[0], keys[1], keys[2]
	team := first.TeamID
	a.remember(t, first, domain.MemorySpacePrivate, "Origin one")
	a.remember(t, second, domain.MemorySpacePrivate, "Origin two")
	kept := a.remember(t, holder, domain.MemorySpacePrivate, "Independent evidence in the destination space.")
	firstCopy, secondCopy := copies[0], copies[1]
	// The legacy assessment is sealed separately from its active parent.
	type placement struct {
		assessment, space uuid.UUID
		generation        int64
	}
	sealed := func(h *privacyHost) placement {
		t.Helper()
		var p placement
		require.NoError(t, h.Admin.Raw(`SELECT a.semantic_assessment_id,a.space_id,a.space_generation
            FROM semantic_assessments a JOIN memory_spaces s ON s.id=a.space_id
            JOIN knowledge_ingests i ON i.team_id=a.team_id AND i.ingest_id=a.attempt_id
            WHERE a.team_id=? AND s.migration_archive AND s.lifecycle_state='sealed' AND a.space_id<>i.space_id`, team).
			Row().Scan(&p.assessment, &p.space, &p.generation))
		return p
	}
	original := sealed(a)
	move := confirmTransfer(t, a.transferDatabaseFixture, b.transferDatabaseFixture, team)
	staged := stageTransferManually(t, a.transferDatabaseFixture, b.transferDatabaseFixture, move)
	require.Equal(t, transfer.AwaitingRebuild, staged.Phase)
	require.NotNil(t, staged.RebuildReview)
	_, err := b.Service.Rebuild(t.Context(), b.Actor, move.ID, staged.RebuildReview.Version)
	require.NoError(t, err)
	startTransferWorker(t, b.Service)
	job := releasePrivacyMove(t, a, b, move)
	hosts := []*privacyHost{a, b}
	for _, host := range hosts {
		require.Equal(t, original, sealed(host))
		require.NoError(t, storage.RunUp(t.Context(), host.App))
		host.verifySupport(t, job, firstCopy, holder, holder.MemorySpaceGeneration, false)
		host.verifySupport(t, job, secondCopy, holder, holder.MemorySpaceGeneration, false)
		runPrivacyWorker(t, host.Service)
	}
	for index, origin := range []*domain.Credential{first, second} {
		id, _ := b.request(t, job, origin.MemorySpaceID)
		if index == 0 {
			// The converted supporting record lives in a third owner's space.
			// A hold on either installation must protect the copy on both.
			for i, host := range hosts {
				if !t.Run([]string{"held_source", "held_destination"}[i], func(t *testing.T) {
					_, placed, err := host.owner.PlaceLegalHold(t.Context(), holder.MemorySpaceID, "converted_support")
					require.NoError(t, err)
					require.True(t, placed)
					waitPrivacyReview(t, a, b, job, id, host == a, host == b)
					// Destination is active. A hold reported by either host must delay
					// disposal, but membership in a finished check is not itself a hold.
					event := uuid.New()
					require.NoError(t, b.Admin.Exec(`INSERT INTO audit_log(id,team_id,memory_space_id,timestamp,operation,entity_type,entity_id)
 VALUES(?,?,?,now()-interval '40 days','UPDATE','memory','copy-hold')`, event, team, holder.MemorySpaceID).Error)
					sweep := func() bool {
						t.Helper()
						_, err := auditpg.NewStore(b.App, b.RLS).PruneAuditBatch(t.Context(), auditcontract.RetentionCursor{})
						require.NoError(t, err)
						var kept bool
						require.NoError(t, b.Admin.Raw("SELECT EXISTS(SELECT FROM audit_log WHERE id=?)", event).Row().Scan(&kept))
						return kept
					}
					require.True(t, sweep())
					for _, peer := range hosts {
						review := peer.review(t, id)
						require.True(t, review.Held)
						_, err := peer.Service.ApprovePrivacy(t.Context(), peer.Actor, id, review.Version)
						require.ErrorIs(t, err, transfer.ErrBlocked)
						peer.noClaim(t)
						peer.verifySupport(t, job, firstCopy, holder, holder.MemorySpaceGeneration, false)
						peer.evidence(t, team, kept, true)
					}
					_, released, err := host.owner.ReleaseLegalHold(t.Context(), holder.MemorySpaceID)
					require.NoError(t, err)
					require.True(t, released)
					waitPrivacyReview(t, a, b, job, id, false, false)
					// The privacy workers also take the team lock during reconciliation.
					deadline := time.Now().Add(5 * time.Second)
					for sweep() {
						require.True(t, time.Now().Before(deadline), "released hold still blocks audit retention")
						time.Sleep(20 * time.Millisecond)
					}
				}) {
					return
				}
			}
		}
		left, right := approveErasure(t, a, b, job, id)
		leftClaim, rightClaim := a.claim(t, left), b.claim(t, right)
		require.ErrorContains(t, b.RLS.WithSystemTx(t.Context(), b.App, func(tx *gorm.DB) error {
			if err := tx.Exec(`SELECT set_config('app.transfer_job_id',?,true),set_config('app.transfer_privacy_intent_id',?,true),
				set_config('app.private_erasure_operation_id',?,true),set_config('app.private_erasure_rebase_space_id',?,true)`,
				job.String(), id.String(), rightClaim.ID.String(), holder.MemorySpaceID.String()).Error; err != nil {
				return err
			}
			if err := tx.Exec("UPDATE memory_spaces SET generation=generation+1 WHERE id=?", holder.MemorySpaceID).Error; err != nil {
				return err
			}
			return tx.Exec(`UPDATE remember_attempt_events SET space_generation=space_generation+1,event_kind='tampered'
				WHERE team_id=? AND space_id=?`, team, holder.MemorySpaceID).Error
		}), "private erasure rebase can change only the placement generation")
		a.execute(t, leftClaim)
		b.execute(t, rightClaim)
		verifyPrivacyCompletion(t, a, b, job, id)
		generation := holder.MemorySpaceGeneration + int64(index) + 1
		for _, host := range hosts {
			host.lifecycle(t, holder.MemorySpaceID, domain.MemorySpaceActive, generation)
			host.evidence(t, team, kept, true)
			var provenance int64
			var current bool
			require.NoError(t, host.RLS.WithSystemTx(t.Context(), host.App, func(tx *gorm.DB) error {
				return tx.Raw(`SELECT count(*),COALESCE(bool_and(item.space_generation=? AND part.space_generation=?
					AND occurrence.space_generation=? AND item.content=occurrence.content),false)
					FROM remember_submitted_items item JOIN remember_item_partitions part USING(team_id,source_item_id,owner_profile_id,space_id)
					JOIN evidence_occurrences occurrence ON occurrence.team_id=part.team_id AND occurrence.occurrence_id=part.occurrence_id
					WHERE item.team_id=? AND item.space_id=? AND occurrence.canonical_fragment_id=?`,
					generation, generation, generation, team, holder.MemorySpaceID, kept).Row().Scan(&provenance, &current)
			}))
			require.EqualValues(t, 1, provenance)
			require.True(t, current)
			var retained bool
			require.NoError(t, host.Admin.Raw(`SELECT EXISTS(SELECT FROM semantic_assessments WHERE team_id=? AND semantic_assessment_id=?)`, team, original.assessment).Row().Scan(&retained))
			require.False(t, retained)
			host.verifySupport(t, job, firstCopy, holder, generation, true)
			host.verifySupport(t, job, secondCopy, holder, generation, index == 1)
			require.NoError(t, storage.RunUp(t.Context(), host.App))
		}
	}
	operations, err := a.Service.ListPrivacy(t.Context(), a.Actor, job, 0, 0)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(operations), 2)
	for offset, operation := range operations {
		page, err := a.Service.ListPrivacy(t.Context(), a.Actor, job, 1, offset)
		require.NoError(t, err)
		require.Len(t, page, 1)
		require.Equal(t, operation.ID, page[0].ID)
		require.Empty(t, page[0].Version)
	}
}

func TestTeamTransferAbortedStagingDisposal(t *testing.T) {
	ctx := t.Context()
	a, b := newPrivacyHost(t), newPrivacyHost(t)
	team, key := a.team(t, "privacy-abort")
	original := a.remember(t, key, domain.MemorySpacePrivate, "The original remains after staging disposal.")
	job := confirmTransfer(t, a.transferDatabaseFixture, b.transferDatabaseFixture, team)
	staged := stageTransferManually(t, a.transferDatabaseFixture, b.transferDatabaseFixture, job)
	require.Equal(t, transfer.Preparing, staged.Phase)
	stale, err := b.Store.Claim(ctx, "old-download-worker", 2*time.Minute)
	require.NoError(t, err)
	require.NotNil(t, stale)
	aborted, err := a.Service.Cancel(ctx, a.Actor, job.ID)
	require.NoError(t, err)
	require.Equal(t, transfer.Aborted, aborted.Phase)
	require.NotEmpty(t, aborted.Decision)
	hosts := []*privacyHost{a, b}
	for _, host := range hosts {
		require.Positive(t, host.fragments(t, job.ID, key.MemorySpaceID))
		require.NoError(t, host.RLS.WithSystemTx(ctx, host.App, func(tx *gorm.DB) error {
			if err := tx.Exec("UPDATE team_transfer_jobs SET expires_at=clock_timestamp()-interval '1 minute' WHERE id=?", job.ID).Error; err != nil {
				return err
			}
			return tx.Exec("UPDATE team_transfer_pairings SET revoked=true,expires_at=clock_timestamp()-interval '1 minute' WHERE id=?", job.PairingID).Error
		}))
	}
	_, err = a.Store.ReadPart(ctx, job.ID, staged.Manifest.SnapshotID, 0)
	require.ErrorIs(t, err, transfer.ErrDenied)
	require.NoError(t, a.Store.EnsureStagingDisposal(ctx, *aborted))
	operations, err := a.Service.ListPrivacy(ctx, a.Actor, job.ID, 100, 0)
	require.NoError(t, err)
	require.Len(t, operations, 1)
	require.Equal(t, privacycontract.TransferStagingDisposal, operations[0].Kind)
	id := operations[0].ID
	syncCtx, stopSync := context.WithTimeout(ctx, 5*time.Second)
	defer stopSync()
	var syncedRecords []transfer.PrivacyRecord
	var syncErr error
	synced := make(chan struct{})
	require.NoError(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
		var locked uuid.UUID
		if err := tx.Raw("SELECT id FROM team_transfer_privacy_operations WHERE id=? FOR UPDATE", id).Row().Scan(&locked); err != nil {
			return err
		}
		var backend int
		if err := tx.Raw("SELECT pg_backend_pid()").Row().Scan(&backend); err != nil {
			return err
		}
		go func() {
			syncedRecords, syncErr = a.Store.PrivacySyncRecords(syncCtx, job.ID, 20)
			close(synced)
		}()
		require.Eventually(t, func() bool {
			select {
			case <-synced:
				return true
			default:
			}
			var waiting bool
			require.NoError(t, a.Admin.Raw(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity
				WHERE datname=current_database() AND ?=ANY(pg_blocking_pids(pid)))`, backend).Row().Scan(&waiting))
			return waiting
		}, 4*time.Second, 20*time.Millisecond)
		return nil
	}))
	select {
	case <-synced:
	case <-syncCtx.Done():
		t.Fatal("privacy inventory did not recover after the worker released its row")
	}
	require.NoError(t, syncErr)
	require.Len(t, syncedRecords, 1)
	require.Equal(t, id, syncedRecords[0].Scope.ID)
	runPrivacyWorker(t, a.Service)
	runPrivacyWorker(t, b.Service)
	recovered := waitTransferPhase(t, b.transferDatabaseFixture, job.ID, transfer.Aborted)
	require.True(t, recovered.Decision == aborted.Decision)
	require.False(t, recovered.Activated)
	require.Greater(t, recovered.LeaseGeneration, stale.LeaseGeneration)
	require.ErrorIs(t, b.Store.FinishAttempt(ctx, *stale, nil, "", false), transfer.ErrLeaseLost)
	require.NoError(t, b.Store.RecoverPrivacyAbort(ctx, *staged, aborted.Decision))
	destinationFence := func(expected uuid.UUID, state string) {
		t.Helper()
		var actualJob uuid.UUID
		var actualState string
		require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
			return tx.Raw("SELECT job_id,state FROM team_transfer_fences WHERE team_id=? AND direction='destination'", team).Row().Scan(&actualJob, &actualState)
		}))
		require.Equal(t, expected, actualJob)
		require.Equal(t, state, actualState)
	}
	destinationFence(job.ID, "staging")
	retry, err := b.Service.Connect(ctx, b.Actor, "https://source.transfer.test/source-prefix")
	require.NoError(t, err)
	_, err = a.Service.AllowPreview(ctx, a.Actor, retry.Request, []uuid.UUID{team})
	require.ErrorIs(t, err, transfer.ErrBlocked)
	waitPrivacyReview(t, a, b, job.ID, id, false, false)
	for _, host := range hosts {
		review := host.review(t, id)
		require.Nil(t, review.LocalOperationID)
		require.Zero(t, review.CanonicalRows)
		require.Positive(t, review.Copies)
	}
	first := b.review(t, id)
	held, err := b.Service.SetPrivacyHold(ctx, b.Actor, id, true, first.Version)
	require.NoError(t, err)
	require.True(t, held.LocalCopyHeld)
	waitPrivacyReview(t, a, b, job.ID, id, false, true)
	peerHold := a.review(t, id)
	require.True(t, peerHold.PeerHeld && !peerHold.LocalCopyHeld)
	_, err = a.Service.ApprovePrivacy(ctx, a.Actor, id, peerHold.Version)
	require.ErrorIs(t, err, transfer.ErrBlocked)
	for _, host := range hosts {
		require.Positive(t, host.fragments(t, job.ID, key.MemorySpaceID))
	}
	released, err := b.Service.SetPrivacyHold(ctx, b.Actor, id, false, b.review(t, id).Version)
	require.NoError(t, err)
	require.False(t, released.LocalCopyHeld)
	waitPrivacyReview(t, a, b, job.ID, id, false, false)
	_, err = b.Service.ApprovePrivacy(ctx, b.Actor, id, first.Version)
	require.ErrorIs(t, err, transfer.ErrStale)
	a.approve(t, id)
	b.approve(t, id)
	verifyPrivacyCompletion(t, a, b, job.ID, id)
	for _, host := range hosts {
		var stagedRows, ordinaryRequests, unreconciled int64
		require.NoError(t, host.RLS.WithSystemTx(ctx, host.App, func(tx *gorm.DB) error {
			return tx.Raw(`SELECT (SELECT count(*) FROM team_transfer_fragments WHERE job_id=?)
				+(SELECT count(*) FROM team_transfer_rebuild_documents WHERE job_id=?)
				+(SELECT count(*) FROM team_transfer_rebuild_history WHERE job_id=?)
				+(SELECT count(*) FROM team_transfer_validated_rows WHERE job_id=?),
				(SELECT count(*) FROM private_memory_erasure_operations WHERE team_id=?),
				(SELECT count(*) FROM team_transfer_copies WHERE job_id=? AND (state<>'disposed' OR disposal_receipt=''))`,
				job.ID, job.ID, job.ID, job.ID, team, job.ID).Row().Scan(&stagedRows, &ordinaryRequests, &unreconciled)
		}))
		require.Zero(t, stagedRows)
		require.Zero(t, ordinaryRequests)
		require.Zero(t, unreconciled)
	}
	a.lifecycle(t, key.MemorySpaceID, domain.MemorySpaceActive, key.MemorySpaceGeneration)
	a.evidence(t, team, original, true)
	b.evidence(t, team, original, false)
	active, err := accesspg.NewCredentialRepository(a.App, a.RLS, nil).GetByIDForTeam(ctx, team, key.ID)
	require.NoError(t, err)
	require.NotNil(t, active)
	destinationFence(job.ID, "aborted")
	next := confirmTransfer(t, a.transferDatabaseFixture, b.transferDatabaseFixture, team)
	require.NotEqual(t, job.ID, next.ID)
	require.Equal(t, transfer.AwaitingSource, next.Phase)
	destinationFence(next.ID, "staging")
	for offset, want := range []uuid.UUID{next.ID, job.ID} {
		page, err := b.Service.List(ctx, b.Actor, 1, offset)
		require.NoError(t, err)
		require.Len(t, page, 1)
		require.Equal(t, want, page[0].ID)
	}
}

func headingTransferErasure(t *testing.T) {
	ctx := t.Context()
	a, b := newPrivacyHost(t), privacyHostFor(t, newTransferDatabaseWithSearch(t, "heading-erasure", 4))
	team, key := a.team(t, "heading-erasure")
	a.rememberParts(t, key, domain.MemorySpacePrivate, "Atlas\n", "Storage moved.")
	job := confirmTransfer(t, a.transferDatabaseFixture, b.transferDatabaseFixture, team)
	staged := stageTransferManually(t, a.transferDatabaseFixture, b.transferDatabaseFixture, job)
	require.Equal(t, transfer.AwaitingRebuild, staged.Phase)
	require.EqualValues(t, 3, staged.RebuildReview.PrivateDocuments)
	_, err := b.Service.Rebuild(ctx, b.Actor, job.ID, staged.RebuildReview.Version)
	require.NoError(t, err)
	stop := startTransferWorker(t, b.Service)
	waitTransferPhase(t, a.transferDatabaseFixture, job.ID, transfer.AwaitingHandoff)
	_, err = a.Service.Release(ctx, a.Actor, job.ID, job.Review.Version)
	require.NoError(t, err)
	waitTransferPhase(t, b.transferDatabaseFixture, job.ID, transfer.Completed)
	waitTransferPhase(t, a.transferDatabaseFixture, job.ID, transfer.Completed)
	stop()
	check := func(h *privacyHost, erased bool) {
		t.Helper()
		var headings, vectors, copies, rebuild int
		require.NoError(t, h.RLS.WithSystemTx(ctx, h.App, func(tx *gorm.DB) error {
			return tx.Raw(`SELECT (SELECT count(*) FROM remember_headings WHERE team_id=?),
 (SELECT count(*) FROM recall_heading_vectors WHERE team_id=?),
 (SELECT count(*) FROM team_transfer_record_copies WHERE job_id=? AND space_id=? AND state<>'disposed'),
 (SELECT count(*) FROM team_transfer_rebuild_documents WHERE job_id=?)`, team, team, job.ID, key.MemorySpaceID, job.ID).Row().Scan(&headings, &vectors, &copies, &rebuild)
		}))
		if erased {
			require.Zero(t, headings+vectors+copies+rebuild)
			return
		}
		require.Equal(t, 1, headings)
		require.Equal(t, 1, vectors)
		require.Positive(t, copies)
		if h == b {
			require.Equal(t, 3, rebuild)
		}
	}
	check(a, false)
	check(b, false)
	id, _ := b.request(t, job.ID, key.MemorySpaceID)
	runPrivacyWorker(t, a.Service)
	runPrivacyWorker(t, b.Service)
	left, right := approveErasure(t, a, b, job.ID, id)
	a.execute(t, a.claim(t, left))
	b.execute(t, b.claim(t, right))
	verifyPrivacyCompletion(t, a, b, job.ID, id)
	check(a, true)
	check(b, true)
}
