//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/markhuangai/dense-mem/internal/observability"
	organization "github.com/markhuangai/dense-mem/internal/topics"
	"github.com/markhuangai/dense-mem/internal/topics/assessment"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/topics/assignment"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestOntologyMaintenanceFinalizationCancellationAndDiscovery(t *testing.T) {
	for _, mode := range []string{"reported", "stale_input", "provider_response_invalid", "failed_unknown_usage"} {
		t.Run(mode, func(t *testing.T) {
			x := newFinalizationFixture(t)
			f, ctx := x.f, context.Background()
			require.NoError(t, f.rls.WithTeamTx(ctx, f.app, f.team, func(tx *gorm.DB) error {
				for _, source := range x.claim.Sources {
					if err := tx.Exec(`SELECT dense_mem_enqueue_topic_marker(?::uuid,?::uuid,?,'evidence_fragments',?,'evidence',?)`,
						f.team, f.space, f.generation, source.ID, source.ID).Error; err != nil {
						return err
					}
				}
				return nil
			}))
			discovery, err := f.store.ClaimMaintenanceTurn(ctx, x.window.ID, time.Now().UTC(), time.Minute)
			require.NoError(t, err)
			require.NotNil(t, discovery)
			x.stageOutcome(t, mode)
			before, history := f.canonicalSnapshot(t), x.history(t)
			calls, receipts := x.calls.Load(), receiptCount(t, f)
			statusBefore, err := f.store.MaintenanceStatus(ctx, time.Now())
			require.NoError(t, err)
			second := uuid.MustParse(x.claim.Sources[1].ID).String()
			require.NoError(t, f.admin.Exec(fmt.Sprintf(`CREATE FUNCTION finalization_discovery_barrier() RETURNS trigger LANGUAGE plpgsql AS $$
			 BEGIN IF NEW.source_id='%s' THEN PERFORM pg_advisory_xact_lock(603001); END IF; RETURN NEW; END $$;
			 CREATE TRIGGER finalization_discovery_barrier BEFORE INSERT ON topic_maintenance_sources FOR EACH ROW EXECUTE FUNCTION finalization_discovery_barrier()`, second)).Error)
			pool, err := f.admin.DB()
			require.NoError(t, err)
			blocker, err := pool.Conn(ctx)
			require.NoError(t, err)
			defer blocker.Close()
			_, err = blocker.ExecContext(ctx, `SELECT pg_advisory_lock(603001)`)
			require.NoError(t, err)
			defer func() { _, _ = blocker.ExecContext(ctx, `SELECT pg_advisory_unlock(603001)`) }()
			discovered := make(chan error, 1)
			go func() { discovered <- f.store.discoverMaintenanceError(ctx, *discovery, topic.MaintenancePageSize) }()
			waitFor := func(event, statement string) {
				t.Helper()
				require.Eventually(t, func() bool {
					var waiting bool
					err := f.admin.Raw(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND wait_event=? AND query LIKE ?)`, event, statement).Row().Scan(&waiting)
					return err == nil && waiting
				}, 5*time.Second, 10*time.Millisecond)
			}
			waitFor("advisory", "%INSERT INTO topic_maintenance_sources%")
			completionCtx, cancel := context.WithCancel(ctx)
			if mode == "failed_unknown_usage" {
				cancel()
				completionCtx, cancel = context.WithTimeout(ctx, 5*time.Second)
			}
			defer cancel()
			finished := make(chan error, 1)
			go func() {
				finished <- f.store.CompleteMaintenanceBatch(completionCtx, *x.claim, x.result, x.result.FailureCode, time.Now().UTC())
			}()
			waitFor("transactionid", "%SELECT 1 FROM topic_maintenance_teams%FOR NO KEY UPDATE%")
			expectedError := context.Canceled
			if mode == "failed_unknown_usage" {
				expectedError = context.DeadlineExceeded
			} else {
				cancel()
			}
			err = <-finished
			require.ErrorIs(t, err, expectedError)
			var failure *topic.MaintenanceFinalizationError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, "source_updates", failure.Phase)
			require.Equal(t, x.claim.ID, failure.BatchID)
			require.Equal(t, x.claim.RunID, failure.RunID)
			require.Equal(t, "running", x.batchStatus(t))
			started := time.Now()
			x.recover(t)
			require.Less(t, time.Since(started), time.Second, "recovery must skip the complete locked batch")
			require.Equal(t, "running", x.batchStatus(t))
			require.Zero(t, maintenanceRunByID(t, f, x.claim.RunID).CompletedBatches)
			var finalized int
			require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_sources WHERE team_id=?::uuid AND assessment_id=?::uuid`, f.team, x.result.AssessmentID).Row().Scan(&finalized))
			require.Zero(t, finalized, "partial source locks cannot produce partial completion")
			_, err = blocker.ExecContext(ctx, `SELECT pg_advisory_unlock(603001)`)
			require.NoError(t, err)
			require.NoError(t, <-discovered)
			require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *discovery))
			started = time.Now()
			x.recover(t)
			elapsed := time.Since(started)
			require.Less(t, elapsed, time.Second)
			require.True(t, time.Now().Before(x.claim.LeaseUntil))
			require.Equal(t, "completed", x.batchStatus(t))
			x.assertCompletedOutcome(t)
			require.Equal(t, history, x.history(t))
			require.Equal(t, 1, maintenanceRunByID(t, f, x.claim.RunID).CompletedBatches)
			require.Equal(t, calls, x.calls.Load())
			require.Equal(t, receipts, receiptCount(t, f))
			statusAfter, err := f.store.MaintenanceStatus(ctx, time.Now())
			require.NoError(t, err)
			requireUnchangedMaintenanceUsage(t, statusBefore.Window, statusAfter.Window)
			if x.result.FailureCode != "" {
				require.Equal(t, statusBefore.LastSuccessfulProgress, statusAfter.LastSuccessfulProgress)
			}
			require.Equal(t, before, f.canonicalSnapshot(t))
			t.Logf("finalization phase=%s class=%s duration=%s; recovery=%s; occupied batch slots 1->0; provider calls=%d receipts=%d", failure.Phase, failure.FailureClass(), failure.Duration, elapsed, calls, receipts)
		})
	}
}

