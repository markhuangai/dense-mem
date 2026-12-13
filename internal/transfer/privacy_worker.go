package transfer

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/observability"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
)

const privacyLease = 2 * time.Minute

func privacyScopeForJob(job Job) privacycontract.TransferPrivacyScope {
	return privacycontract.TransferPrivacyScope{JobID: job.ID, TeamID: job.Review.Inventory.TeamID}
}

type privacySync struct {
	States []PrivacyPeerState `json:"states"`
	Abort  string             `json:"abort,omitempty"`
}
type privacySyncRequest struct {
	States []PrivacyPeerState `json:"states"`
}
type privacyCopyExchange struct {
	State       PrivacyPeerState `json:"state"`
	Page        *PrivacyCopyPage `json:"page,omitempty"`
	Need        bool             `json:"need"`
	Fingerprint string           `json:"fingerprint"`
	After       string           `json:"after"`
}
type privacyCopyReply struct {
	State PrivacyPeerState `json:"state"`
	Page  *PrivacyCopyPage `json:"page,omitempty"`
}

func (s *Service) RunPrivacy(ctx context.Context) error {
	repository, err := s.privacyRepository()
	if err != nil {
		return err
	}
	worker := uuid.NewString()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			jobs, err := repository.PrivacyJobs(ctx, 10)
			if err != nil {
				s.privacyLog(ctx, PrivacyRecord{}, "discovery_failed", err)
				continue
			}
			for _, job := range jobs {
				if err := s.reconcileInvalidated(ctx, &job); err != nil {
					s.privacyLog(ctx, PrivacyRecord{Scope: privacyScopeForJob(job)}, "abort_reconciliation_failed", err)
					continue
				}
				if err := repository.EnsureStagingDisposal(ctx, job); err != nil {
					s.privacyLog(ctx, PrivacyRecord{Scope: privacyScopeForJob(job)}, "staging_inventory_failed", err)
					continue
				}
				if job.Direction == "destination" {
					callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
					err := s.discoverPrivacy(callCtx, repository, job)
					cancel()
					if err != nil {
						s.privacyLog(ctx, PrivacyRecord{Scope: privacyScopeForJob(job)}, "peer_discovery_pending", err)
					}
				}
			}
			record, err := repository.ClaimPrivacy(ctx, worker, privacyLease)
			if err != nil {
				s.privacyLog(ctx, PrivacyRecord{}, "claim_failed", err)
				continue
			}
			if record != nil {
				s.runPrivacyClaim(ctx, repository, *record)
			}
		}
	}
}

func (s *Service) privacyStates(ctx context.Context, repository PrivacyRepository, job Job) ([]PrivacyPeerState, error) {
	records, err := repository.PrivacySyncRecords(ctx, job.ID, 20)
	if err != nil {
		return nil, err
	}
	states := make([]PrivacyPeerState, 0, len(records))
	for _, record := range records {
		current, err := repository.InspectPrivacy(ctx, record.Scope.ID)
		if err != nil {
			return nil, err
		}
		states = append(states, peerPrivacy(*current))
	}
	return states, nil
}

