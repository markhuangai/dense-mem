//go:build integration

package postgres

import (
	"database/sql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestSSOEntitlementRenewalMigration(t *testing.T) {
	for _, populated := range []bool{false, true} {
		t.Run(map[bool]string{false: "fresh", true: "populated"}[populated], func(t *testing.T) {
			ctx := t.Context()
			db, cleanup := openMigrationSQLDB(t, ctx)
			defer cleanup()
			migrator := NewLegacyMigratorWithDB(db)
			require.NoError(t, migrator.RunUpTo(ctx, PublicBaseURLCutoverVersion))
			providers := map[string]string{}
			if populated {
				require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
					for _, kind := range []string{"claims", "machine", "unbound", "directory"} {
						id := uuid.NewString()
						providers[kind] = id
						endpoint := ""
						if kind == "machine" || kind == "directory" {
							endpoint = "https://id.test/users/{subject}/groups"
						}
						if kind == "unbound" {
							endpoint = "https://id.test/me/groups"
						}
						if _, err := tx.ExecContext(ctx, `INSERT INTO sso_providers(id,name,kind,issuer_url,client_id,groups_endpoint,groups_scopes,enabled) VALUES($1,$2,'generic_oidc','https://id.test','browser',$3,ARRAY['read'],true)`, id, kind, endpoint); err != nil {
							return err
						}
						if _, err := tx.ExecContext(ctx, `INSERT INTO sso_entitlement_cache(provider_id,subject,groups,status,checked_at,expires_at) VALUES($1,'person',ARRAY['role'],'active',now(),now()+interval '8 hours')`, id); err != nil {
							return err
						}
						if kind == "directory" {
							if _, err := tx.ExecContext(ctx, `INSERT INTO sso_directory_connectors(provider_id,status,group_pattern) VALUES($1,'active','.*')`, id); err != nil {
								return err
							}
						}
					}
					return nil
				}))
			}
			require.NoError(t, migrator.RunUpTo(ctx, 20261213020000))
			require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
				for kind, id := range providers {
					var fresh bool
					var revision, order int64
					require.NoError(t, tx.QueryRowContext(ctx, `SELECT expires_at>clock_timestamp(),authority_revision,check_order FROM sso_entitlement_cache WHERE provider_id=$1`, id).Scan(&fresh, &revision, &order))
					require.Equal(t, kind == "claims" || kind == "directory", fresh)
					require.EqualValues(t, 1, revision)
					require.Zero(t, order)
				}
				var sequence int64
				require.NoError(t, tx.QueryRowContext(ctx, `SELECT nextval('sso_entitlement_check_order')`).Scan(&sequence))
				require.Positive(t, sequence)
				return nil
			}))
			require.ErrorContains(t, migrator.RunDown(ctx), "forward only")
		})
	}
}
