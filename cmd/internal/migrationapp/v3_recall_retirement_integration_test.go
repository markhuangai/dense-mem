//go:build integration

package migrationapp

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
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

	// Verify Trace after retiring feedback on a historical copy.
	const mappedName = "retire_mapped"
	mapped := s.open(t, mappedName, "")
	StopAtV3Entry(t, mapped)
	trace := s.addImportedMapping(t, mappedName, mapped)
	verifyDirectory := seedDirectorySource(t, mapped)
	s.setup(t, mappedName, `SET LOCAL app.tx_mode='system';
 INSERT INTO recall_feedback_events(recall_id,team_id,space_id,space_generation,query)
 SELECT 'mapped',team_id,destination_space_id,destination_generation,'private canary'
 FROM private_memory_migration_records WHERE source_table='evidence_fragments';
 -- Both sources are archived, but only one pause is temporary.
 INSERT INTO teams(name,status) VALUES('paused','archived');
 -- Seal one local order and an invalid direct archive request after capture.
 DO $$
 DECLARE team uuid; actor uuid:=gen_random_uuid(); member uuid:=gen_random_uuid();
 BEGIN
  SELECT id INTO STRICT team FROM teams WHERE name='released';
  INSERT INTO actor_identities(id,kind,team_id) VALUES(actor,'api_client',team);
  INSERT INTO team_memberships(id,team_id,actor_identity_id) VALUES(member,team,actor);
  UPDATE memory_spaces SET generation=2 WHERE team_id=team AND kind='private';
  INSERT INTO recall_feedback_events(recall_id,team_id,space_id,space_generation,query)
   SELECT id::text,team,id,generation,'historical' FROM memory_spaces WHERE team_id=team AND kind='private';
  UPDATE memory_spaces SET lifecycle_state='sealed',generation=3,sealed_at=now(),migration_archive=(owner_membership_id=member)
   WHERE team_id=team AND kind='private';
  INSERT INTO private_memory_erasure_operations(team_id,space_id,space_kind,action,actor_class,reason_code,
    idempotency_scope_hash,request_hash,target_generation,status,last_error_code,fence)
   SELECT team,s.id,'private','erase_private','control',CASE WHEN s.migration_archive THEN 'archive' ELSE state END,
    encode(sha256(convert_to(s.id::text||state,'UTF8')),'hex'),repeat('a',64),2,state,
    CASE WHEN s.migration_archive THEN 'transfer_peer_pending' ELSE '' END,4
   FROM memory_spaces s CROSS JOIN unnest(ARRAY['queued','failed']) state
   WHERE s.team_id=team AND s.kind='private' AND (NOT s.migration_archive OR state='queued');
  UPDATE teams SET status='archived' WHERE id=team;
 END $$;
 WITH pairing AS (
  INSERT INTO team_transfer_pairings(id,direction,body,expires_at)
  VALUES(gen_random_uuid(),'source','{}',now()) RETURNING id
 ), jobs AS (
  INSERT INTO team_transfer_jobs(id,pairing_id,team_id,direction,phase,body,expires_at)
  SELECT gen_random_uuid(),p.id,t.id,'source',CASE t.name WHEN 'paused' THEN 'interrupted' ELSE 'completed' END,'{}',now()
  FROM pairing p CROSS JOIN teams t WHERE t.name IN ('paused','released') RETURNING id,team_id
 )
 INSERT INTO team_transfer_fences(team_id,job_id,direction,state)
 SELECT j.team_id,j.id,'source',t.name FROM jobs j JOIN teams t ON t.id=j.team_id;
 INSERT INTO team_transfer_privacy_operations(id,job_id,local_operation_id,owner_membership_id,space_id,
    generation,request_hash,phase,body)
 SELECT gen_random_uuid(),f.job_id,o.id,s.owner_membership_id,s.id,1,o.request_hash,'prepared',
    '{"local_inventory":{"generation":1}}'
 FROM private_memory_erasure_operations o JOIN memory_spaces s ON s.id=o.space_id
 JOIN team_transfer_fences f ON f.team_id=o.team_id WHERE o.reason_code='queued'`)
	// A different local generation cannot authorize clearance. The original
	// peer generation stays at one even when the verified local target is two.
	require.ErrorContains(t, storage.RunUp(ctx, mapped), "complete affected erasures before retirement")
	s.setup(t, mappedName, `UPDATE team_transfer_privacy_operations SET body=jsonb_set(body,'{local_inventory,generation}','2')`)
	v3Startup(t, mapped, domain.V3Fresh)
	absent(mapped)
	trace()
	verifyDirectory()
	require.NoError(t, storage.NewRLS().WithSystemReadOnlyRepeatableTx(ctx, mapped, func(tx *gorm.DB) error {
		var active []string
		if err := tx.Raw("SELECT name FROM teams WHERE status='active' ORDER BY name").Scan(&active).Error; err != nil {
			return err
		}
		require.Equal(t, []string{"imported", "paused"}, active)
		var archived bool
		if err := tx.Raw("SELECT status='archived' AND deleted_at IS NULL FROM teams WHERE name='released'").Row().Scan(&archived); err != nil {
			return err
		}
		require.True(t, archived)
		var orders bool
		if err := tx.Raw(`SELECT count(*)=3 AND bool_and(CASE reason_code
   WHEN 'archive' THEN status='failed' AND last_error_code='archive_target' AND fence=5
   WHEN 'failed' THEN status='failed' AND target_generation=2
   WHEN 'queued' THEN status='queued' AND target_generation=2 ELSE false END)
   FROM private_memory_erasure_operations`).Row().Scan(&orders); err != nil {
			return err
		}
		require.True(t, orders)
		return nil
	}))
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

