//go:build integration

package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestSearchReconciliationSelectionAndHashFence(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "search-reconciliation-team")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "search-reconciliation-owner")
	contractID := insertSearchTestContract(t, adminDB, rls, "reconciliation", 2, "exact", "")
	repo := newSearchFixtureStore(appDB, rls)
	ledger := NewStore(appDB, rls)
	ingest, err := createTestIngest(ctx, ledger, CreateIngestInput{
		TeamID: teamID, OwnerProfileID: ownerID, IdempotencyKey: "search-reconciliation-evidence",
		RequestHash: sha256Hex("canonical rendered document"), Evidence: []EvidenceInput{{Content: "canonical rendered document"}},
	})
	require.NoError(t, err)
	require.Len(t, ingest.Evidence, 1)

	document, err := repo.UpsertSearchDocument(ctx, UpsertSearchDocumentInput{
		TeamID: teamID, OwnerProfileID: ownerID, SourceKind: "evidence",
		SourceID: ingest.Evidence[0].FragmentID, SourceVersion: 1,
		DocumentText: "stale rendered document",
	})
	require.NoError(t, err)
	run, claimed, err := repo.ReserveSearchReconciliationRun(ctx, SearchReconciliationRunInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Now: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.True(t, claimed)
	require.NotNil(t, run)

	selected, err := repo.SelectSearchReconciliationDocuments(ctx, SearchReconciliationSelectionInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Limit: 256,
	})
	require.NoError(t, err)
	require.Len(t, selected, 1)
	require.Equal(t, "canonical rendered document", selected[0].DocumentText)
	require.NotEqual(t, selected[0].StoredDocumentHash, selected[0].DocumentHash)
	oldHash := selected[0].DocumentHash

	embedding := SearchDocumentEmbedding{
		TeamID: selected[0].TeamID, SearchDocumentID: selected[0].SearchDocumentID,
		OwnerProfileID: selected[0].OwnerProfileID, DocumentText: selected[0].DocumentText,
		DocumentHash: selected[0].DocumentHash, StoredDocumentHash: selected[0].StoredDocumentHash,
		SourceVersion: selected[0].SourceVersion, ProjectionFormat: selected[0].ProjectionFormat,
		ProjectionGenerationID: selected[0].ProjectionGenerationID, DocumentVersion: selected[0].DocumentVersion,
		EmbeddingContractID: selected[0].EmbeddingContractID, EmbeddingDimensions: selected[0].EmbeddingDimensions,
		Embedding: []float32{0.2, 0.8}, SpaceID: selected[0].SpaceID, SpaceGeneration: selected[0].SpaceGeneration,
	}
	apply, err := repo.CompleteSearchReconciliationDocuments(ctx, ApplySearchReconciliationInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Documents: []SearchDocumentEmbedding{embedding},
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, apply.UpdatedCount)
	require.Zero(t, apply.SkippedCount)
	require.Zero(t, apply.RemainingDriftedCount)

	_, err = repo.UpsertSearchDocument(ctx, UpsertSearchDocumentInput{
		TeamID: teamID, OwnerProfileID: ownerID, SourceKind: "evidence",
		SourceID: document.SourceID, SourceVersion: 2, DocumentText: "new rendered document",
	})
	require.NoError(t, err)
	selectedAfterUpdate, err := repo.SelectSearchReconciliationDocuments(ctx, SearchReconciliationSelectionInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Limit: 256,
	})
	require.NoError(t, err)
	require.Len(t, selectedAfterUpdate, 1)
	require.Equal(t, oldHash, selectedAfterUpdate[0].DocumentHash)
	require.NotEqual(t, selectedAfterUpdate[0].StoredDocumentHash, selectedAfterUpdate[0].DocumentHash)

	staleApply, err := repo.CompleteSearchReconciliationDocuments(ctx, ApplySearchReconciliationInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Documents: []SearchDocumentEmbedding{embedding},
	})
	require.NoError(t, err)
	require.Zero(t, staleApply.UpdatedCount)
	require.EqualValues(t, 1, staleApply.SkippedCount)
	require.EqualValues(t, 1, staleApply.RemainingDriftedCount)

	freshEmbedding := embedding
	freshEmbedding.DocumentVersion = selectedAfterUpdate[0].DocumentVersion
	freshEmbedding.StoredDocumentHash = selectedAfterUpdate[0].StoredDocumentHash
	apply, err = repo.CompleteSearchReconciliationDocuments(ctx, ApplySearchReconciliationInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Documents: []SearchDocumentEmbedding{freshEmbedding},
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, apply.UpdatedCount)
	require.Zero(t, apply.SkippedCount)
	require.Zero(t, apply.RemainingDriftedCount)

	require.NoError(t, repo.FinishSearchReconciliationRun(ctx, FinishSearchReconciliationRunInput{
		RunID: run.RunID, Status: "completed", SelectedCount: 1, EmbeddedCount: 1,
		UpdatedCount: apply.UpdatedCount, DriftedCount: apply.RemainingDriftedCount,
	}))
	searchExactVectorOrdersResultsByDistance(t)
	searchReconciliationReservationSerializesAcrossInstances(t)
}

func searchExactVectorOrdersResultsByDistance(t *testing.T) {
	t.Helper()
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "search-exact-vector-order")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "search-exact-vector-order-owner")
	contractID := insertSearchTestContract(t, adminDB, rls, "exact-vector-order", 2, "exact", "")
	repo := newSearchFixtureStore(appDB, rls)

	closest := upsertSearchDocumentForTest(t, repo, teamID, ownerID, "vector vector vector", 1)
	middle := upsertSearchDocumentForTest(t, repo, teamID, ownerID, "vector vector", 1)
	farthest := upsertSearchDocumentForTest(t, repo, teamID, ownerID, "vector", 1)
	require.Equal(t, contractID, closest.EmbeddingContractID)
	require.Equal(t, contractID, middle.EmbeddingContractID)
	require.Equal(t, contractID, farthest.EmbeddingContractID)
	completeSearchDocumentsForTest(t, repo, teamID, map[string][]float32{
		closest.SearchDocumentID:  {1, 0},
		middle.SearchDocumentID:   {0.8, 0.6},
		farthest.SearchDocumentID: {0, 1},
	})
	textHits, err := repo.SearchFullText(ctx, FullTextSearchInput{
		TeamID: teamID, Query: "vector", Limit: 3,
	})
	require.NoError(t, err)
	require.Len(t, textHits, 3)
	require.Equal(t, []string{closest.SourceID, middle.SourceID, farthest.SourceID}, []string{
		textHits[0].SourceID, textHits[1].SourceID, textHits[2].SourceID,
	})
	require.Greater(t, textHits[0].TextRank, textHits[1].TextRank)
	require.Greater(t, textHits[1].TextRank, textHits[2].TextRank)

	vectorHits, err := repo.SearchExactVector(ctx, ExactVectorSearchInput{
		TeamID: teamID, EmbeddingContractID: contractID,
		QueryEmbedding: []float32{1, 0}, Limit: 3,
	})
	require.NoError(t, err)
	require.Len(t, vectorHits, 3)
	require.Equal(t, []string{closest.SourceID, middle.SourceID, farthest.SourceID}, []string{
		vectorHits[0].SourceID, vectorHits[1].SourceID, vectorHits[2].SourceID,
	})
	require.InDelta(t, 0, vectorHits[0].Distance, 1e-6)
	require.InDelta(t, 0.2, vectorHits[1].Distance, 1e-6)
	require.InDelta(t, 1, vectorHits[2].Distance, 1e-6)
}

