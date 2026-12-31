//go:build integration

package postgres

import (
	"context"
	"errors"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestRLSPoliciesCredentialIsolation(t *testing.T) {
	ctx := context.Background()
	db, cleanup := setupRLSTestDB(t)
	defer cleanup()
	require.NoError(t, RunUp(ctx, db), "the restricted role must be able to restart after fixture setup")

	rls := NewRLS()
	teamA := createTestTeam(t, db, "Team A")
	teamB := createTestTeam(t, db, "Team B")
	credentialA := createTestCredential(t, db, teamA, "Profile A")
	credentialB := createTestCredential(t, db, teamB, "Profile B")

	var count int64
	err := rls.WithTeamTx(ctx, db, teamA.String(), func(tx *gorm.DB) error {
		return tx.Model(&Credential{}).Where("kind = ?", "api_key").Count(&count).Error
	})
	if err != nil {
		t.Fatalf("failed to query as team A: %v", err)
	}
	if count != 1 {
		t.Fatalf("team A should see exactly 1 credential, got %d", count)
	}

	var found Credential
	err = rls.WithTeamTx(ctx, db, teamA.String(), func(tx *gorm.DB) error {
		return tx.First(&found, "id = ?", credentialB).Error
	})
	if err == nil {
		t.Fatal("team A should not read team B's credential")
	}

	err = rls.WithTeamTx(ctx, db, teamB.String(), func(tx *gorm.DB) error {
		return tx.Model(&Credential{}).Count(&count).Error
	})
	if err != nil {
		t.Fatalf("failed to query as team B: %v", err)
	}
	if count != 1 {
		t.Fatalf("team B should see exactly 1 credential, got %d", count)
	}

	err = rls.WithTeamTx(ctx, db, teamB.String(), func(tx *gorm.DB) error {
		return tx.First(&found, "id = ?", credentialA).Error
	})
	if err == nil {
		t.Fatal("team B should not read team A's credential")
	}
}

func TestRLSPoliciesSystemSeesAll(t *testing.T) {
	ctx := context.Background()
	db, cleanup := setupRLSTestDB(t)
	defer cleanup()

	rls := NewRLS()
	teamA := createTestTeam(t, db, "Team A")
	teamB := createTestTeam(t, db, "Team B")
	createTestCredential(t, db, teamA, "Profile A")
	createTestCredential(t, db, teamB, "Profile B")

	var count int64
	err := rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Model(&Credential{}).Count(&count).Error
	})
	if err != nil {
		t.Fatalf("failed to query credentials as system transaction: %v", err)
	}
	if count != 2 {
		t.Fatalf("system transaction should see exactly 2 credentials, got %d", count)
	}

	err = rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Model(&Team{}).Count(&count).Error
	})
	if err != nil {
		t.Fatalf("failed to query teams as system transaction: %v", err)
	}
	if count < 2 {
		t.Fatalf("system transaction should see at least 2 teams, got %d", count)
	}
}

func TestRLSPoliciesAuditLogAppendable(t *testing.T) {
	ctx := context.Background()
	db, cleanup := setupRLSTestDB(t)
	defer cleanup()

	rls := NewRLS()
	teamID := createTestTeam(t, db, "Audit Team")
	profileID := createTestCredential(t, db, teamID, "Audit Profile")

	err := rls.WithTeamTx(ctx, db, teamID.String(), func(tx *gorm.DB) error {
		return tx.Create(&AuditLog{
			ID:             uuid.New(),
			TeamID:         &teamID,
			ActorProfileID: &profileID,
			Operation:      "test_operation",
			EntityType:     "test_entity",
			EntityID:       "test-123",
			ActorRole:      "member",
			Timestamp:      time.Now(),
		}).Error
	})
	if err != nil {
		t.Fatalf("team transaction should insert audit log: %v", err)
	}

	err = rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Create(&AuditLog{
			ID:         uuid.New(),
			TeamID:     &teamID,
			Operation:  "system_test_operation",
			EntityType: "test_entity",
			EntityID:   "test-456",
			ActorRole:  "system",
			Timestamp:  time.Now(),
		}).Error
	})
	if err != nil {
		t.Fatalf("system transaction should insert audit log: %v", err)
	}

	var count int64
	err = rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		return tx.Model(&AuditLog{}).Count(&count).Error
	})
	if err != nil {
		t.Fatalf("failed to count audit logs: %v", err)
	}
	if count < 2 {
		t.Fatalf("system transaction should see at least 2 audit log entries, got %d", count)
	}
}

