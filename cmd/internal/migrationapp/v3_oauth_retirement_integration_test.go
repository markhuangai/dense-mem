//go:build integration

package migrationapp

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

func (s schemaCluster) verifyOAuthRetirement(t *testing.T) {
	const active = `{"enabled":true,"audiences":["memory"],"jwks_source":"discovery","algorithms":["RS256"],"scope_claim":"scope","scope_mappings":[{"external_scope":"memory.read","internal_scopes":["read"]}]}`
	const loginOnly = `{"enabled":false,"audiences":null}`
	for _, tc := range []struct {
		name, profile, origin      string
		enabled, retired, affected bool
	}{
		{"enabled", active, domain.V3Fresh, true, false, true},
		{"invalid", `{"enabled":true,"jwks_source":"corrupt"}`, domain.V3Fresh, true, false, true},
		{"unreadable", `{"enabled":false,"unknown":"fixture-private"}`, domain.V3Fresh, true, false, true},
		{"oversize", `{"enabled":false,"scope_claim":"` + strings.Repeat("a", 65536) + `"}`, domain.V3Fresh, true, false, true},
		{"disabled", active, domain.V3Fresh, false, false, false},
		{"retired", active, domain.V3Fresh, false, true, false},
		{"login_only", loginOnly, domain.V3Fresh, true, false, false},
		{"unbound", `{}`, domain.V3Fresh, true, false, false},
		{"upgrade_enabled", active, domain.V3Upgrade, true, false, true},
		{"upgrade_login_only", loginOnly, domain.V3Upgrade, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			name := "oauth_" + tc.name
			db := s.open(t, name, "")
			if tc.origin == domain.V3Upgrade {
				checkStartup(t, db)
			}
			storage.StopAtIntegrityForTest(t, db)
			rls := storage.NewRLS()
			team := &domain.Team{Name: "employees"}
			require.NoError(t, access.NewTeamRepository(db, rls).Create(ctx, team))
			providers := access.NewSSORepository(db, rls)
			provider := domain.SSOProvider{ID: uuid.New(), Name: "employee", Kind: domain.SSOProviderKindGenericOIDC, IssuerURL: "https://issuer.example.test", ClientID: "browser", IdentityClaim: "sub", Enabled: true, GroupsScopes: []string{}}
			require.NoError(t, providers.CreateProvider(ctx, &provider))
			user := domain.SSOIdentity{ProviderID: provider.ID, Subject: "employee", ExternalID: "employee", Active: true}
			require.NoError(t, providers.UpsertIdentity(ctx, &user))
			memberID, family := uuid.New(), uuid.New()
			require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
				// The integrity checkpoint predates membership endings and
				// mapping deletion records. Preserve both original scopes.
				if err := tx.Exec(`INSERT INTO sso_group_mappings(provider_id,team_id,group_id,role,scopes,enabled,origin)
 VALUES(?,?,'readers','member',ARRAY['read','feedback:read'],true,'manual')`, provider.ID, team.ID).Error; err != nil {
					return err
				}
				if err := tx.Exec(`INSERT INTO team_memberships(id,team_id,actor_identity_id,status,maximum_grants,
 sso_provider_id,sso_group_id,sso_entitlement_status,sso_profile_name)
 VALUES(?,?,?,'active',ARRAY['read','feedback:read'],?,'readers','active','employee')`, memberID, team.ID, user.ID, provider.ID).Error; err != nil {
					return err
				}
				if err := tx.Exec(`INSERT INTO membership_grants(membership_id,grant_name,source)
 VALUES($1,'read','legacy_scope'),($1,'feedback:read','legacy_scope')`, memberID).Error; err != nil {
					return err
				}
				if err := tx.Exec(`INSERT INTO ownership_aliases(team_id,legacy_owner_id,canonical_identity_id,reason)
 VALUES(?,?,?,'membership')`, team.ID, memberID, user.ID).Error; err != nil {
					return err
				}
				if err := tx.Exec(`INSERT INTO oauth_clients(client_id,registration_kind,redirect_uris) VALUES('app','dcr',ARRAY['http://127.0.0.1/callback'])`).Error; err != nil {
					return err
				}
				if err := tx.Exec(`INSERT INTO oauth_grants(id,client_id,auth_source,team_id,identity_id,membership_id,owner_id,sso_provider_id,resource,scopes,expires_at)
                    VALUES(?,'app','sso',?,?,?,?,?,'https://memory.example.test/mcp',ARRAY['read','feedback:read'],now()+interval '1 day')`, family, team.ID, user.ID, memberID, memberID, provider.ID).Error; err != nil {
					return err
				}
				if err := tx.Exec(`INSERT INTO oauth_access_tokens(token_hash,grant_id,expires_at) VALUES('access',?,now()+interval '1 hour')`, family).Error; err != nil {
					return err
				}
				if err := tx.Exec(`INSERT INTO oauth_refresh_tokens(id,token_hash,grant_id,expires_at) VALUES(gen_random_uuid(),'refresh',?,now()+interval '1 day')`, family).Error; err != nil {
					return err
				}
				// A second login provider keeps mixed installations in the fixture.
				if err := tx.Exec(`INSERT INTO sso_providers(name,kind,issuer_url,client_id,enabled,retired_at,protected_resource_config)
                  VALUES('legacy','generic_oidc','https://legacy.example.test','legacy',?,CASE WHEN ? THEN now() END,?::jsonb)`, tc.enabled, tc.retired, tc.profile).Error; err != nil {
					return err
				}
				return nil
			}))
			history := v3History(t, db, storage.V3IntegrityVersion)
			verifyFamily := func(revoked, retired bool) {
				t.Helper()
				require.NoError(t, rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
					var grant, accessToken, refresh, scopesMatch bool
					var reason string
					if err := tx.Raw(`SELECT g.revoked_at IS NOT NULL,a.revoked_at IS NOT NULL,r.revoked_at IS NOT NULL,g.revoked_reason,
                      g.scopes=CASE WHEN ? THEN ARRAY['read'] ELSE ARRAY['read','feedback:read'] END
                      FROM oauth_grants g JOIN oauth_access_tokens a ON a.grant_id=g.id JOIN oauth_refresh_tokens r ON r.grant_id=g.id
                      WHERE g.id=? AND g.membership_id=? AND g.owner_id=?`, retired, family, memberID, memberID).Row().Scan(&grant, &accessToken, &refresh, &reason, &scopesMatch); err != nil {
						return err
					}
					require.True(t, scopesMatch)
					require.Equal(t, revoked, grant)
					require.Equal(t, revoked, accessToken)
					require.Equal(t, revoked, refresh)
					if revoked {
						require.Equal(t, "external_authority_retired", reason)
					}
					return nil
				}))
			}
			if tc.name == "enabled" {
				// Fail at the final DDL after the revocation and first drop.
				s.setup(t, name, `CREATE SCHEMA interrupt; CREATE FUNCTION interrupt.stop() RETURNS event_trigger LANGUAGE plpgsql AS $$
                BEGIN IF EXISTS(SELECT FROM pg_event_trigger_ddl_commands() WHERE object_identity='public.team_transfer_identity_mappings') THEN
                RAISE EXCEPTION 'interrupt retirement'; END IF; END $$;
                CREATE EVENT TRIGGER stop_retirement ON ddl_command_end WHEN TAG IN ('ALTER TABLE') EXECUTE FUNCTION interrupt.stop()`)
				logs := newProgressLog(t)
				require.ErrorContains(t, RunUp(ctx, db, time.Minute, logs.logger), "SQLSTATE P0001")
				assertV3Failure(t, logs, "oauth_retirement", "sso_providers", domain.V3Fresh+"/20261228010000", "rolled_back")
				s.setup(t, name, "DROP EVENT TRIGGER stop_retirement; DROP FUNCTION interrupt.stop(); DROP SCHEMA interrupt")
				verifyFamily(false, false)
			}
			logs := newProgressLog(t)
			if tc.name == "enabled" {
				// A failure in the next transaction must not reactivate old grants.
				s.setup(t, name, `CREATE SCHEMA interrupt;
 CREATE FUNCTION interrupt.stop() RETURNS event_trigger LANGUAGE plpgsql AS $$
 BEGIN IF to_regclass('public.recall_feedback_events') IS NULL THEN RAISE EXCEPTION 'interrupt feedback'; END IF; END $$;
 CREATE EVENT TRIGGER stop_feedback ON ddl_command_end WHEN TAG IN ('DROP TABLE') EXECUTE FUNCTION interrupt.stop()`)
				require.ErrorContains(t, RunUp(ctx, db, time.Minute, logs.logger), "SQLSTATE P0001")
				assertV3Failure(t, logs, "retire_recall", "v3_recall_retirement", domain.V3Fresh+"/20261229031632", "rolled_back")
				verifyFamily(true, false)
				s.setup(t, name, "DROP EVENT TRIGGER stop_feedback; DROP FUNCTION interrupt.stop(); DROP SCHEMA interrupt")
			}
			require.NoError(t, RunUp(ctx, db, time.Minute, logs.logger))
			require.Equal(t, tc.affected, progressHas(t, logs, "postgres_v3_oauth_reconnect_required", ""))
			require.NotContains(t, fmt.Sprint(logs.records(t)), "fixture-private")
			verifyFamily(tc.affected, true)
			v3Startup(t, db, tc.origin)
			require.Equal(t, history, v3History(t, db, storage.V3IntegrityVersion))
			verifyFamily(tc.affected, true)
			memberships, err := providers.ListTeamMembershipsForIdentity(ctx, user.ID)
			require.NoError(t, err)
			require.Len(t, memberships, 1)
			require.Equal(t, memberID, memberships[0].Membership.ID)
			require.Equal(t, memberID, memberships[0].Membership.OwnerID)
			require.Equal(t, []string{"read"}, memberships[0].Membership.Grants)
			loaded, err := providers.GetIdentityByProviderSubject(ctx, provider.ID, user.Subject)
			require.NoError(t, err)
			require.Equal(t, user.ID, loaded.ID)
			var visible int
			require.NoError(t, db.Raw("SELECT count(*) FROM oauth_grants").Row().Scan(&visible))
			require.Zero(t, visible)
			if tc.name == "unbound" {
				s.setup(t, name, "ALTER TABLE team_transfer_identity_mappings ADD COLUMN incoming_membership boolean DEFAULT false NOT NULL")
				s.refuse(t, name, db, "team_transfer_identity_mappings")
			}
		})
	}
}