func searchReconciliationReservationSerializesAcrossInstances(t *testing.T) {
	t.Helper()
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	contractID := insertSearchTestContract(t, adminDB, rls, "reconciliation-concurrency", 2, "exact", "")
	firstRepo := newSearchFixtureStore(appDB, rls)
	secondRepo := newSearchFixtureStore(appDB, rls)
	const lockKey = "dense-mem.search-reconciliation"

	competing := make(chan struct {
		run     *SearchReconciliationRun
		claimed bool
		err     error
	}, 1)
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		require.NoError(t, tx.Exec(`SELECT pg_advisory_xact_lock(hashtext(?))`, lockKey).Error)
		go func() {
			run, claimed, err := secondRepo.ReserveSearchReconciliationRun(ctx, SearchReconciliationRunInput{
				EmbeddingContractID: contractID, EmbeddingDimensions: 2, Now: time.Now().UTC(),
			})
			competing <- struct {
				run     *SearchReconciliationRun
				claimed bool
				err     error
			}{run: run, claimed: claimed, err: err}
		}()
		select {
		case result := <-competing:
			require.NoError(t, result.err)
			require.False(t, result.claimed)
			require.Nil(t, result.run)
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	}))

	run, claimed, err := firstRepo.ReserveSearchReconciliationRun(ctx, SearchReconciliationRunInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Now: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.True(t, claimed)
	require.NotNil(t, run)
	require.NoError(t, firstRepo.FinishSearchReconciliationRun(ctx, FinishSearchReconciliationRunInput{
		RunID: run.RunID, Status: "completed",
	}))
}

func TestSearchReconciliationLateBatchFailureRollsBackEarlierUpdates(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "search-reconciliation-late-rollback")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "search-reconciliation-late-rollback-owner")
	contractID := insertSearchTestContract(t, adminDB, rls, "reconciliation-late-rollback", 2, "exact", "")
	repo := newSearchFixtureStore(appDB, rls)
	first := upsertSearchDocumentForTest(t, repo, teamID, ownerID, "first rollback document", 1)
	second := upsertSearchDocumentForTest(t, repo, teamID, ownerID, "second rollback document", 1)
	selected, err := repo.SelectSearchReconciliationDocuments(ctx, SearchReconciliationSelectionInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Limit: 2,
	})
	require.NoError(t, err)
	require.Len(t, selected, 2)

	toEmbedding := func(document SearchDocumentForEmbedding, vector []float32) SearchDocumentEmbedding {
		return SearchDocumentEmbedding{
			TeamID: document.TeamID, SearchDocumentID: document.SearchDocumentID,
			OwnerProfileID: document.OwnerProfileID, SourceKind: document.SourceKind, SourceID: document.SourceID,
			DocumentText: document.DocumentText, DocumentHash: document.DocumentHash, StoredDocumentHash: document.StoredDocumentHash,
			SourceVersion: document.SourceVersion, ProjectionFormat: document.ProjectionFormat,
			ProjectionGenerationID: document.ProjectionGenerationID, DocumentVersion: document.DocumentVersion,
			EmbeddingContractID: document.EmbeddingContractID, EmbeddingDimensions: document.EmbeddingDimensions,
			Embedding: vector, SpaceID: document.SpaceID, SpaceGeneration: document.SpaceGeneration,
		}
	}
	firstEmbedding := toEmbedding(selected[0], []float32{0.6, 0.8})
	secondEmbedding := toEmbedding(selected[1], []float32{0.6})
	_, err = repo.CompleteSearchReconciliationDocuments(ctx, ApplySearchReconciliationInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2,
		Documents: []SearchDocumentEmbedding{firstEmbedding, secondEmbedding},
	})
	require.Error(t, err)

	for _, documentID := range []string{first.SearchDocumentID, second.SearchDocumentID} {
		var state string
		var hasEmbedding bool
		require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
			return tx.Raw(`
				SELECT search_state, embedding IS NOT NULL
				FROM search_documents
				WHERE team_id = ?::uuid AND search_document_id = ?::uuid
			`, teamID, documentID).Row().Scan(&state, &hasEmbedding)
		}))
		require.Equal(t, "pending", state)
		require.False(t, hasEmbedding)
	}
}

