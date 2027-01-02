//go:build integration

package migrationapp

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledgepg "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/operations"
	operationspg "github.com/markhuangai/dense-mem/internal/operations/postgres"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"
	privacypg "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	trace "github.com/markhuangai/dense-mem/internal/trace/contract"
	tracepg "github.com/markhuangai/dense-mem/internal/trace/postgres"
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

func (s schemaCluster) refuseLineage(t *testing.T, name string, db *gorm.DB, installed bool, object string) {
	t.Helper()
	s.refuse(t, name, db, object)
	if !installed {
		noPublication(t, db)
		return
	}
	_, err := operations.ClassifyAuthority(t.Context(), operationspg.NewAuthorityRepository(db, storage.NewRLS()))
	require.ErrorIs(t, err, operations.ErrAuthorityBlocked)
}

func TestV3Recovery(t *testing.T) {
	s := newSchemaCluster(t)
	ctx := t.Context()
	t.Run("refusal", func(t *testing.T) {
		db := s.open(t, "damaged", "")
		require.NoError(t, storage.RunV2Fixture(ctx, db, "before-private"))
		rls := storage.NewRLS()
		team, owners, ingests := testfixture.SeedLegacyPrivateHistory(t, db, rls, 2)
		// Retention may remove an invocation after conversion. A partial
		// restore that brings its bytes back without their space must fail.
		invocation := uuid.New()
		insertInvocation := func(space bool) {
			t.Helper()
			require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
				result := tx.Exec(`INSERT INTO remember_invocation_diagnostics(team_id,invocation_id,owner_profile_id,space_id,space_generation,outcome,request_bytes,created_at,expires_at)
         SELECT team_id,?,owner_profile_id,CASE WHEN ? THEN space_id END,1,'failed',convert_to('{"private":true}','UTF8'),now()-interval '2 days',now()-interval '1 day'
         FROM knowledge_ingests WHERE team_id=? AND ingest_id=?`, invocation, space, team, ingests[1])
				require.NoError(t, result.Error)
				require.EqualValues(t, 1, result.RowsAffected)
				return nil
			}))
		}
		purgeInvocation := func() {
			t.Helper()
			deleted, err := knowledgepg.NewStore(db, rls).PurgeExpiredRememberAttemptDiagnostics(ctx, 100)
			require.NoError(t, err)
			require.Equal(t, 1, deleted)
		}
		insertInvocation(true)
		var original string
		require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			// The mixed-owner audit is archived. The independent session moves
			// to B and must survive erasure of A.
			if err := tx.Exec(`INSERT INTO audit_log(team_id,operation,entity_type,entity_id,actor_profile_id,before_payload,memory_space_id)
                SELECT team_id,'PRIVATE_WRITE',kind,ingest_id,owner_profile_id,'{"private":true}',space_id
                FROM knowledge_ingests CROSS JOIN (VALUES ('memory'),('relationship')) AS audit(kind)
                WHERE team_id=? AND ingest_id=?`, team, ingests[0]).Error; err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO recall_feedback_events(recall_id,team_id,profile_id,space_id,space_generation,query,feedback_comment)
                SELECT 'rec_mixed_history',team_id,owner_profile_id,space_id,1,'private query','private feedback'
                FROM knowledge_ingests WHERE team_id=? AND ingest_id=?`, team, ingests[1]).Error; err != nil {
				return err
			}
			if err := testfixture.InsertLegacyAssessment(tx, team, ingests[0]); err != nil {
				return err
			}
			// The case and its positions can survive a restore missing only the opening event.
			if err := tx.Exec(`WITH opened AS (
             INSERT INTO evidence_conflict_cases(team_id,space_id,space_generation,case_key)
             SELECT team_id,space_id,1,'private conflict' FROM knowledge_ingests WHERE team_id=? AND ingest_id=?
             RETURNING team_id,conflict_id,space_id
         ), positions AS (
             INSERT INTO evidence_conflict_positions(team_id,conflict_id,space_id,space_generation,position_key,
               canonical_evidence_id,canonical_owner_profile_id,occurrence_id,occurrence_owner_profile_id,quote,span_start,span_end,authority,submitted)
             SELECT c.team_id,c.conflict_id,c.space_id,1,o.occurrence_id::text,
               o.canonical_fragment_id,o.canonical_owner_profile_id,o.occurrence_id,o.owner_profile_id,'original',0,8,'primary',o.owner_profile_id=?
             FROM opened c JOIN evidence_occurrences o USING (team_id,space_id)
         )
         INSERT INTO evidence_conflict_events(team_id,conflict_id,space_id,space_generation,ordinal,action,status_after,case_version,actor_kind)
         SELECT team_id,conflict_id,space_id,1,1,'opened','open',1,'system' FROM opened`, team, ingests[0], owners[0]).Error; err != nil {
				return err
			}
			if err := tx.Exec(`WITH submissions AS (
                INSERT INTO session_submissions(team_id,owner_profile_id,space_id,space_generation,submission_id,idempotency_key,request_hash,intake,prior_context,new_event_indices,accepted_event_count,duplicate_event_count,result)
                SELECT team_id,owner_profile_id,space_id,1,gen_random_uuid(),legacy.key,'sha256:'||repeat('a',64),'{}','[]','[0]',1,0,legacy.result
                FROM knowledge_ingests CROSS JOIN (VALUES ('legacy-session',NULL::jsonb),
                     ('finished-session','{"contract_version":"dense-mem.v2.7.0","processing_state":"completed"}'::jsonb)) legacy(key,result)
                WHERE team_id=? AND ingest_id=? RETURNING team_id,owner_profile_id,space_id,space_generation,submission_id
            )
            INSERT INTO session_extraction_checkpoints(team_id,owner_profile_id,space_id,space_generation,submission_id,window_index,body)
            SELECT submissions.*,window_index,'{}' FROM submissions CROSS JOIN (VALUES (-1),(0)) windows(window_index)`, team, ingests[1]).Error; err != nil {
				return err
			}
			// B cites A's fragment. Conversion gives B a supporting copy
			// that remains addressable by the original Evidence ID.
			return tx.Raw(`INSERT INTO evidence_occurrences(team_id,occurrence_id,canonical_fragment_id,canonical_owner_profile_id,
				ingest_id,owner_profile_id,space_id,space_generation,evidence_index,content,content_hash)
				SELECT team_id,gen_random_uuid(),fragment_id,owner_profile_id,?,?,space_id,1,1,content,content_hash
				FROM evidence_fragments WHERE team_id=? AND ingest_id=? RETURNING canonical_fragment_id`,
				ingests[1], owners[1], team, ingests[0]).Row().Scan(&original)
		}))
		require.NoError(t, storage.RunV2Fixture(ctx, db, "move-private"))
		require.NoError(t, storage.RunV2Fixture(ctx, db, "evidence"))
		checkStartup(t, db)
		purgeInvocation()
		var member, space uuid.UUID
		var generation int64
		var copied string
		require.NoError(t, rls.WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
			return tx.Raw(`SELECT s.owner_membership_id,s.id,s.generation,o.canonical_fragment_id
				FROM evidence_occurrences o JOIN memory_spaces s ON s.team_id=o.team_id AND s.id=o.space_id
				WHERE o.team_id=? AND o.ingest_id=? AND o.evidence_index=1`, team, ingests[1]).
				Row().Scan(&member, &space, &generation, &copied)
		}))
		require.NotEqual(t, original, copied)
		traceCopy := func() {
			t.Helper()
			tracePrivateCopy(t, db, team, owners[1], member, space, generation, original, copied)
		}
		traceCopy()
		// v2.7 marked only relationship projections. Evidence-only cleanup
		// removed those mappings, leaving every surviving local flag false.
		file, _ := s.dump(t, "damaged", "--format=plain")
		early := s.open(t, "early_projection", file)
		s.setup(t, "early_projection", "UPDATE private_memory_migration_records SET projection_rebuilt=false")
		v3Startup(t, early, domain.V3Upgrade)
		tracePrivateCopy(t, early, team, owners[1], member, space, generation, original, copied)
		require.NoError(t, rls.WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
			var retained int
			require.NoError(t, tx.Raw(`SELECT count(*) FROM session_extraction_checkpoints WHERE team_id=?`, team).Row().Scan(&retained))
			require.Equal(t, 1, retained)
			return nil
		}))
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
		traceImport := s.addImportedMapping(t, "damaged", db)
		traceImport()
		// Retained receipts must agree both before entry and after reopening.
		s.setup(t, "damaged", `COPY private_memory_migration_state TO '/tmp/private-receipt'`)
		const restorePrivate = `DELETE FROM private_memory_migration_state; COPY private_memory_migration_state FROM '/tmp/private-receipt'`
		const liveCopy = ` WHERE source_table='evidence_fragments' AND supporting_copy AND NOT sealed AND purged_at IS NULL AND projection_rebuilt`
		for _, installed := range []bool{false, true} {
			restoreMappings := restoreMappingFixture(installed)
			for _, table := range []string{"session_extraction_checkpoints", "semantic_assessments", "evidence_conflict_events"} {
				// Restore the complete catalog and all other data. Re-inserting
				// an assessment into a live database would rederive its space.
				backup, _ := s.dump(t, "damaged", "--exclude-table-data=public."+table)
				name := fmt.Sprintf("missing_%s_%t", table, installed)
				restored := s.open(t, name, backup)
				s.refuseLineage(t, name, restored, installed, "private_memory_migration_records")
				if table == "semantic_assessments" {
					// The trigger must inherit the active
					// ingest's space, even if an insert supplies a sealed placement.
					// Exercise this both before entry and after the upgrade.
					s.setup(t, "damaged", `COPY semantic_assessments TO '/tmp/assessment'`)
					s.setup(t, name, `COPY semantic_assessments FROM '/tmp/assessment'`)
					var inherited bool
					require.NoError(t, rls.WithSystemReadOnlyRepeatableTx(ctx, restored, func(tx *gorm.DB) error {
						return tx.Raw(`SELECT a.space_id=i.space_id AND a.space_generation=i.space_generation
                            FROM semantic_assessments a JOIN knowledge_ingests i
                              ON i.team_id=a.team_id AND i.ingest_id=a.attempt_id
                            WHERE a.team_id=? AND a.attempt_id=?`, team, ingests[0]).Row().Scan(&inherited)
					}))
					require.True(t, inherited)
					s.refuseLineage(t, name, restored, installed, "private_memory_migration_records")
				}
			}
			insertInvocation(false)
			s.refuseLineage(t, "damaged", db, installed, "private_memory_migration_records")
			purgeInvocation()
			s.verifyCascadeGuard(t, db)
			s.verifyCopyHandles(t, "damaged", db, installed, liveCopy)
			s.verifyImportedHandles(t, "damaged", db, installed)
			for _, table := range []string{"evidence_fragments", "knowledge_ingests", "session_submissions"} {
				s.setup(t, "damaged", `UPDATE private_memory_migration_records m SET original_membership_ids=ARRAY[(
                    SELECT u.id FROM team_memberships u WHERE u.team_id=m.team_id AND u.id<>m.destination_membership_id LIMIT 1)]
                    WHERE NOT supporting_copy AND projection_rebuilt AND source_table='`+table+`'`)
				s.refuseLineage(t, "damaged", db, installed, "private_memory_migration_records")
				s.setup(t, "damaged", restoreMappings)
			}
			for _, table := range []string{"audit_log", "recall_feedback_events"} {
				for _, change := range []string{"original_membership_ids=original_membership_ids[1:1]", "purged_at=now()", "destination_key=jsonb_build_array(gen_random_uuid())"} {
					if installed && table == "recall_feedback_events" && change == "purged_at=now()" {
						continue
					} // The payload no longer exists for comparison.
					s.setup(t, "damaged", "UPDATE private_memory_migration_records SET "+change+" WHERE source_table='"+table+"'")
					object := "private_memory_migration_records"
					if installed && table == "audit_log" && strings.HasPrefix(change, "destination_key=") {
						object = "team_deletions"
					}
					s.refuseLineage(t, "damaged", db, installed, object)
					s.setup(t, "damaged", restoreMappings)
				}
			}
			for _, change := range [][3]string{
				// Model the tail of a truncated report. The second writer is
				// still independently known from the converted ingests.
				{`UPDATE private_memory_migration_state SET report=report||jsonb_build_object(
                    'ownership_mappings_truncated',true,'ownership_mappings',jsonb_build_array(report->'ownership_mappings'->0));
                    UPDATE private_memory_migration_records SET original_membership_ids=original_membership_ids[1:1] WHERE source_table='audit_log'`,
					restoreMappings + "; " + restorePrivate, "private_memory_migration_records"},
				{`UPDATE private_memory_migration_records SET purged_at=now() WHERE source_table='session_submissions'`, restoreMappings, "private_memory_migration_records"},
				{`UPDATE private_memory_migration_records SET destination_key=jsonb_build_array(team_id,gen_random_uuid())` + liveCopy, restoreMappings, "private_memory_migration_records"},
				{`UPDATE private_memory_migration_records SET source_key=jsonb_build_array(team_id,gen_random_uuid())` + liveCopy, restoreMappings, "private_memory_migration_records"},
				{`UPDATE private_memory_migration_records SET destination_key='[]'` + liveCopy, restoreMappings, "private_memory_migration_records"},
				{`UPDATE private_memory_migration_records SET source_key=jsonb_build_array(team_id,'invalid')` + liveCopy, restoreMappings, "private_memory_migration_records"},
				{`UPDATE private_memory_migration_records SET destination_key=jsonb_build_array(gen_random_uuid(),destination_key->1)` + liveCopy, restoreMappings, "private_memory_migration_records"},
				{`DELETE FROM private_memory_migration_records WHERE record_id=(SELECT record_id FROM private_memory_migration_records WHERE projection_rebuilt AND source_table NOT IN ('audit_log','search_documents') LIMIT 1)`, restoreMappings},
				{`UPDATE private_memory_migration_state SET report=jsonb_set(report,'{tables}','{}') WHERE singleton`, restorePrivate},
				{`UPDATE private_memory_migration_state SET report=report-'tables' WHERE singleton`, restorePrivate},
				{`UPDATE private_memory_migration_state SET source_fingerprint=NULL,report='{}' WHERE singleton`, restorePrivate},
				{`UPDATE private_memory_migration_state SET report=jsonb_set(report,'{blockers}','["unresolved"]') WHERE singleton`, restorePrivate},
				{`UPDATE private_memory_migration_state SET report=report-'planner_version' WHERE singleton`, restorePrivate},
				{`COPY (DELETE FROM private_memory_migration_constraints WHERE (table_name,constraint_name)=
				 (SELECT table_name,constraint_name FROM private_memory_migration_constraints LIMIT 1) RETURNING *) TO '/tmp/missing-constraint'`,
					`COPY private_memory_migration_constraints FROM '/tmp/missing-constraint'`},
				{`UPDATE private_memory_migration_records SET projection_rebuilt=false WHERE record_id=
				  (SELECT record_id FROM private_memory_migration_records WHERE projection_rebuilt LIMIT 1)`, restoreMappings},
				{`UPDATE private_memory_migration_records SET completed=false WHERE record_id=(SELECT record_id FROM private_memory_migration_records LIMIT 1)`, restoreMappings},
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
				{`UPDATE data_migration_checkpoints SET batch_count=0 WHERE migration_version=20261125010001`,
					`UPDATE data_migration_checkpoints SET batch_count=1 WHERE migration_version=20261125010001`},
			} {
				s.setup(t, "damaged", change[0])
				if installed && change[2] == "" {
					if strings.Contains(change[0], "private_memory_migration_records") {
						s.refuseLineage(t, "damaged", db, true, "private_memory_migration_records")
					} else {
						assertHistoricalOnly(t, db)
					}
				} else {
					s.refuseLineage(t, "damaged", db, installed, cmp.Or(change[2], "v2.9.9"))
				}
				s.setup(t, "damaged", change[1])
			}
			v3Startup(t, db, domain.V3Upgrade)
			traceCopy()
			traceImport()
		}
		// A changed display owner leaves the source fingerprint and membership
		// intact. Normal startup trusts the v3 proof, strict commands must refuse.
		var fingerprint string
		require.NoError(t, rls.WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
			return tx.Raw("SELECT source_fingerprint FROM private_memory_migration_state WHERE singleton").Row().Scan(&fingerprint)
		}))
		require.NotEmpty(t, fingerprint)
		require.NoError(t, RunPrivateMemoryMigration(ctx, db, fingerprint, newProgressLog(t).logger))
		s.setup(t, "damaged", `UPDATE private_memory_migration_state SET report=jsonb_set(report,
          '{ownership_mappings,0,original_owner_id}',to_jsonb(gen_random_uuid())) WHERE singleton`)
		assertHistoricalOnly(t, db)
		require.ErrorContains(t, RunPrivateMemoryMigration(ctx, db, fingerprint, newProgressLog(t).logger), "historical writer inventory changed")
		require.ErrorContains(t, RunMigrationControlRetirement(ctx, db, time.Minute, newProgressLog(t).logger), "historical writer inventory changed")
		s.setup(t, "damaged", restorePrivate)

		// The event is gone but its mapping still verifies.
		v3Startup(t, db, domain.V3Upgrade)
		s.setup(t, "damaged", "DELETE FROM v2_compatibility_markers WHERE marker_kind='topic_storage'")
		assertHistoricalOnly(t, db)
		s.setup(t, "damaged", "DELETE FROM v2_compatibility_markers WHERE marker_kind='v3_upgrade'")
		s.refuse(t, "damaged", db, "v3 authority")
	})
	t.Run("hold_pages", func(t *testing.T) { s.verifyHoldPages(t) })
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
			require.Equal(t, "20261226010001 pending\n20261228010000 pending\n20261229031632 pending\n20261229032116 pending\n20261229180059 pending\n20261230121500 pending\n20261231135819 pending\n20270102155427 pending\n20270102191700 pending\n20270102191701 pending\n20270102191702 pending\n", output.String())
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
		storage.StopAtIntegrityForTest(t, db)
		traceImport := s.addImportedMapping(t, "zero_state", db)
		verifyOrders := s.interruptedOrders(t, "zero_state", db)
		v3Startup(t, db, domain.V3Fresh)
		verifyOrders()
		var ids []int64
		require.NoError(t, db.Raw("SELECT id FROM goose_db_version ORDER BY id").Scan(&ids).Error)
		require.Equal(t, []int64{1, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13}, ids)
		traceImport()
		// A restore without the historical origin would misattribute these mappings.
		backup, _ := s.dump(t, "zero_state", "--exclude-table-data=public.historical_team_origins")
		s.refuseLineage(t, "missing_origin", s.open(t, "missing_origin", backup), true, "v3_local_history")
		s.verifyImportedHandles(t, "zero_state", db, true)
		v3Startup(t, db, domain.V3Fresh)
		traceImport()
		// A pending erasure seals the space one generation ahead of its retained data.
		s.setup(t, "zero_state", `UPDATE memory_spaces SET lifecycle_state='sealed',generation=generation+1,sealed_at=now()
			WHERE id IN (SELECT destination_space_id FROM private_memory_migration_records)`)
		v3Startup(t, db, domain.V3Fresh)
		s.setup(t, "zero_state", "UPDATE private_memory_migration_state SET source_fingerprint=NULL")
		assertHistoricalOnly(t, db)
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

		oauthDB := s.open(t, "oauth_lock", "")
		storage.StopAtIntegrityForTest(t, oauthDB)
		history := v3History(t, oauthDB, storage.V3IntegrityVersion)
		lock := oauthDB.Begin()
		require.NoError(t, lock.Error)
		require.NoError(t, lock.Exec("LOCK TABLE sso_providers IN ACCESS SHARE MODE").Error)
		logs = newProgressLog(t)
		err := RunUp(ctx, oauthDB, time.Minute, logs.logger)
		require.NoError(t, lock.Rollback().Error)
		require.ErrorContains(t, err, "lock timeout")
		assertV3Failure(t, logs, "fence", "application_tables", domain.V3Fresh+"/20261228010000", "rolled_back")
		require.Equal(t, history, v3History(t, oauthDB, storage.V3OAuthRetirementVersion))
		v3Startup(t, oauthDB, domain.V3Fresh)
	})
	t.Run("retirement", func(t *testing.T) {
		fresh, upgraded := s.open(t, "remove_fresh", ""), s.open(t, "remove_upgrade", "")
		v3Checkpoint(t, upgraded, true)
		v3Startup(t, fresh, domain.V3Fresh)
		v3Startup(t, upgraded, domain.V3Upgrade)
		extraMigration(t)
		for name, db := range map[string]*gorm.DB{"remove_fresh": fresh, "remove_upgrade": upgraded} {
			logs := newProgressLog(t)
			run := func() error { return RunMigrationControlRetirement(ctx, db, time.Minute, logs.logger) }
			require.ErrorContains(t, run(), "latest migration run lacks approved detached-release retirement preflight")
			assertNextMigration(t, db)
			admin := s.approveRetirement(t, name)
			if !t.Run(name, func(t *testing.T) {
				s.checkRetirementGuards(t, name, admin, run)
			}) {
				return
			}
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
			backup, _ := s.dump(t, name, "--format=plain")
			_, approved := s.dump(t, name, "--data-only")
			markers := retirementMarkers(t, db)
			require.NoError(t, run())
			assertRetired(t, db, storage.V3RetirementVersion)
			require.Equal(t, markers, retirementMarkers(t, db))
			before = v3History(t, db, storage.V3SpaceProofVersion+1)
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
			require.Equal(t, before, v3History(t, db, storage.V3SpaceProofVersion+1))
			assertRetired(t, db, storage.V3RetirementVersion)
			assertNextMigration(t, db)
			require.Equal(t, markers, retirementMarkers(t, db))

			// A stopped-writer backup must restore the populated controls. A
			// normal startup must leave them for the separate maintenance command.
			restored := s.open(t, name+"_restored", backup)
			v3Startup(t, restored, origin)
			_, actual := s.dump(t, name+"_restored", "--data-only")
			// pg_dump can reorder mutually referencing tables after restore.
			// Compare complete sections so each COPY stays with its rows.
			const section = "\n--\n-- "
			require.ElementsMatch(t, strings.Split(approved, section), strings.Split(actual, section))
			require.NoError(t, RunMigrationControlRetirement(ctx, restored, time.Minute, logs.logger))
			assertRetired(t, restored, storage.V3RetirementVersion)
			require.Equal(t, markers, retirementMarkers(t, restored))
		}
	})
	t.Run("restore", func(t *testing.T) {
		db := s.open(t, "stopped", "")
		// Goose retained the v0.1 rows when v1 renumbered the migrations.
		pool, err := db.DB()
		require.NoError(t, err)
		_, err = goose.EnsureDBVersionContext(ctx, pool)
		require.NoError(t, err)
		require.NoError(t, db.Exec(`INSERT INTO goose_db_version(version_id,is_applied) VALUES
            (2024010101,true),(2024010102,true),(2024010104,true),(2024010105,true),
            (2024010106,true),(2024010107,true),(2024010108,true)`).Error)
		fixture := v3Checkpoint(t, db, true)
		assertDefaultsAndReceipts(t, db, "https://example.org/dense", 181)
		history := v3History(t, db, 20261223120001)
		s.setup(t, "stopped", "UPDATE goose_db_version SET version_id=2024010103 WHERE version_id=2024010104")
		s.refuse(t, "stopped", db, "goose_db_version")
		s.setup(t, "stopped", "UPDATE goose_db_version SET version_id=2024010104 WHERE version_id=2024010103")
		s.setup(t, "stopped", "CREATE EXTENSION hstore")
		s.refuse(t, "stopped", db, "extensions")
		s.setup(t, "stopped", "DROP EXTENSION hstore; CREATE SCHEMA other; CREATE EXTENSION pg_prewarm SCHEMA other")
		s.refuse(t, "stopped", db, "extensions")
		s.setup(t, "stopped", "ALTER EXTENSION pg_prewarm SET SCHEMA public; DROP SCHEMA other")
		// A dump can omit explicitly stored default grants. An empty ACL is different.
		const guard = "guard_search_index_generation_lifecycle()"
		require.NoError(t, db.Exec("REVOKE EXECUTE ON FUNCTION "+guard+" FROM PUBLIC, CURRENT_USER").Error)
		s.refuse(t, "stopped", db, "function:"+guard)
		require.NoError(t, db.Exec("GRANT EXECUTE ON FUNCTION "+guard+" TO CURRENT_USER, PUBLIC").Error)
		before := preservedData(t, db, true)
		file, _ := s.dump(t, "stopped", "--format=plain")
		restored := s.open(t, "restored_checkpoint", file)
		require.Equal(t, before, preservedData(t, restored, true))
		// Restore each supported predecessor before resuming the remaining steps.
		StopAtV3Entry(t, db)
		AdvanceToV3Integrity(t, db)
		file, _ = s.dump(t, "stopped", "--format=plain")
		integrity := s.open(t, "restored_integrity", file)
		AdvanceToV3OAuthRetirement(t, db)
		file, _ = s.dump(t, "stopped", "--format=plain")
		oauth := s.open(t, "restored_oauth", file)
		AdvanceToV3Deletion(t, db)
		stopAfterNextCommit(t, db, storage.V3LocalHistoryVersion)
		file, prefix := s.dump(t, "stopped", "--format=plain")
		localHistory := s.open(t, "restored_local_history", file)
		// Interrupt after the marker rename and catalog drop. Both schema and
		// data must match the stopped backup before a retry can proceed.
		s.setup(t, "stopped", `CREATE SCHEMA interrupt;
 CREATE FUNCTION interrupt.stop() RETURNS event_trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'grouping interruption canary'; END $$;
 CREATE EVENT TRIGGER interrupt_drop ON ddl_command_end WHEN TAG IN ('DROP TABLE') EXECUTE FUNCTION interrupt.stop()`)
		logs := newProgressLog(t)
		err = RunUp(ctx, db, time.Minute, logs.logger)
		require.ErrorContains(t, err, "SQLSTATE P0001")
		require.NotContains(t, err.Error(), "grouping interruption canary")
		assertV3Failure(t, logs, "separate_groups", "v3_grouping", "v3_upgrade/20261231135819", "rolled_back")
		s.setup(t, "stopped", "DROP EVENT TRIGGER interrupt_drop; DROP FUNCTION interrupt.stop(); DROP SCHEMA interrupt")
		_, after := s.dump(t, "stopped", "--format=plain")
		require.Empty(t, schemaDiff(t, prefix, after))
		v3Startup(t, db, domain.V3Upgrade)
		require.Equal(t, history, v3History(t, db, 20261223120001))
		for _, copyDB := range []*gorm.DB{restored, integrity, oauth, localHistory} {
			v3Startup(t, copyDB, domain.V3Upgrade)
			require.Equal(t, history, v3History(t, copyDB, 20261223120001))
			require.Equal(t, before, preservedData(t, copyDB, true))
			fixture.verifyV3(t, copyDB)
			assertMarkerProtected(t, copyDB)
		}
	})
}

func retirementMarkers(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var snapshot string
	require.NoError(t, storage.NewRLS().WithSystemReadOnlyRepeatableTx(t.Context(), db, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT jsonb_agg(to_jsonb(m) ORDER BY marker_id)::text
 FROM v2_compatibility_markers m`).Row().Scan(&snapshot)
	}))
	require.Contains(t, snapshot, "v2_retirement_fixture")
	return snapshot
}

