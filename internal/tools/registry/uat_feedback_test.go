package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	recallapp "github.com/markhuangai/dense-mem/internal/recall"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/stretchr/testify/require"
)

func TestBuildActiveRecallRecordsFeedbackSnapshot(t *testing.T) {
	recorder := &stubRecallFeedbackRecorder{}
	reg, err := BuildActive(Dependencies{
		Core: CoreDependencies{
			RecallFeedbackConfig: stubRecallFeedbackConfig{enabled: true},
			RecallFeedbackEvents: recorder,
			Metrics:              observability.NewInMemoryDiscoverabilityMetrics(),
		},
		RecallBindings: RecallBindings{Service: &stubRecallService{}},
	})
	if err != nil {
		t.Fatalf("BuildActive: %v", err)
	}
	recall, _ := reg.Get(ToolRecallMemory)
	out, err := recall.Invoke(contractInvokeContext("read"), "ignored-profile", map[string]any{
		"query": "PostgreSQL memory",
	})
	if err != nil {
		t.Fatalf("recall_memory.Invoke: %v", err)
	}
	if out["recall_id"] != "rec-canonical" {
		t.Fatalf("recall_id = %#v, want rec-canonical", out["recall_id"])
	}
	for _, action := range out["suggested_actions"].([]recallapp.RecallSuggestedAction) {
		require.NotEqual(t, ToolSubmitRecallSessionFeedback, action.Tool)
	}
	if len(recorder.snapshots) != 1 {
		t.Fatalf("snapshots = %d; want 1", len(recorder.snapshots))
	}
	snapshot := recorder.snapshots[0]
	if snapshot.ContractVersion != domain.ContractVersion || snapshot.SearchState != string(domain.SearchProjectionCurrent) {
		t.Fatalf("snapshot metadata = %+v", snapshot)
	}
	if got := snapshot.SnapshotMetadata["result_schema"]; got != "v3.evidence_topic_refs.v1" {
		t.Fatalf("snapshot result schema = %#v", got)
	}
	if len(snapshot.ResultRefs) != 1 {
		t.Fatalf("snapshot refs = %+v; want Evidence only", snapshot.ResultRefs)
	}
	if snapshot.ResultRefs[0].Type != domain.RecallFeedbackResultTypeEvidence || snapshot.ResultRefs[0].ID != "evidence-canonical" {
		t.Fatalf("evidence ref = %+v", snapshot.ResultRefs[0])
	}

}

func TestBuildActiveRecallReportsFeedbackSnapshotFailure(t *testing.T) {
	reg, err := BuildActive(Dependencies{
		Core: CoreDependencies{
			RecallFeedbackConfig: stubRecallFeedbackConfig{enabled: true},
			RecallFeedbackEvents: &stubRecallFeedbackRecorder{err: errors.New("snapshot unavailable")},
			Metrics:              observability.NewInMemoryDiscoverabilityMetrics(),
		},
		RecallBindings: RecallBindings{Service: &stubRecallService{}},
	})
	if err != nil {
		t.Fatalf("BuildActive: %v", err)
	}
	recall, _ := reg.Get(ToolRecallMemory)
	out, err := recall.Invoke(contractInvokeContext("read"), "ignored-profile", map[string]any{"query": "PostgreSQL memory"})
	if err != nil {
		t.Fatalf("recall_memory.Invoke: %v", err)
	}
	if out["recall_id"] != "rec-canonical" {
		t.Fatalf("recall_id = %#v; want preserved", out["recall_id"])
	}
	degradations, ok := out["degradations"].([]recallapp.RecallDegradationResult)
	if !ok || len(degradations) != 1 || degradations[0].Frontier != "feedback" || degradations[0].Code != "recall_feedback_snapshot_unavailable" {
		t.Fatalf("degradations = %#v", out["degradations"])
	}
	if actions := out["suggested_actions"].([]recallapp.RecallSuggestedAction); len(actions) != 0 {
		t.Fatalf("suggested_actions = %#v; unavailable feedback must not be suggested", actions)
	}
	serialized, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal output: %v", err)
	}
	var wireOutput map[string]any
	if err := json.Unmarshal(serialized, &wireOutput); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	if err := ValidateInput(Tool{InputSchema: recall.OutputSchema}, wireOutput); err != nil {
		t.Fatalf("validate output: %v", err)
	}
}