func TestSearchReconciliationRepairWriteRaceSkipsStaleSnapshot(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	teamID := createLedgerTeam(t, adminDB, rls, "search-reconciliation-repair-race")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "search-reconciliation-repair-race-owner")
	contractID := insertSearchTestContract(t, adminDB, rls, "reconciliation-repair-race", 2, "exact", "")
	repo := newSearchFixtureStore(appDB, rls)
	document := upsertSearchDocumentForTest(t, repo, teamID, ownerID, "stale repair document", 1)
	selected, err := repo.SelectSearchReconciliationDocuments(ctx, SearchReconciliationSelectionInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Limit: 1,
	})
	require.NoError(t, err)
	require.Len(t, selected, 1)
	snapshot := selected[0]
	embedding := SearchDocumentEmbedding{
		TeamID: snapshot.TeamID, SearchDocumentID: snapshot.SearchDocumentID,
		OwnerProfileID: snapshot.OwnerProfileID, SourceKind: snapshot.SourceKind, SourceID: snapshot.SourceID,
		DocumentText: snapshot.DocumentText, DocumentHash: snapshot.DocumentHash, StoredDocumentHash: snapshot.StoredDocumentHash,
		SourceVersion: snapshot.SourceVersion, ProjectionFormat: snapshot.ProjectionFormat,
		ProjectionGenerationID: snapshot.ProjectionGenerationID, DocumentVersion: snapshot.DocumentVersion,
		EmbeddingContractID: snapshot.EmbeddingContractID, EmbeddingDimensions: snapshot.EmbeddingDimensions,
		Embedding: []float32{0.6, 0.8}, SpaceID: snapshot.SpaceID, SpaceGeneration: snapshot.SpaceGeneration,
	}

	started := make(chan struct{})
	resultCh := make(chan struct {
		result *SearchReconciliationApplyResult
		err    error
	}, 1)
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		var lockedID string
		if err := tx.Raw(`
			SELECT search_document_id::text
			FROM search_documents
			WHERE team_id = ?::uuid AND search_document_id = ?::uuid
			FOR UPDATE
		`, teamID, document.SearchDocumentID).Row().Scan(&lockedID); err != nil {
			return err
		}
		go func() {
			close(started)
			result, err := repo.CompleteSearchReconciliationDocuments(ctx, ApplySearchReconciliationInput{
				EmbeddingContractID: contractID, EmbeddingDimensions: 2,
				Documents: []SearchDocumentEmbedding{embedding},
			})
			resultCh <- struct {
				result *SearchReconciliationApplyResult
				err    error
			}{result: result, err: err}
		}()
		<-started
		newHash := sha256Hex("writer won the repair race")
		return tx.Exec(`
			UPDATE search_documents
			SET document_text = ?, document_hash = ?, document_version = document_version + 1,
			    search_state = 'pending', embedding = NULL, updated_at = clock_timestamp()
			WHERE team_id = ?::uuid AND search_document_id = ?::uuid
		`, "writer won the repair race", newHash, teamID, document.SearchDocumentID).Error
	}))
	result := <-resultCh
	require.NoError(t, result.err)
	require.NotNil(t, result.result)
	require.Zero(t, result.result.UpdatedCount)
	require.EqualValues(t, 1, result.result.SkippedCount)

	var state, hash string
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`
			SELECT search_state, document_hash
			FROM search_documents
			WHERE team_id = ?::uuid AND search_document_id = ?::uuid
		`, teamID, document.SearchDocumentID).Row().Scan(&state, &hash)
	}))
	require.Equal(t, "pending", state)
	require.Equal(t, sha256Hex("writer won the repair race"), hash)
}

func TestSearchReconciliationSuppressesHistoricalEvidenceAliases(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	contractID := insertSearchTestContract(t, adminDB, rls, "reconciliation-alias", 2, "exact", "")
	teamID := createLedgerTeam(t, adminDB, rls, "reconciliation-alias-team")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "reconciliation-alias-owner")
	ledger := NewStore(appDB, rls)
	repo := newSearchFixtureStore(appDB, rls)
	content := "canonical reconciliation document"
	canonical, err := createTestIngest(ctx, ledger, CreateIngestInput{
		TeamID: teamID, OwnerProfileID: ownerID, IdempotencyKey: "reconciliation-alias-canonical",
		RequestHash: sha256Hex("reconciliation-alias-canonical"), Evidence: []EvidenceInput{{Content: content}},
	})
	require.NoError(t, err)
	alias, err := createTestIngest(ctx, ledger, CreateIngestInput{
		TeamID: teamID, OwnerProfileID: ownerID, IdempotencyKey: "reconciliation-alias-alias",
		RequestHash: sha256Hex("reconciliation-alias-alias"), Evidence: []EvidenceInput{{Content: content}},
	})
	require.NoError(t, err)
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Exec(`
			INSERT INTO evidence_exact_aliases (
				team_id, alias_fragment_id, alias_owner_profile_id,
				canonical_fragment_id, canonical_owner_profile_id
			) VALUES (?::uuid, ?::uuid, ?::uuid, ?::uuid, ?::uuid)
		`, teamID, alias.Evidence[0].FragmentID, ownerID, canonical.Evidence[0].FragmentID, ownerID).Error
	}))
	upsertRecallEvidenceSearchDocumentForTest(t, ctx, repo, teamID, ownerID, canonical.Evidence[0])
	upsertRecallEvidenceSearchDocumentForTest(t, ctx, repo, teamID, ownerID, alias.Evidence[0])
	var aliasState string
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`
			SELECT document.search_state
			FROM search_documents AS document
			WHERE document.team_id = ?::uuid
			  AND document.source_kind = 'evidence'
			  AND document.source_id = ?::uuid
		`, teamID, alias.Evidence[0].FragmentID).Row().Scan(&aliasState)
	}))
	require.Equal(t, "not_required", aliasState)

	selected, err := repo.SelectSearchReconciliationDocuments(ctx, SearchReconciliationSelectionInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Limit: 10,
	})
	require.NoError(t, err)
	require.Len(t, selected, 1)
	require.Equal(t, canonical.Evidence[0].FragmentID, selected[0].SourceID)
	tracer := &convergenceStatementTracker{Interface: appDB.Logger}
	measured := newSearchFixtureStore(appDB.Session(&gorm.Session{Logger: tracer}), rls)
	convergence, err := measured.GetSearchConvergence(ctx, SearchConvergenceInput{EmbeddingContractID: contractID, EmbeddingDimensions: 2})
	require.NoError(t, err)
	require.EqualValues(t, 1, convergence.ExpectedDocuments)
	require.EqualValues(t, 1, convergence.DriftedDocuments)
	require.Equal(t, "attention_required", convergence.Status)
	require.Equal(t, 2, tracer.projectionReads, "convergence reads current and missing documents once each")
}

type convergenceStatementTracker struct {
	logger.Interface
	projectionReads int
}

func (l *convergenceStatementTracker) Trace(ctx context.Context, started time.Time, query func() (string, int64), err error) {
	text, _ := query()
	if strings.Contains(text, "search_documents") {
		l.projectionReads++
	}
	l.Interface.Trace(ctx, started, query, err)

}