func TestOntologyMaintenanceFinalizationReceiptsAndAccounting(t *testing.T) {
	for _, mode := range []string{"reported", "zero_attempts", "unknown_usage", "unreconciled", "missing_receipt", "provider_response_invalid", "failed_unknown_usage", "failed_unreconciled", "stale_input", "maintenance_paused"} {
		t.Run(mode, func(t *testing.T) {
			var texts []string
			if mode == "zero_attempts" {
				texts = []string{strings.Repeat("Atlas uses PostgreSQL. ", 50000)}
			}
			x := newFinalizationFixture(t, texts...)
			ctx := context.Background()
			if mode == "zero_attempts" {
				x.stage(t)
			} else if mode != "missing_receipt" {
				outcome := mode
				if mode == "unreconciled" {
					outcome = "reported"
				} else if mode == "failed_unreconciled" {
					outcome = "provider_response_invalid"
				}
				x.stageOutcome(t, outcome)
			}
			if mode == "unreconciled" || mode == "failed_unreconciled" {
				require.NoError(t, x.f.store.AdmitMaintenanceAttempt(ctx, *x.claim, uuid.NewString(), 1, 10, 10, time.Now()))
			}
			before, history := x.f.canonicalSnapshot(t), x.history(t)
			statusBefore, err := x.f.store.MaintenanceStatus(ctx, time.Now())
			require.NoError(t, err)
			calls, receipts := x.calls.Load(), receiptCount(t, x.f)
			x.recover(t)
			expected := "completed"
			if mode == "unreconciled" || mode == "missing_receipt" || mode == "failed_unreconciled" {
				expected = "running"
			}
			require.Equal(t, expected, x.batchStatus(t))
			if expected == "completed" {
				x.assertCompletedOutcome(t)
			}
			require.Equal(t, history, x.history(t))
			statusAfter, err := x.f.store.MaintenanceStatus(ctx, time.Now())
			require.NoError(t, err)
			requireUnchangedMaintenanceUsage(t, statusBefore.Window, statusAfter.Window)
			if mode == "zero_attempts" {
				require.Zero(t, calls)
			} else if mode == "unknown_usage" || mode == "failed_unknown_usage" {
				require.Positive(t, statusAfter.Usage.UnavailableUsageAttempts)
				require.Zero(t, statusAfter.Usage.UnreconciledAttempts)
			} else if mode == "provider_response_invalid" {
				require.EqualValues(t, 51, statusAfter.Window.Usage.ReportedInputTokens)
				require.EqualValues(t, 27, statusAfter.Window.Usage.ReportedOutputTokens)
				require.EqualValues(t, 3, calls)
			} else if mode == "maintenance_paused" {
				require.Zero(t, calls)
				require.Zero(t, statusAfter.Usage.UnreconciledAttempts)
				require.EqualValues(t, len(x.claim.Sources), statusAfter.Counts.Pending)
			} else if mode == "reported" {
				require.EqualValues(t, 17, statusAfter.Window.Usage.ReportedInputTokens)
				require.EqualValues(t, 9, statusAfter.Window.Usage.ReportedOutputTokens)
				require.Zero(t, statusAfter.Usage.UnreconciledAttempts)
				require.EqualValues(t, len(x.claim.Sources), statusAfter.Counts.Organized)
			}
			require.Equal(t, calls, x.calls.Load())
			require.Equal(t, receipts, receiptCount(t, x.f))
			require.Equal(t, before, x.f.canonicalSnapshot(t))
		})
	}
}

