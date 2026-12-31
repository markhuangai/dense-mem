package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"gorm.io/gorm"

	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
	auditcontract "github.com/markhuangai/dense-mem/internal/audit/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

type sSORepository struct {
	db               *gorm.DB
	rls              storagepostgres.RLSHelper
	oauthRevocations storagepostgres.OAuthGrantRevocationObserver
}

// WithOAuthGrantRevocationObserver reports built-in OAuth grants revoked by
// provider disablement or retirement after the transaction commits.
func (r *sSORepository) WithOAuthGrantRevocationObserver(observer storagepostgres.OAuthGrantRevocationObserver) *sSORepository {
	r.oauthRevocations = observer
	return r
}

func NewSSORepository(db *gorm.DB, rls storagepostgres.RLSHelper) *sSORepository {
	return &sSORepository{db: db, rls: rls}
}

func (r *sSORepository) ListProviders(ctx context.Context) ([]*domain.SSOProvider, error) {
	return r.listProviders(ctx, false)
}

func (r *sSORepository) ListEnabledProviders(ctx context.Context) ([]*domain.SSOProvider, error) {
	return r.listProviders(ctx, true)
}

func (r *sSORepository) listProviders(ctx context.Context, enabledOnly bool) ([]*domain.SSOProvider, error) {
	providers := make([]*domain.SSOProvider, 0)
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		query := `
			SELECT id, name, kind, issuer_url, tenant_id, identity_claim, client_id, client_secret_env, scopes, group_claims, groups_endpoint, groups_scopes, enabled, retired_at, created_at, updated_at, entitlement_lookup, authority_revision
			FROM sso_providers`
		if enabledOnly {
			query += ` WHERE enabled = true AND retired_at IS NULL`
		}
		query += ` ORDER BY name ASC, id ASC`
		rows, err := tx.Raw(query).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			provider, err := scanSSOProvider(rows)
			if err != nil {
				return err
			}
			providers = append(providers, provider)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list sso providers: %w", err)
	}
	return providers, nil
}

func (r *sSORepository) GetProvider(ctx context.Context, id uuid.UUID) (*domain.SSOProvider, error) {
	var provider *domain.SSOProvider
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		rows, err := tx.Raw(`
			SELECT id, name, kind, issuer_url, tenant_id, identity_claim, client_id, client_secret_env, scopes, group_claims, groups_endpoint, groups_scopes, enabled, retired_at, created_at, updated_at, entitlement_lookup, authority_revision
			FROM sso_providers
			WHERE id = $1
		`, id).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		if !rows.Next() {
			return rows.Err()
		}
		scanned, err := scanSSOProvider(rows)
		if err != nil {
			return err
		}
		provider = scanned
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get sso provider: %w", err)
	}
	return provider, nil
}

func (r *sSORepository) CreateProvider(ctx context.Context, provider *domain.SSOProvider) error {
	if err := domain.ValidateSSOEntitlementLookup(*provider); err != nil {
		return err
	}
	if provider.ID == uuid.Nil {
		provider.ID = uuid.New()
	}
	now := time.Now().UTC()
	provider.CreatedAt = now
	provider.UpdatedAt = now
	if len(provider.Scopes) == 0 {
		provider.Scopes = []string{"openid", "profile", "email"}
	}
	if len(provider.GroupClaims) == 0 {
		provider.GroupClaims = []string{"groups"}
	}
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := tx.Exec(`
			INSERT INTO sso_providers (id, name, kind, issuer_url, tenant_id, identity_claim, client_id, client_secret_env, scopes, group_claims, groups_endpoint, groups_scopes, enabled, retired_at, created_at, updated_at, entitlement_lookup)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, NULL, $14, $14, $15::jsonb)
		`, provider.ID, provider.Name, string(provider.Kind), provider.IssuerURL, provider.TenantID, provider.IdentityClaim, provider.ClientID, provider.ClientSecretEnv, pq.Array(provider.Scopes), pq.Array(provider.GroupClaims), provider.GroupsEndpoint, pq.Array(provider.GroupsScopes), provider.Enabled, now, mustSSOLookupJSON(provider.EntitlementLookup)).Error; err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to create sso provider: %w", ssoProviderWriteError(err))
	}
	provider.AuthorityRevision = 1
	return nil
}

func (r *sSORepository) UpdateProvider(ctx context.Context, provider *domain.SSOProvider) error {
	return r.UpdateProviderSettings(ctx, provider, provider.EntitlementLookup == nil)
}