func (s schemaCluster) checkRetirementGuards(t *testing.T, name string, admin *gorm.DB, run func() error) {
	t.Helper()
	// Only the fixture administrator changes evidence. The command always
	// runs as the restricted schema owner, after all ordinary migrations.
	refuse := func(want string) {
		t.Helper()
		_, before := s.dump(t, name, "--format=plain")
		require.ErrorContains(t, run(), want)
		_, after := s.dump(t, name, "--format=plain")
		require.Empty(t, schemaDiff(t, before, after))
	}
	change := func(query string, args ...any) {
		t.Helper()
		result := admin.Exec(query, args...)
		require.NoError(t, result.Error)
		require.EqualValues(t, 1, result.RowsAffected)
	}
	var checks, metadata string
	require.NoError(t, admin.Raw(`SELECT r.preflight_checks::text, a.metadata::text
 FROM v2_migration_runs r JOIN v2_migration_operator_actions a USING(run_id)
 WHERE a.action='retire_migration_control'`).Row().Scan(&checks, &metadata))
	for _, gate := range []string{"detached_release_deployed", "current_main_rehearsal", "backup_restore_rehearsal", "coordinated_stop", "catalog_preflight"} {
		change("UPDATE v2_migration_runs SET preflight_checks=preflight_checks - ?::text", gate)
		refuse("latest migration run lacks approved detached-release retirement preflight")
		change("UPDATE v2_migration_runs SET preflight_checks=?::jsonb", checks)
		change("UPDATE v2_migration_gate_results SET outcome='fail' WHERE gate_name=?", gate)
		refuse("required operational gate evidence is incomplete")
		change("UPDATE v2_migration_gate_results SET outcome='pass' WHERE gate_name=?", gate)
	}
	for _, field := range []string{"approved_commit", "detached_release_receipt", "current_main_rehearsal", "backup_restore_rehearsal", "coordinated_stop", "node_fence", "catalog_preflight"} {
		if field == "approved_commit" {
			change("UPDATE v2_migration_operator_actions SET metadata=metadata - ?::text", field)
		} else {
			change(`UPDATE v2_migration_operator_actions SET metadata=metadata || jsonb_build_object(?::text,'wrong receipt')`, field)
		}
		refuse("explicit operator authorization is incomplete")
		change("UPDATE v2_migration_operator_actions SET metadata=?::jsonb", metadata)
	}
	change(`UPDATE v2_migration_runs SET preflight_checks=jsonb_set(preflight_checks,'{row_counts,v2_migration_runs}','2')`)
	refuse("approved row-count snapshot")
	change("UPDATE v2_migration_runs SET preflight_checks=?::jsonb", checks)

	change("UPDATE v2_compatibility_markers SET version='wrong' WHERE marker_kind IN ('v3_fresh','v3_upgrade')")
	refuse("v3 authority: invalid origin or integrity receipt")
	change("UPDATE v2_compatibility_markers SET version=? WHERE marker_kind IN ('v3_fresh','v3_upgrade')", domain.V3AuthorityVersion)
	if name == "remove_upgrade" {
		change("UPDATE goose_db_version SET version_id=1 WHERE version_id=20260913010001")
		refuse("complete the pinned v2.9.9 route")
		change("UPDATE goose_db_version SET version_id=20260913010001 WHERE version_id=1")
	}
	s.setup(t, name, "ALTER TABLE knowledge_ingests ADD COLUMN migration_run_id uuid")
	refuse("knowledge_ingests: catalog differs from checkpoint")
	// A restricted schema owner must still refuse a lineage column when
	// another role owns that relation and can hide it from ordinary views.
	s.setup(t, name, "ALTER TABLE knowledge_ingests OWNER TO testuser")
	var hidden bool
	require.NoError(t, admin.Raw("SELECT NOT has_column_privilege('schema_owner','knowledge_ingests','migration_run_id','SELECT')").Row().Scan(&hidden))
	require.True(t, hidden)
	refuse("knowledge_ingests: catalog differs from checkpoint")
	s.setup(t, name, "ALTER TABLE knowledge_ingests OWNER TO schema_owner; ALTER TABLE knowledge_ingests DROP COLUMN migration_run_id")
	s.setup(t, name, `ALTER TABLE knowledge_ingests ADD CONSTRAINT retained_fk FOREIGN KEY(team_id) REFERENCES v2_migration_runs(run_id) NOT VALID`)
	refuse("knowledge_ingests: catalog differs from checkpoint")
	s.setup(t, name, "ALTER TABLE knowledge_ingests DROP CONSTRAINT retained_fk")
	s.setup(t, name, "ALTER TABLE v2_migration_runs ADD COLUMN unexpected text")
	refuse("v2_migration_runs: catalog differs from checkpoint")
	s.setup(t, name, "ALTER TABLE v2_migration_runs DROP COLUMN unexpected")
	// Keep the name and predicate intact. Only the indexed key changes.
	s.setup(t, name, `SET ROLE schema_owner; DROP INDEX v2_migration_corpus_run_ingest_idx;
 CREATE INDEX v2_migration_corpus_run_ingest_idx ON v2_migration_corpus_items (run_id, team_id) WHERE ingest_id IS NOT NULL`)
	refuse("v2_migration_corpus_items: catalog differs from checkpoint")
	s.setup(t, name, `SET ROLE schema_owner; DROP INDEX v2_migration_corpus_run_ingest_idx;
 CREATE INDEX v2_migration_corpus_run_ingest_idx ON v2_migration_corpus_items (run_id, team_id, ingest_id) WHERE ingest_id IS NOT NULL`)
	s.setup(t, name, "CREATE TABLE unexpected_child () INHERITS (v2_migration_runs)")
	refuse("catalog: unexpected object")
	s.setup(t, name, "DROP TABLE unexpected_child")
	s.setup(t, name, "CREATE SCHEMA rehearsal; ALTER TABLE v2_migration_errors SET SCHEMA rehearsal")
	refuse("retirement: detached tables and receipt disagree")
	s.setup(t, name, "ALTER TABLE rehearsal.v2_migration_errors SET SCHEMA public")

	// Outside public, admission passes and the retirement SQL itself must
	// catch both a catalog dependency and an untracked routine reference.
	s.setup(t, name, "CREATE VIEW rehearsal.jobs AS SELECT run_id FROM public.v2_migration_runs")
	refuse("unexpected dependency on retired tables")
	s.setup(t, name, `DROP VIEW rehearsal.jobs;
 CREATE FUNCTION rehearsal.jobs() RETURNS bigint LANGUAGE sql AS 'SELECT count(*) FROM public.v2_migration_runs'`)
	refuse("unexpected retained definition references")
	// Check both trigger directions. An owned trigger changes the admitted
	// catalog. A retained trigger can reference a control only in its arguments.
	s.setup(t, name, `DROP FUNCTION rehearsal.jobs();
 CREATE FUNCTION rehearsal.guard() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
 CREATE TRIGGER added AFTER INSERT ON v2_migration_runs FOR EACH ROW EXECUTE FUNCTION rehearsal.guard()`)
	refuse("v2_migration_runs: catalog differs from checkpoint")
	s.setup(t, name, `DROP TRIGGER added ON v2_migration_runs;
 CREATE TABLE rehearsal.retained(id int);
 CREATE TRIGGER retained AFTER INSERT ON rehearsal.retained FOR EACH ROW EXECUTE FUNCTION rehearsal.guard('v2_migration_runs')`)
	refuse("unexpected retained definition references")
	s.setup(t, name, "DROP TABLE rehearsal.retained; DROP FUNCTION rehearsal.guard(); DROP SCHEMA rehearsal")

	// ACCESS SHARE blocks the exclusive retirement fence on the control tables.
	blocker := admin.Begin()
	require.NoError(t, blocker.Error)
	defer blocker.Rollback()
	require.NoError(t, blocker.Exec("LOCK TABLE v2_migration_runs IN ACCESS SHARE MODE").Error)
	refuse("lock timeout")
}