func TestWithTeamTxSetsLegacyProfileSetting(t *testing.T) {
	ctx := context.Background()
	db, cleanup := setupRLSTestDB(t)
	defer cleanup()

	rls := NewRLS()
	teamID := uuid.New().String()

	err := rls.WithTeamTx(ctx, db, teamID, func(tx *gorm.DB) error {
		var currentProfileID string
		var currentTxMode string

		if err := tx.Raw("SELECT current_setting('app.current_profile_id', true)").Scan(&currentProfileID).Error; err != nil {
			return err
		}
		if err := tx.Raw("SELECT current_setting('app.tx_mode', true)").Scan(&currentTxMode).Error; err != nil {
			return err
		}

		if currentProfileID != teamID {
			t.Fatalf("expected legacy profile setting %s, got %s", teamID, currentProfileID)
		}
		if currentTxMode != "team" {
			t.Fatalf("expected tx_mode team, got %s", currentTxMode)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("transaction failed: %v", err)
	}

	var currentProfileID string
	var currentTxMode string
	if err := db.Raw("SELECT current_setting('app.current_profile_id', true)").Scan(&currentProfileID).Error; err != nil {
		t.Fatalf("failed to check profile_id outside transaction: %v", err)
	}
	if currentProfileID != "" {
		t.Fatalf("profile_id should be empty outside transaction, got %s", currentProfileID)
	}
	if err := db.Raw("SELECT current_setting('app.tx_mode', true)").Scan(&currentTxMode).Error; err != nil {
		t.Fatalf("failed to check tx_mode outside transaction: %v", err)
	}
	if currentTxMode != "" {
		t.Fatalf("tx_mode should be empty outside transaction, got %s", currentTxMode)
	}
}

func TestWithSystemTx(t *testing.T) {
	ctx := context.Background()
	db, cleanup := setupRLSTestDB(t)
	defer cleanup()

	rls := NewRLS()
	err := rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		var currentProfileID string
		var currentTxMode string

		if err := tx.Raw("SELECT current_setting('app.current_profile_id', true)").Scan(&currentProfileID).Error; err != nil {
			return err
		}
		if err := tx.Raw("SELECT current_setting('app.tx_mode', true)").Scan(&currentTxMode).Error; err != nil {
			return err
		}

		if currentProfileID != "" {
			t.Fatalf("expected empty profile_id for system transaction, got %s", currentProfileID)
		}
		if currentTxMode != "system" {
			t.Fatalf("expected tx_mode system, got %s", currentTxMode)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("transaction failed: %v", err)
	}
}

func TestWithSystemModeInTxRestoresAndRollsBack(t *testing.T) {
	db, cleanup := setupRLSTestDB(t)
	defer cleanup()
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)

	teamA := createTestTeam(t, db, "Team A")
	teamC := createTestTeam(t, db, "Team C")
	profileA := createTestCredential(t, db, teamA, "Owner A")
	profileB := createTestCredential(t, db, teamA, "Owner B")
	profileC := createTestCredential(t, db, teamC, "Owner C")
	spaceA := uuid.New()
	ctx := requestctx.WithAllowedSpaces(context.Background(), []domain.MemorySpaceAccess{{ID: spaceA}})
	rls := NewRLS()
	type scope struct {
		TxID, Team, Profile, Mode, Spaces, StorageLayout, TopicLayout string
	}
	readScope := func(tx *gorm.DB) scope {
		t.Helper()
		var current scope
		err := tx.Raw(`SELECT pg_current_xact_id()::text, current_setting('app.current_team_id'),
			current_setting('app.current_profile_id'), current_setting('app.tx_mode'), current_setting('app.allowed_space_ids'),
			COALESCE(current_setting('app.storage_layout',true),''), COALESCE(current_setting('app.topic_layout',true),'')`).
			Row().Scan(&current.TxID, &current.Team, &current.Profile, &current.Mode, &current.Spaces, &current.StorageLayout, &current.TopicLayout)
		require.NoError(t, err)
		return current
	}
	assertVisible := func(tx *gorm.DB, want ...uuid.UUID) {
		t.Helper()
		var ids []uuid.UUID
		require.NoError(t, tx.Model(&Credential{}).Where("id IN ?", []uuid.UUID{profileA, profileB, profileC}).Pluck("id", &ids).Error)
		require.ElementsMatch(t, want, ids)
	}
	callbackErr := errors.New("callback failed")
	marker := uuid.New()
	err = rls.WithTeamProfileTx(ctx, db, teamA.String(), profileA.String(), func(tx *gorm.DB) error {
		before := readScope(tx)
		require.Equal(t, scope{before.TxID, teamA.String(), profileA.String(), "profile", spaceA.String(), "", ""}, before)
		assertVisible(tx, profileA, profileB)
		require.NoError(t, WithSystemModeInTx(ctx, tx, teamA.String(), profileA.String(), func(system *gorm.DB) error {
			require.Equal(t, scope{before.TxID, "", "", "system", before.Spaces, "", ""}, readScope(system))
			assertVisible(system, profileA, profileB, profileC)
			return nil
		}))
		require.Equal(t, before, readScope(tx))
		err := WithSystemModeInTx(ctx, tx, teamA.String(), profileA.String(), func(system *gorm.DB) error {
			require.NoError(t, system.Create(&AuditLog{ID: marker, TeamID: &teamA, Operation: "test", EntityType: "test", EntityID: "rollback", ActorRole: "system", Timestamp: time.Now()}).Error)
			return callbackErr
		})
		require.ErrorIs(t, err, callbackErr)
		require.Equal(t, before, readScope(tx))
		assertVisible(tx, profileA, profileB)
		return err
	})
	require.ErrorIs(t, err, callbackErr)
	require.NoError(t, rls.WithTeamProfileTx(context.Background(), db, teamA.String(), profileB.String(), func(tx *gorm.DB) error {
		current := readScope(tx)
		require.Equal(t, profileB.String(), current.Profile)
		require.Empty(t, current.Spaces)
		var count int64
		require.NoError(t, tx.Model(&AuditLog{}).Where("id = ?", marker).Count(&count).Error)
		require.Zero(t, count)
		assertVisible(tx, profileA, profileB)
		return nil
	}))
	for _, callback := range []error{nil, callbackErr} {
		err := rls.WithTeamProfileTx(ctx, db, teamA.String(), profileA.String(), func(tx *gorm.DB) error {
			return WithSystemModeInTx(ctx, tx, teamA.String(), profileA.String(), func(system *gorm.DB) error {
				require.Error(t, system.Exec("SELECT 1 / 0").Error)
				return callback
			})
		})
		if callback != nil {
			require.ErrorIs(t, err, callback)
		} else {
			var postgresErr *pgconn.PgError
			require.ErrorAs(t, err, &postgresErr)
			require.Equal(t, "25P02", postgresErr.Code)
		}
	}
	require.NoError(t, rls.WithTeamProfileTx(context.Background(), db, teamC.String(), profileC.String(), func(tx *gorm.DB) error {
		current := readScope(tx)
		require.Equal(t, profileC.String(), current.Profile)
		require.Equal(t, "profile", current.Mode)
		require.Empty(t, current.Spaces)
		assertVisible(tx, profileC)
		return nil
	}))
}

func TestReadOnlyRepeatableReadTransactionOptions(t *testing.T) {
	ctx := context.Background()
	db, cleanup := setupRLSTestDB(t)
	defer cleanup()

	rls := NewRLS()
	teamID := createTestTeam(t, db, "Read-only team")
	otherTeamID := createTestTeam(t, db, "Other read-only team")
	createTestCredential(t, db, teamID, "Authorized profile")
	createTestCredential(t, db, otherTeamID, "Foreign profile")
	var isolation, readOnly string
	var visibleProfiles int64
	err := rls.WithTeamReadOnlyRepeatableTx(ctx, db, teamID.String(), func(tx *gorm.DB) error {
		if err := tx.Raw("SHOW transaction_isolation").Scan(&isolation).Error; err != nil {
			return err
		}
		if err := tx.Raw("SHOW transaction_read_only").Scan(&readOnly).Error; err != nil {
			return err
		}
		if err := tx.Model(&Credential{}).Where("kind = ?", "api_key").Count(&visibleProfiles).Error; err != nil {
			return err
		}
		return tx.Exec("UPDATE teams SET updated_at = updated_at WHERE id = ?", teamID).Error
	})

	if err == nil {
		t.Fatal("read-only repeatable-read transaction should reject writes")
	}
	if isolation != "repeatable read" {
		t.Fatalf("expected repeatable read isolation, got %q", isolation)
	}
	if readOnly != "on" {
		t.Fatalf("expected read-only transaction, got %q", readOnly)
	}
	if visibleProfiles != 1 {
		t.Fatalf("expected one team-scoped profile, got %d", visibleProfiles)
	}
}

func setupRLSTestDB(t *testing.T) (*gorm.DB, func()) {
	t.Helper()

	dsn := GetTestDSN()
	containerCleanup := func() {}
	if dsn == "" {
		if os.Getenv("DENSE_MEM_REPOSITORY_TESTCONTAINERS") != "1" {
			t.Skip("set DENSE_MEM_REPOSITORY_TESTCONTAINERS=1 to run disposable RLS integration tests")
		}
		container, err := testfixture.Run(context.Background(), "pgvector/pgvector:0.8.2-pg18-trixie", postgresTestContainerOptions()...)
		if err != nil {
			t.Skipf("Postgres not available: %v", err)
		}
		dsn, err = postgresTestContainerDSN(context.Background(), container)
		if err != nil {
			_ = container.Terminate(context.Background())
			t.Skipf("Postgres connection string unavailable: %v", err)
		}
		containerCleanup = func() { _ = container.Terminate(context.Background()) }
	}

	adminDB, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to connect to test database: %v", err)
	}

	ctx := context.Background()
	migrator, err := NewMigrator(adminDB)
	if err != nil {
		t.Fatalf("failed to create migrator: %v", err)
	}
	if err := migrator.RunUp(ctx); err != nil {
		t.Fatalf("failed to run migrations: %v", err)
	}

	rls := NewRLS()
	reset := func(tx *gorm.DB) error {
		return testfixture.TruncateLedgerTables(tx, "ownership_aliases", "membership_grants", "credentials",
			"team_memberships", "identity_external_links", "actor_identities", "teams", "audit_log")
	}
	if err := rls.WithSystemTx(ctx, adminDB, reset); err != nil {
		t.Fatalf("failed to truncate fixture tables before test: %v", err)
	}
	const runtimeRole = "densemem_rls_e2e"
	const runtimePassword = "densemem_rls_e2e"
	if err := adminDB.Exec(`
		DO $$
		BEGIN
			IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'densemem_rls_e2e') THEN
				CREATE ROLE densemem_rls_e2e LOGIN PASSWORD 'densemem_rls_e2e' NOSUPERUSER NOBYPASSRLS;
			ELSE
				ALTER ROLE densemem_rls_e2e LOGIN PASSWORD 'densemem_rls_e2e' NOSUPERUSER NOBYPASSRLS;
			END IF;
		END $$;
		GRANT USAGE ON SCHEMA public TO densemem_rls_e2e;
		GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO densemem_rls_e2e;
		GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO densemem_rls_e2e;
		GRANT EXECUTE ON FUNCTION dense_mem_active_space_generation(UUID, UUID), dense_mem_lock_memory_space(UUID, UUID) TO densemem_rls_e2e;
	`).Error; err != nil {
		t.Fatalf("failed to provision RLS runtime role: %v", err)
	}
	runtimeURL, err := url.Parse(dsn)
	if err != nil || runtimeURL.Scheme == "" || runtimeURL.Host == "" {
		t.Fatalf("RLS integration tests require a URL-form DSN: %v", err)
	}
	runtimeURL.User = url.UserPassword(runtimeRole, runtimePassword)
	runtimeDB, err := gorm.Open(postgres.Open(runtimeURL.String()), &gorm.Config{})
	if err != nil {
		t.Fatalf("failed to connect as RLS runtime role: %v", err)
	}

	cleanup := func() {
		if err := rls.WithSystemTx(ctx, adminDB, reset); err != nil {
			t.Errorf("reset RLS fixtures: %v", err)
		}
		if sqlDB, err := runtimeDB.DB(); err == nil && sqlDB != nil {
			_ = sqlDB.Close()
		}
		_ = adminDB.Exec("REASSIGN OWNED BY densemem_rls_e2e TO CURRENT_USER; DROP OWNED BY densemem_rls_e2e; DROP ROLE IF EXISTS densemem_rls_e2e").Error
		if sqlDB, err := adminDB.DB(); err == nil && sqlDB != nil {
			_ = sqlDB.Close()
		}
		containerCleanup()
	}

	return runtimeDB, cleanup
}

