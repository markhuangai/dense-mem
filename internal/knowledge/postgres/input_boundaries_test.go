package postgres

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
)

// Change one field at a time so a broken fixture cannot satisfy a rejection.
func rejectChanges[T any](t *testing.T, valid T, validate func(T) error, changes map[string]func(*T)) {
	t.Helper()
	require.NoError(t, validate(valid))
	for why, change := range changes {
		item := valid
		change(&item)
		require.ErrorContains(t, validate(item), why)
	}
}

func TestLedgerInputBoundaries(t *testing.T) {
	team, owner, id := uuid.NewString(), uuid.NewString(), uuid.NewString()
	type revision = AdvanceSourceRevisionInput
	rejectChanges(t, revision{TeamID: team, OwnerProfileID: owner, SpaceID: uuid.NewString(), SpaceGeneration: 1, SourceKey: "reference", RevisionToken: "version", ContentHash: sha256Hex("text"), Authority: "primary"}, validateAdvanceSourceRevisionInput, map[string]func(*revision){
		"team_id":                   func(i *revision) { i.TeamID = "" },
		"owner_profile_id":          func(i *revision) { i.OwnerProfileID = "" },
		"ingest_id":                 func(i *revision) { i.IngestID = "bad" },
		"space_id":                  func(i *revision) { i.SpaceID = "bad" },
		"space_generation requires": func(i *revision) { i.SpaceID = "" },
		"positive":                  func(i *revision) { i.SpaceGeneration = 0 },
		"source_key":                func(i *revision) { i.SourceKey = "" },
		"revision_token":            func(i *revision) { i.RevisionToken = "" },
		"content_hash":              func(i *revision) { i.ContentHash = "" },
		"authority":                 func(i *revision) { i.Authority = "unlisted" },
	})
	type retract = RetractEvidenceInput
	rejectChanges(t, retract{TeamID: team, OwnerProfileID: owner, EvidenceIDs: []string{id}, Reason: strings.Repeat("r", 1000), IdempotencyKey: strings.Repeat("k", 128), RequestHash: sha256Hex("retract")}, validateRetractEvidenceInput, map[string]func(*retract){
		"team_id":                     func(i *retract) { i.TeamID = "" },
		"owner_profile_id":            func(i *retract) { i.OwnerProfileID = "" },
		"evidence_ids is required":    func(i *retract) { i.EvidenceIDs = nil },
		"maximum 50":                  func(i *retract) { i.EvidenceIDs = make([]string, 51) },
		"duplicate UUID":              func(i *retract) { i.EvidenceIDs = []string{id, id} },
		"invalid UUID":                func(i *retract) { i.EvidenceIDs = []string{"bad"} },
		"reason is required":          func(i *retract) { i.Reason = "" },
		"maximum 1000":                func(i *retract) { i.Reason += "!" },
		"idempotency_key is required": func(i *retract) { i.IdempotencyKey = "" },
		"maximum 128":                 func(i *retract) { i.IdempotencyKey += "!" },
		"request_hash":                func(i *retract) { i.RequestHash = "" },
	})
	type event = SecurityEventInput
	signal := SecuritySignalInput{Kind: "instruction_override", Severity: "high", SpanEnd: 1}
	valid := event{TeamID: team, OwnerProfileID: owner, IngestID: uuid.NewString(), FragmentID: id, SecurityEventDraft: SecurityEventDraft{EventKind: "deterministic_scan", Decision: "guarded", Signals: []SecuritySignalInput{signal}}}
	rejectChanges(t, valid, validateSecurityEventInput, map[string]func(*event){
		"team_id":                   func(i *event) { i.TeamID = "" },
		"owner_profile_id":          func(i *event) { i.OwnerProfileID = "" },
		"ingest_id":                 func(i *event) { i.IngestID = "" },
		"fragment_id":               func(i *event) { i.FragmentID = "" },
		"occurrence_id":             func(i *event) { i.OccurrenceID = "bad" },
		"evidence_owner_profile_id": func(i *event) { i.EvidenceOwnerProfileID = "bad" },
		"event_kind":                func(i *event) { i.EventKind = "unlisted" },
		"decision":                  func(i *event) { i.Decision = "unlisted" },
	})
	rejectChanges(t, signal, func(s SecuritySignalInput) error {
		v := valid
		v.Signals = []SecuritySignalInput{s}
		return validateSecurityEventInput(v)
	}, map[string]func(*SecuritySignalInput){
		"kind":     func(s *SecuritySignalInput) { s.Kind = "unlisted" },
		"severity": func(s *SecuritySignalInput) { s.Severity = "unlisted" },
		"span":     func(s *SecuritySignalInput) { s.SpanStart = s.SpanEnd },
	})
}

