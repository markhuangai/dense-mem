package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"gorm.io/gorm"
)

func (r *store) ReceiveConfirmation(ctx context.Context, pairing transfer.Pairing, incoming transfer.Job) (*transfer.Job, error) {
	var result *transfer.Job
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		// A checkpoint release holding the job lock can also need a foreign-key lock on the pairing.
		existing, lookupErr := jobTx(tx, incoming.ID, true)
		if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
			return lookupErr
		}
		if _, err := pairingTx(tx, pairing.Request.ID, true); err != nil {
			return err
		}
		team, err := resolveChoiceTx(tx, pairing.Request.ID, incoming.Review.Choice)
		if err != nil {
			return transfer.ErrDenied
		}
		inventoryFingerprint, err := transfer.InventoryFingerprint(incoming.Review.Inventory)
		if err != nil || inventoryFingerprint != incoming.Review.Inventory.Fingerprint {
			return transfer.ErrIntegrity
		}
		scope, err := transfer.ScopeFingerprint(incoming.Review)
		if err != nil || scope != incoming.Review.ScopeFingerprint || len(incoming.Review.Version) != 64 || incoming.Review.Status == "blocked" ||
			incoming.PairingID != pairing.Request.ID || incoming.Review.PairingID != pairing.Request.ID ||
			incoming.Review.Source.Fingerprint != pairing.Source.Fingerprint || incoming.Review.Destination.Fingerprint != pairing.Request.Destination.Fingerprint ||
			team != incoming.Review.Inventory.TeamID || incoming.ID == uuid.Nil || incoming.CreatedAt.After(incoming.Review.ExpiresAt) ||
			!incoming.ExpiresAt.After(time.Now().UTC()) || incoming.ExpiresAt.After(time.Now().UTC().Add(transfer.GrantTTL)) {
			return transfer.ErrDenied
		}
		if lookupErr == nil {
			if existing.PairingID != incoming.PairingID {
				return transfer.ErrConflict
			}
			if existing.Review.Version != incoming.Review.Version {
				if existing.Phase == transfer.Released || existing.Phase == transfer.Completed || existing.Phase == transfer.Aborted || existing.Phase == transfer.AwaitingHandoff || existing.Review.Choice != incoming.Review.Choice || existing.Review.Inventory.TeamID != team {
					return transfer.ErrConflict
				}
				if existing.Manifest != nil && existing.Review.Inventory.Fingerprint != incoming.Review.Inventory.Fingerprint {
					return transfer.ErrConflict
				}
				existing.Review = incoming.Review
				existing.Phase = transfer.AwaitingSource
				existing.ExpiresAt = incoming.ExpiresAt
				if existing.Manifest != nil {
					existing.Manifest.ReviewVersion = incoming.Review.Version
				}
				if err := saveJobTx(tx, *existing); err != nil {
					return err
				}
			}
			result = existing
			return nil
		}
		job := transfer.Job{ID: incoming.ID, PairingID: pairing.Request.ID, Direction: "source", Review: incoming.Review, Actor: pairing.Actor,
			Phase: transfer.AwaitingSource, StagingReservation: incoming.Review.Inventory.SourceStagingBytes, ExpiresAt: incoming.ExpiresAt, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
		if err := insertJobTx(tx, job); err != nil {
			return err
		}
		result = &job
		return nil
	})
	return result, storageError(err)
}

