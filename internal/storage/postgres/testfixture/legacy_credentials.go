package testfixture

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/markhuangai/dense-mem/internal/domain"
	"gorm.io/gorm"
)

type systemTransactions interface {
	WithSystemTx(context.Context, *gorm.DB, func(*gorm.DB) error) error
}

// CreateLegacyCredential seeds API-client fixtures without querying columns introduced after their migration boundary.
func CreateLegacyCredential(ctx context.Context, db *gorm.DB, rls systemTransactions, credential *domain.Credential) error {
	return rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		now := time.Now().UTC()
		if err := tx.Exec(`INSERT INTO actor_identities(id,kind,team_id,display_name,active,created_at,updated_at)
			VALUES(?,'api_client',?,?,true,?,?)`, credential.ID, credential.TeamID, credential.Name, now, now).Error; err != nil {
			return err
		}
		if err := tx.Raw(`INSERT INTO team_memberships(actor_identity_id,team_id,status,team_admin,maximum_grants,created_at,updated_at)
			VALUES(?,?,'active',?,?,?,?) RETURNING id`, credential.ID, credential.TeamID, credential.GetRole() == "manager", pq.Array(credential.Scopes), now, now).Row().Scan(&credential.MembershipID); err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO membership_grants(membership_id,grant_name,source)
			SELECT ?,scope,'legacy_scope' FROM unnest(?::text[]) scope`, credential.MembershipID, pq.Array(credential.Scopes)).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO credentials(id,actor_identity_id,team_id,kind,key_hash,key_prefix,key_suffix,name,scopes,rate_limit,status,expires_at,created_at,updated_at)
			VALUES(?,?,?,'api_key',?,?,NULLIF(?,''),?,?,?,'active',?,?,?)`, credential.ID, credential.ID, credential.TeamID,
			credential.KeyHash, credential.KeyPrefix, credential.KeySuffix, credential.Name, pq.Array(credential.Scopes), credential.RateLimit, credential.ExpiresAt, now, now).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO ownership_aliases(team_id,legacy_owner_id,canonical_identity_id,credential_id,reason)
			VALUES(?,?,?,?,'credential')`, credential.TeamID, credential.ID, credential.ID, credential.ID).Error; err != nil {
			return err
		}
		created, err := legacyCredentialTx(tx, credential.TeamID, credential.ID)
		if err != nil {
			return err
		}
		*credential = *created
		return nil
	})
}

// LegacyCredential reads the stable API-client shape used to construct actors before an upgrade.
func LegacyCredential(ctx context.Context, db *gorm.DB, rls systemTransactions, team, id uuid.UUID) (*domain.Credential, error) {
	var credential *domain.Credential
	err := rls.WithSystemTx(ctx, db, func(tx *gorm.DB) error {
		var err error
		credential, err = legacyCredentialTx(tx, team, id)
		return err
	})
	return credential, err
}

func legacyCredentialTx(tx *gorm.DB, team, id uuid.UUID) (*domain.Credential, error) {
	credential := &domain.Credential{}
	var scopes pq.StringArray
	err := tx.Raw(`SELECT credential.id,credential.actor_identity_id,membership.id,alias.legacy_owner_id,
		credential.team_id,team.name,credential.name,credential.key_hash,credential.key_prefix,COALESCE(credential.key_suffix,''),
		credential.scopes,CASE WHEN membership.team_admin THEN 'manager' ELSE 'member' END,
		credential.rate_limit,credential.expires_at,credential.created_at,
		private.id,private.generation,shared.id,shared.generation
		FROM credentials credential JOIN teams team ON team.id=credential.team_id
		JOIN team_memberships membership ON membership.team_id=credential.team_id AND membership.actor_identity_id=credential.actor_identity_id
		JOIN ownership_aliases alias ON alias.team_id=credential.team_id AND alias.credential_id=credential.id
		JOIN memory_spaces private ON private.owner_membership_id=membership.id AND private.team_id=credential.team_id AND private.kind='private'
		JOIN memory_spaces shared ON shared.team_id=credential.team_id AND shared.kind='team_shared'
		WHERE credential.team_id=? AND credential.id=?`, team, id).Row().Scan(
		&credential.ID, &credential.ActorIdentityID, &credential.MembershipID, &credential.OwnerID,
		&credential.TeamID, &credential.TeamName, &credential.Name, &credential.KeyHash, &credential.KeyPrefix, &credential.KeySuffix,
		&scopes, &credential.Role, &credential.RateLimit, &credential.ExpiresAt, &credential.CreatedAt,
		&credential.MemorySpaceID, &credential.MemorySpaceGeneration, &credential.TeamSharedSpaceID, &credential.TeamSharedSpaceGeneration)
	if err != nil {
		return nil, err
	}
	credential.Scopes, credential.EffectiveMemoryGrants = []string(scopes), []string(scopes)
	return credential, nil
}
