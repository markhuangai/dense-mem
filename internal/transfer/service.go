package transfer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	"github.com/markhuangai/dense-mem/internal/observability"
)

type Service struct {
	repo      Repository
	peer      Peer
	authority Authority
	rebuilder Rebuilder
	logger    observability.LogProvider
	now       func() time.Time
}

func NewService(repo Repository, peer Peer, authority Authority, rebuilder Rebuilder, logger observability.LogProvider) *Service {
	return &Service{repo: repo, peer: peer, authority: authority, rebuilder: rebuilder, logger: logger, now: func() time.Time { return time.Now().UTC() }}
}

func (s *Service) authorize(ctx context.Context, actor Actor) error {
	if actor.Reference == "" || actor.AuthorityVersion == "" || (actor.Class != "sso" && actor.Class != "token_session") || s.authority == nil {
		return ErrDenied
	}
	if err := s.authority.CheckControlAuthority(ctx, actor); err != nil {
		return ErrDenied
	}
	return nil
}

func (s *Service) PublicIdentity(ctx context.Context, actor Actor) (*Identity, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	identity, err := s.repo.Identity(ctx)
	if err != nil {
		return nil, err
	}
	return &identity.Public, nil
}

func (s *Service) Connect(ctx context.Context, actor Actor, source string) (*Pairing, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	base, err := SourceBase(source)
	if err != nil {
		return nil, err
	}
	identity, err := s.repo.Identity(ctx)
	if err != nil {
		return nil, err
	}
	challenge, err := RandomChallenge()
	if err != nil {
		return nil, err
	}
	request := PairingRequest{Protocol: Protocol, ID: uuid.New(), Destination: identity.Public, SourceBase: base, Challenge: challenge, Purpose: "preview", ExpiresAt: s.now().Add(PairingTTL)}
	pairing := Pairing{Request: request, Actor: actor, Direction: "destination", Choices: []Choice{}, ExpiresAt: s.now().Add(GrantTTL)}
	if err := s.repo.CreatePairing(ctx, pairing); err != nil {
		return nil, err
	}
	s.event(ctx, "transfer_pairing_created", actor, pairing.Request.ID, uuid.Nil, "preview", "")
	return &pairing, nil
}

func (s *Service) AllowPreview(ctx context.Context, actor Actor, request PairingRequest, teams []uuid.UUID) (*Pairing, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	if err := ValidatePairing(request, s.now()); err != nil {
		return nil, err
	}
	base, err := SourceBase(request.SourceBase)
	if err != nil || base != request.SourceBase || len(teams) > 100 {
		return nil, ErrInvalid
	}
	identity, err := s.repo.Identity(ctx)
	if err != nil {
		return nil, err
	}
	if identity.Public.ID == request.Destination.ID {
		return nil, ErrBlocked
	}
	pairing := Pairing{Request: request, Source: &identity.Public, Actor: actor, Direction: "source", Verified: true, ExpiresAt: s.now().Add(GrantTTL)}
	if err := s.repo.ApprovePairing(ctx, pairing, teams); err != nil {
		return nil, err
	}
	s.event(ctx, "transfer_preview_authorized", actor, request.ID, uuid.Nil, "preview", "")
	return s.repo.GetPairing(ctx, request.ID)
}

func (s *Service) destinationPairing(ctx context.Context, actor Actor, id uuid.UUID) (*Pairing, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	pairing, err := s.repo.GetPairing(ctx, id)
	if err != nil {
		return nil, err
	}
	if pairing.Direction != "destination" || pairing.Revoked || !pairing.ExpiresAt.After(s.now()) || !SameActor(actor, pairing.Actor) {
		return nil, ErrDenied
	}
	return pairing, nil
}

func newMessage(identity *PrivateIdentity, to uuid.UUID, pairingID, jobID uuid.UUID, purpose string, payload any, now time.Time) (Message, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return Message{}, err
	}
	return Message{Protocol: Protocol, Method: "POST", Route: Route, From: identity.Public.ID, To: to,
		PairingID: pairingID, JobID: jobID, OperationID: uuid.NewSHA1(uuid.NameSpaceOID, []byte(Protocol+":"+pairingID.String()+":"+jobID.String()+":"+purpose+":"+Digest(data))), Nonce: uuid.New(), Purpose: purpose,
		Payload: data, PayloadDigest: Digest(data), IssuedAt: now, ExpiresAt: now.Add(90 * time.Second)}, nil
}

func (s *Service) call(ctx context.Context, pairing Pairing, jobID uuid.UUID, purpose string, payload, result any) (*Identity, error) {
	var schema string
	if jobID == uuid.Nil && (purpose == "inventory" || purpose == "compare") {
		var err error
		schema, err = s.repo.Schema(ctx)
		if err != nil {
			return nil, err
		}
	}
	return s.callWithSchema(ctx, pairing, jobID, purpose, payload, result, schema)
}

