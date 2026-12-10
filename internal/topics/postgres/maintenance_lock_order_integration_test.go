//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	searchmaintenance "github.com/markhuangai/dense-mem/internal/search/maintenance"
	searchpostgres "github.com/markhuangai/dense-mem/internal/search/postgres"
	semantic "github.com/markhuangai/dense-mem/internal/semanticwrite/contract"
	organization "github.com/markhuangai/dense-mem/internal/topics"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// waitForTopicLockWaiters polls until at least want other backends of the
// fixture database wait on a heavyweight lock.
func waitForTopicLockWaiters(t *testing.T, db *gorm.DB, want int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var waiting int
		require.NoError(t, db.Raw(`SELECT count(*) FROM pg_stat_activity
			WHERE datname=current_database() AND pid<>pg_backend_pid() AND wait_event_type='Lock'`).Row().Scan(&waiting))
		if waiting >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected %d lock waiters, saw %d", want, waiting)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// holdTopicLock runs statement in its own transaction on db and keeps the
// transaction open until the returned release function is called.
func holdTopicLock(t *testing.T, db *gorm.DB, statement string, args ...any) func() {
	t.Helper()
	return holdTopicLocks(t, db, func(tx *gorm.DB) error { return tx.Exec(statement, args...).Error })
}

func holdTopicLocks(t *testing.T, db *gorm.DB, lock func(*gorm.DB) error) func() {
	t.Helper()
	locked, release, done := make(chan error, 1), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- db.Transaction(func(tx *gorm.DB) error {
			err := lock(tx)
			locked <- err
			if err == nil {
				<-release
			}
			return err
		})
	}()
	require.NoError(t, <-locked)
	released := false
	return func() {
		if !released {
			released = true
			close(release)
			require.NoError(t, <-done)
		}
	}
}

func topicRowLocked(t *testing.T, db *gorm.DB, statement string, args ...any) bool {
	t.Helper()
	err := db.Transaction(func(tx *gorm.DB) error { return tx.Exec(statement, args...).Error })
	if err == nil {
		return false
	}
	require.ErrorContains(t, err, "55P03")
	return true
}

