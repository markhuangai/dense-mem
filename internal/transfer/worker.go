package transfer

import (
	"context"
	"errors"
	"time"

	"github.com/cenkalti/backoff/v5"
	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/observability"
)

const workerLease = 2 * time.Minute

type peerPacingContextKey struct{}
type peerPacing struct{ Next time.Time }
type workerStartedContextKey struct{}

func (s *Service) Run(ctx context.Context) error {
	workerID := uuid.NewString()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	failures := 0
	var nextClaim time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if s.now().Before(nextClaim) {
				continue
			}
			job, err := s.repo.Claim(ctx, workerID, workerLease)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				failures++
				nextClaim = s.now().Add(retryDelay(failures))
				s.workerLog(ctx, Job{Attempts: failures, NextAttemptAt: &nextClaim}, "claim_unavailable", err)
				continue
			}
			failures = 0
			nextClaim = time.Time{}
			if job == nil {
				continue
			}
			s.runClaim(ctx, *job)
		}
	}
}

func (s *Service) runClaim(parent context.Context, job Job) {
	ctx, cancel := context.WithCancel(parent)
	ctx = context.WithValue(ctx, workerStartedContextKey{}, time.Now())
	pacing := &peerPacing{}
	ctx = context.WithValue(ctx, peerPacingContextKey{}, pacing)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(workerLease / 4)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := s.repo.RenewLease(ctx, job, workerLease); err != nil {
					s.workerLog(ctx, job, "lease_lost", err)
					cancel()
					return
				}
			}
		}
	}()
	s.workerLog(ctx, job, "step_started", nil)
	err := s.step(ctx, job)
	cancel()
	<-done
	if errors.Is(err, ErrLeaseLost) {
		return
	}
	cleanup, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelCleanup()
	next := s.now().Add(time.Second)
	if pacing.Next.After(next) {
		next = pacing.Next
	}
	reason := ""
	retry := false
	if err != nil {
		reason = "required_step_failed"
		if errors.Is(err, ErrStorageUnavailable) {
			reason = "storage_unavailable"
			retry = true
			next = s.now().Add(retryDelay(job.Attempts + 1))
		}
		if parent.Err() != nil || errors.Is(err, context.Canceled) {
			reason = "worker_stopped"
			retry = true
		}
		var peer *PeerFailure
		if errors.As(err, &peer) {
			reason = peer.Reason
			retry = peer.Transient
			delay := retryDelay(job.Attempts + 1)
			if peer.RetryAfter > delay {
				delay = peer.RetryAfter
			}
			next = s.now().Add(delay)
		}
		if peer != nil && peer.Waiting {
			reason = ""
			retry = false
			next = pacing.Next
		}
		if errors.Is(err, ErrDenied) {
			reason = "authorization_denied"
		}
		if errors.Is(err, ErrStale) {
			reason = "review_changed"
		}
		if errors.Is(err, ErrIntegrity) {
			reason = "integrity_failed"
		}
		if errors.Is(err, ErrProviderOutcomeUnknown) {
			reason = "provider_outcome_unknown"
			retry = false
		}
		if !job.ExpiresAt.After(next) && !DecisionRecovery(job) {
			retry = false
			reason = "authorization_expired"
		}
		job.NextAttemptAt = &next
		if peer != nil && peer.Waiting {
			s.workerLog(cleanup, job, "peer_rate_wait", nil)
		} else {
			s.workerLog(cleanup, job, reason, err)
		}
	} else {
		job.NextAttemptAt = &next
		s.workerLog(cleanup, job, "step_finished", nil)
	}
	if finishErr := s.repo.FinishAttempt(cleanup, job, &next, reason, retry); finishErr != nil {
		if !errors.Is(finishErr, ErrLeaseLost) {
			job.NextAttemptAt = nil
			s.workerLog(cleanup, job, "checkpoint_release_failed", finishErr)
		}
	} else if job.Phase == Snapshotting {
		s.workerLog(cleanup, job, "checkpoint_released", nil)
	}
}

func retryDelay(attempt int) time.Duration {
	if attempt > 16 {
		attempt = 16
	}
	policy := backoff.NewExponentialBackOff()
	policy.InitialInterval = time.Second
	policy.MaxInterval = time.Minute
	policy.Multiplier = 2
	policy.Reset()
	delay := time.Second
	for index := 0; index < attempt; index++ {
		delay = policy.NextBackOff()
	}
	if delay > time.Minute {
		return time.Minute
	}
	return delay
}