func (s *Service) callWithSchema(ctx context.Context, pairing Pairing, jobID uuid.UUID, purpose string, payload, result any, schema string) (*Identity, error) {
	started := time.Now()
	pacing, _ := ctx.Value(peerPacingContextKey{}).(*peerPacing)
	if pacing != nil && pacing.Next.After(s.now()) {
		return nil, &PeerFailure{Reason: "peer_rate_wait", Transient: true, Waiting: true, RetryAfter: pacing.Next.Sub(s.now())}
	}
	identity, err := s.repo.Identity(ctx)
	if err != nil {
		return nil, err
	}
	to := uuid.Nil
	if pairing.Source != nil {
		to = pairing.Source.ID
	}
	message, err := newMessage(identity, to, pairing.Request.ID, jobID, purpose, payload, s.now())
	if err != nil {
		return nil, err
	}
	message.Schema = schema
	if jobID != uuid.Nil {
		job, err := s.repo.GetJob(ctx, jobID)
		if err != nil {
			return nil, err
		}
		message.Phase = job.Phase
		message.ReviewVersion = job.Review.Version
		message.Schema = job.Review.Inventory.Schema
		message.Selection = job.Review.Choice
		message.Rows = job.Review.Inventory.Rows
		if job.Manifest != nil {
			message.SnapshotID = job.Manifest.SnapshotID
		}
		if purpose == "part" {
			var part struct {
				SnapshotID uuid.UUID `json:"snapshot_id"`
				Ordinal    int       `json:"ordinal"`
			}
			if decodeJSON(message.Payload, &part) != nil {
				return nil, ErrInvalid
			}
			message.PartOrdinal = part.Ordinal
			message.SnapshotID = part.SnapshotID
		}
	}
	ctx = observability.WithTransferContext(ctx, observability.TransferContext{PairingID: pairing.Request.ID, JobID: jobID, OperationID: message.OperationID, SourceID: to, DestinationID: identity.Public.ID, Phase: string(message.Phase)})
	s.event(ctx, "transfer_peer_attempt", Actor{}, pairing.Request.ID, jobID, string(message.Phase), purpose)
	var envelope string
	if purpose == "hello" {
		envelope, err = Sign(identity, message)
	} else {
		if pairing.Source == nil || !pairing.Verified {
			return nil, ErrDenied
		}
		envelope, err = Seal(identity, *pairing.Source, message)
	}
	if err != nil {
		return nil, err
	}
	reply, delay, err := s.peer.Exchange(ctx, pairing.Request.SourceBase, WireRequest{PairingID: pairing.Request.ID, Envelope: envelope})
	if err != nil {
		return nil, err
	}
	if pacing != nil && delay > 0 {
		pacing.Next = s.now().Add(delay)
	}
	if reply == nil || ValidateIdentity(reply.Source) != nil || reply.Source.ID == identity.Public.ID {
		return nil, ErrDenied
	}
	if pairing.Source != nil && pairing.Source.Fingerprint != reply.Source.Fingerprint {
		return nil, ErrDenied
	}
	response, err := Open(identity, reply.Source, reply.Envelope, s.now())
	if err != nil {
		return nil, err
	}
	if response.Purpose != "reply:"+purpose || response.PairingID != pairing.Request.ID || response.JobID != jobID ||
		response.OperationID != message.OperationID || response.RequestDigest != Digest([]byte(envelope)) || response.Phase != message.Phase || response.ReviewVersion != message.ReviewVersion ||
		response.Schema != message.Schema || response.Selection != message.Selection || response.SnapshotID != message.SnapshotID || response.PartOrdinal != message.PartOrdinal || response.Rows != message.Rows {
		return nil, ErrDenied
	}
	if err := s.repo.AcceptNonce(ctx, pairing.Request.ID, response.Nonce, response.ExpiresAt); err != nil {
		return nil, err
	}
	if err := DecodePayload(response, result); err != nil {
		return nil, err
	}
	s.event(ctx, "transfer_peer_reply_verified", Actor{}, pairing.Request.ID, jobID, string(message.Phase), purpose, observability.String("operation", diagnosticPurpose(purpose)), observability.String("outcome", "verified"), observability.Int("elapsed_ms", int(time.Since(started)/time.Millisecond)))
	return &reply.Source, nil
}

func (s *Service) CheckHost(ctx context.Context, actor Actor, id uuid.UUID) (*HostCheck, error) {
	pairing, err := s.destinationPairing(ctx, actor, id)
	if err != nil {
		return nil, err
	}
	return s.checkHost(ctx, *pairing)
}

type hostChallenge struct {
	Challenge string `json:"challenge"`
	Schema    string `json:"schema,omitempty"`
}

func (s *Service) checkHost(ctx context.Context, pairing Pairing) (*HostCheck, error) {
	schema, err := s.repo.Schema(ctx)
	if err != nil {
		return nil, err
	}
	purpose := "hello"
	request := hostChallenge{Challenge: pairing.Request.Challenge}
	if pairing.Verified {
		purpose = "choices"
		request.Schema = schema
	}
	var check HostCheck
	source, err := s.call(ctx, pairing, uuid.Nil, purpose, request, &check)
	if err != nil {
		return nil, err
	}
	if ValidateIdentity(check.Identity) != nil || check.Identity.Fingerprint != source.Fingerprint {
		return nil, ErrDenied
	}
	if check.Protocol != Protocol || check.Schema != schema {
		check.Findings = append(check.Findings, Finding{Code: "schema_incompatible", Level: "blocked", Message: "The hosts use incompatible transfer schemas.", Remedy: "Install compatible Dense-Mem releases on both hosts."})
	}
	if !pairing.Verified || ReviewStatus(check.Findings) == "blocked" {
		check.Choices = []Choice{}
	}
	return &check, nil
}

func (s *Service) PinSource(ctx context.Context, actor Actor, id uuid.UUID, source Identity) (*HostCheck, error) {
	pairing, err := s.destinationPairing(ctx, actor, id)
	if err != nil {
		return nil, err
	}
	if ValidateIdentity(source) != nil || source.ID == pairing.Request.Destination.ID {
		return nil, ErrDenied
	}
	if pairing.Source != nil && pairing.Source.Fingerprint != source.Fingerprint {
		return nil, ErrDenied
	}
	candidate := *pairing
	candidate.Source, candidate.Verified = &source, true
	check, err := s.checkHost(ctx, candidate)
	if err != nil {
		return nil, err
	}
	if err := s.repo.PinSource(ctx, id, actor, source); err != nil {
		return nil, err
	}
	return check, nil
}

