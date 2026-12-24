package topics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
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
	batchID := uuid.NewString()
	if batch.Claim != nil {
		batchID = batch.Claim.ID
	}
	opCtx, cancel := context.WithDeadline(ctx, turn.LeaseUntil.Add(-5*time.Second))
	defer cancel()
	opCtx = observability.WithExchangeScope(opCtx, observability.ExchangeScope{TeamID: turn.TeamID, RunID: turn.RunID, BatchID: batchID, OperationID: batchID})
	opCtx, recorder := s.attachDiagnosticRecorder(opCtx)
	// The embedding provider submits chunks in order and stops at the
	// first failure. Earlier chunks share the retry policy but not the cause.
	lastStart := 0
	exchangeFailed := false
	var accountingErr error
	defer func() {
		finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer finishCancel()
		if batch.Claim != nil {
			f := workFailure(runErr)
			batch.Claim.Failures = map[string]contract.WorkFailure{"": f}
			if exchangeFailed {
				for _, item := range batch.Topics[:lastStart] {
					batch.Claim.Failures[item.ID] = contract.WorkFailure{Reason: "embedding_batch_blocked", Transient: f.Transient, RetryAfter: f.RetryAfter}
				}
			}
			runErr = errors.Join(runErr, s.deps.Repository.CompleteMaintenanceBatch(finishCtx, *batch.Claim, contract.OrganizationResult{}, f.Reason, s.deps.Now()))
		}
		if runErr != nil {
			runErr = errors.Join(runErr, s.deps.Repository.RecordMaintenanceFailure(finishCtx, turn.RunID, "topic_embedding_failed", s.deps.Now()))
		}
		runErr = errors.Join(runErr, s.deps.Repository.ReleaseMaintenanceTurn(finishCtx, turn))
		if runErr != nil {
			s.recordFailureDiagnostics(ctx, contract.MaintenanceClaim{
				ID: batchID, Kind: "topic_embedding", RunID: turn.RunID, TeamID: turn.TeamID, SpaceID: turn.SpaceID, Generation: turn.Generation,
			}, "topic_embedding_backfill", contract.OrganizationResult{FailureCode: "topic_embedding_failed"}, "topic_embedding_failed", runErr, recorder)
			runErr = wrapMaintenanceTurnError(turn.RunID, batchID, turn.TeamID, "topic_embedding_backfill", runErr)
		}
	}()
	plan := semanticwrite.Plan{Fence: batch.Fence, Timeout: s.deps.EmbeddingTimeout}
	ids := make([]string, 0, len(batch.Topics))
	for _, item := range batch.Topics {
		ids = append(ids, item.ID)
		plan.Documents = append(plan.Documents, semanticwrite.Document{Hash: fmt.Sprintf("%s@%d", item.ID, item.Version), Text: item.Text})
	}
	if batch.Claim != nil {
		recorder, ok := s.deps.TopicEmbeddings.(contract.VectorAccounting)
		if !ok {
			return contract.ErrAccounting
		}
		opCtx = modelprovider.WithAdmissionCallback(opCtx, func(call context.Context) error {
			c := *batch.Claim
			start, end := modelprovider.EmbeddingRange(call, len(ids))
			if start < 0 || end > len(ids) || end <= start {
				return contract.ErrAccounting
			}
			c.Participants = ids[start:end]
			c.RequestIdentity = modelprovider.AdmissionIdentity(call)
			if err := recorder.AdmitVectorExchange(call, c); err != nil {
				accountingErr = maintenanceStorageError(contract.ErrAccounting, err)
				return accountingErr
			}
			lastStart = start
			return nil
		})
		opCtx = modelprovider.WithEmbeddingUsage(opCtx, func(call context.Context, tokens int64) error {
			accountingErr = maintenanceStorageError(contract.ErrAccounting, recorder.RecordVectorUsage(call, *batch.Claim, tokens))
			return accountingErr
		})
	}
	result, err := s.deps.EmbeddingExecutor.Execute(opCtx, plan)
	exchangeFailed = err != nil && accountingErr == nil
	committed := 0
	if accountingErr != nil {
		err = accountingErr
	} else if err == nil {
		committed, err = s.deps.TopicEmbeddings.CompleteTopicEmbeddingBatch(opCtx, turn, batch, result)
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
		s.deps.Logger.Log(opCtx, level, event, "team_id", turn.TeamID, "space_id", turn.SpaceID,
			"space_generation", turn.Generation, "run_id", turn.RunID, "batch_id", batchID,
			"stage", "topic_embedding_backfill", "topic_ids", ids, "embedding_contract_id", batch.Fence.EmbeddingContractID,
			"expected_dimensions", batch.Fence.Dimensions, "committed_count", committed, "stale_count", len(batch.Topics)-committed,
			"reason_code", reason, "provider_reason", workFailure(err).Reason, "retry_after_ms", workFailure(err).RetryAfter.Milliseconds(), "transient", workFailure(err).Transient, "duration_ms", time.Since(started).Milliseconds(), "error", err)
	}
	return err
}
