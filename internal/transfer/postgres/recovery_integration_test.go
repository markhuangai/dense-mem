//go:build integration

package postgres

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"
	privacypg "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	"github.com/markhuangai/dense-mem/internal/service/semanticwrite"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/markhuangai/dense-mem/internal/transfer"
)

func retriedTransfer[T any](t *testing.T, f *transferDatabaseFixture, op func(*store) (T, error)) T {
	t.Helper()
	return testfixture.RetriedResult(t, f.App, func(db *gorm.DB) (T, error) {
		r := *f.Store
		r.db = db
		return op(&r)
	})
}

func retryTransferWrite(t *testing.T, f *transferDatabaseFixture, op func(*store) error) {
	t.Helper()
	retriedTransfer(t, f, func(r *store) (struct{}, error) { return struct{}{}, op(r) })
}

func TestTransferPublicationRecovery(t *testing.T) {
	ctx := t.Context()
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	team, key := a.team(t, "interrupted")
	a.remember(t, key, domain.MemorySpacePrivate, "Keep this private through handoff")
	a.sso(t, team, "transfer-subject")
	override := `[{"team_id":"` + team.String() + `","max_concurrency":2}]`
	_, err := a.Settings.UpdateTopicMaintenanceSettings(ctx, map[string]string{domain.AppConfigTopicMaintenanceConcurrency: "3", domain.AppConfigTopicMaintenanceTeamOverrides: override}, "control", "", "")
	require.NoError(t, err)
	_, err = b.Settings.UpdateTopicMaintenanceSettings(ctx, map[string]string{domain.AppConfigTopicMaintenanceConcurrency: "1"}, "control", "", "")
	require.NoError(t, err)
	b.team(t, "unrelated")
	choice, pairing := pairedTransfer(t, a, b, team)
	challenge := pairing.Request.Challenge
	name := "recovered"
	inv := retriedTransfer(t, a, func(r *store) (*transfer.Inventory, error) { return r.InspectSource(ctx, team, challenge) })
	require.Equal(t, team, inv.TeamID)
	require.NotNil(t, inv.MaintenanceConcurrency)
	require.Equal(t, 2, *inv.MaintenanceConcurrency)
	selection := transfer.Selection{Choice: choice.Reference, DestinationName: name}
	blocked, err := b.Service.Preview(ctx, b.Actor, pairing.Request.ID, selection)
	require.NoError(t, err)
	require.True(t, hasTransferFinding(blocked, "maintenance_capacity"))
	require.Equal(t, "blocked", blocked.Status)
	_, err = b.Settings.UpdateTopicMaintenanceSettings(ctx, map[string]string{domain.AppConfigTopicMaintenanceConcurrency: "3"}, "control", "", "")
	require.NoError(t, err)
	dest := retriedTransfer(t, b, func(r *store) (string, error) {
		fingerprint, _, _, err := r.InspectDestination(ctx, *inv, name, challenge)
		return fingerprint, err
	})
	for section, category := range inv.Categories {
		switch category.Name {
		case "sso_identities", "sso_group_mappings", "credentials":
			request := transfer.Comparison{Section: section, Fingerprint: inv.Fingerprint}
			page := retriedTransfer(t, a, func(r *store) (*transfer.Comparison, error) { return r.CompareSource(ctx, team, challenge, request) })
			require.Equal(t, section, page.Section)
			page.Context = dest
			findings := retriedTransfer(t, b, func(r *store) ([]transfer.Finding, error) { return r.CompareDestination(ctx, challenge, *page) })
			require.NotEqual(t, "blocked", transfer.ReviewStatus(findings))
		}
	}
	review, err := b.Service.Preview(ctx, b.Actor, pairing.Request.ID, selection)
	require.NoError(t, err)
	require.NotEqual(t, "blocked", review.Status)
	require.Equal(t, inv.Fingerprint, review.Inventory.Fingerprint)
	consent := transfer.Confirmation{ReviewID: review.ID, Version: review.Version, OperationID: uuid.New(), CompatibilityAccepted: true, ScopeAccepted: true}
	for _, f := range review.Findings {
		if f.Level == "warning" {
			consent.Warnings = append(consent.Warnings, f.Code)
		}
	}
	job := retriedTransfer(t, b, func(r *store) (*transfer.Job, error) { return r.Confirm(ctx, b.Actor, *review, consent) })
	replay, err := b.Store.ConfirmationReceipt(ctx, b.Actor, consent)
	require.NoError(t, err)
	require.Equal(t, job.ID, replay.ID)
	peer := retriedTransfer(t, a, func(r *store) (*transfer.Pairing, error) { return r.GetPairing(ctx, job.PairingID) })
	accepted := retriedTransfer(t, a, func(r *store) (*transfer.Job, error) {
		return r.ReceiveConfirmation(ctx, *peer, transfer.PeerJob(*job))
	})
	require.Equal(t, job.ID, accepted.ID)
	paused := retriedTransfer(t, a, func(r *store) (*transfer.Job, error) { return r.ApprovePause(ctx, a.Actor, job.ID, review.Version) })
	require.Equal(t, transfer.Snapshotting, paused.Phase)

	claim := func(f *transferDatabaseFixture) *transfer.Job {
		t.Helper()
		j := retriedTransfer(t, f, func(r *store) (*transfer.Job, error) { return r.Claim(ctx, "retry", 10*time.Minute) })
		require.NotNil(t, j)
		require.Equal(t, job.ID, j.ID)
		return j
	}
	finish := func(f *transferDatabaseFixture, c *transfer.Job) {
		t.Helper()
		retryTransferWrite(t, f, func(r *store) error { return r.FinishAttempt(ctx, *c, nil, "", false) })
	}
	sourceClaim := claim(a)
	retryTransferWrite(t, a, func(r *store) error { return r.RenewLease(ctx, *sourceClaim, 10*time.Minute) })
	source := paused
	for batch := 0; source.Phase == transfer.Snapshotting && batch < 100; batch++ {
		retryTransferWrite(t, a, func(r *store) error { return r.BuildSnapshotBatch(ctx, *sourceClaim) })
		source, err = a.Store.GetJob(ctx, job.ID)
		require.NoError(t, err)
	}
	require.Equal(t, transfer.Downloading, source.Phase)
	require.NotEmpty(t, source.Manifest.Parts)
	finish(a, sourceClaim)
	c := claim(b)
	retryTransferWrite(t, b, func(r *store) error { return r.SavePeerState(ctx, *c, *source) })
	finish(b, c)
	for index := range source.Manifest.Parts {
		c = claim(b)
		require.Equal(t, index, c.VerifiedParts)
		part := retriedTransfer(t, a, func(r *store) (*transfer.Part, error) {
			return r.ReadPart(ctx, job.ID, source.Manifest.SnapshotID, index)
		})
		retryTransferWrite(t, b, func(r *store) error { return r.SavePart(ctx, *c, *source.Manifest, *part) })
		finish(b, c)
	}
	c = claim(b)
	require.Equal(t, transfer.Validating, c.Phase)
	retryTransferWrite(t, b, func(r *store) error { return r.ValidateStaging(ctx, *c) })
	finish(b, c)
	c = claim(b)
	require.Equal(t, transfer.Preparing, c.Phase)
	fingerprint := retriedTransfer(t, b, func(r *store) (string, error) { return r.PrepareDestination(ctx, *c) })
	require.NotEmpty(t, fingerprint)
	sign := func(f *transferDatabaseFixture, state *transfer.Job, decision string) string {
		t.Helper()
		identity, err := f.Store.Identity(ctx)
		require.NoError(t, err)
		receipt, err := transfer.ReceiptFor(*state, fingerprint, decision)
		require.NoError(t, err)
		proof, err := transfer.Sign(identity, receipt)
		require.NoError(t, err)
		return proof
	}
	prepared := sign(b, c, "prepared")
	retryTransferWrite(t, b, func(r *store) error { return r.SavePrepared(ctx, *c, prepared) })
	finish(b, c)
	retryTransferWrite(t, a, func(r *store) error { return r.ReceivePrepared(ctx, job.ID, prepared) })
	release := sign(a, source, "release")
	released := retriedTransfer(t, a, func(r *store) (*transfer.Job, error) { return r.Release(ctx, a.Actor, job.ID, review.Version, release) })
	require.Equal(t, transfer.Released, released.Phase)
	c = claim(b)
	retryTransferWrite(t, b, func(r *store) error { return r.SavePeerState(ctx, *c, *released) })
	finish(b, c)
	c = claim(b)
	require.Equal(t, transfer.Released, c.Phase)
	require.ErrorIs(t, b.Store.Activate(ctx, *c, "different"), transfer.ErrConflict)
	teams := access.NewTeamRepository(b.App, b.RLS)
	before, err := teams.GetByID(ctx, team)
	require.NoError(t, err)
	require.Nil(t, before)
	retryTransferWrite(t, b, func(r *store) error { return r.Activate(ctx, *c, release) })
	require.NoError(t, b.Store.Activate(ctx, *c, release))
	published := retriedTransfer(t, b, func(r *store) (*transfer.Job, error) { return r.GetJob(ctx, job.ID) })
	require.True(t, published.Activated)
	after, err := teams.GetByID(ctx, team)
	require.NoError(t, err)
	require.NotNil(t, after)
	require.Equal(t, name, after.Name)
	settings, err := b.Settings.GetTopicMaintenanceSettings(ctx)
	require.NoError(t, err)
	require.Len(t, settings.Effective.TeamConcurrencyOverrides, 1)
	require.Equal(t, team.String(), settings.Effective.TeamConcurrencyOverrides[0].TeamID)
	require.Equal(t, 2, settings.Effective.TeamConcurrencyOverrides[0].MaxConcurrency)
	finish(b, c)
}