func TestSearchReconciliationProjectsSafeHistoricalRejectedEvidence(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "search-reconciliation-rejected")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "search-reconciliation-rejected-owner")
	contractID := insertSearchTestContract(t, adminDB, rls, "reconciliation-rejected", 2, "exact", "")
	ledger := NewStore(appDB, rls)
	repo := newSearchFixtureStore(appDB, rls)
	rejected, err := createTestIngest(ctx, ledger, CreateIngestInput{
		TeamID: teamID, OwnerProfileID: ownerID, IdempotencyKey: "search-reconciliation-rejected",
		RequestHash: sha256Hex("rejected evidence"), Status: "rejected",
		Evidence: []EvidenceInput{{Content: "rejected evidence"}},
	})
	require.NoError(t, err)
	require.Len(t, rejected.Evidence, 1)

	selected, err := repo.SelectSearchReconciliationDocuments(ctx, SearchReconciliationSelectionInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Limit: 256,
	})
	require.NoError(t, err)
	require.Len(t, selected, 1)
	require.Equal(t, rejected.Evidence[0].FragmentID, selected[0].SourceID)
	require.Empty(t, selected[0].SearchDocumentID)

	convergence, err := repo.GetSearchConvergence(ctx, SearchConvergenceInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2,
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, convergence.ExpectedDocuments)
	require.EqualValues(t, 1, convergence.DriftedDocuments)
	require.Zero(t, convergence.CurrentDocuments)
	require.Contains(t, convergence.DriftClasses, SearchDocumentDriftCount{Class: "canonical_document_missing", Count: 1})

	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Exec(`
			UPDATE teams
			SET status = 'deleted', deleted_at = clock_timestamp(), updated_at = clock_timestamp()
			WHERE id = ?::uuid
		`, teamID).Error
	}))
	selectedEmbedding := SearchDocumentEmbedding{
		TeamID: selected[0].TeamID, SearchDocumentID: selected[0].SearchDocumentID,
		OwnerProfileID: selected[0].OwnerProfileID, SourceKind: selected[0].SourceKind,
		SourceID: selected[0].SourceID, DocumentText: selected[0].DocumentText,
		DocumentHash: selected[0].DocumentHash, StoredDocumentHash: selected[0].StoredDocumentHash,
		SourceVersion: selected[0].SourceVersion, ProjectionFormat: selected[0].ProjectionFormat,
		ProjectionGenerationID: selected[0].ProjectionGenerationID, DocumentVersion: selected[0].DocumentVersion,
		EmbeddingContractID: selected[0].EmbeddingContractID, EmbeddingDimensions: selected[0].EmbeddingDimensions,
		Embedding: []float32{0.6, 0.8}, SpaceID: selected[0].SpaceID, SpaceGeneration: selected[0].SpaceGeneration,
	}
	deletedTeamApply, err := repo.CompleteSearchReconciliationDocuments(ctx, ApplySearchReconciliationInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2,
		Documents: []SearchDocumentEmbedding{selectedEmbedding},
	})
	require.NoError(t, err)
	require.Zero(t, deletedTeamApply.UpdatedCount)
	require.EqualValues(t, 1, deletedTeamApply.SkippedCount)
	var deletedTeamDocumentCount int64
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`
			SELECT count(*)
			FROM search_documents
			WHERE team_id = ?::uuid AND source_kind = 'evidence' AND source_id = ?::uuid
		`, teamID, selected[0].SourceID).Scan(&deletedTeamDocumentCount).Error
	}))
	require.Zero(t, deletedTeamDocumentCount)
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Exec(`
			UPDATE teams
			SET status = 'active', deleted_at = NULL, updated_at = clock_timestamp()
			WHERE id = ?::uuid
		`, teamID).Error
	}))

	apply, err := repo.CompleteSearchReconciliationDocuments(ctx, ApplySearchReconciliationInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2,
		Documents: []SearchDocumentEmbedding{selectedEmbedding},
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, apply.UpdatedCount)
	require.Zero(t, apply.RemainingDriftedCount)

	convergence, err = repo.GetSearchConvergence(ctx, SearchConvergenceInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2,
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, convergence.ExpectedDocuments)
	require.EqualValues(t, 1, convergence.CurrentDocuments)
	require.Zero(t, convergence.DriftedDocuments)
}

func TestSearchReconciliationSelectionAdvancesDurableCursorPastHealthyDocuments(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "search-reconciliation-cursor")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "search-reconciliation-cursor-owner")
	contractID := insertSearchTestContract(t, adminDB, rls, "reconciliation-cursor", 2, "exact", "")
	ledger := NewStore(appDB, rls)
	repo := newSearchFixtureStore(appDB, rls)

	healthy, err := createTestIngest(ctx, ledger, CreateIngestInput{
		TeamID: teamID, OwnerProfileID: ownerID, IdempotencyKey: "search-reconciliation-cursor-healthy",
		RequestHash: sha256Hex("healthy cursor document"), Evidence: []EvidenceInput{{
			FragmentID: "00000000-0000-0000-0000-000000000001", Content: "healthy cursor document",
		}},
	})
	require.NoError(t, err)
	drifted, err := createTestIngest(ctx, ledger, CreateIngestInput{
		TeamID: teamID, OwnerProfileID: ownerID, IdempotencyKey: "search-reconciliation-cursor-drifted",
		RequestHash: sha256Hex("drifted cursor document"), Evidence: []EvidenceInput{{
			FragmentID: "00000000-0000-0000-0000-000000000002", Content: "drifted cursor document",
		}},
	})
	require.NoError(t, err)

	healthyDocument, err := repo.UpsertSearchDocument(ctx, UpsertSearchDocumentInput{
		TeamID: teamID, OwnerProfileID: ownerID, SourceKind: "evidence",
		SourceID: healthy.Evidence[0].FragmentID, SourceVersion: 1,
		DocumentText: "healthy cursor document", EmbeddingContractID: contractID,
	})
	require.NoError(t, err)
	completeSearchDocumentsForTest(t, repo, teamID, map[string][]float32{
		healthyDocument.SearchDocumentID: {0.6, 0.8},
	})
	_, err = repo.UpsertSearchDocument(ctx, UpsertSearchDocumentInput{
		TeamID: teamID, OwnerProfileID: ownerID, SourceKind: "evidence",
		SourceID: drifted.Evidence[0].FragmentID, SourceVersion: 1,
		DocumentText: "stale cursor document", EmbeddingContractID: contractID,
	})
	require.NoError(t, err)

	firstRun, claimed, err := repo.ReserveSearchReconciliationRun(ctx, SearchReconciliationRunInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Now: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.True(t, claimed)
	selected, err := repo.SelectSearchReconciliationDocuments(ctx, SearchReconciliationSelectionInput{
		RunID: firstRun.RunID, EmbeddingContractID: contractID, EmbeddingDimensions: 2, Limit: 1,
	})
	require.NoError(t, err)
	// The first bounded page contains only the healthy document, so it is
	// skipped after hydration while the cursor still advances past it.
	require.Empty(t, selected)
	require.NoError(t, repo.FinishSearchReconciliationRun(ctx, FinishSearchReconciliationRunInput{
		RunID: firstRun.RunID, Status: "completed",
	}))

	secondRun, claimed, err := repo.ReserveSearchReconciliationRun(ctx, SearchReconciliationRunInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Now: time.Now().UTC().Add(time.Second),
	})
	require.NoError(t, err)
	require.True(t, claimed)
	selected, err = repo.SelectSearchReconciliationDocuments(ctx, SearchReconciliationSelectionInput{
		RunID: secondRun.RunID, EmbeddingContractID: contractID, EmbeddingDimensions: 2, Limit: 1,
	})
	require.NoError(t, err)
	require.Len(t, selected, 1)
	require.Equal(t, drifted.Evidence[0].FragmentID, selected[0].SourceID)
	require.NoError(t, repo.FinishSearchReconciliationRun(ctx, FinishSearchReconciliationRunInput{
		RunID: secondRun.RunID, Status: "failed", LastError: "provider_unavailable",
	}))
	var cursorCleared bool
	require.NoError(t, adminDB.Raw(`
		SELECT selection_cursor_observed_at IS NULL
		   AND selection_cursor_team_id IS NULL
		   AND selection_cursor_source_kind IS NULL
		   AND selection_cursor_source_id IS NULL
		   AND selection_cursor_search_document_id IS NULL
		FROM search_reconciliation_runs
		WHERE reconciliation_run_id = ?::uuid
	`, secondRun.RunID).Row().Scan(&cursorCleared))
	require.True(t, cursorCleared)
}

