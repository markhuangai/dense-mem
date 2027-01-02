//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	organization "github.com/markhuangai/dense-mem/internal/equivalence"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// waitForEquivalenceLockWaiters polls until at least want other backends of the
// fixture database wait on a heavyweight lock.
func waitForEquivalenceLockWaiters(t *testing.T, db *gorm.DB, want int) {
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

// holdEquivalenceLock runs statement in its own transaction on db and keeps the
// transaction open until the returned release function is called.
func holdEquivalenceLock(t *testing.T, db *gorm.DB, statement string, args ...any) func() {
	t.Helper()
	return holdEquivalenceLocks(t, db, func(tx *gorm.DB) error { return tx.Exec(statement, args...).Error })
}

func holdEquivalenceLocks(t *testing.T, db *gorm.DB, lock func(*gorm.DB) error) func() {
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

func groupRowLocked(t *testing.T, db *gorm.DB, statement string, args ...any) bool {
	t.Helper()
	err := db.Transaction(func(tx *gorm.DB) error { return tx.Exec(statement, args...).Error })
	if err == nil {
		return false
	}
	require.ErrorContains(t, err, "55P03")
	return true
}

func TestEquivalenceMaintenanceWindowFastPathTakesNoStateLock(t *testing.T) {
	f := newOrganizationFixture(t)
	ctx := t.Context()
	config := maintenanceSettings(t, f)
	window := maintenanceWindow(t, f, config)
	policy, err := config.EquivalenceMaintenanceRuntimeConfig(ctx)
	require.NoError(t, err)

	release := holdEquivalenceLocks(t, f.admin, func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT 1 FROM equivalence_maintenance_state WHERE singleton FOR UPDATE`).Error; err != nil {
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
	require.NotErrorIs(t, err, contract.ErrConflict)
	release()
	_, err = f.store.EnsureMaintenanceWindow(ctx, stale, time.Now().UTC())
	require.ErrorIs(t, err, contract.ErrConflict)
}

func TestEquivalenceMaintenanceAdmissionReportsRefusalReason(t *testing.T) {
	f := newOrganizationFixture(t)
	maintenanceEvidence(t, f, "Pending equivalence for admission refusal reasons.")
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	ctx := t.Context()
	turn, err := f.store.ClaimMaintenanceTurn(ctx, window.ID, time.Now().UTC(), 3*time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	for range 6 {
		require.NoError(t, f.store.discoverMaintenanceError(ctx, *turn, contract.MaintenancePageSize))
	}
	claim := func() (*contract.MaintenanceClaim, *contract.MaintenanceAdmission) {
		admission := &contract.MaintenanceAdmission{}
		bounded, cancel := context.WithTimeout(contract.WithMaintenanceAdmission(ctx, admission), 5*time.Second)
		defer cancel()
		claim, err := f.store.ClaimMaintenanceEquivalence(bounded, *turn, window.ID, time.Now().UTC())
		require.NoError(t, err)
		return claim, admission
	}

	release := holdEquivalenceLock(t, f.admin, `SELECT 1 FROM equivalence_maintenance_runs WHERE run_id=?::uuid FOR UPDATE`, turn.RunID)
	refused, admission := claim()
	release()
	require.Nil(t, refused)
	require.Equal(t, contract.MaintenanceAdmission{Reason: contract.MaintenanceRunUnavailable, Stage: "equivalence"}, *admission)

	release = holdEquivalenceLock(t, f.admin, `SELECT 1 FROM equivalence_maintenance_teams WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? FOR NO KEY UPDATE`,
		turn.TeamID, turn.SpaceID, turn.Generation)
	refused, admission = claim()
	release()
	require.Nil(t, refused)
	require.Equal(t, contract.MaintenanceAdmission{Reason: contract.MaintenanceTeamLocked, Stage: "equivalence"}, *admission)

	admitted, admission := claim()
	require.NotNil(t, admitted)
	require.Empty(t, admission.Reason)
}

// TestEquivalenceMaintenanceFinalizationTakesRunRowLast blocks finalization on the
// run row and verifies it already holds its batch, team and source rows.
func TestEquivalenceMaintenanceFinalizationTakesRunRowLast(t *testing.T) {
	f := newOrganizationFixture(t)
	maintenanceEvidence(t, f, "Pending equivalence finalized after its run lock wait.")
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	_, claim := maintenanceClaim(t, f, window)
	require.NotEmpty(t, claim.Sources)
	ctx := t.Context()

	release := holdEquivalenceLock(t, f.admin, `SELECT 1 FROM equivalence_maintenance_runs WHERE run_id=?::uuid FOR UPDATE`, claim.RunID)
	defer release()
	finished := make(chan error, 1)
	go func() {
		finished <- f.store.CompleteMaintenanceBatch(ctx, *claim, contract.OrganizationResult{}, "provider_unavailable", time.Now().UTC())
	}()
	waitForEquivalenceLockWaiters(t, f.admin, 1)
	require.True(t, groupRowLocked(t, f.admin, `SELECT 1 FROM equivalence_maintenance_teams WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? FOR NO KEY UPDATE NOWAIT`,
		claim.TeamID, claim.SpaceID, claim.Generation), "the team row must be locked before the run row")
	require.True(t, groupRowLocked(t, f.admin, `SELECT 1 FROM equivalence_maintenance_batches WHERE batch_id=?::uuid FOR UPDATE NOWAIT`, claim.ID))
	source := claim.Sources[0]
	require.True(t, groupRowLocked(t, f.admin, `SELECT 1 FROM equivalence_maintenance_sources WHERE team_id=?::uuid AND source_kind=? AND source_id=? FOR UPDATE NOWAIT`,
		claim.TeamID, source.Kind, source.ID), "source rows must be updated before the run row")
	release()
	require.NoError(t, <-finished)
	var status string
	require.NoError(t, f.admin.Raw(`SELECT status FROM equivalence_maintenance_batches WHERE batch_id=?::uuid`, claim.ID).Row().Scan(&status))
	require.Equal(t, "completed", status)
}
func TestEquivalenceMaintenanceLockWaitLogged(t *testing.T) {
	f := newOrganizationFixture(t)
	maintenanceEvidence(t, f, "Pending equivalence that waits for its team row.")
	window := maintenanceWindow(t, f, maintenanceSettings(t, f))
	_, claim := maintenanceClaim(t, f, window)
	var output bytes.Buffer
	metrics := observability.NewPrometheusMetrics()
	f.store.WithLockWaitObserver(organization.MaintenanceLockWaits(slog.New(slog.NewJSONHandler(&output, &slog.HandlerOptions{Level: slog.LevelInfo})), metrics))

	release := holdEquivalenceLock(t, f.admin, `SELECT 1 FROM equivalence_maintenance_teams WHERE team_id=?::uuid AND shared_space_id=?::uuid AND space_generation=? FOR NO KEY UPDATE`,
		claim.TeamID, claim.SpaceID, claim.Generation)
	defer release()
	finished := make(chan error, 1)
	go func() {
		finished <- f.store.CompleteMaintenanceBatch(t.Context(), *claim, contract.OrganizationResult{}, "provider_unavailable", time.Now().UTC())
	}()
	waitForEquivalenceLockWaiters(t, f.admin, 1)
	time.Sleep(1500 * time.Millisecond)
	release()
	require.NoError(t, <-finished)

	var events []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(output.Bytes()), []byte("\n")) {
		var fields map[string]any
		require.NoError(t, json.Unmarshal(line, &fields))
		if fields["msg"] == "equivalence maintenance lock wait" {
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
	require.Equal(t, "equivalence", event["stage"])
	require.Contains(t, event["phase"], "completeMaintenanceBatch")

	scrape := httptest.NewRecorder()
	metrics.Handler().ServeHTTP(scrape, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Contains(t, strings.Split(scrape.Body.String(), "\n"), `densemem_equivalence_maintenance_slow_lock_wait_seconds_count{lock="team"} 1`)
	require.Contains(t, strings.Split(scrape.Body.String(), "\n"), `densemem_equivalence_maintenance_slow_lock_wait_seconds_bucket{lock="team",le="1"} 0`)
}
