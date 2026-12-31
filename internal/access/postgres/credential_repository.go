package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"gorm.io/gorm"

	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

// LastUsedUpdate is shared with the Access application through its port.
type LastUsedUpdate = accesscontract.LastUsedUpdate

// CredentialLastUsedBatchRepository is implemented by the production repository
// so activity writers can persist coalesced timestamps in one transaction.
type CredentialLastUsedBatchRepository interface {
	TouchLastUsedBatch(ctx context.Context, updates []LastUsedUpdate) error
}

// credentialRepository implements the CredentialRepository interface.
// Every query runs inside an RLS-aware transaction so Postgres FORCE RLS
// policies (app.current_profile_id / app.tx_mode) enforce tenant isolation
// even if a caller ever reaches the repository without the service layer.
type credentialRepository struct {
	db               *gorm.DB
	rls              storagepostgres.RLSHelper
	deletion         accesscontract.CredentialDeletionStore
	oauthRevocations storagepostgres.OAuthGrantRevocationObserver
}

// WithOAuthGrantRevocationObserver reports built-in OAuth grants revoked by
// key revocation or rotation after the lifecycle transaction commits.
func (r *credentialRepository) WithOAuthGrantRevocationObserver(observer storagepostgres.OAuthGrantRevocationObserver) *credentialRepository {
	r.oauthRevocations = observer
	return r
}

// NewCredentialRepository creates a new API credential repository instance.
// rls is required; nil causes a panic at first use. Callers should pass
// postgres.NewRLS() for production and an RLSHelper mock for unit tests.
func NewCredentialRepository(db *gorm.DB, rls storagepostgres.RLSHelper, deletion accesscontract.CredentialDeletionStore) *credentialRepository {
	return &credentialRepository{db: db, rls: rls, deletion: deletion}
}

// CreateCredential creates one API-client identity, membership, credential, and ownership alias.
func (r *credentialRepository) CreateCredential(ctx context.Context, credential *domain.Credential) error {
	if credential.ID == uuid.Nil {
		credential.ID = uuid.New()
	}
	teamID := credential.GetTeamID()
	name := credential.Name
	if credential.Class == "" {
		credential.Class = domain.TeamCredential
		if credential.OwnerIdentityID != nil {
			credential.Class = domain.PersonalCredential
		}
	}

	now := time.Now().UTC()
	credential.CreatedAt = now

	keyPrefix := credential.KeyPrefix
	if keyPrefix == "" {
		keyPrefix = GetKeyPrefixFromHash(credential.KeyHash)
	}
	keySuffix := credential.KeySuffix
	var membershipID uuid.UUID
	var created *domain.Credential

	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := setActiveSSOTeamMutationScope(ctx, tx, teamID.String()); err != nil {
			return err
		}
		if err := authorizeIssuanceTx(ctx, tx, credential); err != nil {
			return err
		}
		if err := tx.Exec(`
            INSERT INTO actor_identities (id, kind, team_id, display_name, active, created_at, updated_at)
			VALUES ($1, 'api_client', $2, $3, true, $4, $4)
		`, credential.ID, teamID, name, now).Error; err != nil {
			return err
		}
		if err := tx.Raw(`
			INSERT INTO team_memberships (
				actor_identity_id, team_id, status, team_admin, maximum_grants, created_at, updated_at
			) VALUES ($1, $2, 'active', $3, $4, $5, $5)
			RETURNING id
		`, credential.ID, teamID, credential.GetRole() == "manager", pq.Array(credential.Scopes), now).Row().Scan(&membershipID); err != nil {
			return err
		}
		if err := tx.Exec(`
			INSERT INTO membership_grants (membership_id, grant_name, source)
			SELECT $1, scope, 'legacy_scope' FROM unnest($2::text[]) AS scope
		`, membershipID, pq.Array(credential.Scopes)).Error; err != nil {
			return err
		}

		var memorySpaceID uuid.UUID
		if err := tx.Raw(`SELECT dense_mem_ensure_private_space($1, $2)`, teamID, membershipID).Row().Scan(&memorySpaceID); err != nil {
			return err
		}
		if err := tx.Exec(`
			INSERT INTO credentials (
				id, actor_identity_id, owner_identity_id, team_id, kind, key_hash, key_prefix,
				key_suffix, name, scopes, rate_limit, status, expires_at, created_at, updated_at,
                management_class, owner_membership_id, read_owner_notes, issued_by_membership_id
			) VALUES (
				$1, $1, $2, $3, 'api_key', $4, $5, NULLIF($6, ''), $7, $8, $9,
				'active', $10, $11, $11, $12, NULLIF($13::uuid,'00000000-0000-0000-0000-000000000000'::uuid), $14, $15
			)
		`, credential.ID, credential.OwnerIdentityID, teamID, credential.KeyHash, keyPrefix, keySuffix, name,
			pq.Array(credential.Scopes), credential.RateLimit, credential.ExpiresAt, now, credential.Class, credential.OwnerMembershipID, credential.ReadOwnerNotes, issuerMembership(ctx)).Error; err != nil {
			return err
		}
		if err := tx.Exec(`
			INSERT INTO ownership_aliases (
				team_id, legacy_owner_id, canonical_identity_id, credential_id, reason
			) VALUES ($1, $2, $2, $2, 'credential')
		`, teamID, credential.ID).Error; err != nil {
			return err
		}
		var err error
		created, err = queryHydratedCredential(tx, credentialByIDForTeamQuery, credential.ID, teamID)
		if err != nil {
			return err
		}
		if created == nil {
			return gorm.ErrRecordNotFound
		}
		return nil
	})

	if err != nil {
		return fmt.Errorf("failed to create standard api credential: %w", credentialWriteError(err))
	}
	created.KeyHash, created.KeyPrefix = credential.KeyHash, credential.KeyPrefix
	*credential = *created

	return nil
}