func TestRememberIdentityBoundaries(t *testing.T) {
	team, owner, space := uuid.NewString(), uuid.NewString(), uuid.NewString()
	type attempt = RememberAttemptRecordInput
	rejectChanges(t, attempt{TeamID: team, OwnerProfileID: owner, SpaceID: space, SpaceGeneration: 1, AttemptID: uuid.NewString(), SubmissionKind: "remember", Outcome: "completed", ContractVersion: "v", RequestHash: sha256Hex("text"), IdempotencyKey: "attempt"}, validateRememberAttemptRecord, map[string]func(*attempt){
		"attempt_id":           func(i *attempt) { i.AttemptID = "" },
		"identity fields":      func(i *attempt) { i.IdempotencyKey = "" },
		"space_id is invalid":  func(i *attempt) { i.SpaceID = "bad" },
		"space_id is required": func(i *attempt) { i.SpaceID = "" },
		"space_generation":     func(i *attempt) { i.SpaceGeneration = 0 },
		"unsupported outcome":  func(i *attempt) { i.Outcome = "partial" },
		"retryable":            func(i *attempt) { i.Retryable = true },
		"negative":             func(i *attempt) { i.Duration = -time.Second },
	})
	type candidates = RememberDuplicateCandidateInput
	evidence := EvidenceInput{FragmentID: uuid.NewString(), Content: "text", ContentHash: sha256Hex("text")}
	rejectChanges(t, candidates{TeamID: team, OwnerProfileID: owner, SpaceID: space, SpaceGeneration: 1, Evidence: []EvidenceInput{evidence}}, validateRememberDuplicateCandidateInput, map[string]func(*candidates){
		"team_id":                      func(i *candidates) { i.TeamID = "" },
		"owner_profile_id":             func(i *candidates) { i.OwnerProfileID = "" },
		"space_id is invalid":          func(i *candidates) { i.SpaceID = "bad" },
		"space_id is required":         func(i *candidates) { i.SpaceID = "" },
		"space_generation is required": func(i *candidates) { i.SpaceGeneration = 0 },
		"limit":                        func(i *candidates) { i.MaxEvidenceItems = knowledge.RememberDuplicateMaxInternalEvidence + 1 },
		"between":                      func(i *candidates) { i.Evidence = nil },
		"duplicated":                   func(i *candidates) { i.Evidence = []EvidenceInput{evidence, evidence} },
		"fragment_id is invalid":       func(i *candidates) { i.Evidence = []EvidenceInput{{}} },
		"content and hash":             func(i *candidates) { i.Evidence = []EvidenceInput{{FragmentID: evidence.FragmentID}} },
		"does not match":               func(i *candidates) { e := evidence; e.Content = "changed"; i.Evidence = []EvidenceInput{e} },
	})
}

