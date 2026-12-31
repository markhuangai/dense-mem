//go:build integration

package migrationapp

import (
	"net/url"
	"os"
	"testing"

	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestOntologyUpgradeComposeSeed(t *testing.T) {
	if os.Getenv("DENSE_MEM_E2E_FEATURE_STORAGE_VARIANT") != "" {
		seedFeatureStorageCompose(t)
		return
	}
	variant := os.Getenv("DENSE_MEM_E2E_ONTOLOGY_UPGRADE_VARIANT")
	if variant == "" {
		t.Skip("Topic upgrade seed requires its dedicated production-image scenario")
	}
	require.Contains(t, []string{"v2.8.1", "v2.9.0-interrupted-maintenance", "interrupted", "holds"}, variant)
	dsn := os.Getenv("DATABASE_URL")
	require.NotEmpty(t, dsn)
	interrupted := os.Getenv("DENSE_MEM_E2E_ONTOLOGY_INTERRUPTED_DATABASE")
	require.Equal(t, variant == "v2.9.0-interrupted-maintenance", interrupted != "", "maintenance and interrupted databases must be seeded together")
	seedOntologyUpgradeCompose(t, variant, dsn)
	if interrupted != "" {
		target, err := url.Parse(dsn)
		require.NoError(t, err)
		target.Path, target.RawPath = "/"+interrupted, ""
		ran := false
		t.Run("interrupted", func(t *testing.T) {
			ran = true
			seedOntologyUpgradeCompose(t, "interrupted", target.String())
		})
		require.True(t, ran, "paired setup must seed the interrupted database")
	}
}

func seedOntologyUpgradeCompose(t *testing.T, variant, dsn string) {
	t.Helper()
	db, err := gorm.Open(gormpostgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	ctx := t.Context()
	require.NoError(t, storage.RunV2Fixture(ctx, db, "before-evidence"))
	seedProgressMigration(t, db, 210)
	require.NoError(t, storage.RunV2Fixture(ctx, db, "evidence-notices"))
	seedFeatureStorageProgress(t, db, 210)
	if variant == "v2.8.1" {
		require.NoError(t, storage.RunV2Fixture(ctx, db, "v2.8.1"))
		return
	}
	if variant == "v2.9.0-interrupted-maintenance" {
		require.NoError(t, storage.RunV2Fixture(ctx, db, "maintenance"))
		window := seedInterruptedTopicMaintenance(t, db)
		// Only the shared Evidence has an assignment failure.
		require.NoError(t, storage.NewRLS().WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			// Read shared Evidence in system scope and identify the compatible v2.9 writer.
			if err := tx.Exec("SET LOCAL app.storage_layout='feature-storage-v1'; SET LOCAL app.topic_layout='topic-storage-v1'").Error; err != nil {
				return err
			}
			result := tx.Exec(`INSERT INTO topic_maintenance_sources(team_id,shared_space_id,space_generation,source_kind,source_id,source_version,eligible,status,reason,last_run_id)
 SELECT f.team_id,sp.id,sp.generation,'evidence',f.fragment_id::text,1,true,'failed','organization_failed',
 (SELECT run_id FROM topic_maintenance_runs WHERE window_id=?::uuid AND kind='run' LIMIT 1)
 FROM evidence_fragments f JOIN memory_spaces sp ON sp.team_id=f.team_id AND sp.id=f.space_id
 JOIN teams tm ON tm.id=f.team_id AND tm.name='progress-fixture'
 WHERE sp.kind='team_shared' ORDER BY f.fragment_id LIMIT 1
 ON CONFLICT(team_id,shared_space_id,space_generation,source_kind,source_id) DO UPDATE SET status='failed',eligible=true,reason='organization_failed',last_run_id=excluded.last_run_id`, window)
			if result.Error != nil {
				return result.Error
			}
			require.EqualValues(t, 1, result.RowsAffected)
			return nil
		}))
		return
	}
	if variant == "holds" {
		require.NoError(t, storage.RunV2Fixture(ctx, db, "headings"))
		require.NoError(t, storage.NewRLS().WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			return tx.Exec(`UPDATE topics SET manager_authored=true;
 INSERT INTO topic_maintenance_community_work(team_id,shared_space_id,space_generation,topic_id,topic_version,ready_at)
 SELECT team_id,shared_space_id,space_generation,topic_id,definition_version,now()-interval '1 day' FROM topics
 ON CONFLICT(team_id,shared_space_id,space_generation,topic_id) DO UPDATE SET ready_at=excluded.ready_at;
 WITH win AS (INSERT INTO topic_maintenance_windows(window_id,starts_at,ends_at,policy)
 VALUES(gen_random_uuid(),now()-interval '2 days',now()-interval '1 day','{"max_concurrency":1,"team_max_concurrency":1,"context_window_tokens":8192}') RETURNING window_id),
 run AS (INSERT INTO topic_maintenance_runs(run_id,window_id,operation_key,request_hash,command,kind,status,max_batches,created_at,updated_at)
 SELECT gen_random_uuid(),window_id,'placement-history','fixture','{}','run','failed',1,now(),now() FROM win RETURNING run_id,window_id),
 batch AS (INSERT INTO topic_maintenance_batches(batch_id,run_id,window_id,team_id,shared_space_id,space_generation,lease_token,lease_until,sources,revisions,status,created_at,completed_at,batch_kind,community_topic_id)
 SELECT gen_random_uuid(),run_id,window_id,team_id,shared_space_id,space_generation,gen_random_uuid(),now(),'[]','{}','completed',now(),now(),'community',topic_id FROM topics CROSS JOIN run ORDER BY topic_id LIMIT 1 RETURNING batch_id,community_topic_id)
 INSERT INTO community_placement_outcomes(team_id,shared_space_id,space_generation,operation_id,topic_id,topic_version,input_hash,method,status)
 SELECT team_id,shared_space_id,space_generation,batch_id,topic_id,definition_version,'historical','fixture','failed' FROM topics LEFT JOIN batch ON topic_id=community_topic_id`).Error
		}))
		require.NoError(t, storage.RunV2Fixture(ctx, db, "before-placement"))
		require.NoError(t, db.Exec(`CREATE FUNCTION interrupt_hold_copy() RETURNS trigger LANGUAGE plpgsql AS $fixture$
 BEGIN IF (SELECT count(*) FROM topic_maintenance_work)>=100 THEN RAISE EXCEPTION 'placement page interrupted'; END IF; RETURN NEW; END $fixture$;
 CREATE TRIGGER interrupt_hold_copy BEFORE INSERT ON topic_maintenance_work FOR EACH ROW EXECUTE FUNCTION interrupt_hold_copy()`).Error)
		require.NoError(t, storage.RunV2Fixture(ctx, db, "interrupt-placement"))
		require.ErrorContains(t, storage.NewRLS().WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			return tx.Exec("UPDATE topic_maintenance_sources SET revision=revision WHERE false").Error
		}), "Topic maintenance upgrade in progress")
		require.NoError(t, storage.NewRLS().WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			var copied int
			if err := tx.Raw(`SELECT count(*) FROM topic_maintenance_work w JOIN topic_maintenance_community_work q USING(team_id,shared_space_id,space_generation,topic_id)
 WHERE w.historical AND q.work_id<=(SELECT placement_checkpoint FROM topic_maintenance_state WHERE singleton)`).Row().Scan(&copied); err != nil {
				return err
			}
			require.Equal(t, 100, copied)
			return tx.Exec("DROP TRIGGER interrupt_hold_copy ON topic_maintenance_work; DROP FUNCTION interrupt_hold_copy()").Error
		}))
		// A corrupted checkpoint must keep the fence closed even if all
		// expected rows exist. This fixture has no parent assignments.
		setParent := func(value any) {
			require.NoError(t, storage.NewRLS().WithSystemTx(ctx, db, func(tx *gorm.DB) error {
				return tx.Exec("UPDATE topic_maintenance_work SET parent_identity=? WHERE historical", value).Error
			}))
		}
		setParent("unexpected")
		require.NoError(t, storage.RunV2Fixture(ctx, db, "invalid-placement"))
		require.ErrorContains(t, storage.NewRLS().WithSystemTx(ctx, db, func(tx *gorm.DB) error {
			return tx.Exec("UPDATE topic_maintenance_sources SET revision=revision WHERE false").Error
		}), "Topic maintenance upgrade in progress")
		setParent(nil)
		return
	}
	require.NoError(t, storage.RunV2Fixture(ctx, db, "relational-prepare"))
	require.NoError(t, db.Exec(`CREATE FUNCTION relational_topic_fixture_failure() RETURNS trigger
		LANGUAGE plpgsql AS $fixture$
		BEGIN
			IF (SELECT count(*) FROM topics)>=100 THEN
				RAISE EXCEPTION 'relational_topics_copy_blocked: destination write rejected';
			END IF;
			RETURN NEW;
		END $fixture$;
		CREATE TRIGGER relational_topic_fixture_failure BEFORE INSERT ON topics
		FOR EACH ROW EXECUTE FUNCTION relational_topic_fixture_failure()`).Error)
}
