//go:build integration

package migrationapp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/operations"
	operationspg "github.com/markhuangai/dense-mem/internal/operations/postgres"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func assertCurrentAuthority(t *testing.T, db *gorm.DB) {
	t.Helper()
	authority, err := operations.ClassifyAuthority(t.Context(), operationspg.NewAuthorityRepository(db, storage.NewRLS()))
	require.NoError(t, err)
	require.NoError(t, operations.CheckActiveAuthority(authority))
}

// The same damage blocks explicit historical inspection but cannot drive
// the current runtime back through the old conversion procedure.
func assertHistoricalOnly(t *testing.T, db *gorm.DB) {
	t.Helper()
	ctx := t.Context()
	m, err := storage.NewMigrator(db)
	require.NoError(t, err)
	require.NoError(t, m.RunUp(ctx))
	assertCurrentAuthority(t, db)
	require.ErrorIs(t, m.WithPreflight(func(bool, bool) error {
		t.Fatal("damaged historical state reached rehearsal")
		return nil
	}).RunUp(ctx), storage.ErrInvalidMigrationState)
}

func (s schemaCluster) verifyIntegrityBoundary(t *testing.T) {
	ctx := t.Context()
	for _, name := range []string{"fresh_entry", "rc_upgrade"} {
		db := s.open(t, name, "")
		origin := domain.V3Fresh
		if name == "rc_upgrade" {
			origin = domain.V3Upgrade
			checkStartup(t, db)
		}
		StopAtV3Entry(t, db)
		_, err := operations.ClassifyAuthority(ctx, operationspg.NewAuthorityRepository(db, storage.NewRLS()))
		require.ErrorIs(t, err, operations.ErrAuthorityBlocked)
		before := v3History(t, db, storage.V3EntryVersion)
		m, err := storage.NewMigrator(db)
		require.NoError(t, err)
		pending, err := m.HasPending(ctx)
		require.NoError(t, err)
		require.True(t, pending)
		require.ErrorIs(t, m.RunDown(ctx), storage.ErrInvalidMigrationState)
		if origin == domain.V3Fresh {
			s.setup(t, name, "UPDATE private_memory_migration_state SET phase='ready'")
			s.refuse(t, name, db, "initialization")
			s.setup(t, name, "UPDATE private_memory_migration_state SET phase='complete'")
		} else {
			// An RC may already have retired its detached control tables.
			s.approveRetirement(t, name)
			data, err := os.ReadFile(filepath.Join(storage.MigrationsDir(), "v2_9", "20261226010000_v3_retirement.sql"))
			script, _, _ := strings.Cut(string(data), "-- +goose Down")
			require.NoError(t, err)
			require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec(script).Error; err != nil {
					return err
				}
				return tx.Exec("INSERT INTO goose_db_version(version_id,is_applied) VALUES (?,true)", storage.V3RetirementVersion).Error
			}))
			before = v3History(t, db, storage.V3EntryVersion)
		}
		// Fail after DDL and receipt publication. All objects and indexes must roll back.
		s.setup(t, name, `CREATE SCHEMA interrupt;
 CREATE FUNCTION interrupt.stop() RETURNS event_trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'interrupt publication'; END $$;
 CREATE EVENT TRIGGER interrupt_policy ON ddl_command_start WHEN TAG IN ('DROP POLICY') EXECUTE FUNCTION interrupt.stop()`)
		_, dump := s.dump(t, name, "--format=plain")
		logs := newProgressLog(t)
		require.ErrorContains(t, RunUp(ctx, db, time.Minute, logs.logger), "SQLSTATE P0001")
		assertV3Failure(t, logs, "integrity", "v3_integrity", origin+"/20261226010001", "rolled_back")
		_, after := s.dump(t, name, "--format=plain")
		require.Empty(t, schemaDiff(t, dump, after))
		s.setup(t, name, "DROP EVENT TRIGGER interrupt_policy; DROP FUNCTION interrupt.stop(); DROP SCHEMA interrupt")
		if name == "fresh_entry" {
			lock := db.Begin()
			require.NoError(t, lock.Error)
			require.NoError(t, lock.Exec("LOCK TABLE evidence_fragments IN ACCESS SHARE MODE").Error)
			logs = newProgressLog(t)
			err = RunUp(ctx, db, time.Minute, logs.logger)
			require.NoError(t, lock.Rollback().Error)
			require.ErrorContains(t, err, "lock timeout")
			assertV3Failure(t, logs, "fence", "application_tables", origin+"/20261226010001", "rolled_back")
		}
		v3Startup(t, db, origin)
		require.Equal(t, before, v3History(t, db, storage.V3EntryVersion))
		assertMarkerProtected(t, db)
		s.setup(t, name, "UPDATE private_memory_migration_state SET phase='ready'")
		require.Error(t, RunMigrationControlRetirement(ctx, db, time.Minute, newProgressLog(t).logger))
		assertHistoricalOnly(t, db)
		s.setup(t, name, "UPDATE private_memory_migration_state SET phase='complete'")
		if origin == domain.V3Upgrade {
			assertRetired(t, db, storage.V3RetirementVersion)
			// Preserve both markers and journal rows, changing only their order.
			const swap = `UPDATE goose_db_version SET version_id = CASE version_id
				WHEN 20261226010001 THEN 20261228010000 ELSE 20261226010001 END
				WHERE version_id IN (20261226010001, 20261228010000)`
			s.setup(t, name, swap)
			s.refuseLineage(t, name, db, true, "goose_db_version")
			s.setup(t, name, swap)
			assertCurrentAuthority(t, db)
			s.setup(t, name, "DELETE FROM goose_db_version WHERE version_id=20261223120001")
			s.refuseLineage(t, name, db, true, "goose_db_version")
		} else {
			s.verifySnapshot(t, name, db)
			s.setup(t, name, `CREATE ROLE fresh_reader LOGIN PASSWORD 'schema-fixture' NOSUPERUSER NOBYPASSRLS;
              GRANT CONNECT ON DATABASE fresh_entry TO fresh_reader;
              SET ROLE schema_owner;
              GRANT SELECT ON ALL TABLES IN SCHEMA public TO fresh_reader;
              GRANT SELECT ON ALL SEQUENCES IN SCHEMA public TO fresh_reader;
              GRANT EXECUTE ON FUNCTION dense_mem_active_space_generation(uuid,uuid),dense_mem_lock_memory_space(uuid,uuid) TO fresh_reader;
              REVOKE SELECT ON private_memory_migration_state,private_memory_migration_constraints,data_migration_runs,data_migration_checkpoints FROM fresh_reader`)
			v3Startup(t, s.connect(t, name, "fresh_reader"), origin)
			s.verifyIndexes(t, name, db)
			s.setup(t, name, "DELETE FROM private_memory_migration_state")
			v3Startup(t, db, origin)
			require.NoError(t, RunPrivateMemoryMigration(ctx, db, "", newProgressLog(t).logger))
			require.Error(t, RunPrivateMemoryMigration(ctx, db, "stale", newProgressLog(t).logger))
			assertGate(t, db, true)
			s.setup(t, name, "DELETE FROM v2_compatibility_markers WHERE marker_kind='v3_integrity'")
			s.refuseLineage(t, name, db, true, "v3 authority")
			assertGate(t, db, false)
		}
	}
}

