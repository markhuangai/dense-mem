//go:build integration

package postgres

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func newFixtureCluster(t *testing.T) *testfixture.Cluster {
	t.Helper()
	if os.Getenv("DENSE_MEM_REPOSITORY_TESTCONTAINERS") != "1" {
		t.Skip("requires disposable PostgreSQL")
	}
	c := new(testfixture.Cluster)
	t.Cleanup(func() { require.NoError(t, c.Close()) })
	return c
}

func migratedClone(t *testing.T, c *testfixture.Cluster) *testfixture.Clone {
	t.Helper()
	x, err := c.New(t.Context(), func(ctx context.Context, db *gorm.DB) error {
		m, err := NewMigrator(db)
		if err != nil {
			return err
		}
		return m.RunUp(ctx)
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, x.Close()) })
	return x
}

func TestFixtureCloneIsolation(t *testing.T) {
	c := newFixtureCluster(t)
	a, b := migratedClone(t, c), migratedClone(t, c)
	t.Run("roles", func(t *testing.T) {
		require.NotEqual(t, a.Role, b.Role)
		for _, pair := range [][2]*testfixture.Clone{{a, b}, {b, a}} {
			var role string
			var superuser, bypass bool
			require.NoError(t, pair[0].App.Raw("SELECT rolname, rolsuper, rolbypassrls FROM pg_roles WHERE rolname=current_user").Row().Scan(&role, &superuser, &bypass))
			require.Equal(t, pair[0].Role, role)
			require.False(t, superuser)
			require.False(t, bypass)
			require.NoError(t, pair[0].ConnectTo(t.Context(), pair[0]))
			var denied *pgconn.PgError
			require.ErrorAs(t, pair[0].ConnectTo(t.Context(), pair[1]), &denied)
			require.Equal(t, "42501", denied.Code)
		}
	})
	t.Run("teams", func(t *testing.T) {
		team := createTestTeam(t, a.Admin, "owner")
		other := createTestTeam(t, a.Admin, "other")
		owner := createTestCredential(t, a.Admin, team, "owner")
		reader := createTestCredential(t, a.Admin, team, "reader")
		outsider := createTestCredential(t, a.Admin, other, "other")
		rls := NewRLS()
		require.NoError(t, rls.WithSystemTx(t.Context(), a.Admin, func(tx *gorm.DB) error {
			return tx.Exec(`INSERT INTO private_memory_erased_operations(team_id,owner_profile_id,operation_kind,key_hash)
                VALUES (?,?,'remember','original')`, team, owner).Error
		}))
		for _, tc := range []struct {
			db                   *gorm.DB
			team, profile        string
			credentials, private int64
		}{
			{a.App, team.String(), owner.String(), 1, 1},
			{a.App, team.String(), reader.String(), 1, 0},
			{a.App, other.String(), outsider.String(), 0, 0},
			{b.App, team.String(), owner.String(), 0, 0},
			{a.App, team.String(), owner.String(), 1, 1},
		} {
			require.NoError(t, rls.WithTeamProfileTx(t.Context(), tc.db, tc.team, tc.profile, func(tx *gorm.DB) error {
				var n int64
				require.NoError(t, tx.Model(&Credential{}).Where("id=?", owner).Count(&n).Error)
				require.Equal(t, tc.credentials, n)
				require.NoError(t, tx.Raw(`SELECT count(*) FROM private_memory_erased_operations
                    WHERE owner_profile_id=? AND key_hash='original'`, owner).Row().Scan(&n))
				require.Equal(t, tc.private, n)
				if tc.db == a.App && tc.profile != owner.String() {
					result := tx.Exec(`UPDATE private_memory_erased_operations SET key_hash='changed' WHERE owner_profile_id=?`, owner)
					require.NoError(t, result.Error)
					require.Zero(t, result.RowsAffected)
				}
				return nil
			}))
		}
	})
}

func TestFixtureCloneCleanup(t *testing.T) {
	c := newFixtureCluster(t)
	t.Run("interrupted", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := c.New(ctx, nil)
		require.ErrorIs(t, err, context.Canceled)
		failed := errors.New("interrupted migration")
		_, err = c.New(t.Context(), func(ctx context.Context, db *gorm.DB) error {
			if err := db.WithContext(ctx).Exec("CREATE TABLE interrupted_fixture(id int)").Error; err != nil {
				return err
			}
			return failed
		})
		require.ErrorIs(t, err, failed)
	})
	var database, role string
	t.Run("release", func(t *testing.T) {
		x := migratedClone(t, c)
		database, role = x.Database, x.Role
		require.NoError(t, x.Admin.Exec("CREATE TABLE interrupted_fixture(id int)").Error)
	})
	t.Run("fresh", func(t *testing.T) {
		x := migratedClone(t, c)
		var clean bool
		require.NoError(t, x.Admin.Raw(`SELECT to_regclass('interrupted_fixture') IS NULL
 AND NOT EXISTS(SELECT FROM pg_database WHERE datname=?)
 AND NOT EXISTS(SELECT FROM pg_roles WHERE rolname=?)`, database, role).Row().Scan(&clean))
		require.True(t, clean)
	})
}