func (s *Service) sourceStatus(ctx context.Context, pairing Pairing, job Job) (*PeerStatus, error) {
	var status PeerStatus
	if _, err := s.call(ctx, pairing, job.ID, "status", struct{}{}, &status); err != nil {
		return nil, err
	}
	if status.Job.ID != job.ID || status.Job.PairingID != job.PairingID || status.Job.Review.Version != job.Review.Version {
		return nil, ErrIntegrity
	}
	status.Job.Decision = status.Decision
	status.Job.PreparedReceipt = status.PreparedReceipt
	if !status.Job.ExpiresAt.After(s.now()) && status.Job.Phase != Released && status.Job.Phase != Completed && status.Job.Phase != Aborted && !DecisionRecovery(job) {
		return nil, ErrDenied
	}
	if status.Job.Phase == Aborted {
		if err := s.checkDecision(job, status.Decision, "abort"); err != nil {
			return nil, err
		}
	} else if status.Job.Phase == Released || status.Job.Phase == Completed {
		if err := s.checkDecision(job, status.Decision, "release"); err != nil {
			return nil, err
		}
		if job.Decision == "" {
			s.event(ctx, "transfer_release_recovered", job.Actor, job.PairingID, job.ID, string(job.Phase), "durable_release", observability.String("stage", "handoff"), observability.String("outcome", "verified"), observability.String("observed_phase", string(status.Job.Phase)), observability.String("next_action", "activate_destination"))
		}
	}
	return &status, nil
}

