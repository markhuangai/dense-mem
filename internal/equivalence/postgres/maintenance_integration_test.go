//go:build integration

package postgres

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/markhuangai/dense-mem/internal/domain"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

type admissionCommitGate struct {
	net.Conn
	commit      []byte
	intercepted *atomic.Bool
	commitSent  chan struct{}
	interrupted chan struct{}
	release     <-chan struct{}
	waiting     atomic.Bool
}

func (c *admissionCommitGate) Write(p []byte) (int, error) {
	if !bytes.Equal(p, c.commit) || !c.intercepted.CompareAndSwap(false, true) {
		return c.Conn.Write(p)
	}
	c.waiting.Store(true)
	n, err := c.Conn.Write(p)
	if err == nil {
		close(c.commitSent)
		<-c.release
	}
	return n, err
}

func (c *admissionCommitGate) Read(p []byte) (int, error) {
	if c.waiting.Load() {
		<-c.release
	}
	return c.Conn.Read(p)
}

func (c *admissionCommitGate) SetDeadline(deadline time.Time) error {
	err := c.Conn.SetDeadline(deadline)
	if err == nil && !deadline.IsZero() && c.waiting.Load() {
		select {
		case c.interrupted <- struct{}{}:
		default:
		}
	}
	return err
}

func interruptAdmissionCommit(t *testing.T, f *equivalenceFixture, admit func(*Store, context.Context) error, observe func(*assert.CollectT)) {
	t.Helper()
	driverConfig, err := pgx.ParseConfig(f.app.Dialector.(*gormpostgres.Dialector).Config.DSN)
	require.NoError(t, err)
	commit, err := (&pgproto3.Query{String: "commit"}).Encode(nil)
	require.NoError(t, err)
	commitSent, interrupted, release := make(chan struct{}), make(chan struct{}, 1), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var intercepted atomic.Bool
	dial := driverConfig.DialFunc
	driverConfig.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return &admissionCommitGate{Conn: conn, commit: commit, intercepted: &intercepted, commitSent: commitSent, interrupted: interrupted, release: release}, nil
	}
	pool := stdlib.OpenDB(*driverConfig)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	db, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: pool}), &gorm.Config{})
	require.NoError(t, err)
	store := NewStore(db, f.rls)
	dispatchCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- admit(store, dispatchCtx)
	}()
	select {
	case <-commitSent:
	case <-time.After(5 * time.Second):
		t.Fatal("PostgreSQL did not receive the admission commit")
	}
	// Observe the commit from another connection before withholding its acknowledgement.
	require.EventuallyWithT(t, observe, 5*time.Second, 10*time.Millisecond)
	cancel()
	select {
	case <-interrupted:
	case <-time.After(5 * time.Second):
		t.Fatal("the database connection did not observe cancellation")
	}
	unblock()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(20 * time.Second):
		t.Fatal("attempt admission did not finish after cancellation")
	}

}

