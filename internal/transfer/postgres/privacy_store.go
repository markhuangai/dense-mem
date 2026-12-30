package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"gorm.io/gorm"
)

type transferPrivacyOwner interface {
	LockTransferPrivacyTx(context.Context, *gorm.DB, privacycontract.TransferPrivacyScope) error
	InspectTransferPrivacyTx(context.Context, *gorm.DB, privacycontract.TransferPrivacyScope) (*privacycontract.TransferPrivacyInventory, error)
	QueueTransferPrivacyTx(context.Context, *gorm.DB, privacycontract.TransferPrivacyScope) (*uuid.UUID, error)
	PurgeTransferPrivacyStagingTx(context.Context, *gorm.DB, privacycontract.TransferPrivacyScope) (*privacycontract.TransferPrivacyPurgeResult, error)
	FinalizeTransferPrivacyTx(context.Context, *gorm.DB, privacycontract.TransferPrivacyScope) error
}

func (r *store) WithPrivacyOwner(owner transferPrivacyOwner) *store { r.privacyOwner = owner; return r }

const privacySelect = `SELECT id,job_id,kind,local_operation_id,owner_membership_id,space_id,generation,request_hash,
	phase,body,local_receipt,peer_receipt,revision,worker_id,fence,lease_until,next_attempt_at FROM team_transfer_privacy_operations`

type privacyScanner interface{ Scan(...any) error }

func scanPrivacy(row privacyScanner) (*transfer.PrivacyRecord, error) {
	var id, job uuid.UUID
	var kind, requestHash, phase string
	var local, owner, space *uuid.UUID
	var generation int64
	var body []byte
	result := &transfer.PrivacyRecord{}
	if err := row.Scan(&id, &job, &kind, &local, &owner, &space, &generation, &requestHash, &phase, &body, &result.LocalReceipt, &result.PeerReceipt, &result.Revision, &result.WorkerID, &result.Fence, &result.LeaseUntil, &result.NextAttemptAt); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body, result); err != nil {
		return nil, transfer.ErrIntegrity
	}
	if result.Scope.ID != id || result.Scope.JobID != job || result.Scope.Kind != kind || result.Scope.Generation != generation || result.Scope.RequestHash != requestHash ||
		!privacyUUIDEqual(result.Scope.LocalOperationID, local) || !privacyUUIDEqual(result.Scope.OwnerMembershipID, owner) || !privacyUUIDEqual(result.Scope.SpaceID, space) {
		return nil, transfer.ErrIntegrity
	}
	result.Phase = phase
	return result, nil
}

func privacyUUIDEqual(a, b *uuid.UUID) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func privacyRecordTx(tx *gorm.DB, id uuid.UUID, lock bool) (*transfer.PrivacyRecord, error) {
	query := privacySelect + " WHERE id=?"
	if lock {
		query += " FOR UPDATE"
	}
	return scanPrivacy(tx.Raw(query, id).Row())
}

func savePrivacyTx(tx *gorm.DB, record *transfer.PrivacyRecord) error {
	body, err := json.Marshal(record)
	if err != nil {
		return err
	}
	updated := tx.Exec(`UPDATE team_transfer_privacy_operations SET body=?::jsonb,phase=?,local_operation_id=?,local_receipt=?,peer_receipt=?,
		revision=revision+1,updated_at=clock_timestamp() WHERE id=? AND revision=?`, string(body), record.Phase, record.Scope.LocalOperationID, record.LocalReceipt, record.PeerReceipt, record.Scope.ID, record.Revision)
	if updated.Error != nil {
		return updated.Error
	}
	if updated.RowsAffected != 1 {
		return transfer.ErrConflict
	}
	record.Revision++
	return nil
}

func (r *store) GetPrivacyRecord(ctx context.Context, id uuid.UUID) (*transfer.PrivacyRecord, error) {
	var record *transfer.PrivacyRecord
	err := r.rls.WithSystemReadOnlyRepeatableTx(ctx, r.db, func(tx *gorm.DB) error { var err error; record, err = privacyRecordTx(tx, id, false); return err })
	return record, storageError(err)
}

func (r *store) ListPrivacyRecords(ctx context.Context, job uuid.UUID, limit, offset int) ([]transfer.PrivacyRecord, error) {
	if limit < 1 || limit > 100 || offset < 0 || offset > 500000 {
		return nil, transfer.ErrInvalid
	}
	result := []transfer.PrivacyRecord{}
	err := r.rls.WithSystemReadOnlyRepeatableTx(ctx, r.db, func(tx *gorm.DB) error {
		rows, err := tx.Raw(privacySelect+" WHERE job_id=? ORDER BY (phase='completed'),id LIMIT ? OFFSET ?", job, limit, offset).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			record, err := scanPrivacy(rows)
			if err != nil {
				return err
			}
			result = append(result, *record)
		}
		return rows.Err()
	})
	return result, storageError(err)
}