func (s *Service) Preview(ctx context.Context, actor Actor, id uuid.UUID, selection Selection) (*Review, error) {
	pairing, err := s.destinationPairing(ctx, actor, id)
	if err != nil {
		return nil, err
	}
	if !pairing.Verified || pairing.Source == nil || selection.Choice == "" || len(selection.Choice) > 128 || len(selection.DestinationName) > 100 {
		return nil, ErrInvalid
	}
	// A choice can outlive an upgrade on either host. Section numbers are
	// meaningful only within the schema that produced the inventory.
	schema, err := s.repo.Schema(ctx)
	if err != nil {
		return nil, err
	}
	// Bind all pages and the final recheck to one destination schema.
	previewCall := func(purpose string, payload, result any) error {
		_, err := s.callWithSchema(ctx, *pairing, uuid.Nil, purpose, payload, result, schema)
		return err
	}
	var inventory Inventory
	if err := previewCall("inventory", selection, &inventory); err != nil {
		return nil, err
	}
	fingerprint, err := InventoryFingerprint(inventory)
	if err != nil || fingerprint != inventory.Fingerprint {
		return nil, ErrIntegrity
	}
	if schema != inventory.Schema {
		s.event(ctx, "transfer_compatibility_rejected", actor, id, uuid.Nil, "preview", "schema_incompatible")
		return nil, ErrBlocked
	}
	name := selection.DestinationName
	if name == "" {
		name = inventory.TeamName
	}
	destination, mappings, findings, err := s.repo.InspectDestination(ctx, inventory, name, pairing.Request.Challenge)
	if err != nil {
		return nil, err
	}
	findings = append(findings, inventory.Findings...)
	for section := range inventory.Categories {
		checkpoint, err := s.repo.ComparisonProgress(ctx, id, inventory.Fingerprint, destination, section)
		if err != nil {
			return nil, err
		}
		findings = append(findings, checkpoint.Findings...)
		if checkpoint.Complete {
			continue
		}
		page := Comparison{Section: section, Fingerprint: inventory.Fingerprint, Cursor: checkpoint.Cursor}
		for {
			var compared Comparison
			request := struct {
				Selection Selection  `json:"selection"`
				Page      Comparison `json:"page"`
			}{selection, page}
			if err := previewCall("compare", request, &compared); err != nil {
				return nil, err
			}
			if compared.Fingerprint != inventory.Fingerprint || compared.Section != section {
				s.event(ctx, "transfer_comparison_rejected", actor, id, uuid.Nil, "preview", "source_changed")
				return nil, ErrStale
			}
			compared.Context = destination
			collisions, err := s.repo.CompareDestination(ctx, pairing.Request.Challenge, compared)
			if err != nil {
				return nil, err
			}
			findings = append(findings, collisions...)
			s.event(ctx, "transfer_comparison_page", actor, id, uuid.Nil, "preview", inventory.Categories[section].Name)
			if compared.NextCursor == "" {
				break
			}
			if compared.NextCursor == page.Cursor {
				return nil, ErrIntegrity
			}
			page.Cursor = compared.NextCursor
		}
	}
	var current Inventory
	if err := previewCall("inventory", selection, &current); err != nil {
		return nil, err
	}
	if current.Fingerprint != inventory.Fingerprint {
		s.event(ctx, "transfer_comparison_rejected", actor, id, uuid.Nil, "preview", "source_changed")
		return nil, ErrStale
	}
	currentDestination, _, _, err := s.repo.InspectDestination(ctx, current, name, pairing.Request.Challenge)
	if err != nil {
		return nil, err
	}
	if currentDestination != destination {
		s.event(ctx, "transfer_comparison_rejected", actor, id, uuid.Nil, "preview", "destination_changed")
		return nil, ErrStale
	}
	currentComparisons, err := s.repo.ReviewComparisons(ctx, id, pairing.Request.Challenge, inventory.Fingerprint)
	if err != nil {
		return nil, err
	}
	findings = append(findings, currentComparisons...)
	findings = uniqueFindings(findings)
	destinationSearch, err := s.repo.DestinationSearch(ctx, inventory)
	if err != nil {
		return nil, err
	}
	destinationStaging, err := EstimatedStagingBytes(inventory, destinationSearch.Contract, destinationSearch.RequiresRebuild)
	if err != nil {
		return nil, err
	}
	review := Review{ID: uuid.New(), PairingID: id, Choice: selection.Choice, Actor: actor, Source: *pairing.Source, Destination: pairing.Request.Destination,
		Inventory: inventory, DestinationName: name, DestinationFingerprint: destination, Mappings: mappings, Findings: findings,
		DestinationSearch: destinationSearch, DestinationStagingBytes: destinationStaging, Status: ReviewStatus(findings), ExpiresAt: s.now().Add(PreviewTTL)}
	review.ScopeFingerprint, err = ScopeFingerprint(review)
	if err != nil {
		return nil, err
	}
	review.Version, err = ReviewVersion(review)
	if err != nil {
		return nil, err
	}
	if err := s.repo.SaveReview(ctx, review); err != nil {
		return nil, err
	}
	s.event(ctx, "transfer_review_created", actor, id, uuid.Nil, "preview", review.Status)
	if review.Status == "blocked" {
		s.event(ctx, "transfer_compatibility_rejected", actor, id, uuid.Nil, "preview", "blocked")
	}
	return &review, nil
}

