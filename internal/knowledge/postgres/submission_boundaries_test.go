package postgres

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
)

func TestSubmissionKnownEvidenceFences(t *testing.T) {
	id, revision := uuid.NewString(), uuid.NewString()
	scope := RememberCommitScope{TeamID: uuid.NewString(), OwnerProfileID: uuid.NewString(), IngestID: uuid.NewString()}
	known := SubmissionAssessmentKnownEvidence{TeamID: scope.TeamID, EvidenceID: id, FragmentID: id, IngestID: uuid.NewString(), OwnerProfileID: scope.OwnerProfileID, Content: "original", ContentHash: sha256Hex("original"), Authority: "primary", SpaceID: uuid.NewString(), SpaceGeneration: 1, SourceID: uuid.NewString(), SourceRevisionID: revision, CurrentSourceRevisionID: revision}
	input := CommitSubmissionAssessmentInput{RememberCommitScope: scope, AssessmentID: uuid.NewString(), Items: []SubmissionAssessmentItemInput{{FragmentID: uuid.NewString(), EvidenceID: "submitted"}}}
	validate := func(snapshots ...SubmissionAssessmentKnownEvidence) error {
		in := input
		in.KnownEvidenceSnapshot = snapshots
		return validateCommitSubmissionAssessmentInput(in)
	}
	require.NoError(t, validate(known))
	require.ErrorContains(t, validate(known, known), "duplicated")
	for _, tc := range []struct {
		want   string
		change func(*SubmissionAssessmentKnownEvidence)
	}{
		{"team_id", func(k *SubmissionAssessmentKnownEvidence) { k.TeamID = uuid.NewString() }},
		{"owner_profile_id", func(k *SubmissionAssessmentKnownEvidence) { k.OwnerProfileID = "" }},
		{"must match", func(k *SubmissionAssessmentKnownEvidence) { k.EvidenceID = uuid.NewString() }},
		{"content_hash", func(k *SubmissionAssessmentKnownEvidence) { k.ContentHash = "" }},
		{"authority", func(k *SubmissionAssessmentKnownEvidence) { k.Authority = "unlisted" }},
		{"space_id", func(k *SubmissionAssessmentKnownEvidence) { k.SpaceID = "" }},
		{"space_generation", func(k *SubmissionAssessmentKnownEvidence) { k.SpaceGeneration = 0 }},
		{"provided together", func(k *SubmissionAssessmentKnownEvidence) { k.SourceID = "" }},
		{"source_id", func(k *SubmissionAssessmentKnownEvidence) { k.SourceID = "bad" }},
		{"source_revision_id", func(k *SubmissionAssessmentKnownEvidence) { k.SourceRevisionID = "bad" }},
		{"not current", func(k *SubmissionAssessmentKnownEvidence) { k.CurrentSourceRevisionID = uuid.NewString() }},
		{"requires a source", func(k *SubmissionAssessmentKnownEvidence) { k.SourceID, k.SourceRevisionID = "", "" }},
	} {
		copy := known
		tc.change(&copy)
		require.ErrorContains(t, validate(copy), tc.want, tc.want)
	}
	input.Items = nil
	require.ErrorContains(t, validate(known), "terminal synchronous result")
}

func TestSubmissionConflictBoundaries(t *testing.T) {
	valid := func() CommitSubmissionAssessmentInput {
		return CommitSubmissionAssessmentInput{
			RememberCommitScope:                  RememberCommitScope{TeamID: uuid.NewString(), OwnerProfileID: uuid.NewString(), IngestID: uuid.NewString()},
			AssessmentID:                         uuid.NewString(),
			Items:                                []SubmissionAssessmentItemInput{{FragmentID: uuid.NewString(), EvidenceID: "a"}, {FragmentID: uuid.NewString(), EvidenceID: "b"}},
			EvidenceConflictResults:              []EvidenceConflictResultInput{{Positions: []EvidenceConflictPositionInput{{EvidenceID: "a", End: 2}, {EvidenceID: "b", End: 3}}}},
			EvidenceConflictCandidateEvidenceIDs: map[string][]string{"a": {uuid.NewString()}},
		}
	}
	require.NoError(t, validateCommitSubmissionAssessmentInput(valid()))
	for _, tc := range []struct {
		want   string
		change func(*CommitSubmissionAssessmentInput)
	}{
		{"team_id", func(x *CommitSubmissionAssessmentInput) { x.TeamID = "" }},
		{"assessment_id", func(x *CommitSubmissionAssessmentInput) { x.AssessmentID = "" }},
		{"cannot carry evidence conflicts", func(x *CommitSubmissionAssessmentInput) { x.Items = nil }},
		{"fragment_id", func(x *CommitSubmissionAssessmentInput) { x.Items[0].FragmentID = "" }},
		{"item identity", func(x *CommitSubmissionAssessmentInput) { x.Items[1].FragmentID = x.Items[0].FragmentID }},
		{"evidence identity", func(x *CommitSubmissionAssessmentInput) { x.Items[1].EvidenceID = "a" }},
		{"at most", func(x *CommitSubmissionAssessmentInput) {
			x.EvidenceConflictResults = make([]EvidenceConflictResultInput, EvidenceConflictMaxResults+1)
		}},
		{"candidate evidence_id", func(x *CommitSubmissionAssessmentInput) { x.EvidenceConflictCandidateEvidenceIDs[" "] = nil }},
		{"candidate", func(x *CommitSubmissionAssessmentInput) {
			x.EvidenceConflictCandidateEvidenceIDs["a"] = []string{"invalid"}
		}},
		{"between 2", func(x *CommitSubmissionAssessmentInput) { x.EvidenceConflictResults[0].Positions = nil }},
		{"position[0] is invalid", func(x *CommitSubmissionAssessmentInput) { x.EvidenceConflictResults[0].Positions[0].End = 0 }},
		{"position[1] is duplicated", func(x *CommitSubmissionAssessmentInput) { p := x.EvidenceConflictResults[0].Positions; p[1] = p[0] }},
	} {
		input := valid()
		tc.change(&input)
		require.ErrorContains(t, validateCommitSubmissionAssessmentInput(input), tc.want)
	}
}