func assertGate(t *testing.T, db *gorm.DB, ready bool) {
	t.Helper()
	err := storage.NewRLS().WithSystemTx(t.Context(), db, func(tx *gorm.DB) error {
		return tx.Exec(`WITH team AS (INSERT INTO teams(id,name) VALUES(gen_random_uuid(),gen_random_uuid()::text) RETURNING id)
 INSERT INTO actor_identities(id,kind,team_id) SELECT gen_random_uuid(),'api_client',id FROM team`).Error
	})
	if ready {
		require.NoError(t, err)
	} else {
		require.ErrorContains(t, err, "v3 integrity migration is incomplete")
	}
}

func (s schemaCluster) verifyHoldPages(t *testing.T) {
	base := s.open(t, "hold_seed", "")
	legacy, err := storage.NewLegacyMigrator(base)
	require.NoError(t, err)
	require.NoError(t, legacy.PrepareEvidenceOnlyMigration(t.Context()))
	seedProgressMigration(t, base, 2, 0)
	require.NoError(t, legacy.RunUpThroughEvidenceOnly(t.Context()))
	seedFeatureStorageProgress(t, base, 2)
	seedSchemaData(t, base)
	const retention = `INSERT INTO private_memory_retention_runs(id,actor_class,idempotency_scope_hash,request_hash,cutoff,retention_days,status)
 VALUES ('00000000-0000-0000-0000-00000000000%d','control',repeat('%d',64),repeat('1',64),now(),1,'completed')`
	s.setup(t, "hold_seed", fmt.Sprintf(retention, 1, 1))
	checkStartup(t, base)
	s.setup(t, "hold_seed", fmt.Sprintf(retention, 2, 2))
	file, _ := s.dump(t, "hold_seed", "--format=plain")
	for _, n := range []int{1, 999, 1000, 1001} {
		name := fmt.Sprintf("hold_%d", n)
		db := s.open(t, name, file)
		s.setup(t, name, fmt.Sprintf(`INSERT INTO private_memory_legal_holds(team_id,space_id,reason_code,actor_class,released_at)
 SELECT team_id,space_id,'past','control',now() FROM private_memory_legal_holds CROSS JOIN generate_series(1,%d)`, n-1))
		if n == 1 {
			s.addImportedMapping(t, name, db)
			s.setup(t, name, `INSERT INTO private_memory_legal_holds(team_id,space_id,reason_code,actor_class)
              SELECT f.team_id, s.id, 'imported', 'control' FROM team_transfer_fences f
              JOIN memory_spaces s ON s.team_id=f.team_id AND s.kind='private' AND NOT s.migration_archive
              WHERE f.direction='destination' AND f.state='active'`)
		}
		v3Startup(t, db, domain.V3Upgrade)
		require.NoError(t, storage.NewRLS().WithSystemReadOnlyRepeatableTx(t.Context(), db, func(tx *gorm.DB) error {
			var pages, keys, size int64
			err := tx.Raw(`SELECT count(*),sum(jsonb_array_length(metadata->'ids')),sum(pg_column_size(metadata))
 FROM v2_compatibility_markers WHERE marker_kind='v3_hold_page'`).Row().Scan(&pages, &keys, &size)
			require.NoError(t, err)
			require.EqualValues(t, (n+999)/1000, pages)
			require.EqualValues(t, n, keys)
			if n == 1 {
				// The active destination keeps its hold, but only the local
				// hold belongs in the host's original conversion inventory.
				var intact bool
				require.NoError(t, tx.Raw(`SELECT count(*)=2 AND count(*) FILTER(WHERE reason_code='imported' AND released_at IS NULL)=1
              AND count(*) FILTER(WHERE reason_code='fixture-hold' AND id::text=(
                SELECT metadata#>>'{ids,0,2}' FROM v2_compatibility_markers WHERE marker_kind='v3_hold_page'))=1
              FROM private_memory_legal_holds`).Row().Scan(&intact))
				require.True(t, intact)
			}
			t.Logf("v3_hold_inventory count=%d pages=%d stored_bytes=%d", n, pages, size)
			return nil
		}))
		if n == 1 {
			// Both runs exist. Repointing both phases keeps the historical
			// checks internally consistent, but contradicts the original cursor.
			const setCursor = `UPDATE data_migration_checkpoints
 SET cursor=jsonb_build_array('00000000-0000-0000-0000-00000000000%d'::uuid)
 WHERE migration_version=20261113010001 AND work_unit='private_memory_retention_runs'
 AND phase IN ('snapshot','verify')`
			s.setup(t, name, fmt.Sprintf(setCursor, 2))
			assertHistoricalOnly(t, db)
			const changed = "historical retention checkpoints changed"
			require.ErrorContains(t, RunMigrationControlRetirement(t.Context(), db, time.Minute, newProgressLog(t).logger), changed)
			require.ErrorContains(t, RunPrivateMemoryMigration(t.Context(), db, "guard", newProgressLog(t).logger), changed)
			s.setup(t, name, fmt.Sprintf(setCursor, 1))
			m, err := storage.NewMigrator(db)
			require.NoError(t, err)
			require.NoError(t, m.WithPreflight(func(bool, bool) error { return nil }).RunUp(t.Context()))

			// Growth both before and after the successor must not hide loss of
			// the original terminal key by moving the comparison to a newer key.
			s.setup(t, name, `DELETE FROM private_memory_retention_runs WHERE id='00000000-0000-0000-0000-000000000001';`+fmt.Sprintf(retention, 3, 3))
			s.refuseLineage(t, name, db, true, "v2.9.9")
		}
		if n != 1001 {
			continue
		}
		s.setup(t, name, `COPY v2_compatibility_markers TO '/tmp/hold-markers'`)
		const first = ` WHERE marker_kind='v3_hold_page' AND right(version,1)='0'`
		for _, op := range []string{
			"DELETE FROM v2_compatibility_markers" + first,
			"UPDATE v2_compatibility_markers SET metadata='{}'" + first,
			"UPDATE v2_compatibility_markers SET metadata=jsonb_set(metadata,'{ids}','false')" + first,
			"UPDATE v2_compatibility_markers SET version=version||'1'" + first,
			"UPDATE v2_compatibility_markers SET metadata=jsonb_set(metadata,'{ids,1}',metadata#>'{ids,0}')" + first,
			"UPDATE v2_compatibility_markers SET metadata=jsonb_set(metadata,'{ids}',(metadata->'ids')||(metadata->'ids'))" + first,
			"UPDATE v2_compatibility_markers SET status='corrupt'" + first,
		} {
			s.setup(t, name, op)
			s.refuseLineage(t, name, db, true, "private_memory_legal_holds")
			s.setup(t, name, `DELETE FROM v2_compatibility_markers; COPY v2_compatibility_markers FROM '/tmp/hold-markers'`)
		}
		s.setup(t, name, `UPDATE v2_compatibility_markers SET metadata=jsonb_set(metadata,'{holds,count}','9223372036854775808') WHERE marker_kind='v3_integrity'`)
		s.refuseLineage(t, name, db, true, "v3 authority")
	}
}

