package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"gorm.io/gorm"

	access "github.com/markhuangai/dense-mem/internal/access/contract"
	audit "github.com/markhuangai/dense-mem/internal/audit/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

// TeamMemoryPurger participates in Access's transaction. The privacy adapter
// owns the dependency graph, including copies outside the original space.
type TeamMemoryPurger interface {
	PurgeTeamMemoryTx(context.Context, *gorm.DB, uuid.UUID, func() error) error
}

func (r *teamRepository) WithTeamMemoryPurger(p TeamMemoryPurger) *teamRepository {
	r.memory = p
	return r
}

func (r *teamRepository) DeleteLocal(ctx context.Context, team uuid.UUID, event audit.Entry) (int64, error) {
	if r.memory == nil || event.ProfileID == nil || *event.ProfileID != team.String() || event.EntityID != team.String() ||
		event.ActorRole != "control" || event.Operation != "DELETE" || event.EntityType != "team" {
		return 0, errors.New("invalid team deletion context")
	}
	bounded, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var retained int64
	var revoked []domain.OAuthGrantRevocation
	err := r.rls.WithTeamTx(bounded, r.db, team.String(), func(tx *gorm.DB) error {
		if err := lockDeletionTx(tx, team, false); err != nil {
			return err
		}
		if err := admitDeletionTx(tx, team); err != nil {
			return err
		}
		if err := storage.VerifyDeletionIntegrity(bounded, tx.Statement.ConnPool); err != nil {
			return err
		}
		beginDeletion := func() error {
			if err := tx.Exec(`SELECT set_config('app.team_deletion_id',?,true),set_config('app.tx_mode','team',true)`, event.ID).Error; err != nil {
				return err
			}
			// Dirty-marker triggers must see the deleted state before memory is removed.
			update := tx.Exec(`UPDATE teams SET status='deleted',deleted_at=now(),updated_at=now(),
      name='deleted-'||id::text,description='',metadata='{}',config='{}',
      directory_managed=false,directory_connector_id=NULL,directory_group_id=NULL
      WHERE id=? AND deleted_at IS NULL`, team)
			if update.Error != nil {
				return update.Error
			}
			if update.RowsAffected != 1 {
				return access.ErrTeamNotFound
			}
			if err := tx.Exec("SET LOCAL app.tx_mode='system'").Error; err != nil {
				return err
			}
			checksum, err := storage.DeletionSpaceChecksum(bounded, tx.Statement.ConnPool, team.String())
			if err != nil {
				return err
			}
			if err := tx.Exec("INSERT INTO team_deletions(team_id,deletion_id,retired_spaces_sha256) VALUES(?,?,?)", team, event.ID, checksum).Error; err != nil {
				return err
			}
			if err := tx.Exec("SET CONSTRAINTS ALL DEFERRED").Error; err != nil {
				return err
			}
			revoked, err = deleteOAuthTeamRowsTx(tx, team)
			if err != nil {
				return err
			}
			return nil
		}
		if err := r.memory.PurgeTeamMemoryTx(bounded, tx, team, beginDeletion); err != nil {
			return fmt.Errorf("purge team memory: %w", err)
		}
		if err := detachTeamAccessTx(tx, team); err != nil {
			return err
		}
		var digest string
		var proofErr error
		retained, digest, proofErr = storage.DeletionAuditProof(bounded, tx.Statement.ConnPool, team.String())
		if proofErr != nil {
			return proofErr
		}
		if digest != "" {
			metadata := map[string]any{"scope": "local", "deletion_proof_sha256": digest}
			if retained > 0 {
				metadata["retained_sealed_records"] = retained
			}
			encoded, err := json.Marshal(metadata)
			if err != nil {
				return err
			}
			event.Metadata = encoded
		}
		if err := storage.InsertAuditEntryTx(bounded, tx, event); err != nil {
			return fmt.Errorf("audit team deletion: %w", err)
		}
		if err := tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error; err != nil {
			return err
		}
		var recorded bool
		if err := tx.Raw(`SELECT EXISTS(SELECT FROM audit_log a JOIN team_deletions d ON d.team_id=a.team_id AND d.deletion_id=a.id
 WHERE d.team_id=? AND a.correlation_id=? AND a.operation='DELETE' AND a.actor_role='control' AND a.entity_type='team')`, team, event.CorrelationID).Row().Scan(&recorded); err != nil {
			return err
		}
		if !recorded {
			return errors.New("team deletion audit verification failed")
		}
		return storage.VerifyDeletionIntegrity(bounded, tx.Statement.ConnPool)
	})
	if err != nil {
		return 0, err
	}
	storage.NotifyOAuthGrantsRevoked(ctx, r.oauthRevocations, revoked)
	return retained, nil
}

// Manual assignments can provision a team without a directory binding.
// Include the provider even if its connector is currently inactive so a
// concurrent activation cannot change eligibility behind the deletion.
const deletionProviders = `SELECT c.provider_id FROM sso_directory_connectors c
 JOIN sso_directory_group_bindings b ON b.connector_id=c.id WHERE b.team_id=$1
 UNION SELECT provider_id FROM sso_group_mappings WHERE team_id=$1 AND origin='manual'`

