//go:build integration

package postgres

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/cmd/internal/demo/service"
	accesspg "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/audit"
	auditpg "github.com/markhuangai/dense-mem/internal/audit/postgres"
	"github.com/markhuangai/dense-mem/internal/observability"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	access "github.com/markhuangai/dense-mem/internal/service/access"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

type issuanceQuota struct{ service.CounterStore }

func (issuanceQuota) IncrWithExpire(context.Context, string, int64) (int64, error) { return 1, nil }

func TestDemoTrialLifecycle(t *testing.T) {
	db := openDemoCleanupDatabase(t)
	ctx := t.Context()
	rls := storage.NewRLS()
	repo := NewRepository(db, rls)
	writer := audit.New(auditpg.NewStore(db))
	teams := access.NewTeamService(accesspg.NewTeamRepository(db, rls), writer, nil)
	keys := access.NewCredentialService(accesspg.NewCredentialRepository(db, rls, nil), teams, writer, nil)
	eraser := privacy.NewStore(db, rls)
	cleaner := func() *service.Cleaner {
		return service.NewCleaner(repo, teams, eraser, observability.NewConsoleWithHandler(nil), time.Hour)
	}
	trial := func(t *testing.T, deadline time.Time) uuid.UUID {
		t.Helper()
		team, err := teams.CreateTrial(ctx, access.CreateTeamRequest{Name: uuid.NewString()}, deadline, "")
		require.NoError(t, err)
		return team.ID
	}
	past := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	future := past.Add(24 * time.Hour)
	state := func(t *testing.T, id uuid.UUID) string {
		t.Helper()
		var status string
		require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			return tx.Raw("SELECT status FROM demo_trials WHERE team_id=?", id).Row().Scan(&status)
		}))
		return status
	}
	t.Run("issuance", func(t *testing.T) {
		// Inject a registration error at the end of team creation.
		require.NoError(t, db.Exec("ALTER TABLE demo_trials ADD CONSTRAINT reject_fixture CHECK (false)").Error)
		_, err := teams.CreateTrial(ctx, access.CreateTeamRequest{Name: "must-rollback"}, future, "")
		require.Error(t, err)
		require.NoError(t, db.Exec("ALTER TABLE demo_trials DROP CONSTRAINT reject_fixture").Error)
		var count int
		require.NoError(t, db.Raw("SELECT count(*) FROM teams WHERE name='must-rollback'").Row().Scan(&count))
		require.Zero(t, count)
		require.NoError(t, db.Exec("ALTER TABLE credentials ADD CONSTRAINT reject_key CHECK (false)").Error)
		issuer := service.NewProvisioner(teams, keys, issuanceQuota{}, service.DefaultQuotas())
		_, err = issuer.Provision(ctx, service.ProvisionOptions{ClientIP: "192.0.2.1"})
		require.ErrorContains(t, err, "reject_key")
		require.NoError(t, db.Exec("ALTER TABLE credentials DROP CONSTRAINT reject_key").Error)
		require.NoError(t, db.Raw(`SELECT count(*) FROM teams t JOIN demo_trials d ON t.id=d.team_id
    WHERE t.status='deleted' AND d.status='pending' AND NOT EXISTS(SELECT FROM credentials WHERE team_id=t.id)`).Row().Scan(&count))
		require.Equal(t, 1, count, "failed issuance commits revocation and keeps the cleanup registration")
		id := trial(t, future)
		req := access.CreateCredentialRequest{Name: "trial", Role: access.CredentialRoleMember, Scopes: access.StandardCredentialScopes(), ExpiresAt: &future}
		key, _, err := keys.CreateCredential(ctx, id, req, nil, "demo", "", "demo-provision")
		require.NoError(t, err)
		require.True(t, key.ExpiresAt.Equal(future))
		require.Error(t, db.Exec("UPDATE credentials SET expires_at=NULL WHERE team_id=?", id).Error)
		require.Error(t, db.Exec("UPDATE credentials SET expires_at=? WHERE team_id=?", future.Add(time.Second), id).Error)
		require.Error(t, db.Exec("UPDATE demo_trials SET expires_at=? WHERE team_id=?", past, id).Error)
		require.Error(t, eraser.EraseTrial(ctx, id))
		require.Equal(t, "pending", state(t, id))
		stale := trial(t, past)
		_, _, err = keys.CreateCredential(ctx, stale, req, nil, "demo", "", "demo-provision")
		require.Error(t, err)
		require.NoError(t, cleaner().PurgeExpired(ctx))
		require.Equal(t, "completed", state(t, stale))
		require.Equal(t, "pending", state(t, id))

		// Recreate the previous writer with its second-precision metadata and
		// immutable issuance audits. Release access only, leave history alone.
		req.ExpiresAt = &past
		var last uuid.UUID
		for range 11 {
			old, err := teams.Create(ctx, access.CreateTeamRequest{Name: "old-demo-" + uuid.NewString(), Config: map[string]any{"demo": true}, Metadata: map[string]any{
				"demo": true, "demo_expires_at": past.Format(time.RFC3339),
			}}, nil, "demo", "", "demo-provision")
			require.NoError(t, err)
			_, _, err = keys.CreateCredential(ctx, old.ID, req, nil, "demo", "", "demo-provision")
			require.NoError(t, err)
			if old.ID.String() > last.String() {
				last = old.ID
			}
		}
		// Force all ten rows on the first page to fail revocation. The next
		// pass must reach the eleventh even while those failures persist.
		require.NoError(t, db.Exec("ALTER TABLE teams ADD CONSTRAINT stuck_legacy CHECK (name NOT LIKE 'old-demo-%' OR status<>'deleted' OR id='"+last.String()+"')").Error)
		var output bytes.Buffer
		worker := service.NewCleaner(repo, teams, eraser, observability.NewConsoleWithHandler(slog.NewJSONHandler(&output, nil)), 10*time.Minute)
		require.Error(t, worker.PurgeExpired(ctx))
		require.Contains(t, output.String(), `"retry_after_seconds":600`)
		require.Error(t, worker.PurgeExpired(ctx))
		require.NoError(t, db.Raw("SELECT count(*) FROM teams WHERE id=? AND status='deleted'", last).Row().Scan(&count))
		require.Equal(t, 1, count)
		require.NoError(t, db.Exec("ALTER TABLE teams DROP CONSTRAINT stuck_legacy").Error)
		require.NoError(t, worker.PurgeExpired(ctx))
		require.NoError(t, db.Raw(`SELECT count(*) FROM teams t JOIN credentials c ON t.id=c.team_id
     WHERE t.name LIKE 'old-demo-%' AND t.status='deleted' AND c.status='revoked'
      AND NOT EXISTS(SELECT FROM demo_trials WHERE team_id=t.id)`).Row().Scan(&count))
		require.Equal(t, 11, count)
	})
	t.Run("restart", func(t *testing.T) {
		id := trial(t, past)
		require.NoError(t, teams.Delete(ctx, id, nil, "demo_cleanup", "", "demo-cleanup"))
		require.Equal(t, "pending", state(t, id))
		for range 2 {
			require.NoError(t, cleaner().PurgeExpired(ctx))
		}
		require.Equal(t, "completed", state(t, id))
		var receipts int
		require.NoError(t, db.Raw("SELECT count(*) FROM audit_log WHERE team_id=? AND operation='ERASE'", id).Row().Scan(&receipts))
		require.Equal(t, 1, receipts)
	})
	t.Run("retries", func(t *testing.T) {
		a, b := trial(t, past), trial(t, past)
		require.NoError(t, db.Exec("ALTER TABLE demo_trials ADD CONSTRAINT fail_one CHECK (status<>'completed' OR team_id<>'"+a.String()+"')").Error)
		runCtx, stop := context.WithCancel(ctx)
		worker := service.NewCleaner(repo, teams, eraser, observability.NewConsoleWithHandler(nil), 50*time.Millisecond)
		done := make(chan error, 1)
		go func() { done <- worker.Run(runCtx) }()
		defer func() {
			stop()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Error("cleanup did not stop")
			}
		}()
		var due time.Time
		require.Eventually(t, func() bool {
			return db.Raw(`SELECT next_check_at FROM demo_trials WHERE team_id=? AND status='failed' AND next_check_at>clock_timestamp()
     AND EXISTS(SELECT FROM demo_trials WHERE team_id=? AND status='completed')`, a, b).Row().Scan(&due) == nil
		}, 10*time.Second, 20*time.Millisecond)
		require.NoError(t, db.Exec("ALTER TABLE demo_trials DROP CONSTRAINT fail_one").Error)
		// Only the ticker may recover this trial. Preserve the persisted delay.
		require.Eventually(t, func() bool {
			var completed time.Time
			return db.Raw("SELECT completed_at FROM demo_trials WHERE team_id=? AND status='completed'", a).Row().Scan(&completed) == nil && !completed.Before(due)
		}, 10*time.Second, 50*time.Millisecond)
	})
	t.Run("workers", func(t *testing.T) {
		id := trial(t, past)
		done := make(chan error, 2)
		for range 2 {
			go func() { done <- cleaner().PurgeExpired(ctx) }()
		}
		for range 2 {
			require.NoError(t, <-done)
		}
		require.Equal(t, "completed", state(t, id))
		// A full page of deferred trials cannot monopolize the next selection.
		require.NoError(t, db.Exec("INSERT INTO teams(name) SELECT 'page-'||i FROM generate_series(1,101) i").Error)
		require.NoError(t, db.Exec(`INSERT INTO demo_trials(team_id,expires_at,next_check_at)
      SELECT id,$1,$1 FROM teams WHERE name LIKE 'page-%'`, past).Error)
		page, err := repo.DueTrials(ctx, 101)
		require.NoError(t, err)
		require.Len(t, page, 100)
		for _, row := range page {
			done, err := repo.Reschedule(ctx, row, "held", "legal_hold", time.Hour)
			require.NoError(t, err)
			require.False(t, done)
		}
		next, err := repo.DueTrials(ctx, 100)
		require.NoError(t, err)
		require.Len(t, next, 1)
		require.NotContains(t, page, next[0])
	})
}