// Corrupt the marker from another connection after PostgreSQL acquires the
// snapshot. Only a subsequent authority decision should see that commit.
type authoritySnapshot struct {
	*storage.RLS
	observe func(*gorm.DB)
}

func (r authoritySnapshot) WithSystemReadOnlyRepeatableTx(ctx context.Context, db *gorm.DB, fn func(*gorm.DB) error) error {
	return r.RLS.WithSystemReadOnlyRepeatableTx(ctx, db, func(tx *gorm.DB) error {
		r.observe(tx)
		return fn(tx)
	})
}
func (s schemaCluster) verifySnapshot(t *testing.T, name string, db *gorm.DB) {
	t.Helper()
	const alter = `UPDATE v2_compatibility_markers SET status='%s' WHERE marker_kind='v3_integrity'`
	called := false
	snapshot := authoritySnapshot{storage.NewRLS(), func(tx *gorm.DB) {
		called = true
		var valid bool
		require.NoError(t, tx.Raw(`SELECT current_setting('transaction_read_only')='on' AND current_setting('transaction_isolation')='repeatable read' AND dense_mem_v3_ready()`).Row().Scan(&valid))
		require.True(t, valid)
		s.setup(t, name, fmt.Sprintf(alter, "corrupt"))
	}}
	_, err := operations.ClassifyAuthority(t.Context(), operationspg.NewAuthorityRepository(db, snapshot))
	require.NoError(t, err)
	require.True(t, called)
	_, err = operations.ClassifyAuthority(t.Context(), operationspg.NewAuthorityRepository(db, storage.NewRLS()))
	require.ErrorIs(t, err, operations.ErrAuthorityBlocked)
	s.setup(t, name, fmt.Sprintf(alter, "compatible"))
}