func TestSearchProjectionBoundaries(t *testing.T) {
	type doc = UpsertSearchDocumentInput
	valid := doc{TeamID: uuid.NewString(), OwnerProfileID: uuid.NewString(), SourceKind: "evidence", SourceID: uuid.NewString(), SourceVersion: 1, ProjectionFormat: 1, DocumentText: "current", DocumentHash: sha256Hex("current")}
	rejectChanges(t, valid, validateUpsertSearchDocumentInput, map[string]func(*doc){
		"team_id":                   func(i *doc) { i.TeamID = "" },
		"space_id":                  func(i *doc) { i.SpaceID = "bad" },
		"space_generation":          func(i *doc) { i.SpaceGeneration = -1 },
		"owner_profile_id":          func(i *doc) { i.OwnerProfileID = "" },
		"source_kind":               func(i *doc) { i.SourceKind = "unsupported" },
		"source_id":                 func(i *doc) { i.SourceID = "" },
		"source_version":            func(i *doc) { i.SourceVersion = 0 },
		"projection_format_version": func(i *doc) { i.ProjectionFormat = 0 },
		"projection_generation_id":  func(i *doc) { i.ProjectionGenerationID = "bad" },
		"document_text":             func(i *doc) { i.DocumentText = "" },
		"document_hash":             func(i *doc) { i.DocumentHash = "" },
		"embedding_contract_id":     func(i *doc) { i.EmbeddingContractID = "bad" },
	})
	ctx, repo := t.Context(), &Store{}
	for _, invalid := range []struct{ team, owner, want string }{
		{"", valid.OwnerProfileID, "team_id"}, {valid.TeamID, "", "owner_profile_id"},
	} {
		_, err := repo.LoadSearchDocumentsForEmbedding(ctx, LoadSearchDocumentsForEmbeddingInput{TeamID: invalid.team, OwnerProfileID: invalid.owner})
		require.ErrorContains(t, err, invalid.want)
		_, err = repo.LoadSearchDocumentsForSources(ctx, LoadSearchDocumentsForSourcesInput{TeamID: invalid.team, OwnerProfileID: invalid.owner})
		require.ErrorContains(t, err, invalid.want)
		err = repo.CompleteSearchDocumentsWithEmbeddings(ctx, CompleteSearchDocumentsWithEmbeddingsInput{TeamID: invalid.team, OwnerProfileID: invalid.owner})
		require.ErrorContains(t, err, invalid.want)
	}
	_, err := repo.LoadSearchDocumentsForEmbedding(ctx, LoadSearchDocumentsForEmbeddingInput{TeamID: valid.TeamID, OwnerProfileID: valid.OwnerProfileID, SearchDocumentIDs: []string{"bad"}})
	require.ErrorContains(t, err, "search_document_id")
	_, err = repo.LoadSearchDocumentsForSources(ctx, LoadSearchDocumentsForSourcesInput{TeamID: valid.TeamID, OwnerProfileID: valid.OwnerProfileID, SourceKind: "evidence", SourceIDs: []string{"bad"}})
	require.ErrorContains(t, err, "source_id")
	input := CompleteSearchDocumentsWithEmbeddingsInput{TeamID: valid.TeamID, OwnerProfileID: valid.OwnerProfileID}
	require.NoError(t, repo.CompleteSearchDocumentsWithEmbeddings(ctx, input))
	input.Documents = make([]SearchDocumentEmbedding, 257)
	require.ErrorContains(t, repo.CompleteSearchDocumentsWithEmbeddings(ctx, input), "limit")
}

func TestSearchRepairInputBoundaries(t *testing.T) {
	ctx, repo := t.Context(), &Store{}
	id := uuid.NewString()
	for _, invalid := range []struct {
		contract string
		dims     int
		want     string
	}{
		{"", 1, "contract"}, {id, 0, "dimensions"},
	} {
		_, _, err := repo.ReserveSearchReconciliationRun(ctx, knowledge.SearchReconciliationRunInput{EmbeddingContractID: invalid.contract, EmbeddingDimensions: invalid.dims})
		require.ErrorContains(t, err, invalid.want)
		_, err = repo.SelectSearchReconciliationDocuments(ctx, knowledge.SearchReconciliationSelectionInput{EmbeddingContractID: invalid.contract, EmbeddingDimensions: invalid.dims})
		require.ErrorContains(t, err, invalid.want)
		_, err = repo.CompleteSearchReconciliationDocuments(ctx, knowledge.ApplySearchReconciliationInput{EmbeddingContractID: invalid.contract, EmbeddingDimensions: invalid.dims})
		require.ErrorContains(t, err, invalid.want)
	}
	_, _, err := repo.ReserveSearchReconciliationRun(ctx, knowledge.SearchReconciliationRunInput{EmbeddingContractID: id, EmbeddingDimensions: 2, StaleAfter: 24*time.Hour + time.Second})
	require.ErrorContains(t, err, "one day")
	_, err = repo.SelectSearchReconciliationDocuments(ctx, knowledge.SearchReconciliationSelectionInput{RunID: "bad"})
	require.ErrorContains(t, err, "run id")
	_, err = repo.SelectSearchReconciliationDocuments(ctx, knowledge.SearchReconciliationSelectionInput{EmbeddingContractID: id, EmbeddingDimensions: 2, Limit: searchReconciliationBatchLimit + 1})
	require.ErrorContains(t, err, "batch exceeds")
	_, err = repo.CompleteSearchReconciliationDocuments(ctx, knowledge.ApplySearchReconciliationInput{EmbeddingContractID: id, EmbeddingDimensions: 2, Documents: make([]SearchDocumentEmbedding, searchReconciliationBatchLimit+1)})
	require.ErrorContains(t, err, "batch exceeds")
	require.ErrorContains(t, repo.FinishSearchReconciliationRun(ctx, knowledge.FinishSearchReconciliationRunInput{}), "run id")
	require.ErrorContains(t, repo.FinishSearchReconciliationRun(ctx, knowledge.FinishSearchReconciliationRunInput{RunID: id, Status: "partial"}), "status")
	require.ErrorContains(t, repo.FinishSearchReconciliationRun(ctx, knowledge.FinishSearchReconciliationRunInput{RunID: id, Status: "completed", UpdatedCount: -1}), "counts")
}