func uniqueFindings(findings []Finding) []Finding {
	result := []Finding{}
	seen := map[string]bool{}
	for _, finding := range findings {
		if !seen[finding.Code] {
			seen[finding.Code] = true
			result = append(result, finding)
		}
	}
	return result
}

func (s *Service) Confirm(ctx context.Context, actor Actor, confirmation Confirmation) (result *Job, resultErr error) {
	started := time.Now()
	diagnostic := rejectionDiagnostic{Name: "transfer_confirmation_rejected", Stage: "control_authority", NextAction: "authenticate_control_session"}
	defer func() { s.rejection(ctx, started, diagnostic, resultErr) }()
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	diagnostic.Admitted = true
	diagnostic.Actor = actor
	diagnostic.Stage = "confirmation"
	diagnostic.NextAction = "refresh_review"
	diagnostic.ReviewID = confirmation.ReviewID
	diagnostic.OperationID = confirmation.OperationID
	diagnostic.ObservedVersion = confirmation.Version
	diagnostic.HasAcknowledgements = true
	diagnostic.CompatibilityAccepted = confirmation.CompatibilityAccepted
	diagnostic.ScopeAccepted = confirmation.ScopeAccepted
	diagnostic.Acknowledgements = confirmation.Warnings
	if confirmation.OperationID == uuid.Nil {
		diagnostic.Reason = "operation_id_required"
		return nil, ErrInvalid
	}
	if existing, err := s.repo.ConfirmationReceipt(ctx, actor, confirmation); err != nil {
		diagnostic.Reason = "confirmation_receipt_conflict"
		return nil, err
	} else if existing != nil {
		s.event(ctx, "transfer_confirmation_replayed", actor, existing.PairingID, existing.ID, string(existing.Phase), "matching_operation")
		return existing, nil
	}
	review, err := s.repo.GetReview(ctx, confirmation.ReviewID)
	if err != nil {
		diagnostic.Reason = "review_not_current"
		return nil, err
	}
	diagnostic.PairingID = review.PairingID
	diagnostic.SourceID = review.Source.ID
	diagnostic.DestinationID = review.Destination.ID
	diagnostic.ExpectedVersion = review.Version
	diagnostic.ExpectedSchema = review.Inventory.Schema
	for _, finding := range review.Findings {
		if finding.Level == "warning" {
			diagnostic.RequiredAcknowledgements = append(diagnostic.RequiredAcknowledgements, finding.Code)
		}
	}
	if err := ValidateConfirmation(actor, *review, confirmation, s.now()); err != nil {
		diagnostic.Reason = "acknowledgements_invalid"
		if errors.Is(err, ErrStale) {
			diagnostic.Reason = "review_stale_or_expired"
		} else if errors.Is(err, ErrBlocked) {
			diagnostic.Reason = "compatibility_blocked"
		} else if !SameActor(actor, review.Actor) {
			diagnostic.Reason = "operator_mismatch"
		} else if !confirmation.ScopeAccepted || !confirmation.CompatibilityAccepted {
			diagnostic.Reason = "acceptance_missing"
		}
		return nil, err
	}
	pairing, err := s.destinationPairing(ctx, actor, review.PairingID)
	if err != nil {
		diagnostic.Reason = "pairing_authority_invalid"
		return nil, err
	}
	var current Inventory
	if _, err := s.call(ctx, *pairing, uuid.Nil, "inventory", Selection{Choice: review.Choice, DestinationName: review.DestinationName}, &current); err != nil {
		diagnostic.Reason = "source_revalidation_failed"
		return nil, err
	}
	diagnostic.ExpectedFingerprint = review.Inventory.Fingerprint
	diagnostic.ObservedFingerprint = current.Fingerprint
	diagnostic.ObservedSchema = current.Schema
	actual, err := InventoryFingerprint(current)
	diagnostic.ObservedFingerprintVerified = err == nil && actual == current.Fingerprint
	if err != nil || !diagnostic.ObservedFingerprintVerified {
		diagnostic.Reason = "source_inventory_integrity"
		return nil, ErrIntegrity
	}
	if current.Fingerprint != review.Inventory.Fingerprint || current.Schema != review.Inventory.Schema {
		diagnostic.Reason = "source_changed"
		return nil, ErrStale
	}
	fingerprint, _, findings, err := s.repo.InspectDestination(ctx, current, review.DestinationName, pairing.Request.Challenge)
	if err != nil {
		diagnostic.Reason = "destination_revalidation_failed"
		return nil, err
	}
	diagnostic.ExpectedFingerprint = review.DestinationFingerprint
	diagnostic.ObservedFingerprint = fingerprint
	diagnostic.ObservedFingerprintVerified = true
	if fingerprint != review.DestinationFingerprint || ReviewStatus(findings) == "blocked" {
		diagnostic.Reason = "destination_changed"
		return nil, ErrStale
	}
	job, err := s.repo.Confirm(ctx, actor, *review, confirmation)
	if err != nil {
		diagnostic.Reason = "confirmation_commit_rejected"
		return nil, err
	}
	s.event(ctx, "transfer_import_confirmed", actor, review.PairingID, job.ID, string(job.Phase), review.Version)
	return job, nil
}

func (s *Service) List(ctx context.Context, actor Actor, limit, offset int) ([]Job, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	if limit == 0 {
		limit = 100
	}
	if limit < 1 || limit > 100 || offset < 0 || offset > 500000 {
		return nil, ErrInvalid
	}
	return s.repo.ListJobs(ctx, limit, offset)
}

func (s *Service) Job(ctx context.Context, actor Actor, id uuid.UUID) (*Job, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	return s.repo.GetJob(ctx, id)
}