func (r *sSORepository) UpdateProviderSettings(ctx context.Context, provider *domain.SSOProvider, preserveLookup bool) error {
	now := time.Now().UTC()
	provider.UpdatedAt = now
	var revokedGrants []domain.OAuthGrantRevocation
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		var before struct {
			Lookup        []byte
			Issuer        string
			IdentityClaim string
			Revision      int64
		}
		if err := tx.Raw(`SELECT entitlement_lookup,issuer_url,identity_claim,authority_revision FROM sso_providers WHERE id=$1 FOR NO KEY UPDATE`, provider.ID).Row().Scan(&before.Lookup, &before.Issuer, &before.IdentityClaim, &before.Revision); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return gorm.ErrRecordNotFound
			}
			return err
		}
		var cacheCount int64
		if err := tx.Raw(`SELECT count(*) FROM sso_entitlement_cache WHERE provider_id=$1`, provider.ID).Row().Scan(&cacheCount); err != nil {
			return err
		}
		var previous *domain.SSOEntitlementLookup
		if len(before.Lookup) > 0 {
			if err := json.Unmarshal(before.Lookup, &previous); err != nil {
				return err
			}
		}
		if preserveLookup {
			provider.EntitlementLookup = previous
		}
		if err := domain.ValidateSSOEntitlementLookup(*provider); err != nil {
			return err
		}
		if provider.EntitlementLookup != nil && provider.EntitlementLookup.Mode == "" {
			provider.EntitlementLookup = nil
		}
		trustChanged := previous.Authority() != provider.EntitlementLookup.Authority()
		res := tx.Exec(`
			UPDATE sso_providers
			SET name = $1,
			    kind = $2,
			    issuer_url = $3,
			    tenant_id = $4,
			    identity_claim = $5,
			    client_id = $6,
			    client_secret_env = $7,
			    scopes = $8,
			    group_claims = $9,
			    groups_endpoint = $10,
			    groups_scopes = $11,
			    enabled = $12,
			    retired_at = CASE WHEN $12 THEN NULL ELSE retired_at END,
			    updated_at = $13,
                entitlement_lookup = $15::jsonb
			WHERE id = $14
		`, provider.Name, string(provider.Kind), provider.IssuerURL, provider.TenantID, provider.IdentityClaim, provider.ClientID, provider.ClientSecretEnv, pq.Array(provider.Scopes), pq.Array(provider.GroupClaims), provider.GroupsEndpoint, pq.Array(provider.GroupsScopes), provider.Enabled, now, provider.ID, mustSSOLookupJSON(provider.EntitlementLookup))
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		if err := tx.Raw(`SELECT authority_revision FROM sso_providers WHERE id=$1`, provider.ID).Row().Scan(&provider.AuthorityRevision); err != nil {
			return err
		}
		if provider.AuthorityRevision != before.Revision {
			provider.InvalidatedEntitlements = cacheCount
		}
		if trustChanged {
			if err := tx.Exec(`DELETE FROM sso_sessions WHERE provider_id=$1`, provider.ID).Error; err != nil {
				return err
			}
			if err := tx.Exec(`DELETE FROM sso_oauth_states WHERE provider_id=$1`, provider.ID).Error; err != nil {
				return err
			}
			if err := tx.Exec(`DELETE FROM oauth_authorization_codes WHERE sso_provider_id=$1 AND used_at IS NULL`, provider.ID).Error; err != nil {
				return err
			}
			newlyRevoked, revokeErr := storagepostgres.RevokeOAuthGrantFamiliesTx(tx, storagepostgres.OAuthGrantSelector{SSOProviderID: &provider.ID}, domain.OAuthRevokedUnderlyingAuth, now)
			if revokeErr != nil {
				return revokeErr
			}
			revokedGrants = append(revokedGrants, newlyRevoked...)
		}
		if !provider.Enabled {
			if err := disableDirectoryProvisioningForProviderTx(tx, provider.ID, now); err != nil {
				return err
			}
			newlyRevoked, revokeErr := storagepostgres.RevokeOAuthGrantFamiliesTx(tx, storagepostgres.OAuthGrantSelector{SSOProviderID: &provider.ID}, domain.OAuthRevokedSSOProvider, now)
			if revokeErr != nil {
				return revokeErr
			}
			revokedGrants = append(revokedGrants, newlyRevoked...)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to update sso provider: %w", ssoProviderWriteError(err))
	}
	storagepostgres.NotifyOAuthGrantsRevoked(ctx, r.oauthRevocations, revokedGrants)
	return nil
}

func (r *sSORepository) DeleteProvider(ctx context.Context, id uuid.UUID) error {
	now := time.Now().UTC()
	var revokedGrants []domain.OAuthGrantRevocation
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		res := tx.Exec(`
			UPDATE sso_providers
			SET enabled = false, retired_at = COALESCE(retired_at, $1), updated_at = $1
			WHERE id = $2
		`, now, id)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		if err := disableDirectoryProvisioningForProviderTx(tx, id, now); err != nil {
			return err
		}
		var err error
		revokedGrants, err = storagepostgres.RevokeOAuthGrantFamiliesTx(tx, storagepostgres.OAuthGrantSelector{SSOProviderID: &id}, domain.OAuthRevokedSSOProvider, now)
		return err
	})
	if err != nil {
		return fmt.Errorf("failed to delete sso provider: %w", err)
	}
	storagepostgres.NotifyOAuthGrantsRevoked(ctx, r.oauthRevocations, revokedGrants)
	return nil
}

func disableDirectoryProvisioningForProviderTx(tx *gorm.DB, providerID uuid.UUID, now time.Time) error {
	if err := tx.Exec(`
		UPDATE sso_directory_connectors
		SET status = 'disabled',
		    reconcile_version = reconcile_version + 1,
		    updated_at = $1
		WHERE provider_id = $2
	`, now, providerID).Error; err != nil {
		return err
	}
	if err := tx.Exec(`
		DELETE FROM sso_directory_oauth_tokens
		WHERE connector_id IN (
			SELECT id
			FROM sso_directory_connectors
			WHERE provider_id = $1
		)
	`, providerID).Error; err != nil {
		return err
	}
	if err := tx.Exec(`
		UPDATE sso_group_mappings
		SET enabled = false,
		    retired_at = COALESCE(retired_at, $1),
		    updated_at = $1
		WHERE provider_id = $2
		  AND origin = 'directory'
	`, now, providerID).Error; err != nil {
		return err
	}
	if err := tx.Exec(`
			UPDATE team_memberships membership
			SET status = 'suspended',
			    sso_entitlement_status = 'denied',
			    sso_last_entitlement_checked_at = $1,
			    updated_at = $1
			WHERE membership.sso_provider_id = $2
			  AND membership.status = 'active'
				AND NOT membership.transfer_access_denied
			  AND EXISTS (
				SELECT 1
				FROM sso_group_mappings m
				WHERE m.provider_id = membership.sso_provider_id
				  AND m.team_id = membership.team_id
				  AND m.group_id = membership.sso_group_id
				  AND m.origin = 'directory'
			  )
	`, now, providerID).Error; err != nil {
		return err
	}
	return nil
}

func lockDirectoryConnectorForProviderTx(tx *gorm.DB, providerID uuid.UUID) error {
	// Deletion takes the provider before the team. A manual mapping may
	// have no connector row to serialize its update with deletion.
	if err := tx.Exec("SELECT id FROM sso_providers WHERE id=? FOR SHARE", providerID).Error; err != nil {
		return err
	}
	// The selected rows are intentionally discarded; the FOR UPDATE locks serialize mapping changes with reconciliation.
	rows, err := tx.Raw(`
		SELECT id
		FROM sso_directory_connectors
		WHERE provider_id = $1
		FOR UPDATE
	`, providerID).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return err
		}
	}
	return rows.Err()
}

func bumpDirectoryConnectorReconcileVersionForProviderTx(tx *gorm.DB, providerID uuid.UUID, now time.Time) error {
	return tx.Exec(`
		UPDATE sso_directory_connectors
		SET reconcile_version = reconcile_version + 1,pending_membership_check=(status='active'),
		    updated_at = $1
		WHERE provider_id = $2
	`, now, providerID).Error
}

