//go:build integration

package postgres

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	accesspg "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledgepg "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/operations"
	operationspg "github.com/markhuangai/dense-mem/internal/operations/postgres"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"
)

func TestDemoTrialErasure(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	t.Cleanup(cleanup)
	ctx := t.Context()
	store := NewStore(app, rls)
	teams := accesspg.NewTeamRepository(app, rls)
	keys := accesspg.NewCredentialRepository(app, rls, nil)
	past := time.Now().UTC().Add(-time.Hour)
	seed := func(t *testing.T) *domain.Credential {
		t.Helper()
		team := createLedgerTeam(t, admin, rls, uuid.NewString())
		owner := createLedgerProfile(t, admin, rls, team, "demo-writer")
		key, err := keys.GetByIDForTeam(ctx, uuid.MustParse(team), uuid.MustParse(owner))
		require.NoError(t, err)
		require.NotNil(t, key)
		seedPrivateMemoryIngest(t, admin, rls, key.TeamID, key.ID, key.MemorySpaceID, "private trial original")
		_, err = knowledgepg.NewStore(app, rls).CreateIngestForTest(ctx, CreateIngestInput{
			TeamID: team, OwnerProfileID: owner, IdempotencyKey: "demo-shared", RequestHash: "demo-shared-hash",
			Evidence: []EvidenceInput{{Content: "shared trial original"}},
		})
		require.NoError(t, err)
		seedSessionErasureFixture(t, ctx, admin, rls, key.TeamID, key.ID, key.MemorySpaceID)
		return key
	}
	register := func(t *testing.T, key *domain.Credential) {
		t.Helper()
		require.NoError(t, rls.WithSystemTx(ctx, app, func(tx *gorm.DB) error {
			return tx.Exec("INSERT INTO demo_trials(team_id,expires_at,next_check_at) VALUES ($1,$2,$2)", key.TeamID, past).Error
		}))
	}
	check := func(t *testing.T, team uuid.UUID, query string) {
		t.Helper()
		var ok bool
		require.NoError(t, rls.WithSystemTx(ctx, app, func(tx *gorm.DB) error {
			return tx.Raw(query, team).Row().Scan(&ok)
		}))
		require.True(t, ok, query)
	}
	const retained = `SELECT (SELECT count(*) FROM knowledge_ingests WHERE team_id=$1)=2
   AND EXISTS (SELECT FROM evidence_fragments WHERE team_id=$1 AND content='shared trial original')
   AND EXISTS (SELECT FROM session_events WHERE team_id=$1 AND body->>'text'='private session raw text')
   AND EXISTS (SELECT FROM credentials WHERE team_id=$1)`
	ordinary := seed(t)
	t.Run("authority", func(t *testing.T) {
		require.Error(t, rls.WithTeamTx(ctx, app, ordinary.TeamID.String(), func(tx *gorm.DB) error {
			return tx.Exec("INSERT INTO demo_trials(team_id,expires_at,next_check_at) VALUES ($1,$2,$2)", ordinary.TeamID, past).Error
		}))
		require.NoError(t, teams.SoftDelete(ctx, ordinary.TeamID))
		require.ErrorIs(t, store.EraseTrial(ctx, ordinary.TeamID), ErrPrivateMemoryNotFound)
		require.NoError(t, rls.WithSystemTx(ctx, app, func(tx *gorm.DB) error {
			if err := tx.Exec("SELECT set_config('app.demo_erasure_team',?,true)", ordinary.TeamID.String()).Error; err != nil {
				return err
			}
			res := tx.Exec("DELETE FROM evidence_fragments WHERE team_id=?", ordinary.TeamID)
			require.Zero(t, res.RowsAffected)
			return res.Error
		}))
		check(t, ordinary.TeamID, retained)
		live := seed(t)
		register(t, live)
		require.ErrorIs(t, store.EraseTrial(ctx, live.TeamID), ErrPrivateMemoryNotFound)
		check(t, live.TeamID, retained)
	})
	t.Run("hold_and_rollback", func(t *testing.T) {
		a, b := seed(t), seed(t)
		require.NoError(t, admin.Exec(`INSERT INTO audit_log(team_id,operation,entity_type,entity_id,before_payload,correlation_id)
   VALUES (?,'WRITE','trial','input-label','{"text":"trial original"}','caller-input')`, a.TeamID).Error)
		_, placed, err := store.PlaceLegalHold(ctx, a.MemorySpaceID, "demo_hold")
		require.NoError(t, err)
		require.True(t, placed)
		register(t, a)
		require.NoError(t, teams.SoftDelete(ctx, a.TeamID))
		require.ErrorIs(t, store.EraseTrial(ctx, a.TeamID), ErrPrivateMemoryLegalHold)
		check(t, a.TeamID, retained)
		_, released, err := store.ReleaseLegalHold(ctx, a.MemorySpaceID)
		require.NoError(t, err)
		require.True(t, released)
		// Fail the last statement after the content deletes and audit scrub.
		require.NoError(t, admin.Exec("ALTER TABLE demo_trials ADD CONSTRAINT trial_fixture_failure CHECK (status<>'completed')").Error)
		require.ErrorContains(t, store.EraseTrial(ctx, a.TeamID), "trial_fixture_failure")
		check(t, a.TeamID, retained)
		check(t, a.TeamID, `SELECT EXISTS (SELECT FROM demo_trials WHERE team_id=$1 AND status='pending')
   AND EXISTS(SELECT FROM audit_log WHERE team_id=$1 AND before_payload->>'text'='trial original')`)
		require.NoError(t, admin.Exec("ALTER TABLE demo_trials DROP CONSTRAINT trial_fixture_failure").Error)
		for range 2 {
			require.NoError(t, store.EraseTrial(ctx, a.TeamID))
		}
		check(t, a.TeamID, `SELECT EXISTS (SELECT FROM demo_trials WHERE team_id=$1 AND status='completed')
   AND NOT EXISTS (SELECT FROM credentials WHERE team_id=$1)
   AND NOT EXISTS (SELECT FROM knowledge_ingests WHERE team_id=$1)
   AND NOT EXISTS (SELECT FROM session_events WHERE team_id=$1)
   AND NOT EXISTS (SELECT FROM evidence_fragments WHERE team_id=$1)
   AND EXISTS (SELECT FROM private_memory_erased_operations WHERE team_id=$1 AND operation_kind='session')
   AND EXISTS (SELECT FROM private_memory_legal_holds WHERE team_id=$1 AND released_at IS NOT NULL)
   AND EXISTS (SELECT FROM audit_log WHERE team_id=$1 AND operation='WRITE' AND before_payload IS NULL AND correlation_id IS NULL AND entity_id='erased')
   AND (SELECT count(*) FROM audit_log WHERE team_id=$1 AND operation='ERASE')=1`)
		check(t, b.TeamID, retained)
		check(t, ordinary.TeamID, retained)

		// An exhausted owner erasure leaves its target sealed. Trial expiry
		// must wait for recovery, but a historical failure cannot block forever.
		c := seed(t)
		recovery := NewStore(app, rls)
		now := time.Now().UTC().Truncate(time.Microsecond)
		recovery.SetNow(func() time.Time { return now })
		op, created, err := recovery.RequestCredentialErasure(ctx, PrivateMemoryErasureRequest{
			TeamID: c.TeamID, OwnerID: c.ID, CredentialID: c.ID, ReasonCode: "owner_request",
			IdempotencyScopeHash: privacy.Hash("trial-owner", c.ID.String()), RequestHash: privacy.Hash("erase", c.ID.String()),
		})
		require.NoError(t, err)
		require.True(t, created)
		for attempt := 1; attempt <= privacy.MaximumAttempts; attempt++ {
			claim, err := recovery.ClaimNext(ctx, "trial-owner", time.Minute)
			require.NoError(t, err)
			require.NotNil(t, claim)
			require.Equal(t, op.ID, claim.ID)
			require.NoError(t, recovery.ReleaseClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, "manifest_mismatch"))
			if attempt < privacy.MaximumAttempts {
				now = now.Add(privacy.RetryDelay(attempt))
			}
		}
		register(t, c)
		require.NoError(t, teams.SoftDelete(ctx, c.TeamID))
		require.ErrorIs(t, store.EraseTrial(ctx, c.TeamID), ErrPrivateMemoryOperationConflict)
		check(t, c.TeamID, retained)
		check(t, c.TeamID, `SELECT EXISTS(SELECT FROM demo_trials WHERE team_id=$1 AND status='pending')
    AND EXISTS(SELECT FROM private_memory_erasure_operations WHERE team_id=$1 AND status='failed')`)
		retry, created, err := recovery.RequestControlErasure(ctx, c.MemorySpaceID,
			privacy.Hash("trial-control", c.ID.String()), privacy.Hash("recover", c.ID.String()), "retry")
		require.NoError(t, err)
		require.True(t, created)
		claim, err := recovery.ClaimNext(ctx, "trial-recovery", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, claim)
		require.Equal(t, retry.ID, claim.ID)
		completed, err := recovery.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, nil)
		require.NoError(t, err)
		require.Equal(t, domain.PrivateMemoryErasureCompleted, completed.Status)
		require.NoError(t, store.EraseTrial(ctx, c.TeamID))
		check(t, c.TeamID, `SELECT EXISTS(SELECT FROM demo_trials WHERE team_id=$1 AND status='completed')
    AND NOT EXISTS(SELECT FROM credentials WHERE team_id=$1)
    AND NOT EXISTS(SELECT FROM evidence_fragments WHERE team_id=$1)
    AND EXISTS(SELECT FROM private_memory_erasure_operations WHERE team_id=$1 AND status='failed')
    AND EXISTS(SELECT FROM private_memory_erasure_operations WHERE team_id=$1 AND status='completed')`)
	})
	t.Run("late_writes", func(t *testing.T) {
		key := seed(t)
		register(t, key)
		require.NoError(t, teams.SoftDelete(ctx, key.TeamID))
		require.NoError(t, store.EraseTrial(ctx, key.TeamID))
		for _, query := range []string{
			`INSERT INTO recall_feedback_events(team_id,profile_id,space_id,space_generation,recall_id,query) VALUES(?,?,?,1,'late','late snapshot')`,
			`INSERT INTO session_submissions(team_id,owner_profile_id,space_id,space_generation,submission_id,idempotency_key,request_hash,intake,prior_context,new_event_indices,accepted_event_count,duplicate_event_count) VALUES(?,?,?,1,gen_random_uuid(),'late','sha256:'||repeat('a',64),'{}','[]','[0]',1,0)`,
			`INSERT INTO knowledge_ingests(team_id,owner_profile_id,space_id,space_generation,ingest_id,request_hash,source_summary,status,metadata) VALUES(?,?,?,1,gen_random_uuid(),'late','late payload','queued','{}')`,
		} {
			err := rls.WithSystemTx(ctx, app, func(tx *gorm.DB) error { return tx.Exec(query, key.TeamID, key.ID, key.MemorySpaceID).Error })
			require.ErrorContains(t, err, "expired demo trial")
		}
		require.NoError(t, admin.Exec(`INSERT INTO audit_log(team_id,operation,entity_type,entity_id,after_payload)
     VALUES (?,'LATE','trial','input','{"text":"late"}')`, key.TeamID).Error)
		check(t, key.TeamID, `SELECT EXISTS(SELECT FROM audit_log WHERE team_id=$1 AND operation='LATE'
    AND after_payload IS NULL AND entity_id='erased')`)
	})
	t.Run("mixed_logs", func(t *testing.T) {
		a, b := seed(t), seed(t)
		register(t, a)
		require.NoError(t, teams.SoftDelete(ctx, a.TeamID))
		repo := operationspg.NewOperationLogRepository(app, rls)
		repo.FilterErasedTrials()
		sink := operations.NewOperationLogService(repo, nil)
		write := func(id uuid.UUID, text string) {
			require.NoError(t, sink.WriteLog(ctx, observability.LogRecord{TeamID: id.String(), Timestamp: time.Now().UTC(), Message: text, Severity: "INFO"}))
		}
		write(a.TeamID, "early record")
		require.NoError(t, sink.Flush(ctx))
		check(t, a.TeamID, "SELECT EXISTS (SELECT FROM operation_logs WHERE team_id=$1 AND message='early record')")
		write(a.TeamID, "late record")
		write(b.TeamID, "keep this record")
		require.NoError(t, admin.Exec("REVOKE INSERT ON operation_logs FROM "+ledgerTestRole).Error)
		require.ErrorIs(t, sink.CheckReadiness(ctx), operations.ErrOperationLogSinkUnavailable)
		require.NoError(t, admin.Exec("GRANT INSERT ON operation_logs TO "+ledgerTestRole).Error)
		require.NoError(t, store.EraseTrial(ctx, a.TeamID))
		require.Eventually(t, func() bool { return sink.CheckReadiness(ctx) == nil }, 5*time.Second, 50*time.Millisecond)
		require.Zero(t, sink.DroppedEvents())
		check(t, a.TeamID, "SELECT NOT EXISTS(SELECT FROM operation_logs WHERE team_id=$1)")
		check(t, b.TeamID, "SELECT count(*)=1 FROM operation_logs WHERE team_id=$1 AND message='keep this record'")
	})
}
