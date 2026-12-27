//go:build integration

package postgres

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	accesspostgres "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledgepostgres "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	"github.com/markhuangai/dense-mem/internal/observability"
	privacypostgres "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

func TestRecallFailedDocumentsRemainLexicalAndTeamScopedWhileVectorsAreExcluded(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "recall-failed-team")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "recall-failed-owner")
	insertSearchTestContract(t, adminDB, rls, "recall-failed", 3, "exact", "")
	ledgerRepo := knowledgepostgres.NewStore(appDB, rls)
	searchRepo := newSearchFixtureStore(appDB, rls)

	ingest := createSemanticIngest(t, ctx, ledgerRepo, teamID, ownerID,
		"recall failed lexical", "Riley verifies failurelexicalevidence for Dense Mem.")
	evidenceDocument, err := searchRepo.UpsertSearchDocument(ctx, UpsertSearchDocumentInput{
		TeamID:         teamID,
		OwnerProfileID: ownerID,
		SourceKind:     "evidence",
		SourceID:       ingest.Evidence[0].FragmentID,
		SourceVersion:  1,
		DocumentText:   ingest.Evidence[0].Content,
	})
	require.NoError(t, err)
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Exec(`
			UPDATE search_documents
			SET search_state = 'failed', embedding = '[1,0,0]'::vector,
			    embedding_error = 'embedding provider timed out'
			WHERE team_id = ?::uuid
			  AND search_document_id = ?::uuid
		`, teamID, evidenceDocument.SearchDocumentID).Error
	}))

	evidenceRecall, err := searchRepo.RecallEvidence(ctx, RecallEvidenceInput{
		TeamID: teamID, Query: "failurelexicalevidence", Limit: 5,
	})
	require.NoError(t, err)
	require.Equal(t, string(domain.SearchProjectionFailed), evidenceRecall.SearchState)
	require.Len(t, evidenceRecall.Results, 1)
	require.Equal(t, ingest.Evidence[0].FragmentID, evidenceRecall.Results[0].EvidenceID)
	require.Equal(t, string(domain.SearchProjectionFailed), evidenceRecall.Results[0].SearchState)

	evidenceVectorRecall, err := searchRepo.RecallEvidence(ctx, RecallEvidenceInput{
		TeamID: teamID, Query: "vectoronlynomatchtoken", QueryEmbedding: []float32{1, 0, 0}, Limit: 5,
	})
	require.NoError(t, err)
	require.Empty(t, evidenceVectorRecall.Results)
	require.Equal(t, string(domain.SearchProjectionFailed), evidenceVectorRecall.SearchState,
		"failed eligible documents must remain visible in recall state even without a matching hit")
	otherTeamID := createLedgerTeam(t, adminDB, rls, "recall-failed-other-team")
	createLedgerProfile(t, adminDB, rls, otherTeamID, "recall-failed-other-owner")
	otherEvidenceRecall, err := searchRepo.RecallEvidence(ctx, RecallEvidenceInput{
		TeamID: otherTeamID, Query: "failurelexicalevidence", Limit: 5,
	})
	require.NoError(t, err)
	require.Empty(t, otherEvidenceRecall.Results)
}

