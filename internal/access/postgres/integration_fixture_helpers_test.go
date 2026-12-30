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
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

const (
	ledgerTestRole     = "densemem_rls_test"
	ledgerTestPassword = "densemem_rls_test"
)

func setupLedgerRepositoryDB(t testing.TB) (*gorm.DB, *gorm.DB, *storagepostgres.RLS, func()) {
	t.Helper()
	return setupLedgerWithInstaller(t, storagepostgres.GetTestDSN(), storagepostgres.RunUp)
}

func setupLedgerWithInstaller(t testing.TB, testDSN string, install func(context.Context, *gorm.DB) error) (*gorm.DB, *gorm.DB, *storagepostgres.RLS, func()) {
	t.Helper()
	dsn, baseCleanup := testfixture.LedgerDSN(t, testDSN)
	db, err := gorm.Open(gormpostgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, install(t.Context(), db))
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
			GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO %[1]s;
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
	return testfixture.ResetLedgerFixtures(tx)
}

func createLedgerTeam(t *testing.T, db *gorm.DB, rls *storagepostgres.RLS, teamName string) string {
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

func createLedgerProfile(t *testing.T, db *gorm.DB, rls *storagepostgres.RLS, teamID string, profileName string) string {
	t.Helper()
	profileID := uuid.NewString()
	keyPrefix := strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
	require.NoError(t, NewCredentialRepository(db, rls, nil).CreateCredential(context.Background(), &domain.Credential{
		ID: uuid.MustParse(profileID), TeamID: uuid.MustParse(teamID), Name: profileName,
		KeyHash: "hash-" + profileID, KeyPrefix: keyPrefix, KeySuffix: keyPrefix[:6], Scopes: []string{"read", "write"},
	}))
	return profileID
}