func (s *Service) History(ctx context.Context, actor Actor, id uuid.UUID, limit, offset int) ([]HistoryEntry, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	return s.repo.History(ctx, id, limit, offset)
}

func (s *Service) Review(ctx context.Context, actor Actor, id uuid.UUID) (*Review, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	return s.repo.GetReview(ctx, id)
}

func (s *Service) RevokePairing(ctx context.Context, actor Actor, id uuid.UUID) error {
	if err := s.authorize(ctx, actor); err != nil {
		return err
	}
	if _, err := s.repo.GetPairing(ctx, id); err != nil {
		return err
	}
	if err := s.repo.RevokePairing(ctx, actor, id); err != nil {
		return err
	}
	s.event(ctx, "transfer_authorization_revoked", actor, id, uuid.Nil, "revoked", "")
	return nil
}

func (s *Service) RefreshReview(ctx context.Context, actor Actor, id uuid.UUID) (*Review, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	job, err := s.repo.GetJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if job.Direction != "destination" || job.Phase != ReviewRequired || !SameActor(actor, job.Actor) {
		return nil, ErrConflict
	}
	if err := s.authorize(ctx, job.Actor); err != nil {
		return nil, err
	}
	return s.Preview(ctx, actor, job.PairingID, Selection{Choice: job.Review.Choice, DestinationName: job.Review.DestinationName})
}

func (s *Service) Pause(ctx context.Context, actor Actor, id uuid.UUID, version string) (*Job, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	job, err := s.repo.ApprovePause(ctx, actor, id, version)
	if err == nil {
		s.event(ctx, "transfer_source_pause_approved", actor, job.PairingID, id, string(job.Phase), version)
	}
	return job, err
}

func (s *Service) Rebuild(ctx context.Context, actor Actor, id uuid.UUID, version string) (*Job, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	job, err := s.repo.GetJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, job.Actor); err != nil {
		return nil, err
	}
	return s.repo.ApproveRebuild(ctx, actor, id, version)
}

func (s *Service) RefreshRebuildReview(ctx context.Context, actor Actor, id uuid.UUID) (*Job, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	job, err := s.repo.GetJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, job.Actor); err != nil {
		return nil, err
	}
	return s.repo.RefreshRebuildReview(ctx, actor, id)
}

func (s *Service) Resume(ctx context.Context, actor Actor, id uuid.UUID) (*Job, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	job, err := s.repo.GetJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if !DecisionRecovery(*job) {
		if err := s.authorize(ctx, job.Actor); err != nil {
			return nil, err
		}
	}
	return s.repo.Resume(ctx, actor, id)
}

func (s *Service) Renew(ctx context.Context, actor Actor, id uuid.UUID) (*Job, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	job, err := s.repo.GetJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, job.Actor); err != nil {
		return nil, err
	}
	return s.repo.Renew(ctx, actor, id)
}

func (s *Service) Release(ctx context.Context, actor Actor, id uuid.UUID, version string) (*Job, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	job, err := s.repo.GetJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if job.Direction != "source" || job.Review.Version != version || job.PreparedReceipt == "" {
		return nil, ErrConflict
	}
	if job.Phase == Released || job.Phase == Completed {
		return job, nil
	}
	if err := s.authorize(ctx, job.Actor); err != nil {
		return nil, err
	}
	var prepared ReadyReceipt
	if Verify(job.Review.Destination, job.PreparedReceipt, &prepared) != nil || ValidateReceipt(*job, prepared, "prepared") != nil {
		return nil, ErrIntegrity
	}
	release, err := ReceiptFor(*job, prepared.PreparedFingerprint, "release")
	if err != nil {
		return nil, err
	}
	identity, err := s.repo.Identity(ctx)
	if err != nil {
		return nil, err
	}
	proof, err := Sign(identity, release)
	if err != nil {
		return nil, err
	}
	return s.repo.Release(ctx, actor, id, version, proof)
}

func (s *Service) Cancel(ctx context.Context, actor Actor, id uuid.UUID) (*Job, error) {
	if err := s.authorize(ctx, actor); err != nil {
		return nil, err
	}
	for range 2 {
		job, err := s.repo.GetJob(ctx, id)
		if err != nil {
			return nil, err
		}
		if job.Direction == "destination" {
			return s.repo.Cancel(ctx, actor, id, "")
		}
		if job.Direction != "source" {
			return nil, ErrDenied
		}
		decision := ReadyReceipt{Protocol: Protocol, JobID: id, SourceID: job.Review.Source.ID, DestinationID: job.Review.Destination.ID,
			TeamID: job.Review.Inventory.TeamID, ReviewVersion: job.Review.Version, Decision: "abort"}
		if job.Manifest != nil {
			decision.SnapshotID = job.Manifest.SnapshotID
		}
		identity, err := s.repo.Identity(ctx)
		if err != nil {
			return nil, err
		}
		proof, err := Sign(identity, decision)
		if err != nil {
			return nil, err
		}
		result, err := s.repo.Cancel(ctx, actor, id, proof)
		if !errors.Is(err, ErrStale) {
			return result, err
		}
		s.event(ctx, "transfer_abort_proof_rejected", actor, job.PairingID, job.ID, string(job.Phase), "source_state_changed")
	}
	return nil, ErrStale
}

