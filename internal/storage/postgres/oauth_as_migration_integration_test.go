//go:build integration

package postgres

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

const (
	oauthAuthorizationServerMigrationVersion int64 = 20261129010000
	oauthAuthorizationServerPreviousVersion  int64 = 20261128010001
)

var oauthAuthorizationServerTables = []string{
	"oauth_clients", "oauth_auth_requests", "oauth_grants",
	"oauth_authorization_codes", "oauth_access_tokens", "oauth_refresh_tokens",
}

func TestOAuthAuthorizationServerMigrationCreatesSystemOnlyTables(t *testing.T) {
	ctx := context.Background()
	db, cleanup := openMigrationSQLDB(t, ctx)
	defer cleanup()
	require.NoError(t, runtimeMigrationUpTo(ctx, db, oauthAuthorizationServerMigrationVersion))

	for _, table := range oauthAuthorizationServerTables {
		var enabled, forced bool
		require.NoError(t, db.QueryRowContext(ctx, `
			SELECT relrowsecurity, relforcerowsecurity FROM pg_class WHERE oid = to_regclass($1)
		`, table).Scan(&enabled, &forced))
		require.True(t, enabled, table)
		require.True(t, forced, table)
		var policies int
		var using, check string
		require.NoError(t, db.QueryRowContext(ctx, `
			SELECT count(*), max(qual), max(with_check) FROM pg_policies WHERE schemaname = 'public' AND tablename = $1
		`, table).Scan(&policies, &using, &check))
		require.Equal(t, 1, policies, table)
		require.Contains(t, using, "'system'", table)
		require.Contains(t, check, "'system'", table)
	}

	// No foreign key may reveal whether an unauthenticated pre-scoped team exists.
	var requestedTeamForeignKeys int
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT count(*)
		FROM pg_constraint c
		JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = ANY(c.conkey)
		WHERE c.conrelid = 'oauth_auth_requests'::regclass AND c.contype = 'f' AND a.attname = 'requested_team_id'
	`).Scan(&requestedTeamForeignKeys))
	require.Zero(t, requestedTeamForeignKeys)
	clientID := "dmc_migration_" + uuid.NewString()
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO oauth_clients (client_id, registration_kind, redirect_uris)
			VALUES ($1, 'dcr', ARRAY['http://127.0.0.1/callback'])
		`, clientID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO oauth_auth_requests (
				request_hash, browser_binding_hash, client_id, redirect_uri, code_challenge,
				code_challenge_method, resource, requested_team_id, expires_at
			) VALUES ($1, 'binding', $2, 'http://127.0.0.1/callback', 'challenge', 'S256',
				'https://memory.example.test/mcp', $3, now() + interval '10 minutes')
		`, uuid.NewString(), clientID, uuid.New())
		return err
	}))

	grantColumns := `INSERT INTO oauth_grants (
		id, client_id, auth_source, team_id, identity_id, membership_id, owner_id, credential_id,
		credential_key_fingerprint, sso_provider_id, resource, scopes, expires_at
	) VALUES ($1, $2, $3, $4, $4, $4, $4, $5, $6, $7, 'https://memory.example.test/mcp', ARRAY['read'], now() + interval '1 hour')`
	someID := uuid.New()
	for _, item := range []struct {
		name  string
		query string
		args  []any
		want  string
	}{
		{"empty redirect uris", `INSERT INTO oauth_clients (client_id, registration_kind, redirect_uris) VALUES ($1, 'dcr', ARRAY[]::text[])`, []any{uuid.NewString()}, "23514"},
		{"too many redirect uris", `INSERT INTO oauth_clients (client_id, registration_kind, redirect_uris) SELECT $1, 'cimd', array_agg('https://client.example.test/cb' || n) FROM generate_series(1, 33) AS n`, []any{uuid.NewString()}, "23514"},
		{"confidential client", `INSERT INTO oauth_clients (client_id, registration_kind, redirect_uris, token_endpoint_auth_method) VALUES ($1, 'dcr', ARRAY['http://127.0.0.1/cb'], 'client_secret_post')`, []any{uuid.NewString()}, "23514"},
		{"plain pkce", `INSERT INTO oauth_auth_requests (request_hash, browser_binding_hash, client_id, redirect_uri, code_challenge, code_challenge_method, resource, expires_at) VALUES ($1, 'b', $2, 'r', 'c', 'plain', 'res', now())`, []any{uuid.NewString(), clientID}, "23514"},
		{"team key without credential", grantColumns, []any{uuid.New(), clientID, "team_key", someID, nil, "fingerprint", nil}, "23514"},
		{"team key without fingerprint", grantColumns, []any{uuid.New(), clientID, "team_key", someID, someID, "", nil}, "23514"},
		{"sso with credential", grantColumns, []any{uuid.New(), clientID, "sso", someID, someID, "", someID}, "23514"},
		{"well-formed grant requires live subject rows", grantColumns, []any{uuid.New(), clientID, "sso", someID, nil, "", someID}, "23503"},
	} {
		require.Equal(t, item.want, oauthMigrationStatementState(ctx, db, item.query, item.args...), item.name)
	}
	require.Empty(t, oauthMigrationStatementState(ctx, db, `
		INSERT INTO oauth_clients (client_id, registration_kind, redirect_uris)
		SELECT $1, 'cimd', array_agg('https://client.example.test/cb' || n) FROM generate_series(1, 32) AS n
	`, uuid.NewString()), "thirty-two redirect uris are accepted")

	roleName := "dense_mem_oauth_as_rls_" + uuid.NewString()[:8]
	quotedRole := quoteMigrationIdentifier(roleName)
	if _, err := db.ExecContext(ctx, "CREATE ROLE "+quotedRole+" NOLOGIN NOBYPASSRLS"); err != nil {
		if isPostgresInsufficientPrivilege(err) {
			t.Skipf("migration RLS test requires role administration: %v", err)
		}
		require.NoError(t, err)
	}
	defer func() {
		_, _ = db.ExecContext(ctx, "DROP OWNED BY "+quotedRole)
		_, _ = db.ExecContext(ctx, "DROP ROLE IF EXISTS "+quotedRole)
	}()
	_, err := db.ExecContext(ctx, "GRANT SELECT ON oauth_clients, oauth_auth_requests TO "+quotedRole)
	require.NoError(t, err)
	for mode, want := range map[string]int{"team": 0, "profile": 0, "migration": 0, "system": 2} {
		visible, err := oauthMigrationRoleVisibleRows(ctx, db, quotedRole, mode, clientID)
		require.NoError(t, err)
		require.Equal(t, want, visible, mode)
	}
}

func TestOAuthAuthorizationServerMigrationDownRefusesWhileClientsExist(t *testing.T) {
	ctx := context.Background()
	db, cleanup := openMigrationSQLDB(t, ctx)
	defer cleanup()
	require.NoError(t, runtimeMigrationUpTo(ctx, db, oauthAuthorizationServerMigrationVersion))

	clientID := "dmc_rollback_" + uuid.NewString()
	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO oauth_clients (client_id, registration_kind, redirect_uris)
			VALUES ($1, 'dcr', ARRAY['http://127.0.0.1/callback'])
		`, clientID)
		return err
	}))
	err := runtimeMigrationDownTo(ctx, db, oauthAuthorizationServerPreviousVersion)
	require.ErrorContains(t, err, "refusing built-in OAuth rollback while OAuth clients or active grants exist")
	for _, table := range oauthAuthorizationServerTables {
		require.True(t, tableExists(t, ctx, db, table), table)
	}

	require.NoError(t, execPostgresTxMode(ctx, db, "system", func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM oauth_clients WHERE client_id = $1`, clientID)
		return err
	}))
	require.NoError(t, runtimeMigrationDownTo(ctx, db, oauthAuthorizationServerPreviousVersion))
	for _, table := range oauthAuthorizationServerTables {
		require.False(t, tableExists(t, ctx, db, table), table)
	}
	require.NoError(t, runtimeMigrationUpTo(ctx, db, oauthAuthorizationServerMigrationVersion))
	require.True(t, tableExists(t, ctx, db, "oauth_refresh_tokens"))
}

// oauthMigrationStatementState runs one statement in a rolled-back system
// transaction and returns its SQLSTATE, or "" when it succeeds.
func oauthMigrationStatementState(ctx context.Context, db *sql.DB, query string, args ...any) string {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err.Error()
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tx_mode', 'system', true)`); err != nil {
		return err.Error()
	}
	_, err = tx.ExecContext(ctx, query, args...)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

func oauthMigrationRoleVisibleRows(ctx context.Context, db *sql.DB, quotedRole, mode, clientID string) (int, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SET LOCAL ROLE "+quotedRole); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tx_mode', $1, true)`, mode); err != nil {
		return 0, err
	}
	var visible int
	if err := tx.QueryRowContext(ctx, `
		SELECT (SELECT count(*) FROM oauth_clients WHERE client_id = $1)
		     + (SELECT count(*) FROM oauth_auth_requests WHERE client_id = $1)
	`, clientID).Scan(&visible); err != nil {
		return 0, err
	}
	return visible, tx.Commit()
}