func TestTransferErasureReviewRecovery(t *testing.T) {
	ctx := t.Context()
	a, b := newPrivacyHost(t), newPrivacyHost(t)
	team, key := a.team(t, "review-resume")
	evidence := a.remember(t, key, domain.MemorySpacePrivate, "Do not erase before both approvals.")
	jobID := publishPrivacyMove(t, a, b, team)
	// Discovery and erasure use separate leases. A stale worker cannot
	// reschedule the peer once its discovery claim has been released.
	host := a.transferDatabaseFixture
	discoveries := retriedTransfer(t, host, func(s *store) ([]transfer.PrivacyDiscovery, error) { return s.PrivacyJobs(ctx, 1, time.Minute) })
	require.Len(t, discoveries, 1)
	require.Equal(t, jobID, discoveries[0].Job.ID)
	next := time.Now().Add(time.Hour)
	retryTransferWrite(t, host, func(s *store) error { return s.FinishPrivacyDiscovery(ctx, discoveries[0], next, time.Time{}) })
	require.ErrorIs(t, a.Store.FinishPrivacyDiscovery(ctx, discoveries[0], next, time.Time{}), transfer.ErrLeaseLost)
	target := key.MemorySpaceID
	op := testfixture.RetriedResult(t, b.App, func(d *gorm.DB) (*domain.PrivateMemoryErasureOperation, error) {
		result, _, err := privacypg.NewPrivateMemoryRepository(d, b.RLS).RequestControlErasure(ctx, target, privacy.Hash("scope"), privacy.Hash("request"), "review")
		return result, err
	})
	records := retriedTransfer(t, b.transferDatabaseFixture, func(s *store) ([]transfer.PrivacyRecord, error) { return s.ListPrivacyRecords(ctx, jobID, 10, 0) })
	require.Len(t, records, 1)
	require.Equal(t, op.ID, *records[0].Scope.LocalOperationID)
	id := records[0].Scope.ID
	local := retriedTransfer(t, b.transferDatabaseFixture, func(s *store) (*transfer.PrivacyRecord, error) { return s.InspectPrivacy(ctx, id) })
	require.Positive(t, local.LocalInventory.CanonicalRows)
	require.Positive(t, local.LocalInventory.Copies)
	_, err := transfer.PrivacyReviewVersion(b.Actor, *local)
	require.ErrorIs(t, err, transfer.ErrBlocked)
	job, err := a.Store.GetJob(ctx, jobID)
	require.NoError(t, err)
	// Only public scope and inventory travel between peers.
	scope, inventory := local.Scope, *local.LocalInventory
	scope.LocalOperationID, inventory.LocalOperationID = nil, nil
	state := transfer.PrivacyPeerState{Scope: scope, Inventory: &inventory}
	invalid := state
	invalid.Scope.LocalOperationID = &op.ID
	_, err = a.Store.ReceivePrivacyState(ctx, *job, invalid)
	require.ErrorIs(t, err, transfer.ErrDenied)
	remote := retriedTransfer(t, a.transferDatabaseFixture, func(s *store) (*transfer.PrivacyRecord, error) {
		return s.ReceivePrivacyState(ctx, *job, state)
	})
	require.Equal(t, inventory.Fingerprint, remote.PeerInventory.Fingerprint)
	page := retriedTransfer(t, b.transferDatabaseFixture, func(s *store) (*transfer.PrivacyCopyPage, error) {
		return s.PrivacyCopyPage(ctx, id, inventory.Fingerprint, "")
	})
	require.NotEmpty(t, page.Keys)
	require.Empty(t, page.Next)
	incomplete := *page
	incomplete.Keys = nil
	require.ErrorIs(t, a.Store.SavePrivacyCopyPage(ctx, *remote, incomplete), transfer.ErrIntegrity)
	retryTransferWrite(t, a.transferDatabaseFixture, func(s *store) error { return s.SavePrivacyCopyPage(ctx, *remote, *page) })
	require.NoError(t, a.Store.SavePrivacyCopyPage(ctx, *remote, *page))
	ready := a.privacyRecord(t, jobID, id)
	require.True(t, ready.PeerPageDone)
	version, err := transfer.PrivacyReviewVersion(a.Actor, ready)
	require.NoError(t, err)
	held := retriedTransfer(t, a.transferDatabaseFixture, func(s *store) (*transfer.PrivacyRecord, error) {
		return s.SetPrivacyCopyHold(ctx, a.Actor, id, true, version)
	})
	require.True(t, held.LocalInventory.Held)
	staleVersion := version
	version, err = transfer.PrivacyReviewVersion(a.Actor, *held)
	require.NoError(t, err)
	require.NotEqual(t, staleVersion, version)
	_, err = a.Store.ApprovePrivacyRecord(ctx, a.Actor, id, version)
	require.ErrorIs(t, err, transfer.ErrBlocked)
	released, err := a.Store.SetPrivacyCopyHold(ctx, a.Actor, id, false, version)
	require.NoError(t, err)
	require.False(t, released.LocalInventory.Held)
	_, err = a.Store.ApprovePrivacyRecord(ctx, a.Actor, id, version)
	require.ErrorIs(t, err, transfer.ErrStale)
	version, err = transfer.PrivacyReviewVersion(a.Actor, *released)
	require.NoError(t, err)
	approved := retriedTransfer(t, a.transferDatabaseFixture, func(s *store) (*transfer.PrivacyRecord, error) {
		return s.ApprovePrivacyRecord(ctx, a.Actor, id, version)
	})
	require.True(t, approved.LocalApproved)
	require.False(t, approved.PeerApproved)
	require.NotNil(t, approved.Scope.LocalOperationID)
	require.NotEqual(t, op.ID, *approved.Scope.LocalOperationID)
	// A different generation is a different scope. A revised request
	// within the same scope must instead invalidate the previous consent.
	changed := transfer.PrivacyPeerState{Scope: scope}
	changed.Scope.Generation++
	_, err = a.Store.ReceivePrivacyState(ctx, *job, changed)
	require.ErrorIs(t, err, transfer.ErrConflict)
	unchanged := a.privacyRecord(t, jobID, id)
	require.True(t, unchanged.LocalApproved)
	changed.Scope = scope
	changed.Scope.RequestHash = privacy.Hash("replacement request")
	revised := retriedTransfer(t, host, func(s *store) (*transfer.PrivacyRecord, error) { return s.ReceivePrivacyState(ctx, *job, changed) })
	require.Equal(t, changed.Scope.RequestHash, revised.Scope.RequestHash)
	require.Equal(t, approved.Scope.LocalOperationID, revised.Scope.LocalOperationID)
	require.False(t, revised.LocalApproved)
	require.False(t, revised.PeerPageDone)
	require.Nil(t, revised.PeerInventory)
	pending := retriedTransfer(t, host, func(s *store) ([]transfer.PrivacyRecord, error) { return s.PrivacySyncRecords(ctx, jobID, 10) })
	require.Len(t, pending, 1)
	require.Equal(t, id, pending[0].Scope.ID)
	claim := retriedTransfer(t, host, func(s *store) (*transfer.PrivacyRecord, error) {
		return s.ClaimPrivacy(ctx, "sync-worker", time.Minute)
	})
	require.NotNil(t, claim)
	require.Equal(t, id, claim.Scope.ID)
	retryTransferWrite(t, host, func(s *store) error { return s.RenewPrivacy(ctx, *claim, time.Minute) })
	retryTransferWrite(t, host, func(s *store) error {
		return s.FinishPrivacyAttempt(ctx, *claim, next, time.Time{}, "waiting_for_peer")
	})
	require.ErrorIs(t, a.Store.RenewPrivacy(ctx, *claim, time.Minute), transfer.ErrLeaseLost)
	require.ErrorIs(t, a.Store.FinishPrivacyAttempt(ctx, *claim, next, time.Time{}, "stale"), transfer.ErrLeaseLost)
	require.Equal(t, "waiting_for_peer", a.privacyRecord(t, jobID, id).LastReason)
	a.noClaim(t)
	b.noClaim(t)
	a.evidence(t, team, evidence, true)
	b.evidence(t, team, evidence, true)
}

