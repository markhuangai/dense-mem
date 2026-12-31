package transfer

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
)

type PrivacyOperation struct {
	ID                uuid.UUID  `json:"id"`
	JobID             uuid.UUID  `json:"job_id"`
	Kind              string     `json:"kind"`
	RetireSpace       bool       `json:"retire_space"`
	RetireCredential  bool       `json:"retire_credential"`
	LocalOperationID  *uuid.UUID `json:"local_operation_id"`
	OwnerMembershipID *uuid.UUID `json:"owner_membership_id"`
	SpaceID           *uuid.UUID `json:"space_id"`
	Generation        int64      `json:"generation"`
	LocalGeneration   int64      `json:"local_generation"`
	PeerGeneration    int64      `json:"peer_generation"`
	Phase             string     `json:"phase"`
	Version           string     `json:"version"`
	LocalApproved     bool       `json:"local_approved"`
	PeerApproved      bool       `json:"peer_approved"`
	Held              bool       `json:"held"`
	LocalHeld         bool       `json:"local_held"`
	PeerHeld          bool       `json:"peer_held"`
	LocalCopyHeld     bool       `json:"local_copy_held"`
	LocalPurged       bool       `json:"local_purged"`
	PeerPurged        bool       `json:"peer_purged"`
	CanonicalRows     int64      `json:"canonical_rows"`
	Copies            int64      `json:"copies"`
	LastReason        string     `json:"last_reason"`
	NextAttemptAt     *time.Time `json:"next_attempt_at,omitempty"`
}

type PrivacyRecord struct {
	Scope                  privacycontract.TransferPrivacyScope        `json:"scope"`
	LocalInventory         *privacycontract.TransferPrivacyInventory   `json:"local_inventory,omitempty"`
	PeerInventory          *privacycontract.TransferPrivacyInventory   `json:"peer_inventory,omitempty"`
	LocalActor             Actor                                       `json:"local_actor"`
	Version                string                                      `json:"version"`
	LocalApproved          bool                                        `json:"local_approved"`
	PeerApproved           bool                                        `json:"peer_approved"`
	PeerPageCursor         string                                      `json:"peer_page_cursor"`
	PeerPageDone           bool                                        `json:"peer_page_done"`
	PeerNeedsAfter         string                                      `json:"peer_needs_after"`
	PeerNeedsInventory     string                                      `json:"peer_needs_inventory"`
	PeerHasCopies          bool                                        `json:"peer_has_copies"`
	LocalPrepared          string                                      `json:"local_prepared"`
	PeerPrepared           string                                      `json:"peer_prepared"`
	Decision               string                                      `json:"decision"`
	LocalResult            *privacycontract.TransferPrivacyPurgeResult `json:"local_result,omitempty"`
	LocalPurged            bool                                        `json:"local_purged"`
	PeerPurged             bool                                        `json:"peer_purged"`
	LocalRetirementUpgrade bool                                        `json:"local_retirement_upgrade,omitempty"`
	LocalRetiresMember     bool                                        `json:"local_membership_retirement,omitempty"`
	LocalCopyHold          bool                                        `json:"local_copy_hold"`
	ClaimFence             int64                                       `json:"claim_fence"`
	ClaimAuthorizedUntil   *time.Time                                  `json:"claim_authorized_until,omitempty"`
	LastReason             string                                      `json:"last_reason"`
	Phase                  string                                      `json:"-"`
	LocalReceipt           string                                      `json:"-"`
	PeerReceipt            string                                      `json:"-"`
	Revision               int64                                       `json:"-"`
	WorkerID               string                                      `json:"-"`
	Fence                  int64                                       `json:"-"`
	LeaseUntil             *time.Time                                  `json:"-"`
	NextAttemptAt          *time.Time                                  `json:"-"`
}

type PrivacyDiscovery struct {
	Job        Job
	Generation int64
}

type PrivacyPeerState struct {
	Scope         privacycontract.TransferPrivacyScope      `json:"scope"`
	Inventory     *privacycontract.TransferPrivacyInventory `json:"inventory,omitempty"`
	Approved      bool                                      `json:"approved"`
	Prepared      string                                    `json:"prepared"`
	Decision      string                                    `json:"decision"`
	Receipt       string                                    `json:"receipt"`
	CopyAfter     string                                    `json:"copy_after"`
	CopyInventory string                                    `json:"copy_inventory"`
	CopyDone      bool                                      `json:"copy_done"`
}

type PrivacyCopyPage struct {
	ID          uuid.UUID `json:"id"`
	Fingerprint string    `json:"fingerprint"`
	After       string    `json:"after"`
	Keys        []string  `json:"keys"`
	Next        string    `json:"next"`
}

