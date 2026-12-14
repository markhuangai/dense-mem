package postgres

import (
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func destinationStagingJobTx(tx *gorm.DB, pairing, team uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	err := tx.Raw(`SELECT fence.job_id FROM team_transfer_fences fence
		JOIN team_transfer_jobs job ON job.id=fence.job_id
		WHERE fence.direction='destination' AND fence.state='staging' AND fence.team_id=? AND job.pairing_id=?`, team, pairing).Row().Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, nil
	}
	return id, err
}

func reservedStagingTx(tx *gorm.DB, exceptJob uuid.UUID) (int64, error) {
	var used int64
	err := tx.Raw(`WITH usage AS (
		SELECT job_id,sum(bytes) AS bytes FROM (
			SELECT job_id,octet_length(ciphertext)::bigint AS bytes FROM team_transfer_fragments
			UNION ALL SELECT job_id,(octet_length(ciphertext)+octet_length(vector_ciphertext))::bigint FROM team_transfer_rebuild_documents
			UNION ALL SELECT job_id,(octet_length(document_ciphertext)+octet_length(vector_ciphertext))::bigint FROM team_transfer_rebuild_history
		) ciphertext GROUP BY job_id)
		SELECT COALESCE(sum(CASE WHEN job.id=? THEN 0
			WHEN job.phase NOT IN ('completed','aborted') THEN GREATEST(COALESCE((job.body->>'staging_reservation')::bigint,0),COALESCE(usage.bytes,0))
			ELSE COALESCE(usage.bytes,0) END),0)
		FROM team_transfer_jobs job LEFT JOIN usage ON usage.job_id=job.id`, exceptJob).Row().Scan(&used)
	return used, err
}