func (s *Service) step(ctx context.Context, job Job) error {
	recovery := DecisionRecovery(job)
	if !recovery {
		if err := s.authorize(ctx, job.Actor); err != nil {
			return err
		}
	}
	if job.Direction == "source" {
		if job.Phase != Snapshotting {
			return ErrConflict
		}
		return s.repo.BuildSnapshotBatch(ctx, job)
	}
	if job.Direction != "destination" {
		return ErrConflict
	}
	pairing, err := s.repo.GetPairing(ctx, job.PairingID)
	if err != nil {
		return err
	}
	if (!recovery && pairing.Revoked) || !pairing.Verified {
		return ErrDenied
	}
	switch job.Phase {
	case AwaitingSource:
		if !job.PeerStepCompleted {
			var confirmed Job
			if _, err := s.call(ctx, *pairing, job.ID, "confirm", PeerJob(job), &confirmed); err != nil {
				return err
			}
			if err := s.repo.CheckpointPeerStep(ctx, job); err != nil {
				return err
			}
		}
		status, err := s.sourceStatus(ctx, *pairing, job)
		if err != nil {
			return err
		}
		return s.repo.SavePeerState(ctx, job, status.Job)
	case Downloading, Validating, Rebuilding, Preparing:
		manifest := job.Manifest
		localRebuild := job.Phase == Rebuilding && job.Decision != ""
		if localRebuild {
			if err := s.checkDecision(job, job.Decision, "release"); err != nil {
				return err
			}
		}
		if !localRebuild && (job.Phase != Downloading || !job.PeerStepCompleted) {
			status, err := s.sourceStatus(ctx, *pairing, job)
			if err != nil {
				return err
			}
			if status.Job.Phase == Aborted || status.Job.Phase == ReviewRequired {
				return s.repo.SavePeerState(ctx, job, status.Job)
			}
			if status.Job.Phase != Downloading && !(recovery && (status.Job.Phase == Released || status.Job.Phase == Completed)) {
				return ErrConflict
			}
			if !recovery {
				if status.Job.Manifest == nil {
					return ErrIntegrity
				}
				if err := ValidateManifest(*status.Job.Manifest, job.Review); err != nil {
					return err
				}
			}
			manifest = status.Job.Manifest
			if job.Phase == Downloading {
				if err := s.repo.CheckpointPeerStep(ctx, job); err != nil {
					return err
				}
			}
		}
		switch job.Phase {
		case Downloading:
			if manifest == nil {
				return ErrIntegrity
			}
			if job.VerifiedParts == 0 {
				if err := s.repo.CheckDestination(ctx, job); err != nil {
					return err
				}
			}
			var part Part
			payload := struct {
				SnapshotID uuid.UUID `json:"snapshot_id"`
				Ordinal    int       `json:"ordinal"`
			}{manifest.SnapshotID, job.VerifiedParts}
			if _, err := s.call(ctx, *pairing, job.ID, "part", payload, &part); err != nil {
				return err
			}
			if err := s.repo.SavePart(ctx, job, *manifest, part); err != nil {
				return err
			}
			s.partEvent(ctx, job, "transfer_part_committed", part.Ordinal, len(part.Data))
			return nil
		case Validating:
			return s.repo.ValidateStaging(ctx, job)
		case Rebuilding:
			if job.RebuildReview == nil || job.RebuildApproved != job.RebuildReview.Version || s.rebuilder == nil {
				return ErrDenied
			}
			done, err := s.rebuilder.RebuildBatch(ctx, job)
			if err != nil {
				return err
			}
			if done {
				return s.repo.FinishRebuild(ctx, job)
			}
			return nil
		case Preparing:
			fingerprint, err := s.repo.PrepareDestination(ctx, job)
			if err != nil {
				return err
			}
			if fingerprint == "" {
				return nil
			}
			receipt, err := ReceiptFor(job, fingerprint, "prepared")
			if err != nil {
				return err
			}
			identity, err := s.repo.Identity(ctx)
			if err != nil {
				return err
			}
			proof, err := Sign(identity, receipt)
			if err != nil {
				return err
			}
			return s.repo.SavePrepared(ctx, job, proof)
		}
	case AwaitingHandoff:
		if job.PreparedReceipt == "" {
			return ErrIntegrity
		}
		if !job.PeerStepCompleted || !job.ExpiresAt.After(s.now()) || pairing.Revoked {
			status, err := s.sourceStatus(ctx, *pairing, job)
			if err != nil {
				return err
			}
			if status.Job.Phase == Released || status.Job.Phase == Completed || status.Job.Phase == Aborted {
				return s.repo.SavePeerState(ctx, job, status.Job)
			}
			if status.Job.Phase == Attention || !job.ExpiresAt.After(s.now()) || pairing.Revoked {
				return nil
			}
			if err := s.repo.CheckpointPeerStep(ctx, job); err != nil {
				return err
			}
		}
		var received struct{}
		if _, err := s.call(ctx, *pairing, job.ID, "prepared", struct {
			Receipt string `json:"receipt"`
		}{job.PreparedReceipt}, &received); err != nil {
			return err
		}
		status, err := s.sourceStatus(ctx, *pairing, job)
		if err != nil {
			return err
		}
		return s.repo.SavePeerState(ctx, job, status.Job)
	case Released:
		if err := s.checkDecision(job, job.Decision, "release"); err != nil {
			return err
		}
		if err := s.repo.Activate(ctx, job, job.Decision); err != nil {
			return err
		}
		activationEvent, activationReason := "transfer_activation_committed", "new_activation"
		if job.Activated {
			activationEvent, activationReason = "transfer_activation_replayed", "saved_activation"
		}
		s.event(ctx, activationEvent, job.Actor, job.PairingID, job.ID, string(job.Phase), activationReason, observability.String("stage", "activation"), observability.String("outcome", "committed"), observability.String("next_action", "acknowledge_source"))
		var received struct{}
		if _, err := s.call(ctx, *pairing, job.ID, "acknowledge", struct {
			Decision string `json:"decision"`
		}{job.Decision}, &received); err != nil {
			return err
		}
		return s.repo.Acknowledge(ctx, job.ID, job.Decision)
	}
	return ErrConflict
}

