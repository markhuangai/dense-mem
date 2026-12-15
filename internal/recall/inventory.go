package recall

import (
	"context"
	"errors"
	"log/slog"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

type inventoryService struct {
	repository recallcontract.InventoryRepository
	logger     observability.LogProvider
}

func NewInventoryService(repository recallcontract.InventoryRepository, logger observability.LogProvider) recallcontract.InventoryService {
	return &inventoryService{repository: repository, logger: logger}
}

func (s *inventoryService) ListEvidence(ctx context.Context, req recallcontract.InventoryRequest) (result *recallcontract.InventoryResult, err error) {
	requestctx.ReportProgress(ctx, requestctx.ProgressUpdate{Stage: "validating_input"})
	if err := req.Validate(); err != nil {
		return nil, err
	}
	actor, ok := requestctx.ActorFromContext(ctx)
	if !ok || actor.TeamID == uuid.Nil || actor.OwnerID == uuid.Nil {
		return nil, recallcontract.ErrInventoryAccessDenied
	}
	capabilities := domain.MemoryCapabilities(actor.Grants, actor.AllowedSpaces)
	readable := capabilities.Private.Read
	if req.Space == domain.MemorySpaceTeamShared {
		readable = capabilities.TeamShared.Read
	}
	if !readable {
		return nil, recallcontract.ErrInventoryAccessDenied
	}
	var selected domain.MemorySpaceAccess
	for _, space := range actor.AllowedSpaces {
		if space.Kind == req.Space {
			selected = space
		}
	}
	defer func() {
		attrs := []observability.LogAttr{
			observability.String("team_id", actor.TeamID.String()),
			observability.String("profile_id", actor.OwnerID.String()),
			observability.String("space_id", selected.ID.String()),
			observability.String("space", string(req.Space)),
			{Key: "page_size", Value: req.Limit()},
			{Key: "failed", Value: err != nil},
		}
		if result != nil {
			attrs = append(attrs,
				observability.LogAttr{Key: "returned_count", Value: len(result.Evidence)},
				observability.LogAttr{Key: "has_continuation", Value: result.NextCursor != ""},
			)
		}
		if s.logger == nil {
			return
		}
		if contextual, ok := s.logger.(observability.ContextLogProvider); ok {
			contextual.LogContext(ctx, slog.LevelDebug, "list_evidence", attrs...)
		} else {
			s.logger.Debug("list_evidence", attrs...)
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.repository == nil {
		return nil, errors.New("recall: inventory repository is required")
	}
	requestctx.ReportProgress(ctx, requestctx.ProgressUpdate{Stage: "reading_evidence"})
	pageTiming := observability.StartMCPStage(ctx, "page_read")
	result, err = s.repository.ListEvidence(ctx, recallcontract.InventoryInput{
		TeamID: actor.TeamID, Space: selected, Request: req,
	})
	pageTiming.Finish(err)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err == nil {
		requestctx.ReportProgress(ctx, requestctx.ProgressUpdate{Stage: "preparing_result"})
	}
	return result, err
}