func TestBuildActiveSubmitRecallSessionFeedbackRecordsFeedback(t *testing.T) {
	recorder := &stubRecallFeedbackRecorder{}
	metrics := observability.NewInMemoryDiscoverabilityMetrics()
	reg, err := BuildActive(Dependencies{
		Core: CoreDependencies{
			RecallFeedbackConfig: stubRecallFeedbackConfig{enabled: true},
			RecallFeedbackEvents: recorder,
			Metrics:              metrics,
		},
	})
	if err != nil {
		t.Fatalf("BuildActive: %v", err)
	}
	submit, _ := reg.Get(ToolSubmitRecallSessionFeedback)
	out, err := submit.Invoke(contractInvokeContext("write"), "ignored-profile", map[string]any{
		"recalls": []any{map[string]any{
			"recall_event_id":  "rec-canonical",
			"used":             true,
			"answer_supported": true,
			"quality":          "high",
			"missing_context":  false,
			"irrelevant":       false,
			"irrelevant_result_refs": []any{map[string]any{
				"type": "evidence",
				"id":   "evidence-canonical",
				"rank": 1,
			}},
		}},
	})
	if err != nil {
		t.Fatalf("submit_recall_session_feedback.Invoke: %v", err)
	}
	if out["recorded"] != true || out["recorded_count"] != 1 {
		t.Fatalf("submit output = %#v", out)
	}
	if len(recorder.feedback) != 1 {
		t.Fatalf("feedback submissions = %d; want 1", len(recorder.feedback))
	}
	feedback := recorder.feedback[0]
	if feedback.RecallID != "rec-canonical" || !feedback.Used || !feedback.AnswerSupported || feedback.Quality != "high" {
		t.Fatalf("feedback submission = %+v", feedback)
	}
	if len(feedback.IrrelevantRefs) != 1 || feedback.IrrelevantRefs[0].Type != domain.RecallFeedbackResultTypeEvidence || feedback.IrrelevantRefs[0].ID != "evidence-canonical" {
		t.Fatalf("irrelevant refs = %+v", feedback.IrrelevantRefs)
	}
	if got := len(metrics.RecallFeedbackSamples()); got != 1 {
		t.Fatalf("metrics feedback samples = %d; want 1", got)
	}
}

func TestBuildActiveSubmitRecallSessionFeedbackReportsPartialSuccess(t *testing.T) {
	recorder := &stubRecallFeedbackRecorder{failAfter: 1}
	reg, err := BuildActive(Dependencies{
		Core: CoreDependencies{
			RecallFeedbackConfig: stubRecallFeedbackConfig{enabled: true},
			RecallFeedbackEvents: recorder,
			Metrics:              observability.NewInMemoryDiscoverabilityMetrics(),
		},
	})
	if err != nil {
		t.Fatalf("BuildActive: %v", err)
	}
	submit, _ := reg.Get(ToolSubmitRecallSessionFeedback)
	out, err := submit.Invoke(contractInvokeContext("write"), "ignored-profile", map[string]any{
		"recalls": []any{
			map[string]any{
				"recall_event_id":  "rec-canonical-a",
				"used":             true,
				"answer_supported": true,
				"quality":          "high",
			},
			map[string]any{
				"recall_event_id":  "rec-canonical-b",
				"used":             true,
				"answer_supported": false,
				"quality":          "low",
				"feedback_comment": "The recall missed the relevant correction.",
			},
		},
	})
	if err != nil {
		t.Fatalf("submit_recall_session_feedback.Invoke: %v", err)
	}
	if out["recorded"] != true || out["recorded_count"] != 1 || out["partial_success"] != true || out["failed_index"] != 1 {
		t.Fatalf("partial submit output = %#v", out)
	}
	if len(recorder.feedback) != 1 || recorder.feedback[0].RecallID != "rec-canonical-a" {
		t.Fatalf("feedback submissions = %#v", recorder.feedback)
	}
}

