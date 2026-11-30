-- Lock/rewrite impact: creates six empty oauth_* tables and their indexes; no existing table is rewritten. Foreign keys briefly take SHARE ROW EXCLUSIVE locks on teams, actor_identities, team_memberships, credentials, and sso_providers, bounded by lock_timeout.
-- RLS impact: every oauth_* table enables and forces row-level security with one system-only policy; team, profile, and migration modes see no rows.
-- Backfill: none; the built-in authorization server starts with no clients, requests, codes, grants, or tokens.
-- Backward compatibility: additive; earlier binaries never read oauth_* tables and keep their existing authentication paths.
-- Rollback: Down locks the oauth_* tables and refuses while any oauth_clients row or active oauth_grants row exists; otherwise it drops all six tables.

-- +goose Up
-- +goose StatementBegin
SET LOCAL app.tx_mode = 'migration';
SET LOCAL lock_timeout = '5s';

CREATE TABLE oauth_clients (
    client_id TEXT PRIMARY KEY,
    registration_kind TEXT NOT NULL CHECK (registration_kind IN ('dcr', 'cimd')),
    client_name TEXT NOT NULL DEFAULT '',
    redirect_uris TEXT[] NOT NULL CHECK (cardinality(redirect_uris) BETWEEN 1 AND 32),
    grant_types TEXT[] NOT NULL DEFAULT ARRAY['authorization_code', 'refresh_token']::text[],
    response_types TEXT[] NOT NULL DEFAULT ARRAY['code']::text[],
    token_endpoint_auth_method TEXT NOT NULL DEFAULT 'none' CHECK (token_endpoint_auth_method = 'none'),
    scope TEXT NOT NULL DEFAULT '',
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(metadata) = 'object'),
    metadata_etag TEXT NOT NULL DEFAULT '',
    metadata_expires_at TIMESTAMPTZ NULL,
    last_used_at TIMESTAMPTZ NULL,
    expires_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX oauth_clients_registration_kind_idx ON oauth_clients (registration_kind, created_at);