func TestTopicMaintenanceWindowFastPathTakesNoStateLock(t *testing.T) {
	f := newOrganizationFixture(t)
	ctx := t.Context()
	config := maintenanceSettings(t, f)
	window := maintenanceWindow(t, f, config)
	policy, err := config.TopicMaintenanceRuntimeConfig(ctx)
	require.NoError(t, err)

	release := holdTopicLocks(t, f.admin, func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT 1 FROM topic_maintenance_state WHERE singleton FOR UPDATE`).Error; err != nil {
			return err
		}
		return tx.Exec(`SELECT 1 FROM app_config WHERE key=? FOR UPDATE`, domain.AppConfigUpdateTimeKey).Error
	})
	defer release()
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	current, err := f.store.EnsureMaintenanceWindow(bounded, policy, time.Now().UTC())
	cancel()
	require.NoError(t, err, "a current window must be returned without the state or settings locks")
	require.Equal(t, window.ID, current.ID)

	stale := policy
	stale.SettingsVersion = "stale-settings-version"
	blocked, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	_, err = f.store.EnsureMaintenanceWindow(blocked, stale, time.Now().UTC())
	cancel()
	require.Error(t, err, "a settings-version mismatch must take the locked path and wait for the state lock")
	require.NotErrorIs(t, err, topic.ErrConflict)
	release()
	_, err = f.store.EnsureMaintenanceWindow(ctx, stale, time.Now().UTC())
	require.ErrorIs(t, err, topic.ErrConflict)
}

func TestTopicMaintenanceAdmissionReportsRefusalReason(t *testing.T) {
	f := newOrganizationFixture(t)
	maintenanceEvidence(t, f, "Pending assignment for admission refusal reasons.")
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	ctx := t.Context()
	turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now().UTC(), 3*time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	for range 6 {
		require.NoError(t, f.store.discoverMaintenanceError(ctx, *turn, topic.MaintenancePageSize))
	}
	claim := func() (*topic.MaintenanceClaim, *topic.MaintenanceAdmission) {
		admission := &topic.MaintenanceAdmission{}
		bounded, cancel := context.WithTimeout(topic.WithMaintenanceAdmission(ctx, admission), 5*time.Second)
		defer cancel()
		claim, err := f.store.ClaimMaintenanceBatch(bounded, *turn, window.ID, time.Now().UTC())
		require.NoError(t, err)
		return claim, admission
	}

	release := holdTopicLock(t, f.admin, `SELECT 1 FROM topic_maintenance_runs WHERE run_id=?::uuid FOR UPDATE`, turn.RunID)
	refused, admission := claim()
	release()
	require.Nil(t, refused)
	require.Equal(t, topic.MaintenanceAdmission{Reason: topic.MaintenanceRunUnavailable, Stage: "assignment"}, *admission)

	release = holdTopicLock(t, f.admin, `SELECT 1 FROM topic_maintenance_teams WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? FOR NO KEY UPDATE`,
		turn.TeamID, turn.SpaceID, turn.Generation)
	refused, admission = claim()
	release()
	require.Nil(t, refused)
	require.Equal(t, topic.MaintenanceAdmission{Reason: topic.MaintenanceTeamLocked, Stage: "assignment"}, *admission)

	admitted, admission := claim()
	require.NotNil(t, admitted)
	require.Empty(t, admission.Reason)
}

// TestTopicMaintenanceFinalizationTakesRunRowLast blocks finalization on the
// run row and verifies it already holds its batch, team and source rows.
func TestTopicMaintenanceFinalizationTakesRunRowLast(t *testing.T) {
	f := newOrganizationFixture(t)
	maintenanceEvidence(t, f, "Pending assignment finalized after its run lock wait.")
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	_, claim := maintenanceClaim(t, f, window)
	require.NotEmpty(t, claim.Sources)
	ctx := t.Context()

	release := holdTopicLock(t, f.admin, `SELECT 1 FROM topic_maintenance_runs WHERE run_id=?::uuid FOR UPDATE`, claim.RunID)
	defer release()
	finished := make(chan error, 1)
	go func() {
		finished <- f.store.CompleteMaintenanceBatch(ctx, *claim, topic.OrganizationResult{}, "provider_unavailable", time.Now().UTC())
	}()
	waitForTopicLockWaiters(t, f.admin, 1)
	require.True(t, topicRowLocked(t, f.admin, `SELECT 1 FROM topic_maintenance_teams WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? FOR NO KEY UPDATE NOWAIT`,
		claim.TeamID, claim.SpaceID, claim.Generation), "the team row must be locked before the run row")
	require.True(t, topicRowLocked(t, f.admin, `SELECT 1 FROM topic_maintenance_batches WHERE batch_id=?::uuid FOR UPDATE NOWAIT`, claim.ID))
	source := claim.Sources[0]
	require.True(t, topicRowLocked(t, f.admin, `SELECT 1 FROM topic_maintenance_sources WHERE team_id=?::uuid AND source_kind=? AND source_id=? FOR UPDATE NOWAIT`,
		claim.TeamID, source.Kind, source.ID), "source rows must be updated before the run row")
	release()
	require.NoError(t, <-finished)
	var status string
	require.NoError(t, f.admin.Raw(`SELECT status FROM topic_maintenance_batches WHERE batch_id=?::uuid`, claim.ID).Row().Scan(&status))
	require.Equal(t, "completed", status)
}

// TestTopicMaintenanceEmbeddingCompletionAndFinalizationNoDeadlock pauses
// finalization between its team and run locks, then completes an embedding
// batch for the same turn. Both take the team row before the run row, so the
// embedding waits for finalization instead of holding the run row against it.
func TestTopicMaintenanceEmbeddingCompletionAndFinalizationNoDeadlock(t *testing.T) {
	f := newOrganizationFixture(t)
	ctx := t.Context()
	_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
	require.NoError(t, err)
	revalidationPublish(t, f, topic.Change{Record: testTopic("deadlock-first")}, topic.Change{Record: testTopic("deadlock-second")})
	maintenanceEvidence(t, f, "Pending assignment finalized beside an embedding batch.")
	window := maintenanceWindow(t, f, concurrencyConfig(t, f, 2, 2))
	// Admitting the assignment batch releases its turn, so the embedding
	// batch runs on a second turn of the same team.
	_, claim := maintenanceClaim(t, f, window)
	require.NotEmpty(t, claim.Sources)
	turn, err := f.store.ClaimMaintenanceTurn(topic.WithTopicEmbeddingStage(ctx), window.ID, time.Now().UTC(), 3*time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	require.Equal(t, claim.TeamID, turn.TeamID)
	batch, err := f.store.ReadTopicEmbeddingBatch(ctx, *turn)
	require.NoError(t, err)
	require.NotNil(t, batch)
	result := semantic.Result{Fence: batch.Fence, Model: batch.Fence.Model}
	for _, item := range batch.Topics {
		result.Embeddings = append(result.Embeddings, semantic.Embedding{DocumentHash: fmt.Sprintf("%s@%d", item.ID, item.Version), Vector: []float32{1, 0, 0}})
	}

	source := claim.Sources[0]
	release := holdTopicLock(t, f.admin, `SELECT 1 FROM topic_maintenance_sources WHERE team_id=?::uuid AND source_kind=? AND source_id=? FOR UPDATE`,
		claim.TeamID, source.Kind, source.ID)
	defer release()
	finalized := make(chan error, 1)
	go func() {
		finalized <- f.store.CompleteMaintenanceBatch(ctx, *claim, topic.OrganizationResult{}, "provider_unavailable", time.Now().UTC())
	}()
	waitForTopicLockWaiters(t, f.admin, 1)
	embedded := make(chan error, 1)
	go func() {
		_, err := f.store.CompleteTopicEmbeddingBatch(ctx, *turn, *batch, result)
		embedded <- err
	}()
	waitForTopicLockWaiters(t, f.admin, 2)
	release()
	require.NoError(t, <-finalized)
	require.NoError(t, <-embedded)
	var stored int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM topic_embeddings WHERE team_id=?::uuid`, f.team).Row().Scan(&stored))
	require.Equal(t, len(batch.Topics), stored)
}

