package contract

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
)

const InventoryPreviewRunes = 256

var ErrInventoryInvalidInput = errors.New("recall: invalid inventory request")
var ErrInventoryAccessDenied = errors.New("recall: inventory space is unavailable")

type InventoryRequest struct {
	Space    domain.MemorySpaceKind `json:"space"`
	PageSize *int                   `json:"page_size,omitempty"`
	Cursor   string                 `json:"cursor,omitempty"`
}

func (r InventoryRequest) Validate() error {
	if !r.Space.Valid() {
		return ErrInventoryInvalidInput
	}
	if r.PageSize != nil && (*r.PageSize < 1 || *r.PageSize > 50) {
		return ErrInventoryInvalidInput
	}
	if r.Cursor != "" {
		id, err := uuid.Parse(r.Cursor)
		if err != nil || id == uuid.Nil || id.String() != r.Cursor {
			return ErrInventoryInvalidInput
		}
	}
	return nil
}

func (r InventoryRequest) Limit() int {
	if r.PageSize == nil {
		return 20
	}
	return *r.PageSize
}

type InventoryEntry struct {
	EvidenceID       string    `json:"evidence_id"`
	CreatedAt        time.Time `json:"created_at"`
	Preview          string    `json:"preview"`
	PreviewTruncated bool      `json:"preview_truncated"`
}

type InventoryResult struct {
	Space      domain.MemorySpaceKind `json:"space"`
	Evidence   []InventoryEntry       `json:"evidence"`
	NextCursor string                 `json:"next_cursor,omitempty"`
}

type InventoryInput struct {
	TeamID     uuid.UUID
	Space      domain.MemorySpaceAccess
	Additional domain.MemorySpaceAccess
	Request    InventoryRequest
}

type InventoryRepository interface {
	ListEvidence(context.Context, InventoryInput) (*InventoryResult, error)
}

type InventoryService interface {
	ListEvidence(context.Context, InventoryRequest) (*InventoryResult, error)
}