func TestBuildActiveSubmitRecallSessionFeedbackClassifiesFailureOwnership(t *testing.T) {
	for _, test := range []struct {
		name       string
		err        error
		errorCode  string
		reasonCode string
		nextAction string
	}{
		{name: "persistence", err: errors.New("database unavailable"), errorCode: "degraded", reasonCode: "feedback_persistence_failed", nextAction: "retry_same_request"},
		{name: "invalid reference", err: recallapp.ErrRecallFeedbackEventNotFound, errorCode: "invalid_input", reasonCode: "reference_not_found", nextAction: "correct_and_resubmit"},
		{name: "invalid result reference", err: recallapp.ErrRecallFeedbackInvalidResultRef, errorCode: "invalid_input", reasonCode: "result_reference_invalid", nextAction: "correct_and_resubmit"},
		{name: "invalid feedback", err: recallapp.ErrRecallFeedbackInvalidInput, errorCode: "invalid_input", reasonCode: "invalid_feedback", nextAction: "correct_and_resubmit"},
		{name: "cancelled", err: context.Canceled, errorCode: "degraded", reasonCode: "request_cancelled", nextAction: "stop"},
	} {
		t.Run(test.name, func(t *testing.T) {
			reg, err := BuildActive(Dependencies{
				Core: CoreDependencies{
					RecallFeedbackEvents: &stubRecallFeedbackRecorder{err: test.err},
					Metrics:              observability.NewInMemoryDiscoverabilityMetrics(),
				},
			})
			require.NoError(t, err)
			submit, ok := reg.Get(ToolSubmitRecallSessionFeedback)
			require.True(t, ok)
			out, err := submit.Invoke(contractInvokeContext("write"), "ignored-profile", map[string]any{
				"recalls": []any{map[string]any{
					"recall_event_id":  "rec-canonical",
					"used":             true,
					"answer_supported": true,
					"quality":          "high",
				}},
			})
			require.NoError(t, err)
			require.Equal(t, test.errorCode, out["error_code"])
			require.Equal(t, test.reasonCode, out["reason_code"])
			require.Equal(t, test.nextAction, out["next_action"])
			require.NotEmpty(t, out["remediation"])
		})
	}
}