func tracePrivateCopy(t *testing.T, db *gorm.DB, team, owner, member, space uuid.UUID, generation int64, original, copied string) {
	t.Helper()
	actor := requestctx.WithActor(t.Context(), requestctx.Actor{TeamID: team, OwnerID: owner, IdentityID: owner, MembershipID: member,
		Grants: []string{"read"}, AllowedSpaces: []domain.MemorySpaceAccess{{ID: space, Kind: domain.MemorySpacePrivate, Generation: generation}}})
	result, err := tracepg.New(db, storage.NewRLS()).TraceEvidence(actor, trace.Input{TeamID: team.String(), EvidenceID: original})
	require.NoError(t, err)
	require.Equal(t, copied, result.Evidence.FragmentID)
}

// A different fragment in the same private space passes both UUID and visibility checks.
const redirectPrivateCopy = `UPDATE private_memory_migration_records m SET destination_key=(
 SELECT jsonb_build_array(e.team_id,e.fragment_id) FROM evidence_fragments e
 WHERE e.team_id=m.team_id AND e.space_id=m.destination_space_id AND e.fragment_id::text<>m.destination_key->>1)`

func restoreMappingFixture(installed bool) string {
	const reload = `DELETE FROM private_memory_migration_records; COPY private_memory_migration_records FROM '/tmp/private-mappings'`
	if !installed {
		return reload
	}
	// The omission receipts reference the original mapping IDs. Preserve the
	// current database's receipts while reloading the fixture in one transaction.
	return `CREATE TEMP TABLE saved_omissions ON COMMIT DROP AS TABLE migration_record_omissions;
 DELETE FROM migration_record_omissions; ` + reload + `;
 INSERT INTO migration_record_omissions SELECT * FROM saved_omissions`
}

