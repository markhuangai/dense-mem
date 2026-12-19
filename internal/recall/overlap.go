package recall

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

type preparedBranch struct {
	text  *recallcontract.LexicalCandidates
	depth int // Actual early lexical read, even if the embedding or active index changes.
	err   error
}

func (s *recallService) canOverlap(req recallExecutionRequest) bool {
	return s.profile.Overlap() && !s.expansionEnabled && !req.organizationEnabled && !req.organizationConfigDegraded &&
		!req.recallEmbeddingReady && !s.disableQueryEmbedding && s.provider != nil && req.Query != "" &&
		req.ValidAt == nil && req.KnownAt == nil && req.TopicIDs == nil && len(req.MetadataFilter) == 0 && len(req.KnownEvidenceIDs) == 0
}

func (s *recallService) prepareRecall(ctx context.Context, actor requestctx.Actor, req *recallExecutionRequest, reader recallcontract.LexicalRepository) error {
	requestctx.ReportProgress(ctx, requestctx.ProgressUpdate{Stage: "recall_contract"})
	contract, err := s.search.GetActiveSearchContract(ctx)
	if err != nil {
		return err
	}
	if contract == nil {
		return fmt.Errorf("recall: missing active search contract")
	}
	req.recallContract = contract
	req.prepared = make(map[string]preparedBranch)
	depth := recallOverfetchLimit(req.Limit)
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(done)
		embedCtx := observability.WithAIOperation(work, observability.AIOperationRecallEmbedding, 1)
		req.recallEmbedding, req.recallEmbeddingDegradation = s.queryEmbedding(embedCtx, contract, req.Query)
	}()
	requestctx.ReportProgress(work, requestctx.ProgressUpdate{Stage: "recall_search"})
	for _, space := range recallBranches(actor) {
		input := recallcontract.RecallEvidenceInput{TeamID: actor.TeamID.String(), SpaceID: branchID(space), SpaceKind: branchKind(space), Query: req.Query, Limit: req.Limit, TextPlan: req.textPlan}
		var branch preparedBranch
		branch.err = validateRecallEvidenceInput(input)
		if branch.err == nil {
			lexicalTiming := observability.StartMCPStage(work, "lexical")
			branch.depth = depth
			branch.text, branch.err = reader.ReadLexicalCandidates(withRecallBranch(work, space), input, contract, depth)
			if branch.err == nil && branch.text != nil && branch.text.ReadLimit > 0 {
				branch.depth = branch.text.ReadLimit
			}
			lexicalTiming.Finish(branch.err)
		}
		if branch.err != nil && domain.MemorySpaceKind(input.SpaceKind) != domain.MemorySpacePrivate {
			err = fmt.Errorf("recall: search evidence: %w", branch.err)
			cancel()
			break
		}
		req.prepared[input.SpaceID] = branch
	}
	joinTiming := observability.StartMCPStage(ctx, "join")
	join := time.Now()
	<-done
	joinTiming.Finish(work.Err())
	req.recallEmbeddingReady = true
	s.logTopics(ctx, slog.LevelDebug, "recall_overlap", []observability.LogAttr{observability.String("team_id", actor.TeamID.String()),
		observability.String("contract", contract.EmbeddingContractID), observability.String("generation", contract.SearchIndexGenerationID),
		observability.Int("lexical_us", int(join.Sub(start).Microseconds())), observability.Int("join_us", int(time.Since(join).Microseconds())),
		observability.LogAttr{Key: "cancelled", Value: ctx.Err() != nil}, observability.LogAttr{Key: "failed", Value: err != nil}})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
