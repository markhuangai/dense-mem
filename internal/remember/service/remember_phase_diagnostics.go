package service

import (
	"context"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	repository "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/observability"
)

func (p *rememberSynchronousProcessor) observeRememberPhase(ctx context.Context, input RememberProcessRequest, attemptID, phase string, err error, started time.Time, diagnostics map[string]any, extra ...observability.LogAttr) {
	duration := time.Since(started)
	outcome := rememberMetricPhaseOutcome(err)
	stage := phase
	if phase == "duplicate_embedding" {
		stage = "duplicate_preparation"
	}
	observability.RecordMCPStage(ctx, stage, started, err)
	metricPhase := phase
	if phase == "duplicate_embedding" {
		metricPhase = "embedding"
	}
	observability.RecordRememberPhase(p.metrics, metricPhase, outcome, duration)
	if p.logger == nil {
		return
	}
	attrs := []observability.LogAttr{
		observability.String("team_id", input.TeamID),
		observability.String("owner_profile_id", input.OwnerProfileID),
		observability.String("attempt_id", attemptID),
		observability.String("correlation_id", rememberProcessCorrelationID(input.Metadata)),
		observability.String("phase", phase),
		observability.String("outcome", outcome),
		{Key: "duration_ms", Value: duration.Milliseconds()},
	}
	if diagnostics != nil {
		attrs = append(attrs, observability.LogAttr{Key: "assessor_diagnostics", Value: diagnostics})
	}
	attrs = append(attrs, extra...)
	if contextual, ok := p.logger.(observability.ContextLogProvider); ok {
		contextual.InfoContext(ctx, "remember_phase_completed", attrs...)
	} else {
		p.logger.Info("remember_phase_completed", attrs...)
	}
}

// rememberCommitDocumentAttrs summarizes the search documents a commit wrote,
// so a slow or failed commit can be attributed from logs alone.
func rememberCommitDocumentAttrs(committed *repository.SynchronousRememberCommitResult) []observability.LogAttr {
	if committed == nil {
		return nil
	}
	current, notRequired := 0, 0
	for _, document := range committed.SearchDocuments {
		switch document.SearchState {
		case string(domain.SearchProjectionCurrent):
			current++
		case string(domain.SearchProjectionNotRequired):
			notRequired++
		}
	}
	return []observability.LogAttr{
		observability.Int("document_count", len(committed.SearchDocuments)),
		observability.Int("documents_current", current),
		observability.Int("documents_not_required", notRequired),
		{Key: "search_documents_ms", Value: committed.SearchDocumentsDuration.Milliseconds()},
	}
}