func (r *store) ApprovePause(ctx context.Context, actor transfer.Actor, id uuid.UUID, version string) (*transfer.Job, error) {
	var result *transfer.Job
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := jobTx(tx, id, false)
		if err != nil {
			return err
		}
		// Drain only this team's in-flight heading work before taking the job
		// and staging locks. New heading admissions yield until pause commits.
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?::text,573))", job.Review.Inventory.TeamID.String()).Error; err != nil {
			return err
		}
		job, err = jobTx(tx, id, true)
		if err != nil {
			return err
		}
		if job.Direction != "source" || job.Phase != transfer.AwaitingSource || version != job.Review.Version {
			return transfer.ErrConflict
		}
		if !job.ExpiresAt.After(time.Now().UTC()) {
			return transfer.ErrDenied
		}
		if err := transferTx(tx, job.ID); err != nil {
			return err
		}
		if err := lockStagingCapacityTx(tx); err != nil {
			return err
		}
		reserved, err := reservedStagingTx(tx, job.ID)
		if err != nil {
			return err
		}
		if job.StagingReservation > transfer.MaxStagingBytes || reserved > transfer.MaxStagingBytes-job.StagingReservation {
			return transfer.ErrBlocked
		}
		var team uuid.UUID
		if err := tx.Raw("SELECT id FROM teams WHERE id=? AND deleted_at IS NULL AND (status='active' OR EXISTS(SELECT 1 FROM team_transfer_fences WHERE team_id=teams.id AND job_id=? AND state='paused' AND NOT invalidated)) FOR UPDATE", job.Review.Inventory.TeamID, job.ID).Row().Scan(&team); err != nil {
			return err
		}
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?::text,2813))", team.String()).Error; err != nil {
			return err
		}
		current, err := r.inspectSourceTx(tx, team)
		if err != nil {
			return err
		}
		if current.Fingerprint != job.Review.Inventory.Fingerprint || transfer.ReviewStatus(current.Findings) == "blocked" {
			job.Phase = transfer.ReviewRequired
			job.LastReason = "source_changed"
			if err := saveJobTx(tx, *job, actor); err != nil {
				return err
			}
			result = job
			return nil
		}
		// Housekeeping and inventory locks can outlive the original approval.
		if !job.ExpiresAt.After(time.Now().UTC()) {
			return transfer.ErrDenied
		}
		fenced := tx.Exec("INSERT INTO team_transfer_fences(team_id,job_id,direction,state) VALUES(?,?,'source','paused') ON CONFLICT(team_id) DO UPDATE SET job_id=EXCLUDED.job_id,direction='source',state='paused',invalidated=false,invalidation_reason='',updated_at=clock_timestamp() WHERE team_transfer_fences.state='aborted' OR (team_transfer_fences.job_id=EXCLUDED.job_id AND team_transfer_fences.state='paused' AND NOT team_transfer_fences.invalidated)", team, job.ID)
		if fenced.Error != nil {
			return fenced.Error
		}
		if fenced.RowsAffected != 1 {
			return transfer.ErrConflict
		}
		if err := tx.Exec("INSERT INTO team_transfer_copies(job_id,team_id,space_id,owner_membership_id,generation,peer_id,state) SELECT ?,team_id,id,owner_membership_id,generation,?,'staged' FROM memory_spaces WHERE team_id=? ON CONFLICT(job_id,space_id,generation) DO UPDATE SET owner_membership_id=EXCLUDED.owner_membership_id", job.ID, job.Review.Destination.ID, team).Error; err != nil {
			return err
		}
		if err := tx.Exec("UPDATE teams SET status='archived' WHERE id=?", team).Error; err != nil {
			return err
		}
		job.Actor, job.Phase = actor, transfer.Snapshotting
		if job.Manifest != nil {
			job.Phase = transfer.Downloading
		}
		if err := saveJobTx(tx, *job, actor); err != nil {
			return err
		}
		result = job
		return nil
	})
	return result, storageError(err)
}

func (r *store) Claim(ctx context.Context, worker string, duration time.Duration) (*transfer.Job, error) {
	var result *transfer.Job
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		var id uuid.UUID
		err := tx.Raw(`SELECT id FROM team_transfer_jobs WHERE
            ((direction='source' AND phase='snapshotting') OR (direction='destination' AND phase IN ('awaiting_source_approval','downloading','validating','rebuilding','preparing','awaiting_handoff','released')))
            AND (next_attempt_at IS NULL OR next_attempt_at<=clock_timestamp()) AND (lease_until IS NULL OR lease_until<clock_timestamp())
            AND pg_try_advisory_xact_lock(hashtextextended(id::text,28130004))
            ORDER BY created_at,id FOR UPDATE SKIP LOCKED LIMIT 1`).Row().Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := tx.Exec("UPDATE team_transfer_jobs SET worker_id=?,generation=generation+1,lease_until=clock_timestamp()+(?*interval '1 microsecond') WHERE id=?", worker, duration.Microseconds(), id).Error; err != nil {
			return err
		}
		result, err = jobTx(tx, id, false)
		return err
	})
	return result, storageError(err)
}

func (r *store) RenewLease(ctx context.Context, claim transfer.Job, duration time.Duration) error {
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		result := tx.Exec("UPDATE team_transfer_jobs SET lease_until=clock_timestamp()+(?*interval '1 microsecond') WHERE id=? AND worker_id=? AND generation=? AND lease_until>clock_timestamp()", duration.Microseconds(), claim.ID, claim.LeaseOwner, claim.LeaseGeneration)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return transfer.ErrLeaseLost
		}
		return nil
	}))
}

