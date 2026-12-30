package main

import (
	"encoding/json"

	"github.com/markhuangai/dense-mem/internal/evalharness"
)

func timeoutStatus(status int) bool { return status == 408 || status == 504 || status == 524 }

func decisionStage(workload string) string {
	switch workload {
	case "topic_assignment":
		return "foreground_assignment"
	case "remember_assessment", "remember_security", "remember_deduplication", "remember_conflict":
		return "intake_assessment"
	case "recall_reranking", "recall_evidence_assessment", "evidence_equivalence":
		return workload
	default:
		return "other_decision"
	}
}

// Recover presence from a fully reassembled protected response. A normalized
// Decision receipt cannot distinguish omitted cached tokens from a true zero.
func reportedUsage(body []byte) evalharness.Dispatch {
	type details struct {
		Cached *int64 `json:"cached_tokens"`
	}
	var response struct {
		Usage struct {
			Input      *int64   `json:"input_tokens"`
			Output     *int64   `json:"output_tokens"`
			Total      *int64   `json:"total_tokens"`
			Prompt     *int64   `json:"prompt_tokens"`
			Completion *int64   `json:"completion_tokens"`
			Chat       details  `json:"prompt_tokens_details"`
			Decision   details  `json:"input_tokens_details"`
			USD        *float64 `json:"cost_usd"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &response) != nil {
		return evalharness.Dispatch{}
	}
	u := response.Usage
	d := evalharness.Dispatch{Input: u.Input, Output: u.Output, Total: u.Total, Cached: u.Decision.Cached, CostUSD: u.USD}
	if u.Prompt != nil || u.Completion != nil {
		d.Input, d.Output, d.Cached = u.Prompt, u.Completion, u.Chat.Cached
	}
	return d
}
