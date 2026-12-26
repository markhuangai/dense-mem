//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
)

func TestPublicBaseURLCutoverMigration(t *testing.T) {
	ctx := t.Context()
	db, cleanup := openMigrationSQLDB(t, ctx)
	defer cleanup()
	migrator := NewLegacyMigratorWithDB(db)
	require.NoError(t, migrator.RunUpTo(ctx, PublicBaseURLCutoverVersion-1))

	teamID, identityID := insertMigrationTeamProfile(t, ctx, db)
	base := "https://example.test/teams/" + teamID
	root := base + "/mcp"
	clientID := uuid.NewString()
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO oauth_clients(client_id,registration_kind,redirect_uris)
			VALUES($1,'dcr',ARRAY['http://127.0.0.1/callback'])`, clientID)
		return err
	}))
	for _, tc := range []struct{ name, sso, mcp, want, failure string }{
		{"empty", "", "", "", ""},
		{"SSO only", base, "", base, ""},
		{"MCP only", "", base, base, ""},
		{"equivalent", base + "/", base, base, ""},
		{"different hosts", "https://other.example.test", base, "", "public_base_url_conflict"},
		{"different prefixes", "https://example.test/other", base, "", "public_base_url_conflict"},
		{"invalid SSO", "http://employees.example.test", base, "", domain.AppConfigSSOPublicBaseURL},
		{"invalid MCP", base, "https://example.test/?", "", domain.AppConfigMCPPublicBaseURL},
		{"invalid stored whitespace", base, " " + base, "", domain.AppConfigMCPPublicBaseURL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := db.BeginTx(ctx, nil)
			require.NoError(t, err)
			defer tx.Rollback()
			_, err = tx.ExecContext(ctx, "SET LOCAL app.tx_mode='system'")
			require.NoError(t, err)
			setLegacyPublicBases(t, ctx, tx, tc.sso, tc.mcp)
			defaultGrant := seedPublicBaseFamily(t, ctx, tx, clientID, teamID, identityID, root, false)
			aliasGrant := seedPublicBaseFamily(t, ctx, tx, clientID, teamID, identityID, base+"/mcp/c/Gemini-1", false)
			scopedGrant := seedPublicBaseFamily(t, ctx, tx, clientID, teamID, identityID, base+"/teams/"+teamID+"/mcp", true)
			otherGrant := seedPublicBaseFamily(t, ctx, tx, clientID, teamID, identityID, base+"/mcp/c/deeper/mcp", false)
			revokedGrant := seedPublicBaseFamily(t, ctx, tx, clientID, teamID, identityID, base+"/teams/"+teamID+"/mcp", true)
			_, err = tx.ExecContext(ctx, `UPDATE oauth_grants SET revoked_at=now(),revoked_reason='operator_revocation' WHERE id=$1`, revokedGrant)
			require.NoError(t, err)

			err = publicBaseURLCutoverUp(ctx, tx)
			if tc.failure != "" {
				require.ErrorContains(t, err, tc.failure)
				assertPublicBaseFamily(t, ctx, tx, scopedGrant, false, false)
				return
			}
			require.NoError(t, err)
			var stored string
			require.NoError(t, tx.QueryRowContext(ctx, `SELECT value FROM app_config WHERE key='PUBLIC_BASE_URL'`).Scan(&stored))
			require.Equal(t, tc.want, stored)
			var oldRows int
			require.NoError(t, tx.QueryRowContext(ctx, `SELECT count(*) FROM app_config WHERE key IN ('SSO_PUBLIC_BASE_URL','MCP_PUBLIC_BASE_URL')`).Scan(&oldRows))
			require.Zero(t, oldRows)
			newlyActivated := tc.sso != "" && tc.mcp == ""
			assertPublicBaseFamily(t, ctx, tx, defaultGrant, newlyActivated, newlyActivated)
			assertPublicBaseFamily(t, ctx, tx, aliasGrant, newlyActivated, newlyActivated)
			assertPublicBaseFamily(t, ctx, tx, scopedGrant, tc.mcp != "", true)
			assertPublicBaseFamily(t, ctx, tx, otherGrant, false, false)
			var reason string
			require.NoError(t, tx.QueryRowContext(ctx, `SELECT revoked_reason FROM oauth_grants WHERE id=$1`, revokedGrant).Scan(&reason))
			require.Equal(t, "operator_revocation", reason)
		})
	}

	t.Run("new issuer guards each live authorization stage", func(t *testing.T) {
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer tx.Rollback()
		_, err = tx.ExecContext(ctx, "SET LOCAL app.tx_mode='system'")
		require.NoError(t, err)
		newBase := base + "/teams/" + teamID
		family := seedPublicBaseFamily(t, ctx, tx, clientID, teamID, identityID, newBase+"/mcp", true)
		check := func(want bool) {
			t.Helper()
			live, err := PublicBaseURLHasLiveAuthorization(ctx, tx, newBase)
			require.NoError(t, err)
			require.Equal(t, want, live)
		}
		_, err = tx.ExecContext(ctx, `UPDATE oauth_grants SET revoked_at=now() WHERE id=$1`, family)
		require.NoError(t, err)
		_, err = tx.ExecContext(ctx, `UPDATE oauth_authorization_codes SET used_at=now() WHERE code_hash=$1`, family)
		require.NoError(t, err)
		check(true)
		_, err = tx.ExecContext(ctx, `UPDATE oauth_auth_requests SET expires_at=now() WHERE request_hash=$1`, family)
		require.NoError(t, err)
		check(false)
		_, err = tx.ExecContext(ctx, `UPDATE oauth_authorization_codes SET used_at=NULL WHERE code_hash=$1`, family)
		require.NoError(t, err)
		check(true)
		_, err = tx.ExecContext(ctx, `UPDATE oauth_authorization_codes SET expires_at=now() WHERE code_hash=$1`, family)
		require.NoError(t, err)
		check(false)
		_, err = tx.ExecContext(ctx, `UPDATE oauth_grants SET revoked_at=NULL WHERE id=$1`, family)
		require.NoError(t, err)
		check(true)
		_, err = tx.ExecContext(ctx, `UPDATE oauth_grants SET expires_at=now() WHERE id=$1`, family)
		require.NoError(t, err)
		check(false)
	})

	// First try the registered migration on conflicting committed settings. Neither data nor Goose history advances.
	var retained, retired string
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		setLegacyPublicBases(t, ctx, tx, "https://elsewhere.example.test", base)
		retained = seedPublicBaseFamily(t, ctx, tx, clientID, teamID, identityID, root, false)
		retired = seedPublicBaseFamily(t, ctx, tx, clientID, teamID, identityID, base+"/teams/"+teamID+"/mcp", true)
		return nil
	}))
	var failure *PublicBaseURLCutoverError
	require.ErrorAs(t, migrator.RunUpTo(ctx, PublicBaseURLCutoverVersion), &failure)
	require.Equal(t, "public_base_url_conflict", failure.ReasonCode)
	require.Equal(t, domain.AppConfigSSOPublicBaseURL, failure.Setting)
	require.Contains(t, failure.Repair, "PATCH /control/api/config/sso")
	require.NotContains(t, failure.Error(), base)
	var recorded bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM goose_db_version WHERE version_id=$1 AND is_applied)`, PublicBaseURLCutoverVersion).Scan(&recorded))
	require.False(t, recorded)

	// The first writer repairs the conflict. A stale writer queued behind Goose must observe the new constraint.
	var relationOID int64
	require.NoError(t, db.QueryRowContext(ctx, "SELECT 'app_config'::regclass::oid::bigint").Scan(&relationOID))
	waitForLock := func(mode string) {
		t.Helper()
		require.Eventually(t, func() bool {
			var waiting bool
			err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks
				WHERE database=(SELECT oid FROM pg_database WHERE datname=current_database())
				AND relation=$1::oid AND mode=$2 AND NOT granted)`, relationOID, mode).Scan(&waiting)
			return err == nil && waiting
		}, 10*time.Second, 20*time.Millisecond)
	}
	writer, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer writer.Rollback()
	_, err = writer.ExecContext(ctx, "SET LOCAL app.tx_mode='system'")
	require.NoError(t, err)
	var revision string
	require.NoError(t, writer.QueryRowContext(ctx, `SELECT value FROM app_config WHERE key='update_time' FOR UPDATE`).Scan(&revision))
	setLegacyPublicBases(t, ctx, writer, base, base)
	done := make(chan error, 1)
	go func() { done <- migrator.RunUpTo(ctx, PublicBaseURLCutoverVersion) }()
	waitForLock("AccessExclusiveLock")
	staleWriterState := make(chan string, 1)
	go func() {
		staleWriterState <- oauthMigrationStatementState(ctx, db, `INSERT INTO app_config (key,value) VALUES ('MCP_PUBLIC_BASE_URL','https://stale.example.test')
			ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`)
	}()
	waitForLock("RowExclusiveLock")
	started := time.Now()
	require.NoError(t, writer.Commit())
	require.NoError(t, <-done)
	t.Logf("Committed public URL cutover with one surviving and one retired OAuth family in %s after the old writer drained", time.Since(started))
	require.Equal(t, "23514", <-staleWriterState)
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		assertPublicBaseFamily(t, ctx, tx, retained, false, false)
		assertPublicBaseFamily(t, ctx, tx, retired, true, true)
		for _, destination := range []string{base + "/teams/" + teamID, "https://disjoint.example.test"} {
			live, err := PublicBaseURLHasLiveAuthorization(ctx, tx, destination)
			require.NoError(t, err)
			require.False(t, live)
		}
		return nil
	}))
	require.NoError(t, migrator.RunUpTo(ctx, PublicBaseURLCutoverVersion))
	require.ErrorContains(t, migrator.RunDown(ctx), "requires forward recovery")
}

func setLegacyPublicBases(t *testing.T, ctx context.Context, tx *sql.Tx, sso, mcp string) {
	t.Helper()
	_, err := tx.ExecContext(ctx, `UPDATE app_config SET value=CASE key WHEN 'SSO_PUBLIC_BASE_URL' THEN $1 ELSE $2 END
		WHERE key IN ('SSO_PUBLIC_BASE_URL','MCP_PUBLIC_BASE_URL')`, sso, mcp)
	require.NoError(t, err)
}

func seedPublicBaseFamily(t *testing.T, ctx context.Context, tx *sql.Tx, clientID, teamID, identityID, resource string, scoped bool) string {
	t.Helper()
	id := uuid.NewString()
	var membershipID string
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT id FROM team_memberships WHERE team_id=$1 AND actor_identity_id=$2`, teamID, identityID).Scan(&membershipID))
	_, err := tx.ExecContext(ctx, `INSERT INTO oauth_grants(id,client_id,auth_source,team_id,identity_id,membership_id,
		owner_id,credential_id,credential_key_fingerprint,resource,scopes,expires_at)
		VALUES($1,$2,'team_key',$3,$4,$5,$4,$4,'fixture',$6,ARRAY['read'],now()+interval '1 hour')`,
		id, clientID, teamID, identityID, membershipID, resource)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO oauth_authorization_codes(code_hash,client_id,redirect_uri,code_challenge,
		code_challenge_method,auth_source,team_id,identity_id,membership_id,owner_id,credential_id,credential_key_fingerprint,resource,scopes,expires_at)
		VALUES($1,$2,'http://127.0.0.1/callback','challenge','S256','team_key',$3,$4,$5,$4,$4,'fixture',$6,ARRAY['read'],now()+interval '1 minute')`,
		id, clientID, teamID, identityID, membershipID, resource)
	require.NoError(t, err)
	var requestedTeam any
	if scoped {
		requestedTeam = teamID
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO oauth_auth_requests(request_hash,browser_binding_hash,client_id,redirect_uri,
		code_challenge,code_challenge_method,resource,requested_team_id,expires_at)
		VALUES($1,'binding',$2,'http://127.0.0.1/callback','challenge','S256',$3,$4,now()+interval '1 minute')`, id, clientID, resource, requestedTeam)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO oauth_access_tokens(token_hash,grant_id,expires_at) VALUES($1,$2,now()+interval '1 hour')`, id, id)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO oauth_refresh_tokens(id,token_hash,grant_id,expires_at) VALUES($1,$2,$1,now()+interval '1 hour')`, id, id)
	require.NoError(t, err)
	return id
}

func assertPublicBaseFamily(t *testing.T, ctx context.Context, tx *sql.Tx, id string, retired, requestExpired bool) {
	t.Helper()
	var grant, access, refresh, code, pending bool
	require.NoError(t, tx.QueryRowContext(ctx, `
		SELECT g.revoked_at IS NOT NULL, a.revoked_at IS NOT NULL, r.revoked_at IS NOT NULL,
		       c.expires_at <= CURRENT_TIMESTAMP, p.expires_at <= CURRENT_TIMESTAMP
		FROM oauth_grants g JOIN oauth_access_tokens a ON a.grant_id=g.id JOIN oauth_refresh_tokens r ON r.grant_id=g.id
		JOIN oauth_authorization_codes c ON c.code_hash=g.id::text JOIN oauth_auth_requests p ON p.request_hash=g.id::text
		WHERE g.id=$1`, id).Scan(&grant, &access, &refresh, &code, &pending))
	require.Equal(t, retired, grant)
	require.Equal(t, retired, access)
	require.Equal(t, retired, refresh)
	require.Equal(t, retired, code)
	require.Equal(t, requestExpired, pending)
}