func TestSearchReconciliationCanonicalSourceSetAndSpaceFence(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "search-reconciliation-source-set")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "search-reconciliation-source-owner")
	contractID := insertSearchTestContract(t, adminDB, rls, "reconciliation-source-set", 2, "exact", "")
	repo := newSearchFixtureStore(appDB, rls)
	ledger := NewStore(appDB, rls)
	ingest, err := createTestIngest(ctx, ledger, CreateIngestInput{
		TeamID: teamID, OwnerProfileID: ownerID, IdempotencyKey: "search-reconciliation-source-set",
		RequestHash: sha256Hex("source-set canonical evidence"), Evidence: []EvidenceInput{{Content: "source-set canonical evidence"}},
	})
	require.NoError(t, err)
	require.Len(t, ingest.Evidence, 1)

	convergence, err := repo.GetSearchConvergence(ctx, SearchConvergenceInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2,
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, convergence.ExpectedDocuments)
	require.EqualValues(t, 1, convergence.DriftedDocuments)
	require.Contains(t, convergence.DriftClasses, SearchDocumentDriftCount{Class: "canonical_document_missing", Count: 1})

	selected, err := repo.SelectSearchReconciliationDocuments(ctx, SearchReconciliationSelectionInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Limit: 256,
	})
	require.NoError(t, err)
	require.Len(t, selected, 1)
	require.Equal(t, ingest.Evidence[0].FragmentID, selected[0].SourceID)
	require.Empty(t, selected[0].SearchDocumentID)
	completion := SearchDocumentEmbedding{
		TeamID: selected[0].TeamID, SearchDocumentID: selected[0].SearchDocumentID,
		OwnerProfileID: selected[0].OwnerProfileID, SourceKind: selected[0].SourceKind,
		SourceID: selected[0].SourceID, DocumentText: selected[0].DocumentText,
		DocumentHash: selected[0].DocumentHash, StoredDocumentHash: selected[0].StoredDocumentHash,
		SourceVersion: selected[0].SourceVersion, ProjectionFormat: selected[0].ProjectionFormat,
		ProjectionGenerationID: selected[0].ProjectionGenerationID, DocumentVersion: selected[0].DocumentVersion,
		EmbeddingContractID: selected[0].EmbeddingContractID, EmbeddingDimensions: selected[0].EmbeddingDimensions,
		Embedding: []float32{0.3, 0.7}, SpaceID: selected[0].SpaceID, SpaceGeneration: selected[0].SpaceGeneration,
	}
	apply, err := repo.CompleteSearchReconciliationDocuments(ctx, ApplySearchReconciliationInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2,
		Documents: []SearchDocumentEmbedding{completion},
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, apply.UpdatedCount)
	require.Zero(t, apply.RemainingDriftedCount)
	completion.Embedding = []float32{0.7, 0.3}
	replayed, err := repo.CompleteSearchReconciliationDocuments(ctx, ApplySearchReconciliationInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2,
		Documents: []SearchDocumentEmbedding{completion},
	})
	require.NoError(t, err)
	require.Zero(t, replayed.UpdatedCount)
	require.EqualValues(t, 1, replayed.SkippedCount)
	var currentVector string
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT embedding::text FROM search_documents WHERE team_id=?::uuid AND source_kind='evidence'
			AND source_id=?::uuid AND embedding_contract_id=?::uuid`, teamID, ingest.Evidence[0].FragmentID, contractID).Row().Scan(&currentVector)
	}))
	require.Equal(t, "[0.3,0.7]", currentVector)
	loaded, err := repo.LoadSearchDocumentsForSources(ctx, LoadSearchDocumentsForSourcesInput{
		TeamID: teamID, OwnerProfileID: ownerID, SourceKind: "evidence", SourceIDs: []string{ingest.Evidence[0].FragmentID},
	})
	require.NoError(t, err)
	require.Len(t, loaded, 1)
	selected[0] = loaded[0]

	privateSpace, err := ensurePrivateSpaceForOwner(t, appDB, rls, ctx, uuid.MustParse(teamID), uuid.MustParse(ownerID))
	require.NoError(t, err)
	var privateGeneration int64
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT generation FROM memory_spaces WHERE id = ?::uuid`, privateSpace.ID).Row().Scan(&privateGeneration)
	}))
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Exec(`
			UPDATE search_documents
			SET space_id = ?::uuid, space_generation = ?
			WHERE team_id = ?::uuid AND search_document_id = ?::uuid
		`, privateSpace.ID, privateGeneration, teamID, selected[0].SearchDocumentID).Error
	}))

	spaceDrift, err := repo.SelectSearchReconciliationDocuments(ctx, SearchReconciliationSelectionInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Limit: 256,
	})
	require.NoError(t, err)
	require.Len(t, spaceDrift, 1)
	require.Equal(t, selected[0].SpaceID, spaceDrift[0].SpaceID)
	spaceApply := SearchDocumentEmbedding{
		TeamID: spaceDrift[0].TeamID, SearchDocumentID: spaceDrift[0].SearchDocumentID,
		OwnerProfileID: spaceDrift[0].OwnerProfileID, DocumentText: spaceDrift[0].DocumentText,
		DocumentHash: spaceDrift[0].DocumentHash, StoredDocumentHash: spaceDrift[0].StoredDocumentHash,
		SourceVersion: spaceDrift[0].SourceVersion, ProjectionFormat: spaceDrift[0].ProjectionFormat,
		ProjectionGenerationID: spaceDrift[0].ProjectionGenerationID, DocumentVersion: spaceDrift[0].DocumentVersion,
		EmbeddingContractID: spaceDrift[0].EmbeddingContractID, EmbeddingDimensions: spaceDrift[0].EmbeddingDimensions,
		Embedding: []float32{0.3, 0.7}, SpaceID: spaceDrift[0].SpaceID, SpaceGeneration: spaceDrift[0].SpaceGeneration,
	}
	spaceResult, err := repo.CompleteSearchReconciliationDocuments(ctx, ApplySearchReconciliationInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Documents: []SearchDocumentEmbedding{spaceApply},
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, spaceResult.UpdatedCount)
	require.Zero(t, spaceResult.RemainingDriftedCount)

	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Exec(`
			INSERT INTO evidence_quarantines (team_id, fragment_id, ingest_id, owner_profile_id, status, reason)
			VALUES (?::uuid, ?::uuid, ?::uuid, ?::uuid, 'active', 'source retired for reconciliation')
		`, teamID, ingest.Evidence[0].FragmentID, ingest.IngestID, ownerID).Error
	}))
	retired, err := repo.SelectSearchReconciliationDocuments(ctx, SearchReconciliationSelectionInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Limit: 256,
	})
	require.NoError(t, err)
	require.Len(t, retired, 1)
	require.True(t, retired[0].Retired)
	var state string
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT search_state FROM search_documents WHERE team_id = ?::uuid AND search_document_id = ?::uuid`, teamID, selected[0].SearchDocumentID).Row().Scan(&state)
	}))
	require.Equal(t, "current", state)
	retiredResult := SearchDocumentEmbedding{
		TeamID: retired[0].TeamID, SearchDocumentID: retired[0].SearchDocumentID,
		OwnerProfileID: retired[0].OwnerProfileID, SourceKind: retired[0].SourceKind,
		SourceID: retired[0].SourceID, DocumentText: retired[0].DocumentText,
		DocumentHash: retired[0].DocumentHash, SourceVersion: retired[0].SourceVersion,
		ProjectionFormat: retired[0].ProjectionFormat, ProjectionGenerationID: retired[0].ProjectionGenerationID,
		DocumentVersion: retired[0].DocumentVersion, EmbeddingContractID: retired[0].EmbeddingContractID,
		EmbeddingDimensions: retired[0].EmbeddingDimensions, SpaceID: retired[0].SpaceID,
		SpaceGeneration: retired[0].SpaceGeneration, Retired: true,
	}
	retiredApply, err := repo.CompleteSearchReconciliationDocuments(ctx, ApplySearchReconciliationInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2,
		Documents: []SearchDocumentEmbedding{retiredResult},
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, retiredApply.UpdatedCount)
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT search_state FROM search_documents WHERE team_id = ?::uuid AND search_document_id = ?::uuid`, teamID, selected[0].SearchDocumentID).Row().Scan(&state)
	}))
	require.Equal(t, "not_required", state)
}