// GetKeyPrefixFromHash extracts a prefix placeholder from the credential hash.
// In practice, the key_prefix should be passed separately, but this helper
// extracts the first 24 chars of the hash as a fallback.
func GetKeyPrefixFromHash(hash string) string {
	if len(hash) < 24 {
		return hash
	}
	return hash[:24]
}

// ListByTeam retrieves API credentials for a team with pagination.
// Excludes the key_hash field from results.
//
// Uses *sql.Rows + pq.Array() — see GetActiveByPrefix for the rationale.
func (r *credentialRepository) ListByTeam(ctx context.Context, teamID uuid.UUID, limit, offset int) ([]*domain.Credential, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}

	credentials := make([]*domain.Credential, 0)
	err := r.rls.WithTeamTx(ctx, r.db, teamID.String(), func(tx *gorm.DB) error {
		rows, rerr := tx.Raw(`
				SELECT `+credentialHydrationSelect+`
				FROM credentials c
				JOIN team_memberships membership
				  ON membership.actor_identity_id = c.actor_identity_id AND membership.team_id = c.team_id
				JOIN ownership_aliases alias
				  ON alias.team_id = c.team_id
				 AND alias.canonical_identity_id = c.actor_identity_id
				 AND alias.credential_id = c.id AND alias.membership_id=membership.id
				JOIN teams t ON t.id = c.team_id
				LEFT JOIN actor_identities owner_actor ON owner_actor.id = c.owner_identity_id
				LEFT JOIN team_memberships owner_membership
				  ON owner_membership.actor_identity_id = c.owner_identity_id AND owner_membership.id=c.owner_membership_id
				 AND owner_membership.team_id = c.team_id
				LEFT JOIN sso_identities owner_sso ON owner_sso.id = c.owner_identity_id
				WHERE c.team_id = $1
					AND c.kind = 'api_key'
					AND c.status <> 'disabled'
					AND t.status = 'active'
					AND t.deleted_at IS NULL
					ORDER BY c.created_at DESC, c.id ASC
				LIMIT $2 OFFSET $3
		`, teamID, limit, offset).Rows()
		if rerr != nil {
			return rerr
		}
		defer rows.Close()

		for rows.Next() {
			state := credentialHydrationState{}
			if serr := state.scan(rows); serr != nil {
				return serr
			}
			credential, err := state.result()
			if err != nil {
				return err
			}
			credentials = append(credentials, credential)
		}
		return rows.Err()
	})

	if err != nil {
		return nil, fmt.Errorf("failed to list api credentials: %w", err)
	}
	return credentials, nil
}

// GetActiveByPrefix retrieves an active (non-revoked, non-expired) API credential by its prefix.
// This is used during authentication to look up the credential hash for verification.
// Includes the key_hash field for verification purposes.
//
// Uses *sql.Rows + pq.Array() rather than GORM .Scan() because the pgx driver
// (via gorm.io/driver/postgres) does not route text[] values through lib/pq's
// StringArray scanner when GORM copies columns by reflection; scopes come back
// empty and authorization fails closed.
func (r *credentialRepository) GetActiveByPrefix(ctx context.Context, prefix string) (*domain.Credential, error) {
	var canonicalKey *domain.Credential

	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		var err error
		canonicalKey, err = lookupCanonicalCredential(tx, prefix)
		return err
	})

	if err != nil {
		return nil, fmt.Errorf("failed to get api credential by prefix: %w", err)
	}
	return canonicalKey, nil
}

