package service

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/assessor"
	repository "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
)

func TestTerminalPartitionIdentityAndContinuity(t *testing.T) {
	valid := func() *TerminalRememberResult {
		result := validTerminalResultForTest()
		for i := range result.Evidence {
			e := &result.Evidence[i]
			e.PartitionIndex, e.SpanStart, e.SpanEnd = new(int), new(int), new(int)
			*e.SpanEnd = 3
			e.SourceItemID, e.OccurrenceID = uuid.NewString(), uuid.NewString()
		}
		return result
	}
	require.NoError(t, ValidateTerminalRememberResult(valid(), 2))
	for _, tc := range []struct {
		want   string
		change func(*TerminalRememberResult)
	}{
		{"correlation_id", func(r *TerminalRememberResult) {
			r.CorrelationID = strings.Repeat("界", maxTerminalCorrelationIDRunes+1)
		}},
		{"warning count", func(r *TerminalRememberResult) { r.Warnings = make([]string, 21) }},
		{"warning is empty", func(r *TerminalRememberResult) { r.Warnings = []string{" "} }},
		{"index zero", func(r *TerminalRememberResult) { r.Evidence[0].EvidenceIndex = 1 }},
		{"partition result bounds", func(r *TerminalRememberResult) { r.Evidence[1].SpanStart = nil }},
		{"partition result order", func(r *TerminalRememberResult) { r.Evidence[1].OccurrenceID = r.Evidence[0].OccurrenceID }},
		{"source item", func(r *TerminalRememberResult) { r.Evidence[1].SourceItemID = "invalid" }},
		{"partition occurrence", func(r *TerminalRememberResult) { r.Evidence[1].OccurrenceID = "invalid" }},
		{"reused across items", func(r *TerminalRememberResult) { r.Evidence[1].SourceItemID = r.Evidence[0].SourceItemID }},
		{"incomplete partition", func(r *TerminalRememberResult) { r.Evidence[0].PartitionIndex = nil }},
		{"omits submitted", func(r *TerminalRememberResult) { r.Evidence = r.Evidence[:1] }},
		{"supersedes itself", func(r *TerminalRememberResult) {
			r.Evidence[0].SupersededEvidenceIDs = []string{r.Evidence[1].EvidenceID}
		}},
		{"superseded", func(r *TerminalRememberResult) {
			r.Evidence[0].SupersededEvidenceIDs = make([]string, maxTerminalSupersededEvidence+1)
		}},
	} {
		result := valid()
		tc.change(result)
		require.ErrorContains(t, ValidateTerminalRememberResult(result, 2), tc.want)
	}
	result := valid()
	next := &result.Evidence[1]
	next.EvidenceIndex = 0
	*next.PartitionIndex, *next.SpanStart, *next.SpanEnd = 1, 3, 5
	require.ErrorContains(t, ValidateTerminalRememberResult(result, 1), "identity changed")
	next.SourceItemID = result.Evidence[0].SourceItemID
	require.NoError(t, ValidateTerminalRememberResult(result, 1))
}

func TestAssessmentInputAndRejectionAttribution(t *testing.T) {
	fragment := repository.EvidenceFragment{FragmentID: uuid.NewString(), Content: "Original evidence.", Authority: "primary"}
	snapshot := RememberAssessmentSnapshot{Evidence: []repository.EvidenceFragment{fragment}, Items: []RememberAssessmentItem{{ItemID: uuid.NewString(), Fragment: fragment}}}
	for _, bad := range []RememberAssessmentSnapshot{
		{}, {Evidence: []repository.EvidenceFragment{{}}}, {Evidence: []repository.EvidenceFragment{fragment, fragment}},
		{Evidence: snapshot.Evidence, MaxEvidenceItems: 101}, {Evidence: snapshot.Evidence, Items: []RememberAssessmentItem{{Fragment: fragment}}},
		{Evidence: snapshot.Evidence, Items: snapshot.Items, ExactDuplicateEvidence: map[int]repository.RememberDuplicateResolution{-1: {}}},
	} {
		_, err := buildSubmissionAssessmentPlan(bad)
		require.Error(t, err)
	}
	plan, err := buildSubmissionAssessmentPlan(snapshot)
	require.NoError(t, err)
	engine := assessmentEngine{limits: assessor.DefaultSemanticAssessmentLimits()}
	scope := RememberAssessmentScope{TeamID: uuid.NewString(), OwnerProfileID: uuid.NewString()}
	request, err := engine.buildRequest(t.Context(), scope, plan)
	require.NoError(t, err)
	require.Equal(t, "synchronous-remember:request", request.RequestID)
	require.Equal(t, fragment.Content, request.Evidence[0].Content)
	engine.limits.MaxInputTokens = 1
	_, err = engine.buildRequest(t.Context(), scope, plan)
	require.Error(t, err)
	require.ErrorIs(t, AssessmentSecurityRejectionFailure(nil), ErrRememberProviderResponseInvalid)
	prepared := &SynchronousAssessmentResult{Plan: plan}
	prepared.Response.EvidenceSecurityResults = []assessor.SemanticAssessmentEvidenceSecurityResult{
		{Decision: "pass"}, {Decision: "reject", EvidenceID: "foreign", Signals: []assessor.SemanticAssessmentSecuritySignal{{Kind: "instruction_override", Start: 2, End: 6}}},
	}
	require.ErrorIs(t, AssessmentSecurityRejectionFailure(prepared), ErrRememberProviderResponseInvalid)
	prepared.Response.EvidenceSecurityResults[1].EvidenceID = plan.Items[0].EvidenceID
	err = AssessmentSecurityRejectionFailure(prepared)
	require.ErrorIs(t, err, ErrRememberPolicyRejected)
	reason, details := RememberFailureDetails(err, "assessment")
	require.Equal(t, "security_rejection", reason)
	issues := details["issues"].([]any)
	require.Len(t, issues, 1)
	require.Subset(t, issues[0], map[string]any{"path": "/evidence/0/content", "code": "instruction_override", "span_start": 2, "span_end": 6})
}

func TestRememberDiagnosticAggregateBudget(t *testing.T) {
	const limit = modelprovider.MaxProviderDiagnosticBodyBytes
	body := make([]byte, limit)
	for _, request := range []int{1, limit} {
		items := []repository.RememberAttemptDiagnosticInput{}
		for n := 0; n < observability.MaxProviderDiagnosticSnapshotBytes/limit-1; n++ {
			items = append(items, repository.RememberAttemptDiagnosticInput{RequestBody: body})
		}
		items = append(items, repository.RememberAttemptDiagnosticInput{ResponseBody: body[:2]}, repository.RememberAttemptDiagnosticInput{RequestBody: body[:request], ResponseBody: body}, repository.RememberAttemptDiagnosticInput{RequestBody: body[:2], CaptureState: "unavailable"})
		boundRememberDiagnosticItems(items)
		last := items[len(items)-2]
		require.Equal(t, limit-2, len(last.RequestBody)+len(last.ResponseBody))
		require.Len(t, last.RequestBody, min(request, limit-2))
		require.Equal(t, "truncated", last.CaptureState)
		require.Nil(t, items[len(items)-1].RequestBody)
		require.Equal(t, "unavailable", items[len(items)-1].CaptureState)
	}
}
