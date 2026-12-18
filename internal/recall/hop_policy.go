package recall

import (
	"context"
	"errors"
	"log/slog"

	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

// Validation of the protected strategy is separate from enablement: even an
// admitted generation-hop runner may not turn on the production service.
var errHopPolicyMismatch = errors.New("recall: cannot verify the bound evaluation retrieval strategy")

func (s *recallService) hopPolicy(ctx context.Context) (bool, *RecallDegradationResult, error) {
	if err := ctx.Err(); err != nil {
		return false, nil, err
	}
	want := s.hop.EvaluationExpected
	// Both public transports stamp the verified marker only after successful
	// authentication. IDs alone do not authorize a system DB read. Leave the
	// no-provider ordinary service (used by internal callers) unchanged.
	if (s.hop.ReadEnabled != nil || want != nil) && !requestctx.AuthenticationVerifiedFromContext(ctx) {
		reason, disposition := hopRequiredFailure(ctx, requestctx.ErrRecallReadDenied)
		s.logTopics(ctx, slog.LevelWarn, "recall_hop_failed", []observability.LogAttr{observability.String("reason", reason), observability.String("disposition", disposition)})
		return false, nil, requestctx.ErrRecallReadDenied
	}
	if s.hop.ReadEnabled == nil {
		if want != nil {
			return false, nil, errHopPolicyMismatch
		}
		return false, nil, nil
	}
	enabled, err := s.hop.ReadEnabled(ctx)
	if ctx.Err() != nil {
		return false, nil, ctx.Err()
	}
	if errors.Is(err, context.Canceled) {
		return false, nil, context.Canceled
	}
	if want != nil && (err != nil || *want != enabled) {
		return false, nil, errHopPolicyMismatch
	}
	if err != nil {
		return false, &RecallDegradationResult{Optional: true, Frontier: "evidence", Code: "recall_hop_settings_unavailable", Message: "Multi-hop Recall was skipped because its setting could not be verified."}, nil
	}
	return enabled, nil, nil
}