func TestEquivalenceMaintenanceAttemptCommitCancellation(t *testing.T) {
	t.Run("first exchange with participants", func(t *testing.T) {
		f := newOrganizationFixture(t)
		source := f.organizationEvidence(t, 0, "First equivalence was never sent.", nil)
		window := maintenanceWindow(t, f, maintenanceSettings(t, f))
		_, claim := maintenanceClaim(t, f, window)
		claim.Participants = []string{source.ID}
		id := uuid.NewString()
		count := func() (int, error) {
			var n int
			err := f.admin.Raw("SELECT count(*) FROM equivalence_maintenance_attempts WHERE batch_id=?::uuid AND NOT canceled_before_dispatch", claim.ID).Row().Scan(&n)
			return n, err
		}
		interruptAdmissionCommit(t, f, func(store *Store, ctx context.Context) error {
			return store.AdmitMaintenanceAttempt(ctx, *claim, id, 1, 50, 20, time.Now())
		}, func(c *assert.CollectT) { n, err := count(); assert.NoError(c, err); assert.Equal(c, 1, n) })
		n, err := count()
		require.NoError(t, err)
		require.Zero(t, n)
		var retained bool
		require.NoError(t, f.admin.Raw("SELECT canceled_before_dispatch AND reconciled_at IS NOT NULL FROM equivalence_maintenance_attempts WHERE batch_id=?::uuid AND assessment_id=?::uuid", claim.ID, id).Row().Scan(&retained))
		require.True(t, retained)
		require.NoError(t, f.store.CompleteMaintenanceBatch(t.Context(), *claim, contract.OrganizationResult{}, "request_cancelled", time.Now()))
		var state string
		require.NoError(t, f.admin.Raw(`SELECT equivalence_status FROM equivalence_maintenance_sources WHERE team_id=?::uuid AND source_id=?`, f.team, source.ID).Row().Scan(&state))
		require.Equal(t, "pending", state)
	})

	f := newOrganizationFixture(t)
	f.organizationEvidence(t, 0, "PostgreSQL confirms the attempt.", nil)
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	_, claim := maintenanceClaim(t, f, window)
	assessmentID := uuid.NewString()
	ctx := t.Context()
	require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, *claim, assessmentID, 1, 50, 20, time.Now()))

	interruptAdmissionCommit(t, f, func(store *Store, ctx context.Context) error {
		return store.AdmitMaintenanceAttempt(ctx, *claim, assessmentID, 2, 50, 20, time.Now())
	}, func(c *assert.CollectT) {
		var count int
		assert.NoError(c, f.admin.Raw(`SELECT count(*) FROM equivalence_maintenance_attempts WHERE batch_id=?::uuid AND assessment_id=?::uuid AND attempt=2 AND reconciled_at IS NULL`, claim.ID, assessmentID).Row().Scan(&count))
		assert.Equal(c, 1, count)
	})
	type attemptState struct {
		Attempt       int
		Reconciled    bool
		ReportedUsage bool
	}
	var attempts []attemptState
	require.NoError(t, f.admin.Raw(`SELECT attempt, reconciled_at IS NOT NULL AS reconciled,
		reported_input IS NOT NULL OR reported_output IS NOT NULL OR reported_total IS NOT NULL AS reported_usage
		FROM equivalence_maintenance_attempts WHERE batch_id=?::uuid AND assessment_id=?::uuid ORDER BY attempt`, claim.ID, assessmentID).Scan(&attempts).Error)
	require.Equal(t, []attemptState{{Attempt: 1}, {Attempt: 2, Reconciled: true}}, attempts)
}

