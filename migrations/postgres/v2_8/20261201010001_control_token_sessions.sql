-- New empty table; creation takes brief catalog locks and does not rewrite existing data.
-- Session records are noncanonical and limited to system transactions under forced RLS.
-- Restore the verified pre-upgrade backup before reopening writes, or recover forward.

-- +goose Up
-- +goose StatementBegin
CREATE TABLE control_token_sessions (
    session_hash text PRIMARY KEY CHECK (length(session_hash) = 64),
    csrf_hash text NOT NULL CHECK (length(csrf_hash) = 64),
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX control_token_sessions_expiry_idx ON control_token_sessions(expires_at);
ALTER TABLE control_token_sessions ENABLE ROW LEVEL SECURITY;
ALTER TABLE control_token_sessions FORCE ROW LEVEL SECURITY;
CREATE POLICY control_token_sessions_system_access ON control_token_sessions
    FOR ALL TO PUBLIC USING (current_setting('app.tx_mode', true) = 'system')
    WITH CHECK (current_setting('app.tx_mode', true) = 'system');
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE control_token_sessions;
-- +goose StatementEnd
