package postgres

import (
	"bytes"
	"context"
	"database/sql"

	"github.com/markhuangai/dense-mem/internal/jsonstrict"
)

// Decode only the retired on-disk shape. The previous issuer resolver read
// every enabled, non-retired provider strictly, even login-only profiles.
// A failed decode could therefore hide existing grants just like enabled=true.
func externalOAuthAffected(ctx context.Context, tx *sql.Tx) (bool, error) {
	const limit = 64 * 1024
	rows, err := tx.QueryContext(ctx, `SELECT CASE WHEN octet_length(protected_resource_config::text) <= $1
        THEN protected_resource_config END FROM sso_providers WHERE enabled AND retired_at IS NULL`, limit)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return false, err
		}
		var profile struct {
			Enabled    bool     `json:"enabled"`
			Audiences  []string `json:"audiences"`
			JWKSSource string   `json:"jwks_source"`
			JWKSURI    string   `json:"jwks_uri"`
			Algorithms []string `json:"algorithms"`
			ScopeClaim string   `json:"scope_claim"`
			TeamClaim  string   `json:"team_claim"`
			Mappings   []struct {
				External string   `json:"external_scope"`
				Internal []string `json:"internal_scopes"`
			} `json:"scope_mappings"`
		}
		if len(raw) == 0 || raw[0] != '{' || jsonstrict.Decode(bytes.NewReader(raw), &profile, limit) != nil || profile.Enabled {
			return true, rows.Close()
		}
	}
	return false, rows.Err()
}

// External authority was installation-wide. A switch at an unchanged base
// would otherwise reactivate old team-key and employee authorizations.
// At this historical step, released sources are still archived and fenced.
func retireExternalOAuth(ctx context.Context, tx *sql.Tx, e *installation) error {
	affected, err := externalOAuthAffected(ctx, tx)
	if err != nil || !affected {
		return err
	}
	if e.logger != nil {
		e.logger.Info("postgres_v3_oauth_reconnect_required", "migration_execution_id", e.execution,
			"migration_version", e.version, "stage", e.stage, "reason_code", "external_authority_retired",
			"next_action", "after successful upgrade reconnect MCP clients with fresh Dense-Mem consent or a team key")
	}
	_, err = tx.ExecContext(ctx, `
        UPDATE oauth_auth_requests SET expires_at = CURRENT_TIMESTAMP WHERE expires_at > CURRENT_TIMESTAMP;
        UPDATE oauth_authorization_codes c SET expires_at = CURRENT_TIMESTAMP
        WHERE used_at IS NULL AND expires_at > CURRENT_TIMESTAMP AND NOT EXISTS
            (SELECT FROM team_transfer_fences f WHERE f.team_id=c.team_id AND f.direction='source' AND f.state='released');
        WITH revoked AS (
            UPDATE oauth_grants g SET revoked_at = CURRENT_TIMESTAMP, revoked_reason = 'external_authority_retired'
            WHERE revoked_at IS NULL AND expires_at > CURRENT_TIMESTAMP AND NOT EXISTS
                (SELECT FROM team_transfer_fences f WHERE f.team_id=g.team_id AND f.direction='source' AND f.state='released')
            RETURNING id, revoked_at
        )`+oauthFamilyTokenRevocationsSQL+` SELECT count(*) FROM revoked`)
	return err
}