func (r *sSORepository) ListMappings(ctx context.Context, providerID uuid.UUID) ([]*domain.SSOGroupMapping, error) {
	mappings := make([]*domain.SSOGroupMapping, 0)
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		rows, err := tx.Raw(`
			SELECT m.id, m.provider_id, m.team_id, COALESCE(t.name, ''), m.group_id, m.group_name, m.scopes, m.role, m.enabled, m.origin, m.retired_at, m.created_at, m.updated_at
			FROM sso_group_mappings m
			LEFT JOIN teams t ON t.id = m.team_id
			WHERE m.provider_id = $1
				AND m.retired_at IS NULL
			ORDER BY t.name ASC, m.group_name ASC, m.group_id ASC
		`, providerID).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			mapping, err := scanSSOGroupMapping(rows)
			if err != nil {
				return err
			}
			mappings = append(mappings, mapping)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list sso group mappings: %w", err)
	}
	return mappings, nil
}

func auditMappingTx(ctx context.Context, tx *gorm.DB, team string, id uuid.UUID, origin, before, after string, now time.Time) error {
	actor := accesscontract.MappingActorFromContext(ctx)
	role, op := "control", "UPDATE"
	if origin == "directory" {
		role = "system"
		actor = accesscontract.MappingActor{Method: "directory"}
	}
	if before == "absent" {
		op = "CREATE"
	} else if after == "deleted" {
		op = "DELETE"
	}
	metadata, err := json.Marshal(map[string]string{"origin": origin, "from": before, "to": after, "method": actor.Method, "identity": actor.Identity})
	if err != nil {
		return err
	}
	return storagepostgres.InsertAuditEntryTx(ctx, tx, auditcontract.Entry{ID: uuid.NewString(), ProfileID: &team, Timestamp: now, Operation: op, EntityType: "sso_group_mapping", EntityID: id.String(), ActorRole: role, CorrelationID: actor.CorrelationID, Metadata: metadata})
}

func mappingState(enabled bool) string {
	if enabled {
		return "enabled"
	}
	return "paused"
}

func (r *sSORepository) CreateMapping(ctx context.Context, mapping *domain.SSOGroupMapping) error {
	if mapping.ID == uuid.Nil {
		mapping.ID = uuid.New()
	}
	now := time.Now().UTC()
	mapping.CreatedAt = now
	mapping.UpdatedAt = now
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := lockDirectoryConnectorForProviderTx(tx, mapping.ProviderID); err != nil {
			return err
		}
		if err := setActiveSSOTeamMutationScope(ctx, tx, mapping.TeamID.String()); err != nil {
			return err
		}
		rows, err := tx.Raw(`
			INSERT INTO sso_group_mappings (id, provider_id, team_id, group_id, group_name, scopes, role, enabled, origin, retired_at, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'manual', NULL, $9, $9)
			ON CONFLICT (provider_id, team_id, group_id) DO UPDATE
			SET group_name = EXCLUDED.group_name,
			    scopes = CASE WHEN sso_group_mappings.role=EXCLUDED.role
			        AND array_remove(sso_group_mappings.scopes,'feedback:read')=EXCLUDED.scopes
			        THEN sso_group_mappings.scopes ELSE EXCLUDED.scopes END,
			    role = EXCLUDED.role,
			    enabled = EXCLUDED.enabled,
			    retired_at = NULL, explicitly_deleted=false,
			    updated_at = EXCLUDED.updated_at
			WHERE sso_group_mappings.origin = 'manual'
             AND (EXCLUDED.enabled OR sso_group_mappings.retired_at IS NULL)
			RETURNING id, created_at, updated_at, retired_at,
             CASE WHEN OLD.id IS NULL THEN 'absent' WHEN OLD.explicitly_deleted THEN 'deleted'
              WHEN OLD.retired_at IS NOT NULL THEN 'retired' WHEN OLD.enabled THEN 'enabled' ELSE 'paused' END
		`, mapping.ID, mapping.ProviderID, mapping.TeamID, mapping.GroupID, mapping.GroupName, pq.Array(mapping.Scopes), mapping.Role, mapping.Enabled, now).Rows()
		if err != nil {
			return err
		}
		if rows.Next() {
			var before string
			if err := rows.Scan(&mapping.ID, &mapping.CreatedAt, &mapping.UpdatedAt, &mapping.RetiredAt, &before); err != nil {
				_ = rows.Close()
				return err
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return err
			}
			if err := rows.Close(); err != nil {
				return err
			}
			mapping.Origin = "manual"
			if err := auditMappingTx(ctx, tx, mapping.TeamID.String(), mapping.ID, "manual", before, mappingState(mapping.Enabled), now); err != nil {
				return err
			}
			return bumpDirectoryConnectorReconcileVersionForProviderTx(tx, mapping.ProviderID, now)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		var origin string
		if err := tx.Raw(`
			SELECT origin
			FROM sso_group_mappings
			WHERE provider_id = $1 AND team_id = $2 AND group_id = $3
		`, mapping.ProviderID, mapping.TeamID, mapping.GroupID).Row().Scan(&origin); err != nil {
			return err
		}
		if origin != "manual" {
			return ErrDirectoryManagedMapping
		}
		return gorm.ErrRecordNotFound
	})
	if err != nil {
		return fmt.Errorf("failed to create sso group mapping: %w", err)
	}
	return nil
}