func (s *Service) HandlePeer(ctx context.Context, wire WireRequest) (reply *WireReply, resultErr error) {
	started := time.Now()
	diagnostic := rejectionDiagnostic{Name: "transfer_peer_rejected", Stage: "peer_admission", Reason: "pairing_not_admitted", NextAction: "verify_pairing_and_transport"}
	ownerRejected := false
	defer func() {
		if !ownerRejected {
			s.rejection(ctx, started, diagnostic, resultErr)
		}
	}()
	pairing, err := s.repo.GetPairing(ctx, wire.PairingID)
	if err != nil {
		if IsPolicyError(err) {
			return nil, ErrDenied
		}
		diagnostic.Reason = "pairing_store_unavailable"
		diagnostic.NextAction = "retry_saved_operation"
		return nil, err
	}
	if pairing.Direction != "source" {
		return nil, ErrDenied
	}
	diagnostic.Reason = "installation_identity_unavailable"
	identity, err := s.repo.Identity(ctx)
	if err != nil {
		return nil, err
	}
	diagnostic.Reason = "transport_proof_invalid"
	var request *Message
	var hello Message
	if err := Verify(pairing.Request.Destination, wire.Envelope, &hello); err == nil && hello.Purpose == "hello" {
		if hello.Protocol != Protocol || hello.Method != "POST" || hello.Route != Route || hello.From != pairing.Request.Destination.ID ||
			(hello.To != uuid.Nil && hello.To != identity.Public.ID) || hello.PairingID != wire.PairingID || hello.JobID != uuid.Nil || hello.OperationID == uuid.Nil || hello.Nonce == uuid.Nil ||
			!hello.ExpiresAt.After(s.now()) || hello.ExpiresAt.After(hello.IssuedAt.Add(2*time.Minute)) || hello.IssuedAt.After(s.now().Add(30*time.Second)) ||
			hello.IssuedAt.Before(s.now().Add(-2*time.Minute)) || hello.PayloadDigest != Digest(hello.Payload) {
			return nil, ErrDenied
		}
		request = &hello
	} else {
		request, err = Open(identity, pairing.Request.Destination, wire.Envelope, s.now())
		if err != nil {
			return nil, ErrDenied
		}
	}
	diagnostic.Reason = "transport_binding_invalid"
	if request.PairingID != wire.PairingID {
		return nil, ErrDenied
	}
	diagnostic.Reason = "transport_replay_rejected"
	if err := s.repo.AcceptNonce(ctx, wire.PairingID, request.Nonce, request.ExpiresAt); err != nil {
		if IsPolicyError(err) {
			return nil, ErrDenied
		}
		return nil, err
	}
	diagnostic.Admitted = true
	diagnostic.Actor = pairing.Actor
	diagnostic.Stage = "peer_authority"
	diagnostic.Reason = ""
	diagnostic.PairingID = pairing.Request.ID
	diagnostic.JobID = request.JobID
	diagnostic.OperationID = request.OperationID
	diagnostic.SourceID = identity.Public.ID
	diagnostic.DestinationID = pairing.Request.Destination.ID
	diagnostic.Purpose = request.Purpose
	diagnostic.ObservedProtocol = request.Protocol
	diagnostic.ObservedVersion = request.ReviewVersion
	diagnostic.ObservedSchema = request.Schema
	diagnostic.ObservedPhase = request.Phase
	diagnostic.ObservedSnapshot = request.SnapshotID
	diagnostic.HasOrdinal = request.Purpose == "part"
	diagnostic.ObservedOrdinal = request.PartOrdinal
	result, handled, err := s.HandlePrivacyPeer(ctx, *pairing, request)
	if err != nil {
		return nil, err
	}
	if !handled {
		recovery := request.JobID != uuid.Nil && (request.Purpose == "status" || request.Purpose == "acknowledge" || request.Purpose == "prepared")
		if !recovery {
			if pairing.Revoked {
				return nil, ErrDenied
			}
			if err := s.authorize(ctx, pairing.Actor); err != nil {
				return nil, err
			}
		}
		if !pairing.ExpiresAt.After(s.now()) && request.JobID == uuid.Nil {
			return nil, ErrDenied
		}
		result, err = s.dispatchPeer(ctx, *pairing, request)
		ownerRejected = err != nil
	}
	if err != nil {
		return nil, err
	}
	diagnostic.Stage = "peer_response"
	diagnostic.Reason = "response_generation_failed"
	diagnostic.NextAction = "retry_saved_operation"
	response, err := newMessage(identity, request.From, request.PairingID, request.JobID, "reply:"+request.Purpose, result, s.now())
	if err != nil {
		return nil, err
	}
	response.OperationID = request.OperationID
	response.RequestDigest = Digest([]byte(wire.Envelope))
	response.Phase = request.Phase
	response.ReviewVersion = request.ReviewVersion
	response.Schema = request.Schema
	response.Selection = request.Selection
	response.SnapshotID = request.SnapshotID
	response.PartOrdinal = request.PartOrdinal
	response.Rows = request.Rows
	envelope, err := Seal(identity, pairing.Request.Destination, response)
	if err != nil {
		return nil, err
	}
	return &WireReply{Source: identity.Public, Envelope: envelope}, nil
}

