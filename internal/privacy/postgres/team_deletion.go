package postgres

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"gorm.io/gorm"

	access "github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
)

// PurgeTeamMemoryTx runs under Access's exclusive team, space and claim
// locks. Build one union of canonical targets, then follow the same copied
// row dependencies as individual erasure. The issuer is not the writer.
func (r *Store) PurgeTeamMemoryTx(ctx context.Context, tx *gorm.DB, team uuid.UUID, beginDeletion func() error) error {
	ordered, err := validatePrivateMemoryManifestTx(ctx, tx)
	if err != nil {
		return err
	}
	tables, err := inspectPrivateMigrationSchema(tx)
	if err != nil {
		return err
	}
	if err = tx.Exec(`CREATE TEMP TABLE retiring_spaces ON COMMIT DROP AS
 SELECT team_id,id AS space_id,owner_membership_id,generation,migration_archive
 FROM memory_spaces WHERE team_id=$1`, team).Error; err != nil {
		return err
	}
	rows, err := tx.Raw(`SELECT s.id,s.generation,s.lifecycle_state,s.kind,r.space_id IS NOT NULL
   FROM memory_spaces s LEFT JOIN retiring_spaces r ON r.space_id=s.id
   WHERE s.team_id=? ORDER BY s.id`, team).Rows()
	if err != nil {
		return err
	}
	var targets []privateErasureDestination
	root := domain.MemorySpace{TeamID: team, Kind: domain.MemorySpaceTeamShared}
	for rows.Next() {
		var d privateErasureDestination
		var kind string
		if err = rows.Scan(&d.ID, &d.Generation, &d.State, &kind, &d.retiring); err != nil {
			rows.Close()
			return err
		}
		if kind == "team_shared" {
			root.ID = d.ID
		}
		targets = append(targets, d)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	if root.ID == uuid.Nil {
		// A prior Control deletion already removed the shared space. Only
		// its immutable receipt can identify the original team root.
		if err := tx.Raw(`SELECT space_id FROM retired_memory_spaces
             WHERE team_id=? AND owner_membership_id IS NULL`, team).Row().Scan(&root.ID); err != nil {
			return err
		}
	}
	actual, _, err := preparePrivateMemoryPurgeRowsTx(ctx, tx, &root, nil, ordered, tables)
	if err != nil {
		return err
	}
	if err = inventoryLocalTransferCopies(tx, team); err != nil {
		return err
	}
	// No durable changes until all local overlap and ownership checks pass.
	if err = beginDeletion(); err != nil {
		return err
	}
	if err = tx.Exec(`INSERT INTO retired_memory_spaces(team_id,space_id,owner_membership_id,generation,migration_archive)
 SELECT team_id,space_id,owner_membership_id,generation,migration_archive FROM retiring_spaces`).Error; err != nil {
		return err
	}
	if err = reconcilePriorAbsences(tx, team); err != nil {
		return err
	}
	if _, err = purgePreparedLineageTx(ctx, tx, &root, nil, targets, ordered, tables, nil, actual, nil); err != nil {
		return err
	}
	for _, name := range ordered {
		var left bool
		if err = tx.Raw("SELECT EXISTS(SELECT FROM "+pq.QuoteIdentifier(name)+` r WHERE r.team_id=?)`, team).Row().Scan(&left); err != nil {
			return err
		}
		if left {
			return fmt.Errorf("%w: residual %s", ErrPrivateMemoryManifest, name)
		}
	}
	for _, q := range []string{
		// A previous coordinated erasure has no completion receipts. Fence
		// its worker without reporting completion of that separate operation.
		`UPDATE private_memory_erasure_operations SET
      status=CASE WHEN id IN (SELECT local_operation_id FROM changed_reviews WHERE retired)
       THEN 'failed' ELSE 'completed' END,completed_at=now(),updated_at=now(),
      worker_id='',fence=fence+1,lease_until=NULL,next_attempt_at=NULL,
      last_error_code=CASE WHEN id IN (SELECT local_operation_id FROM changed_reviews WHERE retired)
       THEN 'superseded_by_team_deletion' ELSE '' END
      WHERE team_id=$1 AND status IN ('queued','processing') AND space_id IN
       (SELECT space_id FROM retired_memory_spaces WHERE team_id=$1)`,
		`DELETE FROM search_projection_generations g WHERE team_id=$1 AND NOT EXISTS
      (SELECT FROM search_documents d WHERE d.team_id=g.team_id AND d.projection_generation_id=g.projection_generation_id)`,
		`UPDATE operation_logs SET attrs='{"team_content_erased":true}',error='',message='deleted_team_event' WHERE team_id=$1`,
		`DELETE FROM memory_spaces m USING retired_memory_spaces r WHERE m.team_id=$1 AND m.id=r.space_id AND m.team_id=r.team_id`,
	} {
		if err = tx.Exec(q, team).Error; err != nil {
			return err
		}
	}
	var remaining bool
	if err = tx.Raw("SELECT EXISTS(SELECT FROM memory_spaces WHERE team_id=?)", team).Row().Scan(&remaining); err != nil {
		return err
	}
	if remaining {
		return access.ErrTeamOwnership
	}
	return nil
}

// The inventory covers every local space of this team, including sealed
// migration archives. Previously removed rows do not count as new purges.
func collectTeamPurgeRows(tx *gorm.DB, team uuid.UUID, name, key string) error {
	return tx.Exec(`INSERT INTO private_memory_purge_rows SELECT $1,`+key+`,row.space_id FROM `+pq.QuoteIdentifier(name)+` row
 JOIN retiring_spaces s ON s.team_id=row.team_id AND s.space_id=row.space_id
 WHERE row.team_id=$2 ON CONFLICT DO NOTHING`, name, team).Error
}

func scrubDeletedTeamAudit(tx *gorm.DB, team uuid.UUID) error {
	if err := tx.Exec(`UPDATE audit_log a SET before_payload=NULL,after_payload=NULL,metadata='{"private_content_erased":true}'
 WHERE a.team_id=$1 AND NOT EXISTS(SELECT FROM team_deletions d
        WHERE d.team_id=a.team_id AND d.deletion_id=a.id)`, team).Error; err != nil {
		return err
	}
	return tx.Exec(`UPDATE private_memory_migration_records m SET purged_at=now()
 WHERE m.team_id=$1 AND m.purged_at IS NULL AND m.source_table='audit_log'
 AND EXISTS(SELECT FROM audit_log a WHERE a.team_id=m.team_id AND m.destination_key=jsonb_build_array(a.id)
 AND a.metadata='{"private_content_erased":true}' AND a.before_payload IS NULL AND a.after_payload IS NULL)`, team).Error
}

// Resolve only already-proven absences while checkpoint parents still exist.
// Search projections get a purge time only when the purge removes a live row.
func reconcilePriorAbsences(tx *gorm.DB, team uuid.UUID) error {
	return tx.Exec(`UPDATE private_memory_migration_records m SET purged_at=now()
 WHERE m.team_id=$1 AND m.completed AND m.purged_at IS NULL AND (
  (m.source_table='audit_log' AND NOT EXISTS(SELECT FROM audit_log a WHERE a.id::text=m.destination_key->>0)
   AND (EXISTS(SELECT FROM migration_record_omissions b WHERE b.team_id=m.team_id AND b.record_id=m.record_id)
    OR EXISTS(SELECT FROM team_transfer_history h JOIN team_transfer_fences f USING(job_id,team_id)
    WHERE h.team_id=m.team_id AND h.source_event_id::text=m.destination_key->>0 AND h.memory_space_id=m.destination_space_id
    AND f.direction='destination' AND f.state='active')))
  OR (m.source_table='session_extraction_checkpoints' AND NOT EXISTS(SELECT FROM session_extraction_checkpoints c
   WHERE c.team_id=m.team_id AND c.space_id=m.destination_space_id AND c.submission_id::text=m.destination_key->>2 AND to_jsonb(c.window_index)=m.destination_key->3)
   AND (m.source_key->3='-1'::jsonb OR NOT EXISTS(SELECT FROM session_submissions p WHERE p.team_id=m.team_id
     AND p.space_id=m.destination_space_id AND p.submission_id::text=m.destination_key->>2 AND
     (p.intake->>'ExtractionVersion'='session_evidence_excerpts_v2'
     AND p.intake#>>'{EvidenceOnlyResume,cleared_checkpoints}' ~ '^[1-9][0-9]*$') IS NOT TRUE)))
  OR (m.source_table='remember_attempt_diagnostics' AND NOT EXISTS(SELECT FROM remember_attempt_diagnostics d WHERE d.team_id=m.team_id AND d.diagnostic_id::text=m.destination_key->>1))
  OR (m.source_table='remember_failure_artifacts' AND NOT EXISTS(SELECT FROM remember_failure_artifacts d WHERE d.team_id=m.team_id AND d.artifact_id::text=m.destination_key->>1))
  OR (m.source_table='remember_invocation_diagnostics' AND NOT EXISTS(SELECT FROM remember_invocation_diagnostics d WHERE d.team_id=m.team_id AND d.invocation_id::text=m.destination_key->>1))
  OR (m.source_table='session_submission_diagnostics' AND NOT EXISTS(SELECT FROM session_submission_diagnostics d WHERE d.team_id=m.team_id AND d.space_id=m.destination_space_id AND d.diagnostic_id::text=m.destination_key->>2))
  OR m.source_table='recall_feedback_events')`, team).Error
}

func purgeOrganizationTx(tx *gorm.DB, team uuid.UUID) error {
	// Vector exchanges are serial. Only the last admission can still report
	// usage. Discard all participants and request identities immediately.
	if err := tx.Exec(`UPDATE topic_maintenance_batches SET shared_space_id=NULL,sources='[]',revisions='{}',
   status=CASE WHEN status='running' THEN 'lost' ELSE status END,completed_at=coalesce(completed_at,now()),
   community_topic_id=NULL,limit_failure=NULL,equivalence_fingerprints=NULL,assignment_inputs=NULL,
   vector_exchanges=CASE WHEN batch_kind='topic_embedding' AND status='running' AND lease_until>clock_timestamp()
     AND vector_calls>vector_reports AND vector_exchanges->-1->>'exchange' IS NOT NULL
     AND vector_exchanges->-1->'input' IS NULL AND dense_mem_team_transfer_available(team_id)
     THEN '[{"pending":true}]'::jsonb ELSE '[]'::jsonb END
   WHERE team_id=?`, team).Error; err != nil {
		return err
	}
	if err := tx.Exec(`UPDATE historical_topic_marker_dispositions SET original_marker='{}' WHERE team_id=?`, team).Error; err != nil {
		return err
	}
	// Restrictive dependencies precede their targets. Only the draft head's
	// back-reference to its revision is deferred.
	for _, name := range []string{
		"topic_maintenance_work", "topic_maintenance_sources", "topic_maintenance_teams", "topic_maintenance_community_work",
		"topic_maintenance_markers", "topic_assignment_outcomes", "community_placement_outcomes", "evidence_equivalence_outcomes",
		"topic_embeddings", "topic_consolidation_assessments", "topic_memberships", "evidence_equivalences", "topics",
		"topic_source_dependencies", "topic_revision_dependencies", "topic_draft_envelopes",
		"topic_draft_payloads", "topic_membership_draft_payloads", "evidence_equivalence_draft_payloads", "historical_topic_override_draft_payloads",
		"topic_draft_revisions", "topic_draft_heads", "topic_record_heads", "topic_revision_payloads", "topic_membership_revision_payloads",
		"evidence_equivalence_revision_payloads", "historical_topic_override_revision_payloads", "topic_record_revisions",
		"topic_catalog_heads", "topic_publications", "historical_organization_assessments",
	} {
		table := pq.QuoteIdentifier(name)
		if err := tx.Exec("DELETE FROM "+table+" WHERE team_id=?", team).Error; err != nil {
			return fmt.Errorf("remove %s: %w", name, err)
		}
		var remains bool
		if err := tx.Raw("SELECT EXISTS(SELECT FROM "+table+" WHERE team_id=?)", team).Row().Scan(&remains); err != nil {
			return err
		}
		if remains {
			return fmt.Errorf("%w: residual %s", ErrPrivateMemoryManifest, name)
		}
	}
	return nil
}
