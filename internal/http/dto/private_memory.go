package dto

type PrivateMemoryErasureRequest struct {
	AcknowledgeIrreversible *bool `json:"acknowledge_irreversible" validate:"required"`
}