type PrivacyProof struct {
	Protocol             string                                      `json:"protocol"`
	Kind                 string                                      `json:"kind"`
	ID                   uuid.UUID                                   `json:"id"`
	JobID                uuid.UUID                                   `json:"job_id"`
	SourceID             uuid.UUID                                   `json:"source_id"`
	DestinationID        uuid.UUID                                   `json:"destination_id"`
	Scope                string                                      `json:"scope"`
	SourceInventory      string                                      `json:"source_inventory"`
	DestinationInventory string                                      `json:"destination_inventory"`
	ApprovalVersion      string                                      `json:"approval_version"`
	ApproverIdentityID   uuid.UUID                                   `json:"approver_identity_id"`
	ApproverClass        string                                      `json:"approver_class"`
	SourcePrepared       string                                      `json:"source_prepared,omitempty"`
	DestinationPrepared  string                                      `json:"destination_prepared,omitempty"`
	Decision             string                                      `json:"decision,omitempty"`
	Result               *privacycontract.TransferPrivacyPurgeResult `json:"result,omitempty"`
}

type PrivacyRepository interface {
	sourceInvalidationRepository
	ListPrivacyRecords(context.Context, uuid.UUID, int, int) ([]PrivacyRecord, error)
	PrivacySyncRecords(context.Context, uuid.UUID, int) ([]PrivacyRecord, error)
	GetPrivacyRecord(context.Context, uuid.UUID) (*PrivacyRecord, error)
	ClaimPrivacy(context.Context, string, time.Duration) (*PrivacyRecord, error)
	InspectPrivacy(context.Context, uuid.UUID) (*PrivacyRecord, error)
	ApprovePrivacyRecord(context.Context, Actor, uuid.UUID, string) (*PrivacyRecord, error)
	SetPrivacyCopyHold(context.Context, Actor, uuid.UUID, bool, string) (*PrivacyRecord, error)
	RenewPrivacy(context.Context, PrivacyRecord, time.Duration) error
	GrantPrivacyClaim(context.Context, PrivacyRecord) error
	ReceivePrivacyState(context.Context, Job, PrivacyPeerState) (*PrivacyRecord, error)
	PrivacyCopyPage(context.Context, uuid.UUID, string, string) (*PrivacyCopyPage, error)
	SavePrivacyCopyPage(context.Context, PrivacyRecord, PrivacyCopyPage) error
	PreparePrivacy(context.Context, PrivacyRecord, string) error
	DecidePrivacy(context.Context, PrivacyRecord, string) error
	AcceptPrivacyDecision(context.Context, PrivacyRecord, string) error
	SavePrivacyReceipt(context.Context, PrivacyRecord, string, bool) error
	PurgePrivacyStaging(context.Context, PrivacyRecord) error
	FinalizePrivacy(context.Context, PrivacyRecord) error
	FinishPrivacyAttempt(context.Context, PrivacyRecord, time.Time, time.Time, string) error
	PrivacyJobs(context.Context, int, time.Duration) ([]PrivacyDiscovery, error)
	FinishPrivacyDiscovery(context.Context, PrivacyDiscovery, time.Time, time.Time) error
	EnsureStagingDisposal(context.Context, Job) error
	RecoverPrivacyAbort(context.Context, Job, string) error
}

type sourceInvalidationRepository interface {
	SourceInvalidated(context.Context, uuid.UUID) (bool, error)
	AbortInvalidated(context.Context, Job, string) (*Job, error)
}

func privacyScope(scope privacycontract.TransferPrivacyScope) privacycontract.TransferPrivacyScope {
	scope.LocalOperationID = nil
	return scope
}

func PrivacyScopeFingerprint(scope privacycontract.TransferPrivacyScope) (string, error) {
	encoded, err := json.Marshal(privacyScope(scope))
	if err != nil {
		return "", err
	}
	return Digest(encoded), nil
}

func PrivacyReviewVersion(actor Actor, record PrivacyRecord) (string, error) {
	if record.LocalInventory == nil || record.PeerInventory == nil || !record.PeerPageDone {
		return "", ErrBlocked
	}
	encoded, err := json.Marshal(struct {
		Scope privacycontract.TransferPrivacyScope
		Actor Actor
		Local string
		Peer  string
	}{privacyScope(record.Scope), actor, record.LocalInventory.Fingerprint, record.PeerInventory.Fingerprint})
	if err != nil {
		return "", err
	}
	return Digest(encoded), nil
}