func (s *Service) dispatchPeer(ctx context.Context, pairing Pairing, message *Message) (result any, resultErr error) {
	started := time.Now()
	diagnostic := rejectionDiagnostic{Name: "transfer_peer_operation_rejected", Stage: "peer_operation", Admitted: true, Actor: pairing.Actor, PairingID: pairing.Request.ID, JobID: message.JobID, OperationID: message.OperationID, SourceID: message.To, DestinationID: message.From, Purpose: message.Purpose, ObservedProtocol: message.Protocol, ObservedVersion: message.ReviewVersion, ObservedSchema: message.Schema, ObservedPhase: message.Phase, ObservedSnapshot: message.SnapshotID, NextAction: "review_transfer_state"}
	defer func() { s.rejection(ctx, started, diagnostic, resultErr) }()
	if message.JobID == uuid.Nil {
		// Hosts predating schema-bound previews can still have a valid choice.
		// Reject their requests before resolving it or using a section number.
		if message.Purpose == "inventory" || message.Purpose == "compare" {
			schema, err := s.repo.Schema(ctx)
			if err != nil {
				return nil, err
			}
			if message.Schema == "" || message.Schema != schema {
				diagnostic.ExpectedSchema = schema
				diagnostic.Reason = "schema_incompatible"
				diagnostic.NextAction = "refresh_review"
				return nil, ErrBlocked
			}
		}
		switch message.Purpose {
		case "hello", "choices":
			var challenge hostChallenge
			if DecodePayload(message, &challenge) != nil || challenge.Challenge != pairing.Request.Challenge {
				diagnostic.Reason = "challenge_or_payload_invalid"
				return nil, ErrDenied
			}
			identity, err := s.repo.Identity(ctx)
			if err != nil {
				return nil, err
			}
			schema, err := s.repo.Schema(ctx)
			if err != nil {
				return nil, err
			}
			check := HostCheck{Identity: identity.Public, Protocol: Protocol, Schema: schema, Choices: []Choice{}, Findings: []Finding{}}
			if message.Purpose == "choices" && challenge.Schema == schema {
				check.Choices = pairing.Choices
			}
			return check, nil
		case "inventory":
			var selected Selection
			if err := DecodePayload(message, &selected); err != nil {
				return nil, err
			}
			team, err := s.repo.ResolveChoice(ctx, pairing.Request.ID, selected.Choice)
			if err != nil {
				diagnostic.Reason = "selection_denied"
				return nil, ErrDenied
			}
			return s.repo.InspectSource(ctx, team, pairing.Request.Challenge)
		case "compare":
			var selected struct {
				Selection Selection  `json:"selection"`
				Page      Comparison `json:"page"`
			}
			if err := DecodePayload(message, &selected); err != nil {
				return nil, err
			}
			team, err := s.repo.ResolveChoice(ctx, pairing.Request.ID, selected.Selection.Choice)
			if err != nil {
				diagnostic.Reason = "selection_denied"
				return nil, ErrDenied
			}
			return s.repo.CompareSource(ctx, team, pairing.Request.Challenge, selected.Page)
		default:
			diagnostic.Reason = "operation_not_allowed"
			return nil, ErrDenied
		}
	}
	if message.Purpose == "confirm" {
		if !pairing.ExpiresAt.After(s.now()) {
			diagnostic.Reason = "preview_grant_expired"
			diagnostic.NextAction = "renew_pairing"
			return nil, ErrDenied
		}
		var incoming Job
		if err := DecodePayload(message, &incoming); err != nil || incoming.ID != message.JobID {
			return nil, ErrInvalid
		}
		diagnostic.ReviewID = incoming.Review.ID
		diagnostic.ExpectedVersion = incoming.Review.Version
		diagnostic.ExpectedSchema = incoming.Review.Inventory.Schema
		diagnostic.ExpectedPhase = AwaitingSource
		if message.Phase != AwaitingSource || message.ReviewVersion != incoming.Review.Version || message.Schema != incoming.Review.Inventory.Schema || message.Selection != incoming.Review.Choice || message.Rows != incoming.Review.Inventory.Rows {
			diagnostic.Reason = "confirmation_binding_invalid"
			return nil, ErrDenied
		}
		job, err := s.repo.ReceiveConfirmation(ctx, pairing, incoming)
		if err != nil {
			diagnostic.Reason = "confirmation_rejected"
			return nil, err
		}
		return PeerJob(*job), nil
	}
	job, err := s.repo.GetJob(ctx, message.JobID)
	if err != nil {
		if IsPolicyError(err) {
			return nil, ErrDenied
		}
		return nil, err
	}
	if job.PairingID != pairing.Request.ID || job.Direction != "source" {
		return nil, ErrDenied
	}
	diagnostic.ReviewID = job.Review.ID
	diagnostic.ExpectedVersion = job.Review.Version
	diagnostic.ExpectedSchema = job.Review.Inventory.Schema
	diagnostic.ExpectedPhase = job.Phase
	diagnostic.ExpectedFingerprint = job.Review.Inventory.Fingerprint
	if job.Manifest != nil {
		diagnostic.ExpectedSnapshot = job.Manifest.SnapshotID
	}
	if message.ReviewVersion != job.Review.Version || message.Schema != job.Review.Inventory.Schema || message.Selection != job.Review.Choice || message.Rows != job.Review.Inventory.Rows {
		diagnostic.Reason = "job_binding_invalid"
		diagnostic.NextAction = "refresh_review"
		return nil, ErrDenied
	}
	if err := s.reconcileInvalidated(ctx, job); err != nil {
		return nil, err
	}
	job, err = s.repo.GetJob(ctx, message.JobID)
	if err != nil {
		return nil, err
	}
	diagnostic.ExpectedPhase = job.Phase
	approved := !pairing.Revoked && job.ExpiresAt.After(s.now()) && s.authorize(ctx, pairing.Actor) == nil && s.authorize(ctx, job.Actor) == nil
	if !approved && message.Purpose != "status" && message.Purpose != "acknowledge" && !(message.Purpose == "prepared" && job.PreparedReceipt != "" && (job.Phase == Released || job.Phase == Completed)) {
		diagnostic.Reason = "job_authority_unavailable"
		diagnostic.NextAction = "renew_or_cancel_source"
		return nil, ErrDenied
	}
	switch message.Purpose {
	case "status":
		if !approved {
			minimal := Job{ID: job.ID, PairingID: job.PairingID, Review: Review{Version: job.Review.Version, Source: job.Review.Source, Destination: job.Review.Destination}, Phase: job.Phase, ExpiresAt: job.ExpiresAt, LastReason: "authorization_revoked_or_expired"}
			if job.Phase != Released && job.Phase != Completed && job.Phase != Aborted {
				minimal.Phase = Attention
			}
			return PeerStatus{Job: minimal, Decision: job.Decision, PreparedReceipt: job.PreparedReceipt}, nil
		}
		return PeerStatus{Job: PeerJob(*job), Decision: job.Decision, PreparedReceipt: job.PreparedReceipt}, nil
	case "part":
		if !job.ExpiresAt.After(s.now()) {
			diagnostic.Reason = "job_grant_expired"
			diagnostic.NextAction = "renew_authority"
			return nil, ErrDenied
		}
		var part struct {
			SnapshotID uuid.UUID `json:"snapshot_id"`
			Ordinal    int       `json:"ordinal"`
		}
		if err := DecodePayload(message, &part); err != nil {
			return nil, err
		}
		diagnostic.HasOrdinal = true
		diagnostic.ExpectedOrdinalKnown = true
		diagnostic.ExpectedOrdinal = message.PartOrdinal
		diagnostic.ObservedOrdinal = part.Ordinal
		diagnostic.ObservedSnapshot = part.SnapshotID
		if message.SnapshotID != part.SnapshotID || message.PartOrdinal != part.Ordinal {
			diagnostic.Reason = "part_binding_invalid"
			return nil, ErrDenied
		}
		result, err := s.repo.ReadPart(ctx, job.ID, part.SnapshotID, part.Ordinal)
		if err != nil {
			diagnostic.Reason = "part_not_authorized_or_missing"
			diagnostic.NextAction = "recover_source_decision"
			return nil, err
		}
		s.partEvent(ctx, *job, "transfer_part_served", result.Ordinal, len(result.Data))
		return result, nil
	case "prepared":
		var prepared struct {
			Receipt string `json:"receipt"`
		}
		if DecodePayload(message, &prepared) != nil {
			return nil, ErrInvalid
		}
		var receipt ReadyReceipt
		if Verify(job.Review.Destination, prepared.Receipt, &receipt) != nil || ValidateReceipt(*job, receipt, "prepared") != nil {
			diagnostic.Reason = "prepared_receipt_invalid"
			return nil, ErrIntegrity
		}
		if err := s.repo.ReceivePrepared(ctx, job.ID, prepared.Receipt); err != nil {
			return nil, err
		}
		return struct{}{}, nil
	case "acknowledge":
		var acknowledgement struct {
			Decision string `json:"decision"`
		}
		if DecodePayload(message, &acknowledgement) != nil || acknowledgement.Decision != job.Decision {
			diagnostic.Reason = "acknowledgement_receipt_invalid"
			return nil, ErrIntegrity
		}
		return struct{}{}, s.repo.Acknowledge(ctx, job.ID, acknowledgement.Decision)
	default:
		diagnostic.Reason = "operation_not_allowed"
		diagnostic.NextAction = "follow_transfer_phase"
		return nil, ErrDenied
	}
}

