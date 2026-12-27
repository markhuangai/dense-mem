//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	privacycontract "github.com/markhuangai/dense-mem/internal/privacy/contract"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	session "github.com/markhuangai/dense-mem/internal/session/contract"
	sessionservice "github.com/markhuangai/dense-mem/internal/session/service"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestSessionReceiptFailureRollsBackKnowledgeAndRecoversOriginalIntake(t *testing.T) {
	admin, app, rls, cleanup := setupKnowledgeOwnerDB(t)
	defer cleanup()
	team := createOwnerTeam(t, admin, rls, "session-atomic")
	owner := createOwnerProfile(t, admin, rls, team, "session-owner")
	installOwnerSearchContract(t, admin, rls, "session-atomic", 3, 1)
	ctx, intake := sessionIntakeFixture(t, admin, app, rls, team, owner, domain.MemorySpacePrivate)
	input := ownerRememberInput(team, owner, "session-atomic")
	intake.Request.Events[0].Text = input.Evidence[0].Content
	var err error
	intake.Windows, err = sessionservice.BuildWindows(intake.Request, "o200k_base")
	require.NoError(t, err)
	intake.RequestHash, err = sessionservice.RequestHash(intake.Request)
	require.NoError(t, err)
	store := newSessionFixtureStore(app, rls)
	submission, err := store.StageSession(ctx, intake)
	require.NoError(t, err)
	input.IngestID, input.Commit.IngestID = submission.ID, submission.ID
	input.IdempotencyKey, input.RequestHash = "session:"+submission.ID, intake.RequestHash
	input.SpaceID, input.SpaceGeneration = intake.Scope.SpaceID, intake.Scope.SpaceGeneration
	input.Evidence[0].SourceType = "conversation"
	input.Evidence[0].SourceRef = intake.Request.Framework + ":" + intake.Request.AppName
	input.Evidence[0].Metadata = map[string]any{
		"contract_source_group": "session:" + session.IdentityHash(intake.Request, ""),
		"session": map[string]any{"event_index": 0, "span_start": 0, "span_end": len([]rune(input.Evidence[0].Content)),
			"event_id": "one", "session_id": intake.Request.SessionID, "framework": intake.Request.Framework,
			"app_name": intake.Request.AppName, "user_id": intake.Request.UserID},
	}
	response := sessionCheckpointFixture(submission.ID, submission.Intake.Windows[0])
	response.Excerpts = []session.Excerpt{{EventIndex: 0, Start: 0, End: len([]rune(input.Evidence[0].Content)), Content: input.Evidence[0].Content}}
	checkpoint, err := json.Marshal(response)
	require.NoError(t, err)
	require.NoError(t, store.SaveSessionExtraction(ctx, intake.Scope, submission.ID, 0, checkpoint))
	plan, err := store.PlanRememberEmbeddings(ctx, input)
	require.NoError(t, err)
	prepared := &session.Prepared{Commit: input, Embeddings: ownerEmbeddings(plan, false)}
	result := session.Result{ContractVersion: domain.ContractVersion, SubmissionID: submission.ID, SubmissionKind: "session_ingest", CorrelationID: "fixture", AcceptedEventCount: 1, ProcessingState: "completed", MemoryOutcome: "stored", SearchState: "not_required", Events: []session.EventResult{{EventID: "one", Disposition: "accepted", ProcessingState: "completed", EvidenceIDs: []string{}}}, Errors: []session.Error{}}
	originalResult, err := json.Marshal(result)
	require.NoError(t, err)
	evidence := &prepared.Commit.Evidence[0]
	provenance := evidence.Metadata["session"].(map[string]any)
	originalContent, originalEnd, originalEvent := evidence.Content, provenance["span_end"], provenance["event_id"]
	for _, tampering := range []struct {
		name   string
		change func()
	}{
		{"event identity", func() { provenance["event_id"] = "tampered" }},
		{"span end", func() { provenance["span_end"] = 1 }},
		{"content", func() { evidence.Content = "tampered" }},
	} {
		t.Run(tampering.name, func(t *testing.T) {
			defer func() {
				evidence.Content, provenance["span_end"], provenance["event_id"] = originalContent, originalEnd, originalEvent
			}()
			tampering.change()
			_, err := store.CommitSession(ctx, intake.Scope, submission.ID, prepared, result)
			require.ErrorIs(t, err, session.ErrInvalidInput)
			for _, table := range []string{"knowledge_ingests", "evidence_fragments", "search_documents", "remember_attempts"} {
				require.Zero(t, ownerCount(t, admin, rls, table, team, submission.ID), table)
			}
			require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
				var completedReceipts int
				if err := tx.Raw(`SELECT count(*) FROM session_submission_receipts WHERE submission_id=?::uuid AND body->>'processing_state'='completed'`, submission.ID).Row().Scan(&completedReceipts); err != nil {
					return err
				}
				require.Zero(t, completedReceipts)
				return nil
			}))
		})
	}
	require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
		return tx.Exec(`
		CREATE FUNCTION session_test_receipt_failure() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.body->>'processing_state' = 'completed' THEN RAISE EXCEPTION 'forced receipt failure'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER session_test_receipt_failure BEFORE INSERT ON session_submission_receipts FOR EACH ROW EXECUTE FUNCTION session_test_receipt_failure();
	`).Error
	}))
	_, err = store.CommitSession(ctx, intake.Scope, submission.ID, prepared, result)
	require.ErrorContains(t, err, "forced receipt failure")
	afterFailure, err := json.Marshal(result)
	require.NoError(t, err)
	require.JSONEq(t, string(originalResult), string(afterFailure))
	for _, table := range []string{"knowledge_ingests", "evidence_fragments", "search_documents", "remember_attempts"} {
		require.Zero(t, ownerCount(t, admin, rls, table, team, submission.ID), table)
	}
	failure := result
	failure.ProcessingState = "failed"
	failure.Events = append([]session.EventResult(nil), result.Events...)
	failure.Events[0].ProcessingState = "failed"
	failure.Errors = []session.Error{{Code: "database_failure", Retryable: true, NextAction: "retry_same_request"}}
	require.NoError(t, store.RecordSessionFailure(ctx, intake.Scope, submission.ID, failure))
	replayed, err := store.StageSession(ctx, intake)
	require.NoError(t, err)
	require.Equal(t, submission.ID, replayed.ID)
	require.Len(t, replayed.Extractions, 1)
	require.Equal(t, "failed", replayed.Result.ProcessingState)
	require.Empty(t, replayed.Result.Events[0].EvidenceIDs)
	require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
		return tx.Exec(`DROP TRIGGER session_test_receipt_failure ON session_submission_receipts; DROP FUNCTION session_test_receipt_failure();`).Error
	}))
	completed, err := store.CommitSession(ctx, intake.Scope, submission.ID, prepared, result)
	require.NoError(t, err)
	require.Equal(t, "completed", completed.ProcessingState)
	require.Equal(t, "current", completed.SearchState)
	require.Len(t, completed.Events[0].EvidenceIDs, 1)
	require.Empty(t, result.Events[0].EvidenceIDs)
	for _, table := range []string{"knowledge_ingests", "evidence_fragments", "search_documents", "remember_attempts"} {
		require.EqualValues(t, 1, ownerCount(t, admin, rls, table, team, submission.ID), table)
	}
	replayed, err = store.StageSession(ctx, intake)
	require.NoError(t, err)
	require.Equal(t, *completed, *replayed.Result)
}

