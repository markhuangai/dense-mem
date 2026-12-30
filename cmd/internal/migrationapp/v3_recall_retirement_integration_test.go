//go:build integration

package migrationapp

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestV3RecallRetirement(t *testing.T) {
	s := newSchemaCluster(t)
	ctx := t.Context()
	absent := func(db *gorm.DB) {
		t.Helper()
		var ok bool
		require.NoError(t, db.Raw(`SELECT to_regclass('public.recall_feedback_events') IS NULL
 AND to_regclass('public.recall_outcomes') IS NULL AND to_regclass('public.recall_rerank_outcomes') IS NULL
 AND (SELECT count(*)=1 FROM goose_db_version WHERE version_id=? AND is_applied)`, storage.V3RecallRetirementVersion).Row().Scan(&ok))
		require.True(t, ok)
	}
	fresh := s.open(t, "retire_fresh", "")
	v3Startup(t, fresh, domain.V3Fresh)
	absent(fresh)

	s.verifyPendingSourceTransfer(t)

	// A hold on a transferred archive protects the related destination event.
	const mappedName = "retire_mapped"
	mapped := s.open(t, mappedName, "")
	StopAtV3Entry(t, mapped)
	trace := s.addImportedMapping(t, mappedName, mapped)
	s.setup(t, mappedName, `SET LOCAL app.tx_mode='system';
 INSERT INTO recall_feedback_events(recall_id,team_id,space_id,space_generation,query)
 SELECT 'mapped',team_id,destination_space_id,destination_generation,'private canary'
 FROM private_memory_migration_records WHERE source_table='evidence_fragments';
 INSERT INTO team_transfer_copies(job_id,team_id,space_id,generation,peer_id,local_hold,state)
 SELECT f.job_id,m.team_id,m.source_space_id,m.source_generation,gen_random_uuid(),true,'active'
 FROM private_memory_migration_records m JOIN team_transfer_fences f USING(team_id)
 WHERE m.source_table='evidence_fragments'`)
	require.ErrorContains(t, storage.RunUp(ctx, mapped), "reconcile retained or unaccounted Recall copies")
	// Even empty staging is bound to the old inventory until disposal completes.
	s.setup(t, mappedName, `UPDATE team_transfer_copies SET local_hold=false;
 INSERT INTO team_transfer_privacy_operations(id,job_id,kind,generation,request_hash,phase,body)
 SELECT gen_random_uuid(),job_id,'staging_disposal',generation,repeat('c',64),'approval_required','{}'
 FROM team_transfer_copies`)
	require.ErrorContains(t, storage.RunUp(ctx, mapped), "pending staging disposal")
	// An erasure of the mapped source affects the destination capture.
	s.setup(t, mappedName, `DELETE FROM team_transfer_privacy_operations WHERE request_hash=repeat('c',64);
 INSERT INTO team_transfer_privacy_operations(id,job_id,kind,space_id,generation,request_hash,phase,body)
 SELECT gen_random_uuid(),job_id,'erasure',space_id,generation,repeat('b',64),'approval_required','{}'
 FROM team_transfer_copies`)
	require.ErrorContains(t, storage.RunUp(ctx, mapped), "affected transfer erasures")
	// After staging disposal, a partial restore can omit a copy even when
	// the stored inventory and privacy history survived.
	s.setup(t, mappedName, `DELETE FROM team_transfer_privacy_operations WHERE request_hash=repeat('b',64);
 UPDATE team_transfer_jobs SET body=jsonb_set(body,'{review,inventory,categories}',
 (body#>'{review,inventory,categories}') || '[{"name":"recall_feedback_events","rows":1}]'::jsonb)
 WHERE phase='completed'`)
	require.ErrorContains(t, storage.RunUp(ctx, mapped), "reconcile retained or unaccounted Recall copies")
	// Restore the historical ID. Its payload was already erased, so the ID
	// counts toward completeness without creating a live disposal obligation.
	s.setup(t, mappedName, `INSERT INTO team_transfer_record_copies(job_id,copy_id,section,current_key_hash,space_id,space_generation,state)
 SELECT job_id,repeat('a',64),1,repeat('a',64),space_id,generation,'disposed' FROM team_transfer_copies`)
	v3Startup(t, mapped, domain.V3Fresh)
	absent(mapped)
	trace()
	const name = "retire_populated"
	db := s.open(t, name, "")
	f := v3Checkpoint(t, db, false)
	// Interrupt the last DROP to exercise rollback of both children, settings and grants.
	s.setup(t, name, `INSERT INTO recall_rerank_outcomes VALUES ('before-upgrade','[{"reason":"retired-rerank-canary"}]','legacy');
 UPDATE recall_outcomes SET result_refs=result_refs || '[{"id":"retired-result-canary"}]'::jsonb WHERE recall_id='before-upgrade';
 UPDATE credentials SET scopes=array_append(scopes,'feedback:read');
 CREATE SCHEMA interrupt;
 CREATE FUNCTION interrupt.stop() RETURNS event_trigger LANGUAGE plpgsql AS $$
 BEGIN IF to_regclass('public.recall_feedback_events') IS NULL THEN RAISE EXCEPTION 'private canary'; END IF; END $$;
 CREATE EVENT TRIGGER interrupt_drop ON ddl_command_end WHEN TAG IN ('DROP TABLE') EXECUTE FUNCTION interrupt.stop()`)
	logs := newProgressLog(t)
	err := RunUp(ctx, db, time.Minute, logs.logger)
	require.ErrorContains(t, err, "SQLSTATE P0001")
	require.NotContains(t, err.Error(), "private canary")
	assertV3Failure(t, logs, "retire_recall", "v3_recall_retirement", "v3_upgrade/20261229031632", "rolled_back")
	s.setup(t, name, "DROP EVENT TRIGGER interrupt_drop; DROP FUNCTION interrupt.stop(); DROP SCHEMA interrupt")
	var checkpoint int64
	require.NoError(t, db.Raw("SELECT max(version_id) FROM goose_db_version WHERE is_applied").Row().Scan(&checkpoint))
	require.Equal(t, storage.V3OAuthRetirementVersion, checkpoint)
	history := v3History(t, db, storage.V3RecallRetirementVersion)
	pool, err := db.DB()
	require.NoError(t, err)
	require.ErrorContains(t, storage.ValidateStartupMigrationState(ctx, pool, storage.MigrationsDir()), "pending")
	intact := func() {
		t.Helper()
		require.Equal(t, history, v3History(t, db, storage.V3RecallRetirementVersion))
		require.NoError(t, storage.NewRLS().WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
			var ok bool
			if err := tx.Raw(`SELECT EXISTS(SELECT FROM recall_feedback_events JOIN recall_outcomes USING(recall_id)
 JOIN recall_rerank_outcomes USING(recall_id) WHERE recall_id='before-upgrade')
 AND EXISTS(SELECT FROM credentials WHERE 'feedback:read'=ANY(scopes))`).Row().Scan(&ok); err != nil {
				return err
			}
			require.True(t, ok)
			return nil
		}))
	}
	intact()
	lock := db.Begin()
	require.NoError(t, lock.Error)
	require.NoError(t, lock.Exec("LOCK TABLE recall_feedback_events IN ACCESS SHARE MODE").Error)
	err = storage.RunUp(ctx, db)
	require.NoError(t, lock.Rollback().Error)
	require.ErrorContains(t, err, "lock timeout")
	intact()
	refuse := func(reason string) {
		t.Helper()
		failure := newProgressLog(t)
		err := RunUp(ctx, db, time.Minute, failure.logger)
		require.ErrorContains(t, err, reason)
		assertV3Failure(t, failure, "preflight", "v3_recall_retirement", "v3_upgrade/20261229031632", "not_started")
		records := fmt.Sprint(failure.records(t))
		require.Contains(t, records, reason)
		require.NotContains(t, records, "private canary")
		intact()
	}
	s.setup(t, name, `INSERT INTO recall_feedback_events(recall_id,query) VALUES('unowned','private canary')`)
	refuse("reconcile unowned Recall records and generation history")
	s.setup(t, name, `DELETE FROM recall_feedback_events WHERE recall_id='unowned'`)
	// Reproduce a pending erasure with a capture made before sealing.
	require.NoError(t, storage.NewRLS().WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO recall_feedback_events(recall_id,team_id,profile_id,space_id,space_generation,query)
 VALUES('foreign',?,?,?,?, 'private canary'),('pending',?,?,?,?, 'private canary')`, f.c.TeamID, f.c.OwnerID, f.c.TeamSharedSpaceID, 1, f.c.TeamID, f.c.OwnerID, f.c.MemorySpaceID, 1).Error
	}))
	owner := privacy.NewPrivateMemoryRepository(db, storage.NewRLS())
	failed, created, err := owner.RequestControlErasure(ctx, f.c.MemorySpaceID, strings.Repeat("5", 64), strings.Repeat("6", 64), "retirement_test")
	require.NoError(t, err)
	require.True(t, created)
	refuse("complete affected erasures before retirement")
	// A failed erase stays blocked until a separate recovery completes for
	// that generation. Preserve the failure record when the space reopens.
	require.NoError(t, storage.NewRLS().WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE private_memory_erasure_operations SET status='failed',completed_at=now() WHERE id=?", failed.ID).Error
	}))
	refuse("complete affected erasures before retirement")
	recovery, created, err := owner.RequestControlErasure(ctx, f.c.MemorySpaceID, strings.Repeat("7", 64), strings.Repeat("8", 64), "recovery_test")
	require.NoError(t, err)
	require.True(t, created)
	require.NotEqual(t, failed.ID, recovery.ID)
	require.Equal(t, failed.TargetGeneration, recovery.TargetGeneration)
	refuse("complete affected erasures before retirement")
	// Model the old installer's completed purge and subsequent capture. The
	// current erasure manifest cannot be prepared on the historical schema.
	require.NoError(t, storage.NewRLS().WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		if err := tx.Exec("DELETE FROM recall_feedback_events WHERE recall_id='pending'").Error; err != nil {
			return err
		}
		if err := tx.Exec("UPDATE private_memory_erasure_operations SET status='completed',completed_at=now() WHERE id=?", recovery.ID).Error; err != nil {
			return err
		}
		if err := tx.Exec("UPDATE memory_spaces SET lifecycle_state='active',sealed_at=NULL,private_content_at=NULL WHERE id=?", f.c.MemorySpaceID).Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO recall_feedback_events(recall_id,team_id,profile_id,space_id,space_generation,query)
 SELECT 'reopened',team_id,?,id,generation,'private canary' FROM memory_spaces WHERE id=?`, f.c.OwnerID, f.c.MemorySpaceID).Error
	}))
	// This held private event has no outcome row. The unrelated sealed space
	// and its pending erasure must remain intact after clearance.
	require.NoError(t, storage.NewRLS().WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO recall_feedback_events(recall_id,team_id,profile_id,space_id,space_generation,query,feedback_comment)
 VALUES('held',?,?,?,?, 'private canary','retired-comment-canary')`, f.a.TeamID, f.a.OwnerID, f.a.MemorySpaceID, 1).Error
	}))
	s.setup(t, name, "UPDATE credentials SET scopes=array_remove(scopes,'feedback:read')")
	before := preservedData(t, db, false)
	s.setup(t, name, "UPDATE credentials SET scopes=array_append(scopes,'feedback:read')")
	v3Startup(t, db, domain.V3Upgrade)
	absent(db)
	var retired bool
	require.NoError(t, storage.NewRLS().WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Raw("SELECT retired_at IS NOT NULL AND released_at IS NULL FROM private_memory_legal_holds WHERE space_id=?", f.a.MemorySpaceID).Row().Scan(&retired)
	}))
	require.True(t, retired)
	require.Equal(t, before, preservedData(t, db, false))
	backup, contents := s.dump(t, name, "--format=plain")
	// A new table or archive containing the payload would also appear in the full dump.
	for _, value := range []string{"private canary", "retired-comment-canary", "retired-result-canary", "retired-rerank-canary"} {
		require.NotContains(t, contents, value)
	}
	restored := s.open(t, "retire_restore", backup)
	v3Startup(t, restored, domain.V3Upgrade)
	absent(restored)
	require.Equal(t, before, preservedData(t, restored, false))
}

func (s schemaCluster) verifyPendingSourceTransfer(t *testing.T) {
	ctx := t.Context()
	// ReceiveConfirmation records a source job before ApprovePause creates a fence.
	// That job alone still depends on the old inventory, even with no feedback.
	const sourceName = "retire_source"
	source := s.open(t, sourceName, "")
	StopAtV3Entry(t, source)
	s.setup(t, sourceName, `SET LOCAL app.tx_mode='system';
 WITH team AS (INSERT INTO teams(id,name) VALUES(gen_random_uuid(),'source') RETURNING id),
 pairing AS (INSERT INTO team_transfer_pairings(id,direction,body,expires_at)
   VALUES(gen_random_uuid(),'source','{}',now()+interval '1 hour') RETURNING id,expires_at)
 INSERT INTO team_transfer_jobs(id,pairing_id,team_id,direction,phase,body,expires_at)
 SELECT gen_random_uuid(),pairing.id,team.id,'source','awaiting_source_approval',
        '{"review":{"destination_name":"private transfer canary"}}',pairing.expires_at FROM team,pairing`)
	var isolated bool
	require.NoError(t, storage.NewRLS().WithSystemReadOnlyRepeatableTx(ctx, source, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT (SELECT count(*) FROM team_transfer_jobs)=1
 AND NOT EXISTS (SELECT FROM recall_feedback_events)
 AND NOT EXISTS (SELECT FROM team_transfer_fences)
 AND NOT EXISTS (SELECT FROM team_transfer_fragments)
 AND NOT EXISTS (SELECT FROM team_transfer_validated_rows)`).Row().Scan(&isolated)
	}))
	require.True(t, isolated)
	_, before := s.dump(t, sourceName, "--format=plain")
	failure := newProgressLog(t)
	const recovery = "finish transfer recovery and staging disposal on compatible peers"
	require.ErrorContains(t, RunUp(ctx, source, time.Minute, failure.logger), recovery)
	assertV3Failure(t, failure, "preflight", "v3_recall_retirement", "v3_fresh/20261226010001", "not_started")
	records := fmt.Sprint(failure.records(t))
	require.Contains(t, records, recovery)
	require.NotContains(t, records, "private transfer canary")
	_, after := s.dump(t, sourceName, "--format=plain")
	require.Empty(t, schemaDiff(t, before, after))
	s.setup(t, sourceName, `UPDATE team_transfer_jobs SET phase='aborted' WHERE phase='awaiting_source_approval'`)
	v3Startup(t, source, domain.V3Fresh)
}