func TestTopicMaintenanceLockWaitLogged(t *testing.T) {
	f := newOrganizationFixture(t)
	maintenanceEvidence(t, f, "Pending assignment that waits for its team row.")
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	_, claim := maintenanceClaim(t, f, window)
	var output bytes.Buffer
	metrics := observability.NewPrometheusMetrics()
	f.store.WithLockWaitObserver(organization.MaintenanceLockWaits(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})), metrics))

	release := holdTopicLock(t, f.admin, `SELECT 1 FROM topic_maintenance_teams WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? FOR NO KEY UPDATE`,
		claim.TeamID, claim.SpaceID, claim.Generation)
	defer release()
	finished := make(chan error, 1)
	go func() {
		finished <- f.store.CompleteMaintenanceBatch(t.Context(), *claim, topic.OrganizationResult{}, "provider_unavailable", time.Now().UTC())
	}()
	waitForTopicLockWaiters(t, f.admin, 1)
	time.Sleep(1500 * time.Millisecond)
	release()
	require.NoError(t, <-finished)

	var events []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n")) {
		var fields map[string]any
		require.NoError(t, json.Unmarshal(line, &fields))
		if fields["msg"] == "topic maintenance lock wait" {
			events = append(events, fields)
		}
	}
	require.Len(t, events, 1, output.String())
	event := events[0]
	require.Equal(t, "INFO", event["level"])
	require.Equal(t, "team", event["lock"])
	require.GreaterOrEqual(t, event["wait_ms"].(float64), float64(1000))
	require.Less(t, event["wait_ms"].(float64), float64(10000))
	require.Equal(t, claim.TeamID, event["team_id"])
	require.Equal(t, claim.RunID, event["run_id"])
	require.Equal(t, claim.ID, event["batch_id"])
	require.Equal(t, "assignment", event["stage"])
	require.Contains(t, event["phase"], "completeMaintenanceBatch")

	scrape := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Contains(t, strings.Split(scrape.Body.String(), "\n"), `densemem_topic_maintenance_slow_lock_wait_seconds_count{lock="team"} 1`)
	require.Contains(t, strings.Split(scrape.Body.String(), "\n"), `densemem_topic_maintenance_slow_lock_wait_seconds_bucket{lock="team",le="1"} 0`)
}