func (r *store) PrivacySyncRecords(ctx context.Context, job uuid.UUID, limit int) ([]transfer.PrivacyRecord, error) {
	if limit < 1 || limit > 20 {
		return nil, transfer.ErrInvalid
	}
	result := []transfer.PrivacyRecord{}
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		rows, err := tx.Raw(`WITH batch AS MATERIALIZED (
 SELECT id FROM team_transfer_privacy_operations WHERE job_id=? AND phase<>'completed' ORDER BY updated_at,id LIMIT ?
 ), locked AS MATERIALIZED (
 SELECT id FROM team_transfer_privacy_operations WHERE id IN (SELECT id FROM batch) AND phase<>'completed' ORDER BY id FOR UPDATE
 ) `+privacySelect+" WHERE id IN (SELECT id FROM locked) ORDER BY updated_at,id", job, limit).Rows()
		if err != nil {
			return err
		}
		for rows.Next() {
			record, err := scanPrivacy(rows)
			if err != nil {
				rows.Close()
				return err
			}
			result = append(result, *record)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, record := range result {
			if err := tx.Exec("UPDATE team_transfer_privacy_operations SET updated_at=clock_timestamp() WHERE id=?", record.Scope.ID).Error; err != nil {
				return err
			}
		}
		return nil
	})
	return result, storageError(err)
}

// A local purge can precede the first discovery pass. Its receipt still
// identifies the job for a separate staging review.
const reviewableCopy = `(copy.state<>'disposed' OR copy.disposal_receipt LIKE 'local-deletion:%')`

// Queue age stays separate from peer availability so discovery cannot repeatedly overtake a waiting claim.
const privacyReadyWork = `WITH scheduled AS (
 SELECT intent.id,intent.job_id,'operation' AS kind,COALESCE(intent.next_attempt_at,intent.created_at) AS due_at,intent.lease_until,
  intent.phase<>'completed' AS pending,
  CASE WHEN job.direction='destination' THEN 'peer:'||(job.body->'review'->'source'->>'id')
   ELSE 'operation:'||intent.id::text END AS peer_key
 FROM team_transfer_privacy_operations intent JOIN team_transfer_jobs job ON job.id=intent.job_id
 WHERE intent.phase<>'completed' OR intent.lease_until>clock_timestamp()
 UNION ALL
 SELECT poll.job_id,poll.job_id,'discovery',poll.next_attempt_at,poll.lease_until,
  ((job.direction='destination' AND job.phase NOT IN ('completed','aborted'))
   OR EXISTS(SELECT 1 FROM team_transfer_copies copy WHERE copy.job_id=job.id AND ` + reviewableCopy + `)
   OR EXISTS(SELECT 1 FROM team_transfer_privacy_operations intent WHERE intent.job_id=job.id AND intent.phase<>'completed')
   OR EXISTS(SELECT 1 FROM team_transfer_fences fence WHERE fence.job_id=job.id AND fence.state='paused' AND fence.invalidated)),
  CASE WHEN job.direction='destination' THEN 'peer:'||(job.body->'review'->'source'->>'id')
   ELSE 'discovery:'||job.id::text END
 FROM team_transfer_privacy_peer_polls poll JOIN team_transfer_jobs job ON job.id=poll.job_id
),ready AS (
 SELECT scheduled.*,row_number() OVER(PARTITION BY peer_key ORDER BY due_at NULLS FIRST,(kind='operation') DESC,id) AS priority
 FROM scheduled WHERE pending AND (due_at IS NULL OR due_at<=clock_timestamp())
  AND NOT EXISTS(SELECT 1 FROM scheduled busy WHERE busy.peer_key=scheduled.peer_key AND busy.lease_until>clock_timestamp())
) `

