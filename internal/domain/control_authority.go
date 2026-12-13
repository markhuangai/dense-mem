package domain

import "github.com/google/uuid"

type ControlAuthorityGrant struct {
	Reference        string    `json:"reference"`
	IdentityID       uuid.UUID `json:"identity_id,omitempty"`
	Class            string    `json:"class"`
	AuthorityVersion string    `json:"authority_version"`
}