func (s *Service) discoverPrivacy(ctx context.Context, repository PrivacyRepository, job Job) error {
	pairing, err := s.repo.GetPairing(ctx, job.PairingID)
	if err != nil {
		return err
	}
	if !pairing.Verified || pairing.Source == nil || pairing.Source.Fingerprint != job.Review.Source.Fingerprint {
		return ErrDenied
	}
	states, err := s.privacyStates(ctx, repository, job)
	if err != nil {
		return err
	}
	var reply privacySync
	if _, err := s.call(ctx, *pairing, job.ID, "privacy-sync", privacySyncRequest{States: states}, &reply); err != nil {
		return err
	}
	if len(reply.States) > 20 {
		return ErrIntegrity
	}
	if reply.Abort != "" {
		if err := s.checkDecision(job, reply.Abort, "abort"); err != nil {
			return err
		}
		if err := repository.RecoverPrivacyAbort(ctx, job, reply.Abort); err != nil {
			return err
		}
		current, err := s.repo.GetJob(ctx, job.ID)
		if err != nil {
			return err
		}
		job = *current
	}
	for _, state := range reply.States {
		if _, err := s.receivePrivacy(ctx, repository, job, state); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) runPrivacyClaim(parent context.Context, repository PrivacyRepository, claim PrivacyRecord) {
	ctx, cancel := context.WithCancel(parent)
	ctx = context.WithValue(ctx, peerPacingContextKey{}, &peerPacing{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(privacyLease / 4)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := repository.RenewPrivacy(ctx, claim, privacyLease); err != nil {
					s.privacyLog(ctx, claim, "lease_lost", err)
					cancel()
					return
				}
			}
		}
	}()
	err := s.privacyStep(ctx, repository, claim)
	cancel()
	<-done
	if errors.Is(err, ErrLeaseLost) {
		return
	}
	cleanup, finish := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
	defer finish()
	next := s.now().Add(5 * time.Second)
	reason := ""
	if err != nil {
		reason = "privacy_reconciliation_pending"
		if errors.Is(err, ErrDenied) {
			reason = "fresh_local_approval_required"
		}
		if errors.Is(err, ErrBlocked) {
			reason = "holds_or_approvals_pending"
		}
		if errors.Is(err, ErrStale) {
			reason = "privacy_review_changed"
		}
		var peer *PeerFailure
		if errors.As(err, &peer) {
			reason = peer.Reason
			if peer.RetryAfter > 5*time.Second {
				next = s.now().Add(peer.RetryAfter)
			}
		}
		s.privacyLog(cleanup, claim, reason, err)
	}
	if err := repository.FinishPrivacyAttempt(cleanup, claim, next, reason); err != nil && !errors.Is(err, ErrLeaseLost) {
		s.privacyLog(cleanup, claim, "claim_release_failed", err)
	}
}