func (r *store) CheckpointPeerStep(ctx context.Context, claim transfer.Job) error {
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := checkLeaseTx(tx, claim)
		if err != nil {
			return err
		}
		if job.Direction != "destination" || job.Phase != transfer.AwaitingSource && job.Phase != transfer.Downloading && job.Phase != transfer.AwaitingHandoff {
			return transfer.ErrConflict
		}
		job.PeerStepCompleted = true
		return saveJobTx(tx, *job)
	}))
}

func (r *store) SavePeerState(ctx context.Context, claim transfer.Job, peer transfer.Job) error {
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := checkLeaseTx(tx, claim)
		if err != nil {
			return err
		}
		if peer.ID != job.ID || peer.Review.Version != job.Review.Version || peer.PairingID != job.PairingID {
			return transfer.ErrIntegrity
		}
		switch peer.Phase {
		case transfer.ReviewRequired:
			job.Phase = transfer.ReviewRequired
			job.LastReason = peer.LastReason
		case transfer.Downloading:
			if peer.Manifest == nil {
				return transfer.ErrIntegrity
			}
			if err := transfer.ValidateManifest(*peer.Manifest, job.Review); err != nil {
				return err
			}
			if job.Phase == transfer.AwaitingSource {
				job.Phase = transfer.Downloading
				job.Manifest = peer.Manifest
				if job.VerifiedParts == len(peer.Manifest.Parts) {
					job.Phase = transfer.Validating
				}
			}
		case transfer.Released, transfer.Completed:
			if job.Phase != transfer.AwaitingHandoff && job.Phase != transfer.Released {
				return transfer.ErrConflict
			}
			job.Phase = transfer.Released
			job.Decision = peer.Decision
		case transfer.Aborted:
			if job.Phase == transfer.Released || job.Phase == transfer.Completed {
				return transfer.ErrConflict
			}
			job.Phase = transfer.Aborted
			job.Decision = peer.Decision
		}
		if err := saveJobTx(tx, *job); err != nil {
			return err
		}
		if job.Phase == transfer.Aborted {
			return releaseAbortedDestinationFenceTx(tx, job.ID)
		}
		return nil
	}))
}

func (r *store) FinishAttempt(ctx context.Context, claim transfer.Job, next *time.Time, reason string, retry bool) error {
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := jobTx(tx, claim.ID, true)
		if err != nil {
			return err
		}
		if job.LeaseOwner != claim.LeaseOwner || job.LeaseGeneration != claim.LeaseGeneration {
			return transfer.ErrLeaseLost
		}
		*job = transfer.ApplyAttemptOutcome(*job, claim, reason, retry)
		if err := saveJobTx(tx, *job); err != nil {
			return err
		}
		return tx.Exec("UPDATE team_transfer_jobs SET worker_id='',lease_until=NULL,next_attempt_at=? WHERE id=? AND generation=?", next, claim.ID, claim.LeaseGeneration).Error
	}))
}

func releaseAbortedDestinationFenceTx(tx *gorm.DB, id uuid.UUID) error {
	return tx.Exec(`UPDATE team_transfer_fences fence SET state='aborted',updated_at=clock_timestamp()
		FROM team_transfer_jobs job WHERE fence.job_id=? AND fence.job_id=job.id AND fence.direction='destination'
		AND fence.state='staging' AND job.phase='aborted' AND job.decision<>''
		AND NOT EXISTS(SELECT 1 FROM team_transfer_fragments fragment WHERE fragment.job_id=job.id)
		AND NOT EXISTS(SELECT 1 FROM team_transfer_rebuild_documents document WHERE document.job_id=job.id)
		AND NOT EXISTS(SELECT 1 FROM team_transfer_rebuild_history history WHERE history.job_id=job.id)
		AND NOT EXISTS(SELECT 1 FROM team_transfer_copies copy WHERE copy.job_id=job.id AND copy.state<>'disposed')
		AND NOT EXISTS(SELECT 1 FROM team_transfer_privacy_operations intent WHERE intent.job_id=job.id AND intent.phase<>'completed')`, id).Error
}