func TestOntologyMaintenanceFinalizationRacesAndFences(t *testing.T) {
	t.Run("expiry after paid equivalence seed publication", func(t *testing.T) {
		f := newOrganizationFixture(t)
		ctx := topic.WithEquivalenceStage(t.Context())
		a := maintenanceEvidence(t, f, "First published observation.")
		b := maintenanceEvidence(t, f, "Independent stalled observation.")
		seedOrganizationVectors(t, f, []topic.SourceHandle{a, b})
		settings := maintenanceSettings(t, f)
		window := maintenanceWindow(t, f, settings)
		assignments, _ := maintenanceServiceFixture(t, f, settings, nil)
		drainMaintenance(t, assignments)
		turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), time.Minute)
		require.NoError(t, err)
		require.NotNil(t, turn)
		claim, err := f.store.ClaimMaintenanceEquivalence(ctx, *turn, window.ID, time.Now())
		require.NoError(t, err)
		require.NotNil(t, claim)
		require.ElementsMatch(t, []topic.SourceHandle{a, b}, claim.Sources)
		claim.Participants = []string{a.ID}
		id := uuid.NewString()
		require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, *claim, id, 1, 100, 100, time.Now()))
		transport, calls := organizationFixtureTransport(t, func(a, b assessment.Item) bool { return false }, nil, "fixture-model")
		service := organization.NewService(f.store, assessment.NewProvider(transport, "fixture-model", maintenanceFixtureLimits(), int(window.Policy.ContextWindowTokens)).ForEquivalence())
		input := topic.OrganizationInput{OperationKey: "equivalence:" + claim.ID + ":" + a.ID, Sources: []topic.SourceHandle{a, b}, EquivalenceOnly: true}
		result, err := service.Organize(topic.WithMaintenanceClaim(ctx, *claim), f.team, input)
		require.NoError(t, err)
		require.True(t, result.Current)
		require.EqualValues(t, 1, calls.Load())
		require.NoError(t, f.store.ReconcileMaintenanceAttempt(ctx, *claim, id, topic.AssessmentAttempt{Number: 1, ReportedInputTokens: 11, ReportedOutputTokens: 3, ReportedTotalTokens: 14}))
		claim.Participants = []string{b.ID}
		require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, *claim, uuid.NewString(), 1, 100, 100, time.Now()))
		var trace bytes.Buffer
		root := observability.NewConsoleWithProtector(observability.LevelTrace, observability.NewCredentialProtector("test-protected-key"), &trace)
		sink := &dispositionLogSink{}
		require.NoError(t, root.AttachSink(sink))
		require.NoError(t, f.store.expireOverdueMaintenanceBatches(topic.WithRecoveryLogger(ctx, root.Slog()), claim.LeaseUntil.Add(claim.AttemptLease+time.Minute)))
		var records []map[string]any
		sink.mu.Lock()
		for _, r := range sink.records {
			records = append(records, r.Attrs)
		}
		sink.mu.Unlock()
		var console []map[string]any
		for _, line := range bytes.Split(bytes.TrimSpace(trace.Bytes()), []byte("\n")) {
			var event map[string]any
			require.NoError(t, json.Unmarshal(line, &event))
			console = append(console, event)
		}
		for _, events := range [][]map[string]any{records, console} {
			require.Len(t, events, 2)
			for _, event := range events {
				require.Equal(t, claim.ID, event["batch_id"])
				if event["item_id"] == a.ID {
					require.Equal(t, "completed", event["resulting_state"])
					require.Equal(t, "retain_publication", event["next_action"])
					require.Equal(t, true, event["usage_available"])
				} else {
					require.Equal(t, b.ID, event["item_id"])
					require.Equal(t, "failed", event["resulting_state"])
					require.Equal(t, "uncertain", event["dispatch"])
					require.Equal(t, false, event["usage_available"])
				}
			}
		}
	})

	t.Run("expiry after one assignment publication", func(t *testing.T) {
		f := newOrganizationFixture(t)
		ctx := t.Context()
		a := f.organizationEvidence(t, 0, "Current storage observation.", nil)
		b := f.organizationEvidence(t, 1, "Second storage observation.", nil)
		def := testTopic("storage")
		revalidationPublish(t, f, topic.Change{Record: def})
		settings := maintenanceSettings(t, f)
		window := maintenanceWindow(t, f, settings)
		_, claim := maintenanceClaim(t, f, window)
		require.ElementsMatch(t, []topic.SourceHandle{a, b}, claim.Sources)
		claim.Participants = []string{a.ID, b.ID}
		assessment := uuid.NewString()
		require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, *claim, assessment, 1, 100, 100, time.Now()))
		attempt := topic.AssessmentAttempt{Number: 1, ReportedInputTokens: 31, ReportedOutputTokens: 11, ReportedTotalTokens: 42}
		require.NoError(t, f.store.ReconcileMaintenanceAttempt(ctx, *claim, assessment, attempt))
		publication := assignment.Publication{EvidenceID: a.ID, ExpectedFingerprint: f.source(t, a).Fingerprint, Outcome: assignment.Outcome{Text: "Current storage observation.", Method: "decision", InputHash: testHash("current storage"), Matches: []assignment.Match{{ID: def.ID, Version: 1}}}}
		committed := retryTopic(t, f, func(s *Store) (topic.OrganizationOutcome, error) {
			return s.CommitMaintenanceItemAssignment(ctx, *claim, publication)
		})
		require.Equal(t, "organized", committed.Status)
		for range 2 {
			require.NoError(t, f.store.expireOverdueMaintenanceBatches(ctx, claim.LeaseUntil.Add(time.Second)))
			require.NoError(t, f.store.ReconcileMaintenanceAttempt(ctx, *claim, assessment, attempt))
		}
		require.Equal(t, "organized", revalidationQueue(t, f, a).Status)
		failed := retryTopic(t, f, func(s *Store) (topic.WorkPage, error) {
			return s.ListTopicWork(ctx, "assignment", claim.RunID, "failed", 0, 10)
		})
		require.Len(t, failed.Items, 1)
		require.Equal(t, b.ID, failed.Items[0].ID)
		require.Equal(t, "uncertain", failed.Items[0].Dispatch)
		require.Equal(t, "lease_lost", failed.Items[0].Reason)
		service, calls := maintenanceServiceFixture(t, f, settings, nil)
		drainMaintenance(t, service)
		require.Zero(t, calls())
		status, err := service.Status(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 1, status.Usage.Attempts)
		require.EqualValues(t, 42, status.Usage.ReportedTotalTokens)
		// Recovery knows which participants were admitted. Only a genuinely
		// historical batch with missing metrics makes the aggregate unknown.
		var logical, skipped, held, failures int
		require.NoError(t, f.admin.Raw("SELECT logical_count,skipped_count,held_count,failed_count FROM topic_maintenance_batches WHERE batch_id=?::uuid", claim.ID).Row().Scan(&logical, &skipped, &held, &failures))
		require.Equal(t, []int{2, 0, 0, 1}, []int{logical, skipped, held, failures})
		require.NoError(t, f.admin.Exec("UPDATE topic_maintenance_batches SET logical_count=NULL,skipped_count=NULL,held_count=NULL,failed_count=NULL WHERE batch_id=?::uuid", claim.ID).Error)
		f.organizationEvidence(t, 0, "Third storage observation.", nil)
		drainMaintenance(t, service)
		require.Positive(t, calls())
		status, err = service.Status(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, status.Window.Stages)
		var found bool
		for _, stage := range status.Window.Stages {
			if stage.Stage == "assignment" {
				found = true
				require.Nil(t, stage.Logical)
				require.Nil(t, stage.Skipped)
				require.Nil(t, stage.Held)
				require.Nil(t, stage.Failed)
				require.Greater(t, stage.Calls, int64(1))
			}
		}
		require.True(t, found)
	})

	for _, testCase := range []struct {
		name      string
		recovery  bool
		scheduled bool
		zeroCalls bool
	}{
		{name: "normal_bounded"},
		{name: "recovered_bounded", recovery: true},
		{name: "recovered_scheduled", recovery: true, scheduled: true},
		{name: "recovered_zero_attempts", recovery: true, scheduled: true, zeroCalls: true},
	} {
		t.Run("completion_time/"+testCase.name, func(t *testing.T) {
			f := newOrganizationFixture(t)
			text := "Atlas uses PostgreSQL for storage."
			if testCase.zeroCalls {
				text = strings.Repeat("Atlas uses PostgreSQL. ", 50000)
			}
			f.organizationEvidence(t, 0, text, nil)
			window := maintenanceWindow(t, f, concurrencyConfig(t, f, 4, 4))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			type barrierKey struct{}
			blockedCtx := context.WithValue(ctx, barrierKey{}, true)
			reached, resume, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			var blocked atomic.Bool
			callback := "completion_time_" + uuid.NewString()
			barrierSQL := "SELECT status,lease_until>"
			if testCase.recovery {
				barrierSQL = "SELECT DISTINCT batch.team_id FROM topic_maintenance_batches AS batch JOIN "
			}
			require.NoError(t, f.app.Callback().Row().Before("gorm:row").Register(callback, func(tx *gorm.DB) {
				if tx.Statement.Context.Value(barrierKey{}) != true || !strings.HasPrefix(tx.Statement.SQL.String(), barrierSQL) || !blocked.CompareAndSwap(false, true) {
					return
				}
				close(reached)
				select {
				case <-resume:
				case <-ctx.Done():
				}
			}))
			defer func() { require.NoError(t, f.app.Callback().Row().Remove(callback)) }()
			var observed time.Time
			require.NoError(t, f.admin.Raw(`SELECT clock_timestamp()`).Row().Scan(&observed))
			finished := make(chan error, 1)
			var claim *topic.MaintenanceClaim
			var x *finalizationFixture
			started := false
			defer func() {
				cancel()
				release()
				if started {
					<-stopped
				}
			}()
			start := func() {
				started = true
				go func() {
					defer close(stopped)
					if !testCase.recovery {
						finished <- f.store.CompleteMaintenanceBatch(blockedCtx, *claim, x.result, "", observed)
						return
					}
					turn, err := f.store.ClaimMaintenanceTurn(blockedCtx, window.ID, observed, time.Minute)
					if err == nil && turn != nil {
						err = f.store.ReleaseMaintenanceTurn(ctx, *turn)
					}
					finished <- err
				}()
				select {
				case <-reached:
				case err := <-finished:
					t.Fatalf("completion did not reach accounting barrier: %v", err)
				case <-time.After(5 * time.Second):
					t.Fatal("completion did not reach accounting barrier")
				}
			}
			if testCase.recovery {
				start()
			}
			if testCase.scheduled {
				_, claim = maintenanceClaim(t, f, window)
				x = finalizationFixtureForClaim(t, f, window, claim)
			} else {
				x = claimFinalizationFixture(t, f, window)
				claim = x.claim
			}
			x.stage(t)
			var created time.Time
			require.NoError(t, f.admin.Raw(`SELECT created_at FROM topic_maintenance_batches WHERE batch_id=?::uuid`, claim.ID).Row().Scan(&created))
			require.True(t, created.After(observed), "the selected batch must be newer than admission's observation")
			history, canonical := x.history(t), f.canonicalSnapshot(t)
			calls := x.calls.Load()
			if testCase.zeroCalls {
				require.Zero(t, calls)
			} else {
				require.Positive(t, calls)
			}
			unchanged := x.completionState(t)
			require.ErrorIs(t, f.store.CompleteMaintenanceBatch(ctx, *claim, x.result, "", claim.LeaseUntil), topic.ErrLeaseLost)
			require.Equal(t, unchanged, x.completionState(t), "injected-time expiry cannot mutate completion")
			if !testCase.recovery {
				start()
			}
			var earliest time.Time
			require.NoError(t, f.admin.Raw(`SELECT clock_timestamp()`).Row().Scan(&earliest))
			release()
			require.NoError(t, <-finished)
			x.assertCompletedOutcome(t)
			x.assertCompletionTimestamps(t, earliest)
			var finalized int
			require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_maintenance_sources WHERE team_id=?::uuid AND assessment_id=?::uuid`, f.team, x.result.AssessmentID).Row().Scan(&finalized))
			require.Equal(t, len(claim.Sources), finalized, "timestamp assertions must observe every finalized source")
			completed := x.completionState(t)
			require.NoError(t, f.store.CompleteMaintenanceBatch(ctx, *claim, x.result, "", observed))
			require.NoError(t, f.store.recoverMaintenanceBatches(ctx, observed))
			require.Equal(t, completed, x.completionState(t), "duplicate completion cannot rewrite timestamps or counters")
			require.Equal(t, history, x.history(t))
			require.Equal(t, canonical, f.canonicalSnapshot(t))
			require.Equal(t, calls, x.calls.Load())
			if testCase.scheduled {
				for range 2 {
					turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, observed, time.Minute)
					require.NoError(t, err)
					if turn != nil {
						require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn))
					}
					x.assertCompletionTimestamps(t, earliest)
				}
				if testCase.zeroCalls {
					run := maintenanceRunByID(t, f, claim.RunID)
					require.Equal(t, "incomplete", run.Status, "oversized sources drain with incomplete coverage")
					f.organizationEvidence(t, 0, "Copper uses SQLite for archival storage.", nil)
					turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, observed, time.Minute)
					require.NoError(t, err)
					require.NotNil(t, turn)
					reopened := maintenanceRunByID(t, f, claim.RunID)
					require.Equal(t, "pending", reopened.Status)
					require.False(t, reopened.UpdatedAt.Before(run.UpdatedAt), "reopening cannot reuse stale admission time")
					require.NoError(t, f.store.ReleaseMaintenanceTurn(ctx, *turn))
				}
			}
		})
	}
	for _, failure := range []string{"sql", "canceled"} {
		t.Run("recovery_rollback_"+failure, func(t *testing.T) {
			x, healthy, pending := newFinalizationRecoveryCohort(t, "reported", true)
			history, healthyHistory := x.history(t), healthy.history(t)
			queued, healthyQueued := x.queuedSources(t), healthy.queuedSources(t)
			before, healthyBefore, pendingBefore := x.f.canonicalSnapshot(t), healthy.f.canonicalSnapshot(t), pending.canonicalSnapshot(t)
			calls, healthyCalls := x.calls.Load(), healthy.calls.Load()
			turn, err := x.recoverAfterExpiry(t, "source_updates", failure)
			require.Nil(t, turn)
			var diagnostic *topic.MaintenanceFinalizationError
			require.ErrorAs(t, err, &diagnostic)
			require.Equal(t, "recovery_rollback", diagnostic.Phase)
			require.Equal(t, x.claim.ID, diagnostic.BatchID)
			if failure == "sql" {
				require.Equal(t, "3B001", diagnostic.SQLState())
				require.Equal(t, "postgres", diagnostic.FailureClass())
			} else {
				require.ErrorIs(t, err, context.Canceled)
				require.Equal(t, "canceled", diagnostic.FailureClass())
			}
			require.NotErrorIs(t, err, topic.ErrLeaseLost)
			for _, candidate := range []*finalizationFixture{x, healthy} {
				require.Equal(t, "running", candidate.batchStatus(t))
				require.Zero(t, maintenanceRunByID(t, candidate.f, candidate.claim.RunID).CompletedBatches)
			}
			require.Equal(t, queued, x.queuedSources(t))
			require.Equal(t, healthyQueued, healthy.queuedSources(t))
			require.Equal(t, history, x.history(t))
			require.Equal(t, healthyHistory, healthy.history(t))
			require.Equal(t, calls, x.calls.Load())
			require.Equal(t, healthyCalls, healthy.calls.Load())
			require.Equal(t, before, x.f.canonicalSnapshot(t))
			require.Equal(t, healthyBefore, healthy.f.canonicalSnapshot(t))
			require.Equal(t, pendingBefore, pending.canonicalSnapshot(t))
		})
	}
	for _, mode := range []string{"reported", "failed_unknown_usage"} {
		t.Run(mode, func(t *testing.T) {
			x := newFinalizationFixture(t)
			x.stageOutcome(t, mode)
			f, ctx := x.f, context.Background()
			history := x.history(t)
			before, receipts, calls := f.canonicalSnapshot(t), receiptCount(t, f), x.calls.Load()
			errs := make(chan error, 9)
			var workers sync.WaitGroup
			for i := range 8 {
				workers.Add(1)
				go func() {
					defer workers.Done()
					if i%2 == 0 {
						errs <- NewStore(f.app, f.rls).CompleteMaintenanceBatch(ctx, *x.claim, x.result, x.result.FailureCode, time.Now())
					} else {
						errs <- NewStore(f.app, f.rls).recoverMaintenanceBatches(ctx, time.Now())
					}
				}()
			}
			workers.Add(1)
			go func() {
				defer workers.Done()
				_, err := f.store.MaintenanceStatus(ctx, time.Now())
				errs <- err
			}()
			workers.Wait()
			close(errs)
			for err := range errs {
				require.NoError(t, err)
			}
			x.recover(t)
			x.assertCompletedOutcome(t)
			require.Equal(t, history, x.history(t))
			require.Equal(t, 1, maintenanceRunByID(t, f, x.claim.RunID).CompletedBatches)
			require.Equal(t, "completed", x.batchStatus(t))
			require.ErrorIs(t, f.store.AdmitMaintenanceAttempt(ctx, *x.claim, uuid.NewString(), 1, 1, 1, time.Now()), topic.ErrLeaseLost)
			_, err := f.store.PublishAutomatic(topic.WithMaintenanceClaim(ctx, *x.claim), f.team, testPublication("stale-finalization", 0, topic.Change{Record: testTopic("stale-finalization")}))
			require.ErrorIs(t, err, topic.ErrLeaseLost)
			forged := *x.claim
			forged.LeaseToken = uuid.NewString()
			require.ErrorIs(t, f.store.CompleteMaintenanceBatch(ctx, forged, x.result, x.result.FailureCode, time.Now()), topic.ErrLeaseLost)
			require.Equal(t, before, f.canonicalSnapshot(t))
			require.Equal(t, receipts, receiptCount(t, f))
			require.Equal(t, calls, x.calls.Load())
		})
	}
}

func TestOntologyMaintenanceFinalizationAdmissionAndIsolation(t *testing.T) {
	for _, receiptMode := range []string{"reported", "failed_unknown_usage"} {
		for _, boundary := range []string{"selection", "source_updates"} {
			t.Run("expiry_during_recovery/"+receiptMode+"/"+boundary, func(t *testing.T) {
				x, healthy, pending := newFinalizationRecoveryCohort(t, receiptMode, boundary == "source_updates")
				history, healthyHistory := x.history(t), healthy.history(t)
				queued := x.queuedSources(t)
				before, healthyBefore, pendingBefore := x.f.canonicalSnapshot(t), healthy.f.canonicalSnapshot(t), pending.canonicalSnapshot(t)
				calls, healthyCalls := x.calls.Load(), healthy.calls.Load()
				turn, err := x.recoverAfterExpiry(t, boundary, "")
				require.NoError(t, err)
				require.NotNil(t, turn, "expiry cannot abort admission after healthy recovery releases capacity")
				require.Equal(t, pending.team, turn.TeamID)
				require.Equal(t, "completed", healthy.batchStatus(t))
				healthy.assertCompletedOutcome(t)
				var finalized int
				require.NoError(t, x.f.admin.Raw(`SELECT count(*) FROM topic_maintenance_sources WHERE team_id=?::uuid AND assessment_id=?::uuid`, healthy.f.team, healthy.result.AssessmentID).Row().Scan(&finalized))
				require.Equal(t, len(healthy.claim.Sources), finalized)
				require.Equal(t, "running", x.batchStatus(t), "admission retains its original observation time")
				require.Zero(t, maintenanceRunByID(t, x.f, x.claim.RunID).CompletedBatches)
				require.Equal(t, queued, x.queuedSources(t), "expired completion must not commit any source writes")
				ctx := context.Background()
				for range 8 {
					require.NoError(t, pending.store.discoverMaintenanceError(ctx, *turn, topic.MaintenancePageSize))
				}
				claim, err := pending.store.ClaimMaintenanceBatch(ctx, *turn, x.window.ID, time.Now())
				require.NoError(t, err)
				require.NotNil(t, claim)
				require.Equal(t, pending.team, claim.TeamID)
				require.NotEmpty(t, claim.Sources)
				assertDisjointClaims(t, x.claim, healthy.claim, claim)
				x.recover(t)
				require.Equal(t, "lost", x.batchStatus(t))
				require.Zero(t, maintenanceRunByID(t, x.f, x.claim.RunID).CompletedBatches)
				healthy.assertCompletedOutcome(t)
				afterRecovery := x.queuedSources(t)
				if receiptMode == "reported" {
					require.Equal(t, queued, afterRecovery)
				} else {
					var held int
					require.NoError(t, x.f.admin.Raw(`SELECT count(*) FROM topic_maintenance_sources
 WHERE team_id=?::uuid AND eligible AND status='failed' AND reason='lease_lost'
 AND assignment_batch_id=?::uuid AND last_run_id=?::uuid`, x.f.team, x.claim.ID, x.claim.RunID).Row().Scan(&held))
					require.Equal(t, len(x.claim.Sources), held)
				}
				require.ErrorIs(t, x.f.store.CompleteMaintenanceBatch(ctx, *x.claim, x.result, x.result.FailureCode, time.Now()), topic.ErrLeaseLost)
				require.Equal(t, afterRecovery, x.queuedSources(t))
				require.Equal(t, history, x.history(t))
				require.Equal(t, healthyHistory, healthy.history(t))
				require.Equal(t, calls, x.calls.Load())
				require.Equal(t, healthyCalls, healthy.calls.Load())
				require.Equal(t, before, x.f.canonicalSnapshot(t))
				require.Equal(t, healthyBefore, healthy.f.canonicalSnapshot(t))
				require.Equal(t, pendingBefore, pending.canonicalSnapshot(t))
			})
		}
	}
	for _, global := range []int{1, 4} {
		t.Run(fmt.Sprintf("recovered_capacity_global_%d_team_1", global), func(t *testing.T) {
			x := newFinalizationFixtureWithConcurrency(t, global, 1)
			f, ctx := x.f, context.Background()
			next := f
			if global == 1 {
				next = maintenanceOtherTeam(t, f)
			}
			pending := next.organizationEvidence(t, 0, "Copper uses SQLite for archival storage.", nil)
			x.stageOutcome(t, "failed_unknown_usage")
			before, otherBefore, history := f.canonicalSnapshot(t), next.canonicalSnapshot(t), x.history(t)
			calls := x.calls.Load()
			blocker := f.admin.Begin()
			require.NoError(t, blocker.Error)
			defer blocker.Rollback()
			require.NoError(t, blocker.Exec(`SELECT source_id FROM topic_maintenance_sources WHERE team_id=?::uuid AND source_id=? FOR UPDATE`, f.team, x.claim.Sources[0].ID).Error)
			blocked, err := f.store.ClaimMaintenanceTurn(ctx, x.window.ID, time.Now(), time.Minute)
			require.NoError(t, err)
			require.Nil(t, blocked, "the occupied global/team slot must prevent pending work admission")
			require.Equal(t, "running", x.batchStatus(t))
			statusBefore, err := f.store.MaintenanceStatus(ctx, time.Now())
			require.NoError(t, err)
			require.Equal(t, 1, statusBefore.ActiveWork)
			require.NoError(t, f.store.withScope(ctx, f.team, false, func(tx *gorm.DB, fence scope) error {
				busy, err := maintenanceBusySources(tx, fence)
				require.NoError(t, err)
				for _, source := range x.claim.Sources {
					require.True(t, busy[topic.SourceKey(source)])
				}
				return nil
			}))
			require.NoError(t, blocker.Rollback().Error)
			started := time.Now()
			turn, err := NewStore(f.app, f.rls).ClaimMaintenanceTurn(ctx, x.window.ID, time.Now(), time.Minute)
			require.NoError(t, err)
			require.NotNil(t, turn, "recovered capacity must admit pending work before expiry")
			require.Equal(t, next.team, turn.TeamID)
			require.True(t, time.Now().Before(x.claim.LeaseUntil))
			x.assertCompletedOutcome(t)
			for range 8 {
				require.NoError(t, f.store.discoverMaintenanceError(ctx, *turn, topic.MaintenancePageSize))
			}
			claim, err := f.store.ClaimMaintenanceBatch(ctx, *turn, x.window.ID, time.Now())
			require.NoError(t, err)
			require.NotNil(t, claim)
			require.Contains(t, claim.Sources, pending)
			assertDisjointClaims(t, x.claim, claim)
			statusAfter, err := f.store.MaintenanceStatus(ctx, time.Now())
			require.NoError(t, err)
			require.Equal(t, 1, statusAfter.ActiveWork, "new useful work replaces the terminal-held slot")
			requireUnchangedMaintenanceUsage(t, statusBefore.Window, statusAfter.Window)
			require.Equal(t, statusBefore.LastSuccessfulProgress, statusAfter.LastSuccessfulProgress)
			require.Equal(t, history, x.history(t))
			require.Equal(t, calls, x.calls.Load())
			require.Equal(t, before, f.canonicalSnapshot(t))
			require.Equal(t, otherBefore, next.canonicalSnapshot(t))
			t.Logf("global=%d team=1 recovery=%s terminal-held slots 1->0; pending batches admitted=1; provider calls unchanged=%d", global, time.Since(started), calls)
		})
	}
	for _, receiptMode := range []string{"reported", "provider_response_invalid"} {
		t.Run(receiptMode, func(t *testing.T) {
			for _, mode := range []string{"paused", "disabled", "expired", "new_generation", "revision", "actor"} {
				t.Run(mode, func(t *testing.T) {
					x := newFinalizationFixture(t)
					x.stageOutcome(t, receiptMode)
					history := x.history(t)
					f, ctx := x.f, context.Background()
					var expected error
					var revisedSource string
					switch mode {
					case "paused":
						require.NoError(t, f.admin.Exec(`UPDATE topic_maintenance_state SET paused=true WHERE singleton`).Error)
						expected = topic.ErrMaintenancePaused
					case "disabled":
						require.NoError(t, f.admin.Exec(`UPDATE app_config SET value='false' WHERE key=?`, domain.AppConfigTopicMaintenanceEnabled).Error)
						expected = topic.ErrMaintenanceDisabled
					case "expired":
						require.NoError(t, f.admin.Exec(`UPDATE topic_maintenance_batches SET lease_until=clock_timestamp()-interval '1 second' WHERE batch_id=?::uuid`, x.claim.ID).Error)
					case "new_generation":
						require.NoError(t, f.admin.Exec(`UPDATE memory_spaces SET generation=generation+1 WHERE id=?::uuid`, f.space).Error)
					case "revision":
						source := x.claim.Sources[0]
						require.NoError(t, f.admin.Exec(`UPDATE topic_maintenance_sources SET revision=revision+1,status='pending',reason='new_revision' WHERE team_id=?::uuid AND source_kind=? AND source_id=?`, f.team, source.Kind, source.ID).Error)
						require.NoError(t, f.admin.Raw(`SELECT to_jsonb(source)::text FROM topic_maintenance_sources AS source WHERE team_id=?::uuid AND source_id=?`, f.team, source.ID).Row().Scan(&revisedSource))
					case "actor":
						ctx = f.actor(0, "manager")
						expected = topic.ErrUnauthorized
					}
					before, calls := f.canonicalSnapshot(t), x.calls.Load()
					turn, err := f.store.ClaimMaintenanceTurn(ctx, x.window.ID, time.Now(), time.Minute)
					if expected != nil {
						require.ErrorIs(t, err, expected)
					} else {
						require.NoError(t, err)
					}
					if turn != nil {
						require.NoError(t, f.store.ReleaseMaintenanceTurn(context.Background(), *turn))
					}
					expectedStatus := "completed"
					if mode == "expired" {
						expectedStatus = "lost"
						require.ErrorIs(t, f.store.CompleteMaintenanceBatch(context.Background(), *x.claim, x.result, x.result.FailureCode, time.Now()), topic.ErrLeaseLost)
					} else if mode == "new_generation" || mode == "actor" {
						expectedStatus = "running"
					}
					require.Equal(t, expectedStatus, x.batchStatus(t))
					require.Equal(t, history, x.history(t))
					require.Equal(t, before, f.canonicalSnapshot(t))
					require.Equal(t, calls, x.calls.Load())
					if expectedStatus == "completed" {
						x.assertCompletedOutcome(t)
					}
					if mode == "revision" {
						if receiptMode == "reported" {
							state := revalidationQueue(t, f, x.claim.Sources[0])
							require.Equal(t, "organized", state.Status)
							require.Equal(t, x.result.AssessmentID, state.AssessmentID)
							require.Equal(t, x.claim.Revisions[topic.SourceKey(x.claim.Sources[0])]+1, state.Revision)
						} else {
							var after string
							require.NoError(t, f.admin.Raw(`SELECT to_jsonb(source)::text FROM topic_maintenance_sources AS source WHERE team_id=?::uuid AND source_id=?`, f.team, x.claim.Sources[0].ID).Row().Scan(&after))
							require.Equal(t, revisedSource, after)
						}
					}
					if mode == "actor" {
						other := maintenanceOtherTeam(t, f)
						for _, reader := range []struct {
							ctx     context.Context
							team    string
							visible int
						}{{f.actor(0, "member"), f.team, 1}, {f.actor(1, "member"), f.team, 1}, {other.actor(0, "manager"), other.team, 0}} {
							require.NoError(t, f.rls.WithTeamTx(reader.ctx, f.app, reader.team, func(tx *gorm.DB) error {
								var count int
								err := tx.Raw(`SELECT count(*) FROM topic_maintenance_batches WHERE team_id=?::uuid`, f.team).Row().Scan(&count)
								require.Equal(t, reader.visible, count)
								return err
							}))
						}
					}
				})
			}
		})
	}
}

func TestOntologyMaintenanceFinalizationRejectsMismatchedReceipt(t *testing.T) {
	for _, mode := range []string{"reported", "provider_response_invalid"} {
		t.Run(mode, func(t *testing.T) {
			x := newFinalizationFixture(t)
			x.stageOutcome(t, mode)
			var body []byte
			require.NoError(t, x.f.admin.Raw(`SELECT body FROM historical_organization_assessments WHERE operation_key=?`, "maintenance:"+x.claim.ID).Row().Scan(&body))
			receipt, err := decodeOrganization(body)
			require.NoError(t, err)
			claim := *x.claim
			claim.Sources = append([]topic.SourceHandle(nil), claim.Sources...)
			claim.Sources[0].Version++
			require.ErrorIs(t, validateMaintenanceReceipt(claim, receipt), topic.ErrInvalid)
			claim = *x.claim
			claim.Revisions = map[string]int64{}
			require.ErrorIs(t, validateMaintenanceReceipt(claim, receipt), topic.ErrInvalid)
			receipt.OperationKey = "different-batch"
			encoded, err := json.Marshal(receipt)
			require.NoError(t, err)
			decoded, err := decodeOrganization(encoded)
			require.NoError(t, err)
			require.ErrorIs(t, validateMaintenanceReceipt(*x.claim, decoded), topic.ErrInvalid)
		})
	}
}

// Finalization fills previously unknown disposition counts without changing
// window policy, call counts or previously reconciled usage.
func requireUnchangedMaintenanceUsage(t *testing.T, before, after *topic.MaintenanceWindow) {
	t.Helper()
	require.NotNil(t, before)
	require.NotNil(t, after)
	expected := *before
	expected.Stages = append([]topic.StageUsage(nil), before.Stages...)
	require.Len(t, after.Stages, len(before.Stages))
	for i, stage := range after.Stages {
		old := &expected.Stages[i]
		if old.Logical == nil {
			old.Logical = stage.Logical
		}
		if old.Held == nil {
			old.Held = stage.Held
		}
		if old.Skipped == nil {
			old.Skipped = stage.Skipped
		}
		if old.Failed == nil {
			old.Failed = stage.Failed
		}
	}
	require.Equal(t, expected, *after)
}
