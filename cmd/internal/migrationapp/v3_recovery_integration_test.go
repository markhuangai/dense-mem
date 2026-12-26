//go:build integration

package migrationapp

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/operations"
	operationspg "github.com/markhuangai/dense-mem/internal/operations/postgres"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/pressly/goose/v3"
	gooselock "github.com/pressly/goose/v3/lock"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func (s schemaCluster) setup(t *testing.T, name, statement string) {
	t.Helper()
	s.command(t, "psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-U", "testuser", "-d", name, "-c", statement)
}

const suppressHistory = "CREATE RULE suppress_history AS ON INSERT TO goose_db_version DO INSTEAD NOTHING"
const restoreHistory = "DROP RULE suppress_history ON goose_db_version"

func (s schemaCluster) refuse(t *testing.T, name string, db *gorm.DB, object string) {
	t.Helper()
	_, before := s.dump(t, name, "--format=plain")
	logs := newProgressLog(t)
	require.Error(t, RunUp(t.Context(), db, time.Minute, logs.logger))
	assertV3Failure(t, logs, "preflight", object, "unverified", "not_started")
	_, after := s.dump(t, name, "--format=plain")
	require.Empty(t, schemaDiff(t, before, after))
}

func noPublication(t *testing.T, db *gorm.DB) {
	t.Helper()
	var ok bool
	require.NoError(t, db.Raw(`SELECT NOT EXISTS(SELECT FROM goose_db_version WHERE version_id>=20261226010000)
 AND NOT EXISTS(SELECT FROM pg_policies WHERE policyname='v3_publish')`).Row().Scan(&ok))
	require.True(t, ok)
}