type Team struct {
	ID          uuid.UUID  `gorm:"type:uuid;primary_key"`
	Name        string     `gorm:"type:varchar(100);not null"`
	Description string     `gorm:"type:text;not null;default:''"`
	Metadata    string     `gorm:"type:jsonb;not null;default:'{}'"`
	Config      string     `gorm:"type:jsonb;not null;default:'{}'"`
	Status      string     `gorm:"type:varchar(20);not null;default:'active'"`
	CreatedAt   time.Time  `gorm:"type:timestamptz;not null;default:now()"`
	UpdatedAt   time.Time  `gorm:"type:timestamptz;not null;default:now()"`
	DeletedAt   *time.Time `gorm:"type:timestamptz"`
}

func (Team) TableName() string {
	return "teams"
}

type Credential struct {
	ID     uuid.UUID `gorm:"type:uuid;primary_key"`
	TeamID uuid.UUID `gorm:"type:uuid;not null"`
}

func (Credential) TableName() string {
	return "credentials"
}

type AuditLog struct {
	ID             uuid.UUID  `gorm:"type:uuid;primary_key"`
	TeamID         *uuid.UUID `gorm:"type:uuid"`
	Timestamp      time.Time  `gorm:"type:timestamptz;not null;default:now()"`
	Operation      string     `gorm:"type:varchar(64);not null"`
	EntityType     string     `gorm:"type:varchar(64);not null"`
	EntityID       string     `gorm:"type:text;not null"`
	BeforePayload  *string    `gorm:"type:jsonb"`
	AfterPayload   *string    `gorm:"type:jsonb"`
	ActorProfileID *uuid.UUID `gorm:"type:uuid"`
	ActorRole      string     `gorm:"type:varchar(20)"`
	ClientIP       *string    `gorm:"type:inet"`
	CorrelationID  *string    `gorm:"type:text"`
	Metadata       string     `gorm:"type:jsonb;not null;default:'{}'"`
}

