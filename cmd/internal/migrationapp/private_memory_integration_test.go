//go:build integration

package migrationapp

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"
	privacypostgres "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRunUpAutomaticallyMigratesLegacyPrivateHistory(t *testing.T) {
	t.Run("empty conversion interrupted before retaining the fingerprint", func(t *testing.T) {
		ctx := t.Context()
		db := openMigrationIntegrationDB(t)
		logs := newRecordingLogger()
		repo := privacypostgres.NewPrivateMemoryRepository(db, storage.NewRLS())
		// An archived installation can reach the private schema with no
		// teams. A stale guard must stop before the first durable receipt.
		err := storage.RunV2PrivateUpgrade(ctx, db, "sha256:"+strings.Repeat("0", 64))
		require.ErrorIs(t, err, privacy.ErrPrivateMemoryMigrationBlocked)
		var unbound bool
		require.NoError(t, db.Raw("SELECT phase='ready' AND source_fingerprint IS NULL FROM private_memory_migration_state WHERE singleton").Row().Scan(&unbound))
		require.True(t, unbound)
		require.ErrorIs(t, RunUp(ctx, db, 0, logs), storage.ErrInvalidMigrationState)
		before, err := repo.InspectPrivateMemoryMigration(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, before.SourceFingerprint)
		require.NoError(t, storage.RunV2PrivateUpgrade(ctx, db, before.SourceFingerprint))
		history := v3History(t, db, topicUpgradeTargetVersion)
		require.NoError(t, storage.RunV2PrivateUpgrade(ctx, db, before.SourceFingerprint))
		require.NoError(t, RunPrivateMemoryMigration(ctx, db, before.SourceFingerprint, logs))
		require.Equal(t, history, v3History(t, db, topicUpgradeTargetVersion))
		after, err := repo.InspectPrivateMemoryMigration(ctx)
		require.NoError(t, err)
		require.Equal(t, "complete", after.Status)
		require.Equal(t, before.SourceFingerprint, after.SourceFingerprint)
		require.ErrorIs(t, RunDown(ctx, db, 0, logs), storage.ErrInvalidMigrationState)
	})
	for _, name := range []string{"legacy", "startup_already_failed_at_cutover", "data_move_completed_before_interruption"} {
		t.Run(name, func(t *testing.T) {
			db, team, owners, ingests := legacyStartupDatabase(t)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			sqlDB.SetMaxOpenConns(1)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			if name != "legacy" {
				require.NoError(t, storage.RunV2Fixture(ctx, db, "blocked-private"))
			}
			var retained string
			if name == "data_move_completed_before_interruption" {
				repository := privacypostgres.NewPrivateMemoryRepository(db, storage.NewRLS())
				report, err := repository.InspectPrivateMemoryMigration(ctx)
				require.NoError(t, err)
				retained = report.SourceFingerprint
				require.NotEmpty(t, retained)
				require.NoError(t, storage.RunV2PrivateMove(ctx, db, retained))
			}
			require.ErrorIs(t, storage.RunUp(ctx, db), storage.ErrInvalidMigrationState)
			require.NoError(t, storage.RunV2Fixture(ctx, db, "prepare-private"))
			before, err := privacypostgres.NewPrivateMemoryRepository(db, storage.NewRLS()).InspectPrivateMemoryMigration(ctx)
			if retained != "" {
				require.ErrorIs(t, err, privacy.ErrPrivateMemoryMigrationBlocked)
				require.NotNil(t, before)
				require.Equal(t, "ready", before.Status)
				require.Equal(t, []string{"migration_in_progress:resume_with_the_retained_source_fingerprint"}, before.Blockers)
				require.Equal(t, retained, before.SourceFingerprint)
			} else {
				require.NoError(t, err)
			}
			require.NoError(t, storage.RunV2PrivateMove(ctx, db, before.SourceFingerprint))
			require.NoError(t, storage.RunV2Fixture(ctx, db, "evidence-notices"))
			require.NoError(t, storage.RunV2Fixture(ctx, db, "startup"))
			require.NoError(t, RunPrivateMemoryMigration(ctx, db, before.SourceFingerprint, newRecordingLogger()))
			report, err := privacypostgres.NewPrivateMemoryRepository(db, storage.NewRLS()).InspectPrivateMemoryMigration(ctx)
			require.NoError(t, err)
			require.Equal(t, "complete", report.Status)
			require.True(t, strings.HasPrefix(report.SourceFingerprint, "sha256:"))
			var destinations []string
			require.NoError(t, storage.NewRLS().WithSystemTx(ctx, db, func(tx *gorm.DB) error {
				for index, ingest := range ingests {
					var space, owner, kind, hash string
					if err := tx.Raw(`SELECT space.id::text,membership.actor_identity_id::text,space.kind,intake.request_hash
 FROM knowledge_ingests intake JOIN memory_spaces space ON space.id=intake.space_id
 JOIN team_memberships membership ON membership.id=space.owner_membership_id
 WHERE intake.team_id=? AND intake.ingest_id=?`, team, ingest).Row().Scan(&space, &owner, &kind, &hash); err != nil {
						return err
					}
					require.Equal(t, owners[index].String(), owner)
					require.Equal(t, "private", kind)
					require.Equal(t, "original-"+ingest.String(), hash)
					destinations = append(destinations, space)
				}
				return nil
			}))
			require.NotEqual(t, destinations[0], destinations[1])
			assertStartupPrivateIsolation(t, db, team, owners, destinations)
			require.NoError(t, RunUp(ctx, db, 0, newRecordingLogger()))
			after, err := privacypostgres.NewPrivateMemoryRepository(db, storage.NewRLS()).InspectPrivateMemoryMigration(ctx)
			require.NoError(t, err)
			require.Equal(t, report.SourceFingerprint, after.SourceFingerprint)
		})
	}
}