func (r *sSORepository) UpdateMapping(ctx context.Context, mapping *domain.SSOGroupMapping) error {
	now := time.Now().UTC()
	mapping.UpdatedAt = now
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := lockDirectoryConnectorForProviderTx(tx, mapping.ProviderID); err != nil {
			return err
		}
		var currentTeamID, priorGroup string
		var enabled bool
		var origin string
		err := tx.Raw(`
			SELECT team_id::text, origin,group_id,enabled
			FROM sso_group_mappings
			WHERE id = $1
			  AND provider_id = $2
			FOR UPDATE
		`, mapping.ID, mapping.ProviderID).Row().Scan(&currentTeamID, &origin, &priorGroup, &enabled)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return gorm.ErrRecordNotFound
			}
			return err
		}
		if origin != "manual" {
			return ErrDirectoryManagedMapping
		}
		if err := setActiveSSOTeamMutationScope(ctx, tx, currentTeamID); err != nil {
			return err
		}
		if err := setActiveSSOTeamMutationScope(ctx, tx, mapping.TeamID.String()); err != nil {
			return err
		}
		res := tx.Exec(`
			UPDATE sso_group_mappings
			SET team_id = $1,
			    group_id = $2,
			    group_name = $3,
			    scopes = CASE WHEN team_id=$1 AND group_id=$2 AND role=$5
			        AND array_remove(scopes,'feedback:read')=$4::text[] THEN scopes ELSE $4::text[] END,
			    role = $5,
			    enabled = $6,
			    retired_at = NULL, explicitly_deleted=false,
			    updated_at = $7
			WHERE id = $8 AND provider_id = $9 AND retired_at IS NULL
		`, mapping.TeamID, mapping.GroupID, mapping.GroupName, pq.Array(mapping.Scopes), mapping.Role, mapping.Enabled, now, mapping.ID, mapping.ProviderID)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		if err := auditMappingTx(ctx, tx, mapping.TeamID.String(), mapping.ID, origin, mappingState(enabled), mappingState(mapping.Enabled), now); err != nil {
			return err
		}
		// A move changes which team grants access. Even a later refresh
		// listing that same group must not turn the move into a departure.
		if currentTeamID != mapping.TeamID.String() || priorGroup != mapping.GroupID {
			if err := tx.Exec(`WITH grants AS (
   SELECT m.id,m.sso_group_id,CASE WHEN dc.id IS NOT NULL THEN ARRAY(
      SELECT coalesce(nullif(g.external_id,''),g.id::text) FROM sso_directory_users u
      JOIN sso_directory_group_memberships e ON e.user_id=u.id AND e.connector_id=u.connector_id
      JOIN sso_directory_groups g ON g.id=e.group_id AND g.connector_id=e.connector_id
      WHERE u.connector_id=dc.id AND u.identity_id=m.actor_identity_id AND g.removed_at IS NULL)
     ELSE c.groups END AS ids
   FROM team_memberships m JOIN sso_identities i ON i.id=m.actor_identity_id AND i.provider_id=m.sso_provider_id
   LEFT JOIN sso_directory_connectors dc ON dc.provider_id=i.provider_id AND dc.status='active'
   LEFT JOIN sso_entitlement_cache c ON c.provider_id=i.provider_id AND c.subject=i.subject
     AND c.status IN ('active','denied') AND c.complete_groups AND c.expires_at>clock_timestamp()
     AND c.authority_revision=(SELECT authority_revision FROM sso_providers WHERE id=i.provider_id)
     AND (c.checked_at>=m.created_at OR c.checked_at=m.sso_last_entitlement_checked_at)
   WHERE m.team_id=$2 AND m.sso_provider_id=$3 AND m.ended_at IS NULL
     AND NOT m.transfer_access_denied AND m.departure_evidence IS NULL)
 UPDATE team_memberships m SET departure_evidence='mapping_moved:' || $1::text
 FROM grants WHERE m.id=grants.id AND (
   -- An opaque group ID may itself contain commas. A possible match
   -- without exact evidence can only protect a move, never prove loss.
   (grants.ids IS NULL AND strpos(',' || grants.sso_group_id || ',', ',' || $1 || ',')>0)
   OR ($1=ANY(grants.ids) AND NOT EXISTS(
   SELECT FROM sso_group_mappings g WHERE g.team_id=$2 AND g.provider_id=$3
     AND g.group_id=ANY(grants.ids) AND NOT g.explicitly_deleted)))`, priorGroup, currentTeamID, mapping.ProviderID).Error; err != nil {
				return err
			}
		}
		return bumpDirectoryConnectorReconcileVersionForProviderTx(tx, mapping.ProviderID, now)
	})
	if err != nil {
		return fmt.Errorf("failed to update sso group mapping: %w", err)
	}
	return nil
}

func (r *sSORepository) DeleteMapping(ctx context.Context, providerID, id uuid.UUID) error {
	now := time.Now().UTC()
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := lockDirectoryConnectorForProviderTx(tx, providerID); err != nil {
			return err
		}
		var teamID string
		var updated time.Time
		var enabled bool
		var origin string
		if err := tx.Raw(`
			SELECT team_id::text, origin,updated_at,enabled
			FROM sso_group_mappings
			WHERE id = $1 AND provider_id = $2
			FOR UPDATE
		`, id, providerID).Row().Scan(&teamID, &origin, &updated, &enabled); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return gorm.ErrRecordNotFound
			}
			return err
		}
		if expected, ok := accesscontract.MappingRevisionFromContext(ctx); ok && (expected.TeamID.String() != teamID || !expected.UpdatedAt.Equal(updated)) {
			return accesscontract.ErrStaleMapping
		}
		if origin != "manual" {
			return ErrDirectoryManagedMapping
		}
		if err := setActiveSSOTeamMutationScope(ctx, tx, teamID); err != nil {
			return err
		}
		res := tx.Exec(`
			UPDATE sso_group_mappings
			SET enabled = false, explicitly_deleted=true, retired_at = COALESCE(retired_at, $1), updated_at = $1
			WHERE id = $2 AND provider_id = $3 AND retired_at IS NULL
		`, now, id, providerID)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		if err := auditMappingTx(ctx, tx, teamID, id, origin, mappingState(enabled), "deleted", now); err != nil {
			return err
		}
		if err := reconcileRemovedGrantTx(ctx, tx, providerID, uuid.MustParse(teamID), id); err != nil {
			return err
		}
		return bumpDirectoryConnectorReconcileVersionForProviderTx(tx, providerID, now)
	})
	if err != nil {
		return fmt.Errorf("failed to delete sso group mapping: %w", err)
	}
	return nil
}

