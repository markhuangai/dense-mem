package transfer

import (
	"encoding/json"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
)

func SourceBase(raw string) (string, error) {
	normalized, err := domain.NormalizePublicBaseURL(raw)
	if err != nil || normalized == "" {
		return "", ErrInvalid
	}
	parsed, err := url.Parse(normalized)
	if err != nil || parsed.Scheme != "https" || (parsed.Port() != "" && parsed.Port() != "443") {
		return "", ErrInvalid
	}
	host := parsed.Hostname()
	if _, err := netip.ParseAddr(host); err == nil {
		return "", ErrInvalid
	}
	if !strings.Contains(host, ".") || strings.HasSuffix(host, ".") || strings.HasPrefix(host, ".") {
		return "", ErrInvalid
	}
	for _, r := range host {
		if !(r == '.' || r == '-' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return "", ErrInvalid
		}
	}
	return normalized, nil
}

func SameActor(left, right Actor) bool {
	return left.Reference != "" && left.Reference == right.Reference && left.IdentityID == right.IdentityID && left.Class == right.Class &&
		left.AuthorityVersion != "" && left.AuthorityVersion == right.AuthorityVersion
}

func ReviewVersion(review Review) (string, error) {
	review.Version = ""
	data, err := json.Marshal(review)
	if err != nil {
		return "", err
	}
	return Digest(data), nil
}

func InventoryFingerprint(inventory Inventory) (string, error) {
	inventory.Fingerprint = ""
	data, err := json.Marshal(inventory)
	if err != nil {
		return "", err
	}
	return Digest(data), nil
}

func ScopeFingerprint(review Review) (string, error) {
	review.Actor = Actor{}
	review.Version = ""
	review.ScopeFingerprint = ""
	data, err := json.Marshal(review)
	if err != nil {
		return "", err
	}
	return Digest(data), nil
}

func PeerJob(job Job) Job {
	job.Actor = Actor{}
	job.Review.Actor = Actor{}
	job.PeerStepCompleted = false
	return job
}

func ReviewStatus(findings []Finding) string {
	status := "compatible"
	for _, finding := range findings {
		if finding.Level == "blocked" {
			return "blocked"
		}
		if finding.Level == "warning" {
			status = "needs_acknowledgement"
		}
	}
	return status
}

func RetentionFindings(source, destination int) []Finding {
	if destination > 0 && (source == 0 || destination < source) {
		return []Finding{{Code: "unsafe_retention", Level: "blocked", Message: "B's private-memory retention would erase this team's content sooner than A's policy.", Remedy: "Configure a retention policy that preserves the incoming private history, then repeat compatibility review."}}
	}
	if destination != source {
		return []Finding{{Code: "retention_difference", Level: "warning", Message: "B has a different private-memory retention period. Original ages and legal holds will remain intact.", Remedy: "Accept the disclosed retention difference or change B's policy before continuing."}}
	}
	return []Finding{}
}

func ValidateConfirmation(actor Actor, review Review, confirmation Confirmation, now time.Time) error {
	if !SameActor(actor, review.Actor) {
		return ErrDenied
	}
	if review.Status == "blocked" || ReviewStatus(review.Findings) == "blocked" {
		return ErrBlocked
	}
	version, err := ReviewVersion(review)
	scope, scopeErr := ScopeFingerprint(review)
	if err != nil || review.Version != version || confirmation.Version != version || confirmation.ReviewID != review.ID ||
		review.Choice == "" || !review.ExpiresAt.After(now) || scopeErr != nil || scope != review.ScopeFingerprint {
		return ErrStale
	}
	if !confirmation.CompatibilityAccepted || !confirmation.ScopeAccepted || confirmation.OperationID == [16]byte{} {
		return ErrDenied
	}
	var required []string
	for _, finding := range review.Findings {
		if finding.Level == "warning" {
			required = append(required, finding.Code)
		}
	}
	provided := append([]string(nil), confirmation.Warnings...)
	slices.Sort(required)
	slices.Sort(provided)
	if !slices.Equal(required, provided) {
		return ErrDenied
	}
	return nil
}