func (s *Service) privacyStep(ctx context.Context, repository PrivacyRepository, claim PrivacyRecord) error {
	job, err := s.repo.GetJob(ctx, claim.Scope.JobID)
	if err != nil {
		return err
	}
	record, err := repository.InspectPrivacy(ctx, claim.Scope.ID)
	if err != nil {
		return err
	}
	if job.Direction == "destination" {
		pairing, err := s.repo.GetPairing(ctx, job.PairingID)
		if err != nil {
			return err
		}
		if pairing.Source == nil || !pairing.Verified || pairing.Source.Fingerprint != job.Review.Source.Fingerprint {
			return ErrDenied
		}
		var state PrivacyPeerState
		if _, err := s.call(ctx, *pairing, job.ID, "privacy-state", peerPrivacy(*record), &state); err != nil {
			return err
		}
		record, err = s.receivePrivacy(ctx, repository, *job, state)
		if err != nil {
			return err
		}
		if record.Phase == "completed" {
			return nil
		}
		if record.LocalInventory == nil || record.PeerInventory == nil {
			return ErrBlocked
		}
		if !record.PeerPageDone || !record.PeerHasCopies || record.PeerNeedsInventory != record.LocalInventory.Fingerprint {
			request := privacyCopyExchange{State: peerPrivacy(*record), Need: !record.PeerPageDone, Fingerprint: record.PeerInventory.Fingerprint, After: record.PeerPageCursor}
			if !record.PeerHasCopies || record.PeerNeedsInventory != record.LocalInventory.Fingerprint {
				if record.PeerNeedsInventory != record.LocalInventory.Fingerprint {
					return ErrStale
				}
				request.Page, err = repository.PrivacyCopyPage(ctx, record.Scope.ID, record.LocalInventory.Fingerprint, record.PeerNeedsAfter)
				if err != nil {
					return err
				}
			}
			var reply privacyCopyReply
			if _, err := s.call(ctx, *pairing, job.ID, "privacy-copy", request, &reply); err != nil {
				return err
			}
			record, err = s.receivePrivacy(ctx, repository, *job, reply.State)
			if err != nil {
				return err
			}
			if request.Need {
				if reply.Page == nil {
					return ErrIntegrity
				}
				if err := repository.SavePrivacyCopyPage(ctx, *record, *reply.Page); err != nil {
					return err
				}
			}
			return nil
		}
	}
	if record.Decision == "" {
		if !record.LocalApproved || !record.PeerApproved || !record.PeerPageDone || record.LocalInventory == nil || record.PeerInventory == nil ||
			record.LocalInventory.Held || record.PeerInventory.Held {
			return ErrBlocked
		}
		if err := s.authorize(ctx, record.LocalActor); err != nil {
			return err
		}
		identity, err := s.repo.Identity(ctx)
		if err != nil {
			return err
		}
		if record.LocalPrepared == "" {
			proof, err := privacyProof(*job, *record, "prepared")
			if err != nil {
				return err
			}
			encoded, err := Sign(identity, proof)
			if err != nil {
				return err
			}
			return repository.PreparePrivacy(ctx, *record, encoded)
		}
		if job.Direction != "destination" || record.PeerPrepared == "" {
			return nil
		}
		proof, err := privacyProof(*job, *record, "purge_decision")
		if err != nil {
			return err
		}
		proof.SourcePrepared, proof.DestinationPrepared = privacyPreparedDigests(*job, *record)
		proof.Decision = "purge"
		encoded, err := Sign(identity, proof)
		if err != nil {
			return err
		}
		return repository.DecidePrivacy(ctx, *record, encoded)
	}
	if err := ValidatePrivacyDecision(*job, *record, record.Decision); err != nil {
		return err
	}
	if !record.LocalPurged {
		if err := s.authorize(ctx, record.LocalActor); err != nil {
			return err
		}
		if record.Scope.LocalOperationID != nil {
			return repository.GrantPrivacyClaim(ctx, *record)
		}
		return repository.PurgePrivacyStaging(ctx, *record)
	}
	if record.LocalReceipt == "" {
		proof, err := privacyProof(*job, *record, "purged")
		if err != nil {
			return err
		}
		proof.Decision = Digest([]byte(record.Decision))
		proof.Result = record.LocalResult
		identity, err := s.repo.Identity(ctx)
		if err != nil {
			return err
		}
		encoded, err := Sign(identity, proof)
		if err != nil {
			return err
		}
		return repository.SavePrivacyReceipt(ctx, *record, encoded, false)
	}
	if record.PeerReceipt != "" && record.PeerPurged {
		return repository.FinalizePrivacy(ctx, *record)
	}
	return nil
}

func (s *Service) receivePrivacy(ctx context.Context, repository PrivacyRepository, job Job, state PrivacyPeerState) (*PrivacyRecord, error) {
	record, err := repository.ReceivePrivacyState(ctx, job, state)
	if err != nil {
		return nil, err
	}
	if state.Decision != "" {
		if job.Direction == "source" {
			unclaimed := *record
			unclaimed.WorkerID = ""
			if err := repository.AcceptPrivacyDecision(ctx, unclaimed, state.Decision); err != nil {
				return nil, err
			}
		} else if record.Decision != state.Decision {
			return nil, ErrDenied
		}
		record, err = repository.GetPrivacyRecord(ctx, record.Scope.ID)
		if err != nil {
			return nil, err
		}
	}
	if state.Receipt != "" {
		unclaimed := *record
		unclaimed.WorkerID = ""
		if err := repository.SavePrivacyReceipt(ctx, unclaimed, state.Receipt, true); err != nil {
			return nil, err
		}
		record, err = repository.GetPrivacyRecord(ctx, record.Scope.ID)
		if err != nil {
			return nil, err
		}
	}
	return record, nil
}