func TestEquivalenceMaintenanceGlobalAccounting(t *testing.T) {
	f := newOrganizationFixture(t)
	f.organizationEvidence(t, 0, "Atlas stores PostgreSQL data.", nil)
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	turn, claim := maintenanceClaim(t, f, window)
	ctx := context.Background()
	assessment := uuid.NewString()
	second := NewStore(f.app, f.rls)
	errs := make(chan error, 2)
	var workers sync.WaitGroup
	for _, store := range []*Store{f.store, second} {
		workers.Add(1)
		go func() {
			defer workers.Done()
			errs <- store.AdmitMaintenanceAttempt(ctx, *claim, assessment, 1, 100, 200, time.Now())
		}()
	}
	workers.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	status, err := second.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 1, status.Usage.Attempts)
	require.EqualValues(t, 1, status.Usage.UnreconciledAttempts)
	require.False(t, status.CoverageComplete)
	require.ErrorIs(t, f.store.AdmitMaintenanceAttempt(ctx, *claim, assessment, 1, 101, 200, time.Now()), contract.ErrConflict)
	usage := contract.AssessmentAttempt{Number: 1, ReportedInputTokens: 80, ReportedOutputTokens: 40, ReportedTotalTokens: 120}
	require.NoError(t, second.ReconcileMaintenanceAttempt(ctx, *claim, assessment, usage))
	require.NoError(t, f.store.ReconcileMaintenanceAttempt(ctx, *claim, assessment, usage))
	usage.ReportedInputTokens++
	require.ErrorIs(t, f.store.ReconcileMaintenanceAttempt(ctx, *claim, assessment, usage), contract.ErrConflict)
	require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, *claim, assessment, 2, 110, 200, time.Now()))
	require.NoError(t, second.ReconcileMaintenanceAttempt(ctx, *claim, assessment, contract.AssessmentAttempt{Number: 2, ReportedInputTokens: 90}))
	require.NoError(t, second.AdmitMaintenanceAttempt(ctx, *claim, assessment, 3, 100, 100, time.Now()))
	require.NoError(t, second.ReconcileMaintenanceAttempt(ctx, *claim, assessment, contract.AssessmentAttempt{Number: 3}))
	status, err = second.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 170, status.Window.Usage.ReportedInputTokens)
	require.EqualValues(t, 40, status.Window.Usage.ReportedOutputTokens)
	require.EqualValues(t, 120, status.Window.Usage.ReportedTotalTokens)
	require.EqualValues(t, 1, status.Usage.PartialUsageAttempts)
	require.EqualValues(t, 1, status.Usage.UnavailableUsageAttempts)
	require.Zero(t, status.Usage.UnreconciledAttempts)
	require.NoError(t, second.AdmitMaintenanceAttempt(ctx, *claim, uuid.NewString(), 1, 100000, 65536, time.Now()))
	require.ErrorIs(t, second.AdmitMaintenanceAttempt(ctx, *claim, uuid.NewString(), 1, 300000, 1, time.Now()), contract.ErrConfiguration)
	var reserved int64
	require.NoError(t, f.admin.Raw(`SELECT sum(reserved_input+reserved_output) FROM equivalence_maintenance_attempts`).Row().Scan(&reserved))
	require.Zero(t, reserved)
	require.NoError(t, second.ReleaseMaintenanceTurn(ctx, *turn))
}

func TestEquivalenceMaintenanceLeaseInterruptionReturnsPending(t *testing.T) {
	f := newOrganizationFixture(t)
	f.organizationEvidence(t, 0, "Atlas stores PostgreSQL data.", nil)
	ctx := context.Background()
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	turn, claim := maintenanceClaim(t, f, window)
	require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, contract.OrganizationResult{}, "window_closed", time.Now()))
	require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn))
	status, err := f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 1, status.Equivalence.Pending)
	_, claim = maintenanceClaim(t, f, status.Window)
	require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, contract.OrganizationResult{}, "lease_lost", time.Now()))
	status, err = f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 1, status.Equivalence.Pending)
}

