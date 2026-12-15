package recall

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

func TestInventoryRejectsInvalidAndUnauthorizedRequestsBeforeRead(t *testing.T) {
	private := domain.MemorySpaceAccess{ID: uuid.New(), Kind: domain.MemorySpacePrivate, Generation: 1}
	actor := requestctx.Actor{
		TeamID: uuid.New(), OwnerID: uuid.New(), Grants: []string{"read"},
		AllowedSpaces: []domain.MemorySpaceAccess{private},
	}
	svc := NewInventoryService(nil, nil)
	size := 0
	for _, req := range []recallcontract.InventoryRequest{
		{},
		{Space: "private", PageSize: &size},
		{Space: "private", Cursor: uuid.Nil.String()},
		{Space: "private", Cursor: "11111111-1111-1111-1111-11111111111A"},
	} {
		_, err := svc.ListEvidence(requestctx.WithActor(t.Context(), actor), req)
		require.ErrorIs(t, err, recallcontract.ErrInventoryInvalidInput)
	}
	for _, candidate := range []requestctx.Actor{
		{},
		{TeamID: actor.TeamID, OwnerID: actor.OwnerID, Grants: []string{"read"}},
		{TeamID: actor.TeamID, OwnerID: actor.OwnerID, AllowedSpaces: actor.AllowedSpaces},
		{TeamID: actor.TeamID, OwnerID: actor.OwnerID, Grants: actor.Grants, AllowedSpaces: []domain.MemorySpaceAccess{private, private}},
		{TeamID: actor.TeamID, OwnerID: actor.OwnerID, Grants: actor.Grants, AllowedSpaces: []domain.MemorySpaceAccess{{ID: private.ID, Kind: private.Kind}}},
	} {
		_, err := svc.ListEvidence(requestctx.WithActor(t.Context(), candidate), recallcontract.InventoryRequest{Space: "private"})
		require.ErrorIs(t, err, recallcontract.ErrInventoryAccessDenied)
	}
	_, err := svc.ListEvidence(t.Context(), recallcontract.InventoryRequest{Space: "private"})
	require.ErrorIs(t, err, recallcontract.ErrInventoryAccessDenied)
	ctx, cancel := context.WithCancel(requestctx.WithActor(t.Context(), actor))
	cancel()
	_, err = svc.ListEvidence(ctx, recallcontract.InventoryRequest{Space: "private"})
	require.ErrorIs(t, err, context.Canceled)
}

type timedOutInventory struct{}

func (timedOutInventory) ListEvidence(context.Context, recallcontract.InventoryInput) (*recallcontract.InventoryResult, error) {
	return nil, context.DeadlineExceeded
}

func TestMCPStageTimingInventoryDeadline(t *testing.T) {
	actor := requestctx.Actor{TeamID: uuid.New(), OwnerID: uuid.New(), Grants: []string{"read"}, AllowedSpaces: []domain.MemorySpaceAccess{{ID: uuid.New(), Kind: domain.MemorySpacePrivate, Generation: 1}}}
	ctx, scrape := timedRecallContext(requestctx.WithActor(t.Context(), actor), "list_evidence")
	_, err := NewInventoryService(timedOutInventory{}, nil).ListEvidence(ctx, recallcontract.InventoryRequest{Space: "private"})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Contains(t, scrape(), stageCount("list_evidence", "page_read", "deadline_exceeded", 1))
}
