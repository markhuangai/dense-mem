package transfer

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/markhuangai/dense-mem/internal/observability"
	"time"

	"github.com/google/uuid"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
	semantic "github.com/markhuangai/dense-mem/internal/semanticwrite/contract"
)

type RebuildConfiguration struct {
	Contract            SearchContract
	ProviderFingerprint string
	Fence               semantic.Fence
	Timeout             time.Duration
	ActiveContract      search.ActiveSearchContract
}

type RebuildBatch struct {
	ID             uuid.UUID
	ConsentVersion string
	Plan           semantic.Plan
	InputTokens    int64
	EstimatedCost  *float64
	CostCurrency   string
	UnpricedReason string
}

type RebuildRepository interface {
	BeginRebuildBatch(context.Context, Job, RebuildConfiguration) (*RebuildBatch, error)
	CompleteRebuildBatch(context.Context, Job, RebuildBatch, semantic.Result) error
	MarkRebuildAmbiguous(context.Context, Job, RebuildBatch) error
}

type EmbeddingExecutor interface {
	Execute(context.Context, semantic.Plan) (semantic.Result, error)
}

type SearchRebuilder struct {
	repo          RebuildRepository
	executor      EmbeddingExecutor
	configuration func(context.Context) (RebuildConfiguration, error)
	logger        observability.LogProvider
}

func NewSearchRebuilder(repo RebuildRepository, executor EmbeddingExecutor, configuration func(context.Context) (RebuildConfiguration, error), loggers ...observability.LogProvider) *SearchRebuilder {
	result := &SearchRebuilder{repo: repo, executor: executor, configuration: configuration}
	if len(loggers) > 0 {
		result.logger = loggers[0]
	}
	return result
}

func (r *SearchRebuilder) RebuildBatch(ctx context.Context, job Job) (bool, error) {
	config, err := r.configuration(ctx)
	if err != nil {
		return false, err
	}
	if job.Manifest == nil || job.RebuildReview == nil || job.RebuildApproved != job.RebuildReview.Version || config.ProviderFingerprint != job.RebuildReview.ProviderFingerprint || config.Contract.Fingerprint != job.RebuildReview.Contract.Fingerprint {
		return false, ErrStale
	}
	batch, err := r.repo.BeginRebuildBatch(ctx, job, config)
	if err != nil {
		return false, err
	}
	if batch == nil {
		r.batchLog(ctx, job, nil, "transfer_rebuild_ready", nil, 0)
		return true, nil
	}
	ctx = observability.WithControlOperator(ctx, observability.ControlOperatorContext{IdentityID: job.Actor.IdentityID, Class: job.Actor.Class})
	ctx = observability.WithTransferContext(ctx, observability.TransferContext{PairingID: job.PairingID, JobID: job.ID, OperationID: batch.ID, SourceID: job.Review.Source.ID, DestinationID: job.Review.Destination.ID, Phase: string(job.Phase)})
	started := time.Now()
	r.batchLog(ctx, job, batch, "transfer_rebuild_batch_started", nil, 0)
	result, err := r.executor.Execute(ctx, batch.Plan)
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if saveErr := r.repo.MarkRebuildAmbiguous(cleanup, job, *batch); saveErr != nil {
			return false, saveErr
		}
		r.batchLog(cleanup, job, batch, "transfer_rebuild_batch_unknown", err, time.Since(started))
		return false, fmt.Errorf("%w: %w", ErrProviderOutcomeUnknown, err)
	}
	if err := r.repo.CompleteRebuildBatch(ctx, job, *batch, result); err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if saveErr := r.repo.MarkRebuildAmbiguous(cleanup, job, *batch); saveErr != nil {
			return false, saveErr
		}
		r.batchLog(cleanup, job, batch, "transfer_rebuild_batch_unknown", err, time.Since(started))
		return false, fmt.Errorf("%w: %w", ErrProviderOutcomeUnknown, err)
	}
	r.batchLog(ctx, job, batch, "transfer_rebuild_batch_committed", nil, time.Since(started))
	return false, nil
}

func RebuildReviewVersion(job Job, review RebuildReview) (string, error) {
	if job.Manifest == nil {
		return "", ErrIntegrity
	}
	review.Version = ""
	raw, err := json.Marshal(struct {
		Snapshot Manifest      `json:"snapshot"`
		Review   RebuildReview `json:"review"`
	}{*job.Manifest, review})
	if err != nil {
		return "", err
	}
	return Digest(raw), nil
}

func (r *SearchRebuilder) batchLog(ctx context.Context, job Job, batch *RebuildBatch, event string, cause error, elapsed time.Duration) {
	if r.logger == nil {
		return
	}
	pricing := "not_required"
	if batch != nil {
		pricing = "unknown"
		if batch.EstimatedCost != nil {
			pricing = "configured"
		}
	}
	attrs := []observability.LogAttr{observability.String("transfer_id", job.ID.String()), observability.String("pairing_id", job.PairingID.String()), observability.String("phase", string(job.Phase)), observability.Int("elapsed_ms", int(elapsed/time.Millisecond)), observability.String("usage", "unavailable"), observability.String("pricing", pricing)}
	if batch != nil {
		var bytes int
		for _, document := range batch.Plan.Documents {
			bytes += len(document.Text)
		}
		attrs = append(attrs, observability.String("batch_id", batch.ID.String()), observability.String("consent_version", batch.ConsentVersion), observability.Int("documents", len(batch.Plan.Documents)), observability.Int("input_bytes", bytes), observability.String("model", batch.Plan.Fence.Model), observability.Int("dimensions", batch.Plan.Fence.Dimensions))
		attrs = append(attrs, observability.LogAttr{Key: "estimated_input_tokens", Value: batch.InputTokens}, observability.String("token_estimate_method", EmbeddingTokenEstimateMethod), observability.String("cost_currency", batch.CostCurrency))
		if batch.EstimatedCost != nil {
			attrs = append(attrs, observability.LogAttr{Key: "estimated_cost", Value: *batch.EstimatedCost})
		} else {
			attrs = append(attrs, observability.String("unpriced_reason", batch.UnpricedReason))
		}
	}
	if job.RebuildReview != nil {
		attrs = append(attrs, observability.String("consent_id", job.RebuildReview.ID.String()), observability.String("provider", job.RebuildReview.Contract.Provider), observability.LogAttr{Key: "approved_private_documents", Value: job.RebuildReview.PrivateDocuments})
	}
	if logger, ok := r.logger.(observability.ContextLogProvider); ok {
		if cause != nil {
			logger.ErrorContext(ctx, event, cause, attrs...)
		} else {
			logger.DebugContext(ctx, event, attrs...)
		}
		return
	}
	if cause != nil {
		r.logger.Error(event, cause, attrs...)
	} else {
		r.logger.Debug(event, attrs...)
	}
}
