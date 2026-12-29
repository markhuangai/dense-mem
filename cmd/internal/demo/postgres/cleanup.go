package postgres

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/cmd/internal/demo/service"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"gorm.io/gorm"
)

type Repository struct {
	db  *gorm.DB
	rls storagepostgres.RLSHelper
	// Scheduling only. The database rechecks old issuance evidence every pass.
	legacyAfter atomic.Pointer[uuid.UUID]
}

func NewRepository(db *gorm.DB, rls storagepostgres.RLSHelper) *Repository {
	return &Repository{db: db, rls: rls}
}

// Metadata alone is mutable. An unregistered trial may only be revoked,
// never erased, and only with a consistent pair of original issuance audits.
// Compare RFC3339 audit times at their original precision, then use the exact
// credential deadline. Never cast untrusted JSON to timestamps.
const legacyDue = `
 SELECT t.id,false AS revoked,true AS legacy,0 AS attempts,NULL::timestamptz AS due,
   CASE WHEN t.id > ?::uuid THEN 0 ELSE 1 END AS queue
 FROM teams t JOIN credentials c ON c.team_id=t.id
 JOIN team_memberships m ON m.team_id=t.id AND m.actor_identity_id=c.actor_identity_id
 WHERE t.deleted_at IS NULL AND t.status='active' AND NOT t.directory_managed
 AND t.metadata @> '{"demo":true}' AND t.config @> '{"demo":true}'
 AND c.kind='api_key' AND c.expires_at<=statement_timestamp()
 AND t.metadata->>'demo_expires_at'=to_char(c.expires_at AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS"Z"')
 AND NOT EXISTS(SELECT FROM demo_trials d WHERE d.team_id=t.id)
 AND NOT EXISTS(SELECT FROM credentials other WHERE other.team_id=t.id AND other.id<>c.id)
 AND NOT EXISTS(SELECT FROM team_memberships other WHERE other.team_id=t.id AND other.id<>m.id)
 AND EXISTS(SELECT FROM audit_log a WHERE a.team_id=t.id AND a.entity_id=t.id::text
   AND a.operation='CREATE' AND a.entity_type='profile' AND a.actor_role='demo' AND a.correlation_id='demo-provision'
   AND a.after_payload->'metadata' = t.metadata AND a.after_payload->>'name'=t.name)
 AND EXISTS(SELECT FROM audit_log a WHERE a.team_id=t.id AND a.entity_id=c.id::text
   AND a.operation='CREATE' AND a.entity_type='api_key' AND a.actor_role='demo' AND a.correlation_id='demo-provision'
   AND a.after_payload->>'team_id'=t.id::text AND a.after_payload->>'expires_at'=t.metadata->>'demo_expires_at')
 ORDER BY queue,t.id LIMIT ?`

func (r *Repository) DueTrials(ctx context.Context, limit int) ([]service.Trial, error) {
	if r == nil || r.db == nil || r.rls == nil {
		return nil, errors.New("demo cleanup repository unavailable")
	}
	if limit <= 0 || limit > service.CleanupBatchSize {
		limit = service.CleanupBatchSize
	}
	var trials []service.Trial
	after := uuid.Nil
	if last := r.legacyAfter.Load(); last != nil {
		after = *last
	}
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		// The durable queue includes already revoked trials. Only a bounded share
		// of each pass is available to older revocation-only candidates.
		return tx.Raw(`WITH current_trials AS (
   SELECT d.team_id AS id,t.deleted_at IS NOT NULL AS revoked,false AS legacy,d.attempts,d.next_check_at AS due,2 AS queue
   FROM demo_trials d JOIN teams t ON t.id=d.team_id
   WHERE d.completed_at IS NULL AND d.next_check_at<=statement_timestamp() AND d.expires_at<=statement_timestamp()
   ORDER BY d.next_check_at,d.team_id LIMIT ? FOR UPDATE OF d SKIP LOCKED
  ), previous AS (`+legacyDue+`)
  SELECT id,revoked,legacy,attempts FROM (SELECT * FROM current_trials UNION ALL SELECT * FROM previous) due_trials
   ORDER BY queue,due,id LIMIT ?`, limit, after, max(1, limit/10), limit).Scan(&trials).Error
	})
	// Legacy rows have no durable schedule. Continue beyond the last one
	// selected even when all revocations failed, wrapping at the largest ID.
	if err == nil {
		for i := len(trials) - 1; i >= 0; i-- {
			if trials[i].Legacy {
				last := trials[i].ID
				r.legacyAfter.Store(&last)
				break
			}
		}
	}
	return trials, err
}

// A commit acknowledgement may have been lost. Never overwrite a completed
// receipt or a newer worker's disposition with a stale error.
func (r *Repository) Reschedule(ctx context.Context, trial service.Trial, status, reason string, delay time.Duration) (bool, error) {
	var completed bool
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		res := tx.Exec(`UPDATE demo_trials SET status=?,reason=?,attempts=least(attempts,999999)+1,
   next_check_at=clock_timestamp()+(? * interval '1 second')
   WHERE team_id=? AND completed_at IS NULL AND attempts=?`, status, reason, int(delay.Seconds()), trial.ID, trial.Attempts)
		if res.Error != nil || res.RowsAffected == 1 {
			return res.Error
		}
		return tx.Raw("SELECT completed_at IS NOT NULL FROM demo_trials WHERE team_id=?", trial.ID).Row().Scan(&completed)
	})
	return completed, err
}