func (r *sSORepository) ListMappingsForGroups(ctx context.Context, providerID uuid.UUID, groups []string) ([]*domain.SSOGroupMapping, error) {
	if len(groups) == 0 {
		return []*domain.SSOGroupMapping{}, nil
	}
	mappings := make([]*domain.SSOGroupMapping, 0)
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		rows, err := tx.Raw(`
			SELECT m.id, m.provider_id, m.team_id, COALESCE(t.name, ''), m.group_id, m.group_name, m.scopes, m.role, m.enabled, m.origin, m.retired_at, m.created_at, m.updated_at
			FROM sso_group_mappings m
			JOIN teams t ON t.id = m.team_id
			WHERE m.provider_id = $1
				AND m.enabled = true
				AND m.retired_at IS NULL
				AND t.status = 'active'
				AND t.deleted_at IS NULL
				AND m.group_id = ANY($2)
			ORDER BY t.name ASC, m.group_name ASC, m.group_id ASC
		`, providerID, pq.Array(groups)).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			mapping, err := scanSSOGroupMapping(rows)
			if err != nil {
				return err
			}
			mappings = append(mappings, mapping)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list matching sso group mappings: %w", err)
	}
	return mappings, nil
}

func (r *sSORepository) UpsertTeamMembershipForMapping(ctx context.Context, identity domain.SSOIdentity, mapping domain.SSOGroupMapping, name string) (*domain.Membership, error) {
	now := time.Now().UTC()
	var result *domain.Membership
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := guardSSOCheckTx(ctx, tx); err != nil {
			return err
		}

		if err := setActiveSSOTeamMutationScope(ctx, tx, mapping.TeamID.String()); err != nil {
			return err
		}
		verifiedAt := now
		if check, ok := accesscontract.SSOEntitlementCheckFromContext(ctx); ok && !check.Directory {
			verifiedAt = check.StartedAt
		}
		membershipID, ownerID, createdAt, err := upsertCanonicalSSOMembershipTx(tx, canonicalSSOMembershipInput{
			IdentityID: identity.ID, ProviderID: identity.ProviderID, TeamID: mapping.TeamID,
			Scopes: mapping.Scopes, Role: mapping.Role, GroupID: mapping.GroupID, MembershipName: name,
			LastEntitlementCheckedAt: &verifiedAt, LastLoginAt: identity.LastLoginAt, Now: now,
		})
		if err != nil {
			return err
		}
		providerID := identity.ProviderID
		result = &domain.Membership{
			ID: membershipID, ActorIdentityID: identity.ID, TeamID: mapping.TeamID, OwnerID: ownerID,
			Name: name, Grants: append([]string(nil), mapping.Scopes...), Role: mapping.Role,
			Status: "active", CreatedAt: createdAt, SSOProviderID: &providerID,
			SSOSubject: identity.Subject, SSOEmail: identity.Email, SSOGroupID: mapping.GroupID,
			SSOEntitlementStatus: "active", SSOLastEntitlementCheckedAt: &now,
			SSOLastLoginAt: identity.LastLoginAt,
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to upsert sso team membership: %w", err)
	}
	return result, nil
}

type canonicalSSOMembershipInput struct {
	IdentityID               uuid.UUID
	ProviderID               uuid.UUID
	TeamID                   uuid.UUID
	Scopes                   []string
	Role                     string
	GroupID                  string
	MembershipName           string
	LastEntitlementCheckedAt *time.Time
	LastLoginAt              *time.Time
	Now                      time.Time
}

func upsertCanonicalSSOMembershipTx(tx *gorm.DB, input canonicalSSOMembershipInput) (uuid.UUID, uuid.UUID, time.Time, error) {
	var membershipID uuid.UUID
	var createdAt time.Time
	var denied bool
	if err := tx.Raw("SELECT COALESCE((SELECT transfer_access_denied FROM team_memberships WHERE actor_identity_id=? AND team_id=? AND ended_at IS NULL FOR UPDATE),false)", input.IdentityID, input.TeamID).Row().Scan(&denied); err != nil {
		return uuid.Nil, uuid.Nil, time.Time{}, err
	}
	if denied {
		return uuid.Nil, uuid.Nil, time.Time{}, accesscontract.ErrImportedMembershipDenied
	}
	var ended *time.Time
	if err := tx.Raw("SELECT max(ended_at) FROM team_memberships WHERE actor_identity_id=? AND team_id=?", input.IdentityID, input.TeamID).Row().Scan(&ended); err != nil {
		return uuid.Nil, uuid.Nil, time.Time{}, err
	}
	if ended != nil && (input.LastEntitlementCheckedAt == nil || !input.LastEntitlementCheckedAt.After(*ended)) {
		return uuid.Nil, uuid.Nil, time.Time{}, accesscontract.ErrMembershipEndedAfterCheck
	}
	if err := tx.Raw(`
		INSERT INTO team_memberships (
			actor_identity_id, team_id, status, team_admin, maximum_grants,
			sso_provider_id, sso_group_id, sso_entitlement_status,
			sso_profile_name, sso_last_entitlement_checked_at, sso_last_login_at, created_at, updated_at
		) VALUES ($1, $2, 'active', $3, $4, $5, $6, 'active', $7, $8, $9, $10, $10)
		ON CONFLICT (actor_identity_id, team_id) WHERE ended_at IS NULL DO UPDATE SET
			status = 'active',
			team_admin = EXCLUDED.team_admin,
			maximum_grants = EXCLUDED.maximum_grants,
			sso_provider_id = EXCLUDED.sso_provider_id,
			sso_group_id = EXCLUDED.sso_group_id,
			sso_entitlement_status = 'active',departure_evidence=NULL,
			sso_profile_name = CASE WHEN EXCLUDED.sso_profile_name <> '' THEN EXCLUDED.sso_profile_name ELSE team_memberships.sso_profile_name END,
			sso_last_entitlement_checked_at = EXCLUDED.sso_last_entitlement_checked_at,
			sso_last_login_at = COALESCE(EXCLUDED.sso_last_login_at, team_memberships.sso_last_login_at),
			updated_at = EXCLUDED.updated_at
		WHERE team_memberships.status <> 'revoked' AND NOT team_memberships.transfer_access_denied
		RETURNING id, created_at
	`, input.IdentityID, input.TeamID, input.Role == "manager", pq.Array(input.Scopes),
		input.ProviderID, input.GroupID, input.MembershipName, input.LastEntitlementCheckedAt, input.LastLoginAt, input.Now).Row().Scan(&membershipID, &createdAt); err != nil {
		return uuid.Nil, uuid.Nil, time.Time{}, err
	}
	if err := replaceLegacyMembershipGrants(tx, membershipID, input.Scopes); err != nil {
		return uuid.Nil, uuid.Nil, time.Time{}, err
	}
	aliasID := uuid.Nil
	if err := tx.Raw(`
		SELECT legacy_owner_id
		FROM ownership_aliases
		WHERE team_id = $1 AND canonical_identity_id = $2 AND credential_id IS NULL AND membership_id=$3
		ORDER BY created_at, legacy_owner_id
		LIMIT 1
	`, input.TeamID, input.IdentityID, membershipID).Row().Scan(&aliasID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, uuid.Nil, time.Time{}, err
	}
	if aliasID == uuid.Nil {
		aliasID = membershipID
		if err := tx.Exec(`
			INSERT INTO ownership_aliases (
				team_id, legacy_owner_id, canonical_identity_id, credential_id, reason
			) VALUES ($1, $2, $3, NULL, 'membership')
		`, input.TeamID, aliasID, input.IdentityID).Error; err != nil {
			return uuid.Nil, uuid.Nil, time.Time{}, err
		}
	}
	return membershipID, aliasID, createdAt, nil
}

