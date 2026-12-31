package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

// A denied login is not evidence of departure. Only use the original,
// complete observation that won the check-order and authority revision race.
// Keep disabled mappings and ambiguous historical retirements reversible.
func reconcileObservedLossTx(ctx context.Context, tx *gorm.DB, cache domain.SSOEntitlementCache) error {
	if !cache.Check.CompleteGroups || cache.Check.Directory || cache.Check.Order <= 0 || cache.Status == "error" ||
		cache.ProviderID != cache.Check.ProviderID || cache.Subject != cache.Check.Subject {
		return nil
	}
	// Resolve ambiguous historical or moved grants only from a new, complete
	// positive observation. A negative check alone cannot explain a retired
	// mapping. A subsequent loss can now retire the verified membership.
	if cache.Status == "active" {
		if err := tx.Exec(`UPDATE team_memberships m SET departure_evidence=NULL
 FROM sso_identities i
 WHERE i.provider_id=$1 AND i.subject=$2 AND i.active AND m.actor_identity_id=i.id
 AND m.sso_provider_id=i.provider_id AND m.status='active' AND m.ended_at IS NULL
 AND NOT m.transfer_access_denied AND m.created_at<=$4
 AND (m.departure_evidence='legacy_uncertain' OR m.departure_evidence LIKE 'mapping_moved:%')
 AND EXISTS(SELECT FROM teams t WHERE t.id=m.team_id AND t.status='active' AND t.deleted_at IS NULL)
 AND EXISTS(SELECT FROM sso_group_mappings g WHERE g.team_id=m.team_id AND g.provider_id=i.provider_id
    AND g.enabled AND g.retired_at IS NULL AND g.group_id=ANY($3::text[]))`, cache.ProviderID, cache.Subject, pq.Array(cache.Groups), cache.Check.StartedAt).Error; err != nil {
			return err
		}
	}
	var candidates []struct{ TeamID, ID uuid.UUID }
	err := tx.Raw(`SELECT m.team_id,m.id FROM team_memberships m
        JOIN teams t ON t.id=m.team_id AND t.status='active' AND t.deleted_at IS NULL
        JOIN sso_identities i ON i.id=m.actor_identity_id AND i.provider_id=m.sso_provider_id AND i.active
        WHERE m.sso_provider_id=$1 AND i.subject=$2 AND NOT m.transfer_access_denied AND m.ended_at IS NULL
          AND m.departure_evidence IS DISTINCT FROM 'legacy_uncertain'
          AND NOT coalesce(m.departure_evidence=ANY(ARRAY(SELECT 'mapping_moved:' || entry FROM unnest($3::text[]) entry)),false)
          AND m.created_at<=$4 AND NOT EXISTS(SELECT FROM sso_directory_connectors c WHERE c.provider_id=$1 AND c.status='active')
          AND NOT EXISTS(SELECT FROM sso_group_mappings alternate WHERE alternate.team_id=m.team_id
              AND alternate.provider_id=$1 AND NOT alternate.explicitly_deleted AND alternate.group_id=ANY($3::text[]))
        ORDER BY m.team_id,m.id`, cache.ProviderID, cache.Subject, pq.Array(cache.Groups), cache.Check.StartedAt).Scan(&candidates).Error
	if err != nil {
		return err
	}
	for _, c := range candidates {
		if err := endMembershipTx(ctx, tx, c.TeamID, c.ID, "verified_group_loss"); err != nil {
			return err
		}
	}
	return nil
}

// An explicit mapping removal can end access even after a pause. Without
// current subject evidence a second possible grant prevents erasure.
func reconcileRemovedGrantTx(ctx context.Context, tx *gorm.DB, provider, team, mapping uuid.UUID) error {
	var affected []struct{ TeamID, ID uuid.UUID }
	if err := tx.Raw(`SELECT m.team_id,m.id FROM team_memberships m
       JOIN sso_providers p ON p.id=m.sso_provider_id AND p.enabled AND p.retired_at IS NULL
       JOIN sso_identities i ON i.id=m.actor_identity_id AND i.provider_id=p.id
       LEFT JOIN sso_entitlement_cache c ON c.provider_id=p.id AND c.subject=i.subject AND c.status='active' AND c.complete_groups
          AND (c.checked_at>=m.created_at OR c.checked_at=m.sso_last_entitlement_checked_at)
          AND c.expires_at>clock_timestamp() AND c.authority_revision=p.authority_revision
       WHERE m.team_id=$1 AND m.sso_provider_id=$2
          AND m.departure_evidence IS DISTINCT FROM 'legacy_uncertain'  AND m.ended_at IS NULL AND NOT m.transfer_access_denied
          AND (coalesce(m.departure_evidence,'') NOT LIKE 'mapping_moved:%' OR EXISTS(
              SELECT FROM sso_group_mappings restored WHERE restored.id=$3 AND restored.team_id=m.team_id
                AND 'mapping_moved:' || restored.group_id=m.departure_evidence))
          AND CASE WHEN EXISTS(SELECT FROM sso_directory_connectors dc WHERE dc.provider_id=p.id AND dc.status='active')
           THEN EXISTS(
             SELECT FROM sso_directory_connectors dc
             JOIN sso_directory_users u ON u.connector_id=dc.id AND u.identity_id=m.actor_identity_id
             JOIN sso_directory_group_memberships e ON e.connector_id=dc.id AND e.user_id=u.id
             JOIN sso_directory_groups target ON target.connector_id=dc.id AND target.id=e.group_id
             JOIN sso_group_mappings removed ON removed.id=$3 AND removed.team_id=m.team_id
               AND removed.provider_id=p.id AND removed.explicitly_deleted
               AND removed.group_id=coalesce(nullif(target.external_id,''),target.id::text)
             WHERE dc.provider_id=p.id AND dc.status='active'
             AND NOT EXISTS(SELECT FROM sso_directory_group_memberships other
               JOIN sso_directory_groups g ON g.connector_id=dc.id AND g.id=other.group_id AND g.removed_at IS NULL
               JOIN sso_group_mappings a ON a.provider_id=p.id AND a.team_id=m.team_id
                 AND a.group_id=coalesce(nullif(g.external_id,''),g.id::text) AND NOT a.explicitly_deleted
               WHERE other.connector_id=dc.id AND other.user_id=u.id))
           ELSE NOT EXISTS(SELECT FROM sso_group_mappings g WHERE g.provider_id=m.sso_provider_id AND g.team_id=m.team_id
              AND NOT g.explicitly_deleted AND (c.subject IS NULL OR g.group_id=ANY(c.groups))) END
       ORDER BY m.team_id,m.id`, team, provider, mapping).Scan(&affected).Error; err != nil {
		return err
	}
	for _, a := range affected {
		if err := endMembershipTx(ctx, tx, a.TeamID, a.ID, "mapping_deleted"); err != nil {
			return err
		}
	}
	return nil
}