func (s schemaCluster) verifyIndexes(t *testing.T, name string, db *gorm.DB) {
	t.Helper()
	for _, pair := range [][2]string{
		{"evidence_fragments_ingest_idx", "evidence_fragments_team_id_ingest_id_evidence_index_key"},
		{"idx_sso_identities_provider_subject", "sso_identities_provider_id_subject_key"},
		{"remember_attempt_diagnostics_attempt_idx", "remember_attempt_diagnostics_team_id_attempt_id_sequence_no_key"},
		{"remember_attempt_events_attempt_idx", "remember_attempt_events_team_id_attempt_id_sequence_no_key"},
		{"topic_drafts_page_idx", "topic_draft_heads_pkey"},
		{"private_memory_migration_remaining", "private_memory_migration_records_pkey"},
	} {
		var ok bool
		require.NoError(t, db.Raw(`SELECT to_regclass(?) IS NULL AND EXISTS(SELECT FROM pg_index
 WHERE indexrelid=to_regclass(?) AND indisunique AND indisvalid AND indisready)`, pair[0], pair[1]).Row().Scan(&ok))
		require.True(t, ok, pair[0])
	}
	require.NoError(t, db.Exec("CREATE INDEX topic_drafts_page_idx ON topic_draft_heads(draft_id)").Error)
	s.refuse(t, name, db, "topic_draft_heads")
	require.NoError(t, db.Exec("DROP INDEX topic_drafts_page_idx").Error)
	s.setup(t, name, `INSERT INTO v2_compatibility_markers(marker_kind,version,status)
 SELECT 'fixture_'||i,i::text,'compatible' FROM generate_series(1,5000) i; ANALYZE v2_compatibility_markers`)
	require.NoError(t, storage.NewRLS().WithSystemReadOnlyRepeatableTx(t.Context(), db, func(tx *gorm.DB) error {
		var plan []string
		require.NoError(t, tx.Raw(`EXPLAIN (COSTS OFF) SELECT FROM v2_compatibility_markers
 WHERE marker_kind='v3_integrity' AND version='dense-mem.v3.integrity.v1' AND status='compatible'`).Scan(&plan).Error)
		require.Contains(t, strings.Join(plan, " "), "Index")
		return nil
	}))
}