func (s *Service) event(ctx context.Context, name string, actor Actor, pairing, job uuid.UUID, phase, reason string, extra ...observability.LogAttr) {
	if s.logger == nil {
		return
	}
	ctx = observability.WithControlOperator(ctx, observability.ControlOperatorContext{IdentityID: actor.IdentityID, Class: actor.Class})
	attrs := []observability.LogAttr{observability.String("pairing_id", pairing.String()), observability.String("transfer_id", job.String()), observability.String("phase", phase), observability.String("reason", reason)}
	if job != uuid.Nil {
		attrs = append(attrs, observability.String("job_id", job.String()))
	}
	attrs = append(attrs, extra...)
	rejected := strings.HasSuffix(name, "_rejected") || strings.HasSuffix(name, "_denied")
	detailed := strings.HasSuffix(name, "_replayed") || name == "transfer_comparison_page" || name == "transfer_peer_attempt" || name == "transfer_peer_reply_verified" || strings.HasSuffix(name, "_review_refreshed")
	if logger, ok := s.logger.(observability.ContextLogProvider); ok {
		if rejected {
			logger.WarnContext(ctx, name, attrs...)
		} else if detailed {
			logger.DebugContext(ctx, name, attrs...)
		} else {
			logger.InfoContext(ctx, name, attrs...)
		}
		return
	}
	if rejected {
		s.logger.Warn(name, attrs...)
	} else if detailed {
		s.logger.Debug(name, attrs...)
	} else {
		s.logger.Info(name, attrs...)
	}
}

func decodeJSON(data []byte, value any) error {
	if err := jsonstrict.Decode(bytes.NewReader(data), value, MaxWireBytes); err != nil {
		return fmt.Errorf("%w: transfer data shape", ErrInvalid)
	}
	return nil
}

func (s *Service) checkDecision(job Job, proof, decision string) error {
	var receipt ReadyReceipt
	if err := Verify(job.Review.Source, proof, &receipt); err != nil {
		return err
	}
	if decision == "abort" {
		return ValidateAbortReceipt(job, receipt)
	}
	return ValidateReceipt(job, receipt, decision)
}

func IsPolicyError(err error) bool {
	return errors.Is(err, ErrDenied) || errors.Is(err, ErrInvalid) || errors.Is(err, ErrStale) || errors.Is(err, ErrBlocked) || errors.Is(err, ErrConflict) || errors.Is(err, ErrIntegrity) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrLeaseLost) || errors.Is(err, ErrProviderOutcomeUnknown)
}