func TestRecallExcludesConflictResolutionDeletionOnlyEvidence(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "recall-deletion-only")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "recall-deletion-only-owner")
	contractID := insertSearchTestContract(t, adminDB, rls, "recall-deletion-only", 2, "exact", "")
	ledgerRepo := knowledgepostgres.NewStore(appDB, rls)
	searchRepo := newSearchFixtureStore(appDB, rls)
	marker := map[string]any{"conflict_resolution_deletion_only": true}
	content := "overdue conflict deletion-only derivation recall sentinel"
	ingest, err := createTestIngest(ctx, ledgerRepo, CreateIngestInput{
		TeamID: teamID, OwnerProfileID: ownerID, IdempotencyKey: "recall-deletion-only",
		RequestHash: sha256Hex(content), Status: "completed", Metadata: marker,
		Evidence: []EvidenceInput{{Content: content, Metadata: marker}},
	})
	require.NoError(t, err)
	require.Len(t, ingest.Evidence, 1)
	document, err := searchRepo.UpsertSearchDocument(ctx, UpsertSearchDocumentInput{
		TeamID: teamID, OwnerProfileID: ownerID, SourceKind: "evidence",
		SourceID: ingest.Evidence[0].FragmentID, SourceVersion: 1,
		DocumentText: content, EmbeddingContractID: contractID,
	})
	require.NoError(t, err)
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		return tx.Exec(`
			UPDATE search_documents
			SET search_state = 'current', embedding = '[1,0]'::vector,
			    embedding_updated_at = clock_timestamp()
			WHERE team_id = ?::uuid AND search_document_id = ?::uuid
		`, teamID, document.SearchDocumentID).Error
	}))

	recall, err := searchRepo.RecallEvidence(ctx, RecallEvidenceInput{
		TeamID: teamID, Query: "deletion-only derivation recall sentinel",
		QueryEmbedding: []float32{1, 0}, Limit: 5,
	})
	require.NoError(t, err)
	require.Empty(t, recall.Results)
	require.Equal(t, string(domain.SearchProjectionCurrent), recall.SearchState)
}

// legacyRecallEvidenceSearchState is the pre-#874 aggregate, kept as the
// oracle for the EXISTS rewrite.
func legacyRecallEvidenceSearchState(ctx context.Context, tx *gorm.DB, input RecallEvidenceInput, contract *ActiveSearchContract) (string, error) {
	filter, args := recallEvidenceEligibility(input, "fragment", true)
	parameters := []any{input.TeamID, contract.EmbeddingContractID, recallEventAt(input.ValidAt, input.KnownAt)}
	parameters = append(parameters, args...)
	var state string
	err := tx.WithContext(ctx).Raw(`SELECT CASE WHEN bool_or(document.search_state='failed') THEN 'failed'
        WHEN bool_or(document.search_state='pending') THEN 'pending' ELSE 'current' END
        FROM search_documents AS document JOIN evidence_fragments AS fragment
          ON fragment.team_id=document.team_id AND fragment.fragment_id=document.source_id
        WHERE document.team_id=?::uuid AND document.source_kind='evidence' AND document.embedding_contract_id=?::uuid
          AND (document.search_state IN ('pending','current','failed') OR (?::timestamptz IS NOT NULL AND document.search_state='not_required'))
        `+filter, parameters...).Row().Scan(&state)
	return state, err
}

type searchStateRecordingSink struct {
	mu      sync.Mutex
	records []observability.LogRecord
}

func (s *searchStateRecordingSink) WriteLog(_ context.Context, record observability.LogRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, record)
	return nil
}