// Lock the directory, privacy and transfer owners in their existing order.
// A fresh statement after the waits sees any committed changes at READ COMMITTED.
func lockDeletionTx(tx *gorm.DB, id uuid.UUID, offline bool) error {
	if !offline {
		if err := tx.Exec(`SELECT set_config('lock_timeout','5s',true), set_config('statement_timeout','60s',true),
    set_config('app.tx_mode','system',true)`).Error; err != nil {
			return err
		}
	}
	for _, q := range []string{
		// A mapping can move, and grants and codes can outlive the session.
		`SELECT id FROM sso_providers WHERE id IN (` + deletionProviders + `
          UNION SELECT provider_id FROM sso_sessions WHERE team_id=$1
          UNION SELECT sso_provider_id FROM oauth_grants WHERE team_id=$1 AND sso_provider_id IS NOT NULL
          UNION SELECT sso_provider_id FROM oauth_authorization_codes WHERE team_id=$1 AND sso_provider_id IS NOT NULL)
          ORDER BY id FOR NO KEY UPDATE`,
		`SELECT id FROM sso_directory_connectors WHERE provider_id IN (` + deletionProviders + `) ORDER BY id FOR UPDATE`,
		`SELECT pg_advisory_xact_lock(hashtextextended(?::text,573))`,
		`SELECT id FROM team_transfer_jobs WHERE team_id=? ORDER BY id FOR UPDATE`,
		`SELECT id FROM team_transfer_pairings WHERE id IN (SELECT pairing_id FROM team_transfer_choices WHERE team_id=?) ORDER BY id FOR UPDATE`,
	} {
		if err := tx.Exec(q, id).Error; err != nil {
			return err
		}
	}
	if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(28130002)").Error; err != nil {
		return err
	}
	if err := tx.Exec("SET LOCAL app.tx_mode='team'").Error; err != nil {
		return err
	}
	var locked uuid.UUID
	if err := tx.Raw("SELECT id FROM teams WHERE id=? AND (deleted_at IS NOT NULL)=? FOR UPDATE", id, offline).Row().Scan(&locked); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return access.ErrTeamNotFound
		}
		return err
	}
	if err := tx.Exec("SET LOCAL app.tx_mode='system'").Error; err != nil {
		return err
	}
	for _, q := range []string{
		`SELECT pg_advisory_xact_lock(hashtextextended(?::text,2813))`,
		`SELECT id FROM memory_spaces WHERE team_id=? ORDER BY id FOR UPDATE`,
		`SELECT id FROM private_memory_erasure_operations WHERE team_id=? ORDER BY id FOR UPDATE`,
		`SELECT job_id FROM team_transfer_copies WHERE team_id=? ORDER BY job_id,space_id FOR UPDATE`,
		`SELECT id FROM team_transfer_privacy_operations WHERE job_id IN (SELECT id FROM team_transfer_jobs WHERE team_id=?) ORDER BY id FOR UPDATE`,
	} {
		if err := tx.Exec(q, id).Error; err != nil {
			return err
		}
	}
	return nil
}

func admitDeletionTx(tx *gorm.DB, id uuid.UUID) error {
	var provisioned, busy bool
	err := tx.Raw(`WITH jobs AS (SELECT id,phase FROM team_transfer_jobs WHERE team_id=$1)
 SELECT EXISTS (SELECT FROM sso_directory_group_bindings b JOIN sso_directory_groups g
    ON g.id=b.group_id AND g.connector_id=b.connector_id JOIN sso_directory_connectors c ON c.id=b.connector_id
    WHERE b.team_id=$1 AND g.active AND c.status='active')
 OR EXISTS(SELECT FROM sso_group_mappings m JOIN teams t ON t.id=m.team_id
 JOIN sso_directory_connectors c ON c.provider_id=m.provider_id
 JOIN sso_directory_groups g ON g.connector_id=c.id AND m.group_id=coalesce(nullif(g.external_id,''),g.id::text)
 WHERE m.team_id=$1 AND m.origin='manual' AND m.enabled AND m.retired_at IS NULL
 AND t.status='active' AND t.deleted_at IS NULL AND g.active AND c.status='active'),
 EXISTS(SELECT FROM jobs WHERE phase NOT IN ('completed','aborted'))
 OR EXISTS(SELECT FROM team_transfer_fences WHERE team_id=$1 AND state IN ('paused','staging'))
 `, id).Row().Scan(&provisioned, &busy)
	switch {
	case err != nil:
		return err
	case provisioned:
		return access.ErrTeamProvisioned
	case busy:
		return access.ErrTeamTransferBusy
	}
	return nil
}