func TestEquivalenceMaintenancePauseCommandsAndWindows(t *testing.T) {
	f := newOrganizationFixture(t)
	f.organizationEvidence(t, 0, "Atlas uses PostgreSQL.", nil)
	config := maintenanceSettings(t, f)
	window := maintenanceWindow(t, f, config)
	ctx, now := context.Background(), time.Now().UTC()
	turn, claim := maintenanceClaim(t, f, window)
	assessment := uuid.NewString()
	require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, *claim, assessment, 1, 100, 100, now))
	command := domain.EquivalenceMaintenanceCommand{Action: "pause", OperationKey: "durable-pause"}
	pause := func(s *Store) (contract.MaintenanceRun, error) { return s.MaintenanceCommand(ctx, command, now, nil) }
	paused := retryEquivalence(t, f, pause)
	replay := retryEquivalence(t, f, pause)
	restarted := NewStore(f.app, f.rls)
	require.Equal(t, paused, replay)
	command.Action = "resume"
	_, err := restarted.MaintenanceCommand(ctx, command, now, nil)
	require.ErrorIs(t, err, contract.ErrConflict)
	require.ErrorIs(t, restarted.AdmitMaintenanceAttempt(ctx, *claim, assessment, 2, 100, 100, now), contract.ErrMaintenancePaused)
	require.NoError(t, restarted.ReconcileMaintenanceAttempt(ctx, *claim, assessment, contract.AssessmentAttempt{Number: 1, ReportedInputTokens: 50, ReportedOutputTokens: 50}))
	err = restarted.withScope(contract.WithMaintenanceClaim(ctx, *claim), f.team, false, func(tx *gorm.DB, fence scope) error {
		return maintenancePublicationFence(contract.WithMaintenanceClaim(ctx, *claim), tx, fence)
	})
	require.NoError(t, err, "already admitted work may publish while paused")
	_, err = restarted.MaintenanceCommand(ctx, domain.EquivalenceMaintenanceCommand{Action: "resume", OperationKey: "durable-resume"}, now, nil)
	require.NoError(t, err)
	_, err = config.UpdateEquivalenceMaintenanceSettings(ctx, map[string]string{domain.AppConfigEquivalenceMaintenanceContextWindow: "400000", domain.AppConfigEquivalenceMaintenanceModel: "next-model", domain.AppConfigEquivalenceMaintenanceConcurrency: "2"}, "control", "", "")
	require.NoError(t, err)
	policy, err := config.EquivalenceMaintenanceRuntimeConfig(ctx)
	require.NoError(t, err)
	unchanged, err := restarted.EnsureMaintenanceWindow(ctx, policy, now)
	require.NoError(t, err)
	require.Equal(t, window.Policy, unchanged.Policy)
	next, err := restarted.EnsureMaintenanceWindow(ctx, policy, window.EndsAt)
	require.NoError(t, err)
	require.NotEqual(t, window.ID, next.ID)
	require.EqualValues(t, 400000, next.Policy.ContextWindowTokens)
	require.Equal(t, "next-model", next.Policy.Model)
	require.Zero(t, next.Usage.ReportedInputTokens)
	_, err = config.UpdateEquivalenceMaintenanceSettings(ctx, map[string]string{domain.AppConfigEquivalenceMaintenanceEnabled: "false"}, "control", "", "")
	require.NoError(t, err)
	require.ErrorIs(t, restarted.AdmitMaintenanceAttempt(ctx, *claim, assessment, 2, 100, 100, now), contract.ErrMaintenanceDisabled)
	require.NoError(t, restarted.ReleaseMaintenanceTurn(ctx, *turn))
}

func TestEquivalenceMaintenanceMarkerRollbackAndRLS(t *testing.T) {
	f := newOrganizationFixture(t)
	source := maintenanceEvidence(t, f, "Rollback entity")
	config := maintenanceSettings(t, f)
	window := maintenanceWindow(t, f, config)
	turn, claim := maintenanceClaim(t, f, window)
	ctx := context.Background()
	var before, after int64
	require.NoError(t, f.admin.Raw(`SELECT COALESCE(max(marker_sequence),0) FROM equivalence_maintenance_markers WHERE team_id=?::uuid`, f.team).Row().Scan(&before))
	abort := errors.New("abort authoritative transaction")
	err := f.rls.WithTeamProfileTx(f.actor(0, "member"), f.app, f.team, f.owners[0], func(tx *gorm.DB) error {
		if err := appendMaintenanceOccurrence(tx, f, source); err != nil {
			return err
		}
		return abort
	})
	require.ErrorIs(t, err, abort)
	require.NoError(t, f.admin.Raw(`SELECT COALESCE(max(marker_sequence),0) FROM equivalence_maintenance_markers WHERE team_id=?::uuid`, f.team).Row().Scan(&after))
	require.Equal(t, before, after)
	_, err = f.store.MaintenanceStatus(f.actor(0, "manager"), time.Now().UTC())
	require.ErrorIs(t, err, contract.ErrUnauthorized)
	var count int
	require.NoError(t, f.rls.WithTeamTx(ctx, f.app, uuid.NewString(), func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM equivalence_maintenance_sources WHERE team_id=?::uuid AND source_kind=? AND source_id=?`, f.team, source.Kind, source.ID).Row().Scan(&count)
	}))
	require.Zero(t, count)
	require.NoError(t, f.rls.WithTeamTx(f.actor(1, "member"), f.app, f.team, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM equivalence_maintenance_sources WHERE team_id=?::uuid AND source_kind=? AND source_id=?`, f.team, source.Kind, source.ID).Row().Scan(&count)
	}))
	require.Equal(t, 1, count)
	claim.TeamID = uuid.NewString()
	err = f.store.withScope(ctx, f.team, false, func(tx *gorm.DB, fence scope) error {
		return maintenancePublicationFence(contract.WithMaintenanceClaim(ctx, *claim), tx, fence)
	})
	require.ErrorIs(t, err, contract.ErrUnauthorized)
	require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn))
}