func (r *store) ClaimPrivacy(ctx context.Context, worker string, lease time.Duration) (*transfer.PrivacyRecord, error) {
	if worker == "" || lease <= 0 || lease > 5*time.Minute {
		return nil, transfer.ErrInvalid
	}
	var result *transfer.PrivacyRecord
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		var id uuid.UUID
		err := tx.Raw(privacyReadyWork + `SELECT intent.id FROM team_transfer_privacy_operations intent
            JOIN ready ON ready.kind='operation' AND ready.id=intent.id AND ready.priority=1
            WHERE intent.phase<>'completed' AND (intent.lease_until IS NULL OR intent.lease_until<clock_timestamp())
            ORDER BY ready.due_at NULLS FIRST,intent.id LIMIT 1 FOR UPDATE OF intent SKIP LOCKED`).Row().Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := tx.Exec(`UPDATE team_transfer_privacy_operations SET worker_id=?,fence=fence+1,lease_until=clock_timestamp()+?::interval WHERE id=?`, worker, lease.String(), id).Error; err != nil {
			return err
		}
		result, err = privacyRecordTx(tx, id, false)
		return err
	})
	return result, storageError(err)
}

func (r *store) FinishPrivacyAttempt(ctx context.Context, claim transfer.PrivacyRecord, next, peerUntil time.Time, reason string) error {
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		record, err := privacyRecordTx(tx, claim.Scope.ID, true)
		if err != nil {
			return err
		}
		if record.WorkerID != claim.WorkerID || record.Fence != claim.Fence {
			return transfer.ErrLeaseLost
		}
		record.LastReason = reason
		if err := savePrivacyTx(tx, record); err != nil {
			return err
		}
		var availableAt *time.Time
		if !peerUntil.IsZero() {
			availableAt = &peerUntil
		}
		return tx.Exec("UPDATE team_transfer_privacy_operations SET worker_id='',lease_until=?,next_attempt_at=? WHERE id=?", availableAt, next, record.Scope.ID).Error
	}))
}

func (r *store) PrivacyJobs(ctx context.Context, limit int, lease time.Duration) ([]transfer.PrivacyDiscovery, error) {
	if lease <= 0 || lease > 5*time.Minute {
		return nil, transfer.ErrInvalid
	}
	if limit < 1 || limit > 100 {
		limit = 100
	}
	jobs := []transfer.PrivacyDiscovery{}
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		var ids []uuid.UUID
		if err := tx.Exec(`INSERT INTO team_transfer_privacy_peer_polls(job_id) SELECT job.id FROM team_transfer_jobs job
			WHERE (job.direction='destination' AND job.phase NOT IN ('completed','aborted')) OR EXISTS(SELECT 1 FROM team_transfer_copies copy WHERE copy.job_id=job.id AND ` + reviewableCopy + `)
			OR EXISTS(SELECT 1 FROM team_transfer_privacy_operations intent WHERE intent.job_id=job.id AND intent.phase<>'completed')
			OR EXISTS(SELECT 1 FROM team_transfer_fences fence WHERE fence.job_id=job.id AND fence.state='paused' AND fence.invalidated) ON CONFLICT DO NOTHING`).Error; err != nil {
			return err
		}
		if err := tx.Raw(privacyReadyWork+`SELECT poll.job_id FROM team_transfer_privacy_peer_polls poll
            JOIN ready ON ready.kind='discovery' AND ready.id=poll.job_id AND ready.priority=1
            WHERE poll.lease_until IS NULL OR poll.lease_until<clock_timestamp()
            ORDER BY ready.due_at,poll.job_id LIMIT ? FOR UPDATE OF poll SKIP LOCKED`, limit).Scan(&ids).Error; err != nil {
			return err
		}
		for _, id := range ids {
			var generation int64
			if err := tx.Raw("UPDATE team_transfer_privacy_peer_polls SET generation=generation+1,lease_until=clock_timestamp()+?::interval WHERE job_id=? RETURNING generation", lease.String(), id).Row().Scan(&generation); err != nil {
				return err
			}
			job, err := jobTx(tx, id, false)
			if err != nil {
				return err
			}
			jobs = append(jobs, transfer.PrivacyDiscovery{Job: *job, Generation: generation})
		}
		return nil
	})
	return jobs, storageError(err)
}

func (r *store) FinishPrivacyDiscovery(ctx context.Context, claim transfer.PrivacyDiscovery, next, peerUntil time.Time) error {
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		var availableAt *time.Time
		if !peerUntil.IsZero() {
			availableAt = &peerUntil
		}
		result := tx.Exec(`UPDATE team_transfer_privacy_peer_polls SET next_attempt_at=?,lease_until=?
            WHERE job_id=? AND generation=? AND lease_until>clock_timestamp()`, next, availableAt, claim.Job.ID, claim.Generation)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return transfer.ErrLeaseLost
		}
		return nil
	}))
}