func TestInvocationExchangeBudget(t *testing.T) {
	item := knowledge.RememberAttemptDiagnosticInput{RequestBody: []byte("request"), ResponseBody: []byte("response"), CaptureState: "captured"}
	full, err := rememberInvocationExchanges([]RememberAttemptDiagnosticInput{item})
	require.NoError(t, err)
	for _, tc := range []struct{ request, response string }{{"", ""}, {"re", ""}, {"request", "re"}} {
		want := full[0]
		want.RequestBody, want.ResponseBody, want.CaptureState = tc.request, tc.response, "truncated"
		encoded, err := json.Marshal([]rememberInvocationExchange{want})
		require.NoError(t, err)
		trimmed, err := rememberInvocationExchanges([]RememberAttemptDiagnosticInput{item}, len(encoded))
		require.NoError(t, err)
		require.Len(t, trimmed, 1)
		require.Equal(t, "truncated", trimmed[0].CaptureState)
		require.True(t, strings.HasPrefix(string(item.RequestBody), trimmed[0].RequestBody))
		require.True(t, strings.HasPrefix(string(item.ResponseBody), trimmed[0].ResponseBody))
		actual, err := json.Marshal(trimmed)
		require.NoError(t, err)
		require.LessOrEqual(t, len(actual), len(encoded))
	}
	_, err = rememberInvocationExchanges([]RememberAttemptDiagnosticInput{item}, 1)
	require.ErrorContains(t, err, "exceed")
}

func TestInvocationIdentityAndCapture(t *testing.T) {
	type invocation = knowledge.RememberInvocationDiagnosticInput
	input := invocation{TeamID: uuid.NewString(), OwnerProfileID: uuid.NewString(), InvocationID: uuid.NewString(), Classification: "execution", Outcome: "failed", RequestCaptureState: "captured", CallerResponseCaptureState: "not_delivered"}
	rejectChanges(t, input, validateRememberInvocationDiagnostic, map[string]func(*invocation){
		"invocation_id":               func(i *invocation) { i.InvocationID = "" },
		"canonical_attempt_id":        func(i *invocation) { i.CanonicalAttemptID = "bad" },
		"classification":              func(i *invocation) { i.Classification = "unknown" },
		"outcome":                     func(i *invocation) { i.Outcome = "pending" },
		"duration":                    func(i *invocation) { i.Duration = -time.Second },
		"request capture state":       func(i *invocation) { i.RequestCaptureState = "unverified" },
		"response capture reason":     func(i *invocation) { i.CallerResponseCaptureReason = strings.Repeat("a", 129) },
		"provider exchange 0 capture": func(i *invocation) { i.ProviderExchanges = []RememberAttemptDiagnosticInput{{CaptureState: "unknown"}} },
	})
}