// The provider result must survive a database retry without billing twice.
// A changed endpoint invalidates consent even after an interrupted refresh.
func TestTransferRebuildRecovery(t *testing.T) {
	ctx := t.Context()
	a, b := newTransferDatabase(t), newTransferDatabaseWithSearch(t, "replacement-model", 3)
	team, key := a.team(t, "rebuild-recovery")
	a.remember(t, key, domain.MemorySpacePrivate, "Rebuild the private document once")
	job := confirmTransfer(t, a, b, team)
	staged := stageTransferManually(t, a, b, job)
	require.Equal(t, transfer.AwaitingRebuild, staged.Phase)
	version := staged.RebuildReview.Version
	approved := retriedTransfer(t, b, func(r *store) (*transfer.Job, error) { return r.ApproveRebuild(ctx, b.Actor, job.ID, version) })
	require.Equal(t, version, approved.RebuildApproved)
	claim := retriedTransfer(t, b, func(r *store) (*transfer.Job, error) { return r.Claim(ctx, "rebuild-recovery", 5*time.Minute) })
	require.NotNil(t, claim)
	config, err := b.Config(ctx)
	require.NoError(t, err)
	batch := retriedTransfer(t, b, func(r *store) (*transfer.RebuildBatch, error) { return r.BeginRebuildBatch(ctx, *claim, config) })
	require.NotNil(t, batch)
	require.Len(t, batch.Plan.Documents, 1)
	result, err := semanticwrite.NewProviderExecutor(b.Provider).Execute(ctx, batch.Plan)
	require.NoError(t, err)
	retryTransferWrite(t, b, func(r *store) error { return r.CompleteRebuildBatch(ctx, *claim, *batch, result) })
	retryTransferWrite(t, b, func(r *store) error { return r.FinishAttempt(ctx, *claim, nil, "review_changed", false) })
	b.Provider.endpoint = "https://changed-provider.transfer.test"
	refreshed := retriedTransfer(t, b, func(r *store) (*transfer.Job, error) { return r.RefreshRebuildReview(ctx, b.Actor, job.ID) })
	require.True(t, refreshed.RebuildReview.ContractChanged)
	require.EqualValues(t, 1, refreshed.RebuildReview.CompletedResultsToRebuild)
	require.NotEqual(t, version, refreshed.RebuildReview.Version)
	_, err = b.Store.ApproveRebuild(ctx, b.Actor, job.ID, version)
	require.ErrorIs(t, err, transfer.ErrConflict)
	require.EqualValues(t, 1, b.Provider.calls.Load())
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		var archived int
		if err := tx.Raw("SELECT count(*) FROM team_transfer_rebuild_history WHERE job_id=? AND vector_ciphertext<>''", job.ID).Row().Scan(&archived); err != nil {
			return err
		}
		require.Equal(t, 1, archived)
		return nil
	}))
}
