//go:build integration

package postgres

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	privacypostgres "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

const (
	ledgerTestRole     = "densemem_rls_test"
	ledgerTestPassword = "densemem_rls_test"
)

func setupLedgerRepositoryDB(t testing.TB) (*gorm.DB, *gorm.DB, *storagepostgres.RLS, func()) {
	return setupLedgerRepositoryDBAtEvidenceOnlyBoundary(t, false)
}

func setupLedgerRepositoryDBAtEvidenceOnlyBoundary(t testing.TB, before bool) (*gorm.DB, *gorm.DB, *storagepostgres.RLS, func()) {
	t.Helper()
	dsn, baseCleanup := testfixture.LedgerDSN(t, storagepostgres.GetTestDSN())
	db, err := gorm.Open(gormpostgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	if before {
		migrator, err := storagepostgres.NewLegacyMigrator(db)
		require.NoError(t, err)
		require.NoError(t, migrator.PrepareEvidenceOnlyMigration(context.Background()))
	} else {
		require.NoError(t, storagepostgres.RunUp(context.Background(), db))
	}

	rls := storagepostgres.NewRLS()
	require.NoError(t, rls.WithSystemTx(context.Background(), db, func(tx *gorm.DB) error {
		return tx.Exec(fmt.Sprintf(`
			DO $$
			BEGIN
				IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '%[1]s') THEN
					CREATE ROLE %[1]s LOGIN PASSWORD '%[2]s' NOSUPERUSER NOBYPASSRLS;
				ELSE
					ALTER ROLE %[1]s WITH LOGIN PASSWORD '%[2]s' NOSUPERUSER NOBYPASSRLS;
				END IF;
			END $$;
			GRANT USAGE ON SCHEMA public TO %[1]s;
			GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO %[1]s;
			ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO %[1]s;
			GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO %[1]s;
			ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO %[1]s;
			GRANT EXECUTE ON FUNCTION dense_mem_active_space_generation(UUID, UUID) TO %[1]s;
			GRANT EXECUTE ON FUNCTION dense_mem_lock_memory_space(UUID, UUID) TO %[1]s;
		`, ledgerTestRole, ledgerTestPassword)).Error
	}))

	appDB, err := gorm.Open(gormpostgres.Open(testfixture.LedgerAppDSN(t, dsn, ledgerTestRole, ledgerTestPassword)), &gorm.Config{})
	require.NoError(t, err)
	cleanup := testfixture.VerifyLedgerFixture(t, appDB, ledgerTestRole, func() {
		_ = rls.WithSystemTx(context.Background(), db, truncateLedgerFixtures)
		if sqlDB, err := appDB.DB(); err == nil {
			_ = sqlDB.Close()
		}
		_ = rls.WithSystemTx(context.Background(), db, func(tx *gorm.DB) error {
			return tx.Exec(fmt.Sprintf(`
				REASSIGN OWNED BY %[1]s TO CURRENT_USER;
				DROP OWNED BY %[1]s;
				DROP ROLE IF EXISTS %[1]s;
			`, ledgerTestRole)).Error
		})
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
		baseCleanup()
	})
	require.NoError(t, rls.WithSystemTx(context.Background(), db, truncateLedgerFixtures))
	return db, appDB, rls, cleanup
}

func truncateLedgerFixtures(tx *gorm.DB) error {
	return tx.Exec(`
		DO $$
		DECLARE table_name text;
		BEGIN
			FOREACH table_name IN ARRAY ARRAY[
				'private_memory_retention_runs', 'private_memory_erasure_operations',
				'private_memory_legal_holds', 'telemetry_first_disposition_backfill_state',
				'predicate_registration_events', 'v2_compatibility_markers',
				'recall_feedback_events', 'dream_evidence_target_attempts', 'dream_evidence_target_evaluations', 'hypothesis_evidence_derivation_sources',
				'remember_attempt_diagnostics', 'remember_attempt_events',
				'remember_attempts', 'semantic_assessments', 'search_documents',
				'search_index_generations', 'embedding_contracts', 'community_sources',
				'community_memberships', 'community_records', 'community_snapshot_runs',
				'hypotheses', 'dream_cycle_runs', 'review_tasks', 'relationship_cross_references',
				'entity_correction_events', 'entity_resolution_events', 'relationship_transition_events',
				'relationship_support_decision_events', 'relationship_evidence_supports',
				'evidence_conflict_events', 'evidence_conflict_positions', 'evidence_conflict_cases',
				'verification_events', 'relationship_observations', 'relationship_records',
				'value_records', 'entity_names', 'entity_records', 'evidence_exact_aliases',
				'evidence_occurrences', 'evidence_quarantines',
				'evidence_security_signals', 'evidence_security_events', 'evidence_fragments',
				'evidence_source_revisions', 'evidence_sources', 'knowledge_ingests',
				'ownership_aliases', 'membership_grants', 'credentials', 'team_memberships',
				'identity_external_links', 'actor_identities', 'teams'
			] LOOP
				IF to_regclass(table_name) IS NOT NULL THEN
					EXECUTE format('TRUNCATE TABLE %I CASCADE', table_name);
				END IF;
			END LOOP;
		END $$;
	`).Error
}

func createLedgerTeam(t testing.TB, db *gorm.DB, rls *storagepostgres.RLS, teamName string) string {
	t.Helper()
	teamID := uuid.NewString()
	require.NoError(t, rls.WithSystemTx(context.Background(), db, func(tx *gorm.DB) error {
		return tx.Exec(`
			INSERT INTO teams (id, name, description, metadata, config)
			VALUES (?::uuid, ?, '', '{}'::jsonb, '{}'::jsonb)
		`, teamID, teamName).Error
	}))
	return teamID
}

func createLedgerProfile(t testing.TB, db *gorm.DB, rls *storagepostgres.RLS, teamID string, profileName string) string {
	t.Helper()
	profileID := uuid.NewString()
	keyPrefix := strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
	require.NoError(t, testfixture.CreateLegacyCredential(context.Background(), db, rls, &domain.Credential{
		ID: uuid.MustParse(profileID), TeamID: uuid.MustParse(teamID), Name: profileName,
		KeyHash: "hash-" + profileID, KeyPrefix: keyPrefix, KeySuffix: keyPrefix[:6], Scopes: []string{"read", "write"},
	}))
	return profileID
}

func privateMembershipForOwner(t testing.TB, db *gorm.DB, rls storagepostgres.RLSHelper, teamID, ownerID uuid.UUID) uuid.UUID {
	t.Helper()
	var member uuid.UUID
	require.NoError(t, rls.WithSystemTx(context.Background(), db, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT membership.id FROM team_memberships membership JOIN ownership_aliases alias
   ON alias.team_id=membership.team_id AND alias.canonical_identity_id=membership.actor_identity_id
   WHERE alias.team_id=? AND alias.legacy_owner_id=?`, teamID, ownerID).Row().Scan(&member)
	}))
	return member
}
func ensurePrivateSpaceForOwner(t testing.TB, db *gorm.DB, rls storagepostgres.RLSHelper, ctx context.Context, teamID, ownerID uuid.UUID) (*domain.MemorySpace, error) {
	t.Helper()
	return privacypostgres.NewMemorySpaceRepository(db, rls).EnsurePrivate(ctx, teamID, privateMembershipForOwner(t, db, rls, teamID, ownerID))
}