func TestRecallEvidenceSearchStateMatchesLegacyAggregate(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "recall-search-state-oracle")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "recall-search-state-oracle-owner")
	contractID := insertSearchTestContract(t, adminDB, rls, "recall-search-state-oracle", 3, "exact", "")
	contract := &ActiveSearchContract{EmbeddingContractID: contractID}
	ledgerRepo := knowledgepostgres.NewStore(appDB, rls)
	searchRepo := newSearchFixtureStore(appDB, rls)

	addDocument := func(key, content string, metadata map[string]any, state string) {
		t.Helper()
		ingest, err := createTestIngest(ctx, ledgerRepo, CreateIngestInput{
			TeamID: teamID, OwnerProfileID: ownerID, IdempotencyKey: key, RequestHash: sha256Hex(content),
			Status: "completed", Metadata: metadata, Evidence: []EvidenceInput{{Content: content, Metadata: metadata}},
		})
		require.NoError(t, err)
		document, err := searchRepo.UpsertSearchDocument(ctx, UpsertSearchDocumentInput{
			TeamID: teamID, OwnerProfileID: ownerID, SourceKind: "evidence", SourceID: ingest.Evidence[0].FragmentID,
			SourceVersion: 1, DocumentText: content, EmbeddingContractID: contractID,
		})
		require.NoError(t, err)
		require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
			return tx.Exec(`UPDATE search_documents SET search_state = ?,
				embedding = CASE WHEN ? = 'current' THEN '[1,0,0]'::vector END
				WHERE team_id = ?::uuid AND search_document_id = ?::uuid`, state, state, teamID, document.SearchDocumentID).Error
		}))
	}
	past := time.Now().Add(-time.Hour).UTC()
	inputs := []RecallEvidenceInput{
		{TeamID: teamID},
		{TeamID: teamID, KnownAt: &past},
		{TeamID: teamID, ValidAt: &past},
	}
	assertState := func(step, want string) {
		t.Helper()
		for _, input := range inputs {
			require.NoError(t, rls.WithTeamTx(ctx, appDB, teamID, func(tx *gorm.DB) error {
				legacy, err := legacyRecallEvidenceSearchState(ctx, tx, input, contract)
				require.NoError(t, err)
				current, err := recallEvidenceSearchState(ctx, tx, input, contract)
				require.NoError(t, err)
				require.Equal(t, legacy, current, "%s known=%v valid=%v", step, input.KnownAt != nil, input.ValidAt != nil)
				if input.KnownAt == nil && input.ValidAt == nil {
					require.Equal(t, want, current, step)
				}
				return nil
			}))
		}
	}
	assertState("no documents", "current")
	addDocument("state-current", "search state oracle current evidence", nil, "current")
	assertState("current document", "current")
	addDocument("state-not-required", "search state oracle not required evidence", nil, "not_required")
	assertState("not required document", "current")
	addDocument("state-pending", "search state oracle pending evidence", nil, "pending")
	assertState("pending document", "pending")
	deletionOnly := map[string]any{"conflict_resolution_deletion_only": true}
	addDocument("state-ineligible-failed", "search state oracle ineligible failed evidence", deletionOnly, "failed")
	assertState("ineligible failed document", "pending")
	addDocument("state-failed", "search state oracle failed evidence", nil, "failed")
	assertState("failed document", "failed")

	t.Run("plan uses the contract state index as a NOBYPASSRLS role", func(t *testing.T) {
		// Keep most documents settled, but give another contract in this team
		// pending and failed rows. With one contract the two state indexes can
		// tie on cost and the plan depends on index creation order.
		otherContractID := insertSearchTestContract(t, adminDB, rls, "recall-other-contract", 3, "exact", "")
		require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
			if err := tx.Exec(`INSERT INTO search_documents (team_id, owner_profile_id, source_kind, source_id, source_version,
					embedding_contract_id, embedding_dimensions, document_text, document_hash, space_id, search_state)
				SELECT ?::uuid, ?::uuid, 'evidence', gen_random_uuid(), 1, ?::uuid, 3, 'filler ' || g, 'filler-' || g,
					dense_mem_team_shared_space(?::uuid),
					CASE WHEN g <= 4000 THEN 'not_required' WHEN g <= 4200 THEN 'pending' ELSE 'failed' END
				FROM generate_series(1, 4400) AS g`, teamID, ownerID, otherContractID, teamID).Error; err != nil {
				return err
			}
			return tx.Exec(`ANALYZE search_documents`).Error
		}))
		require.NoError(t, rls.WithTeamTx(ctx, appDB, teamID, func(tx *gorm.DB) error {
			var bypass bool
			if err := tx.Raw(`SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user`).Row().Scan(&bypass); err != nil {
				return err
			}
			require.False(t, bypass, "the plan must be taken under row-level security")
			if err := tx.Exec(`SET LOCAL enable_seqscan = off`).Error; err != nil {
				return err
			}
			query, parameters := recallEvidenceSearchStateQuery(RecallEvidenceInput{TeamID: teamID}, contract)
			var lines []string
			if err := tx.Raw(`EXPLAIN (COSTS OFF) `+query, parameters...).Scan(&lines).Error; err != nil {
				return err
			}
			plan := strings.Join(lines, "\n")
			t.Logf("search-state plan as NOBYPASSRLS:\n%s", plan)
			require.Contains(t, plan, "search_documents_contract_state_idx")
			return nil
		}))
	})

	t.Run("query failure reaches the persisted error log", func(t *testing.T) {
		dsn := appDB.Dialector.(*gormpostgres.Dialector).Config.DSN
		var console bytes.Buffer
		root := observability.NewConsoleWithProtector(slog.LevelInfo, observability.NewCredentialProtector(), &console)
		sink := &searchStateRecordingSink{}
		require.NoError(t, root.AttachSink(sink))
		loggedDB, err := storagepostgres.OpenWithLogger(ctx, ledgerTestPostgresConfig(dsn), root)
		require.NoError(t, err)
		defer func() {
			if sqlDB, err := loggedDB.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}()
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		queryErr := rls.WithTeamTx(ctx, loggedDB, teamID, func(tx *gorm.DB) error {
			_, err := recallEvidenceSearchState(cancelled, tx, RecallEvidenceInput{TeamID: teamID}, contract)
			return err
		})
		require.ErrorIs(t, queryErr, context.Canceled)
		sink.mu.Lock()
		defer sink.mu.Unlock()
		var failures []observability.LogRecord
		for _, record := range sink.records {
			if record.Severity == "ERROR" && record.Message == "postgres query" {
				failures = append(failures, record)
			}
		}
		require.Len(t, failures, 1, "the cancelled search-state query must be traced exactly once")
		require.Contains(t, fmt.Sprint(failures[0].Attrs["sql"]), "CASE WHEN EXISTS")
		require.Equal(t, "database operation canceled", failures[0].Error)
	})
}

