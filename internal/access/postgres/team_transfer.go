package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"gorm.io/gorm"
)

func (r *credentialRepository) GetRevocationTarget(ctx context.Context, team, id uuid.UUID) (*domain.Credential, error) {
	query := strings.Replace(credentialByIDForTeamQuery, "AND t.status = 'active' AND t.deleted_at IS NULL", "AND (t.status='active' OR (t.status='archived' AND dense_mem_team_transfer_revocation_allowed(t.id))) AND t.deleted_at IS NULL", 1)
	return r.getOneHydratedCredential(ctx, team, query, id, team)
}

func ensureCredentialRevocationTeamTx(ctx context.Context, tx *gorm.DB, team uuid.UUID) error {
	var selected uuid.UUID
	if err := tx.WithContext(ctx).Raw("SELECT id FROM teams WHERE id=? AND deleted_at IS NULL AND (status='active' OR (status='archived' AND dense_mem_team_transfer_revocation_allowed(id))) FOR SHARE", team).Row().Scan(&selected); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrTeamInactive
		}
		return err
	}
	return tx.Exec("SELECT set_config('app.transfer_security_action','revoke_credential',true)").Error
}

// CheckTeamTransferDirectoryTx protects the reconciler's existing choice between manual mappings and directory bindings.
func (r *sSORepository) CheckTeamTransferDirectoryTx(ctx context.Context, tx *gorm.DB, provider uuid.UUID, matches func(string) bool) (string, bool, error) {
	type group struct {
		ID, ConnectorID    uuid.UUID
		ExternalID, Status string
		ReconcileVersion   int64
		Manual             bool
	}
	groups := []group{}
	if err := tx.WithContext(ctx).Raw(`SELECT directory_group.id,directory_group.connector_id,directory_group.external_id,
		connector.status,connector.reconcile_version,
		EXISTS(SELECT 1 FROM sso_group_mappings mapping JOIN teams team ON team.id=mapping.team_id
			WHERE mapping.provider_id=connector.provider_id AND mapping.group_id=CASE WHEN directory_group.external_id<>'' THEN directory_group.external_id ELSE directory_group.id::text END
			AND mapping.origin='manual' AND mapping.enabled AND mapping.retired_at IS NULL AND team.status='active' AND team.deleted_at IS NULL) AS manual
		FROM sso_directory_groups directory_group JOIN sso_directory_connectors connector ON connector.id=directory_group.connector_id
		WHERE connector.provider_id=? AND connector.status IN ('active','observe') AND directory_group.active ORDER BY connector.id,directory_group.id`, provider).Scan(&groups).Error; err != nil {
		return "", false, err
	}
	hash := sha256.New()
	conflict := false
	for _, group := range groups {
		external := group.ExternalID
		if external == "" {
			external = group.ID.String()
		}
		if !matches(external) {
			continue
		}
		fmt.Fprintf(hash, "%s/%s/%s/%d/%t\n", group.ConnectorID, group.ID, group.Status, group.ReconcileVersion, group.Manual)
		if !group.Manual {
			conflict = true
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), conflict, nil
}

func (r *sSORepository) TeamTransferOAuthAmbiguousTx(ctx context.Context, tx *gorm.DB, identity uuid.UUID) (bool, error) {
	var ambiguous bool
	err := tx.WithContext(ctx).Raw(`SELECT EXISTS(SELECT 1 FROM sso_identities identity JOIN sso_providers provider ON provider.id=identity.provider_id
		JOIN team_memberships membership ON membership.actor_identity_id=identity.id JOIN teams team ON team.id=membership.team_id
		WHERE identity.id=? AND identity.active AND provider.enabled AND provider.retired_at IS NULL
		AND provider.protected_resource_config @> '{"enabled":true}'::jsonb AND COALESCE(provider.protected_resource_config->>'team_claim','')=''
		AND membership.status='active' AND NOT membership.transfer_access_denied AND team.status='active' AND team.deleted_at IS NULL)`, identity).Row().Scan(&ambiguous)
	return ambiguous, err
}

func (r *sSORepository) TeamTransferProviderReadinessTx(ctx context.Context, tx *gorm.DB, provider uuid.UUID) (bool, bool, string, error) {
	var binding string
	var protected json.RawMessage
	var directory bool
	if err := tx.WithContext(ctx).Raw(`SELECT client_secret_env,protected_resource_config,
		EXISTS(SELECT 1 FROM sso_directory_connectors WHERE provider_id=provider.id AND status='active')
		FROM sso_providers provider WHERE id=?`, provider).Row().Scan(&binding, &protected, &directory); err != nil {
		return false, false, "", err
	}
	var state string
	if err := tx.WithContext(ctx).Raw(`SELECT jsonb_build_array(
        (SELECT jsonb_agg(jsonb_build_array(id,status,reconcile_version) ORDER BY id) FROM sso_directory_connectors WHERE provider_id=?),
        (SELECT jsonb_agg(jsonb_build_array(directory_group.id,directory_group.external_id,directory_group.active) ORDER BY directory_group.id) FROM sso_directory_groups directory_group JOIN sso_directory_connectors connector ON connector.id=directory_group.connector_id WHERE connector.provider_id=?),
        (SELECT jsonb_agg(jsonb_build_array(id,team_id,group_id,enabled,origin,retired_at,role,scopes) ORDER BY id) FROM sso_group_mappings WHERE provider_id=?),
        (SELECT jsonb_agg(jsonb_build_array(identity.id,identity.subject,identity.external_id,identity.active,COALESCE((SELECT actor.active FROM actor_identities actor WHERE actor.id=identity.id),false)) ORDER BY identity.id) FROM sso_identities identity WHERE identity.provider_id=?)
        )::text`, provider, provider, provider, provider).Row().Scan(&state); err != nil {
		return false, false, "", err
	}
	hash := sha256.New()
	_, _ = hash.Write(protected)
	_, _ = hash.Write([]byte(state))
	return binding != "", directory, hex.EncodeToString(hash.Sum(nil)), nil
}