func (s schemaCluster) verifyImportedHandles(t *testing.T, name string, db *gorm.DB, installed bool) {
	t.Helper()
	const imported = ` WHERE source_table='evidence_fragments' AND NOT projection_rebuilt AND purged_at IS NULL`
	s.setup(t, name, "DELETE FROM private_memory_migration_records"+imported)
	object := "private_memory_migration_records"
	if installed {
		object = "v3_local_history"
	}
	s.refuseLineage(t, name, db, installed, object)
	s.setup(t, name, restoreMappingFixture(installed))
	s.verifyCopyHandles(t, name, db, installed, imported)
}

func (s schemaCluster) verifyCopyHandles(t *testing.T, name string, db *gorm.DB, installed bool, filter string) {
	t.Helper()
	const missingWriter = `UPDATE private_memory_migration_records SET original_membership_ids=ARRAY[gen_random_uuid()]`
	for _, change := range []string{
		missingWriter,
		`UPDATE private_memory_migration_records SET source_table='evidence_fragment'`,
		`UPDATE private_memory_migration_records SET source_table='knowledge_ingests'`,
		`UPDATE private_memory_migration_records SET record_id=gen_random_uuid()`,
		redirectPrivateCopy,
		`UPDATE private_memory_migration_records SET purged_at=now()`,
		`UPDATE private_memory_migration_records SET sealed=true`,
		// Redirect the key and both receipts to another readable fragment.
		`UPDATE private_memory_migration_records m SET (destination_key,replacements)=(
    SELECT jsonb_build_array(e.team_id,e.fragment_id),m.replacements || jsonb_build_object(
      'fragment_id',e.fragment_id,'_historical_ids',jsonb_build_object(m.source_key->>1,e.fragment_id))
    FROM evidence_fragments e WHERE e.team_id=m.team_id AND e.space_id=m.destination_space_id
      AND e.fragment_id::text<>m.destination_key->>1)`,
		`UPDATE private_memory_migration_records SET source_key=jsonb_build_array(team_id,NULL)`,
		`UPDATE private_memory_migration_records SET destination_generation=destination_generation+1`,
		// Both receipts agree with a missing fragment.
		`UPDATE private_memory_migration_records SET destination_key=jsonb_build_array(team_id,missing.id),
		  replacements=jsonb_build_object('fragment_id',missing.id,'_historical_ids',jsonb_build_object(source_key->>1,missing.id))
		  FROM (SELECT gen_random_uuid() id) missing`,
	} {
		s.setup(t, name, change+filter)
		object := "private_memory_migration_records"
		if installed && change == missingWriter {
			object = "team_deletions"
		}
		s.refuseLineage(t, name, db, installed, object)
		s.setup(t, name, restoreMappingFixture(installed))
	}
}

