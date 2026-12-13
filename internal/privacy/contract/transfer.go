package contract

import (
	"fmt"
	"github.com/google/uuid"
)

const (
	TransferErasure         = "erasure"
	TransferStagingDisposal = "staging_disposal"
)

type TransferPrivacyScope struct {
	ID                  uuid.UUID  `json:"id"`
	JobID               uuid.UUID  `json:"job_id"`
	TeamID              uuid.UUID  `json:"team_id"`
	Kind                string     `json:"kind"`
	SpaceID             *uuid.UUID `json:"space_id"`
	OwnerMembershipID   *uuid.UUID `json:"owner_membership_id"`
	Generation          int64      `json:"generation"`
	RetireSpace         bool       `json:"retire_space"`
	TargetCredentialID  *uuid.UUID `json:"target_credential_id"`
	LegacySourceSpaceID *uuid.UUID `json:"legacy_source_space_id"`
	LocalOperationID    *uuid.UUID `json:"local_operation_id"`
	RequestHash         string     `json:"request_hash"`
}

type TransferPrivacyInventory struct {
	Fingerprint          string     `json:"fingerprint"`
	CanonicalFingerprint string     `json:"canonical_fingerprint"`
	CopyFingerprint      string     `json:"copy_fingerprint"`
	HoldFingerprint      string     `json:"hold_fingerprint"`
	CanonicalRows        int64      `json:"canonical_rows"`
	Copies               int64      `json:"copies"`
	HoldSpaces           int64      `json:"hold_spaces"`
	Held                 bool       `json:"held"`
	LocalCopyHeld        bool       `json:"local_copy_held"`
	Generation           int64      `json:"generation"`
	LocalOperationID     *uuid.UUID `json:"local_operation_id"`
}

type TransferPrivacyPurgeResult struct {
	CanonicalRows    int64  `json:"canonical_rows"`
	Fragments        int64  `json:"fragments"`
	RebuildDocuments int64  `json:"rebuild_documents"`
	Verification     string `json:"verification"`
}

func TransferPrivacyInventoryFingerprint(scope TransferPrivacyScope, inventory TransferPrivacyInventory) string {
	return Hash("dense-mem.transfer-private-inventory.v1", scope.ID.String(), scope.JobID.String(), scope.TeamID.String(), scope.Kind,
		fmt.Sprint(scope.SpaceID, scope.OwnerMembershipID, scope.RetireSpace, scope.TargetCredentialID, scope.LegacySourceSpaceID),
		inventory.CanonicalFingerprint, inventory.CopyFingerprint, inventory.HoldFingerprint, fmt.Sprint(inventory.CanonicalRows, inventory.Copies, inventory.HoldSpaces, inventory.Generation, inventory.Held, inventory.LocalCopyHeld))
}