func TestRecallFeedbackSnapshotHelpersCoverOptionalBranches(t *testing.T) {
	knownAt := time.Date(2026, 7, 17, 15, 0, 0, 0, time.FixedZone("offset", 3600))
	args := recallFeedbackToolArgs(map[string]any{
		"known_at": knownAt.Format(time.RFC3339), "valid_at": "retired",
		"query":              "PostgreSQL memory",
		"metadata_filter":    map[string]any{"project.id": "  Café 🧭  "},
		"known_evidence_ids": []any{"evidence-canonical"},
		"topic_ids":          []any{"topic-canonical"},
		"contract_version":   "should not persist",
		"include_evidence":   true,
		"use_communities":    true,
		"ignored":            "not persisted",
	}, recallapp.RecallRequest{
		Query:            "PostgreSQL memory",
		MetadataFilter:   map[string]string{"project.id": "  Café 🧭  "},
		Limit:            7,
		KnownAt:          &knownAt,
		KnownEvidenceIDs: []string{"evidence-canonical"},
		TopicIDs:         []string{"topic-canonical"},
	})
	input := args["input"].(map[string]any)
	if _, ok := input["ignored"]; ok {
		t.Fatalf("input copy persisted ignored key: %#v", input)
	}
	for _, key := range []string{"contract_version", "include_evidence", "use_communities"} {
		if _, ok := input[key]; ok {
			t.Fatalf("input copy persisted legacy key %q: %#v", key, input)
		}
	}
	effective := args["effective"].(map[string]any)
	require.Equal(t, map[string]any{"project.id": "  Café 🧭  "}, input["metadata_filter"])
	require.Equal(t, map[string]string{"project.id": "  Café 🧭  "}, effective["metadata_filter"])
	require.Equal(t, knownAt.Format(time.RFC3339), input["known_at"])
	require.Equal(t, knownAt.UTC().Format(feedbackTimeFormat), effective["known_at"])
	require.NotContains(t, input, "valid_at")
	require.NotContains(t, effective, "valid_at")
	for _, key := range []string{"contract_version", "include_evidence", "use_communities"} {
		if _, ok := effective[key]; ok {
			t.Fatalf("effective args persisted legacy key %q: %#v", key, effective)
		}
	}

	refs := recallapp.FeedbackResultRefs(&recallapp.RecallResult{RelatedTopics: []recallcontract.RelatedTopic{{TopicID: "topic-canonical", Rank: 1}}})
	require.Equal(t, []domain.RecallFeedbackResultRef{{Type: domain.RecallFeedbackResultTypeTopic, ID: "topic-canonical", Rank: 1, Tier: "topic", StatusAtRecall: "current"}}, refs)
	if refs := recallapp.FeedbackResultRefs(nil); len(refs) != 0 {
		t.Fatalf("nil result refs = %+v", refs)
	}

	recorder := &stubRecallFeedbackRecorder{err: errors.New("record failed")}
	res := &recallapp.RecallResult{
		RecallID: "rec-canonical",
		Results:  []recallapp.RecallResultItem{{EvidenceID: "evidence-canonical", Rank: 1}},
	}
	recordRecallFeedbackSnapshot(context.Background(), Dependencies{
		Core: CoreDependencies{
			RecallFeedbackConfig: stubRecallFeedbackConfig{enabled: true},
			RecallFeedbackEvents: recorder,
			Metrics:              observability.NewInMemoryDiscoverabilityMetrics(),
		},
	}, map[string]any{"query": "PostgreSQL memory"}, recallapp.RecallRequest{Query: "PostgreSQL memory"}, res)
	if res.RecallID != "rec-canonical" {
		t.Fatalf("recall id = %q; want preserved after snapshot failure", res.RecallID)
	}
	if len(res.Degradations) != 1 || res.Degradations[0].Frontier != "feedback" ||
		res.Degradations[0].Code != "recall_feedback_snapshot_unavailable" || !res.Degradations[0].Optional {
		t.Fatalf("snapshot failure degradation = %+v", res.Degradations)
	}
}