func TestSearchReconciliationRetiresLifecycleTerminalEvidence(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "search-reconciliation-lifecycle")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "search-reconciliation-lifecycle-owner")
	contractID := insertSearchTestContract(t, adminDB, rls, "reconciliation-lifecycle", 2, "exact", "")
	ledger := NewStore(appDB, rls)
	repo := newSearchFixtureStore(appDB, rls)
	ingest, err := createTestIngest(ctx, ledger, CreateIngestInput{
		TeamID: teamID, OwnerProfileID: ownerID, IdempotencyKey: "search-reconciliation-lifecycle",
		RequestHash: sha256Hex("lifecycle reconciliation evidence"), Evidence: []EvidenceInput{{Content: "lifecycle reconciliation evidence"}},
	})
	require.NoError(t, err)
	require.Len(t, ingest.Evidence, 1)
	document, err := repo.UpsertSearchDocument(ctx, UpsertSearchDocumentInput{
		TeamID: teamID, OwnerProfileID: ownerID, SourceKind: "evidence",
		SourceID: ingest.Evidence[0].FragmentID, SourceVersion: 1,
		DocumentText: ingest.Evidence[0].Content, EmbeddingContractID: contractID,
	})
	require.NoError(t, err)
	require.NoError(t, rls.WithSystemTx(ctx, appDB, func(tx *gorm.DB) error {
		return tx.Exec(`
			UPDATE search_documents
			SET search_state = 'current', embedding = '[0.6,0.8]'::vector,
			    embedding_updated_at = clock_timestamp()
			WHERE team_id = ?::uuid AND search_document_id = ?::uuid
		`, teamID, document.SearchDocumentID).Error
	}))

	_, err = ledger.RetractEvidence(ctx, RetractEvidenceInput{
		TeamID: teamID, OwnerProfileID: ownerID,
		EvidenceIDs: []string{ingest.Evidence[0].FragmentID},
		Reason:      "lifecycle reconciliation regression", IdempotencyKey: "retract-lifecycle-reconciliation",
		RequestHash: "sha256:retract-lifecycle-reconciliation",
	})
	require.NoError(t, err)

	selected, err := repo.SelectSearchReconciliationDocuments(ctx, SearchReconciliationSelectionInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Limit: 256,
	})
	require.NoError(t, err)
	require.Empty(t, selected)
	var state string
	require.NoError(t, rls.WithSystemTx(ctx, appDB, func(tx *gorm.DB) error {
		return tx.Raw(`
			SELECT search_state
			FROM search_documents
			WHERE team_id = ?::uuid AND search_document_id = ?::uuid
		`, teamID, document.SearchDocumentID).Row().Scan(&state)
	}))
	require.Equal(t, "not_required", state)

	convergence, err := repo.GetSearchConvergence(ctx, SearchConvergenceInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2,
	})
	require.NoError(t, err)
	require.Zero(t, convergence.DriftedDocuments)
}

