package postgres

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/google/uuid"

	"gorm.io/gorm"

	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
	auditcontract "github.com/markhuangai/dense-mem/internal/audit/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

func issuerMembership(ctx context.Context) *uuid.UUID {
	actor, ok := requestctx.ActorFromContext(ctx)
	if !ok {
		return nil
	}
	return &actor.MembershipID
}

func lockEmployeeTx(ctx context.Context, tx *gorm.DB, team uuid.UUID, manager bool, scopes []string) error {
	if err := guardSSOCheckTx(ctx, tx); err != nil {
		return err
	}
	return storagepostgres.LockEmployeeTx(ctx, tx, team, manager, scopes)
}

func authorizeIssuanceTx(ctx context.Context, tx *gorm.DB, key *domain.Credential) error {
	actor, ok := requestctx.ActorFromContext(ctx)
	if key.Class == domain.PersonalCredential {
		if !ok || key.OwnerIdentityID == nil || actor.IdentityID != *key.OwnerIdentityID || actor.MembershipID != key.OwnerMembershipID ||
			key.GetRole() != "member" || !slices.Equal(key.Scopes, []string{"read"}) {
			return accesscontract.ErrSSOEntitlementSuperseded
		}
		return lockEmployeeTx(ctx, tx, key.TeamID, false, key.Scopes)
	}
	if key.Class != domain.TeamCredential || key.OwnerIdentityID != nil || key.OwnerMembershipID != uuid.Nil || key.ReadOwnerNotes {
		return accesscontract.ErrSSOEntitlementSuperseded
	}
	// Control and bootstrap are separate, non-employee entry points.
	if !ok {
		return nil
	}
	if actor.TeamID != key.TeamID || actor.Role != "manager" || key.GetRole() != "member" {
		return accesscontract.ErrSSOEntitlementSuperseded
	}
	if actor.AuthMethod == "sso_session" {
		return lockEmployeeTx(ctx, tx, actor.TeamID, true, key.Scopes)
	}
	return storagepostgres.LockCredentialManagerTx(ctx, tx, actor, key.Scopes)
}

func (r *credentialRepository) SetOwnerReading(ctx context.Context, team, key uuid.UUID, revision int64, enabled bool, audit auditcontract.Entry) (*domain.Credential, error) {
	var result *domain.Credential
	actor, ok := requestctx.ActorFromContext(ctx)
	if !ok {
		return nil, accesscontract.ErrSSOEntitlementSuperseded
	}
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := setActiveSSOTeamMutationScope(ctx, tx, team.String()); err != nil {
			return err
		}
		if err := lockEmployeeTx(ctx, tx, team, false, []string{"read"}); err != nil {
			return err
		}
		res := tx.Exec(`UPDATE credentials SET read_owner_notes=$1,read_revision=read_revision+1,updated_at=clock_timestamp()
            WHERE team_id=$2 AND id=$3 AND management_class='personal' AND owner_identity_id=$4
              AND owner_membership_id=$5 AND read_revision=$6 AND status='active' AND revoked_at IS NULL
              AND (NOT $1 OR (expires_at IS NULL OR expires_at>clock_timestamp()) AND 'read'=ANY(scopes))`,
			enabled, team, key, actor.IdentityID, actor.MembershipID, revision)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return accesscontract.ErrSSOEntitlementSuperseded
		}
		var err error
		result, err = queryHydratedCredential(tx, credentialByIDForTeamQuery, key, team)
		if err != nil {
			return err
		}
		if result == nil || (enabled && !slices.Contains(result.EffectiveMemoryGrants, "read")) {
			return accesscontract.ErrSSOEntitlementSuperseded
		}
		return storagepostgres.InsertAuditEntryTx(ctx, tx, audit)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func rotationOwner(rotation accesscontract.Rotation) *uuid.UUID {
	if rotation.OwnerMembershipID == uuid.Nil {
		return nil
	}
	return &rotation.OwnerMembershipID
}

func authorizeRotationTx(ctx context.Context, tx *gorm.DB, team, id uuid.UUID, rotation accesscontract.Rotation) error {
	actor, ok := requestctx.ActorFromContext(ctx)
	if rotation.OwnerMembershipID != uuid.Nil {
		if actor.MembershipID != rotation.OwnerMembershipID {
			return accesscontract.ErrSSOEntitlementSuperseded
		}
		return lockEmployeeTx(ctx, tx, team, false, []string{"read"})
	}
	if !ok {
		return nil
	}
	if actor.TeamID != team {
		return accesscontract.ErrSSOEntitlementSuperseded
	}
	if actor.CredentialID != nil && *actor.CredentialID == id {
		if actor.KeyRevision != rotation.Revision || !slices.Contains(actor.Grants, "write") {
			return accesscontract.ErrSSOEntitlementSuperseded
		}
		var current uuid.UUID
		err := tx.Raw(`SELECT c.id FROM credentials c JOIN team_memberships m
            ON m.team_id=c.team_id AND m.actor_identity_id=c.actor_identity_id
            JOIN membership_grants g ON g.membership_id=m.id AND g.grant_name='write'
            WHERE c.team_id=$1 AND c.id=$2 AND m.id=$3 AND m.status='active' AND NOT m.transfer_access_denied
              AND 'write'=ANY(c.scopes) AND 'write'=ANY(m.maximum_grants)
              AND (c.expires_at IS NULL OR c.expires_at>clock_timestamp()) FOR UPDATE OF c FOR SHARE OF m,g`,
			team, id, actor.MembershipID).Row().Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return accesscontract.ErrSSOEntitlementSuperseded
		}
		return err
	}
	return storagepostgres.LockManagedCredentialTx(ctx, tx, team, id, []string{"read"})
}