func ValidatePart(manifest Manifest, part Part, next int) error {
	if manifest.SnapshotID != part.SnapshotID || part.Ordinal != next || next < 0 || next >= len(manifest.Parts) {
		return ErrIntegrity
	}
	expected := manifest.Parts[next]
	if expected.Ordinal != next || expected.Bytes < 1 || expected.Bytes > PartBytes || expected.Bytes != len(part.Data) ||
		part.Digest != expected.Digest || PartDigest(part) != expected.Digest {
		return ErrIntegrity
	}
	if len(part.Spans) < 1 || len(part.Spans) > MaxPartSpans {
		return ErrIntegrity
	}
	offset := 0
	seen := map[string]bool{}
	for index, span := range part.Spans {
		if span.Section < 0 || len(span.CopyID) != 64 || span.Offset != offset || span.Offset > len(part.Data) || span.Bytes < 1 || span.Bytes > 65536 || span.Bytes > len(part.Data)-span.Offset || span.RowOffset < 0 || span.RowBytes < 1 ||
			span.RowBytes > MaxTeamBytes || span.RowOffset > span.RowBytes || int64(span.Bytes) > span.RowBytes-span.RowOffset || (span.SpaceID == [16]byte{} && (span.Generation != 0 || span.OwnerMembershipID != [16]byte{})) || (span.SpaceID != [16]byte{} && span.Generation < 1) {
			return ErrIntegrity
		}
		if index > 0 {
			previous := part.Spans[index-1]
			if previous.CopyID == span.CopyID {
				if span.Section != previous.Section || span.SpaceID != previous.SpaceID || span.OwnerMembershipID != previous.OwnerMembershipID || span.Generation != previous.Generation || span.RowBytes != previous.RowBytes || span.RowOffset != previous.RowOffset+int64(previous.Bytes) {
					return ErrIntegrity
				}
			} else if seen[span.CopyID] || span.RowOffset != 0 || previous.RowOffset+int64(previous.Bytes) != previous.RowBytes {
				return ErrIntegrity
			}
		}
		seen[span.CopyID] = true
		offset += span.Bytes
	}
	if offset != len(part.Data) {
		return ErrIntegrity
	}
	return nil
}

func PartDigest(part Part) string {
	part.Digest = ""
	data, err := json.Marshal(part)
	if err != nil {
		return ""
	}
	return Digest(data)
}

func ValidateManifest(manifest Manifest, review Review) error {
	if manifest.SnapshotID == [16]byte{} || manifest.TeamID != review.Inventory.TeamID || manifest.ReviewVersion != review.Version ||
		manifest.Fingerprint != review.Inventory.Fingerprint || manifest.Schema != review.Inventory.Schema ||
		manifest.Rows != review.Inventory.Rows || manifest.Bytes < 0 || manifest.Bytes > MaxTeamBytes || manifest.Rows < 0 || manifest.Rows > MaxTeamRows ||
		len(manifest.Parts) < 1 || len(manifest.Parts) > MaxManifestParts {
		return ErrIntegrity
	}
	var total int64
	for ordinal, part := range manifest.Parts {
		if part.Ordinal != ordinal || part.Bytes < 1 || part.Bytes > PartBytes || len(part.Digest) != 64 {
			return ErrIntegrity
		}
		total += int64(part.Bytes)
	}
	if total != manifest.Bytes {
		return ErrIntegrity
	}
	return nil
}

