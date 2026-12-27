//go:build integration

package postgres

import (
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	search "github.com/markhuangai/dense-mem/internal/search/contract"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/markhuangai/dense-mem/internal/topics/assignment"
	topics "github.com/markhuangai/dense-mem/internal/topics/postgres"
	trace "github.com/markhuangai/dense-mem/internal/trace/postgres"
)

func TestRememberPublicationRecovery(t *testing.T) {
	admin, db, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	team := createLedgerTeam(t, admin, rls, "commit-recovery")
	owner := createLedgerProfile(t, admin, rls, team, "owner")
	insertSearchTestContract(t, admin, rls, "atomic", 3, "exact", "")
	credential, err := access.NewCredentialRepository(db, rls, nil).GetByIDForTeam(ctx, uuid.MustParse(team), uuid.MustParse(owner))
	require.NoError(t, err)
	actor := privateCredentialContext(credential)
	store := func(d *gorm.DB) *Store { return NewStore(d, rls).WithTopicAssignments(topics.NewStore(d, rls)) }
	input := evidenceOnlyRememberInput(team, owner, "atomic-retry")
	input.SpaceID, input.SpaceGeneration = credential.TeamSharedSpaceID.String(), credential.TeamSharedSpaceGeneration
	input.Metadata = map[string]any{"target_space": string(domain.MemorySpaceTeamShared)}
	input.TopicAssignments = []assignment.Outcome{{Text: input.Evidence[0].Content, InputHash: input.RequestHash, Method: "generation", Proposals: []assignment.Proposal{{Label: "Storage", Description: "Data storage.", Quote: "stores"}}}}
	plan := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*InlineEmbeddingPlan, error) { return store(d).PlanRememberEmbeddings(actor, input) })
	require.Len(t, plan.Documents, 1)
	committed := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*SynchronousRememberCommitResult, error) {
		return store(d).CommitRememberWithEmbeddings(actor, input, rememberTestEmbeddings(plan, false))
	})
	require.Equal(t, "completed", committed.Outcome)
	require.Len(t, committed.SearchDocuments, 1)
	replay, err := store(db).CommitRememberWithEmbeddings(actor, input, rememberTestEmbeddings(plan, false))
	require.ErrorIs(t, err, ErrRememberReplay)
	require.Equal(t, committed.Receipt, replay.Receipt)
	counts := rememberPrimitiveCounts(t, ctx, admin, rls, team, input.IngestID)
	for _, table := range []string{"knowledge_ingests", "evidence_fragments", "semantic_assessments", "search_documents", "remember_attempts"} {
		require.EqualValues(t, 1, counts[table], table)
	}
	id := input.Evidence[0].FragmentID
	handles := testfixture.RetriedResult(t, db, func(d *gorm.DB) (map[string]map[string]string, error) {
		return store(d).ResolveMemoryHandles(actor, team, owner, input.SpaceID, map[string][]string{"evidence": {id}})
	})
	require.Equal(t, id, handles["evidence"][id])
	_, err = store(db).ResolveMemoryHandles(actor, team, owner, input.SpaceID, map[string][]string{"unsupported": {id}})
	require.ErrorIs(t, err, domain.ErrMemoryWriteDenied)
	req := RetractEvidenceInput{TeamID: team, OwnerProfileID: owner, EvidenceIDs: []string{id}, Reason: "Withdraw original", IdempotencyKey: "withdraw", RequestHash: sha256Hex("withdraw")}
	withdrawn := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*EvidenceLifecycleResult, error) { return store(d).RetractEvidence(ctx, req) })
	require.False(t, withdrawn.Existing)
	again, err := store(db).RetractEvidence(ctx, req)
	require.NoError(t, err)
	require.True(t, again.Existing)
	require.Equal(t, withdrawn.DecisionID, again.DecisionID)
	history := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*trace.EvidenceTraceResult, error) {
		return trace.New(d, rls).TraceEvidence(ctx, trace.TraceEvidenceInput{TeamID: team, EvidenceID: id})
	})
	require.Equal(t, input.Evidence[0].Content, history.Evidence.Content)
	require.Len(t, history.Lifecycle, 1)
	require.Equal(t, "retract", history.Lifecycle[0].Action)

	// An early failure has no selected space. A scoped failure also synchronizes
	// diagnostic retention *after* commit, which is independently retryable.
	attempt := RememberAttemptRecordInput{TeamID: team, OwnerProfileID: owner, AttemptID: uuid.NewString(),
		IdempotencyKey: "rejected", RequestHash: sha256Hex("reject"), ContractVersion: domain.ContractVersion, SubmissionKind: "remember", Outcome: "failed",
		FailedPhase: "assessment", ErrorCode: "submission_policy_rejected", RetryabilitySet: true, PublicResult: map[string]any{"processing_state": "failed"}}
	testfixture.AfterInterruptions(t, db, func(d *gorm.DB) error {
		return store(d).RecordRememberFailure(actor, RememberFailureRecordInput{Attempt: attempt, Diagnostics: []RememberAttemptDiagnosticInput{
			{SequenceNo: 1, Kind: "caller_response", Component: "mcp", ResponseBody: []byte(`{"isError":true}`), ResponseContentType: "application/json", CaptureState: "captured"},
		}})
	})
	page := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*RememberAttemptDiagnosticRecordPage, error) {
		return store(d).ListRememberAttemptDiagnostics(ctx, RememberAttemptDiagnosticFilter{TeamID: team, Outcome: "failed", Limit: 10})
	})
	require.Len(t, page.Records, 1)
	require.Equal(t, attempt.AttemptID, page.Records[0].AttemptID)
	require.Empty(t, page.Records[0].Diagnostics)
	detail := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*RememberAttemptDiagnosticRecord, error) {
		return store(d).GetRememberAttemptDiagnostic(ctx, team, attempt.AttemptID)
	})
	require.Len(t, detail.Diagnostics, 1)
	require.JSONEq(t, `{"isError":true}`, string(detail.Diagnostics[0].ResponseBody))
}