func setActiveSSOTeamMutationScope(ctx context.Context, tx *gorm.DB, teamID string) error {
	// Row locks on teams apply mutation RLS, so system SSO transactions also need the target team scope.
	if err := tx.WithContext(ctx).Exec("SELECT set_config('app.current_team_id', ?, true)", teamID).Error; err != nil {
		return fmt.Errorf("failed to set sso team mutation context: %w", err)
	}
	return ensureActiveTeamForMutation(ctx, tx, teamID)
}

func (r *sSORepository) ListTeamMembershipsForIdentity(ctx context.Context, identityID uuid.UUID) ([]*domain.SSOTeamMembership, error) {
	memberships := make([]*domain.SSOTeamMembership, 0)
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		rows, err := tx.Raw(`
			SELECT
				t.id, t.name, t.description, t.created_at, t.updated_at,
					membership.id,
					COALESCE((SELECT id FROM memory_spaces WHERE team_id = membership.team_id AND kind = 'private' AND owner_membership_id = membership.id AND lifecycle_state = 'active' LIMIT 1), '00000000-0000-0000-0000-000000000000'::uuid),
					COALESCE((SELECT generation FROM memory_spaces WHERE team_id = membership.team_id AND kind = 'private' AND owner_membership_id = membership.id AND lifecycle_state = 'active' LIMIT 1), 0),
					COALESCE((SELECT id FROM memory_spaces WHERE team_id = membership.team_id AND kind = 'team_shared' LIMIT 1), '00000000-0000-0000-0000-000000000000'::uuid),
					COALESCE((SELECT generation FROM memory_spaces WHERE team_id = membership.team_id AND kind = 'team_shared' LIMIT 1), 0),
					membership.actor_identity_id, membership.team_id,
				alias.legacy_owner_id, COALESCE(NULLIF(membership.sso_profile_name, ''), actor.display_name, ''),
				membership.maximum_grants, CASE WHEN membership.team_admin THEN 'manager' ELSE 'member' END,
				membership.status, membership.created_at, membership.sso_provider_id,
				actor.subject, COALESCE(identity.email, ''), membership.sso_group_id,
				membership.sso_entitlement_status, membership.sso_last_entitlement_checked_at, membership.sso_last_login_at
			FROM team_memberships membership
			JOIN actor_identities actor ON actor.id = membership.actor_identity_id
			JOIN LATERAL (
				SELECT legacy_owner_id
				FROM ownership_aliases
				WHERE team_id = membership.team_id
				  AND canonical_identity_id = membership.actor_identity_id AND membership_id=membership.id
				  AND credential_id IS NULL
				ORDER BY created_at, legacy_owner_id
				LIMIT 1
			) alias ON true
			JOIN sso_identities identity ON identity.id = membership.actor_identity_id
			JOIN teams t ON t.id = membership.team_id
			WHERE membership.actor_identity_id = $1
				AND membership.status = 'active'
				AND NOT membership.transfer_access_denied
				AND membership.sso_entitlement_status = 'active'
				AND actor.active = true
				AND t.status = 'active'
				AND t.deleted_at IS NULL
			ORDER BY t.name ASC, alias.legacy_owner_id ASC
		`, identityID).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			item, err := scanSSOTeamMembership(rows)
			if err != nil {
				return err
			}
			memberships = append(memberships, item)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list sso team memberships: %w", err)
	}
	return memberships, nil
}

func (r *sSORepository) GetTeamMembershipByOwnerID(ctx context.Context, id uuid.UUID) (*domain.SSOTeamMembership, error) {
	var result *domain.SSOTeamMembership
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		rows, err := tx.Raw(`
			SELECT
				t.id, t.name, t.description, t.created_at, t.updated_at,
					membership.id,
					COALESCE((SELECT id FROM memory_spaces WHERE team_id = membership.team_id AND kind = 'private' AND owner_membership_id = membership.id AND lifecycle_state = 'active' LIMIT 1), '00000000-0000-0000-0000-000000000000'::uuid),
					COALESCE((SELECT generation FROM memory_spaces WHERE team_id = membership.team_id AND kind = 'private' AND owner_membership_id = membership.id AND lifecycle_state = 'active' LIMIT 1), 0),
					COALESCE((SELECT id FROM memory_spaces WHERE team_id = membership.team_id AND kind = 'team_shared' LIMIT 1), '00000000-0000-0000-0000-000000000000'::uuid),
					COALESCE((SELECT generation FROM memory_spaces WHERE team_id = membership.team_id AND kind = 'team_shared' LIMIT 1), 0),
					membership.actor_identity_id, membership.team_id,
				alias.legacy_owner_id, COALESCE(NULLIF(membership.sso_profile_name, ''), actor.display_name, ''),
				membership.maximum_grants, CASE WHEN membership.team_admin THEN 'manager' ELSE 'member' END,
				membership.status, membership.created_at, membership.sso_provider_id,
				actor.subject, COALESCE(identity.email, ''), membership.sso_group_id,
				membership.sso_entitlement_status, membership.sso_last_entitlement_checked_at, membership.sso_last_login_at
			FROM ownership_aliases alias
			JOIN team_memberships membership
			  ON membership.team_id = alias.team_id
			 AND membership.actor_identity_id = alias.canonical_identity_id AND alias.membership_id=membership.id AND membership.ended_at IS NULL
			JOIN actor_identities actor ON actor.id = membership.actor_identity_id
			JOIN sso_identities identity ON identity.id = membership.actor_identity_id
			JOIN teams t ON t.id = membership.team_id
			WHERE alias.legacy_owner_id = $1
				AND alias.credential_id IS NULL
				AND membership.status = 'active'
				AND NOT membership.transfer_access_denied
				AND membership.sso_entitlement_status = 'active'
				AND actor.active = true
				AND t.status = 'active'
				AND t.deleted_at IS NULL
		`, id).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		if !rows.Next() {
			return rows.Err()
		}
		scanned, err := scanSSOTeamMembership(rows)
		if err != nil {
			return err
		}
		result = scanned
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get sso team membership: %w", err)
	}
	return result, nil
}