// Exercise access and recovery before the first irreversible retirement.
// A finished purge has no rows left. An interrupted claim must be reclaimable
// even if the old worker stopped on its last attempt.
func (s schemaCluster) interruptedOrders(t *testing.T, name string, db *gorm.DB) func() {
	t.Helper()
	ctx := t.Context()
	rls := storage.NewRLS()
	s.setup(t, name, `SET LOCAL app.tx_mode='system';
 DO $$
 DECLARE team uuid; job uuid; actor uuid; member uuid; space uuid; op uuid; mode text;
 BEGIN
  SELECT team_id,job_id INTO STRICT team,job FROM team_transfer_fences WHERE state='active';
  UPDATE team_transfer_jobs SET phase='released' WHERE id=job;
  FOREACH mode IN ARRAY ARRAY['pending_peer','retirement','purging'] LOOP
   actor:=gen_random_uuid(); member:=gen_random_uuid(); op:=gen_random_uuid();
   INSERT INTO actor_identities(id,kind,team_id) VALUES(actor,'api_client',team);
   INSERT INTO team_memberships(id,team_id,actor_identity_id,maximum_grants)
    VALUES(member,team,actor,ARRAY['read']);
   INSERT INTO membership_grants(membership_id,grant_name) VALUES(member,'read');
   UPDATE memory_spaces SET lifecycle_state='sealed',generation=3,sealed_at=now()
    WHERE owner_membership_id=member RETURNING id INTO STRICT space;
   IF mode<>'purging' THEN
    INSERT INTO credentials(id,actor_identity_id,team_id,key_hash,key_prefix,name,scopes)
     VALUES(actor,actor,team,'fixture',left(actor::text,24),mode,ARRAY['read']);
    INSERT INTO audit_log(team_id,operation,entity_type,entity_id,after_payload,memory_space_id)
     VALUES(team,'UPDATE','api_key',actor::text,'{"name":"renamed"}',space),
           (team,'ROTATE_KEY','api_key',actor::text,'{"changed":true}',space);
   END IF;
   IF mode='pending_peer' THEN
    UPDATE team_memberships SET transfer_access_denied=true WHERE id=member;
   END IF;
   INSERT INTO private_memory_erasure_operations(id,team_id,space_id,space_kind,action,actor_class,reason_code,
    idempotency_scope_hash,request_hash,target_generation,status,last_error_code,manifest_position,attempt_count,worker_id,fence)
   VALUES(op,team,space,'private','erase_private','control',mode,encode(sha256(op::text::bytea),'hex'),repeat('a',64),2,
    CASE WHEN mode='purging' THEN 'processing' ELSE 'queued' END,
    CASE WHEN mode='purging' THEN '' ELSE 'transfer_peer_pending' END,
    CASE WHEN mode='purging' THEN 0 ELSE 30 END,5,CASE WHEN mode='purging' THEN 'stopped' ELSE '' END,5);
   INSERT INTO team_transfer_privacy_operations(id,job_id,local_operation_id,owner_membership_id,
    space_id,generation,request_hash,phase,body)
   VALUES(gen_random_uuid(),job,op,member,space,1,repeat('a',64),
    CASE WHEN mode='purging' THEN mode ELSE 'pending_peer' END,
    CASE WHEN mode<>'purging' THEN '{"local_purged":true,"local_inventory":{"canonical_rows":0,"generation":2},
     "local_result":{"canonical_rows":0,"fragments":0,"rebuild_documents":0,"verification":"private-canary"}}'::jsonb ELSE '{"local_inventory":{"generation":2}}'::jsonb END);
  END LOOP;
 END $$`)
	// Use the ordinary writer to upgrade one sealed erase in place after
	// the local purge. There is no further signed decision from another host.
	var team, credential uuid.UUID
	require.NoError(t, rls.WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Raw("SELECT team_id,id FROM credentials WHERE name='retirement'").Row().Scan(&team, &credential)
	}))
	changed, err := privacypg.NewCredentialDeletionRepository(db, rls).RetireCredential(ctx, team, credential, time.Now().UTC(), &privacypg.CredentialDeletionAuditInput{ActorRole: "control", CorrelationID: uuid.NewString()})
	require.NoError(t, err)
	require.EqualValues(t, 1, changed)
	level, err := observability.ParseLevel("")
	require.NoError(t, err)
	require.Equal(t, observability.LevelTrace, level)
	failure := newProgressLogAt(t, level)
	_, before := s.dump(t, name, "--format=plain")
	require.ErrorContains(t, RunUp(ctx, db, time.Minute, failure.logger), "invalid local purge result")
	assertV3Failure(t, failure, "preflight", "v3_local_history", "v3_fresh/20261228010000", "not_started")
	require.NotContains(t, fmt.Sprint(failure.records(t)), "private-canary")
	_, after := s.dump(t, name, "--format=plain")
	require.Empty(t, schemaDiff(t, before, after))
	require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		var results []struct{ ID, JobID string }
		if err := tx.Raw("SELECT id,job_id FROM team_transfer_privacy_operations WHERE phase='pending_peer'").Scan(&results).Error; err != nil {
			return err
		}
		require.Len(t, results, 2)
		for _, r := range results {
			if err := tx.Exec(`UPDATE team_transfer_privacy_operations SET body=jsonb_set(body,'{local_result,verification}',to_jsonb(?::text)) WHERE id=?`,
				privacy.Hash("dense-mem.transfer-copy-purged.v1", r.ID, r.JobID, "0 0 0"), r.ID).Error; err != nil {
				return err
			}
		}
		return nil
	}))
	// An event for a different key cannot be scrubbed on this order.
	backup, _ := s.dump(t, name, "--format=plain")
	const damaged = "wrong_key_audit"
	copyDB := s.open(t, damaged, backup)
	s.setup(t, damaged, `INSERT INTO audit_log(team_id,operation,entity_type,entity_id,after_payload,memory_space_id)
 SELECT team_id,'UPDATE','api_key',gen_random_uuid()::text,'{"name":"foreign"}',space_id
 FROM private_memory_erasure_operations WHERE reason_code='pending_peer'`)
	_, before = s.dump(t, damaged, "--format=plain")
	require.ErrorContains(t, storage.RunUp(ctx, copyDB), "invalid local purge result")
	_, after = s.dump(t, damaged, "--format=plain")
	require.Empty(t, schemaDiff(t, before, after))
	return func() {
		t.Helper()
		require.NoError(t, rls.WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
			var valid bool
			err := tx.Raw(`SELECT o.status='completed' AND o.completed_at IS NOT NULL AND s.generation=3 AND s.lifecycle_state='active'
    AND m.status='revoked' AND cardinality(m.maximum_grants)=0 AND NOT EXISTS(SELECT FROM membership_grants WHERE membership_id=m.id)
    FROM private_memory_erasure_operations o JOIN memory_spaces s ON s.id=o.space_id
    JOIN team_memberships m ON m.id=s.owner_membership_id WHERE o.reason_code='pending_peer'`).Row().Scan(&valid)
			require.NoError(t, err)
			require.True(t, valid)
			err = tx.Raw(`SELECT count(*)=5 AND count(*) FILTER(WHERE a.operation='DELETE')=1
    AND bool_and(a.before_payload IS NULL AND a.after_payload IS NULL AND a.metadata='{"private_content_erased":true}'::jsonb
     AND o.status='completed' AND s.generation=3 AND s.lifecycle_state=CASE WHEN o.retire_space THEN 'retired' ELSE 'active' END
     AND (a.operation<>'DELETE' OR (o.retire_space AND o.target_credential_id=?)))
    FROM audit_log a JOIN private_memory_erasure_operations o ON o.team_id=a.team_id AND o.space_id=a.memory_space_id
    JOIN memory_spaces s ON s.id=o.space_id WHERE a.entity_type='api_key'`, credential).Row().Scan(&valid)
			require.NoError(t, err)
			require.True(t, valid)
			return nil
		}))
		owner := privacypg.NewPrivateMemoryRepository(db, rls)
		require.NoError(t, owner.Prepare(ctx))
		claim, err := owner.ClaimNext(ctx, "restart", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, claim)
		require.Equal(t, "purging", claim.ReasonCode)
		require.Greater(t, claim.Fence, int64(5))
		completed, err := owner.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, nil)
		require.NoError(t, err)
		require.Equal(t, domain.PrivateMemoryErasureCompleted, completed.Status)
	}
}

