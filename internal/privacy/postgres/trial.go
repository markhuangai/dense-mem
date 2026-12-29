package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"gorm.io/gorm"
)

// These relations use shared_space_id or team_id rather than the private
// manifest's space_id. Children precede parents with immediate RESTRICT FKs.
// Historical marker identities and aggregate usage are integrity records.
var trialTopicTables = []string{
	"topic_maintenance_work", "topic_maintenance_community_work", "topic_maintenance_sources",
	"topic_maintenance_markers", "topic_maintenance_teams",
	"community_placement_outcomes", "topic_assignment_outcomes", "evidence_equivalence_outcomes",
	"topic_consolidation_assessments", "topic_embeddings", "evidence_equivalences", "topic_memberships", "topics",
	"topic_draft_envelopes", "topic_draft_payloads", "topic_membership_draft_payloads",
	"historical_topic_override_draft_payloads", "evidence_equivalence_draft_payloads",
	"topic_draft_revisions", "topic_draft_heads", "topic_source_dependencies", "topic_revision_dependencies",
	"topic_revision_payloads", "topic_membership_revision_payloads", "historical_topic_override_revision_payloads",
	"evidence_equivalence_revision_payloads", "topic_record_heads", "topic_record_revisions",
	"topic_publications", "topic_catalog_heads", "historical_organization_assessments",
}

// EraseTrial is only wired to the demo worker. Revocation has already
// committed. Failure here cannot restore access or publish a partial purge.
func (r *Store) EraseTrial(ctx context.Context, id uuid.UUID) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ordered, _, err := r.preparedManifest(ctx)
	if err != nil {
		return err
	}
	err = r.rls.WithTeamTx(ctx, r.db, id.String(), func(tx *gorm.DB) error {
		// Keep the team scope for the tombstone lock (teams_self_access).
		if err := tx.Exec("SET LOCAL app.tx_mode='system'").Error; err != nil {
			return err
		}
		if err := lockErasureTeamTx(ctx, tx, id, 5*time.Second); err != nil {
			return err
		}
		var registered bool
		err := tx.Raw(`SELECT true FROM demo_trials WHERE team_id=? AND completed_at IS NULL
    AND expires_at<=clock_timestamp() FOR UPDATE`, id).Row().Scan(&registered)
		if errors.Is(err, sql.ErrNoRows) {
			var done bool
			if err := tx.Raw("SELECT EXISTS (SELECT FROM demo_trials WHERE team_id=? AND completed_at IS NOT NULL)", id).Row().Scan(&done); err != nil {
				return err
			}
			if done {
				return nil
			}
			return ErrPrivateMemoryNotFound
		}
		if err != nil {
			return err
		}
		if err := lockRevokedTrialTx(ctx, tx, id); err != nil {
			return err
		}
		if err := tx.Exec("SET CONSTRAINTS ALL DEFERRED").Error; err != nil {
			return err
		}
		if err := tx.Exec("SELECT set_config('app.demo_erasure_team',?,true)", id.String()).Error; err != nil {
			return err
		}
		if err := updateTrialTx(tx, `UPDATE demo_trials SET status='erasing',purge_xid=pg_current_xact_id()
   WHERE team_id=? AND completed_at IS NULL`, id); err != nil {
			return err
		}
		if err := recordRetryTombstonesTx(tx, &id); err != nil {
			return err
		}

		// The common ordering includes both spaces and all session projections.
		// A team predicate also catches failures recorded before space resolution.
		tables := append([]string{}, trialTopicTables...)
		tables = append(tables, ordered...)
		tables = append(tables, "search_projection_generations", "operation_logs", "oauth_authorization_codes", "oauth_grants")
		for _, name := range tables {
			if err := tx.Exec("DELETE FROM "+pq.QuoteIdentifier(name)+" WHERE team_id=?", id).Error; err != nil {
				return fmt.Errorf("erase trial %s: %w", name, err)
			}
		}
		if err := scrubTrialTx(tx, id); err != nil {
			return err
		}
		for _, name := range append(tables, "credentials") {
			var remaining bool
			if err := tx.Raw("SELECT EXISTS(SELECT FROM "+pq.QuoteIdentifier(name)+" WHERE team_id=?)", id).Row().Scan(&remaining); err != nil {
				return err
			}
			if remaining {
				return fmt.Errorf("%w: retained trial %s", ErrPrivateMemoryManifest, name)
			}
		}
		if err := tx.Exec(`INSERT INTO audit_log(id,team_id,operation,entity_type,entity_id,actor_role,correlation_id,metadata)
    VALUES (gen_random_uuid(),?,'ERASE','demo_trial',?,'demo_cleanup','demo-cleanup','{"private_content_erased":true}')`, id, id.String()).Error; err != nil {
			return err
		}
		return updateTrialTx(tx, `UPDATE demo_trials SET status='completed',completed_at=clock_timestamp(),
     attempts=attempts+1,reason='',next_check_at=NULL,purge_xid=NULL
    WHERE team_id=? AND purge_xid=pg_current_xact_id()`, id)
	})
	return privateMemoryLockTimeoutError(err)
}

func updateTrialTx(tx *gorm.DB, query string, id uuid.UUID) error {
	result := tx.Exec(query, id)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrPrivateMemoryClaimLost
	}
	return nil
}

