//go:build integration

package postgres

import (
	"context"
	"encoding/json"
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