func (AuditLog) TableName() string {
	return "audit_log"
}

func createTestTeam(t *testing.T, db *gorm.DB, name string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	team := Team{
		ID:          id,
		Name:        name,
		Description: "Test team",
		Metadata:    "{}",
		Config:      "{}",
		Status:      "active",
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	err := NewRLS().WithTeamTx(context.Background(), db, id.String(), func(tx *gorm.DB) error {
		return tx.Create(&team).Error
	})
	if err != nil {
		t.Fatalf("failed to create test team: %v", err)
	}
	return id
}

func createTestCredential(t *testing.T, db *gorm.DB, teamID uuid.UUID, name string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	// Credential issuance binds the membership's private space in system mode.
	err := NewRLS().WithSystemTx(context.Background(), db, func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO actor_identities (id, kind, team_id, display_name)
			VALUES (?, 'api_client', ?, ?)
		`, id, teamID, name).Error; err != nil {
			return err
		}
		var membershipID uuid.UUID
		if err := tx.Raw(`
			INSERT INTO team_memberships (actor_identity_id, team_id, maximum_grants)
			VALUES (?, ?, ARRAY['read']::text[])
			RETURNING id
		`, id, teamID).Row().Scan(&membershipID); err != nil {
			return err
		}
		if err := tx.Exec(`
			INSERT INTO membership_grants (membership_id, grant_name)
			VALUES (?, 'read')
		`, membershipID).Error; err != nil {
			return err
		}
		if err := tx.Exec(`
			INSERT INTO credentials (
				id, actor_identity_id, team_id, key_hash, key_prefix, key_suffix, name, scopes
			) VALUES (?, ?, ?, ?, ?, ?, ?, ARRAY['read']::text[])
		`, id, id, teamID, "test_hash_"+id.String(), id.String()[:24], id.String()[:6], name).Error; err != nil {
			return err
		}
		return tx.Exec(`
			INSERT INTO ownership_aliases (team_id, legacy_owner_id, canonical_identity_id, credential_id)
			VALUES (?, ?, ?, ?)
		`, teamID, id, id, id).Error
	})
	if err != nil {
		t.Fatalf("failed to create test credential: %v", err)
	}
	return id
}

// TestRLSContextSingleStatement verifies that every RLS helper installs its
// whole transaction-local context in one statement, with unchanged values.
func TestRLSContextSingleStatement(t *testing.T) {
	db, cleanup := setupRLSTestDB(t)
	defer cleanup()
	statements := 0
	require.NoError(t, db.Callback().Raw().After("gorm:raw").Register("test:count_rls_statements", func(*gorm.DB) { statements++ }))
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:count_rls_queries", func(*gorm.DB) { statements++ }))

	teamID, profileID, spaceID := uuid.NewString(), uuid.NewString(), uuid.New()
	ctx := requestctx.WithAllowedSpaces(context.Background(), []domain.MemorySpaceAccess{{ID: spaceID}})
	type settings struct{ Team, Profile, Spaces, Owner, Mode, Role string }
	read := func(tx *gorm.DB) settings {
		t.Helper()
		var current settings
		require.NoError(t, tx.Raw(`SELECT current_setting('app.current_team_id', true), current_setting('app.current_profile_id', true),
			current_setting('app.allowed_space_ids', true), COALESCE(current_setting('app.memory_owner_id', true), ''),
			current_setting('app.tx_mode', true), COALESCE(current_setting('app.role', true), '')`).Row().
			Scan(&current.Team, &current.Profile, &current.Spaces, &current.Owner, &current.Mode, &current.Role))
		return current
	}
	rls := NewRLS()
	cases := []struct {
		name string
		run  func(fn func(tx *gorm.DB) error) error
		want settings
	}{
		{"team", func(fn func(*gorm.DB) error) error { return rls.WithTeamTx(ctx, db, teamID, fn) },
			settings{teamID, teamID, spaceID.String(), "", "team", ""}},
		{"profile", func(fn func(*gorm.DB) error) error { return rls.WithTeamProfileTx(ctx, db, teamID, profileID, fn) },
			settings{teamID, profileID, spaceID.String(), "", "profile", ""}},
		{"system", func(fn func(*gorm.DB) error) error { return rls.WithSystemTx(ctx, db, fn) },
			settings{"", "", "", "", "system", "admin"}},
		{"team read-only", func(fn func(*gorm.DB) error) error { return rls.WithTeamReadOnlyRepeatableTx(ctx, db, teamID, fn) },
			settings{teamID, teamID, spaceID.String(), "", "team", ""}},
		{"profile read-only", func(fn func(*gorm.DB) error) error {
			return rls.WithTeamProfileReadOnlyRepeatableTx(ctx, db, teamID, profileID, fn)
		}, settings{teamID, profileID, spaceID.String(), "", "profile", ""}},
		{"system read-only", func(fn func(*gorm.DB) error) error { return rls.WithSystemReadOnlyRepeatableTx(ctx, db, fn) },
			settings{"", "", "", "", "system", "admin"}},
	}
	for _, tc := range cases {
		statements = 0
		require.NoError(t, tc.run(func(tx *gorm.DB) error {
			require.Equal(t, 1, statements, "%s: context setup must be one statement", tc.name)
			require.Equal(t, tc.want, read(tx), tc.name)
			return nil
		}), tc.name)
	}

	require.NoError(t, rls.WithTeamProfileTx(ctx, db, teamID, profileID, func(tx *gorm.DB) error {
		statements = 0
		require.NoError(t, WithSystemModeInTx(ctx, tx, teamID, profileID, func(system *gorm.DB) error {
			require.Equal(t, 1, statements, "system mode switch must be one statement")
			require.Equal(t, settings{"", "", spaceID.String(), "", "system", ""}, read(system))
			statements = 0
			return nil
		}))
		require.Equal(t, 1, statements, "profile mode reset must be one statement")
		require.Equal(t, settings{teamID, profileID, spaceID.String(), "", "profile", ""}, read(tx))
		return nil
	}))
}