func (r *store) Resume(ctx context.Context, actor transfer.Actor, id uuid.UUID) (*transfer.Job, error) {
	var result *transfer.Job
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := jobTx(tx, id, true)
		if err != nil {
			return err
		}
		var now time.Time
		if err := tx.Raw("SELECT clock_timestamp()").Row().Scan(&now); err != nil {
			return err
		}
		if job.Phase != transfer.Interrupted || job.Review.Version == "" || !job.ExpiresAt.After(now) && !transfer.DecisionRecovery(*job) {
			return transfer.ErrConflict
		}
		if transfer.ResumablePhase(job.Direction, job.ResumePhase) {
			if job.Direction == "source" {
				if err := checkFenceTx(tx, *job, "paused"); err != nil {
					return err
				}
			}
			job.Phase = job.ResumePhase
			job.ResumePhase = ""
			job.Attempts = 0
			job.LastReason = ""
		} else {
			return transfer.ErrConflict
		}
		if err := saveJobTx(tx, *job, actor); err != nil {
			return err
		}
		if err := tx.Exec("UPDATE team_transfer_jobs SET next_attempt_at=NULL WHERE id=?", id).Error; err != nil {
			return err
		}
		result = job
		return nil
	})
	return result, storageError(err)
}

func (r *store) Renew(ctx context.Context, actor transfer.Actor, id uuid.UUID) (*transfer.Job, error) {
	var result *transfer.Job
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := jobTx(tx, id, true)
		if err != nil {
			return err
		}
		if job.Phase == transfer.Aborted || job.Phase == transfer.Completed {
			return transfer.ErrConflict
		}
		phase := job.Phase
		if phase == transfer.Attention || phase == transfer.Interrupted {
			phase = job.ResumePhase
		}
		if job.Direction == "source" && (phase == transfer.Snapshotting || phase == transfer.Downloading || phase == transfer.AwaitingHandoff) {
			if err := checkFenceTx(tx, *job, "paused"); err != nil {
				return err
			}
		}
		pairing, err := pairingTx(tx, job.PairingID, true)
		if err != nil {
			return err
		}
		if pairing.Revoked {
			return transfer.ErrDenied
		}
		var now time.Time
		if err := tx.Raw("SELECT clock_timestamp()").Row().Scan(&now); err != nil {
			return err
		}
		job.ExpiresAt = now.Add(transfer.GrantTTL)
		if job.Phase == transfer.Attention && (job.LastReason == "authorization_expired" || job.LastReason == "authorization_denied") && transfer.ResumablePhase(job.Direction, job.ResumePhase) {
			job.Phase = transfer.Interrupted
			job.LastReason = ""
		}
		if err := saveJobTx(tx, *job, actor); err != nil {
			return err
		}
		if err := tx.Exec("UPDATE team_transfer_pairings SET expires_at=? WHERE id=?", job.ExpiresAt, job.PairingID).Error; err != nil {
			return err
		}
		result = job
		return nil
	})
	return result, storageError(err)
}

func (r *store) ApproveRebuild(ctx context.Context, actor transfer.Actor, id uuid.UUID, version string) (*transfer.Job, error) {
	if r.rebuildConfiguration == nil {
		return nil, transfer.ErrBlocked
	}
	config, err := r.rebuildConfiguration(ctx)
	if err != nil {
		return nil, err
	}
	var result *transfer.Job
	err = r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := jobTx(tx, id, true)
		if err != nil {
			return err
		}
		if job.Direction != "destination" || job.Phase != transfer.AwaitingRebuild || job.Manifest == nil || job.RebuildReview == nil || job.RebuildReview.Version != version {
			return transfer.ErrConflict
		}
		if !job.ExpiresAt.After(time.Now().UTC()) || job.RebuildReview.ProviderFingerprint != config.ProviderFingerprint || job.RebuildReview.Contract.Fingerprint != config.Contract.Fingerprint {
			return transfer.ErrStale
		}
		if err := r.checkReviewPricing(ctx, *job.RebuildReview); err != nil {
			return err
		}
		body, err := json.Marshal(job.RebuildReview)
		if err != nil {
			return err
		}
		if err := tx.Exec("INSERT INTO team_transfer_rebuild_consents(job_id,version,contract_fingerprint,provider_fingerprint,body) VALUES(?,?,?,?,?::jsonb) ON CONFLICT DO NOTHING", id, version, config.Contract.Fingerprint, config.ProviderFingerprint, string(body)).Error; err != nil {
			return err
		}
		if err := tx.Exec("UPDATE team_transfer_rebuild_documents SET state='pending',batch_id=NULL WHERE job_id=? AND state='ambiguous'", id).Error; err != nil {
			return err
		}
		job.RebuildApproved = version
		job.Phase = transfer.Rebuilding
		if err := saveJobTx(tx, *job, actor); err != nil {
			return err
		}
		result = job
		return nil
	})
	return result, storageError(err)
}