-- requested_team_id deliberately has no foreign key: an unauthenticated
-- authorize request must not learn whether a team exists.
CREATE TABLE oauth_auth_requests (
    request_hash TEXT PRIMARY KEY,
    browser_binding_hash TEXT NOT NULL,
    csrf_hash TEXT NOT NULL DEFAULT '',
    client_id TEXT NOT NULL REFERENCES oauth_clients(client_id) ON DELETE CASCADE,
    redirect_uri TEXT NOT NULL,
    state TEXT NOT NULL DEFAULT '',
    code_challenge TEXT NOT NULL,
    code_challenge_method TEXT NOT NULL CHECK (code_challenge_method = 'S256'),
    resource TEXT NOT NULL,
    requested_team_id UUID NULL,
    requested_scopes TEXT[] NOT NULL DEFAULT ARRAY[]::text[],
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX oauth_auth_requests_client_id_idx ON oauth_auth_requests (client_id);
CREATE INDEX oauth_auth_requests_requested_team_idx ON oauth_auth_requests (requested_team_id)
    WHERE requested_team_id IS NOT NULL;
CREATE INDEX oauth_auth_requests_expires_at_idx ON oauth_auth_requests (expires_at);

CREATE TABLE oauth_grants (
    id UUID PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES oauth_clients(client_id) ON DELETE CASCADE,
    auth_source TEXT NOT NULL CHECK (auth_source IN ('team_key', 'sso')),
    team_id UUID NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
    identity_id UUID NOT NULL REFERENCES actor_identities(id) ON DELETE CASCADE,
    membership_id UUID NOT NULL REFERENCES team_memberships(id) ON DELETE CASCADE,
    owner_id UUID NOT NULL,
    credential_id UUID NULL REFERENCES credentials(id) ON DELETE CASCADE,
    credential_key_fingerprint TEXT NOT NULL DEFAULT '',
    sso_provider_id UUID NULL REFERENCES sso_providers(id) ON DELETE CASCADE,
    resource TEXT NOT NULL,
    scopes TEXT[] NOT NULL CHECK (cardinality(scopes) > 0),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ NULL,
    revoked_reason TEXT NOT NULL DEFAULT '',
    CONSTRAINT oauth_grants_auth_source_shape CHECK (
        (auth_source = 'team_key' AND credential_id IS NOT NULL AND credential_key_fingerprint <> '' AND sso_provider_id IS NULL)
        OR (auth_source = 'sso' AND sso_provider_id IS NOT NULL AND credential_id IS NULL AND credential_key_fingerprint = '')
    )
);
CREATE INDEX oauth_grants_client_id_idx ON oauth_grants (client_id);
CREATE INDEX oauth_grants_team_created_idx ON oauth_grants (team_id, created_at DESC);
CREATE INDEX oauth_grants_identity_id_idx ON oauth_grants (identity_id);
CREATE INDEX oauth_grants_membership_id_idx ON oauth_grants (membership_id);
CREATE INDEX oauth_grants_credential_id_idx ON oauth_grants (credential_id) WHERE credential_id IS NOT NULL;
CREATE INDEX oauth_grants_sso_provider_id_idx ON oauth_grants (sso_provider_id) WHERE sso_provider_id IS NOT NULL;
CREATE INDEX oauth_grants_expires_at_idx ON oauth_grants (expires_at);
CREATE INDEX oauth_grants_revoked_at_idx ON oauth_grants (revoked_at) WHERE revoked_at IS NOT NULL;

CREATE TABLE oauth_authorization_codes (
    code_hash TEXT PRIMARY KEY,
    client_id TEXT NOT NULL REFERENCES oauth_clients(client_id) ON DELETE CASCADE,
    redirect_uri TEXT NOT NULL,
    code_challenge TEXT NOT NULL,
    code_challenge_method TEXT NOT NULL CHECK (code_challenge_method = 'S256'),
    auth_source TEXT NOT NULL CHECK (auth_source IN ('team_key', 'sso')),
    team_id UUID NOT NULL REFERENCES teams(id) ON DELETE CASCADE,
    identity_id UUID NOT NULL REFERENCES actor_identities(id) ON DELETE CASCADE,
    membership_id UUID NOT NULL REFERENCES team_memberships(id) ON DELETE CASCADE,
    owner_id UUID NOT NULL,
    credential_id UUID NULL REFERENCES credentials(id) ON DELETE CASCADE,
    credential_key_fingerprint TEXT NOT NULL DEFAULT '',
    sso_provider_id UUID NULL REFERENCES sso_providers(id) ON DELETE CASCADE,
    resource TEXT NOT NULL,
    scopes TEXT[] NOT NULL CHECK (cardinality(scopes) > 0),
    issued_grant_id UUID NULL REFERENCES oauth_grants(id) ON DELETE SET NULL,
    used_at TIMESTAMPTZ NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT oauth_authorization_codes_auth_source_shape CHECK (
        (auth_source = 'team_key' AND credential_id IS NOT NULL AND credential_key_fingerprint <> '' AND sso_provider_id IS NULL)
        OR (auth_source = 'sso' AND sso_provider_id IS NOT NULL AND credential_id IS NULL AND credential_key_fingerprint = '')
    )
);
CREATE INDEX oauth_authorization_codes_team_id_idx ON oauth_authorization_codes (team_id);
CREATE INDEX oauth_authorization_codes_credential_id_idx ON oauth_authorization_codes (credential_id)
    WHERE credential_id IS NOT NULL;
CREATE INDEX oauth_authorization_codes_issued_grant_id_idx ON oauth_authorization_codes (issued_grant_id)
    WHERE issued_grant_id IS NOT NULL;
CREATE INDEX oauth_authorization_codes_expires_at_idx ON oauth_authorization_codes (expires_at);

CREATE TABLE oauth_access_tokens (
    token_hash TEXT PRIMARY KEY,
    grant_id UUID NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
    expires_at TIMESTAMPTZ NOT NULL,
    revoked_at TIMESTAMPTZ NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX oauth_access_tokens_grant_id_idx ON oauth_access_tokens (grant_id);
CREATE INDEX oauth_access_tokens_expires_at_idx ON oauth_access_tokens (expires_at);

CREATE TABLE oauth_refresh_tokens (
    id UUID PRIMARY KEY,
    token_hash TEXT NOT NULL UNIQUE,
    grant_id UUID NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
    parent_token_id UUID NULL REFERENCES oauth_refresh_tokens(id) ON DELETE SET NULL,
    replaced_by_token_id UUID NULL REFERENCES oauth_refresh_tokens(id) ON DELETE SET NULL,
    used_at TIMESTAMPTZ NULL,
    revoked_at TIMESTAMPTZ NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX oauth_refresh_tokens_grant_id_idx ON oauth_refresh_tokens (grant_id);
CREATE INDEX oauth_refresh_tokens_parent_token_id_idx ON oauth_refresh_tokens (parent_token_id)
    WHERE parent_token_id IS NOT NULL;
CREATE INDEX oauth_refresh_tokens_replaced_by_token_id_idx ON oauth_refresh_tokens (replaced_by_token_id)
    WHERE replaced_by_token_id IS NOT NULL;
CREATE INDEX oauth_refresh_tokens_expires_at_idx ON oauth_refresh_tokens (expires_at);

DO $rls$
DECLARE relation TEXT;
BEGIN
    FOREACH relation IN ARRAY ARRAY[
        'oauth_clients', 'oauth_auth_requests', 'oauth_grants',
        'oauth_authorization_codes', 'oauth_access_tokens', 'oauth_refresh_tokens'
    ] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', relation);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', relation);
        EXECUTE format(
            'CREATE POLICY %I ON %I FOR ALL TO PUBLIC USING (current_setting(''app.tx_mode'', true) = ''system'') WITH CHECK (current_setting(''app.tx_mode'', true) = ''system'')',
            relation || '_system_access', relation
        );
    END LOOP;
END $rls$;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
SET LOCAL lock_timeout = '5s';
LOCK TABLE oauth_clients, oauth_auth_requests, oauth_grants,
    oauth_authorization_codes, oauth_access_tokens, oauth_refresh_tokens
    IN ACCESS EXCLUSIVE MODE;
-- oauth_* rows are visible only in system mode under forced RLS.
SELECT set_config('app.tx_mode', 'system', true);
DO $rollback$
BEGIN
    IF EXISTS (SELECT 1 FROM oauth_clients)
       OR EXISTS (SELECT 1 FROM oauth_grants WHERE revoked_at IS NULL AND expires_at > clock_timestamp()) THEN
        RAISE EXCEPTION 'refusing built-in OAuth rollback while OAuth clients or active grants exist';
    END IF;
END $rollback$;
SELECT set_config('app.tx_mode', 'migration', true);
DROP TABLE oauth_refresh_tokens, oauth_access_tokens, oauth_authorization_codes,
    oauth_grants, oauth_auth_requests, oauth_clients;
-- +goose StatementEnd