func PublicPrivacy(record PrivacyRecord) PrivacyOperation {
	// Before membership retirement, every local upgrade retired a key.
	retireKey := record.Scope.RetireSpace && record.Scope.TargetCredentialID != nil ||
		record.LocalRetirementUpgrade && !record.LocalRetiresMember
	result := PrivacyOperation{ID: record.Scope.ID, JobID: record.Scope.JobID, Kind: record.Scope.Kind, RetireSpace: record.Scope.RetireSpace || record.LocalRetirementUpgrade, RetireCredential: retireKey, LocalOperationID: record.Scope.LocalOperationID,
		OwnerMembershipID: record.Scope.OwnerMembershipID, SpaceID: record.Scope.SpaceID, Generation: record.Scope.Generation, Phase: record.Phase,
		LocalApproved: record.LocalApproved, PeerApproved: record.PeerApproved, LocalPurged: record.LocalPurged, PeerPurged: record.PeerPurged, LastReason: record.LastReason, NextAttemptAt: record.NextAttemptAt}
	if record.WorkerID == "" && record.LeaseUntil != nil && (result.NextAttemptAt == nil || record.LeaseUntil.After(*result.NextAttemptAt)) {
		result.NextAttemptAt = record.LeaseUntil
	}
	result.LocalCopyHeld = record.LocalCopyHold
	if record.LocalInventory != nil {
		result.CanonicalRows = record.LocalInventory.CanonicalRows
		result.Copies = record.LocalInventory.Copies
		result.Held = record.LocalInventory.Held
		result.LocalHeld = record.LocalInventory.Held
		result.LocalGeneration = record.LocalInventory.Generation
	}
	if record.PeerInventory != nil {
		result.Held = result.Held || record.PeerInventory.Held
		result.PeerHeld = record.PeerInventory.Held
		result.PeerGeneration = record.PeerInventory.Generation
	}
	return result
}

func ValidatePrivacyApproval(actor Actor, record PrivacyRecord, version string) error {
	if record.Phase == "completed" || record.LocalPurged {
		return ErrConflict
	}
	if actor.Reference == "" || actor.AuthorityVersion == "" {
		return ErrDenied
	}
	expected, err := PrivacyReviewVersion(actor, record)
	if err != nil {
		return err
	}
	if expected != version || version == "" {
		return ErrStale
	}
	if record.LocalInventory.Held || record.PeerInventory.Held {
		return ErrBlocked
	}
	return nil
}

func (s *Service) privacyRepository() (PrivacyRepository, error) {
	repository, ok := s.repo.(PrivacyRepository)
	if !ok {
		return nil, ErrBlocked
	}
	return repository, nil
}

func (s *Service) ListPrivacy(ctx context.Context, actor Actor, jobID uuid.UUID, limit, offset int) ([]PrivacyOperation, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	if limit == 0 {
		limit = 100
	}
	if limit < 1 || limit > 100 || offset < 0 || offset > 500000 {
		return nil, ErrInvalid
	}
	if _, err := s.repo.GetJob(ctx, jobID); err != nil {
		return nil, err
	}
	repository, err := s.privacyRepository()
	if err != nil {
		return nil, err
	}
	records, err := repository.ListPrivacyRecords(ctx, jobID, limit, offset)
	if err != nil {
		return nil, err
	}
	result := make([]PrivacyOperation, 0, len(records))
	for _, record := range records {
		result = append(result, PublicPrivacy(record))
	}
	return result, nil
}

func (s *Service) ReviewPrivacy(ctx context.Context, actor Actor, id uuid.UUID) (*PrivacyOperation, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	repository, err := s.privacyRepository()
	if err != nil {
		return nil, err
	}
	record, err := repository.InspectPrivacy(ctx, id)
	if err != nil {
		return nil, err
	}
	result := PublicPrivacy(*record)
	version, err := PrivacyReviewVersion(actor, *record)
	if err == ErrBlocked {
		result.Version = ""
		result.LastReason = "peer_inventory_pending"
		return &result, nil
	}
	if err != nil {
		return nil, err
	}
	result.Version = version
	return &result, nil
}

func (s *Service) ApprovePrivacy(ctx context.Context, actor Actor, id uuid.UUID, version string) (*PrivacyOperation, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	repository, err := s.privacyRepository()
	if err != nil {
		return nil, err
	}
	record, err := repository.ApprovePrivacyRecord(ctx, actor, id, version)
	if err != nil {
		return nil, err
	}
	s.event(ctx, "transfer_privacy_approved", actor, uuid.Nil, record.Scope.JobID, record.Phase, record.Scope.ID.String())
	result := PublicPrivacy(*record)
	return &result, nil
}

