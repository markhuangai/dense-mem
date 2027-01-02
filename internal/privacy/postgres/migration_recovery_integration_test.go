//go:build integration

package postgres

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	privacy "github.com/markhuangai/dense-mem/internal/privacy/contract"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
)

func TestPrivateHistoryMigrationRecovery(t *testing.T) {
	f := legacyPrivateMigrationFixture(t)
	f.seedDependentRelationship(t)
	ctx := t.Context()
	repo := func(d *gorm.DB) *PrivateMemoryRepositoryImpl { return NewPrivateMemoryRepository(d, f.rls) }
	report := testfixture.RetriedResult(t, f.db, func(d *gorm.DB) (*privacy.PrivateMemoryMigrationReport, error) {
		return repo(d).InspectPrivateMemoryMigration(ctx)
	})
	require.Empty(t, report.Blockers)
	require.NoError(t, storage.RunV2Fixture(ctx, f.db, "prepare-private"))
	wrong := "sha256:" + strings.Repeat("0", 64)
	require.ErrorIs(t, storage.RunV2PrivateMove(ctx, f.db, wrong), privacy.ErrPrivateMemoryMigrationBlocked)
	f.interruptPrivateMove(t, report.SourceFingerprint, "copying")
	require.NoError(t, storage.RunV2PrivateMove(ctx, f.db, report.SourceFingerprint))
	require.ErrorIs(t, storage.RunV2PrivateMove(ctx, f.db, wrong), privacy.ErrPrivateMemoryMigrationBlocked)
	require.NoError(t, storage.RunV2PrivateMove(ctx, f.db, report.SourceFingerprint))
	require.NoError(t, f.rls.WithSystemTx(ctx, f.db, func(tx *gorm.DB) error {
		var hash, proposal, phase string
		var unfinished int
		if err := tx.Raw("SELECT request_hash,proposal::text FROM knowledge_ingests WHERE team_id=? AND ingest_id=?", f.team, f.ingestA).Row().Scan(&hash, &proposal); err != nil {
			return err
		}
		require.Equal(t, "unchanged-hash:"+f.ingestA.String(), hash)
		require.JSONEq(t, `{"historical_targetless":true}`, proposal)
		if err := tx.Raw("SELECT phase,(SELECT count(*) FROM private_memory_migration_records WHERE NOT completed) FROM private_memory_migration_state WHERE singleton").Row().Scan(&phase, &unfinished); err != nil {
			return err
		}
		require.Equal(t, "ready", phase)
		require.Zero(t, unfinished)
		return nil
	}))
	require.NoError(t, storage.RunV2Checkpoint(ctx, f.db))
	// Retry the v3 transition against the original conversion fingerprint.
	// An old operator approval must fail both before entry and after restart.
	entry, err := storage.NewMigrator(f.db)
	require.NoError(t, err)
	require.ErrorIs(t, entry.WithPrivateFingerprint(wrong).RunUp(ctx), privacy.ErrPrivateMemoryMigrationBlocked)
	require.NoError(t, entry.WithPrivateFingerprint(report.SourceFingerprint).RunUp(ctx))
	require.ErrorIs(t, entry.WithPrivateFingerprint(wrong).RunUp(ctx), privacy.ErrPrivateMemoryMigrationBlocked)
	require.NoError(t, storage.RunUp(ctx, f.db))
	f.verifyRecoveredIngest(t)
}

// Abort the next transaction after the requested phase has been committed.
// The real released writer sees a PostgreSQL error. Its replacement connection
// must resume from the durable state, never a fabricated conversion receipt.
func (f *privateMigrationFixture) interruptPrivateMove(t *testing.T, fingerprint, phase string) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, f.db.Exec(`CREATE SCHEMA interrupt_private;
        CREATE TABLE interrupt_private.stop(phase text NOT NULL);
        CREATE FUNCTION interrupt_private.stop_after_phase() RETURNS trigger LANGUAGE plpgsql AS $$
        BEGIN
            IF OLD.phase = (SELECT phase FROM interrupt_private.stop) THEN
                RAISE EXCEPTION 'private fixture interrupted' USING ERRCODE='Z1232';
            END IF;
            RETURN NEW;
        END $$;
        CREATE TRIGGER stop_private_move AFTER UPDATE ON private_memory_migration_state
        FOR EACH ROW EXECUTE FUNCTION interrupt_private.stop_after_phase()`).Error)
	require.NoError(t, f.db.Exec("INSERT INTO interrupt_private.stop VALUES (?)", phase).Error)
	require.ErrorIs(t, storage.RunV2PrivateMove(ctx, f.db, fingerprint), storage.ErrV2FixtureInterrupted)
	require.NoError(t, f.rls.WithSystemTx(ctx, f.db, func(tx *gorm.DB) error {
		var actual, current string
		var done, pending int
		if err := tx.Raw(`SELECT phase,COALESCE(source_fingerprint,''),
          (SELECT count(*) FROM private_memory_migration_records WHERE completed AND supporting_copy),
          (SELECT count(*) FROM private_memory_migration_records WHERE NOT completed)
          FROM private_memory_migration_state WHERE singleton`).Row().Scan(&actual, &current, &done, &pending); err != nil {
			return err
		}
		require.Equal(t, phase, actual)
		if phase != "pending" {
			require.Equal(t, fingerprint, current)
		}
		if phase == "copying" {
			require.Positive(t, done)
			require.Positive(t, pending)
		}
		return nil
	}))
	require.NoError(t, f.db.Exec(`DROP TRIGGER stop_private_move ON private_memory_migration_state;
        DROP FUNCTION interrupt_private.stop_after_phase(); DROP TABLE interrupt_private.stop; DROP SCHEMA interrupt_private`).Error)
	require.ErrorIs(t, storage.RunUp(ctx, f.db), storage.ErrInvalidMigrationState)
}

func (f *privateMigrationFixture) verifyRecoveredIngest(t *testing.T) {
	t.Helper()
	require.NoError(t, f.rls.WithSystemTx(t.Context(), f.db, func(tx *gorm.DB) error {
		var hash string
		var owner uuid.UUID
		if err := tx.Raw(`SELECT i.request_hash,s.owner_membership_id FROM knowledge_ingests i
          JOIN memory_spaces s ON s.team_id=i.team_id AND s.id=i.space_id
          WHERE i.team_id=? AND i.ingest_id=?`, f.team, f.ingestA).Row().Scan(&hash, &owner); err != nil {
			return err
		}
		require.Equal(t, "unchanged-hash:"+f.ingestA.String(), hash)
		require.Equal(t, f.memberA, owner)
		return nil
	}))
}