func (r *store) EnsureStagingDisposal(ctx context.Context, job transfer.Job) error {
	if job.Direction != "source" || (job.Phase != transfer.Aborted && job.Phase != transfer.Completed) {
		return nil
	}
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		var needed bool
		if err := tx.Raw(`SELECT (EXISTS(SELECT 1 FROM team_transfer_fragments WHERE job_id=?) OR EXISTS(SELECT 1 FROM team_transfer_rebuild_documents WHERE job_id=?) OR EXISTS(SELECT 1 FROM team_transfer_rebuild_history WHERE job_id=?) OR EXISTS(SELECT 1 FROM team_transfer_copies copy WHERE copy.job_id=? AND `+reviewableCopy+`))
			AND NOT EXISTS(SELECT 1 FROM team_transfer_privacy_operations WHERE job_id=? AND kind='staging_disposal')`, job.ID, job.ID, job.ID, job.ID, job.ID).Row().Scan(&needed); err != nil {
			return err
		}
		if !needed {
			return nil
		}
		id := uuid.New()
		record := transfer.PrivacyRecord{Scope: privacycontract.TransferPrivacyScope{ID: id, JobID: job.ID, TeamID: job.Review.Inventory.TeamID,
			Kind: privacycontract.TransferStagingDisposal, RequestHash: privacycontract.Hash("transfer-staging-disposal", job.ID.String())}}
		body, err := json.Marshal(record)
		if err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO team_transfer_privacy_operations(id,job_id,kind,generation,request_hash,phase,body)
			VALUES(?,?,'staging_disposal',0,?,'approval_required',?::jsonb) ON CONFLICT DO NOTHING`, id, job.ID, record.Scope.RequestHash, string(body)).Error
	}))
}

func (r *store) SourceInvalidated(ctx context.Context, id uuid.UUID) (bool, error) {
	var invalid bool
	err := r.rls.WithSystemReadOnlyRepeatableTx(ctx, r.db, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT EXISTS(SELECT 1 FROM team_transfer_fences fence
		JOIN team_transfer_jobs job ON job.id=fence.job_id WHERE job.id=? AND job.direction='source' AND fence.state='paused' AND fence.invalidated
		AND job.phase NOT IN ('released','completed','aborted'))`, id).Row().Scan(&invalid)
	})
	return invalid, storageError(err)
}

func (r *store) AbortInvalidated(ctx context.Context, expected transfer.Job, proof string) (*transfer.Job, error) {
	var result *transfer.Job
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := jobTx(tx, expected.ID, true)
		if err != nil {
			return err
		}
		if job.Direction != "source" || job.Review.Version != expected.Review.Version {
			return transfer.ErrDenied
		}
		if job.Phase == transfer.Released || job.Phase == transfer.Completed {
			return transfer.ErrConflict
		}
		if job.Phase == transfer.Aborted {
			result = job
			return nil
		}
		var invalid bool
		if err := tx.Raw("SELECT invalidated AND state='paused' FROM team_transfer_fences WHERE job_id=? FOR UPDATE", job.ID).Row().Scan(&invalid); err != nil {
			return err
		}
		if !invalid {
			return transfer.ErrConflict
		}
		if err := validateSourceAbort(*job, proof); err != nil {
			return err
		}
		job.Phase = transfer.Aborted
		job.Decision = proof
		job.LastReason = "snapshot_invalidated"
		if err := saveJobTx(tx, *job); err != nil {
			return err
		}
		result = job
		return nil
	})
	return result, storageError(err)
}

func (r *store) RecoverPrivacyAbort(ctx context.Context, expected transfer.Job, proof string) error {
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := jobTx(tx, expected.ID, true)
		if err != nil {
			return err
		}
		if job.Direction != "destination" || job.PairingID != expected.PairingID || job.Review.Version != expected.Review.Version {
			return transfer.ErrDenied
		}
		var receipt transfer.ReadyReceipt
		if transfer.Verify(job.Review.Source, proof, &receipt) != nil || transfer.ValidateAbortReceipt(*job, receipt) != nil {
			return transfer.ErrDenied
		}
		if job.Phase == transfer.Released || job.Phase == transfer.Completed {
			return transfer.ErrConflict
		}
		if job.Phase == transfer.Aborted {
			if job.Decision != proof {
				return transfer.ErrConflict
			}
			return releaseAbortedDestinationFenceTx(tx, job.ID)
		}
		job.Phase = transfer.Aborted
		job.Decision = proof
		job.LastReason = "source_aborted"
		if err := saveJobTx(tx, *job); err != nil {
			return err
		}
		if err := releaseAbortedDestinationFenceTx(tx, job.ID); err != nil {
			return err
		}
		return tx.Exec("UPDATE team_transfer_jobs SET worker_id='',generation=generation+1,lease_until=NULL,next_attempt_at=NULL WHERE id=?", job.ID).Error
	}))
}