func (r *store) SavePrepared(ctx context.Context, claim transfer.Job, proof string) error {
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := checkLeaseTx(tx, claim)
		if err != nil {
			return err
		}
		if job.Phase != transfer.Preparing || proof == "" {
			return transfer.ErrConflict
		}
		job.PreparedReceipt = proof
		job.Phase = transfer.AwaitingHandoff
		return saveJobTx(tx, *job)
	}))
}

func (r *store) ReceivePrepared(ctx context.Context, id uuid.UUID, proof string) error {
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := jobTx(tx, id, true)
		if err != nil {
			return err
		}
		if job.Direction == "source" && (job.Phase == transfer.Released || job.Phase == transfer.Completed) && job.PreparedReceipt == proof {
			return nil
		}
		if job.Direction != "source" || (job.Phase != transfer.Downloading && job.Phase != transfer.AwaitingHandoff) {
			return transfer.ErrConflict
		}
		if job.PreparedReceipt != "" && job.PreparedReceipt != proof {
			return transfer.ErrIntegrity
		}
		if err := checkFenceTx(tx, *job, "paused"); err != nil {
			return err
		}
		job.PreparedReceipt = proof
		job.Phase = transfer.AwaitingHandoff
		return saveJobTx(tx, *job)
	}))
}

func (r *store) Release(ctx context.Context, actor transfer.Actor, id uuid.UUID, version, proof string) (*transfer.Job, error) {
	var result *transfer.Job
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := jobTx(tx, id, false)
		if err != nil {
			return err
		}
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?::text,573))", job.Review.Inventory.TeamID.String()).Error; err != nil {
			return err
		}
		job, err = jobTx(tx, id, true)
		if err != nil {
			return err
		}
		if job.Direction != "source" || job.Review.Version != version {
			return transfer.ErrDenied
		}
		if job.Phase == transfer.Released || job.Phase == transfer.Completed {
			result = job
			return nil
		}
		var now time.Time
		if err := tx.Raw("SELECT clock_timestamp()").Row().Scan(&now); err != nil {
			return err
		}
		if !job.ExpiresAt.After(now) {
			return transfer.ErrDenied
		}
		if job.Phase != transfer.AwaitingHandoff || job.PreparedReceipt == "" || job.Decision != "" {
			return transfer.ErrConflict
		}
		if err := transferTx(tx, id); err != nil {
			return err
		}
		var locked uuid.UUID
		if err := tx.Raw("SELECT job_id FROM team_transfer_fences WHERE job_id=? FOR UPDATE", id).Row().Scan(&locked); err != nil {
			return err
		}
		if err := checkFenceTx(tx, *job, "paused"); err != nil {
			return err
		}
		current, err := r.inspectSourceTx(tx, job.Review.Inventory.TeamID)
		if err != nil {
			return err
		}
		if current.Fingerprint != job.Review.Inventory.Fingerprint {
			return transfer.ErrStale
		}
		job.Phase = transfer.Released
		job.Decision = proof
		job.Actor = actor
		released := tx.Exec("UPDATE team_transfer_fences SET state='released',updated_at=clock_timestamp() WHERE job_id=? AND state='paused' AND NOT invalidated", id)
		if released.Error != nil {
			return released.Error
		}
		if released.RowsAffected != 1 {
			return transfer.ErrStale
		}
		if err := tx.Exec("INSERT INTO team_transfer_copies(job_id,team_id,space_id,owner_membership_id,generation,peer_id,state) SELECT ?,team_id,id,owner_membership_id,generation,?,'retained' FROM memory_spaces WHERE team_id=? ON CONFLICT(job_id,space_id,generation) DO UPDATE SET owner_membership_id=EXCLUDED.owner_membership_id", id, job.Review.Destination.ID, job.Review.Inventory.TeamID).Error; err != nil {
			return err
		}
		if err := tx.Exec("UPDATE team_transfer_copies SET state='retained' WHERE job_id=? AND state='staged'", id).Error; err != nil {
			return err
		}
		if err := saveJobTx(tx, *job, actor); err != nil {
			return err
		}
		result = job
		return nil
	})
	return result, storageError(err)
}

func validateSourceAbort(job transfer.Job, proof string) error {
	var receipt transfer.ReadyReceipt
	if transfer.Verify(job.Review.Source, proof, &receipt) != nil {
		return transfer.ErrIntegrity
	}
	if transfer.ValidateAbortReceipt(job, receipt) != nil {
		return transfer.ErrStale
	}
	return nil
}

