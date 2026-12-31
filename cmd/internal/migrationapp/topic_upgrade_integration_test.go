//go:build integration

package migrationapp

import (
	"testing"

	"github.com/google/uuid"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const topicUpgradeTargetVersion int64 = 20261223120001

// The released setup stops at 20261124010004, before stage leases.
func seedInterruptedTopicMaintenance(t *testing.T, db *gorm.DB) string {
	t.Helper()
	ctx := t.Context()
	window, run, live := uuid.NewString(), uuid.NewString(), uuid.NewString()
	expired, lost := uuid.NewString(), uuid.NewString()
	require.NoError(t, storage.NewRLS().WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		var team, space string
		var generation int64
		if err := tx.Raw(`SELECT spaces.team_id::text,spaces.id::text,spaces.generation
			FROM memory_spaces AS spaces JOIN teams ON teams.id=spaces.team_id
			WHERE spaces.kind='team_shared' AND teams.name='progress-fixture'`).Row().Scan(&team, &space, &generation); err != nil {
			return err
		}
		if err := tx.Exec("SET LOCAL app.tx_mode = 'migration'").Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO topic_maintenance_windows(window_id,starts_at,ends_at,policy)
			VALUES (?::uuid,clock_timestamp()-interval '1 hour',clock_timestamp()+interval '1 hour',
				'{"max_concurrency":1,"team_max_concurrency":1,"context_window_tokens":8192}')`, window).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO topic_maintenance_runs(run_id,window_id,operation_key,request_hash,command,kind,status,max_batches,created_at,updated_at)
			VALUES (?::uuid,?::uuid,?,'topic-upgrade-fixture','{}','run','running',0,now(),now())`, run, window, "topic-upgrade-fixture:"+run).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO topic_maintenance_teams(team_id,shared_space_id,space_generation,lease_token,lease_until)
			VALUES (?::uuid,?::uuid,?,gen_random_uuid(),now()+interval '1 hour')
			ON CONFLICT (team_id,shared_space_id,space_generation) DO UPDATE
			SET lease_token=excluded.lease_token,lease_until=excluded.lease_until`, team, space, generation).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO topic_maintenance_batches(batch_id,run_id,window_id,team_id,shared_space_id,space_generation,
			lease_token,lease_until,sources,revisions,status,failure_code,created_at,completed_at)
			SELECT batch.id,?::uuid,?::uuid,?::uuid,?::uuid,?,
				gen_random_uuid(),batch.lease_until,'[]','{}',batch.status,batch.failure,now(),batch.completed
			FROM (VALUES
				(?::uuid,now()+interval '1 hour','running','',NULL::timestamptz),
				(?::uuid,now()-interval '1 second','running','fixture_failure',now()),
				(?::uuid,now()-interval '1 second','lost','lease_lost',now())
			) AS batch(id,lease_until,status,failure,completed)`, run, window, team, space, generation, live, expired, lost).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO topic_maintenance_attempts(batch_id,assessment_id,attempt,window_id,reserved_input,reserved_output,
			estimated_input_tokens,max_output_tokens,admitted_at)
			SELECT batch_id,gen_random_uuid(),1,window_id,0,0,100,40,now()
			FROM topic_maintenance_batches WHERE run_id=?::uuid
			UNION ALL SELECT ?::uuid,gen_random_uuid(),2,?::uuid,0,0,100,40,now()`, run, lost, window).Error; err != nil {
			return err
		}
		return tx.Exec(`UPDATE topic_maintenance_attempts SET reported_input=11,reported_output=7,reported_total=18,
			reconciled_at=now() WHERE batch_id=?::uuid AND attempt=2`, lost).Error
	}))
	return window
}
