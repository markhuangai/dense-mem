package postgres

import (
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func reservedStagingTx(tx *gorm.DB, exceptPairing uuid.UUID) (int64, error) {
	var used int64
	err := tx.Raw(`WITH usage AS (
		SELECT job_id,sum(bytes) AS bytes FROM (
			SELECT job_id,octet_length(ciphertext)::bigint AS bytes FROM team_transfer_fragments
			UNION ALL SELECT job_id,(octet_length(ciphertext)+octet_length(vector_ciphertext))::bigint FROM team_transfer_rebuild_documents
			UNION ALL SELECT job_id,(octet_length(document_ciphertext)+octet_length(vector_ciphertext))::bigint FROM team_transfer_rebuild_history
		) ciphertext GROUP BY job_id)
		SELECT COALESCE(sum(CASE WHEN job.pairing_id=? THEN 0
			WHEN job.phase NOT IN ('completed','aborted') THEN GREATEST(COALESCE((job.body->>'staging_reservation')::bigint,0),COALESCE(usage.bytes,0))
			ELSE COALESCE(usage.bytes,0) END),0)
		FROM team_transfer_jobs job LEFT JOIN usage ON usage.job_id=job.id`, exceptPairing).Row().Scan(&used)
	return used, err
}
