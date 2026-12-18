//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	nethttp "net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	accesspg "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	httptransport "github.com/markhuangai/dense-mem/internal/http"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/observability"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/service/semanticwrite"
	"github.com/markhuangai/dense-mem/internal/storage/inmem"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestTeamTransferSourceAbortSnapshotRace(t *testing.T) {
	ctx := t.Context()
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	team, key := a.team(t, "snapshot-cancel-race")
	a.remember(t, key, domain.MemorySpacePrivate, "Retain valid cancellation after the final snapshot batch.")
	job := confirmTransfer(t, a, b, team)
	pairing, err := a.Store.GetPairing(ctx, job.PairingID)
	require.NoError(t, err)
	_, err = a.Store.ReceiveConfirmation(ctx, *pairing, transfer.PeerJob(*job))
	require.NoError(t, err)
	_, err = a.Service.Pause(ctx, a.Actor, job.ID, job.Review.Version)
	require.NoError(t, err)
	claim, err := a.Store.Claim(ctx, "snapshot-before-cancel", 2*time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	ready := false
	for range 1000 {
		require.NoError(t, a.Store.BuildSnapshotBatch(ctx, *claim))
		current, err := a.Store.GetJob(ctx, job.ID)
		require.NoError(t, err)
		require.Equal(t, transfer.Snapshotting, current.Phase)
		require.NoError(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
			cursor, err := readSnapshotCursor(tx, job.ID)
			if err != nil {
				return err
			}
			ready = cursor.Rows == job.Review.Inventory.Rows && cursor.Section >= len(inventory)-8
			return nil
		}))
		if ready {
			break
		}
	}
	require.True(t, ready)
	rowLock := a.Admin.WithContext(ctx).Begin()
	require.NoError(t, rowLock.Error)
	t.Cleanup(func() { rowLock.Rollback() })
	var locked uuid.UUID
	require.NoError(t, rowLock.Raw("SELECT id FROM team_transfer_jobs WHERE id=? FOR UPDATE", job.ID).Row().Scan(&locked))
	var rowBackend int
	require.NoError(t, rowLock.Raw("SELECT pg_backend_pid()").Row().Scan(&rowBackend))
	waitBlocked := func(backend int) {
		t.Helper()
		require.Eventually(t, func() bool {
			var blocked bool
			require.NoError(t, a.Admin.Raw(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity
				WHERE datname=current_database() AND ?=ANY(pg_blocking_pids(pid)))`, backend).Row().Scan(&blocked))
			return blocked
		}, 4*time.Second, 20*time.Millisecond)
	}
	raceCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	built := make(chan error, 1)
	go func() { built <- a.Store.BuildSnapshotBatch(raceCtx, *claim) }()
	waitBlocked(rowBackend)
	identityLock := a.Admin.WithContext(ctx).Begin()
	require.NoError(t, identityLock.Error)
	t.Cleanup(func() { identityLock.Rollback() })
	require.NoError(t, identityLock.Exec("SELECT pg_advisory_xact_lock(28130001)").Error)
	var identityBackend int
	require.NoError(t, identityLock.Raw("SELECT pg_backend_pid()").Row().Scan(&identityBackend))
	type cancelResult struct {
		job *transfer.Job
		err error
	}
	cancelled := make(chan cancelResult, 1)
	go func() {
		result, err := a.Service.Cancel(raceCtx, a.Actor, job.ID)
		cancelled <- cancelResult{result, err}
	}()
	waitBlocked(identityBackend)
	require.NoError(t, rowLock.Rollback().Error)
	select {
	case err := <-built:
		require.NoError(t, err)
	case <-raceCtx.Done():
		t.Fatal("final snapshot batch did not finish")
	}
	source, err := a.Store.GetJob(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, transfer.Downloading, source.Phase)
	require.NotNil(t, source.Manifest)
	require.NoError(t, a.Store.FinishAttempt(ctx, *claim, nil, "", false))
	destinationClaim, err := b.Store.Claim(ctx, "observe-final-snapshot", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, destinationClaim)
	require.NoError(t, b.Store.SavePeerState(ctx, *destinationClaim, *source))
	require.NoError(t, b.Store.FinishAttempt(ctx, *destinationClaim, nil, "", false))
	destination, err := b.Store.GetJob(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, source.Manifest.SnapshotID, destination.Manifest.SnapshotID)
	require.NoError(t, identityLock.Rollback().Error)
	var aborted *transfer.Job
	select {
	case result := <-cancelled:
		require.NoError(t, result.err)
		aborted = result.job
	case <-raceCtx.Done():
		t.Fatal("cancellation did not regenerate its stale abort proof")
	}
	require.Equal(t, transfer.Aborted, aborted.Phase)
	var receipt transfer.ReadyReceipt
	require.NoError(t, transfer.Verify(job.Review.Source, aborted.Decision, &receipt))
	require.NoError(t, transfer.ValidateAbortReceipt(*destination, receipt))
	require.NoError(t, b.Store.RecoverPrivacyAbort(ctx, *destination, aborted.Decision))
	require.NoError(t, b.Store.RecoverPrivacyAbort(ctx, *destination, aborted.Decision))
	replayed, err := a.Service.Cancel(ctx, a.Actor, job.ID)
	require.NoError(t, err)
	require.Equal(t, aborted.Decision, replayed.Decision)
}

func TestTeamTransferSSOLoginMetadataKeepsPreparedFence(t *testing.T) {
	for _, accessChanged := range []bool{false, true} {
		t.Run(strconv.FormatBool(accessChanged), func(t *testing.T) {
			ctx := t.Context()
			a, b := newTransferDatabase(t), newTransferDatabase(t)
			team, key := a.team(t, "incoming-sso-login")
			existingTeam, _ := b.team(t, "existing-sso-login")
			a.sso(t, team, "shared-login-subject")
			_, identity, mapping := b.sso(t, existingTeam, "shared-login-subject")
			evidence := a.remember(t, key, domain.MemorySpacePrivate, "Publish only after substantive access checks remain valid.")
			job := confirmTransfer(t, a, b, team)
			stageTransferManually(t, a, b, job)
			stop := startTransferWorker(t, b.Service)
			waitTransferPhase(t, b, job.ID, transfer.AwaitingHandoff)
			waitTransferPhase(t, a, job.ID, transfer.AwaitingHandoff)
			stop()
			repository := accesspg.NewSSORepository(b.App, b.RLS)
			invalidated := func() bool {
				var invalid bool
				require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
					return tx.Raw("SELECT invalidated FROM team_transfer_fences WHERE job_id=?", job.ID).Row().Scan(&invalid)
				}))
				return invalid
			}
			login := func(name string) {
				now := time.Now().UTC()
				identity.LastLoginAt, identity.LastEntitlementCheckAt = &now, &now
				identity.DisplayName = name
				require.NoError(t, repository.UpsertIdentity(ctx, identity))
				require.False(t, invalidated())
				_, err := repository.UpsertTeamMembershipForMapping(ctx, *identity, *mapping, name)
				require.NoError(t, err)
			}
			login("Updated login profile")
			require.False(t, invalidated())
			_, err := a.Service.Release(ctx, a.Actor, job.ID, job.Review.Version)
			require.NoError(t, err)
			if accessChanged {
				mapping.Scopes = []string{"read"}
			}
			login("Refreshed login profile")
			require.Equal(t, accessChanged, invalidated())
			startTransferWorker(t, b.Service)
			if accessChanged {
				blocked := waitTransferPhase(t, b, job.ID, transfer.Attention)
				require.False(t, blocked.Activated)
				require.NotEmpty(t, blocked.Decision)
				return
			}
			completed := waitTransferPhase(t, b, job.ID, transfer.Completed)
			require.True(t, completed.Activated)
			waitTransferPhase(t, a, job.ID, transfer.Completed)
			assertTransferPublishedOnce(t, b, job.ID, team, evidence)
		})
	}
}

func TestTeamTransferPeerHTTPStorageFailureIsRetryable(t *testing.T) {
	ctx := t.Context()
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	team, _ := a.team(t, "peer-http-storage-failure")
	_, pairing := pairedTransfer(t, a, b, team)
	source, err := a.Store.Identity(ctx)
	require.NoError(t, err)
	destination, err := b.Store.Identity(ctx)
	require.NoError(t, err)
	payload, err := json.Marshal(map[string]string{"challenge": pairing.Request.Challenge})
	require.NoError(t, err)
	now := time.Now().UTC()
	message := transfer.Message{Protocol: transfer.Protocol, Method: "POST", Route: transfer.Route, From: destination.Public.ID, To: source.Public.ID,
		PairingID: pairing.Request.ID, OperationID: uuid.New(), Nonce: uuid.New(), Purpose: "hello", Payload: payload,
		PayloadDigest: transfer.Digest(payload), IssuedAt: now, ExpiresAt: now.Add(time.Minute)}
	envelope, err := transfer.Sign(destination, message)
	require.NoError(t, err)
	body, err := json.Marshal(transfer.WireRequest{PairingID: pairing.Request.ID, Envelope: envelope})
	require.NoError(t, err)
	server := echo.New()
	server.HTTPErrorHandler = httperr.ErrorHandler
	httptransport.RegisterTeamTransferRoutes(server, a.Service, accessservice.NewRateLimitService(inmem.NewInMemoryRateLimitStore()), nil, nil)
	locked := a.Admin.WithContext(ctx).Begin()
	require.NoError(t, locked.Error)
	t.Cleanup(func() { locked.Rollback() })
	require.NoError(t, locked.Exec("SELECT pg_advisory_xact_lock(28130001)").Error)
	blockedCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	request := httptest.NewRequestWithContext(blockedCtx, nethttp.MethodPost, transfer.Route, strings.NewReader(string(body)))
	request.Header.Set("Content-Type", "application/json")
	result := httptest.NewRecorder()
	server.ServeHTTP(result, request)
	require.Equal(t, nethttp.StatusServiceUnavailable, result.Code)
	require.Contains(t, result.Body.String(), `"retryable":true`)
	require.NotContains(t, result.Body.String(), "deadline")
	require.NotContains(t, result.Body.String(), envelope)
	require.NoError(t, locked.Rollback().Error)
	request = httptest.NewRequestWithContext(ctx, nethttp.MethodPost, transfer.Route, strings.NewReader(string(body)))
	request.Header.Set("Content-Type", "application/json")
	result = httptest.NewRecorder()
	server.ServeHTTP(result, request)
	require.Equal(t, nethttp.StatusOK, result.Code)
}

func TestTeamTransferPostReleaseFirstRebuildReview(t *testing.T) {
	ctx := t.Context()
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	team, key := a.team(t, "post-release-first-rebuild")
	evidence := a.remember(t, key, domain.MemorySpacePrivate, "Recover this private Evidence after destination deployment drift.")
	job := confirmTransfer(t, a, b, team)
	staged := stageTransferManually(t, a, b, job)
	require.Nil(t, staged.RebuildReview)
	stop := startTransferWorker(t, b.Service)
	prepared := waitTransferPhase(t, b, job.ID, transfer.AwaitingHandoff)
	waitTransferPhase(t, a, job.ID, transfer.AwaitingHandoff)
	stop()
	b.Provider.endpoint = "https://replacement.transfer.test"
	b.Provider.axis = 2
	released, err := a.Service.Release(ctx, a.Actor, job.ID, job.Review.Version)
	require.NoError(t, err)
	stop = startTransferWorker(t, b.Service)
	blocked := waitTransferPhase(t, b, job.ID, transfer.Attention)
	stop()
	require.Equal(t, "review_changed", blocked.LastReason)
	require.Nil(t, blocked.RebuildReview)
	require.False(t, blocked.Activated)
	require.Equal(t, released.Decision, blocked.Decision)
	refreshed, err := b.Service.RefreshRebuildReview(ctx, b.Actor, job.ID)
	require.NoError(t, err)
	require.Equal(t, transfer.AwaitingRebuild, refreshed.Phase)
	require.NotNil(t, refreshed.RebuildReview)
	require.True(t, refreshed.RebuildReview.ContractChanged)
	require.EqualValues(t, 1, refreshed.RebuildReview.PrivateDocuments)
	require.Zero(t, b.Provider.calls.Load())
	_, err = b.Service.Rebuild(ctx, b.Actor, job.ID, refreshed.RebuildReview.Version)
	require.NoError(t, err)
	peer := &transferFixturePeer{source: a.Service}
	b.Service = transfer.NewService(b.Store, peer, b.Authority, transfer.NewSearchRebuilder(b.Store, semanticwrite.NewProviderExecutor(b.Provider), b.Config, nil), nil)
	startTransferWorker(t, b.Service)
	completed := waitTransferPhase(t, b, job.ID, transfer.Completed)
	require.True(t, completed.Activated)
	require.Positive(t, b.Provider.calls.Load())
	require.Equal(t, released.Decision, completed.Decision)
	require.Equal(t, prepared.PreparedReceipt, completed.PreparedReceipt)
	waitTransferPhase(t, a, job.ID, transfer.Completed)
	assertTransferPublishedOnce(t, b, job.ID, team, evidence)
	configuration, err := b.Config(ctx)
	require.NoError(t, err)
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		var vector string
		if err := tx.Raw(`SELECT embedding::text FROM search_documents WHERE team_id=? AND source_kind='evidence'
			AND source_id=?::uuid AND embedding_contract_id=?`, team, evidence, configuration.ActiveContract.EmbeddingContractID).Row().Scan(&vector); err != nil {
			return err
		}
		require.Equal(t, "[0,0,1]", vector)
		return nil
	}))
}

func TestTeamTransferReleasedStorageContentionRecovery(t *testing.T) {
	ctx := t.Context()
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	team, key := a.team(t, "released-storage-contention")
	evidence := a.remember(t, key, domain.MemorySpacePrivate, "Recover publication after temporary PostgreSQL contention.")
	job := confirmTransfer(t, a, b, team)
	stageTransferManually(t, a, b, job)
	stop := startTransferWorker(t, b.Service)
	waitTransferPhase(t, a, job.ID, transfer.AwaitingHandoff)
	stop()

	locked := b.Admin.WithContext(ctx).Begin()
	require.NoError(t, locked.Error)
	t.Cleanup(func() { locked.Rollback() })
	var revision string
	require.NoError(t, locked.Raw("SELECT value FROM app_config WHERE key=? FOR UPDATE", domain.AppConfigUpdateTimeKey).Row().Scan(&revision))
	released, err := a.Service.Release(ctx, a.Actor, job.ID, job.Review.Version)
	require.NoError(t, err)
	stop = startTransferWorker(t, b.Service)
	var waiting *transfer.Job
	require.Eventually(t, func() bool {
		waiting, err = b.Store.GetJob(ctx, job.ID)
		return err == nil && waiting.LastReason == "storage_unavailable" && waiting.Attempts == 1
	}, 30*time.Second, 20*time.Millisecond)
	stop()
	require.Equal(t, transfer.Released, waiting.Phase)
	require.False(t, waiting.Activated)
	require.Equal(t, released.Decision, waiting.Decision)
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		current, err := jobTx(tx, job.ID, true)
		if err != nil {
			return err
		}
		current.Attempts = transfer.MaxRetries - 1
		if err := saveJobTx(tx, *current); err != nil {
			return err
		}
		return tx.Exec("UPDATE team_transfer_jobs SET next_attempt_at=NULL WHERE id=?", job.ID).Error
	}))
	stop = startTransferWorker(t, b.Service)
	interrupted := waitTransferPhase(t, b, job.ID, transfer.Interrupted)
	stop()
	require.Equal(t, transfer.Released, interrupted.ResumePhase)
	require.Equal(t, transfer.MaxRetries, interrupted.Attempts)
	require.Equal(t, "storage_unavailable", interrupted.LastReason)
	require.Equal(t, released.Decision, interrupted.Decision)
	_, err = a.Service.Cancel(ctx, a.Actor, job.ID)
	require.ErrorIs(t, err, transfer.ErrConflict)
	imported, err := accesspg.NewCredentialRepository(b.App, b.RLS, nil).GetByIDForTeam(ctx, team, key.ID)
	require.NoError(t, err)
	require.Nil(t, imported)
	require.NoError(t, locked.Rollback().Error)
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE team_transfer_jobs SET expires_at=clock_timestamp()-interval '1 microsecond' WHERE id=?", job.ID).Error
	}))
	resumed, err := b.Service.Resume(ctx, b.Actor, job.ID)
	require.NoError(t, err)
	require.Equal(t, transfer.Released, resumed.Phase)
	require.Equal(t, released.Decision, resumed.Decision)
	startTransferWorker(t, b.Service)
	completed := waitTransferPhase(t, b, job.ID, transfer.Completed)
	require.True(t, completed.Activated)
	require.Equal(t, released.Decision, completed.Decision)
	waitTransferPhase(t, a, job.ID, transfer.Completed)
	assertTransferPublishedOnce(t, b, job.ID, team, evidence)
}

type pacedTransferPeer struct {
	source           *transfer.Service
	mu               sync.Mutex
	limit, remaining int
	reset            time.Time
	rejections       atomic.Int64
}

func (p *pacedTransferPeer) Exchange(ctx context.Context, _ string, wire transfer.WireRequest) (*transfer.WireReply, time.Duration, error) {
	p.mu.Lock()
	if !p.reset.After(time.Now()) {
		p.reset = time.Now().Add(1500 * time.Millisecond)
		p.remaining = p.limit
	}
	if p.remaining == 0 {
		p.rejections.Add(1)
		delay := time.Until(p.reset)
		p.mu.Unlock()
		return nil, delay, &transfer.PeerFailure{Status: 429, Reason: "peer_http_rejection", Transient: true, RetryAfter: delay}
	}
	p.remaining--
	delay := time.Duration(0)
	if p.remaining == 0 {
		delay = time.Until(p.reset)
	}
	p.mu.Unlock()
	reply, err := p.source.HandlePeer(ctx, wire)
	return reply, delay, err
}

func TestTeamTransferRatePacingSurvivesRestart(t *testing.T) {
	for _, limit := range []int{1, 2} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			ctx := t.Context()
			a, b := newTransferDatabase(t), newTransferDatabase(t)
			team, key := a.team(t, "paced-transfer")
			evidence := a.remember(t, key, domain.MemorySpacePrivate, "Preserve verified progress while waiting for peer quota.")
			job := confirmTransfer(t, a, b, team)
			peer := &pacedTransferPeer{source: a.Service, limit: limit}
			b.Service = transfer.NewService(b.Store, peer, b.Authority, nil, nil)
			startTransferWorker(t, a.Service)
			stop := startTransferWorker(t, b.Service)
			waitTransferPhase(t, a, job.ID, transfer.AwaitingSource)
			_, err := a.Service.Pause(ctx, a.Actor, job.ID, job.Review.Version)
			require.NoError(t, err)
			if limit == 1 {
				var checkpoint *transfer.Job
				require.Eventually(t, func() bool {
					checkpoint, err = b.Store.GetJob(ctx, job.ID)
					return err == nil && checkpoint.Phase == transfer.Downloading && checkpoint.PeerStepCompleted && checkpoint.VerifiedParts == 0
				}, 30*time.Second, 20*time.Millisecond)
				stop()
				require.NotNil(t, checkpoint.NextAttemptAt)
				require.Zero(t, checkpoint.Attempts)
				require.Empty(t, checkpoint.LastReason)
				b.Service = transfer.NewService(b.Store, peer, b.Authority, nil, nil)
				startTransferWorker(t, b.Service)
			}
			waitTransferPhase(t, a, job.ID, transfer.AwaitingHandoff)
			_, err = a.Service.Release(ctx, a.Actor, job.ID, job.Review.Version)
			require.NoError(t, err)
			completed := waitTransferPhase(t, b, job.ID, transfer.Completed)
			require.True(t, completed.Activated)
			require.Equal(t, len(completed.Manifest.Parts), completed.VerifiedParts)
			waitTransferPhase(t, a, job.ID, transfer.Completed)
			assertTransferPublishedOnce(t, b, job.ID, team, evidence)
		})
	}
}

func TestTeamTransferPrivacyDiscoverySharesPeerBudget(t *testing.T) {
	ctx := t.Context()
	a, b := newPrivacyHost(t), newPrivacyHost(t)
	firstTeam, firstKey := a.team(t, "privacy-budget-first")
	firstEvidence := a.remember(t, firstKey, domain.MemorySpacePrivate, "Retain first owner's content until explicit erasure approval.")
	firstJob := publishPrivacyMove(t, a, b, firstTeam)
	secondTeam, secondKey := a.team(t, "privacy-budget-second")
	secondEvidence := a.remember(t, secondKey, domain.MemorySpacePrivate, "Discover another team's source-side privacy request without erasing it.")
	secondJob := publishPrivacyMove(t, a, b, secondTeam)
	firstID, _ := b.request(t, firstJob, firstKey.MemorySpaceID)
	runPrivacyWorker(t, a.Service)
	var secondID uuid.UUID
	require.Eventually(t, func() bool {
		operations, err := a.Service.ListPrivacy(ctx, a.Actor, secondJob, 100, 0)
		require.NoError(t, err)
		for _, operation := range operations {
			if operation.Kind == privacycontract.TransferStagingDisposal {
				secondID = operation.ID
				return true
			}
		}
		return false
	}, time.Minute, 100*time.Millisecond)
	due := func() {
		require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
			return tx.Exec(`UPDATE team_transfer_privacy_peer_polls SET next_attempt_at=LEAST(next_attempt_at,clock_timestamp()-interval '1 second')
                WHERE job_id IN (?,?)`, firstJob, secondJob).Error
		}))
	}
	polls, err := b.Store.PrivacyJobs(ctx, 10, time.Minute)
	require.NoError(t, err)
	require.Empty(t, polls)
	claim, err := b.Store.ClaimPrivacy(ctx, "privacy-budget-owner", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.Equal(t, firstID, claim.Scope.ID)
	polls, err = b.Store.PrivacyJobs(ctx, 10, time.Minute)
	require.NoError(t, err)
	require.Empty(t, polls)
	retryAt := time.Now().Add(time.Minute)
	require.NoError(t, b.Store.FinishPrivacyAttempt(ctx, *claim, time.Now().Add(5*time.Second), retryAt, ""))
	polls, err = b.Store.PrivacyJobs(ctx, 10, time.Minute)
	require.NoError(t, err)
	require.Empty(t, polls)
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE team_transfer_privacy_operations SET lease_until=clock_timestamp()-interval '1 microsecond' WHERE id=?", firstID).Error
	}))
	polls, err = b.Store.PrivacyJobs(ctx, 10, time.Minute)
	require.NoError(t, err)
	require.Len(t, polls, 1)
	old := polls[0]
	require.NoError(t, b.RLS.WithSystemTx(ctx, b.App, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE team_transfer_privacy_peer_polls SET lease_until=clock_timestamp()-interval '1 microsecond' WHERE job_id=?", old.Job.ID).Error
	}))
	polls, err = b.Store.PrivacyJobs(ctx, 10, time.Minute)
	require.NoError(t, err)
	require.Len(t, polls, 1)
	require.Equal(t, old.Job.ID, polls[0].Job.ID)
	require.Greater(t, polls[0].Generation, old.Generation)
	require.ErrorIs(t, b.Store.FinishPrivacyDiscovery(ctx, old, time.Now(), time.Time{}), transfer.ErrLeaseLost)
	require.NoError(t, b.Store.FinishPrivacyDiscovery(ctx, polls[0], time.Now().Add(30*time.Second), time.Time{}))
	peer := &pacedTransferPeer{source: a.Service, limit: 1}
	logPath := filepath.Join(t.TempDir(), "privacy-budget.log")
	logFile, err := os.Create(logPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, logFile.Close()) })
	logger := observability.NewConsoleWithProtector(slog.LevelInfo, observability.NewCredentialProtector("control-transfer-fixture"), logFile)
	start := func() func() {
		service := transfer.NewService(b.Store, peer, b.Authority, nil, logger)
		return runPrivacyWorker(t, service)
	}
	stopFirst, stopSecond := start(), start()
	require.Eventually(t, func() bool {
		due()
		first := b.privacyRecord(t, firstJob, firstID)
		second := b.privacyRecord(t, secondJob, secondID)
		return first.PeerInventory != nil && second.Scope.ID == secondID
	}, time.Minute, 100*time.Millisecond)
	stopFirst()
	stopSecond()
	stopRestarted := start()
	require.Eventually(t, func() bool {
		due()
		left, right := a.privacyRecord(t, firstJob, firstID), b.privacyRecord(t, firstJob, firstID)
		return left.PeerPageDone && right.PeerPageDone
	}, 2*time.Minute, 100*time.Millisecond)
	stopRestarted()
	first := b.privacyRecord(t, firstJob, firstID)
	second := b.privacyRecord(t, secondJob, secondID)
	require.False(t, first.LocalApproved || first.PeerApproved || second.LocalApproved || second.PeerApproved)
	require.LessOrEqual(t, peer.rejections.Load(), int64(1))
	captured, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.Contains(t, string(captured), "transfer_privacy_peer_wait_scheduled")
	require.Contains(t, string(captured), "queue_due_at")
	require.Contains(t, string(captured), "peer_available_at")
	require.NotContains(t, string(captured), "control-transfer-fixture")
	a.evidence(t, firstTeam, firstEvidence, true)
	b.evidence(t, firstTeam, firstEvidence, true)
	a.evidence(t, secondTeam, secondEvidence, true)
	b.evidence(t, secondTeam, secondEvidence, true)
}

// The worker still uses the real repository. The barrier delays only its first
// release so the test can lock the job after its snapshot batch has committed.
type checkpointBarrier struct {
	transfer.Repository
	ready    chan transfer.Job
	resume   chan struct{}
	finished chan error
}

func (b *checkpointBarrier) FinishAttempt(ctx context.Context, claim transfer.Job, next *time.Time, reason string, retry bool) error {
	select {
	case b.ready <- claim:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-b.resume:
	case <-ctx.Done():
		return ctx.Err()
	}
	err := b.Repository.FinishAttempt(ctx, claim, next, reason, retry)
	b.finished <- err
	return err
}

func TestTeamTransferSnapshotCheckpointRelease(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	a, b := newTransferDatabase(t), newTransferDatabase(t)
	team, key := a.team(t, "checkpoint-race")
	for i := range 24 {
		a.remember(t, key, domain.MemorySpacePrivate, fmt.Sprintf("Checkpoint row %d %s", i, strings.Repeat("snapshot prefix ", 800)))
	}
	job := confirmTransfer(t, a, b, team)
	pairing, err := a.Store.GetPairing(ctx, job.PairingID)
	require.NoError(t, err)
	confirm := func() error {
		got, err := a.Store.ReceiveConfirmation(ctx, *pairing, transfer.PeerJob(*job))
		if err == nil && (got == nil || got.ID != job.ID) {
			return errors.New("confirmation changed job identity")
		}
		return err
	}
	require.NoError(t, confirm())
	_, err = a.Service.Pause(ctx, a.Actor, job.ID, job.Review.Version)
	require.NoError(t, err)
	claim, err := a.Store.Claim(ctx, "checkpoint", time.Minute)
	require.NoError(t, err)
	require.NotNil(t, claim)
	var prefix []transfer.PartDescriptor
	var snapshot uuid.UUID
	for range 500 {
		require.NoError(t, a.Store.BuildSnapshotBatch(ctx, *claim))
		require.NoError(t, a.Admin.Raw("SELECT ordinal,bytes,digest FROM team_transfer_parts WHERE job_id=? ORDER BY ordinal", job.ID).Scan(&prefix).Error)
		if len(prefix) > 0 {
			break
		}
	}
	require.NotEmpty(t, prefix)
	require.NoError(t, a.Admin.Raw("SELECT snapshot_id FROM team_transfer_snapshot_cursors WHERE job_id=? AND NOT complete", job.ID).Row().Scan(&snapshot))

	begin := func() (*gorm.DB, int) {
		t.Helper()
		tx := a.Admin.WithContext(ctx).Begin()
		require.NoError(t, tx.Error)
		t.Cleanup(func() { tx.Rollback() })
		var pid int
		require.NoError(t, tx.Raw("SELECT pg_backend_pid()").Row().Scan(&pid))
		return tx, pid
	}
	blockRow := func() (*gorm.DB, int) {
		tx, pid := begin()
		var id uuid.UUID
		require.NoError(t, tx.Raw("SELECT id FROM team_transfer_jobs WHERE id=? FOR UPDATE", job.ID).Row().Scan(&id))
		return tx, pid
	}
	waiter := func(blocker int, event string) int {
		t.Helper()
		var pid int
		require.Eventually(t, func() bool {
			return a.Admin.Raw(`SELECT pid FROM pg_stat_activity WHERE datname=current_database()
				AND ?=ANY(pg_blocking_pids(pid)) AND (?::text='' OR wait_event=?)`, blocker, event, event).Row().Scan(&pid) == nil
		}, 3*time.Second, 10*time.Millisecond, "no %s waiter for backend %d", event, blocker)
		return pid
	}
	for _, oldOrder := range []bool{true, false} {
		barrier, pid := blockRow()
		released, confirmed := make(chan error, 1), make(chan error, 1)
		go func() { released <- a.Store.FinishAttempt(ctx, *claim, nil, "", false) }()
		worker := waiter(pid, "")
		if oldOrder {
			// Recreate the former prefix of ReceiveConfirmation with the real locking helpers.
			old, peer := begin()
			_, err := pairingTx(old, job.PairingID, true)
			require.NoError(t, err)
			go func() {
				_, err := jobTx(old, job.ID, true)
				old.Rollback()
				confirmed <- storageError(err)
			}()
			require.Equal(t, peer, waiter(worker, "advisory"))
			require.NoError(t, barrier.Rollback().Error)
			require.Equal(t, worker, waiter(peer, "transactionid"))
			t.Logf("confirmation pid %d waits for job advisory lock on release pid %d, which waits for pairing key share", peer, worker)
			releaseErr, confirmErr := <-released, <-confirmed
			require.NotEqual(t, releaseErr == nil, confirmErr == nil)
			require.ErrorContains(t, errors.Join(releaseErr, confirmErr), "40P01")
			if releaseErr == nil {
				claim, err = a.Store.Claim(ctx, "checkpoint-retry", time.Minute)
				require.NoError(t, err)
				require.NotNil(t, claim)
			}
			continue
		}
		go func() { confirmed <- confirm() }()
		waiter(worker, "advisory")
		var id uuid.UUID
		require.NoError(t, a.Admin.Raw("SELECT id FROM team_transfer_pairings WHERE id=? FOR KEY SHARE NOWAIT", job.PairingID).Row().Scan(&id))
		require.NoError(t, barrier.Rollback().Error)
		require.NoError(t, <-released)
		require.NoError(t, <-confirmed)
	}

	var logs bytes.Buffer
	logger := observability.NewConsoleWithProtector(slog.LevelDebug, observability.NewCredentialProtector(), &logs)
	blocked := &checkpointBarrier{a.Store, make(chan transfer.Job), make(chan struct{}), make(chan error, 1)}
	stop := startTransferWorker(t, transfer.NewService(blocked, nil, a.Authority, nil, logger))
	var stale transfer.Job
	select {
	case stale = <-blocked.ready:
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not reach checkpoint release")
	}
	row, _ := blockRow()
	close(blocked.resume)
	require.ErrorContains(t, <-blocked.finished, "55P03")
	require.NoError(t, row.Rollback().Error)
	stop()
	require.Contains(t, logs.String(), "checkpoint_release_failed")
	require.Contains(t, logs.String(), "55P03")
	require.Contains(t, logs.String(), "reread_checkpoint")
	early, err := a.Store.Claim(ctx, "too-early", time.Minute)
	require.NoError(t, err)
	require.Nil(t, early)
	require.NoError(t, a.RLS.WithSystemTx(ctx, a.App, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE team_transfer_jobs SET lease_until=clock_timestamp()-interval '1 second' WHERE id=?", job.ID).Error
	}))
	resumed := &checkpointBarrier{a.Store, make(chan transfer.Job), make(chan struct{}), make(chan error, 1)}
	stop = startTransferWorker(t, transfer.NewService(resumed, nil, a.Authority, nil, logger))
	select {
	case fresh := <-resumed.ready:
		require.Greater(t, fresh.LeaseGeneration, stale.LeaseGeneration)
		require.Greater(t, fresh.ProgressVersion, stale.ProgressVersion)
		require.ErrorIs(t, a.Store.BuildSnapshotBatch(ctx, stale), transfer.ErrLeaseLost)
		require.ErrorIs(t, a.Store.FinishAttempt(ctx, stale, nil, "", false), transfer.ErrLeaseLost)
		close(resumed.resume)
		require.NoError(t, <-resumed.finished)
	case <-time.After(10 * time.Second):
		t.Fatal("worker failed to reclaim snapshot")
	}
	stop()
	require.Contains(t, logs.String(), "checkpoint_released")
	require.Contains(t, logs.String(), fmt.Sprintf(`"claimed_progress_version":%d`, stale.ProgressVersion+1))
	require.Contains(t, logs.String(), fmt.Sprintf(`"lease_generation":%d`, stale.LeaseGeneration+1))
	require.NotContains(t, logs.String(), "snapshot prefix")
	var last *transfer.Job
	require.Eventually(t, func() bool {
		var claimErr error
		last, claimErr = a.Store.Claim(ctx, "finish-snapshot", time.Minute)
		return claimErr == nil && last != nil
	}, 5*time.Second, 50*time.Millisecond)
	for range 500 {
		require.NoError(t, a.Store.BuildSnapshotBatch(ctx, *last))
		current, err := a.Store.GetJob(ctx, job.ID)
		require.NoError(t, err)
		if current.Manifest != nil {
			require.Equal(t, transfer.Downloading, current.Phase)
			require.Equal(t, snapshot, current.Manifest.SnapshotID)
			require.NoError(t, transfer.ValidateManifest(*current.Manifest, current.Review))
			require.GreaterOrEqual(t, len(current.Manifest.Parts), len(prefix))
			require.Equal(t, prefix, current.Manifest.Parts[:len(prefix)])
			return
		}
	}
	t.Fatal("snapshot never completed")
}
