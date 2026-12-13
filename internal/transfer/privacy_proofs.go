package transfer

import (
	"github.com/google/uuid"
)

func privacyPeerIdentity(job Job) Identity {
	if job.Direction == "source" {
		return job.Review.Destination
	}
	return job.Review.Source
}

func privacyLocalIdentity(job Job) Identity {
	if job.Direction == "source" {
		return job.Review.Source
	}
	return job.Review.Destination
}

func ValidatePrivacyPeerPrepared(job Job, record PrivacyRecord, encoded string) error {
	_, err := validatePrivacyProof(job, record, privacyPeerIdentity(job), encoded, "prepared")
	return err
}

func privacyPreparedDigests(job Job, record PrivacyRecord) (string, string) {
	source, destination := Digest([]byte(record.LocalPrepared)), Digest([]byte(record.PeerPrepared))
	if job.Direction == "destination" {
		source, destination = destination, source
	}
	return source, destination
}

func ValidatePrivacyDecision(job Job, record PrivacyRecord, encoded string) error {
	proof, err := validatePrivacyProof(job, record, job.Review.Destination, encoded, "purge_decision")
	if err != nil {
		return err
	}
	source, destination := privacyPreparedDigests(job, record)
	if proof.Decision != "purge" || proof.SourcePrepared != source || proof.DestinationPrepared != destination {
		return ErrDenied
	}
	if record.LocalPrepared == "" || record.PeerPrepared == "" {
		return ErrDenied
	}
	if _, err := validatePrivacyProof(job, record, privacyLocalIdentity(job), record.LocalPrepared, "prepared"); err != nil {
		return err
	}
	return ValidatePrivacyPeerPrepared(job, record, record.PeerPrepared)
}

func ValidatePrivacyReceipt(job Job, record PrivacyRecord, encoded string, peer bool) error {
	identity := privacyLocalIdentity(job)
	if peer {
		identity = privacyPeerIdentity(job)
	}
	proof, err := validatePrivacyProof(job, record, identity, encoded, "purged")
	if err != nil {
		return err
	}
	if record.Decision == "" || proof.Decision != Digest([]byte(record.Decision)) || proof.Result == nil || proof.Result.Verification == "" ||
		proof.Result.CanonicalRows < 0 || proof.Result.Fragments < 0 || proof.Result.RebuildDocuments < 0 {
		return ErrDenied
	}
	if !peer && (record.LocalResult == nil || *record.LocalResult != *proof.Result) {
		return ErrIntegrity
	}
	return nil
}

func validatePrivacyJobPeer(job Job, pairing Pairing, message *Message) error {
	if job.Direction != "source" || message.JobID == uuid.Nil || job.ID != message.JobID || job.PairingID != pairing.Request.ID ||
		job.Review.Source.ID != message.To || job.Review.Destination.ID != message.From ||
		job.Review.Destination.Fingerprint != pairing.Request.Destination.Fingerprint || job.Review.Version != message.ReviewVersion ||
		job.Review.Choice != message.Selection || job.Review.Inventory.Schema != message.Schema || job.Review.Inventory.Rows != message.Rows {
		return ErrDenied
	}
	return nil
}