// Revoke in the same transaction as the terminal decision. The existing
// erasure worker converts these generation-bound obligations to claims so a
// delayed transfer review or restart cannot leave a usable credential.
func endMembershipTx(ctx context.Context, tx *gorm.DB, team, member uuid.UUID, reason string) error {
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?::text,573))", team.String()).Error; err != nil {
		return err
	}
	if reason == "directory_removal" {
		if err := lockDirectoryDepartureTeamTx(ctx, tx, team, member); err != nil {
			return err
		}
	} else if err := setActiveSSOTeamMutationScope(ctx, tx, team.String()); err != nil {
		return err
	}
	now := time.Now().UTC()
	var identity uuid.UUID
	err := tx.Raw(`UPDATE team_memberships SET ended_at=$1,end_reason=$2,status='revoked',
       team_admin=false,maximum_grants='{}',sso_entitlement_status='denied',updated_at=$1
       WHERE team_id=$3 AND id=$4 AND sso_provider_id IS NOT NULL AND ended_at IS NULL
         AND NOT transfer_access_denied RETURNING actor_identity_id`, now, reason, team, member).Row().Scan(&identity)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := tx.Exec("DELETE FROM membership_grants WHERE membership_id=?", member).Error; err != nil {
		return err
	}
	if err := tx.Exec("DELETE FROM sso_sessions WHERE team_id=? AND membership_id=?", team, member).Error; err != nil {
		return err
	}
	if err := tx.Exec("DELETE FROM oauth_authorization_codes WHERE team_id=? AND membership_id=? AND used_at IS NULL", team, member).Error; err != nil {
		return err
	}
	if _, err := storage.RevokeOAuthGrantFamiliesTx(tx, storage.OAuthGrantSelector{TeamID: &team, MembershipID: &member}, domain.OAuthRevokedUnderlyingAuth, now); err != nil {
		return err
	}
	var keys []uuid.UUID
	if err := tx.Raw(`SELECT id FROM credentials WHERE team_id=$1 AND owner_identity_id=$2 AND owner_membership_id=$3
        AND management_class='personal' AND kind='api_key' ORDER BY id FOR UPDATE`, team, identity, member).Scan(&keys).Error; err != nil {
		return err
	}
	for _, key := range keys {
		if err := tx.Exec(`UPDATE credentials SET status='disabled',revoked_at=coalesce(revoked_at,$1),
            read_owner_notes=false,read_revision=read_revision+1,updated_at=$1 WHERE team_id=$2 AND id=$3`, now, team, key).Error; err != nil {
			return err
		}
		if err := storage.EndCredentialLoginsTx(tx, team, key); err != nil {
			return err
		}
		if _, err := storage.RevokeOAuthGrantFamiliesTx(tx, storage.OAuthGrantSelector{TeamID: &team, CredentialID: &key}, domain.OAuthRevokedKeyRetired, now); err != nil {
			return err
		}
	}
	if err := tx.Exec(`UPDATE team_memberships m SET status='revoked',team_admin=false,maximum_grants='{}',updated_at=$1
       FROM memory_spaces s WHERE s.team_id=$2 AND s.private_employee_membership_id=$3
        AND m.id=s.owner_membership_id AND m.team_id=s.team_id AND NOT m.transfer_access_denied`, now, team, member).Error; err != nil {
		return err
	}
	return tx.Exec(`INSERT INTO private_retirement_intents(team_id,space_id,membership_id,credential_id,generation,reason)
       SELECT team_id,id,owner_membership_id,private_key_id,
        generation-CASE WHEN lifecycle_state='sealed' THEN 1 ELSE 0 END,$1
       FROM memory_spaces WHERE team_id=$2 AND kind='private' AND NOT migration_archive
        AND lifecycle_state<>'retired' AND (owner_membership_id=$3 OR private_employee_membership_id=$3)
       ON CONFLICT(team_id,space_id) DO NOTHING`, reason, team, member).Error
}