// copyMaintenanceBatch inserts a running batch that copies source's scope
// with its own kind, revisions and lease, standing in for a newer or a
// different kind of batch.
func copyMaintenanceBatch(t *testing.T, f *ontologyFixture, source *topic.MaintenanceClaim, kind string, revisions map[string]int64, leaseUntil time.Time) string {
	t.Helper()
	encoded, err := json.Marshal(revisions)
	require.NoError(t, err)
	id := uuid.NewString()
	require.NoError(t, f.rls.WithSystemTx(t.Context(), f.admin, func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO topic_maintenance_batches(batch_id,run_id,window_id,team_id,shared_space_id,space_generation,lease_token,lease_until,sources,revisions,created_at,batch_kind,status)
			SELECT ?::uuid,run_id,window_id,team_id,shared_space_id,space_generation,lease_token,?,'[]'::jsonb,?::jsonb,created_at,?,'running'
			FROM topic_maintenance_batches WHERE batch_id=?::uuid`, id, leaseUntil, string(encoded), kind, source.ID).Error
	}))
	return id
}

type leasedRow struct {
	TopicID string
	BatchID *string
	Until   *time.Time
	Xmin    string
}

func leasedRows(t *testing.T, f *ontologyFixture, table, batchColumn, untilColumn string) map[string]leasedRow {
	t.Helper()
	var rows []leasedRow
	require.NoError(t, f.admin.Raw(fmt.Sprintf(`SELECT topic_id::text AS topic_id,%s::text AS batch_id,%s AS until,xmin::text AS xmin FROM %s WHERE team_id=?::uuid`,
		batchColumn, untilColumn, table), f.team).Scan(&rows).Error)
	byTopic := map[string]leasedRow{}
	for _, row := range rows {
		byTopic[row.TopicID] = row
	}
	return byTopic
}

// assertScopedLeaseWrites renews, re-renews and expires a claim whose last
// Topic was re-leased by a newer batch, together with an expired assignment
// batch keyed by evidence. Only the claim's own rows change, an unchanged
// lease is not rewritten, and the newer batch keeps its lease.
func assertScopedLeaseWrites(t *testing.T, f *ontologyFixture, claim *topic.MaintenanceClaim, table, batchColumn, untilColumn string) {
	t.Helper()
	ctx := t.Context()
	topicIDs := claimTopicIDs(*claim)
	require.GreaterOrEqual(t, len(topicIDs), 2)
	reLeased := topicIDs[len(topicIDs)-1]
	newerUntil := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Microsecond)
	newer := copyMaintenanceBatch(t, f, claim, claim.Kind, map[string]int64{reLeased: claim.Revisions[reLeased]}, newerUntil)
	require.NoError(t, f.rls.WithSystemTx(ctx, f.admin, func(tx *gorm.DB) error {
		return tx.Exec(fmt.Sprintf(`UPDATE %s SET %s=?::uuid,%s=? WHERE team_id=?::uuid AND topic_id=?::uuid`, table, batchColumn, untilColumn),
			newer, newerUntil, f.team, reLeased).Error
	}))

	claim.AttemptLease = 30 * time.Minute
	now := time.Now().UTC()
	require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, *claim, uuid.NewString(), 1, 1000, 500, now))
	var batchUntil time.Time
	require.NoError(t, f.admin.Raw(`SELECT lease_until FROM topic_maintenance_batches WHERE batch_id=?::uuid`, claim.ID).Row().Scan(&batchUntil))
	renewed := leasedRows(t, f, table, batchColumn, untilColumn)
	for _, id := range topicIDs[:len(topicIDs)-1] {
		require.Equal(t, claim.ID, *renewed[id].BatchID)
		require.True(t, renewed[id].Until.Equal(batchUntil), "renewal must extend the claim's own rows")
	}
	require.Equal(t, newer, *renewed[reLeased].BatchID)
	require.True(t, renewed[reLeased].Until.Equal(newerUntil), "renewal must not touch a row a newer batch leased")

	require.NoError(t, f.store.AdmitMaintenanceAttempt(ctx, *claim, uuid.NewString(), 1, 1000, 500, now))
	unchanged := leasedRows(t, f, table, batchColumn, untilColumn)
	for _, id := range topicIDs {
		require.Equal(t, renewed[id].Xmin, unchanged[id].Xmin, "an unchanged lease must not be rewritten")
	}

	copyMaintenanceBatch(t, f, claim, "assignment", map[string]int64{"evidence:" + uuid.NewString(): 1}, now.Add(-time.Minute))
	require.NoError(t, f.store.expireOverdueMaintenanceBatches(ctx, batchUntil.Add(time.Minute)))
	expired := leasedRows(t, f, table, batchColumn, untilColumn)
	for _, id := range topicIDs[:len(topicIDs)-1] {
		require.Nil(t, expired[id].BatchID, "expiry must release the expired batch's rows")
		require.Nil(t, expired[id].Until)
	}
	require.Equal(t, newer, *expired[reLeased].BatchID)
	require.True(t, expired[reLeased].Until.Equal(newerUntil), "expiry must keep a lease a newer batch holds")
}

func TestCommunityLeaseRenewalScopedRows(t *testing.T) {
	ctx := t.Context()
	f := newOrganizationFixture(t)
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	_, err := f.store.PublishManager(f.actor(0, "manager"), f.team, testPublication("community-lease-scope", 0,
		topic.Change{Record: testTopic("lease-first")}, topic.Change{Record: testTopic("lease-second")}, topic.Change{Record: testTopic("lease-third")}))
	require.NoError(t, err)
	turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now(), 3*time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	inputs, claim, err := f.store.ClaimCommunities(ctx, *turn, window.ID, time.Now())
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.Len(t, inputs, 3)
	require.Equal(t, "community", claim.Kind)
	assertScopedLeaseWrites(t, f, claim, "topic_maintenance_community_work", "lease_batch_id", "lease_until")
}

func TestConsolidationLeaseRenewalScopedRows(t *testing.T) {
	ctx := t.Context()
	f := newOrganizationFixture(t)
	_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
	require.NoError(t, err)
	var records []topic.Change
	for _, key := range []string{"consolidation-lease-first", "consolidation-lease-second", "consolidation-lease-third"} {
		records = append(records, topic.Change{Record: testTopic(key)})
	}
	revalidationPublish(t, f, records...)
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	turn, err := f.store.ClaimMaintenanceTurn(topic.WithTopicEmbeddingStage(ctx), window.ID, time.Now().UTC(), 3*time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	batch, err := f.store.ReadTopicEmbeddingBatch(ctx, *turn)
	require.NoError(t, err)
	require.Len(t, batch.Topics, len(records))
	result := semantic.Result{Fence: batch.Fence, Model: batch.Fence.Model}
	for _, item := range batch.Topics {
		result.Embeddings = append(result.Embeddings, semantic.Embedding{DocumentHash: fmt.Sprintf("%s@%d", item.ID, item.Version), Vector: []float32{1, 0, 0}})
	}
	_, err = f.store.CompleteTopicEmbeddingBatch(ctx, *turn, *batch, result)
	require.NoError(t, err)
	pairs, claim, err := f.store.ClaimTopicConsolidation(ctx, *turn, window.ID, time.Now().UTC())
	require.NoError(t, err)
	require.NotEmpty(t, pairs)
	require.NotNil(t, claim)
	require.Equal(t, "consolidation", claim.Kind)
	assertScopedLeaseWrites(t, f, claim, "topic_embeddings", "consolidation_batch_id", "consolidation_lease_until")
}

// TestTopicMaintenanceFailedCommunityFinalizationRacesEmbeddingCompletion
// pauses a failed community finalization, which takes no team lock, on its
// community work row while an embedding batch for Topics without a vector
// runs on a second turn of the same team at team concurrency 2. Once released,
// both commit; neither may deadlock against the other.
func TestTopicMaintenanceFailedCommunityFinalizationRacesEmbeddingCompletion(t *testing.T) {
	f := newOrganizationFixture(t)
	ctx := t.Context()
	_, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(ctx, searchmaintenance.EnsureActiveSearchContractInput{Model: "fixture-embedding", Dimensions: 3})
	require.NoError(t, err)
	_, err = f.store.PublishManager(f.actor(0, "manager"), f.team, testPublication("community-embedding-race", 0,
		topic.Change{Record: testTopic("race-community-first")}, topic.Change{Record: testTopic("race-community-second")}))
	require.NoError(t, err)
	window := maintenanceWindow(t, f, concurrencyConfig(t, f, 2, 2))
	communityTurn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now().UTC(), 3*time.Minute)
	require.NoError(t, err)
	require.NotNil(t, communityTurn)
	input, claim, err := f.store.ClaimCommunity(ctx, *communityTurn, window.ID, time.Now().UTC())
	require.NoError(t, err)
	require.NotNil(t, input)
	require.NotNil(t, claim)
	embeddingTurn, err := f.store.ClaimMaintenanceTurn(topic.WithTopicEmbeddingStage(ctx), window.ID, time.Now().UTC(), 3*time.Minute)
	require.NoError(t, err)
	require.NotNil(t, embeddingTurn)
	require.Equal(t, claim.TeamID, embeddingTurn.TeamID)
	batch, err := f.store.ReadTopicEmbeddingBatch(ctx, *embeddingTurn)
	require.NoError(t, err)
	require.NotNil(t, batch, "the published Topics have no vector yet")
	result := semantic.Result{Fence: batch.Fence, Model: batch.Fence.Model}
	for _, item := range batch.Topics {
		result.Embeddings = append(result.Embeddings, semantic.Embedding{DocumentHash: fmt.Sprintf("%s@%d", item.ID, item.Version), Vector: []float32{0, 1, 0}})
	}

	release := holdTopicLock(t, f.admin, `SELECT 1 FROM topic_maintenance_community_work WHERE team_id=?::uuid AND topic_id=?::uuid FOR UPDATE`,
		claim.TeamID, input.Topic.ID)
	defer release()
	finalized := make(chan error, 1)
	go func() {
		finalized <- f.store.CompleteCommunity(ctx, *claim, *input, topic.CommunityOutcome{
			InputHash: "sha256:race-failed", Method: "generation", Status: "failed"}, "provider_unavailable", time.Now().UTC())
	}()
	waitForTopicLockWaiters(t, f.admin, 1)
	embedded := make(chan error, 1)
	go func() {
		_, err := f.store.CompleteTopicEmbeddingBatch(ctx, *embeddingTurn, *batch, result)
		embedded <- err
	}()
	// The embedding may queue behind the paused finalization; once released,
	// both must commit, and a lock cycle would surface here as 40P01.
	time.Sleep(time.Second)
	release()
	require.NoError(t, <-finalized)
	require.NoError(t, <-embedded)
	var status string
	require.NoError(t, f.admin.Raw(`SELECT status FROM topic_maintenance_batches WHERE batch_id=?::uuid`, claim.ID).Row().Scan(&status))
	require.Equal(t, "completed", status)
}