func detachTeamAccessTx(tx *gorm.DB, id uuid.UUID) error {
	// Employee identities are global. Only this team's memberships and
	// ownership aliases retire with its private and shared spaces.
	for _, q := range []string{
		`UPDATE sso_directory_connectors SET reconcile_version=reconcile_version+1,updated_at=now()
      WHERE provider_id IN (` + deletionProviders + `)`,
		`DELETE FROM sso_directory_group_bindings WHERE team_id=$1`,
		`DELETE FROM sso_group_mappings WHERE team_id=$1`,
		`DELETE FROM sso_sessions WHERE team_id=$1`,
		`DELETE FROM private_retirement_intents WHERE team_id=$1`,
		`DELETE FROM team_transfer_choices WHERE team_id=$1`,
		`INSERT INTO retired_team_memberships(team_id,id,actor_identity_id,human)
        SELECT m.team_id,m.id,m.actor_identity_id,a.kind='human' FROM team_memberships m
          JOIN actor_identities a ON a.id=m.actor_identity_id WHERE m.team_id=$1`,
		`INSERT INTO retired_ownership_aliases(team_id,legacy_owner_id,canonical_identity_id,membership_id)
        SELECT team_id,legacy_owner_id,canonical_identity_id,membership_id FROM ownership_aliases WHERE team_id=$1`,
	} {
		if err := tx.Exec(q, id).Error; err != nil {
			return err
		}
	}
	if err := tx.Exec("SET LOCAL app.tx_mode='team'").Error; err != nil {
		return err
	}
	for _, q := range []string{
		`DELETE FROM membership_grants WHERE membership_id IN (SELECT id FROM team_memberships WHERE team_id=$1)`,
		`DELETE FROM ownership_aliases WHERE team_id=$1`,
		`DELETE FROM credentials WHERE team_id=$1`,
		`DELETE FROM team_memberships WHERE team_id=$1`,
		`DELETE FROM actor_identities a WHERE a.team_id=$1 AND NOT EXISTS(SELECT FROM team_memberships m WHERE m.actor_identity_id=a.id)`,
		`DELETE FROM teams WHERE id=$1`,
	} {
		if err := tx.Exec(q, id).Error; err != nil {
			return err
		}
	}
	if err := tx.Exec("SET LOCAL app.tx_mode='system'").Error; err != nil {
		return err
	}
	var remaining bool
	if err := tx.Raw(`SELECT EXISTS(SELECT FROM credentials WHERE team_id=$1)
    OR EXISTS(SELECT FROM team_memberships WHERE team_id=$1)
    OR EXISTS(SELECT FROM oauth_grants WHERE team_id=$1)
 OR EXISTS(SELECT FROM actor_identities WHERE team_id=$1 AND active)
    OR EXISTS(SELECT FROM teams WHERE id=$1)`, id).Row().Scan(&remaining); err != nil {
		return err
	}
	if remaining {
		return errors.New("team retirement verification failed")
	}
	return nil
}

// PurgeDeletedTeamTx is the offline counterpart to DeleteLocal. The installer
// supplies an existing transaction and a verified immutable inventory entry.
func PurgeDeletedTeamTx(ctx context.Context, tx *gorm.DB, memory TeamMemoryPurger, team, deletion uuid.UUID, origin string) error {
	if err := lockDeletionTx(tx, team, true); err != nil {
		return err
	}
	if err := admitDeletionTx(tx, team); err != nil {
		return err
	}
	var authorized bool
	if err := tx.Raw(`SELECT dense_mem_offline_cleanup($1) AND EXISTS(
        SELECT FROM private_cleanup_inventory i JOIN teams t ON t.id=i.team_id
        WHERE i.team_id=$1 AND i.deletion_id=$2 AND i.origin=$3 AND t.status='deleted'
          AND t.deleted_at=i.deleted_at AND i.space_count=(SELECT count(*) FROM memory_spaces WHERE team_id=$1))`,
		team, deletion, origin).Row().Scan(&authorized); err != nil {
		return err
	}
	if !authorized {
		return access.ErrTeamOwnership
	}
	if err := storage.VerifyDeletionIntegrity(ctx, tx.Statement.ConnPool); err != nil {
		return err
	}
	begin := func() error {
		if origin == "legacy_upgrade" {
			if err := tx.Exec(`INSERT INTO team_deletions(team_id,deletion_id,origin,deleted_at)
             SELECT team_id,deletion_id,origin,deleted_at FROM private_cleanup_inventory WHERE team_id=?`, team).Error; err != nil {
				return err
			}
		} else if origin != "control" {
			return access.ErrTeamOwnership
		}
		if err := tx.Exec("SET CONSTRAINTS ALL DEFERRED").Error; err != nil {
			return err
		}
		_, err := deleteOAuthTeamRowsTx(tx, team)
		return err
	}
	if err := memory.PurgeTeamMemoryTx(ctx, tx, team, begin); err != nil {
		return err
	}
	if err := detachTeamAccessTx(tx, team); err != nil {
		return err
	}
	if err := tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error; err != nil {
		return err
	}
	return storage.VerifyDeletionIntegrity(ctx, tx.Statement.ConnPool)
}
