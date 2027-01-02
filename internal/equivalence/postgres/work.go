package postgres

import (
	"github.com/lib/pq"
	"gorm.io/gorm"
)

func reconcileLostAttempts(tx *gorm.DB, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	// Admission holds the same batch lock. A lost request without a
	// report ends as unavailable usage, never as a fabricated token count.
	return tx.Exec(`UPDATE equivalence_maintenance_attempts SET reconciled_at=clock_timestamp()
 WHERE batch_id=ANY(?::uuid[]) AND reconciled_at IS NULL`, pq.Array(ids)).Error
}

func expireWork(tx *gorm.DB, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if err := reconcileLostAttempts(tx, ids); err != nil {
		return err
	}
	if err := tx.Exec(`WITH lost AS (
 SELECT b.*,item->>'id' AS evidence_id FROM equivalence_maintenance_batches b CROSS JOIN LATERAL jsonb_array_elements(b.sources) item
 WHERE b.batch_id=ANY(?::uuid[]) AND EXISTS(SELECT FROM equivalence_maintenance_attempts a WHERE NOT a.canceled_before_dispatch AND a.batch_id=b.batch_id AND (a.participants IS NULL OR item->>'id'=ANY(a.participants)))
 )
 UPDATE equivalence_maintenance_sources SET
 equivalence_status='failed',equivalence_reason='lease_lost',equivalence_batch_id=b.batch_id,
 equivalence_last_run_id=b.run_id,
 updated_at=clock_timestamp() FROM lost b WHERE
 (equivalence_maintenance_sources.team_id,equivalence_maintenance_sources.shared_space_id,equivalence_maintenance_sources.space_generation,equivalence_maintenance_sources.source_id)=(b.team_id,b.shared_space_id,b.space_generation,b.evidence_id)
 AND equivalence_maintenance_sources.source_kind='evidence' AND equivalence_maintenance_sources.eligible AND
 equivalence_maintenance_sources.equivalence_status IN ('pending','failed') AND
 CASE WHEN b.equivalence_fingerprints IS NULL THEN b.revisions->>('evidence:'||equivalence_maintenance_sources.source_id)=equivalence_maintenance_sources.revision::text
 ELSE b.equivalence_fingerprints->>('evidence:'||equivalence_maintenance_sources.source_id)=equivalence_maintenance_sources.fingerprint
 AND equivalence_maintenance_sources.fingerprint=equivalence_maintenance_sources.equivalence_fingerprint END`, pq.Array(ids)).Error; err != nil {
		return err
	}
	return nil
}