// TestRecallSearchStateIgnoresForeignPrivateFailures proves the status check
// stays scoped to the requested space: another credential's failed private
// document in the same team, and another team's failure, never leak into it.
func TestRecallSearchStateIgnoresForeignPrivateFailures(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	contractID := insertSearchTestContract(t, adminDB, rls, "recall-search-state-private", 3, "exact", "")
	contract := &ActiveSearchContract{EmbeddingContractID: contractID}
	credentialRepo := accesspostgres.NewCredentialRepository(adminDB, rls, nil)
	ledgerRepo := knowledgepostgres.NewStore(appDB, rls)
	searchRepo := newSearchFixtureStore(appDB, rls)
	type caller struct {
		team       uuid.UUID
		credential *domain.Credential
		shared     uuid.UUID
		ctx        context.Context
	}
	newCaller := func(team uuid.UUID, name string) caller {
		t.Helper()
		keyPrefix := "dm_" + uuid.NewString()[:20]
		credential := &domain.Credential{ID: uuid.New(), TeamID: team, Name: name, KeyHash: "hash-" + name,
			KeyPrefix: keyPrefix, KeySuffix: "suffix", Scopes: []string{"read", "write"}}
		require.NoError(t, credentialRepo.CreateCredential(ctx, credential))
		shared, err := privacypostgres.NewMemorySpaceRepository(appDB, rls).GetTeamShared(ctx, team)
		require.NoError(t, err)
		return caller{team: team, credential: credential, shared: shared.ID, ctx: requestctx.WithActor(ctx, requestctx.Actor{
			TeamID: team, IdentityID: credential.ActorIdentityID, MembershipID: credential.MembershipID, OwnerID: credential.OwnerID,
			CredentialID: &credential.ID, AuthMethod: "api_key",
			AllowedSpaces: []domain.MemorySpaceAccess{{ID: shared.ID, Kind: domain.MemorySpaceTeamShared}, {ID: credential.MemorySpaceID, Kind: domain.MemorySpacePrivate}},
		})}
	}
	teamA := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "recall-search-state-team-a"))
	teamB := uuid.MustParse(createLedgerTeam(t, adminDB, rls, "recall-search-state-team-b"))
	a1, a2, b1 := newCaller(teamA, "search-state-a1"), newCaller(teamA, "search-state-a2"), newCaller(teamB, "search-state-b1")

	addDocument := func(owner caller, space uuid.UUID, state string) {
		t.Helper()
		content := "search state private isolation " + strings.ReplaceAll(uuid.NewString(), "-", "")
		ingest, err := ledgerRepo.CreateIngestForTest(owner.ctx, CreateIngestInput{
			TeamID: owner.team.String(), OwnerProfileID: owner.credential.OwnerID.String(), IdempotencyKey: "search-state-" + uuid.NewString(),
			RequestHash: sha256Hex(content), Evidence: []EvidenceInput{{Content: "search state setup", SourceType: "document"}},
		})
		require.NoError(t, err)
		fragmentID := uuid.New()
		require.NoError(t, rls.WithTeamProfileTx(owner.ctx, appDB, owner.team.String(), owner.credential.OwnerID.String(), func(tx *gorm.DB) error {
			return tx.Exec(`INSERT INTO evidence_fragments (team_id, fragment_id, ingest_id, owner_profile_id, evidence_index,
				content, content_hash, source_type, authority, source_ref, labels, metadata, space_id)
				VALUES (?, ?, ?, ?, 1, ?, ?, 'document', 'primary', '', ARRAY[]::text[], '{}'::jsonb, ?)`,
				owner.team, fragmentID, ingest.IngestID, owner.credential.OwnerID, content, sha256Hex(content), space).Error
		}))
		document, err := searchRepo.UpsertSearchDocument(owner.ctx, UpsertSearchDocumentInput{
			TeamID: owner.team.String(), OwnerProfileID: owner.credential.OwnerID.String(), SourceKind: "evidence",
			SourceID: fragmentID.String(), SourceVersion: 1, SpaceID: space.String(), DocumentText: content, EmbeddingContractID: contractID,
		})
		require.NoError(t, err)
		require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
			return tx.Exec(`UPDATE search_documents SET search_state = ?, embedding = CASE WHEN ? = 'current' THEN '[1,0,0]'::vector END
				WHERE search_document_id = ?::uuid`, state, state, document.SearchDocumentID).Error
		}))
	}
	addDocument(a1, a1.credential.MemorySpaceID, "current")
	addDocument(a1, a1.shared, "current")
	addDocument(a2, a2.credential.MemorySpaceID, "failed")
	addDocument(b1, b1.shared, "pending")

	for _, check := range []struct {
		name   string
		caller caller
		input  RecallEvidenceInput
		want   string
	}{
		{"A1 private", a1, RecallEvidenceInput{TeamID: teamA.String(), SpaceID: a1.credential.MemorySpaceID.String(), SpaceKind: string(domain.MemorySpacePrivate)}, "current"},
		{"A1 team shared", a1, RecallEvidenceInput{TeamID: teamA.String()}, "current"},
		{"A2 private", a2, RecallEvidenceInput{TeamID: teamA.String(), SpaceID: a2.credential.MemorySpaceID.String(), SpaceKind: string(domain.MemorySpacePrivate)}, "failed"},
		{"B1 team shared", b1, RecallEvidenceInput{TeamID: teamB.String()}, "pending"},
	} {
		require.NoError(t, rls.WithTeamTx(check.caller.ctx, appDB, check.caller.team.String(), func(tx *gorm.DB) error {
			legacy, err := legacyRecallEvidenceSearchState(check.caller.ctx, tx, check.input, contract)
			require.NoError(t, err)
			current, err := recallEvidenceSearchState(check.caller.ctx, tx, check.input, contract)
			require.NoError(t, err)
			require.Equal(t, legacy, current, check.name)
			require.Equal(t, check.want, current, check.name)
			return nil
		}), check.name)
	}
}
