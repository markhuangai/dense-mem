package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
)

const (
	PublicBaseURLCutoverVersion int64 = 20261211010000
	publicBaseURLCutoverFile          = "20261211010000_public_base_url.sql"
)

// PublicBaseURLCutoverError identifies a repairable settings failure without retaining the configured URLs.
type PublicBaseURLCutoverError struct {
	ReasonCode string
	Setting    string
	Repair     string
}

func (e *PublicBaseURLCutoverError) Error() string {
	return fmt.Sprintf("%s: %s: %s", e.ReasonCode, e.Setting, e.Repair)
}

// Match relative to the entire issuer, including any prefix that itself looks like a team resource.
const publicMCPAudienceSQL = `(resource = $1::text || '/mcp' OR (
	starts_with(resource, $1::text || '/mcp/c/') AND
	substr(resource, length($1::text || '/mcp/c/') + 1) COLLATE "C" ~ $2::text
))`

// PublicBaseURLHasLiveAuthorization runs under the settings writer's system transaction.
func PublicBaseURLHasLiveAuthorization(ctx context.Context, tx gorm.ConnPool, destination string) (bool, error) {
	// Competing exchanges and team deletion take these locks in different orders.
	if _, err := tx.ExecContext(ctx, `LOCK TABLE oauth_auth_requests, oauth_authorization_codes, oauth_grants IN SHARE MODE NOWAIT`); err != nil {
		return false, err
	}
	var live bool
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM oauth_auth_requests WHERE expires_at > CURRENT_TIMESTAMP AND `+publicMCPAudienceSQL+`
			UNION ALL
			SELECT 1 FROM oauth_authorization_codes WHERE used_at IS NULL AND expires_at > CURRENT_TIMESTAMP AND `+publicMCPAudienceSQL+`
			UNION ALL
			SELECT 1 FROM oauth_grants WHERE revoked_at IS NULL AND expires_at > CURRENT_TIMESTAMP AND `+publicMCPAudienceSQL+`
		)`, destination, domain.OAuthConnectionAliasPattern).Scan(&live)
	return live, err
}

func publicBaseURLCutoverUp(ctx context.Context, tx *sql.Tx) error {
	// Take the eventual DDL lock first so an old writer waiting on update_time cannot deadlock the cutover.
	if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '5s';
		SET LOCAL app.tx_mode = 'system';
		LOCK TABLE app_config IN ACCESS EXCLUSIVE MODE`); err != nil {
		return fmt.Errorf("lock public base URL settings: %w", err)
	}
	var revision string
	if err := tx.QueryRowContext(ctx, "SELECT value FROM app_config WHERE key = $1 FOR UPDATE", domain.AppConfigUpdateTimeKey).Scan(&revision); err != nil {
		return fmt.Errorf("lock settings revision: %w", err)
	}
	var sso, mcp string
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(max(value) FILTER (WHERE key = $1), ''), COALESCE(max(value) FILTER (WHERE key = $2), '')
		FROM app_config WHERE key IN ($1, $2)`, domain.AppConfigSSOPublicBaseURL, domain.AppConfigMCPPublicBaseURL).Scan(&sso, &mcp); err != nil {
		return fmt.Errorf("read legacy public base URLs: %w", err)
	}
	sso, err := normalizeLegacyPublicBase(domain.AppConfigSSOPublicBaseURL, sso)
	if err != nil {
		return err
	}
	mcp, err = normalizeLegacyPublicBase(domain.AppConfigMCPPublicBaseURL, mcp)
	if err != nil {
		return err
	}
	if sso != "" && mcp != "" && sso != mcp {
		return &PublicBaseURLCutoverError{
			ReasonCode: "public_base_url_conflict",
			Setting:    domain.AppConfigSSOPublicBaseURL,
			Repair:     "Drain traffic and set SSO_PUBLIC_BASE_URL to the existing MCP_PUBLIC_BASE_URL using PATCH /control/api/config/sso on the old release before retrying.",
		}
	}
	base := mcp
	if base == "" {
		base = sso
	}
	if err := retirePublicBaseAuthorizations(ctx, tx, mcp, base); err != nil {
		return fmt.Errorf("retire pre-cutover OAuth authorizations: %w", err)
	}
	var now time.Time
	if err := tx.QueryRowContext(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO app_config (key,value,updated_at) VALUES ($1,$2,$3)`, domain.AppConfigPublicBaseURL, base, now); err != nil {
		return fmt.Errorf("install PUBLIC_BASE_URL: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM app_config WHERE key IN ($1,$2)`, domain.AppConfigSSOPublicBaseURL, domain.AppConfigMCPPublicBaseURL); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE app_config ADD CONSTRAINT app_config_retired_public_base_keys CHECK (key NOT IN ('SSO_PUBLIC_BASE_URL','MCP_PUBLIC_BASE_URL'))`); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE app_config SET value=$1, updated_at=$2 WHERE key=$3`, now.UTC().Format(time.RFC3339Nano), now, domain.AppConfigUpdateTimeKey)
	return err
}

func normalizeLegacyPublicBase(key, value string) (string, error) {
	normalized, err := domain.NormalizePublicBaseURL(value)
	if err == nil {
		return normalized, nil
	}
	repair := "Use the existing valid MCP_PUBLIC_BASE_URL for SSO_PUBLIC_BASE_URL, or choose a valid SSO_PUBLIC_BASE_URL if MCP_PUBLIC_BASE_URL is empty."
	if key == domain.AppConfigMCPPublicBaseURL {
		repair = "Restore the original valid MCP_PUBLIC_BASE_URL if known, or clear it and set a valid SSO_PUBLIC_BASE_URL for fresh authorization."
	}
	return "", &PublicBaseURLCutoverError{
		ReasonCode: "public_base_url_invalid",
		Setting:    key,
		Repair:     fmt.Sprintf("%s. Drain traffic and use PATCH /control/api/config/sso on the old release. %s", err, repair),
	}
}

func retirePublicBaseAuthorizations(ctx context.Context, tx *sql.Tx, oldMCPBase, base string) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE oauth_auth_requests SET expires_at = CURRENT_TIMESTAMP
		WHERE expires_at > CURRENT_TIMESTAMP AND requested_team_id IS NOT NULL`); err != nil {
		return err
	}
	if base == "" {
		return nil
	}
	predicate := `resource = $1::text || '/teams/' || team_id::text || '/mcp'`
	args := []any{oldMCPBase}
	if oldMCPBase == "" {
		// Activating an SSO-only install requires fresh consent, including at a formerly used destination.
		predicate = publicMCPAudienceSQL
		args = []any{base, domain.OAuthConnectionAliasPattern}
		if _, err := tx.ExecContext(ctx, `UPDATE oauth_auth_requests SET expires_at = CURRENT_TIMESTAMP
			WHERE expires_at > CURRENT_TIMESTAMP AND `+predicate, args...); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE oauth_authorization_codes SET expires_at = CURRENT_TIMESTAMP
		WHERE expires_at > CURRENT_TIMESTAMP AND used_at IS NULL AND `+predicate, args...); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
		WITH revoked AS (
			UPDATE oauth_grants SET revoked_at = CURRENT_TIMESTAMP, revoked_reason = 'public_base_url_cutover'
			WHERE revoked_at IS NULL AND expires_at > CURRENT_TIMESTAMP AND `+predicate+`
			RETURNING id, revoked_at
		)`+oauthFamilyTokenRevocationsSQL+`
		SELECT count(*) FROM revoked`, args...)
	return err
}

func publicBaseURLCutoverDown(context.Context, *sql.Tx) error {
	return errors.New("public base URL cutover requires forward recovery or the verified pre-upgrade backup before any new writes")
}