func assertStartupPrivateIsolation(t *testing.T, db *gorm.DB, team uuid.UUID, owners []uuid.UUID, spaces []string) {
	t.Helper()
	require.NoError(t, db.Exec(`CREATE ROLE private_startup_reader NOSUPERUSER NOBYPASSRLS;
 GRANT USAGE ON SCHEMA public TO private_startup_reader;
 GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA public TO private_startup_reader;
 GRANT USAGE,SELECT ON ALL SEQUENCES IN SCHEMA public TO private_startup_reader;
 GRANT EXECUTE ON FUNCTION dense_mem_active_space_generation(UUID,UUID),dense_mem_lock_memory_space(UUID,UUID) TO private_startup_reader`).Error)
	var evidenceIDs []string
	require.NoError(t, storage.NewRLS().WithSystemTx(context.Background(), db, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT fragment_id::text FROM evidence_fragments WHERE team_id=?`, team).Scan(&evidenceIDs).Error
	}))
	for index, owner := range owners {
		var allowed []domain.MemorySpaceAccess
		if index < len(spaces) {
			allowed = []domain.MemorySpaceAccess{{ID: uuid.MustParse(spaces[index]), Kind: domain.MemorySpacePrivate, Generation: 1}}
		}
		ctx := requestctx.WithActor(context.Background(), requestctx.Actor{TeamID: team, IdentityID: owner, OwnerID: owner, AllowedSpaces: allowed})
		require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(`SET LOCAL ROLE private_startup_reader`).Error; err != nil {
				return err
			}
			var bypass bool
			if err := tx.Raw(`SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname=current_user`).Row().Scan(&bypass); err != nil {
				return err
			}
			require.False(t, bypass)
			return storage.NewRLS().WithTeamProfileTx(ctx, tx, team.String(), owner.String(), func(scoped *gorm.DB) error {
				for targetIndex, space := range spaces {
					var visible []string
					if err := scoped.Raw(`SELECT fragment_id::text FROM evidence_fragments WHERE team_id=? AND space_id=? AND fragment_id IN ? AND dense_mem_space_allowed(space_id)`, team, space, evidenceIDs).Scan(&visible).Error; err != nil {
						return err
					}
					if targetIndex == index {
						require.Len(t, visible, 1)
					} else {
						require.Empty(t, visible)
					}
				}
				return nil
			})
		}))
	}
}

func TestRunUpBlocksAmbiguousPrivateWriter(t *testing.T) {
	db, team, _, _ := legacyStartupDatabase(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	require.NoError(t, storage.NewRLS().WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO entity_records(team_id,entity_kind,space_id)
 SELECT ?,'project',id FROM memory_spaces WHERE team_id=? AND kind='profile_private'`, team, team).Error
	}))
	require.ErrorIs(t, RunUp(ctx, db, 0, newRecordingLogger()), storage.ErrInvalidMigrationState)
	require.NoError(t, storage.RunV2Fixture(ctx, db, "prepare-private"))
	report, err := privacypostgres.NewPrivateMemoryRepository(db, storage.NewRLS()).InspectPrivateMemoryMigration(ctx)
	require.ErrorIs(t, err, privacy.ErrPrivateMemoryMigrationBlocked)
	require.NotEmpty(t, report.Blockers)
	require.ErrorIs(t, storage.RunV2Fixture(ctx, db, "private-upgrade"), privacy.ErrPrivateMemoryMigrationBlocked)
	require.ErrorIs(t, RunPrivateMemoryMigration(ctx, db, report.SourceFingerprint, newRecordingLogger()), storage.ErrInvalidMigrationState)
	require.NoError(t, storage.NewRLS().WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		var phase string
		if err := tx.Raw(`SELECT phase FROM private_memory_migration_state WHERE singleton`).Row().Scan(&phase); err != nil {
			return err
		}
		require.Equal(t, "pending", phase)
		var count int
		if err := tx.Raw(`SELECT count(*) FROM private_memory_migration_records`).Row().Scan(&count); err != nil {
			return err
		}
		require.Zero(t, count)
		return nil
	}))
}

func legacyStartupDatabase(t *testing.T) (*gorm.DB, uuid.UUID, []uuid.UUID, []uuid.UUID) {
	t.Helper()
	db := openMigrationIntegrationDB(t)
	require.NoError(t, storage.RunV2Fixture(t.Context(), db, "before-private"))
	team, owners, ingests := testfixture.SeedLegacyPrivateHistory(t, db, storage.NewRLS(), 2)
	return db, team, owners, ingests
}
