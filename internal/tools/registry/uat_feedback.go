package registry

import (
	"context"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/recall"
)

const feedbackTimeFormat = "2006-01-02T15:04:05.999999999Z07:00"

func recordRecallFeedbackSnapshot(
	ctx context.Context,
	deps Dependencies,
	input map[string]any,
	req recall.RecallRequest,
	res *recall.RecallResult,
) bool {
	if res == nil || res.RecallID == "" || deps.Core.RecallFeedbackEvents == nil {
		return false
	}
	if !RecallFeedbackEnabled(ctx, deps.Core.RecallFeedbackConfig) || deps.Core.Metrics == nil {
		return false
	}
	degradation := map[string]any{}
	if res.Degradation != nil {
		if mapped, err := structToMap(res.Degradation); err == nil {
			degradation = mapped
		}
	}
	metadata := map[string]any{"result_schema": "v3.evidence_topic_refs.v1"}
	if len(res.DecisionStages) > 0 {
		metadata["decision_stages"] = res.DecisionStages
	}
	feedbackTiming := observability.StartMCPStage(ctx, "feedback_snapshot")
	err := deps.Core.RecallFeedbackEvents.RecordRecallSnapshot(ctx, domain.RecallFeedbackEvent{
		RecallID:         res.RecallID,
		RankingMethod:    res.RankingMethod,
		ToolName:         ToolRecallMemory,
		Query:            req.Query,
		ToolArgs:         recallFeedbackToolArgs(input, req),
		ResultRefs:       recall.FeedbackResultRefs(res),
		ContractVersion:  domain.ContractVersion,
		SearchState:      res.SearchState,
		Degradation:      degradation,
		SnapshotMetadata: metadata,
	})
	if err != nil && ctx.Err() == nil {
		feedbackTiming.End("degraded")
	} else {
		feedbackTiming.Finish(err)
	}
	if err != nil {
		recall.MarkFeedbackSnapshotUnavailable(res)
		return false
	}
	return true
}

func setRecallSuggestedActions(res *recall.RecallResult) {
	if res != nil {
		res.SuggestedActions = []recall.RecallSuggestedAction{}
	}
}

func submitRecallFeedback(ctx context.Context, deps Dependencies, input map[string]any) (map[string]any, error) {
	batch := recall.SubmitRecallFeedbackBatch(ctx, deps.Core.RecallFeedbackEvents, deps.Core.Metrics, recallFeedbackSubmissions(input))
	result := map[string]any{
		"recorded":       batch.Recorded,
		"recorded_count": batch.RecordedCount,
	}
	if batch.Failure != nil {
		result["partial_success"] = batch.Failure.PartialSuccess
		result["failed_index"] = batch.Failure.FailedIndex
		result["error"] = batch.Failure.Error
		result["error_code"] = batch.Failure.ErrorCode
		result["reason_code"] = batch.Failure.ReasonCode
		result["next_action"] = batch.Failure.NextAction
		result["remediation"] = batch.Failure.Remediation
	}
	return result, nil
}

func recallFeedbackSubmissions(input map[string]any) []domain.RecallFeedbackSubmission {
	recalls := objectArray(input["recalls"])
	out := make([]domain.RecallFeedbackSubmission, 0, len(recalls))
	for _, item := range recalls {
		out = append(out, domain.RecallFeedbackSubmission{
			RecallID:        stringInput(item["recall_event_id"]),
			Used:            boolInput(item["used"]),
			AnswerSupported: boolInput(item["answer_supported"]),
			Quality:         stringInput(item["quality"]),
			MissingContext:  boolInput(item["missing_context"]),
			Irrelevant:      boolInput(item["irrelevant"]),
			FeedbackComment: stringInput(item["feedback_comment"]),
			IrrelevantRefs:  recallFeedbackJudgedRefs(item["irrelevant_result_refs"]),
		})
	}
	return out
}

func recallFeedbackJudgedRefs(value any) []domain.RecallFeedbackJudgedResultRef {
	rawRefs := objectArray(value)
	refs := make([]domain.RecallFeedbackJudgedResultRef, 0, len(rawRefs))
	for _, raw := range rawRefs {
		rank, _ := intInput(raw["rank"])
		refs = append(refs, domain.RecallFeedbackJudgedResultRef{
			Type: stringInput(raw["type"]),
			ID:   stringInput(raw["id"]),
			Rank: rank,
		})
	}
	return refs
}

func recallFeedbackToolArgs(input map[string]any, req recall.RecallRequest) map[string]any {
	effective := map[string]any{
		"query": req.Query,
		"limit": req.Limit,
	}
	if req.TopicLimit != nil {
		effective["topic_limit"] = *req.TopicLimit
	}
	if len(req.TopicIDs) > 0 {
		effective["topic_ids"] = append([]string{}, req.TopicIDs...)
	}
	if req.ValidAt != nil {
		effective["valid_at"] = req.ValidAt.UTC().Format(feedbackTimeFormat)
	}
	if req.KnownAt != nil {
		effective["known_at"] = req.KnownAt.UTC().Format(feedbackTimeFormat)
	}
	if req.MetadataFilter != nil {
		effective["metadata_filter"] = req.MetadataFilter
	}
	if len(req.KnownEvidenceIDs) > 0 {
		effective["known_evidence_ids"] = append([]string(nil), req.KnownEvidenceIDs...)
	}
	return map[string]any{
		"input":     recallFeedbackInputCopy(input),
		"effective": effective,
	}
}

func recallFeedbackInputCopy(input map[string]any) map[string]any {
	out := map[string]any{}
	for _, key := range []string{
		"query",
		"limit",
		"valid_at",
		"known_at",
		"known_evidence_ids", "topic_ids", "topic_limit", "metadata_filter",
	} {
		if value, ok := input[key]; ok {
			out[key] = value
		}
	}
	return out
}