func (r *credentialRepository) GetTeamSharedSpaceID(ctx context.Context, teamID uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT id FROM memory_spaces WHERE team_id = $1 AND kind = 'team_shared' LIMIT 1`, teamID).Row().Scan(&id)
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return uuid.Nil, nil
		}
		return uuid.Nil, fmt.Errorf("failed to load team shared memory space: %w", err)
	}
	return id, nil
}

// GetActiveByID retrieves the current authorization metadata for a standard
// API credential team without loading credential material. The stable team ID remains
// remains stable across rotation. A matching revision is required for every browser request.
func (r *credentialRepository) GetActiveByID(ctx context.Context, id uuid.UUID) (*domain.Credential, error) {
	var canonicalKey *domain.Credential

	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		var err error
		canonicalKey, err = lookupCanonicalCredentialByID(tx, id)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get active api credential by id: %w", err)
	}
	return canonicalKey, nil
}

// RevokeForTeam marks an API credential as revoked only when it belongs to teamID.
// Returns the number of rows affected (0 means the id/team combination did not match).
func (r *credentialRepository) RevokeForTeam(ctx context.Context, teamID, id uuid.UUID) (int64, error) {
	now := time.Now().UTC()
	// Team-scoped revoke; UPDATE must satisfy api_keys_self_access.
	var rowsAffected int64
	var revokedGrants []domain.OAuthGrantRevocation
	err := r.rls.WithTeamTx(ctx, r.db, teamID.String(), func(tx *gorm.DB) error {
		if _, err := storagepostgres.LockCredentialRevocationTeamTx(ctx, tx, teamID); err != nil {
			return err
		}
		res := tx.Exec(`
			UPDATE credentials
			SET status = 'revoked', revoked_at = $1, updated_at = $1
			WHERE id = $2 AND team_id = $3 AND kind = 'api_key'
			  AND status = 'active' AND revoked_at IS NULL
		`, now, id, teamID)
		if res.Error != nil {
			return res.Error
		}
		rowsAffected = res.RowsAffected
		if rowsAffected == 0 {
			return nil
		}
		if err := tx.Exec(`
			UPDATE team_memberships
			SET status = 'revoked', updated_at = $1
			WHERE team_id = $2
			  AND actor_identity_id = (SELECT actor_identity_id FROM credentials WHERE id = $3)
		`, now, teamID, id).Error; err != nil {
			return err
		}
		var err error
		revokedGrants, err = storagepostgres.RevokeOAuthGrantFamiliesInTeamTx(tx, storagepostgres.OAuthGrantSelector{TeamID: &teamID, CredentialID: &id}, domain.OAuthRevokedKeyRevoked, now)
		return err
	})

	if err != nil {
		return 0, fmt.Errorf("failed to revoke api credential for team: %w", err)
	}
	storagepostgres.NotifyOAuthGrantsRevoked(ctx, r.oauthRevocations, revokedGrants)
	if rowsAffected > 0 {
		if err := r.deactivateActorIfUnused(ctx, now, teamID, id); err != nil {
			return 0, fmt.Errorf("failed to reconcile revoked api credential actor: %w", err)
		}
	}

	return rowsAffected, nil
}

func (r *credentialRepository) deactivateActorIfUnused(ctx context.Context, now time.Time, teamID, credentialID uuid.UUID) error {
	// Actor liveness spans teams, so reconcile it in a separate system transaction.
	return r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		teams, err := storagepostgres.LockSystemWriteTeams(tx, []string{teamID.String()}, storagepostgres.TeamWriteOptions{})
		if err != nil || len(teams) == 0 {
			return err
		}
		if err := tx.Exec("SELECT set_config('app.transfer_security_action','revoke_credential',true)").Error; err != nil {
			return err
		}
		return tx.Exec(`
			UPDATE actor_identities AS actor
			SET active = false, updated_at = $1
			WHERE actor.id = (SELECT actor_identity_id FROM credentials WHERE id = $2 AND team_id = $3)
			  AND NOT EXISTS (
				  SELECT 1
				  FROM team_memberships AS membership
				  WHERE membership.actor_identity_id = actor.id
				    AND membership.status = 'active'
			  )
		`, now, credentialID, teamID).Error
	})
}

// UpdateNameForTeam renames a credential without changing its bearer material.
func (r *credentialRepository) UpdateNameForTeam(ctx context.Context, teamID, id uuid.UUID, name string) (int64, error) {
	now := time.Now().UTC()
	var rowsAffected int64
	err := r.rls.WithTeamTx(ctx, r.db, teamID.String(), func(tx *gorm.DB) error {
		if err := ensureActiveTeamForMutation(ctx, tx, teamID.String()); err != nil {
			return err
		}
		if err := storagepostgres.LockManagedCredentialTx(ctx, tx, teamID, id, []string{"read"}); err != nil {
			return err
		}
		res := tx.Exec(`
			UPDATE credentials
			SET name = $1,
			    updated_at = $2
			WHERE id = $3 AND team_id = $4 AND kind = 'api_key' AND status <> 'disabled'
              AND management_class='team'
		`, name, now, id, teamID)
		if res.Error != nil {
			return res.Error
		}
		rowsAffected = res.RowsAffected
		if rowsAffected == 0 {
			return nil
		}
		return tx.Exec(`
			UPDATE actor_identities
			SET display_name = $1, updated_at = $2
			WHERE id = (SELECT actor_identity_id FROM credentials WHERE id = $3)
		`, name, now, id).Error
	})
	if err != nil {
		return 0, fmt.Errorf("failed to update credential name: %w", credentialWriteError(err))
	}
	return rowsAffected, nil
}

// UpdateRoleForTeam changes a credential role and scopes without changing bearer material.
func (r *credentialRepository) UpdateRoleForTeam(ctx context.Context, teamID, id uuid.UUID, role string, scopes []string) (int64, error) {
	now := time.Now().UTC()
	var rowsAffected int64
	err := r.rls.WithTeamTx(ctx, r.db, teamID.String(), func(tx *gorm.DB) error {
		if err := ensureActiveTeamForMutation(ctx, tx, teamID.String()); err != nil {
			return err
		}
		res := tx.Exec(`
			UPDATE credentials
			SET scopes = $1, updated_at = $2
			WHERE id = $3 AND team_id = $4 AND kind = 'api_key' AND status <> 'disabled'
              AND management_class='team'
		`, pq.Array(scopes), now, id, teamID)
		if res.Error != nil {
			return res.Error
		}
		rowsAffected = res.RowsAffected
		if rowsAffected == 0 {
			return nil
		}
		var membershipID uuid.UUID
		if err := tx.Raw(`
			UPDATE team_memberships
			SET team_admin = $1, maximum_grants = $2, updated_at = $3
			WHERE team_id = $4
			  AND actor_identity_id = (SELECT actor_identity_id FROM credentials WHERE id = $5)
			RETURNING id
		`, role == "manager", pq.Array(scopes), now, teamID, id).Row().Scan(&membershipID); err != nil {
			return err
		}
		return replaceLegacyMembershipGrants(tx, membershipID, scopes)
	})
	if err != nil {
		return 0, fmt.Errorf("failed to update credential role: %w", err)
	}
	return rowsAffected, nil
}

// UpdateScopesForTeam changes credential scopes without changing bearer material.
func (r *credentialRepository) UpdateScopesForTeam(ctx context.Context, teamID, id uuid.UUID, scopes []string) (int64, error) {
	now := time.Now().UTC()
	var rowsAffected int64
	err := r.rls.WithTeamTx(ctx, r.db, teamID.String(), func(tx *gorm.DB) error {
		if err := ensureActiveTeamForMutation(ctx, tx, teamID.String()); err != nil {
			return err
		}
		if err := storagepostgres.LockManagedCredentialTx(ctx, tx, teamID, id, scopes); err != nil {
			return err
		}
		res := tx.Exec(`
			UPDATE credentials
			SET scopes = $1, updated_at = $2
			WHERE id = $3 AND team_id = $4 AND kind = 'api_key' AND status <> 'disabled'
              AND management_class='team'
		`, pq.Array(scopes), now, id, teamID)
		if res.Error != nil {
			return res.Error
		}
		rowsAffected = res.RowsAffected
		if rowsAffected == 0 {
			return nil
		}
		var membershipID uuid.UUID
		if err := tx.Raw(`
			UPDATE team_memberships
			SET maximum_grants = $1, updated_at = $2
			WHERE team_id = $3
			  AND actor_identity_id = (SELECT actor_identity_id FROM credentials WHERE id = $4)
			RETURNING id
		`, pq.Array(scopes), now, teamID, id).Row().Scan(&membershipID); err != nil {
			return err
		}
		return replaceLegacyMembershipGrants(tx, membershipID, scopes)
	})
	if err != nil {
		return 0, fmt.Errorf("failed to update credential scopes: %w", err)
	}
	return rowsAffected, nil
}

// RotateForTeam replaces one credential's bearer secret without changing its identity.
func (r *credentialRepository) RotateForTeam(ctx context.Context, teamID, id uuid.UUID, keyHash, keyPrefix, keySuffix string, expiresAt *time.Time, rotation accesscontract.Rotation) (*domain.Credential, error) {
	now := time.Now().UTC()
	var credential *domain.Credential
	var revokedGrants []domain.OAuthGrantRevocation
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := setActiveSSOTeamMutationScope(ctx, tx, teamID.String()); err != nil {
			return err
		}
		if err := authorizeRotationTx(ctx, tx, teamID, id, rotation); err != nil {
			return err
		}
		res := tx.Exec(`
			UPDATE credentials
			SET key_hash = $1, key_revision=key_revision+1,
			    key_prefix = $2,
			    key_suffix = NULLIF($3, ''),
			    expires_at = $4,
			    last_used_at = NULL,
			    updated_at = $5
			WHERE id = $6 AND team_id = $7 AND kind = 'api_key'
			  AND status = 'active' AND revoked_at IS NULL AND key_revision=$8
              AND ((management_class='team' AND $9::uuid IS NULL) OR
                   (management_class='personal' AND owner_membership_id=$9::uuid))
		`, keyHash, keyPrefix, keySuffix, expiresAt, now, id, teamID, rotation.Revision, rotationOwner(rotation))
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}
		if err := storagepostgres.EndCredentialLoginsTx(tx, teamID, id); err != nil {
			return err
		}
		var err error
		revokedGrants, err = storagepostgres.RevokeOAuthGrantFamiliesTx(tx, storagepostgres.OAuthGrantSelector{TeamID: &teamID, CredentialID: &id}, domain.OAuthRevokedKeyRotated, now)
		if err != nil {
			return err
		}
		credential, err = queryHydratedCredential(tx, credentialByIDForTeamQuery, id, teamID)
		if err != nil {
			return err
		}
		if credential == nil {
			return gorm.ErrRecordNotFound
		}
		if rotation.Audit.ID != "" {
			if credential.MemorySpaceID != uuid.Nil {
				space := credential.MemorySpaceID.String()
				rotation.Audit.MemorySpaceID = &space
			}
			return storagepostgres.InsertAuditEntryTx(ctx, tx, rotation.Audit)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to rotate credential for credential: %w", err)
	}
	storagepostgres.NotifyOAuthGrantsRevoked(ctx, r.oauthRevocations, revokedGrants)
	return credential, nil
}

func replaceLegacyMembershipGrants(tx *gorm.DB, membershipID uuid.UUID, scopes []string) error {
	if err := tx.Exec(`
		DELETE FROM membership_grants
		WHERE membership_id = $1
		  AND source = 'legacy_scope'
		  AND NOT (grant_name = ANY($2::text[]))
	`, membershipID, pq.Array(scopes)).Error; err != nil {
		return err
	}
	return tx.Exec(`
		INSERT INTO membership_grants (membership_id, grant_name, source)
		SELECT $1, scope, 'legacy_scope' FROM unnest($2::text[]) AS scope
		ON CONFLICT (membership_id, grant_name) DO NOTHING
	`, membershipID, pq.Array(scopes)).Error
}

const credentialAuthenticationGrantsSelect = `ARRAY(
	SELECT DISTINCT scope FROM unnest(c.scopes) AS scope
	WHERE c.status = 'active' AND c.revoked_at IS NULL
      AND (c.management_class='team' OR (c.management_class='personal' AND scope='read'
            AND owner_membership.id=c.owner_membership_id))

	  AND (c.expires_at IS NULL OR c.expires_at > now())
	  AND membership.status = 'active' AND scope = ANY(membership.maximum_grants)
	  AND NOT membership.transfer_access_denied
	  AND EXISTS (SELECT 1 FROM actor_identities WHERE id = c.actor_identity_id AND active)
	  AND EXISTS (SELECT 1 FROM membership_grants WHERE membership_id = membership.id AND grant_name = scope)
	ORDER BY scope
)`

const credentialMemoryGrantsSelect = `ARRAY(
 SELECT scope FROM unnest(` + credentialAuthenticationGrantsSelect + `) AS scope
 WHERE c.management_class='team' OR scope=ANY(dense_mem_sso_memory_grants(c.team_id,c.owner_identity_id))
 ORDER BY scope
)`

// Consent changes invalidate in-flight reads. Only key rotation ends browser logins.
const credentialBindingSelect = `c.management_class, c.key_revision, c.read_revision, c.read_owner_notes,
    COALESCE(c.owner_membership_id::text,''),
    COALESCE((SELECT id::text FROM memory_spaces
        WHERE c.management_class='personal' AND c.read_owner_notes
          AND team_id=c.team_id AND owner_membership_id=owner_membership.id
          AND owner_membership.id=c.owner_membership_id AND kind='private' AND lifecycle_state='active'),''),
    COALESCE((SELECT generation FROM memory_spaces
        WHERE c.management_class='personal' AND c.read_owner_notes
          AND team_id=c.team_id AND owner_membership_id=owner_membership.id
          AND owner_membership.id=c.owner_membership_id AND kind='private' AND lifecycle_state='active'),0)`

type credentialBinding struct {
	membership, space string
	generation        int64
}

func (b credentialBinding) apply(c *domain.Credential) error {
	if b.membership != "" {
		id, err := uuid.Parse(b.membership)
		if err != nil {
			return err
		}
		c.OwnerMembershipID = id
	}
	if b.space == "" {
		return nil
	}
	id, err := uuid.Parse(b.space)
	if err != nil || b.generation < 1 || c.Class != domain.PersonalCredential || !c.ReadOwnerNotes ||
		c.OwnerIdentityID == nil || c.OwnerMembershipID == uuid.Nil || c.OwnerMembershipID == c.MembershipID {
		return errors.New("invalid private read binding")
	}
	c.OwnerRead = domain.OwnerRead{MembershipID: c.OwnerMembershipID,
		Space: domain.MemorySpaceAccess{ID: id, Kind: domain.MemorySpacePrivate, Generation: b.generation}}
	return nil
}

const credentialHydrationSelect = `
		c.id, c.actor_identity_id, membership.id, alias.legacy_owner_id,
		c.team_id, COALESCE(t.name, ''), COALESCE(c.key_suffix, ''), c.name, c.scopes,
		` + credentialMemoryGrantsSelect + `,
		CASE WHEN c.management_class='team' AND membership.team_admin THEN 'manager' ELSE 'member' END, c.rate_limit,
		c.last_used_at, c.expires_at, c.created_at, c.revoked_at,
		COALESCE(c.owner_identity_id::text, ''),
		COALESCE(owner_membership.sso_provider_id::text, ''),
		COALESCE(owner_actor.subject, ''), COALESCE(owner_sso.email, ''),
		COALESCE(owner_membership.sso_group_id, ''),
		COALESCE(owner_membership.sso_entitlement_status, ''),
		owner_membership.sso_last_entitlement_checked_at,
		owner_membership.sso_last_login_at,
            ` + credentialBindingSelect + `,
			COALESCE((SELECT id::text FROM memory_spaces WHERE team_id = c.team_id AND owner_membership_id = membership.id AND kind = 'private' AND lifecycle_state = 'active'), ''),
			COALESCE((
				SELECT memory_space.generation
				FROM memory_spaces AS memory_space
				WHERE memory_space.owner_membership_id = membership.id
				  AND memory_space.team_id = c.team_id AND memory_space.kind = 'private' AND memory_space.lifecycle_state = 'active'
				LIMIT 1
			), 0),
			COALESCE((
			SELECT shared_space.id::text
			FROM memory_spaces AS shared_space
			WHERE shared_space.team_id = c.team_id
			  AND shared_space.kind = 'team_shared'
			LIMIT 1
			), ''),
			COALESCE((
				SELECT shared_space.generation
				FROM memory_spaces AS shared_space
				WHERE shared_space.team_id = c.team_id
				  AND shared_space.kind = 'team_shared'
				LIMIT 1
			), 0)
`

type credentialHydrationState struct {
	binding                                          credentialBinding
	credential                                       domain.Credential
	ownerIdentityID, ssoProviderID                   string
	memorySpaceID, teamSharedSpaceID                 string
	memorySpaceGeneration, teamSharedSpaceGeneration int64
}

func (s *credentialHydrationState) scan(rows *sql.Rows) error {
	return rows.Scan(
		&s.credential.ID,
		&s.credential.ActorIdentityID,
		&s.credential.MembershipID,
		&s.credential.OwnerID,
		&s.credential.TeamID,
		&s.credential.TeamName,
		&s.credential.KeySuffix,
		&s.credential.Name,
		pq.Array(&s.credential.Scopes),
		pq.Array(&s.credential.EffectiveMemoryGrants),
		&s.credential.Role,
		&s.credential.RateLimit,
		&s.credential.LastUsedAt,
		&s.credential.ExpiresAt,
		&s.credential.CreatedAt,
		&s.credential.RevokedAt,
		&s.ownerIdentityID,
		&s.ssoProviderID,
		&s.credential.SSOSubject,
		&s.credential.SSOEmail,
		&s.credential.SSOGroupID,
		&s.credential.SSOEntitlementStatus,
		&s.credential.SSOLastEntitlementCheckedAt,
		&s.credential.SSOLastLoginAt,
		&s.credential.Class, &s.credential.KeyRevision, &s.credential.ReadRevision, &s.credential.ReadOwnerNotes,
		&s.binding.membership, &s.binding.space, &s.binding.generation,
		&s.memorySpaceID,
		&s.memorySpaceGeneration,
		&s.teamSharedSpaceID,
		&s.teamSharedSpaceGeneration,
	)
}

func (s *credentialHydrationState) result() (*domain.Credential, error) {
	s.credential.OwnerIdentityID = parseOptionalUUID(s.ownerIdentityID)
	s.credential.SSOProviderID = parseOptionalUUID(s.ssoProviderID)
	if err := s.binding.apply(&s.credential); err != nil {
		return nil, err
	}
	if err := applyCredentialMemoryFields(&s.credential, s.memorySpaceID, s.memorySpaceGeneration, s.teamSharedSpaceID, s.teamSharedSpaceGeneration); err != nil {
		return nil, err
	}
	return &s.credential, nil
}

func queryHydratedCredential(tx *gorm.DB, query string, args ...any) (*domain.Credential, error) {
	rows, err := tx.Raw(query, args...).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	state := &credentialHydrationState{}
	if err := state.scan(rows); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return state.result()
}

func (r *credentialRepository) getOneHydratedCredential(ctx context.Context, teamID uuid.UUID, query string, args ...any) (*domain.Credential, error) {
	var credential *domain.Credential
	err := r.rls.WithTeamTx(ctx, r.db, teamID.String(), func(tx *gorm.DB) error {
		var err error
		credential, err = queryHydratedCredential(tx, query, args...)
		return err
	})
	if err != nil {
		return nil, err
	}
	return credential, nil
}

const credentialByIDForTeamQuery = `
		SELECT ` + credentialHydrationSelect + `
		FROM credentials c
		JOIN team_memberships membership
		  ON membership.actor_identity_id = c.actor_identity_id AND membership.team_id = c.team_id
		JOIN ownership_aliases alias
		  ON alias.team_id = c.team_id
		 AND alias.canonical_identity_id = c.actor_identity_id
		 AND alias.credential_id = c.id AND alias.membership_id=membership.id
		JOIN teams t ON t.id = c.team_id
		LEFT JOIN actor_identities owner_actor ON owner_actor.id = c.owner_identity_id
		LEFT JOIN team_memberships owner_membership
		  ON owner_membership.actor_identity_id = c.owner_identity_id AND owner_membership.id=c.owner_membership_id
		 AND owner_membership.team_id = c.team_id
		LEFT JOIN sso_identities owner_sso ON owner_sso.id = c.owner_identity_id
		WHERE c.id = $1 AND c.team_id = $2 AND c.kind = 'api_key' AND c.status <> 'disabled'
		  AND t.status = 'active' AND t.deleted_at IS NULL
	`

// GetByIDForTeam retrieves an API credential by ID only when it belongs to teamID.
func (r *credentialRepository) GetByIDForTeam(ctx context.Context, teamID, id uuid.UUID) (*domain.Credential, error) {
	credential, err := r.getOneHydratedCredential(ctx, teamID, credentialByIDForTeamQuery, id, teamID)
	if err != nil {
		return nil, fmt.Errorf("failed to get api credential for team: %w", err)
	}
	return credential, nil
}

const ssoOwnedCredentialQuery = `
		SELECT ` + credentialHydrationSelect + `
		FROM credentials c
		JOIN team_memberships membership
		  ON membership.actor_identity_id = c.actor_identity_id AND membership.team_id = c.team_id
		JOIN ownership_aliases alias
		  ON alias.team_id = c.team_id
		 AND alias.canonical_identity_id = c.actor_identity_id
		 AND alias.credential_id = c.id AND alias.membership_id=membership.id
		JOIN teams t ON t.id = c.team_id
		LEFT JOIN actor_identities owner_actor ON owner_actor.id = c.owner_identity_id
		LEFT JOIN team_memberships owner_membership
		  ON owner_membership.actor_identity_id = c.owner_identity_id AND owner_membership.id=c.owner_membership_id
		 AND owner_membership.team_id = c.team_id
		LEFT JOIN sso_identities owner_sso ON owner_sso.id = c.owner_identity_id
		WHERE c.team_id = $1 AND c.owner_identity_id = $2
          AND c.management_class='personal' AND owner_membership.id=c.owner_membership_id
		  AND c.kind = 'api_key' AND c.status = 'active' AND c.revoked_at IS NULL
		  AND t.status = 'active' AND t.deleted_at IS NULL
`

func (r *credentialRepository) listHydratedCredentials(ctx context.Context, teamID uuid.UUID, query string, args ...any) ([]*domain.Credential, error) {
	credentials := make([]*domain.Credential, 0)
	err := r.rls.WithTeamTx(ctx, r.db, teamID.String(), func(tx *gorm.DB) error {
		rows, err := tx.Raw(query, args...).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			state := credentialHydrationState{}
			if err := state.scan(rows); err != nil {
				return err
			}
			credential, err := state.result()
			if err != nil {
				return err
			}
			credentials = append(credentials, credential)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return credentials, nil
}

// ListSSOOwnedCredentials returns the active normal API credentials owned by an
// SSO identity for one team. Ownership is part of the SQL predicate so another
// owner's metadata never leaves the adapter.
func (r *credentialRepository) ListSSOOwnedCredentials(ctx context.Context, teamID, identityID uuid.UUID) ([]*domain.Credential, error) {
	credentials, err := r.listHydratedCredentials(ctx, teamID, ssoOwnedCredentialQuery+`
		ORDER BY c.created_at DESC, c.id ASC
	`, teamID, identityID)
	if err != nil {
		return nil, fmt.Errorf("failed to list sso-owned api credentials for team: %w", err)
	}
	return credentials, nil
}

// GetSSOOwnedCredentialByID returns one active credential only when both its
// team and SSO owner match. A wrong owner or team is indistinguishable from a
// missing credential.
func (r *credentialRepository) GetSSOOwnedCredentialByID(ctx context.Context, teamID, identityID, credentialID uuid.UUID) (*domain.Credential, error) {
	credential, err := r.getOneHydratedCredential(ctx, teamID, ssoOwnedCredentialQuery+` AND c.id = $3`, teamID, identityID, credentialID)
	if err != nil {
		return nil, fmt.Errorf("failed to get sso-owned api credential for team: %w", err)
	}
	return credential, nil
}

func applyCredentialMemoryFields(credential *domain.Credential, memorySpaceRaw string, memorySpaceGeneration int64, teamSharedSpaceRaw string, teamSharedSpaceGeneration int64) error {
	memorySpaceID, err := parseMemorySpaceUUID(memorySpaceRaw)
	if err != nil {
		return err
	}
	teamSharedSpaceID, err := parseMemorySpaceUUID(teamSharedSpaceRaw)
	if err != nil {
		return err
	}
	credential.MemorySpaceID = memorySpaceID
	credential.MemorySpaceGeneration = memorySpaceGeneration
	credential.TeamSharedSpaceID = teamSharedSpaceID
	credential.TeamSharedSpaceGeneration = teamSharedSpaceGeneration
	return nil
}

func parseMemorySpaceUUID(raw string) (uuid.UUID, error) {
	if raw == "" {
		return uuid.Nil, nil
	}
	return uuid.Parse(raw)
}

func parseOptionalUUID(raw string) *uuid.UUID {
	if raw == "" {
		return nil
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return nil
	}
	return &id
}

// CountByTeam returns the total number of API credentials for a team.
// Used to populate pagination totals without a second full-result scan.
func (r *credentialRepository) CountByTeam(ctx context.Context, teamID uuid.UUID) (int64, error) {
	var count int64
	err := r.rls.WithTeamTx(ctx, r.db, teamID.String(), func(tx *gorm.DB) error {
		return tx.Raw(`
			SELECT COUNT(*)
			FROM credentials c
			JOIN teams t ON t.id = c.team_id
			WHERE c.team_id = $1
			  AND c.kind = 'api_key'
			  AND c.status <> 'disabled'
			  AND t.status = 'active'
			  AND t.deleted_at IS NULL
		`, teamID).Scan(&count).Error
	})
	if err != nil {
		return 0, fmt.Errorf("failed to count api credentials for team: %w", err)
	}
	return count, nil
}

// TouchLastUsed updates the last_used_at timestamp for an API credential.
// This should be called asynchronously to avoid blocking the request.
func (r *credentialRepository) TouchLastUsed(ctx context.Context, id uuid.UUID) error {
	return r.TouchLastUsedBatch(ctx, []LastUsedUpdate{{ID: id, At: time.Now().UTC()}})
}

func lockActivityTeams(tx *gorm.DB, lookup string, ids []string) (pq.StringArray, error) {
	var teams []string
	if err := tx.Raw(lookup, pq.Array(ids)).Scan(&teams).Error; err != nil {
		return nil, err
	}
	return storagepostgres.LockSystemWriteTeams(tx, teams, storagepostgres.TeamWriteOptions{})
}

// TouchLastUsedBatch persists the newest activity timestamp per credential in one
// system transaction. Older queued events cannot move a timestamp backwards.
func (r *credentialRepository) TouchLastUsedBatch(ctx context.Context, updates []LastUsedUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	updates = coalesceLastUsedUpdates(updates)
	if len(updates) == 0 {
		return nil
	}
	values := make([]string, 0, len(updates))
	ids := make([]string, 0, len(updates))
	args := make([]interface{}, 0, len(updates)*2+1)
	for _, update := range updates {
		ids = append(ids, update.ID.String())
		values = append(values, "(?::uuid, ?::timestamptz)")
		args = append(args, update.ID, update.At.UTC())
	}

	// Auth-path update: callers only know the credential ID from bearer authentication,
	// so this write runs without a team-scoped transaction.
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		teams, err := lockActivityTeams(tx, `SELECT DISTINCT team_id::text FROM credentials
			WHERE id=ANY(?::uuid[]) AND kind='api_key' ORDER BY 1`, ids)
		if err != nil || len(teams) == 0 {
			return err
		}
		query := `
			UPDATE credentials AS credential
			SET last_used_at = updates.last_used_at
			FROM (VALUES ` + strings.Join(values, ",") + `) AS updates(id, last_used_at)
			WHERE credential.id = updates.id
			  AND credential.team_id = ANY(?::uuid[])
			  AND credential.kind = 'api_key'
			  AND (credential.last_used_at IS NULL OR credential.last_used_at < updates.last_used_at)
		`
		return tx.Exec(query, append(args, teams)...).Error
	})

	if err != nil {
		return fmt.Errorf("failed to touch last used: %w", err)
	}

	return nil
}

func coalesceLastUsedUpdates(updates []LastUsedUpdate) []LastUsedUpdate {
	latest := make(map[uuid.UUID]time.Time, len(updates))
	for _, update := range updates {
		if update.ID == uuid.Nil || update.At.IsZero() {
			continue
		}
		at := update.At.UTC()
		if previous, ok := latest[update.ID]; !ok || at.After(previous) {
			latest[update.ID] = at
		}
	}
	coalesced := make([]LastUsedUpdate, 0, len(latest))
	for id, at := range latest {
		coalesced = append(coalesced, LastUsedUpdate{ID: id, At: at})
	}
	return coalesced
}
