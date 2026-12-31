package postgres

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"gorm.io/gorm"

	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"

	"github.com/markhuangai/dense-mem/internal/requestctx"
)

// LockEmployeeTx checks the originally selected membership while holding the
// session row. A switch in another tab invalidates the request. Providers
// have already been consulted before entering this transaction.
func LockEmployeeTx(ctx context.Context, tx *gorm.DB, team uuid.UUID, manager bool, scopes []string) error {
	actor, ok := requestctx.ActorFromContext(ctx)
	hash := accesscontract.EmployeeSession(ctx)
	if !ok || actor.TeamID != team || actor.AuthMethod != "sso_session" || actor.CredentialID != nil ||
		!requestctx.AuthenticationVerifiedFromContext(ctx) || hash == "" {
		return accesscontract.ErrSSOEntitlementSuperseded
	}

	var current pq.StringArray
	if err := tx.Raw(`SELECT dense_mem_sso_memory_grants($1,$2)`, team, actor.IdentityID).Row().Scan(&current); err != nil {
		return err
	}
	for _, scope := range scopes {
		if !slices.Contains(current, scope) || !slices.Contains(actor.Grants, scope) {
			return accesscontract.ErrSSOEntitlementSuperseded
		}
	}
	var id uuid.UUID
	err := tx.Raw(`SELECT s.membership_id FROM sso_sessions s
        JOIN team_memberships m ON m.id=s.membership_id AND m.team_id=s.team_id
          AND m.actor_identity_id=s.identity_id AND s.provider_id=m.sso_provider_id
        WHERE s.session_hash=$1 AND s.identity_id=$2 AND s.team_id=$3 AND s.membership_id=$4
          AND s.expires_at>clock_timestamp() AND m.status='active' AND NOT m.transfer_access_denied
          AND (NOT $5 OR (m.team_admin AND EXISTS (
            SELECT FROM sso_group_mappings g
            JOIN sso_identities i ON i.id=m.actor_identity_id AND i.provider_id=g.provider_id
            JOIN sso_providers p ON p.id=g.provider_id
            LEFT JOIN sso_directory_connectors dc ON dc.provider_id=p.id AND dc.status='active'
            WHERE g.team_id=m.team_id AND g.enabled AND g.retired_at IS NULL AND g.role='manager'
              AND CASE WHEN dc.id IS NULL THEN EXISTS (
                SELECT FROM sso_entitlement_cache c WHERE c.provider_id=p.id AND c.subject=i.subject
                  AND c.status='active' AND c.authority_revision=p.authority_revision
                  AND c.expires_at>clock_timestamp() AND g.group_id=ANY(c.groups))
              ELSE EXISTS (
                SELECT FROM sso_directory_users u
                JOIN sso_directory_group_memberships e ON e.connector_id=u.connector_id AND e.user_id=u.id
                JOIN sso_directory_groups d ON d.connector_id=e.connector_id AND d.id=e.group_id
                WHERE u.connector_id=dc.id AND u.identity_id=i.id AND u.active AND d.active
                  AND coalesce(nullif(d.external_id,''),d.id::text)=g.group_id)
              END FOR SHARE OF g
          ))) FOR SHARE OF s,m`,
		hash, actor.IdentityID, team, actor.MembershipID, manager).Row().Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return accesscontract.ErrSSOEntitlementSuperseded
	}
	return err
}

func LockCredentialManagerTx(ctx context.Context, tx *gorm.DB, actor requestctx.Actor, scopes []string) error {
	if actor.AuthMethod == "sso_session" {
		return LockEmployeeTx(ctx, tx, actor.TeamID, true, scopes)
	}
	if actor.CredentialID == nil || !requestctx.AuthenticationVerifiedFromContext(ctx) {
		return accesscontract.ErrSSOEntitlementSuperseded
	}
	var id uuid.UUID
	// Keep GORM's ? bindings when using PostgreSQL's <@ operator.
	requested := pq.Array(scopes)
	err := tx.Raw(`SELECT c.id FROM credentials c
        JOIN team_memberships m ON m.actor_identity_id=c.actor_identity_id AND m.team_id=c.team_id
        JOIN actor_identities a ON a.id=m.actor_identity_id AND a.active
        WHERE c.id=? AND c.team_id=? AND m.id=? AND c.key_revision=? AND c.status='active'
          AND c.revoked_at IS NULL AND (c.expires_at IS NULL OR c.expires_at>clock_timestamp())
          AND c.management_class='team' AND m.status='active'
          AND m.team_admin AND NOT m.transfer_access_denied AND ?::text[] <@ c.scopes
          AND ?::text[] <@ m.maximum_grants AND ?::text[] <@ ARRAY(
              SELECT grant_name::text FROM membership_grants WHERE membership_id=m.id FOR SHARE)
          FOR SHARE OF c,m,a`, *actor.CredentialID, actor.TeamID, actor.MembershipID, actor.KeyRevision, requested, requested, requested).Row().Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return accesscontract.ErrSSOEntitlementSuperseded
	}
	return err
}

// LockManagedCredentialTx rechecks both sides of a Team mutation. Control
// uses its own listener and has no user actor. The role check must stay
// locked until the credential change commits, including during promotion.
func LockManagedCredentialTx(ctx context.Context, tx *gorm.DB, team, key uuid.UUID, scopes []string) error {
	actor, ok := requestctx.ActorFromContext(ctx)
	if !ok {
		return nil
	}
	if actor.TeamID != team || actor.Role != "manager" {
		return accesscontract.ErrSSOEntitlementSuperseded
	}
	// Employee sessions are system-only. Restore the caller's transaction
	// mode before changing any rows.
	var mode string
	if err := tx.Raw("SELECT current_setting('app.tx_mode')").Row().Scan(&mode); err != nil {
		return err
	}
	if mode != "system" {
		if err := tx.Exec("SET LOCAL app.tx_mode='system'").Error; err != nil {
			return err
		}
	}
	if err := LockCredentialManagerTx(ctx, tx, actor, scopes); err != nil {
		return err
	}
	if mode != "system" {
		if err := tx.Exec("SELECT set_config('app.tx_mode',?,true)", mode).Error; err != nil {
			return err
		}
	}
	var target uuid.UUID
	err := tx.Raw(`SELECT c.id FROM credentials c JOIN team_memberships m
 ON m.team_id=c.team_id AND m.actor_identity_id=c.actor_identity_id
 WHERE c.team_id=$1 AND c.id=$2 AND NOT m.team_admin AND m.ended_at IS NULL
 FOR UPDATE OF c FOR SHARE OF m`, team, key).Row().Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return accesscontract.ErrSSOEntitlementSuperseded
	}
	return err
}