func TestSessionCheckpointAndSuccessfulReceiptAreImmutable(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	team := createLedgerTeam(t, admin, rls, "session-checkpoint")
	owner := createLedgerProfile(t, admin, rls, team, "session-owner")
	ctx, intake := sessionIntakeFixture(t, admin, app, rls, team, owner, domain.MemorySpacePrivate)
	store := newSessionFixtureStore(app, rls)
	submission := testfixture.RetriedResult(t, app, func(db *gorm.DB) (*session.Submission, error) {
		return newSessionFixtureStore(db, rls).StageSession(ctx, intake)
	})
	testfixture.AfterInterruptions(t, app, func(db *gorm.DB) error {
		return newSessionFixtureStore(db, rls).RecordSessionDiagnostic(ctx, intake.Scope, submission.ID, json.RawMessage(`{"capture_state":"captured","payload":{}}`))
	})
	testfixture.AfterInterruptions(t, app, func(db *gorm.DB) error {
		return newSessionFixtureStore(db, rls).RecordSessionFailure(ctx, intake.Scope, submission.ID, session.Result{ContractVersion: domain.ContractVersion, SubmissionID: submission.ID, ProcessingState: "failed", SearchState: "not_required", Errors: []session.Error{{Code: "provider_unavailable", Retryable: true}}})
	})
	failed := testfixture.RetriedResult(t, app, func(db *gorm.DB) (*session.Submission, error) {
		return newSessionFixtureStore(db, rls).LookupSession(ctx, intake.Scope, intake.Request.IdempotencyKey)
	})
	require.Equal(t, submission.ID, failed.ID)
	require.Equal(t, "failed", failed.Result.ProcessingState)
	require.True(t, failed.Result.Errors[0].Retryable)
	resumed := testfixture.RetriedResult(t, app, func(db *gorm.DB) (*session.Submission, error) {
		return newSessionFixtureStore(db, rls).StageSession(ctx, intake)
	})
	require.Equal(t, submission.ID, resumed.ID)
	response := sessionCheckpointFixture(submission.ID, submission.Intake.Windows[0])
	body, err := json.Marshal(response)
	require.NoError(t, err)
	testfixture.AfterInterruptions(t, app, func(db *gorm.DB) error {
		return newSessionFixtureStore(db, rls).SaveSessionExtraction(ctx, intake.Scope, submission.ID, 0, body)
	})
	require.NoError(t, store.SaveSessionExtraction(ctx, intake.Scope, submission.ID, 0, body))
	require.ErrorIs(t, store.SaveSessionExtraction(ctx, intake.Scope, submission.ID, 0, json.RawMessage(`{"request_id":"changed"}`)), session.ErrRequestConflict)
	result := session.Result{ContractVersion: domain.ContractVersion, SubmissionID: submission.ID, SubmissionKind: "session_ingest", CorrelationID: "fixture", AcceptedEventCount: 1, ProcessingState: "completed", MemoryOutcome: "no_memory", SearchState: "not_required", Events: []session.EventResult{{EventID: "one", Disposition: "accepted", ProcessingState: "completed", EvidenceIDs: []string{}}}, Errors: []session.Error{}}
	completed := testfixture.RetriedResult(t, app, func(db *gorm.DB) (*session.Result, error) {
		return newSessionFixtureStore(db, rls).CommitSession(ctx, intake.Scope, submission.ID, nil, result)
	})
	require.Equal(t, "not_required", completed.SearchState)
	result.ProcessingState = "failed"
	require.ErrorIs(t, store.RecordSessionFailure(ctx, intake.Scope, submission.ID, result), session.ErrStale)
	replayed, err := store.StageSession(ctx, intake)
	require.NoError(t, err)
	require.Equal(t, "completed", replayed.Result.ProcessingState)
	var count int64
	require.NoError(t, rls.WithSystemTx(context.Background(), admin, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM knowledge_ingests WHERE team_id = ?::uuid`, team).Row().Scan(&count)
	}))
	require.Zero(t, count)
}

func TestSessionPreparedCommitCannotReviveChangedOrErasedPrivateGeneration(t *testing.T) {
	admin, app, rls, cleanup := setupKnowledgeOwnerDB(t)
	defer cleanup()
	installOwnerSearchContract(t, admin, rls, "session-generation", 3, 1)
	for _, kind := range []domain.MemorySpaceKind{domain.MemorySpacePrivate} {
		for _, erase := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/erase=%t", kind, erase), func(t *testing.T) {
				team := createOwnerTeam(t, admin, rls, fmt.Sprintf("session-generation-%s-%t", kind, erase))
				owner := createOwnerProfile(t, admin, rls, team, "owner")
				ctx, intake := sessionIntakeFixture(t, admin, app, rls, team, owner, kind)
				input := ownerRememberInput(team, owner, "session-generation")
				intake.Request.Events[0].Text = input.Evidence[0].Content
				var err error
				intake.Windows, err = sessionservice.BuildWindows(intake.Request, "o200k_base")
				require.NoError(t, err)
				intake.RequestHash, err = sessionservice.RequestHash(intake.Request)
				require.NoError(t, err)
				store := newSessionFixtureStore(app, rls)
				staged, err := store.StageSession(ctx, intake)
				require.NoError(t, err)
				input.IngestID, input.Commit.IngestID = staged.ID, staged.ID
				input.SpaceID, input.SpaceGeneration = intake.Scope.SpaceID, intake.Scope.SpaceGeneration
				input.IdempotencyKey, input.RequestHash = "session:"+staged.ID, intake.RequestHash
				input.Evidence[0].Metadata = map[string]any{"session": map[string]any{"event_index": 0, "span_start": 0, "span_end": len([]rune(input.Evidence[0].Content)), "event_id": "one", "session_id": intake.Request.SessionID}}
				require.NoError(t, store.SaveSessionExtraction(ctx, intake.Scope, staged.ID, 0, json.RawMessage(`{}`)))
				plan, err := store.PlanRememberEmbeddings(ctx, input)
				require.NoError(t, err)
				prepared := &session.Prepared{Commit: input, Embeddings: ownerEmbeddings(plan, false)}
				if erase {
					eraser := privacy.NewPrivateMemoryRepository(app, rls)
					require.NoError(t, eraser.Prepare(ctx))
					operation, _, err := eraser.RequestControlErasure(ctx, uuid.MustParse(intake.Scope.SpaceID), privacycontract.Hash("session", staged.ID), privacycontract.Hash("session-erasure", staged.ID), "operator_request")
					require.NoError(t, err)
					claim, err := eraser.ClaimNext(ctx, "session-test", time.Minute)
					require.NoError(t, err)
					require.NotNil(t, claim)
					require.Equal(t, operation.ID, claim.ID)
					completed, err := eraser.ExecuteClaim(ctx, claim.ID, claim.WorkerID, claim.Fence, nil)
					require.NoError(t, err)
					require.Equal(t, domain.PrivateMemoryErasureCompleted, completed.Status)
				} else {
					require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
						return tx.Exec(`UPDATE memory_spaces SET lifecycle_state='sealed',generation=generation+1,sealed_at=now() WHERE id=?::uuid`, intake.Scope.SpaceID).Error
					}))
				}
				result := session.Result{SubmissionID: staged.ID, ProcessingState: "completed", AcceptedEventCount: 1, Events: []session.EventResult{{EventID: "one", ProcessingState: "completed", Disposition: "accepted", EvidenceIDs: []string{}}}}
				_, err = store.CommitSession(ctx, intake.Scope, staged.ID, prepared, result)
				require.ErrorIs(t, err, session.ErrStale)
				for _, table := range []string{"knowledge_ingests", "evidence_fragments", "search_documents", "remember_attempts"} {
					require.Zero(t, ownerCount(t, admin, rls, table, team, staged.ID), table)
				}
			})
		}
	}
}

// TestSessionCommitWritesCurrentDocumentsOnce commits a session excerpt with
// its provider vector and counts the writes to search_documents with a test
// trigger: the document is inserted once, already current, and never updated.
func TestSessionCommitWritesCurrentDocumentsOnce(t *testing.T) {
	admin, app, rls, cleanup := setupKnowledgeOwnerDB(t)
	defer cleanup()
	team := createOwnerTeam(t, admin, rls, "session-write-once")
	owner := createOwnerProfile(t, admin, rls, team, "session-write-once-owner")
	installOwnerSearchContract(t, admin, rls, "session-write-once", 3, 1)
	ctx, intake := sessionIntakeFixture(t, admin, app, rls, team, owner, domain.MemorySpacePrivate)
	input := ownerRememberInput(team, owner, "session-write-once")
	intake.Request.Events[0].Text = input.Evidence[0].Content
	var err error
	intake.Windows, err = sessionservice.BuildWindows(intake.Request, "o200k_base")
	require.NoError(t, err)
	intake.RequestHash, err = sessionservice.RequestHash(intake.Request)
	require.NoError(t, err)
	store := newSessionFixtureStore(app, rls)
	submission, err := store.StageSession(ctx, intake)
	require.NoError(t, err)
	input.IngestID, input.Commit.IngestID = submission.ID, submission.ID
	input.IdempotencyKey, input.RequestHash = "session:"+submission.ID, intake.RequestHash
	input.SpaceID, input.SpaceGeneration = intake.Scope.SpaceID, intake.Scope.SpaceGeneration
	input.Evidence[0].SourceType = "conversation"
	input.Evidence[0].SourceRef = intake.Request.Framework + ":" + intake.Request.AppName
	input.Evidence[0].Metadata = map[string]any{
		"contract_source_group": "session:" + session.IdentityHash(intake.Request, ""),
		"session": map[string]any{"event_index": 0, "span_start": 0, "span_end": len([]rune(input.Evidence[0].Content)),
			"event_id": "one", "session_id": intake.Request.SessionID, "framework": intake.Request.Framework,
			"app_name": intake.Request.AppName, "user_id": intake.Request.UserID},
	}
	response := sessionCheckpointFixture(submission.ID, submission.Intake.Windows[0])
	response.Excerpts = []session.Excerpt{{EventIndex: 0, Start: 0, End: len([]rune(input.Evidence[0].Content)), Content: input.Evidence[0].Content}}
	checkpoint, err := json.Marshal(response)
	require.NoError(t, err)
	require.NoError(t, store.SaveSessionExtraction(ctx, intake.Scope, submission.ID, 0, checkpoint))
	plan, err := store.PlanRememberEmbeddings(ctx, input)
	require.NoError(t, err)
	prepared := &session.Prepared{Commit: input, Embeddings: ownerEmbeddings(plan, false)}
	result := session.Result{ContractVersion: domain.ContractVersion, SubmissionID: submission.ID, SubmissionKind: "session_ingest", CorrelationID: "fixture", AcceptedEventCount: 1, ProcessingState: "completed", MemoryOutcome: "stored", SearchState: "not_required", Events: []session.EventResult{{EventID: "one", Disposition: "accepted", ProcessingState: "completed", EvidenceIDs: []string{}}}, Errors: []session.Error{}}

	require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
		return tx.Exec(`
		CREATE TABLE session_test_document_writes (operation text NOT NULL, team_id uuid NOT NULL, search_state text NOT NULL);
		CREATE FUNCTION session_test_document_write() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			INSERT INTO session_test_document_writes VALUES (TG_OP, NEW.team_id, NEW.search_state); RETURN NEW; END $$;
		CREATE TRIGGER session_test_document_write AFTER INSERT OR UPDATE ON search_documents FOR EACH ROW EXECUTE FUNCTION session_test_document_write();
		GRANT INSERT ON session_test_document_writes TO PUBLIC;
	`).Error
	}))
	defer func() {
		require.NoError(t, rls.WithSystemTx(context.Background(), admin, func(tx *gorm.DB) error {
			return tx.Exec(`DROP TRIGGER session_test_document_write ON search_documents; DROP FUNCTION session_test_document_write(); DROP TABLE session_test_document_writes;`).Error
		}))
	}()
	completed, err := store.CommitSession(ctx, intake.Scope, submission.ID, prepared, result)
	require.NoError(t, err)
	require.Equal(t, "current", completed.SearchState)
	require.EqualValues(t, 1, ownerCount(t, admin, rls, "search_documents", team, submission.ID))

	type write struct{ Operation, SearchState string }
	var writes []write
	require.NoError(t, admin.Raw(`SELECT operation, search_state FROM session_test_document_writes WHERE team_id = ?::uuid`, team).Scan(&writes).Error)
	require.Equal(t, []write{{Operation: "INSERT", SearchState: "current"}}, writes, "the session document must be inserted current and never rewritten")
	var hasVector bool
	require.NoError(t, admin.Raw(`SELECT bool_and(embedding IS NOT NULL) FROM search_documents WHERE team_id = ?::uuid AND source_kind = 'evidence'`, team).Row().Scan(&hasVector))
	require.True(t, hasVector)
}