func (r *sSORepository) GetEntitlementCache(ctx context.Context, providerID uuid.UUID, subject string) (*domain.SSOEntitlementCache, error) {
	var cache *domain.SSOEntitlementCache
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		rows, err := tx.Raw(`
			SELECT provider_id, subject, groups, status, checked_at, expires_at, error, authority_revision, check_order
			FROM sso_entitlement_cache
			WHERE provider_id = $1 AND subject = $2
		`, providerID, subject).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		if !rows.Next() {
			return rows.Err()
		}
		scanned, err := scanSSOEntitlementCache(rows)
		if err != nil {
			return err
		}
		cache = scanned
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get sso entitlement cache: %w", err)
	}
	return cache, nil
}

func (r *sSORepository) StartEntitlementCheck(ctx context.Context, check domain.SSOEntitlementCheck) (domain.SSOEntitlementCheck, error) {
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT nextval('sso_entitlement_check_order'),clock_timestamp() FROM sso_providers WHERE id=$1 AND authority_revision=$2 AND enabled AND retired_at IS NULL`, check.ProviderID, check.AuthorityRevision).Row().Scan(&check.Order, &check.StartedAt)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return check, accesscontract.ErrSSOEntitlementSuperseded
		}
		return check, fmt.Errorf("start entitlement check: %w", err)
	}
	return check, nil
}

func (r *sSORepository) SetEntitlementCache(ctx context.Context, cache domain.SSOEntitlementCache) error {
	return r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := lockSSOCheckProviderTx(tx, cache.Check); err != nil {
			return err
		}
		res := tx.Exec(`INSERT INTO sso_entitlement_cache (provider_id,subject,groups,status,checked_at,expires_at,error,authority_revision,check_order,complete_groups)
    VALUES($1,$2,COALESCE($3::text[],ARRAY[]::text[]),$4,$5,$6,$7,$8,$9,$10)
    ON CONFLICT(provider_id,subject) DO UPDATE SET groups=EXCLUDED.groups,status=EXCLUDED.status,checked_at=EXCLUDED.checked_at,expires_at=EXCLUDED.expires_at,error=EXCLUDED.error,authority_revision=EXCLUDED.authority_revision,check_order=EXCLUDED.check_order,complete_groups=EXCLUDED.complete_groups
    WHERE sso_entitlement_cache.check_order<EXCLUDED.check_order OR sso_entitlement_cache.authority_revision<>EXCLUDED.authority_revision`, cache.ProviderID, cache.Subject, pq.Array(cache.Groups), cache.Status, cache.CheckedAt, cache.ExpiresAt, cache.Error, cache.Check.AuthorityRevision, cache.Check.Order, cache.Check.CompleteGroups)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return accesscontract.ErrSSOEntitlementSuperseded
		}
		return reconcileObservedLossTx(ctx, tx, cache)
	})
}

func mustSSOLookupJSON(lookup *domain.SSOEntitlementLookup) any {
	if lookup == nil {
		return nil
	}
	value, _ := json.Marshal(lookup)
	return string(value)
}

func lockSSOCheckProviderTx(tx *gorm.DB, check domain.SSOEntitlementCheck) error {
	var id uuid.UUID
	if err := tx.Raw(`SELECT id FROM sso_providers WHERE id=$1 AND authority_revision=$2 AND enabled AND retired_at IS NULL FOR SHARE`, check.ProviderID, check.AuthorityRevision).Row().Scan(&id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return accesscontract.ErrSSOEntitlementSuperseded
		}
		return err
	}
	var directory bool
	if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM sso_directory_connectors WHERE provider_id=$1 AND status='active')`, check.ProviderID).Scan(&directory).Error; err != nil {
		return err
	}
	if directory != check.Directory {
		return accesscontract.ErrSSOEntitlementSuperseded
	}
	return nil
}

func guardSSOCheckTx(ctx context.Context, tx *gorm.DB) error {
	check, ok := accesscontract.SSOEntitlementCheckFromContext(ctx)
	if !ok {
		return nil
	}
	if err := lockSSOCheckProviderTx(tx, check); err != nil {
		return err
	}
	if check.IdentityID != uuid.Nil && check.TeamID != uuid.Nil {
		var current pq.StringArray
		if err := tx.Raw(`SELECT dense_mem_sso_memory_grants($1,$2)`, check.TeamID, check.IdentityID).Row().Scan(&current); err != nil {
			return err
		}
		required := []string{"read"}
		for _, scope := range check.Scopes {
			if scope == "write" {
				required = append(required, scope)
			}
		}
		for _, scope := range required {
			found := false
			for _, live := range current {
				if live == scope {
					found = true
					break
				}
			}
			if !found {
				return accesscontract.ErrSSOEntitlementSuperseded
			}
		}
	}
	if check.Directory {
		return nil
	}
	var order int64
	if err := tx.Raw(`SELECT check_order FROM sso_entitlement_cache WHERE provider_id=$1 AND subject=$2 AND authority_revision=$3 AND check_order=$4 AND status='active' AND expires_at>clock_timestamp() FOR SHARE`, check.ProviderID, check.Subject, check.AuthorityRevision, check.Order).Row().Scan(&order); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return accesscontract.ErrSSOEntitlementSuperseded
		}
		return err
	}
	return nil
}