func (r *store) Cancel(ctx context.Context, actor transfer.Actor, id uuid.UUID, proof string) (*transfer.Job, error) {
	var result *transfer.Job
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := jobTx(tx, id, false)
		if err != nil {
			return err
		}
		if job.Direction == "destination" {
			job, err = jobTx(tx, id, true)
			if err != nil {
				return err
			}
			if job.Phase == transfer.Released || job.Phase == transfer.Completed || job.Activated || job.PreparedReceipt != "" {
				return transfer.ErrConflict
			}
			job.ResumePhase = job.Phase
			job.Phase = transfer.Attention
			job.LastReason = "destination_declined"
			if err := saveJobTx(tx, *job, actor); err != nil {
				return err
			}
			result = job
			return nil
		}
		if job.Direction != "source" || job.Phase == transfer.Released || job.Phase == transfer.Completed {
			return transfer.ErrConflict
		}
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?::text,573))", job.Review.Inventory.TeamID.String()).Error; err != nil {
			return err
		}
		job, err = jobTx(tx, id, true)
		if err != nil {
			return err
		}
		if job.Phase == transfer.Released || job.Phase == transfer.Completed {
			return transfer.ErrConflict
		}
		if err := transferTx(tx, id); err != nil {
			return err
		}
		if job.Phase != transfer.Aborted {
			if err := validateSourceAbort(*job, proof); err != nil {
				return err
			}
			job.Decision = proof
			job.Phase = transfer.Aborted
			job.Actor = actor
		}
		if job.Decision == "" {
			return transfer.ErrIntegrity
		}
		job.LastReason = "source_reopened"
		if err := saveJobTx(tx, *job, actor); err != nil {
			return err
		}
		if err := tx.Exec("UPDATE team_transfer_fences SET state='aborted',updated_at=clock_timestamp() WHERE job_id=? AND state='paused'", id).Error; err != nil {
			return err
		}
		if err := tx.Exec("UPDATE teams SET status='active' WHERE id=? AND status='archived' AND EXISTS(SELECT 1 FROM team_transfer_fences WHERE job_id=? AND state='aborted')", job.Review.Inventory.TeamID, id).Error; err != nil {
			return err
		}
		result = job
		return nil
	})
	return result, storageError(err)
}

func (r *store) Acknowledge(ctx context.Context, id uuid.UUID, proof string) error {
	return storageError(r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := jobTx(tx, id, true)
		if err != nil {
			return err
		}
		if job.Decision != proof || (job.Phase != transfer.Released && job.Phase != transfer.Completed) || (job.Direction == "destination" && !job.Activated) {
			return transfer.ErrConflict
		}
		job.Phase = transfer.Completed
		return saveJobTx(tx, *job)
	}))
}

func (r *store) CheckDestination(ctx context.Context, claim transfer.Job) error {
	changed := false
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		job, err := checkLeaseTx(tx, claim)
		if err != nil {
			return err
		}
		if job.Direction != "destination" || job.Phase != transfer.Downloading {
			return transfer.ErrConflict
		}
		pairing, err := pairingTx(tx, job.PairingID, false)
		if err != nil {
			return err
		}
		if err := lockTransferReservationsTx(tx); err != nil {
			return err
		}
		fingerprint, _, findings, err := r.inspectDestinationTx(tx, job.Review.Inventory, job.Review.DestinationName, pairing.Request.Challenge)
		if err != nil {
			return err
		}
		comparisonErr := compareReservedTx(tx, job.PairingID, pairing.Request.Challenge, job.Review.Inventory.Fingerprint)
		if comparisonErr != nil && !errors.Is(comparisonErr, transfer.ErrStale) {
			return comparisonErr
		}
		identityErr := r.recheckJobMappingsTx(tx, *job, pairing.Request.Challenge)
		if identityErr != nil && !errors.Is(identityErr, transfer.ErrStale) {
			return identityErr
		}
		var invalidated bool
		if err := tx.Raw("SELECT invalidated FROM team_transfer_fences WHERE job_id=?", job.ID).Row().Scan(&invalidated); err != nil {
			return err
		}
		if invalidated || fingerprint != job.Review.DestinationFingerprint || transfer.ReviewStatus(findings) == "blocked" || comparisonErr != nil || identityErr != nil {
			job.Phase = transfer.ReviewRequired
			job.LastReason = "destination_changed"
			changed = true
			return saveJobTx(tx, *job)
		}
		return nil
	})
	if err != nil {
		return storageError(err)
	}
	if changed {
		return transfer.ErrStale
	}
	return nil
}