func TestEquivalenceMaintenanceRetryScopeAndExpiry(t *testing.T) {
	f := newOrganizationFixture(t)
	ctx := t.Context()
	sent := maintenanceEvidence(t, f, "Model saw this sentence.")
	pending := maintenanceEvidence(t, f, "The other sentence stayed in the queue.")
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	_, claim := maintenanceClaim(t, f, window)
	require.ElementsMatch(t, []contract.SourceHandle{sent, pending}, claim.Sources)
	claim.Participants = []string{sent.ID}
	require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, *claim, uuid.NewString(), 1, 100, 20, time.Now()))
	require.NoError(t, f.admin.Exec("UPDATE equivalence_maintenance_batches SET lease_until=clock_timestamp()-interval '1 second' WHERE batch_id=?::uuid", claim.ID).Error)
	require.NoError(t, f.store.expireOverdueMaintenanceBatches(ctx, time.Now()))
	require.ErrorIs(t, f.store.CompleteMaintenanceBatch(ctx, *claim, contract.OrganizationResult{}, "", time.Now()), contract.ErrLeaseLost)

	page, err := f.store.ListEquivalenceWork(ctx, "equivalence", claim.RunID, "failed", 0, 10)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, sent.ID, page.Items[0].ID)
	require.Equal(t, "uncertain", page.Items[0].Dispatch)
	require.Equal(t, "lease_lost", page.Items[0].Reason)
	require.Equal(t, map[string]int{"equivalence": 1}, page.Items[0].RetryScope)
	status, err := f.store.MaintenanceStatus(ctx, time.Now())
	require.NoError(t, err)
	require.EqualValues(t, 1, status.Usage.UnavailableUsageAttempts)
	require.Zero(t, status.Usage.UnreconciledAttempts)
	require.EqualValues(t, 1, status.Equivalence.Pending)
	require.EqualValues(t, 1, status.Equivalence.Failed)

	retry, err := f.store.MaintenanceCommand(ctx, domain.EquivalenceMaintenanceCommand{Action: "retry", OperationKey: uuid.NewString(), RetryRunID: claim.RunID}, time.Now(), nil)
	require.NoError(t, err)
	_, retried := maintenanceClaim(t, f, window)
	require.Equal(t, retry.ID, retried.RunID)
	require.Equal(t, []contract.SourceHandle{sent}, retried.Sources)
	page, err = f.store.ListEquivalenceWork(ctx, "equivalence", retry.ID, "failed", 0, 10)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, "active", page.Items[0].State)
	require.Equal(t, "failed", page.Items[0].StoredState)
	require.Empty(t, page.Items[0].RetryScope)
	result := contract.OrganizationResult{Current: true, Outcomes: []contract.OrganizationOutcome{{Source: sent, Status: "completed"}}}
	require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *retried, result, "", time.Now()))
	_, remaining := maintenanceClaim(t, f, window)
	require.Equal(t, []contract.SourceHandle{pending}, remaining.Sources)
}