func TestSearchRepairRecovery(t *testing.T) {
	admin, db, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	team := createLedgerTeam(t, admin, rls, "repair")
	owner := createLedgerProfile(t, admin, rls, team, "owner")
	contract := insertSearchTestContract(t, admin, rls, "repair", 2, "exact", "")
	const text = "The catalog stores backups."
	ingest := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*EvidenceIngestResult, error) {
		return createTestIngest(ctx, NewStore(d, rls), CreateIngestInput{TeamID: team, OwnerProfileID: owner, IdempotencyKey: "source", RequestHash: sha256Hex(text), Evidence: []EvidenceInput{{Content: text}}})
	})
	id := ingest.Evidence[0].FragmentID
	store := func(d *gorm.DB) *searchFixtureStore { return newSearchFixtureStore(d, rls) }
	document := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*SearchDocumentResult, error) {
		return store(d).UpsertSearchDocument(ctx, UpsertSearchDocumentInput{TeamID: team, OwnerProfileID: owner, SourceKind: "evidence", SourceID: id, SourceVersion: 1, DocumentText: "outdated"})
	})
	require.Equal(t, id, document.SourceID)
	var claimed bool
	run := testfixture.RetriedResult(t, db, func(d *gorm.DB) (*SearchReconciliationRun, error) {
		result, ok, err := store(d).ReserveSearchReconciliationRun(ctx, SearchReconciliationRunInput{EmbeddingContractID: contract, EmbeddingDimensions: 2, Now: time.Now().UTC()})
		claimed = ok
		return result, err
	})
	require.True(t, claimed)
	selected := testfixture.RetriedResult(t, db, func(d *gorm.DB) ([]SearchDocumentForEmbedding, error) {
		return store(d).SelectSearchReconciliationDocuments(ctx, SearchReconciliationSelectionInput{EmbeddingContractID: contract, EmbeddingDimensions: 2, Limit: 256})
	})
	require.Len(t, selected, 1)
	row := selected[0]
	require.Equal(t, text, row.DocumentText)
	require.NotEqual(t, row.DocumentHash, row.StoredDocumentHash)
	embedding := SearchDocumentEmbedding{
		TeamID: team, SearchDocumentID: row.SearchDocumentID, OwnerProfileID: row.OwnerProfileID, DocumentText: row.DocumentText, DocumentHash: row.DocumentHash,
		StoredDocumentHash: row.StoredDocumentHash, SourceVersion: row.SourceVersion, ProjectionFormat: row.ProjectionFormat,
		ProjectionGenerationID: row.ProjectionGenerationID, DocumentVersion: row.DocumentVersion, EmbeddingContractID: contract, EmbeddingDimensions: 2,
		Embedding: []float32{1, 0}, SpaceID: row.SpaceID, SpaceGeneration: row.SpaceGeneration,
	}
	apply := func(d *gorm.DB) (*SearchReconciliationApplyResult, error) {
		return store(d).CompleteSearchReconciliationDocuments(ctx, ApplySearchReconciliationInput{EmbeddingContractID: contract, EmbeddingDimensions: 2, Documents: []SearchDocumentEmbedding{embedding}})
	}
	// Reject unusable embeddings before a failed repair can mark the
	// document current. The owner must still be able to recover by either ID.
	byID := testfixture.RetriedResult(t, db, func(d *gorm.DB) ([]SearchDocumentForEmbedding, error) {
		return NewStore(d, rls).LoadSearchDocumentsForEmbedding(ctx, LoadSearchDocumentsForEmbeddingInput{TeamID: team, OwnerProfileID: owner, SearchDocumentIDs: []string{row.SearchDocumentID, row.SearchDocumentID}})
	})
	require.Len(t, byID, 1)
	bySource := testfixture.RetriedResult(t, db, func(d *gorm.DB) ([]SearchDocumentForEmbedding, error) {
		return NewStore(d, rls).LoadSearchDocumentsForSources(ctx, LoadSearchDocumentsForSourcesInput{TeamID: team, OwnerProfileID: owner, SourceKind: "evidence", SourceIDs: []string{id, id}})
	})
	require.Equal(t, byID, bySource)
	require.Equal(t, row.StoredDocumentHash, byID[0].DocumentHash)
	inline := func(d *gorm.DB, e SearchDocumentEmbedding) error {
		return NewStore(d, rls).CompleteSearchDocumentsWithEmbeddings(ctx, CompleteSearchDocumentsWithEmbeddingsInput{TeamID: team, OwnerProfileID: owner, Documents: []SearchDocumentEmbedding{e}})
	}
	for _, tc := range []struct {
		want   string
		change func(*SearchDocumentEmbedding)
	}{
		{"search_document_id", func(e *SearchDocumentEmbedding) { e.SearchDocumentID = "invalid" }},
		{"dimension mismatch", func(e *SearchDocumentEmbedding) { e.Embedding = e.Embedding[:1] }},
		{"validate inline embedding", func(e *SearchDocumentEmbedding) { e.Embedding = []float32{float32(math.NaN()), 0} }},
	} {
		bad := embedding
		tc.change(&bad)
		require.ErrorContains(t, inline(db, bad), tc.want)
	}
	missing := embedding
	missing.SearchDocumentID = uuid.NewString()
	require.ErrorIs(t, inline(db, missing), ErrSearchStaleVersion)
	for _, tc := range []struct {
		want   string
		change func(*SearchDocumentEmbedding)
	}{
		{"document id", func(e *SearchDocumentEmbedding) { e.SearchDocumentID = "bad" }},
		{"team id", func(e *SearchDocumentEmbedding) { e.TeamID = "" }},
		{"owner id", func(e *SearchDocumentEmbedding) { e.OwnerProfileID = "" }},
		{"fence or vector", func(e *SearchDocumentEmbedding) { e.DocumentHash = "" }},
		{"retired", func(e *SearchDocumentEmbedding) { e.SearchDocumentID = ""; e.Retired = true }},
	} {
		bad := embedding
		tc.change(&bad)
		_, err := store(db).CompleteSearchReconciliationDocuments(ctx, ApplySearchReconciliationInput{EmbeddingContractID: contract, EmbeddingDimensions: 2, Documents: []SearchDocumentEmbedding{bad}})
		require.ErrorContains(t, err, tc.want)
	}
	updated := testfixture.RetriedResult(t, db, apply)
	require.EqualValues(t, 1, updated.UpdatedCount)
	require.Zero(t, updated.RemainingDriftedCount)
	testfixture.AfterInterruptions(t, db, func(d *gorm.DB) error { return inline(d, embedding) })
	embedding.Embedding = []float32{0, 1}
	stale, err := apply(db)
	require.NoError(t, err)
	require.Zero(t, stale.UpdatedCount)
	require.EqualValues(t, 1, stale.SkippedCount)
	testfixture.AfterInterruptions(t, db, func(d *gorm.DB) error {
		return store(d).FinishSearchReconciliationRun(ctx, FinishSearchReconciliationRunInput{RunID: run.RunID, Status: "completed", SelectedCount: 1, EmbeddedCount: 1, UpdatedCount: updated.UpdatedCount})
	})
	matches := testfixture.RetriedResult(t, db, func(d *gorm.DB) ([]search.SearchHit, error) {
		return store(d).SearchFullText(ctx, FullTextSearchInput{TeamID: team, Query: "backups", Limit: 1})
	})
	require.Len(t, matches, 1)
	require.Equal(t, id, matches[0].SourceID)
	vectors := testfixture.RetriedResult(t, db, func(d *gorm.DB) ([]search.SearchHit, error) {
		return store(d).SearchExactVector(ctx, ExactVectorSearchInput{TeamID: team, EmbeddingContractID: contract, QueryEmbedding: []float32{1, 0}, Limit: 1})
	})
	require.Len(t, vectors, 1)
	require.Equal(t, id, vectors[0].SourceID)
	// A security event, its signal, and the quarantine must be atomic.
	event := SecurityEventInput{TeamID: team, OwnerProfileID: owner, IngestID: ingest.IngestID, FragmentID: id, SecurityEventDraft: SecurityEventDraft{EventKind: "reviewer_signal", Decision: "quarantine", Reason: "review", Signals: []SecuritySignalInput{{Kind: "instruction_override", Severity: "high", SpanStart: 0, SpanEnd: 3, Quote: text[:3]}}}}
	invalid := event
	invalid.IngestID = uuid.NewString()
	_, err = NewStore(db, rls).AppendSecurityEvent(ctx, invalid)
	require.ErrorContains(t, err, "does not belong")
	eventID := testfixture.RetriedResult(t, db, func(d *gorm.DB) (string, error) { return NewStore(d, rls).AppendSecurityEvent(ctx, event) })
	var count int
	require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM evidence_security_events e
 JOIN evidence_security_signals s USING(team_id,security_event_id)
 JOIN evidence_quarantines q USING(team_id,fragment_id)
 WHERE e.team_id=? AND e.fragment_id=? AND e.security_event_id=? AND s.quote=?`, team, id, eventID, text[:3]).Row().Scan(&count)
	}))
	require.Equal(t, 1, count)

}