func TestSearchReconciliationExcludesLifecycleTerminalEvidenceWithoutDocument(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "search-reconciliation-lifecycle-missing")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "search-reconciliation-lifecycle-missing-owner")
	contractID := insertSearchTestContract(t, adminDB, rls, "reconciliation-lifecycle-missing", 2, "exact", "")
	ledger := NewStore(appDB, rls)
	repo := newSearchFixtureStore(appDB, rls)
	ingest, err := createTestIngest(ctx, ledger, CreateIngestInput{
		TeamID: teamID, OwnerProfileID: ownerID, IdempotencyKey: "search-reconciliation-lifecycle-missing",
		RequestHash: sha256Hex("lifecycle reconciliation missing evidence"), Evidence: []EvidenceInput{{Content: "lifecycle reconciliation missing evidence"}},
	})
	require.NoError(t, err)
	require.Len(t, ingest.Evidence, 1)

	_, err = ledger.RetractEvidence(ctx, RetractEvidenceInput{
		TeamID: teamID, OwnerProfileID: ownerID,
		EvidenceIDs: []string{ingest.Evidence[0].FragmentID},
		Reason:      "lifecycle reconciliation missing regression", IdempotencyKey: "retract-lifecycle-reconciliation-missing",
		RequestHash: "sha256:retract-lifecycle-reconciliation-missing",
	})
	require.NoError(t, err)

	selected, err := repo.SelectSearchReconciliationDocuments(ctx, SearchReconciliationSelectionInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Limit: 256,
	})
	require.NoError(t, err)
	require.Empty(t, selected)

	convergence, err := repo.GetSearchConvergence(ctx, SearchConvergenceInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2,
	})
	require.NoError(t, err)
	require.Zero(t, convergence.ExpectedDocuments)
	require.Zero(t, convergence.DriftedDocuments)
}

func TestSearchReconciliationExcludesSupersededSourceRevisionWithoutDocument(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "search-reconciliation-source-revision")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "search-reconciliation-source-revision-owner")
	contractID := insertSearchTestContract(t, adminDB, rls, "reconciliation-source-revision", 2, "exact", "")
	ledger := NewStore(appDB, rls)
	repo := newSearchFixtureStore(appDB, rls)
	const sourceKey = "doc://search-reconciliation-source-revision"

	first, err := ledger.CreateIngestForTest(ctx, CreateIngestInput{
		TeamID: teamID, OwnerProfileID: ownerID,
		IdempotencyKey: "search-reconciliation-source-revision-first",
		RequestHash:    sha256Hex("source revision one"),
		Evidence: []EvidenceInput{{
			Content:                   "source revision one",
			SourceKey:                 sourceKey,
			SourceRevisionToken:       "rev-1",
			SourceRevisionContentHash: sha256Hex("source revision one"),
		}},
	})
	require.NoError(t, err)
	require.Len(t, first.Evidence, 1)

	advanced, err := ledger.AdvanceSourceRevision(ctx, AdvanceSourceRevisionInput{
		TeamID: teamID, OwnerProfileID: ownerID, SourceKey: sourceKey,
		RevisionToken: "rev-2", ExpectedPreviousRevisionToken: "rev-1",
		ContentHash: sha256Hex("source revision two"),
	})
	require.NoError(t, err)
	require.Equal(t, first.Evidence[0].SourceID, advanced.SourceID)
	require.NotEqual(t, first.Evidence[0].SourceRevisionID, advanced.SourceRevisionID)

	selected, err := repo.SelectSearchReconciliationDocuments(ctx, SearchReconciliationSelectionInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Limit: 256,
	})
	require.NoError(t, err)
	require.Empty(t, selected)

	convergence, err := repo.GetSearchConvergence(ctx, SearchConvergenceInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2,
	})
	require.NoError(t, err)
	require.Zero(t, convergence.ExpectedDocuments)
	require.Zero(t, convergence.DriftedDocuments)
}