func lockRevokedTrialTx(ctx context.Context, tx *gorm.DB, id uuid.UUID) error {
	var revoked bool
	if err := tx.Raw(`SELECT status='deleted' AND deleted_at IS NOT NULL AND NOT directory_managed
    FROM teams WHERE id=? FOR UPDATE`, id).Row().Scan(&revoked); err != nil {
		return err
	}
	if !revoked {
		return ErrPrivateMemoryNotFound
	}
	var spaces []uuid.UUID
	if err := tx.Raw("SELECT id FROM memory_spaces WHERE team_id=? ORDER BY id FOR UPDATE", id).Scan(&spaces).Error; err != nil {
		return err
	}
	if len(spaces) == 0 {
		return ErrPrivateMemoryManifest
	}
	// Hold placement and private erasure take the same advisory and space
	// locks. Read the holds in a fresh statement after all lock waits.
	for _, space := range spaces {
		if err := ensureNoPrivateMemoryLegalHoldTx(ctx, tx, space); err != nil {
			return err
		}
	}
	var blocked bool
	if err := tx.Raw(`SELECT EXISTS (SELECT FROM credentials WHERE team_id=$1 AND status='active')
    OR EXISTS (SELECT FROM team_memberships WHERE team_id=$1 AND status='active')
    OR EXISTS (SELECT FROM actor_identities WHERE team_id=$1 AND active)
    OR EXISTS (SELECT FROM private_memory_erasure_operations WHERE team_id=$1 AND status IN ('queued','processing'))
    -- Match failedPrivateMemoryOperationForRecoveryTx. A failed claim
    -- remains unresolved only while its generation is still sealed.
    OR EXISTS (SELECT FROM private_memory_erasure_operations o
      JOIN memory_spaces s ON s.team_id=o.team_id AND s.id=o.space_id AND s.kind=o.space_kind
      WHERE o.team_id=$1 AND o.status='failed' AND s.lifecycle_state='sealed'
        AND s.generation>1 AND o.target_generation=s.generation-1)
    OR EXISTS (SELECT FROM team_transfer_fences WHERE team_id=$1 AND state<>'aborted')
    OR EXISTS (SELECT FROM team_transfer_copies WHERE team_id=$1 AND (local_hold OR state<>'disposed'))
    OR EXISTS (SELECT FROM team_transfer_jobs WHERE team_id=$1 AND phase<>'aborted')
    OR EXISTS (SELECT FROM topic_maintenance_batches WHERE team_id=$1 AND status='running' AND lease_until>clock_timestamp())`, id).Row().Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return ErrPrivateMemoryOperationConflict
	}
	return nil
}

func scrubTrialTx(tx *gorm.DB, id uuid.UUID) error {
	// Preserve only numeric accounting and identities. In particular the
	// feature migration's original keys must still be verifiable after restart.
	for _, statement := range []string{
		`UPDATE topic_maintenance_batches SET sources='[]',revisions='{}',assignment_inputs=NULL,
    equivalence_fingerprints=NULL,limit_failure=NULL,vector_exchanges='[]',
    status=CASE WHEN status='running' THEN 'lost' ELSE status END WHERE team_id=?`,
		`UPDATE audit_log SET before_payload=NULL,after_payload=NULL,metadata='{"private_content_erased":true}',
    correlation_id=NULL,entity_id=CASE WHEN pg_input_is_valid(entity_id,'uuid') THEN entity_id ELSE 'erased' END WHERE team_id=?`,
		`UPDATE historical_topic_marker_dispositions SET original_marker='{}' WHERE team_id=?`,
		`UPDATE private_memory_migration_records SET purged_at=clock_timestamp() WHERE team_id=? AND purged_at IS NULL`,
		`DELETE FROM oauth_auth_requests WHERE requested_team_id=?`,
		`DELETE FROM user_portal_sessions s USING credentials c WHERE s.key_id=c.id AND c.team_id=?`,
		`DELETE FROM credentials WHERE team_id=?`,
		`UPDATE actor_identities SET display_name='' WHERE team_id=? AND kind='api_client'`,
		`UPDATE teams SET name='expired-'||id::text,description='',metadata='{}',config='{}' WHERE id=? AND status='deleted'`,
	} {
		if err := tx.Exec(statement, id).Error; err != nil {
			return err
		}
	}
	var remaining bool
	if err := tx.Raw(`SELECT EXISTS (SELECT FROM audit_log WHERE team_id=$1 AND (before_payload IS NOT NULL
      OR after_payload IS NOT NULL OR metadata<>'{"private_content_erased":true}'::jsonb OR correlation_id IS NOT NULL))
    OR EXISTS(SELECT FROM historical_topic_marker_dispositions WHERE team_id=$1 AND original_marker<>'{}'::jsonb)
    OR EXISTS(SELECT FROM private_memory_migration_records WHERE team_id=$1 AND purged_at IS NULL)
    OR EXISTS(SELECT FROM topic_maintenance_batches WHERE team_id=$1 AND (sources<>'[]'::jsonb OR revisions<>'{}'::jsonb
      OR assignment_inputs IS NOT NULL OR equivalence_fingerprints IS NOT NULL OR limit_failure IS NOT NULL OR vector_exchanges<>'[]'::jsonb))
    OR EXISTS(SELECT FROM oauth_auth_requests WHERE requested_team_id=$1)`, id).Row().Scan(&remaining); err != nil {
		return err
	}
	if remaining {
		return ErrPrivateMemoryManifest
	}
	return nil
}