func ReceiptFor(job Job, fingerprint, decision string) (ReadyReceipt, error) {
	if job.Manifest == nil || ValidateManifest(*job.Manifest, job.Review) != nil {
		return ReadyReceipt{}, ErrIntegrity
	}
	raw, err := json.Marshal(job.Manifest)
	if err != nil {
		return ReadyReceipt{}, err
	}
	return ReadyReceipt{Protocol: Protocol, JobID: job.ID, SourceID: job.Review.Source.ID, DestinationID: job.Review.Destination.ID,
		TeamID: job.Review.Inventory.TeamID, ReviewVersion: job.Review.Version, SnapshotID: job.Manifest.SnapshotID,
		ManifestDigest: Digest(raw), PreparedFingerprint: fingerprint, Decision: decision}, nil
}

func ValidateReceipt(job Job, receipt ReadyReceipt, decision string) error {
	expected, err := ReceiptFor(job, receipt.PreparedFingerprint, decision)
	if err != nil || receipt.PreparedFingerprint == "" || expected != receipt {
		return ErrIntegrity
	}
	return nil
}

func ApplyAttemptOutcome(current Job, claim Job, reason string, retry bool) Job {
	if current.Phase != claim.Phase || current.VerifiedParts > claim.VerifiedParts || reason == "" && claim.PeerStepCompleted {
		current.PeerStepCompleted = false
	}
	if reason != "" && current.Phase == claim.Phase {
		current.Attempts++
		current.LastReason = reason
		if !retry || current.Attempts >= MaxRetries {
			current.ResumePhase = current.Phase
			if retry {
				current.Phase = Interrupted
			} else {
				current.Phase = Attention
			}
		}
	} else if current.Phase != claim.Phase || current.VerifiedParts > claim.VerifiedParts || current.ProgressVersion > claim.ProgressVersion {
		current.Attempts = 0
		if current.LastReason == claim.LastReason {
			current.LastReason = ""
		}
	}
	return current
}

func DecisionRecovery(job Job) bool {
	if job.Direction != "destination" {
		return false
	}
	phase := job.Phase
	if phase == Interrupted || phase == Attention {
		phase = job.ResumePhase
	}
	return phase == AwaitingHandoff && job.PreparedReceipt != "" || phase == Released && job.Decision != ""
}

func ResumablePhase(direction string, phase Phase) bool {
	if direction == "source" {
		return phase == Snapshotting
	}
	if direction != "destination" {
		return false
	}
	switch phase {
	case AwaitingSource, Downloading, Validating, Rebuilding, Preparing, AwaitingHandoff, Released:
		return true
	default:
		return false
	}
}

func ValidateAbortReceipt(job Job, receipt ReadyReceipt) error {
	if receipt.Protocol != Protocol || receipt.JobID != job.ID || receipt.SourceID != job.Review.Source.ID || receipt.DestinationID != job.Review.Destination.ID ||
		receipt.TeamID != job.Review.Inventory.TeamID || receipt.ReviewVersion != job.Review.Version || receipt.Decision != "abort" || receipt.ManifestDigest != "" || receipt.PreparedFingerprint != "" {
		return ErrIntegrity
	}
	if job.Manifest != nil && receipt.SnapshotID != job.Manifest.SnapshotID {
		return ErrIntegrity
	}
	return nil
}

func EstimatedStagingBytes(source Inventory, contract SearchContract, rebuild bool) (int64, error) {
	if source.Bytes < 0 || source.Bytes > MaxTeamBytes || source.Rows < 0 || source.Rows > MaxTeamRows {
		return 0, ErrIntegrity
	}
	estimate := source.Bytes*2 + source.Rows*2048
	if rebuild {
		documents := source.Search.SharedDocuments + source.Search.PrivateDocuments + source.Search.TopicDocuments
		if documents < 0 || documents > MaxTeamRows || source.Search.InputBytes < 0 || source.Search.InputBytes > MaxTeamBytes || contract.Dimensions < 1 || contract.Dimensions > 65536 {
			return 0, ErrIntegrity
		}
		estimate += source.Search.InputBytes*8 + documents*(int64(contract.Dimensions)*32+8192)
	}
	return estimate, nil
}
