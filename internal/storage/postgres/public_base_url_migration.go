package postgres

import (
	"context"

	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
)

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