func (r *sSORepository) CreateOAuthState(ctx context.Context, state domain.SSOOAuthState) error {
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		return tx.Exec(`
			INSERT INTO sso_oauth_states (state_hash, provider_id, pkce_verifier, nonce, redirect_path, expires_at, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
		`, state.StateHash, state.ProviderID, state.PKCEVerifier, state.Nonce, state.RedirectPath, state.ExpiresAt, state.CreatedAt).Error
	})
	if err != nil {
		return fmt.Errorf("failed to create sso oauth state: %w", err)
	}
	return nil
}

func (r *sSORepository) ConsumeOAuthState(ctx context.Context, stateHash string) (*domain.SSOOAuthState, error) {
	var state *domain.SSOOAuthState
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		rows, err := tx.Raw(`
			DELETE FROM sso_oauth_states
			WHERE state_hash = $1 AND expires_at > NOW()
			RETURNING state_hash, provider_id, pkce_verifier, nonce, redirect_path, expires_at, created_at
		`, stateHash).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		if !rows.Next() {
			return rows.Err()
		}
		scanned, err := scanSSOOAuthState(rows)
		if err != nil {
			return err
		}
		state = scanned
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed to consume sso oauth state: %w", err)
	}
	return state, nil
}

func (r *sSORepository) DeleteExpiredOAuthStates(ctx context.Context, now time.Time) error {
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		return tx.Exec(`DELETE FROM sso_oauth_states WHERE expires_at <= $1`, now).Error
	})
	if err != nil {
		return fmt.Errorf("failed to delete expired sso oauth states: %w", err)
	}
	return nil
}

func (r *sSORepository) CreateSession(ctx context.Context, session domain.SSOSession) error {
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := guardSSOCheckTx(ctx, tx); err != nil {
			return err
		}
		if err := setActiveSSOTeamMutationScope(ctx, tx, session.TeamID.String()); err != nil {
			if errors.Is(err, ErrTeamInactive) {
				return gorm.ErrRecordNotFound
			}
			return err
		}
		result := tx.Exec(`
			INSERT INTO sso_sessions (session_hash, identity_id, provider_id, membership_id, team_id, csrf_hash, expires_at, created_at, last_seen_at)
			SELECT $1, $2, $3, membership.id, $5, $6, $7, $8, $8
			FROM ownership_aliases alias
			JOIN team_memberships membership
			  ON membership.team_id = alias.team_id
			 AND membership.actor_identity_id = alias.canonical_identity_id AND alias.membership_id=membership.id AND membership.ended_at IS NULL
			WHERE alias.team_id = $5 AND alias.legacy_owner_id = $4 AND membership.actor_identity_id=$2 AND membership.sso_provider_id=$3
			  AND alias.credential_id IS NULL
		`, session.SessionHash, session.IdentityID, session.ProviderID, session.OwnerID, session.TeamID, session.CSRFHash, session.ExpiresAt, session.CreatedAt)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to create sso session: %w", err)
	}
	return nil
}

func (r *sSORepository) GetSession(ctx context.Context, sessionHash string) (*domain.SSOSession, error) {
	var session *domain.SSOSession
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		rows, err := tx.Raw(`
			SELECT session.session_hash, session.identity_id, session.provider_id,
			       session.membership_id, alias.legacy_owner_id, session.team_id, session.csrf_hash,
			       session.expires_at, session.created_at, session.last_seen_at
			FROM sso_sessions session
			JOIN team_memberships membership ON membership.id = session.membership_id
			JOIN ownership_aliases alias
			  ON alias.team_id = membership.team_id
			 AND alias.canonical_identity_id = membership.actor_identity_id AND alias.membership_id=membership.id AND membership.ended_at IS NULL
			 AND alias.credential_id IS NULL
			WHERE session.session_hash = $1 AND session.expires_at > NOW()
		`, sessionHash).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		if !rows.Next() {
			return rows.Err()
		}
		scanned, err := scanSSOSession(rows)
		if err != nil {
			return err
		}
		session = scanned
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get sso session: %w", err)
	}
	return session, nil
}

func (r *sSORepository) UpdateSessionTeam(ctx context.Context, sessionHash string, teamID uuid.UUID) error {
	now := time.Now().UTC()
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := setActiveSSOTeamMutationScope(ctx, tx, teamID.String()); err != nil {
			if errors.Is(err, ErrTeamInactive) {
				return gorm.ErrRecordNotFound
			}
			return err
		}
		res := tx.Exec(`
			UPDATE sso_sessions session
			SET membership_id = membership.id,
			    team_id = $1,
			    last_seen_at = $2
			FROM team_memberships membership
			WHERE membership.team_id = $1
			  AND membership.actor_identity_id = session.identity_id AND membership.ended_at IS NULL
			  AND membership.status = 'active'
				AND NOT membership.transfer_access_denied
			  AND membership.sso_entitlement_status = 'active'
			  AND session.session_hash = $3
			  AND session.expires_at > $2
		`, teamID, now, sessionHash)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to update sso session team: %w", err)
	}
	return nil
}

func (r *sSORepository) DeleteSession(ctx context.Context, sessionHash string) error {
	// A concurrent team switch can move the session between lookup and
	// deletion. Re-read it in a new transaction without holding the old team.
	for {
		var retry bool
		err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
			var team string
			err := tx.Raw("SELECT team_id::text FROM sso_sessions WHERE session_hash=$1", sessionHash).Row().Scan(&team)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			teams, err := storagepostgres.LockSystemWriteTeams(tx, []string{team}, storagepostgres.TeamWriteOptions{IncludeInactive: true})
			if err != nil {
				return err
			}
			if len(teams) == 0 {
				retry = true
				return nil
			}
			result := tx.Exec(`DELETE FROM sso_sessions WHERE session_hash=$1 AND team_id=$2`, sessionHash, team)
			retry = result.RowsAffected == 0
			return result.Error
		})
		if err != nil {
			return fmt.Errorf("failed to delete sso session: %w", err)
		}
		if !retry {
			return nil
		}
	}
}

func (r *sSORepository) DeleteExpiredSessions(ctx context.Context, now time.Time) error {
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		return tx.Exec(`DELETE FROM sso_sessions WHERE expires_at <= $1`, now).Error
	})
	if err != nil {
		return fmt.Errorf("failed to delete expired sso sessions: %w", err)
	}
	return nil
}