func TestRecordRecallFeedbackSnapshotPrerequisitesAndDegradation(t *testing.T) {
	input := map[string]any{"query": "PostgreSQL memory"}
	req := recallapp.RecallRequest{
		Query: "PostgreSQL memory",
	}
	recorder := &stubRecallFeedbackRecorder{}
	enabledDeps := Dependencies{
		Core: CoreDependencies{
			RecallFeedbackConfig: stubRecallFeedbackConfig{enabled: true},
			RecallFeedbackEvents: recorder,
			Metrics:              observability.NewInMemoryDiscoverabilityMetrics(),
		},
	}

	recordRecallFeedbackSnapshot(context.Background(), enabledDeps, input, req, nil)
	recordRecallFeedbackSnapshot(context.Background(), enabledDeps, input, req, &recallapp.RecallResult{})
	resWithoutRecorder := &recallapp.RecallResult{RecallID: "rec-canonical"}
	recordRecallFeedbackSnapshot(context.Background(), Dependencies{
		Core: CoreDependencies{
			RecallFeedbackConfig: stubRecallFeedbackConfig{enabled: true},
			Metrics:              observability.NewInMemoryDiscoverabilityMetrics(),
		},
	}, input, req, resWithoutRecorder)
	resFeedbackDisabled := &recallapp.RecallResult{RecallID: "rec-canonical"}
	recordRecallFeedbackSnapshot(context.Background(), Dependencies{
		Core: CoreDependencies{
			RecallFeedbackConfig: stubRecallFeedbackConfig{enabled: false},
			RecallFeedbackEvents: recorder,
			Metrics:              observability.NewInMemoryDiscoverabilityMetrics(),
		},
	}, input, req, resFeedbackDisabled)
	resWithoutMetrics := &recallapp.RecallResult{RecallID: "rec-canonical"}
	recordRecallFeedbackSnapshot(context.Background(), Dependencies{
		Core: CoreDependencies{
			RecallFeedbackConfig: stubRecallFeedbackConfig{enabled: true},
			RecallFeedbackEvents: recorder,
		},
	}, input, req, resWithoutMetrics)
	if len(recorder.snapshots) != 0 {
		t.Fatalf("snapshots = %d; want no snapshots before prerequisites are met", len(recorder.snapshots))
	}
	if resWithoutRecorder.RecallID == "" || resFeedbackDisabled.RecallID == "" || resWithoutMetrics.RecallID == "" {
		t.Fatal("recall ids should not be cleared for no-op prerequisite exits")
	}

	res := &recallapp.RecallResult{
		RecallID:    "rec-canonical",
		SearchState: string(domain.SearchProjectionCurrent),
		Degradation: &recallapp.RecallDegradationResult{
			Optional: true,
			Code:     "embedding_provider_unavailable",
			Message:  "embedding provider unavailable",
		},
		Results: []recallapp.RecallResultItem{{
			EvidenceID: "evidence-canonical",
			Rank:       1,
		}},
	}
	recordRecallFeedbackSnapshot(context.Background(), enabledDeps, input, req, res)
	if len(recorder.snapshots) != 1 {
		t.Fatalf("snapshots = %d; want 1", len(recorder.snapshots))
	}
	degradation := recorder.snapshots[0].Degradation
	if degradation["code"] != "embedding_provider_unavailable" || degradation["optional"] != true {
		t.Fatalf("degradation = %#v", degradation)
	}
	if res.RecallID != "rec-canonical" {
		t.Fatalf("recall id = %q; want preserved after snapshot success", res.RecallID)
	}
}

func TestMCPStageTimingFeedbackSnapshot(t *testing.T) {
	for _, success := range []bool{true, false} {
		ctx := contractInvokeContext("read")
		recorder := &stubRecallFeedbackRecorder{}
		if !success {
			recorder.err = errors.New("snapshot unavailable")
		}
		reg, buildErr := BuildActive(Dependencies{Core: CoreDependencies{RecallFeedbackConfig: stubRecallFeedbackConfig{enabled: true}, RecallFeedbackEvents: recorder, Metrics: observability.NewInMemoryDiscoverabilityMetrics()}, RecallBindings: RecallBindings{Service: &stubRecallService{}}})
		require.NoError(t, buildErr)
		tool, ok := reg.Get(ToolRecallMemory)
		require.True(t, ok)
		metrics := observability.NewPrometheusMetrics()
		ctx, call := observability.NewMCPObserver([]string{"recall_memory"}, metrics, nil).Start(ctx, "recall_memory", time.Now(), nil)
		_, err := tool.Invoke(ctx, "ignored", map[string]any{"query": "PostgreSQL memory"})
		expected, terminal := "success", "success"
		if success {
			require.NoError(t, err)
		} else {
			require.NoError(t, err)
			expected = "degraded"
		}
		call.Finish(ctx, time.Now(), terminal)
		w := httptest.NewRecorder()
		metrics.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		require.Contains(t, w.Body.String(), fmt.Sprintf("densemem_mcp_stage_duration_seconds_count{outcome=%q,stage=%q,tool=%q} 1\n", expected, "feedback_snapshot", "recall_memory"))
	}
}