// A released team must stay archived without blocking the same user's grants
// on another team in the next directory reconciliation.
func seedDirectorySource(t *testing.T, db *gorm.DB) func() {
	t.Helper()
	ctx, rls := t.Context(), storage.NewRLS()
	sso := access.NewSSORepository(db, rls)
	provider := domain.SSOProvider{Name: "directory", Kind: domain.SSOProviderKindGenericOIDC, IssuerURL: "https://issuer.example.test", ClientID: "browser", GroupsScopes: []string{}, Enabled: true}
	require.NoError(t, sso.CreateProvider(ctx, &provider))
	directory := access.NewDirectoryIdentityRepository(db, rls)
	entitlement := domain.DirectoryRoleEntitlement{Role: "member", Scopes: []string{"read"}}
	connector := domain.DirectoryConnector{ProviderID: provider.ID, Status: domain.DirectoryConnectorActive, GroupPattern: "^(?P<team>.+)(?P<role>Reader)$",
		RoleEntitlements: map[string]domain.DirectoryRoleEntitlement{"Reader": entitlement}, MaxAutoTeams: 5, CredentialVersion: 1}
	require.NoError(t, directory.CreateDirectoryConnector(ctx, &connector))
	user, err := directory.UpsertDirectoryUser(ctx, domain.DirectoryUser{ConnectorID: connector.ID, ExternalID: "member", UserName: "member@example.test", Active: true})
	require.NoError(t, err)
	group, err := directory.UpsertDirectoryGroup(ctx, domain.DirectoryGroup{ConnectorID: connector.ID, ExternalID: "readers", DisplayName: "releasedReader", Active: true})
	require.NoError(t, err)
	require.NoError(t, directory.ReplaceDirectoryGroupMembers(ctx, connector.ID, group.ID, []uuid.UUID{user.ID}))
	team := uuid.New()
	plan := domain.DirectoryReconcilePlan{ConnectorID: connector.ID, ProviderID: provider.ID, DirectoryIdentityIDs: []uuid.UUID{user.IdentityID},
		Bindings:      []domain.DirectoryBindingAction{{GroupID: group.ID, GroupExternalID: group.ExternalID, TeamID: team, TeamName: "released", CreateTeam: true, Origin: domain.DirectoryBindingCreated, Entitlement: entitlement}},
		ProfileGrants: []domain.DirectoryProfileGrant{{IdentityID: user.IdentityID, TeamID: team, Subject: user.ExternalID, GroupExternalID: group.ExternalID, Entitlement: entitlement}}}
	require.NoError(t, directory.ApplyDirectoryReconcilePlan(ctx, plan))
	return func() {
		t.Helper()
		var other uuid.UUID
		require.NoError(t, rls.WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
			return tx.Raw("SELECT id FROM teams WHERE name='paused' AND status='active'").Row().Scan(&other)
		}))
		service := accessservice.NewDirectoryIdentityService(directory, accessservice.DirectoryIdentityConfig{})
		next := domain.DirectoryGroup{ExternalID: "other", DisplayName: "pausedReader", Active: true}
		_, err := service.UpsertGroupWithMembers(ctx, connector.ID, next, []uuid.UUID{user.ID})
		require.NoError(t, err)
		entitled, err := sso.DirectoryMembershipEntitled(ctx, provider.ID, user.IdentityID, other, next.ExternalID)
		require.NoError(t, err)
		require.True(t, entitled)
		memberships, err := sso.ListTeamMembershipsForIdentity(ctx, user.IdentityID)
		require.NoError(t, err)
		require.Len(t, memberships, 1)
		require.Equal(t, other, memberships[0].Membership.TeamID)
		require.Equal(t, []string{"read"}, memberships[0].Membership.Grants)
	}
}
