package topics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/service/semanticwrite"
	contract "github.com/markhuangai/dense-mem/internal/topics/contract"
)

func (s *MaintenanceService) WithTopicEmbeddings(repository contract.TopicEmbeddingRepository, provider semanticwrite.PlainBatchProvider, timeout time.Duration) *MaintenanceService {
	s.deps.TopicEmbeddings = repository
	s.deps.EmbeddingExecutor = semanticwrite.NewProviderExecutor(provider)
	if timeout <= 0 {
		timeout = s.deps.ProviderTimeout
	}
	s.deps.EmbeddingTimeout = timeout
	return s
}

func (s *MaintenanceService) backfillTopicEmbeddings(ctx context.Context, turn contract.MaintenanceTurn, batch contract.TopicEmbeddingBatch) (runErr error) {
	started := time.Now()
	claim := batch.Claim
	repo := s.deps.TopicEmbeddings
	opCtx, cancel := context.WithDeadline(ctx, turn.LeaseUntil.Add(-5*time.Second))
	defer cancel()
	opCtx = observability.WithExchangeScope(opCtx, observability.ExchangeScope{TeamID: turn.TeamID, RunID: turn.RunID, BatchID: claim.ID, OperationID: claim.ID})
	opCtx, recorder := s.attachDiagnosticRecorder(opCtx)
	// The embedding provider submits chunks in order and stops at the
	// first failure. Earlier chunks share the retry policy but not the cause.
	lastStart := 0
	exchangeFailed := false
	var accountingErr error
	// Keep the original storage failure for maintenance. Passing its network
	// cause to the embedding retry policy would resend the provider request.
	accountingFailure := func(err error) error {
		if accountingErr == nil {
			accountingErr = maintenanceStorageError(contract.ErrAccounting, err)
		}
		return contract.ErrAccounting
	}
	defer func() {
		finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer finishCancel()
		f := workFailure(runErr)
		claim.Failures = map[string]contract.WorkFailure{"": f}
		if exchangeFailed {
			for _, item := range batch.Topics[:lastStart] {
				claim.Failures[item.ID] = contract.WorkFailure{Reason: "embedding_batch_blocked", Transient: f.Transient, RetryAfter: f.RetryAfter}
			}
		}
		runErr = errors.Join(runErr, s.deps.Repository.CompleteMaintenanceBatch(finishCtx, *claim, contract.OrganizationResult{}, f.Reason, s.deps.Now()))
		if runErr != nil {
			runErr = errors.Join(runErr, s.deps.Repository.RecordMaintenanceFailure(finishCtx, turn.RunID, "topic_embedding_failed", s.deps.Now()))
			s.recordFailureDiagnostics(ctx, *claim, "topic_embedding_backfill", contract.OrganizationResult{}, "topic_embedding_failed", runErr, recorder)
			runErr = wrapMaintenanceTurnError(turn.RunID, claim.ID, turn.TeamID, "topic_embedding_backfill", runErr)
		}
	}()
	plan := semanticwrite.Plan{Fence: batch.Fence, Timeout: s.deps.EmbeddingTimeout}
	ids := make([]string, 0, len(batch.Topics))
	for _, item := range batch.Topics {
		ids = append(ids, item.ID)
		plan.Documents = append(plan.Documents, semanticwrite.Document{Hash: fmt.Sprintf("%s@%d", item.ID, item.Version), Text: item.Text})
	}
	opCtx = modelprovider.WithAdmissionCallback(opCtx, func(call context.Context) error {
		c := *claim
		start, end := modelprovider.EmbeddingRange(call, len(ids))
		if start < 0 || end > len(ids) || end <= start {
			return accountingFailure(contract.ErrAccounting)
		}
		lastStart = start
		c.Participants = ids[start:end]
		c.RequestIdentity = modelprovider.AdmissionIdentity(call)
		if err := repo.AdmitVectorExchange(call, c); err != nil {
			return accountingFailure(err)
		}
		return nil
	})
	opCtx = modelprovider.WithEmbeddingUsage(opCtx, func(call context.Context, tokens int64) error {
		if err := repo.RecordVectorUsage(call, *claim, tokens); err != nil {
			return accountingFailure(err)
		}
		return nil
	})
	result, err := s.deps.EmbeddingExecutor.Execute(opCtx, plan)
	exchangeFailed = err != nil
	committed := 0
	if accountingErr != nil {
		err = accountingErr
	} else if err == nil {
		committed, err = repo.CompleteTopicEmbeddingBatch(opCtx, turn, batch, result)
		err = maintenanceStorageError(errPublicationUnconfirmed, err)
	}
	if s.deps.Logger != nil {
		level, event, reason := slog.LevelInfo, "topic_embedding.backfill_completed", ""
		if err != nil {
			level, event, reason = slog.LevelError, "topic_embedding.backfill_failed", maintenanceDiagnosticError(err)
			if errors.Is(err, semanticwrite.ErrProviderUnavailable) || errors.Is(err, semanticwrite.ErrProviderTimeout) {
				level, reason = slog.LevelWarn, "provider_unavailable"
			} else if errors.Is(err, semanticwrite.ErrProviderResponseInvalid) {
				reason = "provider_response_invalid"
			}
		}
		failure := workFailure(err)
		s.deps.Logger.Log(opCtx, level, event, "team_id", turn.TeamID, "space_id", turn.SpaceID,
			"space_generation", turn.Generation, "run_id", turn.RunID, "batch_id", claim.ID,
			"stage", "topic_embedding_backfill", "topic_ids", ids, "embedding_contract_id", batch.Fence.EmbeddingContractID,
			"expected_dimensions", batch.Fence.Dimensions, "committed_count", committed, "stale_count", len(batch.Topics)-committed,
			"reason_code", reason, "provider_reason", failure.Reason, "retry_after_ms", failure.RetryAfter.Milliseconds(), "transient", failure.Transient, "duration_ms", time.Since(started).Milliseconds(), "error", err)
	}
	return err
}