func (s *Service) SetPrivacyHold(ctx context.Context, actor Actor, id uuid.UUID, place bool, version string) (*PrivacyOperation, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	repository, err := s.privacyRepository()
	if err != nil {
		return nil, err
	}
	record, err := repository.SetPrivacyCopyHold(ctx, actor, id, place, version)
	if err != nil {
		return nil, err
	}
	s.event(ctx, "transfer_privacy_copy_hold_changed", actor, uuid.Nil, record.Scope.JobID, record.Phase, record.Scope.ID.String())
	result := PublicPrivacy(*record)
	return &result, nil
}

func (s *Service) reconcileInvalidated(ctx context.Context, job *Job) error {
	for range 2 {
		if job.Direction != "source" || job.Phase == Released || job.Phase == Completed || job.Phase == Aborted {
			return nil
		}
		repository, ok := s.repo.(sourceInvalidationRepository)
		if !ok {
			return ErrBlocked
		}
		invalid, err := repository.SourceInvalidated(ctx, job.ID)
		if err != nil || !invalid {
			return err
		}
		receipt := ReadyReceipt{Protocol: Protocol, JobID: job.ID, SourceID: job.Review.Source.ID, DestinationID: job.Review.Destination.ID,
			TeamID: job.Review.Inventory.TeamID, ReviewVersion: job.Review.Version, Decision: "abort"}
		if job.Manifest != nil {
			receipt.SnapshotID = job.Manifest.SnapshotID
		}
		identity, err := s.repo.Identity(ctx)
		if err != nil {
			return err
		}
		proof, err := Sign(identity, receipt)
		if err != nil {
			return err
		}
		updated, err := repository.AbortInvalidated(ctx, *job, proof)
		if errors.Is(err, ErrStale) {
			s.event(ctx, "transfer_abort_proof_rejected", Actor{}, job.PairingID, job.ID, string(job.Phase), "source_state_changed")
			current, readErr := s.repo.GetJob(ctx, job.ID)
			if readErr != nil {
				return readErr
			}
			*job = *current
			continue
		}
		if err != nil {
			return err
		}
		*job = *updated
		s.event(ctx, "transfer_snapshot_privacy_invalidated", Actor{}, job.PairingID, job.ID, string(job.Phase), "signed_abort_source_stays_paused")
		return nil
	}
	return ErrStale
}

func peerPrivacy(record PrivacyRecord) PrivacyPeerState {
	var inventory *privacycontract.TransferPrivacyInventory
	if record.LocalInventory != nil {
		value := *record.LocalInventory
		value.LocalOperationID = nil
		inventory = &value
	}
	result := PrivacyPeerState{Scope: privacyScope(record.Scope), Inventory: inventory, Approved: record.LocalApproved,
		Prepared: record.LocalPrepared, Decision: record.Decision, Receipt: record.LocalReceipt, CopyAfter: record.PeerPageCursor, CopyDone: record.PeerPageDone}
	if record.PeerInventory != nil {
		result.CopyInventory = record.PeerInventory.Fingerprint
	}
	return result
}

func privacyProof(job Job, record PrivacyRecord, kind string) (PrivacyProof, error) {
	scope, err := PrivacyScopeFingerprint(record.Scope)
	if err != nil {
		return PrivacyProof{}, err
	}
	if record.LocalInventory == nil || record.PeerInventory == nil {
		return PrivacyProof{}, ErrBlocked
	}
	source, destination := record.LocalInventory.Fingerprint, record.PeerInventory.Fingerprint
	if job.Direction == "destination" {
		source, destination = destination, source
	}
	return PrivacyProof{Protocol: Protocol, Kind: kind, ID: record.Scope.ID, JobID: job.ID, SourceID: job.Review.Source.ID, DestinationID: job.Review.Destination.ID,
		Scope: scope, SourceInventory: source, DestinationInventory: destination, ApprovalVersion: record.Version, ApproverIdentityID: record.LocalActor.IdentityID, ApproverClass: record.LocalActor.Class}, nil
}

func validatePrivacyProof(job Job, record PrivacyRecord, identity Identity, encoded, kind string) (*PrivacyProof, error) {
	var proof PrivacyProof
	if Verify(identity, encoded, &proof) != nil {
		return nil, ErrDenied
	}
	expected, err := privacyProof(job, record, kind)
	if err != nil {
		return nil, err
	}
	if proof.Protocol != Protocol || proof.Kind != kind || proof.ID != expected.ID || proof.JobID != job.ID || proof.SourceID != expected.SourceID ||
		proof.DestinationID != expected.DestinationID || proof.Scope != expected.Scope {
		return nil, ErrDenied
	}
	if proof.SourceInventory != expected.SourceInventory || proof.DestinationInventory != expected.DestinationInventory {
		return nil, ErrStale
	}
	if proof.ApprovalVersion == "" || (proof.ApproverClass != "sso" && proof.ApproverClass != "token_session") {
		return nil, ErrDenied
	}
	return &proof, nil
}