func (s schemaCluster) addImportedMapping(t *testing.T, name string, db *gorm.DB) func() {
	t.Helper()
	// Model the rows published in the same transaction by transfer activation.
	// The purged ingest and live copy have no local rebuild receipts.
	require.NoError(t, storage.NewRLS().WithSystemTx(t.Context(), db, func(tx *gorm.DB) error {
		return tx.Exec(`DO $$
 -- Fixed v2.7 UUIDv5 vectors for destination 1, source 2, team 4 and original keys 3 and 5.
 DECLARE team uuid := '00000000-0000-0000-0000-000000000004'; actor uuid := gen_random_uuid(); member uuid := gen_random_uuid();
         src uuid := '00000000-0000-0000-0000-000000000002'; dst uuid; pairing uuid := gen_random_uuid(); job uuid := gen_random_uuid();
         ingest uuid := gen_random_uuid();
         original uuid := '00000000-0000-0000-0000-000000000003'; copied uuid := '593279a2-e734-5467-becc-5c500130af72';
 BEGIN
   INSERT INTO teams(id,name) VALUES(team,'imported');
   INSERT INTO actor_identities(id,kind,team_id) VALUES(actor,'api_client',team);
   INSERT INTO team_memberships(id,team_id,actor_identity_id) VALUES(member,team,actor);
   INSERT INTO ownership_aliases(team_id,legacy_owner_id,canonical_identity_id) VALUES(team,actor,actor);
   SELECT id INTO STRICT dst FROM memory_spaces
     WHERE team_id=team AND owner_membership_id=member AND NOT migration_archive AND lifecycle_state='active';
   -- Imported after an erasure rebased the surviving copy from generation 1 to 2.
   UPDATE memory_spaces SET generation=2,id='00000000-0000-0000-0000-000000000001' WHERE id=dst RETURNING id INTO STRICT dst;
   INSERT INTO memory_spaces(id,team_id,kind,owner_membership_id,migration_archive,lifecycle_state)
     VALUES(src,team,'private',member,true,'sealed');
   INSERT INTO private_memory_migration_records(record_id,team_id,source_table,source_key,source_space_id,source_generation,
     original_membership_ids,destination_space_id,destination_generation,destination_key,destination_membership_id,
     supporting_copy,sealed,completed,projection_rebuilt,purged_at)
     VALUES('cb6cbc49-86a4-5ce6-add9-e101b18100af',team,'knowledge_ingests',
       jsonb_build_array(team,'00000000-0000-0000-0000-000000000005'),src,1,
       ARRAY[member],dst,1,jsonb_build_array(team,'4cda2c8b-ea10-577f-963f-0b80b71dad6f'),member,true,false,true,false,now());
   INSERT INTO knowledge_ingests(team_id,ingest_id,owner_profile_id,space_id,space_generation,status)
     VALUES(team,ingest,actor,dst,2,'completed');
   INSERT INTO evidence_fragments(team_id,fragment_id,ingest_id,owner_profile_id,space_id,space_generation,evidence_index,content,content_hash)
     VALUES(team,copied,ingest,actor,dst,2,0,'imported copy','copy'),(team,gen_random_uuid(),ingest,actor,dst,2,1,'other','other');
   INSERT INTO private_memory_migration_records(record_id,team_id,source_table,source_key,source_space_id,source_generation,
     original_membership_ids,destination_space_id,destination_generation,destination_key,destination_membership_id,
     supporting_copy,sealed,completed,replacements)
     VALUES('09dbedcc-e9e4-59cf-8119-9b0e2b49fac6',team,'evidence_fragments',jsonb_build_array(team,original),src,1,
       ARRAY[member],dst,2,jsonb_build_array(team,copied),member,true,false,true,
       jsonb_build_object('space_generation',1,'fragment_id',copied,'_historical_ids',jsonb_build_object(original::text,copied)));
   INSERT INTO team_transfer_pairings(id,direction,body,expires_at) VALUES(pairing,'destination','{}',now());
   INSERT INTO team_transfer_jobs(id,pairing_id,team_id,direction,phase,body,expires_at)
     VALUES(job,pairing,team,'destination','completed',
       jsonb_build_object('activated',true,'review',jsonb_build_object('inventory',
         jsonb_build_object('team_id',team,'categories','[{"name":"private_memory_migration_records","rows":2}]'::jsonb))),now());
   INSERT INTO team_transfer_fences(team_id,job_id,direction,state) VALUES(team,job,'destination','active');
 END $$`).Error
	}))
	var team, owner, member, space uuid.UUID
	var original, copied string
	require.NoError(t, storage.NewRLS().WithSystemReadOnlyRepeatableTx(t.Context(), db, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT e.team_id,e.owner_profile_id,m.destination_membership_id,e.space_id,m.source_key->>1,e.fragment_id
			FROM evidence_fragments e JOIN private_memory_migration_records m ON e.team_id=m.team_id AND e.space_id=m.destination_space_id
			WHERE m.source_table='evidence_fragments' AND NOT m.projection_rebuilt AND e.evidence_index=0`).
			Row().Scan(&team, &owner, &member, &space, &original, &copied)
	}))
	s.setup(t, name, `COPY private_memory_migration_records TO '/tmp/private-mappings'`)
	return func() { tracePrivateCopy(t, db, team, owner, member, space, 2, original, copied) }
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
 WHERE t.tgrelid='team_memberships'::regclass AND c.conname='membership_grants_membership_id_fkey'
 AND t.tgisinternal AND t.tgtype & 8 = 8;
 EXECUTE format('ALTER TABLE team_memberships %s TRIGGER %I',mode,name); END $$`
	s.setup(t, "damaged", strings.Replace(cascade, ",mode,", ",'DISABLE',", 1))
	require.NotEmpty(t, schemaDiff(t, original, schemaCatalog(t, db)))
	s.refuse(t, "damaged", db, "team_memberships")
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