func (s *Service) workerLog(ctx context.Context, job Job, reason string, err error) {
	if s.logger == nil {
		return
	}
	ctx = observability.WithControlOperator(ctx, observability.ControlOperatorContext{IdentityID: job.Actor.IdentityID, Class: job.Actor.Class})
	ctx = observability.WithTransferContext(ctx, observability.TransferContext{PairingID: job.PairingID, JobID: job.ID, SourceID: job.Review.Source.ID, DestinationID: job.Review.Destination.ID, Phase: string(job.Phase)})
	attrs := []observability.LogAttr{observability.String("transfer_id", job.ID.String()), observability.String("team_id", job.Review.Inventory.TeamID.String()),
		observability.String("phase", string(job.Phase)), observability.String("reason", reason), observability.String("lease_owner", job.LeaseOwner),
		{Key: "lease_generation", Value: job.LeaseGeneration}, observability.Int("verified_parts", job.VerifiedParts), {Key: "verified_bytes", Value: job.VerifiedBytes},
		observability.Int("attempt", job.Attempts+1), observability.String("expires_at", job.ExpiresAt.Format(time.RFC3339)), observability.String("job_id", job.ID.String())}
	action, outcome := "continue", "processing"
	if err != nil {
		action, outcome = "inspect_required_failure", "needs_attention"
		var peer *PeerFailure
		if errors.As(err, &peer) {
			attrs = append(attrs, observability.Int("peer_http_status", peer.Status))
			if peer.Transient {
				action, outcome = "retry_automatically", "retrying"
			}
		}
	}
	switch reason {
	case "storage_unavailable":
		action, outcome = "retry_automatically", "retrying"
	case "peer_rate_wait":
		action, outcome = "wait_for_peer_capacity", "waiting"
	case "authorization_expired":
		action = "renew_authority"
	case "authorization_denied":
		action = "restore_or_reapprove_authority"
	case "review_changed":
		action = "refresh_review"
	case "provider_outcome_unknown":
		action = "review_rebuild"
	case "checkpoint_release_failed":
		action, outcome = "reread_checkpoint", "release_failed"
	case "checkpoint_released":
		action, outcome = "continue", "released"
	}
	attrs = append(attrs, observability.String("next_action", action), observability.String("outcome", outcome))
	attrs = append(attrs, observability.String("actor_class", job.Actor.Class), observability.String("operator_identity_id", job.Actor.IdentityID.String()), observability.String("source_installation_id", job.Review.Source.ID.String()), observability.String("destination_installation_id", job.Review.Destination.ID.String()))
	attrs = append(attrs, observability.LogAttr{Key: "claimed_progress_version", Value: job.ProgressVersion})
	if job.LeaseUntil != nil {
		attrs = append(attrs, observability.String("claimed_lease_until", job.LeaseUntil.Format(time.RFC3339Nano)))
	}
	if job.NextAttemptAt != nil {
		attrs = append(attrs, observability.String("next_retry_at", job.NextAttemptAt.Format(time.RFC3339Nano)))
	}
	if started, ok := ctx.Value(workerStartedContextKey{}).(time.Time); ok {
		attrs = append(attrs, observability.Int("elapsed_ms", int(time.Since(started)/time.Millisecond)))
	}
	var failure *PeerFailure
	if errors.As(err, &failure) {
		attrs = append(attrs, observability.Int("peer_http_status", failure.Status), observability.String("peer_cause", failure.Reason), observability.Int("retry_after_ms", int(failure.RetryAfter/time.Millisecond)))
	}
	if contextual, ok := s.logger.(observability.ContextLogProvider); ok {
		if reason == "peer_rate_wait" {
			contextual.TraceContext(ctx, "transfer_worker_wait", attrs...)
			return
		}
		if err != nil {
			var peer *PeerFailure
			if errors.As(err, &peer) && peer.Transient {
				contextual.WarnContext(ctx, "transfer_worker_step", attrs...)
			} else {
				contextual.ErrorContext(ctx, "transfer_worker_step", err, attrs...)
			}
		} else {
			contextual.InfoContext(ctx, "transfer_worker_step", attrs...)
		}
		return
	}
	if err != nil {
		s.logger.Warn("transfer_worker_step", attrs...)
	} else {
		s.logger.Info("transfer_worker_step", attrs...)
	}
}

func (s *Service) partEvent(ctx context.Context, job Job, event string, ordinal, size int) {
	if s.logger == nil {
		return
	}
	snapshot := ""
	if job.Manifest != nil {
		snapshot = job.Manifest.SnapshotID.String()
	}
	attrs := []observability.LogAttr{observability.String("transfer_id", job.ID.String()), observability.String("job_id", job.ID.String()), observability.String("snapshot_id", snapshot), observability.Int("ordinal", ordinal), observability.Int("bytes", size), observability.Int("verified_prefix", job.VerifiedParts), {Key: "lease_generation", Value: job.LeaseGeneration}, observability.String("phase", string(job.Phase))}
	if logger, ok := s.logger.(observability.ContextLogProvider); ok {
		logger.InfoContext(ctx, event, attrs...)
		return
	}
	s.logger.Info(event, attrs...)
}