func TestV3Recovery(t *testing.T) {
	s := newSchemaCluster(t)
	ctx := t.Context()
	t.Run("refusal", func(t *testing.T) {
		db := s.open(t, "damaged", "")
		legacy, err := storage.NewLegacyMigrator(db)
		require.NoError(t, err)
		require.NoError(t, legacy.RunUpTo(ctx, 20261013010000))
		seedPrivateStartupData(t, db)
		require.NoError(t, legacy.PreparePrivateMemoryMigration(ctx))
		require.NoError(t, migratePrivateMemory(ctx, db, ""))
		require.NoError(t, legacy.RunUpThroughEvidenceOnly(ctx))
		checkStartup(t, db)
		s.verifyPrivateGuard(t, db)
		for _, change := range [][3]string{
			{suppressHistory, restoreHistory, "goose_db_version"},
			{"INSERT INTO goose_db_version(version_id,is_applied) VALUES(20271226010001,true)", "DELETE FROM goose_db_version WHERE version_id=20271226010001", "goose_db_version"},
			{"UPDATE goose_db_version SET is_applied=false WHERE id=2", "UPDATE goose_db_version SET is_applied=true WHERE id=2", "goose_db_version"},
			{"UPDATE goose_db_version SET version_id=1 WHERE id=1", "UPDATE goose_db_version SET version_id=0 WHERE id=1", "goose_db_version"},
			{"CREATE INDEX unexpected ON teams(name)", "DROP INDEX unexpected", "teams"},
			{"INSERT INTO goose_db_version(version_id,is_applied) VALUES(20260917010001,true)", "DELETE FROM goose_db_version WHERE version_id=20260917010001", "retirement"},
			{"UPDATE private_memory_migration_state SET phase='pending'", "UPDATE private_memory_migration_state SET phase='complete'", "v2.9.9"},
			{"UPDATE v2_compatibility_markers SET status='incompatible' WHERE marker_kind='v2_cutover'", "UPDATE v2_compatibility_markers SET status='compatible' WHERE marker_kind='v2_cutover'", "v2.9.9"},
		} {
			s.setup(t, "damaged", change[0])
			s.refuse(t, "damaged", db, change[2])
			s.setup(t, "damaged", change[1])
			noPublication(t, db)
		}
		// Model the rows published in the same transaction by transfer activation.
		// This imported (subsequently purged) mapping must neither invalidate the
		// checkpoint nor replace a missing mapping from this host's conversion.
		require.NoError(t, storage.NewRLS().WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			return tx.Exec(`DO $$
 DECLARE team uuid := gen_random_uuid(); actor uuid := gen_random_uuid(); member uuid := gen_random_uuid();
         src uuid := gen_random_uuid(); dst uuid; pairing uuid := gen_random_uuid(); job uuid := gen_random_uuid();
 BEGIN
   INSERT INTO teams(id,name) VALUES(team,'imported');
   INSERT INTO actor_identities(id,kind,team_id) VALUES(actor,'api_client',team);
   INSERT INTO team_memberships(id,team_id,actor_identity_id) VALUES(member,team,actor);
   SELECT id INTO STRICT dst FROM memory_spaces
     WHERE team_id=team AND owner_membership_id=member AND NOT migration_archive AND lifecycle_state='active';
   INSERT INTO memory_spaces(id,team_id,kind,owner_membership_id,migration_archive,lifecycle_state)
     VALUES(src,team,'private',member,true,'sealed');
   INSERT INTO private_memory_migration_records(record_id,team_id,source_table,source_key,source_space_id,source_generation,
     original_membership_ids,destination_space_id,destination_generation,destination_key,destination_membership_id,
     supporting_copy,sealed,completed,projection_rebuilt,purged_at)
     VALUES(gen_random_uuid(),team,'knowledge_ingests',jsonb_build_array(team,gen_random_uuid()),src,1,
       ARRAY[member],dst,1,jsonb_build_array(team,gen_random_uuid()),member,true,false,true,true,now());
   INSERT INTO team_transfer_pairings(id,direction,body,expires_at) VALUES(pairing,'destination','{}',now());
   INSERT INTO team_transfer_jobs(id,pairing_id,team_id,direction,phase,body,expires_at)
     VALUES(job,pairing,team,'destination','completed','{}',now());
   INSERT INTO team_transfer_fences(team_id,job_id,direction,state) VALUES(team,job,'destination','active');
 END $$`).Error
		}))
		// Retained receipts must agree both before entry and after reopening.
		s.setup(t, "damaged", `COPY private_memory_migration_state TO '/tmp/private-receipt'`)
		const restorePrivate = `DELETE FROM private_memory_migration_state; COPY private_memory_migration_state FROM '/tmp/private-receipt'`
		for _, installed := range []bool{false, true} {
			s.verifyCascadeGuard(t, db)
			for _, change := range [][2]string{
				{`COPY (DELETE FROM private_memory_migration_records WHERE record_id=(SELECT record_id FROM private_memory_migration_records WHERE purged_at IS NULL LIMIT 1) RETURNING *) TO '/tmp/missing-mapping'`,
					`COPY private_memory_migration_records FROM '/tmp/missing-mapping'`},
				{`UPDATE private_memory_migration_state SET report=jsonb_set(report,'{tables}','{}') WHERE singleton`, restorePrivate},
				{`UPDATE private_memory_migration_state SET report=report-'tables' WHERE singleton`, restorePrivate},
				{`UPDATE private_memory_migration_state SET source_fingerprint=NULL,report='{}' WHERE singleton`, restorePrivate},
				{`UPDATE private_memory_migration_state SET report=jsonb_set(report,'{blockers}','["unresolved"]') WHERE singleton`, restorePrivate},
				{`UPDATE private_memory_migration_state SET report=report-'planner_version' WHERE singleton`, restorePrivate},
				{`COPY (DELETE FROM private_memory_migration_constraints WHERE (table_name,constraint_name)=
				 (SELECT table_name,constraint_name FROM private_memory_migration_constraints LIMIT 1) RETURNING *) TO '/tmp/missing-constraint'`,
					`COPY private_memory_migration_constraints FROM '/tmp/missing-constraint'`},
				{`UPDATE private_memory_migration_records SET completed=false WHERE record_id=(SELECT record_id FROM private_memory_migration_records LIMIT 1)`,
					`UPDATE private_memory_migration_records SET completed=true WHERE NOT completed`},
				{`UPDATE v2_compatibility_markers SET metadata=jsonb_set(metadata,'{active_search_documents_verified}','false') WHERE marker_kind='v2_cutover' AND version='dense-mem.v2.6.1.cutover.v1'`,
					`UPDATE v2_compatibility_markers SET metadata=jsonb_set(metadata,'{active_search_documents_verified}','true') WHERE marker_kind='v2_cutover' AND version='dense-mem.v2.6.1.cutover.v1'`},
				{`UPDATE v2_compatibility_markers SET corpus_hash='inconsistent' WHERE marker_kind='v2_cutover' AND version='dense-mem.v2.6.1.cutover.v1'`,
					`UPDATE v2_compatibility_markers SET corpus_hash='sha256:'||(metadata->>'source_hash') WHERE marker_kind='v2_cutover' AND version='dense-mem.v2.6.1.cutover.v1'`},
				{`UPDATE v2_compatibility_markers SET metadata=(metadata-'retained_counts')||jsonb_build_object('saved',metadata->'retained_counts') WHERE marker_kind='evidence_only'`,
					`UPDATE v2_compatibility_markers SET metadata=(metadata-'saved')||jsonb_build_object('retained_counts',metadata->'saved') WHERE marker_kind='evidence_only'`},
				{`UPDATE data_migration_checkpoints SET complete=false WHERE migration_version=20261113010001 AND phase='snapshot' AND work_unit='teams'`,
					`UPDATE data_migration_checkpoints SET complete=true WHERE migration_version=20261113010001 AND phase='snapshot' AND work_unit='teams'`},
				{`UPDATE data_migration_checkpoints SET row_count=row_count+1 WHERE migration_version=20261124010001 AND phase='copy' AND work_unit='membership_heads'`,
					`UPDATE data_migration_checkpoints SET row_count=row_count-1 WHERE migration_version=20261124010001 AND phase='copy' AND work_unit='membership_heads'`},
				{`UPDATE data_migration_runs SET source_fingerprint=source_fingerprint||'x' WHERE migration_version=20261125010001`,
					`UPDATE data_migration_runs SET source_fingerprint=left(source_fingerprint,-1) WHERE migration_version=20261125010001`},
				{`UPDATE data_migration_checkpoints SET complete=false WHERE migration_version=20261125010001 AND phase='verify'`,
					`UPDATE data_migration_checkpoints SET complete=true WHERE migration_version=20261125010001 AND phase='verify'`},
			} {
				s.setup(t, "damaged", change[0])
				s.refuse(t, "damaged", db, "v2.9.9")
				if !installed {
					noPublication(t, db)
				} else {
					_, err := operations.ClassifyAuthority(ctx, operationspg.NewAuthorityRepository(db, storage.NewRLS()))
					require.ErrorIs(t, err, operations.ErrAuthorityBlocked)
				}
				s.setup(t, "damaged", change[1])
			}
			v3Startup(t, db, domain.V3Upgrade)
		}
		s.setup(t, "damaged", "DELETE FROM v2_compatibility_markers WHERE marker_kind='topic_storage'")
		s.refuse(t, "damaged", db, "v2.9.9")
		s.setup(t, "damaged", "DELETE FROM v2_compatibility_markers WHERE marker_kind='v3_upgrade'")
		s.refuse(t, "damaged", db, "v3 authority")
	})
	t.Run("zero", func(t *testing.T) {
		db := s.open(t, "zero_state", "")
		s.setup(t, "zero_state", "CREATE EXTENSION pg_stat_statements")
		m, err := storage.NewMigrator(db)
		require.NoError(t, err)
		_, original := s.dump(t, "zero_state", "--format=plain")
		pending, err := m.HasPending(ctx)
		require.NoError(t, err)
		require.True(t, pending)
		_, afterPending := s.dump(t, "zero_state", "--format=plain")
		require.Empty(t, schemaDiff(t, original, afterPending))
		func() {
			var output bytes.Buffer
			defer log.SetOutput(log.Writer())
			defer log.SetFlags(log.Flags())
			defer log.SetPrefix(log.Prefix())
			log.SetOutput(&output)
			log.SetFlags(0)
			log.SetPrefix("")
			require.NoError(t, m.Status(ctx))
			require.Equal(t, "20261226010001 pending\n", output.String())
		}()
		_, afterStatus := s.dump(t, "zero_state", "--format=plain")
		require.Empty(t, schemaDiff(t, original, afterStatus))
		pool, err := db.DB()
		require.NoError(t, err)
		_, err = goose.EnsureDBVersionContext(ctx, pool)
		require.NoError(t, err)
		require.NoError(t, db.Exec("CREATE TABLE unrelated(id int)").Error)
		s.refuse(t, "zero_state", db, "catalog")
		require.NoError(t, db.Exec("DROP TABLE unrelated").Error)
		tx, err := pool.BeginTx(ctx, nil)
		require.NoError(t, err)
		_, err = tx.ExecContext(ctx, "INSERT INTO goose_db_version(version_id,is_applied) VALUES ($1,true)", storage.V3EntryVersion)
		require.NoError(t, err)
		require.NoError(t, tx.Rollback())
		noPublication(t, db)
		v3Startup(t, db, domain.V3Fresh)
		var ids []int64
		require.NoError(t, db.Raw("SELECT id FROM goose_db_version ORDER BY id").Scan(&ids).Error)
		require.Equal(t, []int64{1, 3}, ids)
		s.setup(t, "zero_state", "UPDATE private_memory_migration_state SET source_fingerprint=NULL")
		s.refuse(t, "zero_state", db, "initialization")
	})
	t.Run("interrupted", func(t *testing.T) {
		for _, loss := range []bool{false, true} {
			name := "cancelled"
			if loss {
				name = "lost_session"
			}
			db := s.open(t, name, "")
			logs := newProgressLog(t)
			op, cancel := context.WithTimeout(ctx, time.Minute)
			hook := stageHook{logs.logger, func(stage string) {
				if stage != "publish" {
					return
				}
				if !loss {
					cancel()
					return
				}
				var killed bool
				require.NoError(t, db.Raw(`SELECT pg_terminate_backend(pid) FROM pg_locks
 WHERE locktype='advisory' AND granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
 AND objid=? AND pid<>pg_backend_pid()`, gooselock.DefaultLockID).Row().Scan(&killed))
				require.True(t, killed)
			}}
			err := RunUp(op, db, time.Minute, hook)
			cancel()
			require.Error(t, err)
			assertV3Failure(t, logs, "publish", "v2_compatibility_markers", "empty", "rolled_back")
			noPublication(t, db)
			var absent bool
			require.NoError(t, db.Raw("SELECT to_regclass('public.teams') IS NULL").Row().Scan(&absent))
			require.True(t, absent)
			v3Startup(t, db, domain.V3Fresh)
			assertMarkerProtected(t, db)
		}
	})
	t.Run("concurrent", func(t *testing.T) {
		db := s.open(t, "competing", "")
		pool, err := db.DB()
		require.NoError(t, err)
		conn, err := pool.Conn(ctx)
		require.NoError(t, err)
		defer conn.Close()
		_, err = conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", gooselock.DefaultLockID)
		require.NoError(t, err)
		logs := newProgressLog(t)
		start := make(chan struct{})
		done := make(chan error, 2)
		go func() {
			done <- RunUp(ctx, db, time.Minute, stageHook{logs.logger, func(stage string) {
				if stage == "lock" {
					close(start)
				}
			}})
		}()
		select {
		case <-start:
		case <-time.After(20 * time.Second):
			t.Fatal("installer did not reach lock")
		}
		require.Eventually(t, func() bool {
			var waiting bool
			err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database()
 AND pid<>pg_backend_pid() AND query LIKE 'SELECT pg_try_advisory_lock%')`).Scan(&waiting)
			return err == nil && waiting
		}, 10*time.Second, 50*time.Millisecond)
		_, err = conn.ExecContext(ctx, `CREATE TABLE late_object(id int)`)
		require.NoError(t, err)
		_, before := s.dump(t, "competing", "--format=plain")
		_, err = conn.ExecContext(ctx, "SELECT pg_advisory_unlock($1)", gooselock.DefaultLockID)
		require.NoError(t, err)
		require.ErrorIs(t, <-done, storage.ErrInvalidMigrationState)
		assertV3Failure(t, logs, "locked_admission", "catalog", "empty", "not_started")
		_, after := s.dump(t, "competing", "--format=plain")
		require.Empty(t, schemaDiff(t, before, after))
		_, err = conn.ExecContext(ctx, "DROP TABLE late_object")
		require.NoError(t, err)
		for range 2 {
			go func() { done <- RunUp(ctx, db, time.Minute, logs.logger) }()
		}
		for range 2 {
			require.NoError(t, <-done)
		}
		v3Startup(t, db, domain.V3Fresh)
	})
	t.Run("fence", func(t *testing.T) {
		db := s.open(t, "fenced", "")
		checkStartup(t, db)
		logs := newProgressLog(t)
		var before string
		hook := stageHook{logs.logger, func(stage string) {
			if stage != "fence" {
				return
			}
			require.NoError(t, db.Exec("ALTER POLICY remember_submitted_items_select ON remember_submitted_items USING(false)").Error)
			_, before = s.dump(t, "fenced", "--format=plain")
		}}
		require.ErrorIs(t, RunUp(ctx, db, time.Minute, hook), storage.ErrInvalidMigrationState)
		assertV3Failure(t, logs, "fenced_admission", "remember_submitted_items", "v2.9.9", "rolled_back")
		_, after := s.dump(t, "fenced", "--format=plain")
		require.Empty(t, schemaDiff(t, before, after))
		noPublication(t, db)
	})
	t.Run("retirement", func(t *testing.T) {
		fresh, upgraded := s.open(t, "remove_fresh", ""), s.open(t, "remove_upgrade", "")
		checkStartup(t, upgraded)
		v3Startup(t, fresh, domain.V3Fresh)
		v3Startup(t, upgraded, domain.V3Upgrade)
		extraMigration(t)
		for name, db := range map[string]*gorm.DB{"remove_fresh": fresh, "remove_upgrade": upgraded} {
			logs := newProgressLog(t)
			run := func() error { return RunMigrationControlRetirement(ctx, db, time.Minute, logs.logger) }
			require.Error(t, run())
			assertNextMigration(t, db)
			s.approveRetirement(t, name)
			s.setup(t, name, suppressHistory)
			_, guarded := s.dump(t, name, "--format=plain")
			require.ErrorIs(t, run(), storage.ErrInvalidMigrationState)
			_, refused := s.dump(t, name, "--format=plain")
			require.Empty(t, schemaDiff(t, guarded, refused))
			s.setup(t, name, restoreHistory)
			s.setup(t, name, `CREATE SCHEMA rehearsal;
 CREATE FUNCTION rehearsal.inject_failure() RETURNS event_trigger LANGUAGE plpgsql AS $$
 BEGIN
 IF current_setting('rehearsal.drop_count',true) = '1' THEN RAISE EXCEPTION 'interrupted'; END IF;
 PERFORM set_config('rehearsal.drop_count','1',true);
 END $$;
 CREATE EVENT TRIGGER fail_retirement ON ddl_command_start WHEN TAG IN ('DROP TABLE') EXECUTE FUNCTION rehearsal.inject_failure()`)
			_, before := s.dump(t, name, "--format=plain")
			require.ErrorContains(t, run(), "SQLSTATE P0001")
			_, after := s.dump(t, name, "--format=plain")
			require.Empty(t, schemaDiff(t, before, after))
			s.setup(t, name, "DROP EVENT TRIGGER fail_retirement; DROP FUNCTION rehearsal.inject_failure(); DROP SCHEMA rehearsal")
			require.NoError(t, run())
			assertRetired(t, db, storage.V3RetirementVersion)
			before = v3History(t, db, storage.V3EntryVersion+1)
			require.NoError(t, run())
			pool, err := db.DB()
			require.NoError(t, err)
			require.NoError(t, pool.Close())
			db = s.connect(t, name, "schema_owner")
			origin := domain.V3Fresh
			if name == "remove_upgrade" {
				origin = domain.V3Upgrade
			}
			v3Startup(t, db, origin)
			require.Equal(t, before, v3History(t, db, storage.V3EntryVersion+1))
			assertRetired(t, db, storage.V3RetirementVersion)
			assertNextMigration(t, db)
		}
	})
	t.Run("restore", func(t *testing.T) {
		db := s.open(t, "stopped", "")
		fixture := v3Checkpoint(t, db, true)
		before := preservedData(t, db, true)
		file, _ := s.dump(t, "stopped", "--format=plain")
		restored := s.open(t, "restored_checkpoint", file)
		require.Equal(t, before, preservedData(t, restored, true))
		v3Startup(t, db, domain.V3Upgrade)
		v3Startup(t, restored, domain.V3Upgrade)
		require.Equal(t, before, preservedData(t, restored, true))
		fixture.verify(t, restored)
		assertMarkerProtected(t, restored)
	})
}

// Use the real converted fixture. Change the report and the fingerprint together
// so the state is internally consistent but the operator's guard is stale.
func (s schemaCluster) verifyPrivateGuard(t *testing.T, db *gorm.DB) {
	t.Helper()
	ctx := t.Context()
	change := func(value string) {
		require.NoError(t, storage.NewRLS().WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			return tx.Exec(`UPDATE private_memory_migration_state
 SET source_fingerprint=?,report=jsonb_set(report,'{source_fingerprint}',to_jsonb(?::text)) WHERE singleton`, value, value).Error
		}))
	}
	var expected string
	require.NoError(t, storage.NewRLS().WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Raw("SELECT source_fingerprint FROM private_memory_migration_state WHERE singleton").Row().Scan(&expected)
	}))
	require.Regexp(t, `^sha256:[0-9a-f]{64}$`, expected)
	for _, stage := range []string{"locked_admission", "fenced_admission"} {
		logs := newProgressLog(t)
		var before string
		hook := stageHook{logs.logger, func(current string) {
			if current == "locked_admission" && stage == "locked_admission" || current == "fence" && stage == "fenced_admission" {
				change("sha256:" + strings.Repeat("a", 64))
				_, before = s.dump(t, "damaged", "--format=plain")
			}
		}}
		require.ErrorIs(t, RunPrivateMemoryMigration(ctx, db, expected, hook), privacy.ErrPrivateMemoryMigrationBlocked)
		_, after := s.dump(t, "damaged", "--format=plain")
		require.Empty(t, schemaDiff(t, before, after))
		noPublication(t, db)
		outcome := "not_started"
		if stage == "fenced_admission" {
			outcome = "rolled_back"
		}
		assertV3Failure(t, logs, stage, "private_memory_migration_state", "v2.9.9", outcome)
		change(expected)
	}
}

func (s schemaCluster) verifyCascadeGuard(t *testing.T, db *gorm.DB) {
	t.Helper()
	original := schemaCatalog(t, db)
	const cascade = `DO $$ DECLARE name text; BEGIN
 SELECT t.tgname INTO STRICT name FROM pg_trigger t JOIN pg_constraint c ON c.oid=t.tgconstraint
 WHERE t.tgrelid='recall_feedback_events'::regclass AND c.conname='recall_outcomes_recall_id_fkey'
 AND t.tgisinternal AND t.tgtype & 8 = 8;
 EXECUTE format('ALTER TABLE recall_feedback_events %s TRIGGER %I',mode,name); END $$`
	s.setup(t, "damaged", strings.Replace(cascade, ",mode,", ",'DISABLE',", 1))
	require.NotEmpty(t, schemaDiff(t, original, schemaCatalog(t, db)))
	s.refuse(t, "damaged", db, "recall_feedback_events")
	s.setup(t, "damaged", strings.Replace(cascade, ",mode,", ",'ENABLE',", 1))
	require.Empty(t, schemaDiff(t, original, schemaCatalog(t, db)))
}

func assertMarkerProtected(t *testing.T, db *gorm.DB) {
	t.Helper()
	var forced bool
	require.NoError(t, db.Raw(`SELECT relrowsecurity AND relforcerowsecurity AND NOT EXISTS(SELECT FROM pg_policies WHERE policyname='v3_publish')
 FROM pg_class WHERE oid='public.v2_compatibility_markers'::regclass`).Row().Scan(&forced))
	require.True(t, forced)
	require.ErrorContains(t, storage.NewRLS().WithSystemTx(t.Context(), db, func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO v2_compatibility_markers(marker_kind,version,status) VALUES('v3_upgrade','dense-mem.v3.entry.v1','compatible')`).Error
	}), "42501")
}