func TestSearchReconciliationExcludesSealedSpaceEvidenceWithoutDocument(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "search-reconciliation-sealed-space")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "search-reconciliation-sealed-space-owner")
	contractID := insertSearchTestContract(t, adminDB, rls, "reconciliation-sealed-space", 2, "exact", "")
	ledger := NewStore(appDB, rls)
	repo := newSearchFixtureStore(appDB, rls)
	space, err := ensurePrivateSpaceForOwner(t, appDB, rls, ctx, uuid.MustParse(teamID), uuid.MustParse(ownerID))
	require.NoError(t, err)
	var generation int64
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT generation FROM memory_spaces WHERE id = ?::uuid`, space.ID).Row().Scan(&generation)
	}))

	ingest, err := ledger.CreateIngestForTest(ctx, CreateIngestInput{
		TeamID: teamID, OwnerProfileID: ownerID, SpaceID: space.ID.String(), SpaceGeneration: generation,
		IdempotencyKey: "search-reconciliation-sealed-space",
		RequestHash:    sha256Hex("sealed private evidence"),
		Evidence:       []EvidenceInput{{Content: "sealed private evidence"}},
	})
	require.NoError(t, err)
	require.Len(t, ingest.Evidence, 1)

	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Exec(`
			UPDATE memory_spaces
			SET generation = generation + 1, lifecycle_state = 'sealed', sealed_at = now(), updated_at = now()
			WHERE id = ?::uuid AND team_id = ?::uuid AND generation = ? AND lifecycle_state = 'active'
		`, space.ID, teamID, generation).Error
	}))

	selected, err := repo.SelectSearchReconciliationDocuments(ctx, SearchReconciliationSelectionInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Limit: 256,
	})
	require.NoError(t, err)
	require.Empty(t, selected)

	convergence, err := repo.GetSearchConvergence(ctx, SearchConvergenceInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2,
	})
	require.NoError(t, err)
	require.Zero(t, convergence.ExpectedDocuments)
	require.Zero(t, convergence.DriftedDocuments)
}

func TestSearchReconciliationExcludesConflictResolutionDeletionOnlyEvidence(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "search-reconciliation-deletion-only")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "search-reconciliation-deletion-only-owner")
	contractID := insertSearchTestContract(t, adminDB, rls, "reconciliation-deletion-only", 2, "exact", "")
	ledger := NewStore(appDB, rls)
	repo := newSearchFixtureStore(appDB, rls)
	marker := map[string]any{"conflict_resolution_deletion_only": true}
	ingest, err := createTestIngest(ctx, ledger, CreateIngestInput{
		TeamID: teamID, OwnerProfileID: ownerID, IdempotencyKey: "search-reconciliation-deletion-only",
		RequestHash: sha256Hex("overdue conflict deletion-only derivation"), Status: "completed", Metadata: marker,
		Evidence: []EvidenceInput{{Content: "overdue conflict deletion-only derivation", Metadata: marker}},
	})
	require.NoError(t, err)
	require.Len(t, ingest.Evidence, 1)

	selected, err := repo.SelectSearchReconciliationDocuments(ctx, SearchReconciliationSelectionInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Limit: 256,
	})
	require.NoError(t, err)
	require.Empty(t, selected)
	convergence, err := repo.GetSearchConvergence(ctx, SearchConvergenceInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2,
	})
	require.NoError(t, err)
	require.Zero(t, convergence.ExpectedDocuments)
	require.Zero(t, convergence.DriftedDocuments)

	// A document created before the exclusion must be retired by reconciliation,
	// not left current or repeatedly counted as missing.
	document, err := repo.UpsertSearchDocument(ctx, UpsertSearchDocumentInput{
		TeamID: teamID, OwnerProfileID: ownerID, SourceKind: "evidence",
		SourceID: ingest.Evidence[0].FragmentID, SourceVersion: 1,
		DocumentText: ingest.Evidence[0].Content, EmbeddingContractID: contractID,
	})
	require.NoError(t, err)
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Exec(`
			UPDATE search_documents
			SET search_state = 'current', embedding = '[0.6,0.8]'::vector,
			    embedding_updated_at = clock_timestamp()
			WHERE team_id = ?::uuid AND search_document_id = ?::uuid
		`, teamID, document.SearchDocumentID).Error
	}))

	selected, err = repo.SelectSearchReconciliationDocuments(ctx, SearchReconciliationSelectionInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Limit: 256,
	})
	require.NoError(t, err)
	require.Len(t, selected, 1)
	require.True(t, selected[0].Retired)
	retired := selected[0]
	apply, err := repo.CompleteSearchReconciliationDocuments(ctx, ApplySearchReconciliationInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2,
		Documents: []SearchDocumentEmbedding{{
			TeamID: retired.TeamID, SearchDocumentID: retired.SearchDocumentID,
			OwnerProfileID: retired.OwnerProfileID, SourceKind: retired.SourceKind,
			SourceID: retired.SourceID, SourceVersion: retired.SourceVersion,
			ProjectionFormat: retired.ProjectionFormat, ProjectionGenerationID: retired.ProjectionGenerationID,
			DocumentVersion: retired.DocumentVersion, EmbeddingContractID: retired.EmbeddingContractID,
			EmbeddingDimensions: retired.EmbeddingDimensions, SpaceID: retired.SpaceID,
			SpaceGeneration: retired.SpaceGeneration, DocumentText: retired.DocumentText,
			DocumentHash: retired.DocumentHash, Retired: true,
		}},
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, apply.UpdatedCount)

	var state string
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT search_state FROM search_documents WHERE team_id = ?::uuid AND search_document_id = ?::uuid`, teamID, document.SearchDocumentID).Row().Scan(&state)
	}))
	require.Equal(t, "not_required", state)
	selected, err = repo.SelectSearchReconciliationDocuments(ctx, SearchReconciliationSelectionInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2, Limit: 256,
	})
	require.NoError(t, err)
	require.Empty(t, selected)
	convergence, err = repo.GetSearchConvergence(ctx, SearchConvergenceInput{
		EmbeddingContractID: contractID, EmbeddingDimensions: 2,
	})
	require.NoError(t, err)
	require.Zero(t, convergence.ExpectedDocuments)
	require.Zero(t, convergence.DriftedDocuments)
}

// TestUpsertWithoutInlineVectorPreservesConflictStates pins the vector-less
// conflict ladder used by reconciliation and repository writers: a same-hash
// rewrite keeps a current or failed row and its vector, and changed text
// returns the row to pending without a vector.
func TestUpsertWithoutInlineVectorPreservesConflictStates(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	insertSearchTestContract(t, adminDB, rls, "search-upsert-ladder", 3, "exact", "")
	teamID := createLedgerTeam(t, adminDB, rls, "search-upsert-ladder")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "search-upsert-ladder-owner")
	ledger := NewStore(appDB, rls)
	searchRepo := newSearchFixtureStore(appDB, rls)
	for _, state := range []string{"current", "failed", "pending"} {
		t.Run(state, func(t *testing.T) {
			ingest := createSemanticIngest(t, ctx, ledger, teamID, ownerID, "ladder-"+state, "Upsert ladder evidence in state "+state+".")
			upsert := func(text string) *SearchDocumentResult {
				t.Helper()
				document, err := searchRepo.UpsertSearchDocument(ctx, UpsertSearchDocumentInput{TeamID: teamID, OwnerProfileID: ownerID,
					SourceKind: "evidence", SourceID: ingest.Evidence[0].FragmentID, SourceVersion: 1, DocumentText: text})
				require.NoError(t, err)
				return document
			}
			first := upsert(ingest.Evidence[0].Content)
			require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
				return tx.Exec(`UPDATE search_documents SET search_state = ?, embedding = CASE WHEN ? = 'pending' THEN NULL ELSE '[1,0,0]'::vector END,
					embedding_error = CASE WHEN ? = 'failed' THEN 'provider timeout' ELSE '' END
					WHERE search_document_id = ?::uuid`, state, state, state, first.SearchDocumentID).Error
			}))
			read := func() (string, bool, string) {
				t.Helper()
				var current, failure string
				var hasVector bool
				require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
					return tx.Raw(`SELECT search_state, embedding IS NOT NULL, embedding_error FROM search_documents WHERE search_document_id = ?::uuid`,
						first.SearchDocumentID).Row().Scan(&current, &hasVector, &failure)
				}))
				return current, hasVector, failure
			}
			same := upsert(ingest.Evidence[0].Content)
			require.Equal(t, state, same.SearchState, "a same-hash rewrite keeps the stored state")
			gotState, hasVector, failure := read()
			require.Equal(t, state, gotState)
			require.Equal(t, state != "pending", hasVector)
			if state == "failed" {
				require.Equal(t, "provider timeout", failure)
			}
			changed := upsert(ingest.Evidence[0].Content + " Revised.")
			require.Equal(t, "pending", changed.SearchState)
			gotState, hasVector, failure = read()
			require.Equal(t, "pending", gotState)
			require.False(t, hasVector)
			require.Empty(t, failure)
		})
	}
}