func (s *Service) HandlePrivacyPeer(ctx context.Context, pairing Pairing, message *Message) (any, bool, error) {
	if !strings.HasPrefix(message.Purpose, "privacy-") {
		return nil, false, nil
	}
	job, err := s.repo.GetJob(ctx, message.JobID)
	if err != nil {
		return nil, true, ErrDenied
	}
	if err := validatePrivacyJobPeer(*job, pairing, message); err != nil {
		return nil, true, err
	}
	if err := s.reconcileInvalidated(ctx, job); err != nil {
		return nil, true, err
	}
	repository, err := s.privacyRepository()
	if err != nil {
		return nil, true, err
	}
	switch message.Purpose {
	case "privacy-sync":
		var request privacySyncRequest
		if DecodePayload(message, &request) != nil || len(request.States) > 20 {
			return nil, true, ErrInvalid
		}
		for _, state := range request.States {
			if _, err := s.receivePrivacy(ctx, repository, *job, state); err != nil {
				return nil, true, err
			}
		}
		states, err := s.privacyStates(ctx, repository, *job)
		reply := privacySync{States: states}
		if job.Phase == Aborted {
			reply.Abort = job.Decision
		}
		return reply, true, err
	case "privacy-state":
		var state PrivacyPeerState
		if err := DecodePayload(message, &state); err != nil {
			return nil, true, err
		}
		record, err := s.receivePrivacy(ctx, repository, *job, state)
		if err != nil {
			return nil, true, err
		}
		return peerPrivacy(*record), true, nil
	case "privacy-copy":
		var request privacyCopyExchange
		if err := DecodePayload(message, &request); err != nil {
			return nil, true, err
		}
		record, err := s.receivePrivacy(ctx, repository, *job, request.State)
		if err != nil {
			return nil, true, err
		}
		if request.Page != nil {
			unclaimed := *record
			unclaimed.WorkerID = ""
			if err := repository.SavePrivacyCopyPage(ctx, unclaimed, *request.Page); err != nil {
				return nil, true, err
			}
		}
		record, err = repository.GetPrivacyRecord(ctx, record.Scope.ID)
		if err != nil {
			return nil, true, err
		}
		reply := privacyCopyReply{State: peerPrivacy(*record)}
		if request.Need {
			reply.Page, err = repository.PrivacyCopyPage(ctx, record.Scope.ID, request.Fingerprint, request.After)
			if err != nil {
				return nil, true, err
			}
		}
		return reply, true, nil
	default:
		return nil, true, ErrDenied
	}
}

func (s *Service) privacyLog(ctx context.Context, record PrivacyRecord, reason string, err error) {
	if s.logger == nil {
		return
	}
	attrs := []observability.LogAttr{observability.String("job_id", record.Scope.JobID.String()), observability.String("privacy_operation_id", record.Scope.ID.String()),
		observability.String("team_id", record.Scope.TeamID.String()), observability.String("phase", record.Phase), observability.String("reason", reason),
		observability.String("operator_class", record.LocalActor.Class), observability.String("operator_id", record.LocalActor.IdentityID.String()),
		{Key: "space_generation", Value: record.Scope.Generation}, {Key: "lease_generation", Value: record.Fence}, {Key: "local_purged", Value: record.LocalPurged}, {Key: "peer_purged", Value: record.PeerPurged}}
	if record.LocalInventory != nil {
		attrs = append(attrs, observability.String("inventory_version", record.LocalInventory.Fingerprint),
			observability.LogAttr{Key: "canonical_rows", Value: record.LocalInventory.CanonicalRows}, observability.LogAttr{Key: "copies", Value: record.LocalInventory.Copies}, observability.Bool("held", record.LocalInventory.Held))
	}
	var peer *PeerFailure
	if errors.As(err, &peer) {
		attrs = append(attrs, observability.String("peer_cause", peer.Reason), observability.Int("peer_http_status", peer.Status), observability.LogAttr{Key: "retry_after_ms", Value: peer.RetryAfter.Milliseconds()})
	}
	if logger, ok := s.logger.(observability.ContextLogProvider); ok {
		if errors.Is(err, ErrBlocked) || errors.Is(err, context.Canceled) {
			logger.TraceContext(ctx, "transfer_privacy_wait", attrs...)
			return
		}
		if peer != nil && peer.Transient || errors.Is(err, ErrDenied) || errors.Is(err, ErrStale) || errors.Is(err, ErrConflict) || errors.Is(err, ErrLeaseLost) {
			logger.WarnContext(ctx, "transfer_privacy_pending", attrs...)
			return
		}
		logger.ErrorContext(ctx, "transfer_privacy_failed", err, attrs...)
		return
	}
	s.logger.Warn("transfer_privacy_pending", attrs...)
}