func TestRememberResolutionAndSecurityBindings(t *testing.T) {
	type resolution = knowledge.RememberDuplicateResolution
	scope := RememberCommitScope{TeamID: uuid.NewString(), OwnerProfileID: uuid.NewString(), IngestID: uuid.NewString()}
	id, other := uuid.NewString(), uuid.NewString()
	fresh := resolution{InputFragmentID: id, EvidenceIndex: 0, Disposition: "new"}
	reuse := resolution{InputFragmentID: other, EvidenceIndex: 1, Disposition: "reuse", CandidateFragmentID: uuid.NewString(), CandidateOwnerID: uuid.NewString()}
	input := SynchronousRememberCommitInput{TeamID: scope.TeamID, OwnerProfileID: scope.OwnerProfileID, IngestID: scope.IngestID, IdempotencyKey: "once", RequestHash: sha256Hex("request"),
		Evidence:                []EvidenceInput{{FragmentID: id, Content: "one"}, {FragmentID: other, Content: "two"}},
		EvidenceSecurityResults: []EvidenceSecurityResult{{Decision: "pass", Safe: true}, {EvidenceIndex: 1, Decision: "safe", Safe: true}},
		Commit:                  CommitSubmissionAssessmentInput{RememberCommitScope: scope}}
	validate := func(rows ...resolution) error {
		in := input
		in.DuplicateResolutions = rows
		return validateSynchronousRememberCommitInputWithSecurity(in, false)
	}
	require.NoError(t, validate(fresh, reuse))
	require.ErrorContains(t, validate(fresh), "exactly one")
	require.ErrorContains(t, validate(fresh, fresh), "repeats")
	for _, tc := range []struct {
		want   string
		change func(*resolution)
	}{
		{"invalid evidence index", func(r *resolution) { r.EvidenceIndex = 2 }},
		{"does not identify", func(r *resolution) { r.InputFragmentID = id }},
		{"cannot carry", func(r *resolution) { r.Disposition = "new" }},
		{"reuse candidate is invalid", func(r *resolution) { r.CandidateFragmentID = "" }},
		{"candidate owner", func(r *resolution) { r.CandidateOwnerID = "" }},
		{"unsupported disposition", func(r *resolution) { r.Disposition = "merge" }},
	} {
		copy := reuse
		tc.change(&copy)
		require.ErrorContains(t, validate(fresh, copy), tc.want)
	}
	for _, tc := range []struct {
		want   string
		result EvidenceSecurityResult
	}{
		{"must identify", EvidenceSecurityResult{EvidenceIndex: -1}},
		{"outside", EvidenceSecurityResult{FragmentID: uuid.NewString()}},
		{"duplicated", EvidenceSecurityResult{FragmentID: id}},
		{"marked safe", EvidenceSecurityResult{FragmentID: other, Decision: "pass"}},
		{"unsafe signals", EvidenceSecurityResult{FragmentID: other, Decision: "pass", Safe: true, Signals: []SecuritySignalInput{{Kind: "instruction_override"}}}},
		{"not safe", EvidenceSecurityResult{FragmentID: other, Decision: "reject"}},
		{"unsupported decision", EvidenceSecurityResult{FragmentID: other, Decision: "unknown"}},
	} {
		input.EvidenceSecurityResults[1] = tc.result
		require.ErrorContains(t, validate(fresh, reuse), tc.want)
	}
}

func TestIngestProvenanceBoundaries(t *testing.T) {
	for _, tc := range []struct {
		want   string
		change func(*EvidenceInput)
	}{
		{"content is required", func(e *EvidenceInput) { e.Content = " " }},
		{"content_hash", func(e *EvidenceInput) { e.ContentHash = "" }},
		{"source_type", func(e *EvidenceInput) { e.SourceType = "unknown" }},
		{"requires source_key", func(e *EvidenceInput) { e.SourceRevisionToken = "v1" }},
		{"requires source_revision", func(e *EvidenceInput) { e.SourceKey = "doc" }},
		{"source_revision_content_hash", func(e *EvidenceInput) { e.SourceKey, e.SourceRevisionToken = "doc", "v1" }},
		{"previous_source_revision", func(e *EvidenceInput) { e.ExpectedPreviousRevisionToken = "prior" }},
		{"cannot be combined", func(e *EvidenceInput) {
			e.SourceKey, e.SourceRevisionToken, e.SourceRevisionContentHash, e.ExpectedPreviousRevisionToken = "doc", "v2", e.ContentHash, "v1"
			e.SupersedesEvidenceIDs = []string{uuid.NewString()}
		}},
		{"exceeds maximum", func(e *EvidenceInput) { e.SupersedesEvidenceIDs = make([]string, 51) }},
		{"invalid UUID", func(e *EvidenceInput) { e.SupersedesEvidenceIDs = []string{"unknown"} }},
		{"duplicates", func(e *EvidenceInput) { id := uuid.NewString(); e.SupersedesEvidenceIDs = []string{id, id} }},
		{"security_event", func(e *EvidenceInput) { e.InitialEvent = &SecurityEventDraft{EventKind: "unknown"} }},
	} {
		input := normalizeCreateIngestInput(validCreateIngestInput())
		tc.change(&input.Evidence[0])
		require.ErrorContains(t, validateCreateIngestInput(input), tc.want)
	}
}
