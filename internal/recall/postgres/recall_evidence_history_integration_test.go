//go:build integration

package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	knowledgepostgres "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	tracecontract "github.com/markhuangai/dense-mem/internal/trace/contract"
	trace "github.com/markhuangai/dense-mem/internal/trace/postgres"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRecallEvidenceHistoricalIncludesNonCurrentSearchDocuments(t *testing.T) {
	t.Run("ordinary-source-advancement", measureRevisionHistory)
	for _, tc := range []struct {
		name  string
		state string
		token string
	}{
		{name: "not required", state: "not_required", token: "historicalnotrequired"},
		{name: "failed", state: "failed", token: "historicalfailed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
			defer cleanup()
			ctx := context.Background()
			teamID := createLedgerTeam(t, adminDB, rls, "recall-history-"+tc.state)
			ownerID := createLedgerProfile(t, adminDB, rls, teamID, "recall-history-owner")
			insertSearchTestContract(t, adminDB, rls, "recall-history-"+tc.state, 3, "exact", "")
			ledgerRepo := knowledgepostgres.NewStore(appDB, rls)
			searchRepo := newSearchFixtureStore(appDB, rls)
			content := tc.token + " PostgreSQL evidence was current before projection state changed."
			ingest, err := ledgerRepo.CreateIngestForTest(ctx, CreateIngestInput{
				TeamID:         teamID,
				OwnerProfileID: ownerID,
				Evidence: []EvidenceInput{{
					Content: content,
				}},
			})
			require.NoError(t, err)
			require.Len(t, ingest.Evidence, 1)
			_, err = searchRepo.UpsertSearchDocument(ctx, UpsertSearchDocumentInput{
				TeamID:         teamID,
				OwnerProfileID: ownerID,
				SourceKind:     "evidence",
				SourceID:       ingest.Evidence[0].FragmentID,
				SourceVersion:  1,
				DocumentText:   content,
			})
			require.NoError(t, err)
			knownAt := time.Now().UTC()
			err = rls.WithTeamTx(ctx, appDB, teamID, func(tx *gorm.DB) error {
				return tx.Exec(`
					UPDATE search_documents
					SET search_state = ?,
					    updated_at = now()
					WHERE team_id = ?::uuid
					  AND source_kind = 'evidence'
					  AND source_id = ?::uuid
				`, tc.state, teamID, ingest.Evidence[0].FragmentID).Error
			})
			require.NoError(t, err)

			current, err := searchRepo.RecallEvidence(ctx, RecallEvidenceInput{
				TeamID: teamID,
				Query:  tc.token,
				Limit:  10,
			})
			require.NoError(t, err)
			if tc.state == "failed" {
				require.Len(t, current.Results, 1)
				require.Equal(t, ingest.Evidence[0].FragmentID, current.Results[0].EvidenceID)
			} else {
				require.Empty(t, current.Results)
			}

			historical, err := searchRepo.RecallEvidence(ctx, RecallEvidenceInput{
				TeamID:  teamID,
				Query:   tc.token,
				KnownAt: &knownAt,
				Limit:   10,
			})
			require.NoError(t, err)
			require.Len(t, historical.Results, 1)
			require.Equal(t, ingest.Evidence[0].FragmentID, historical.Results[0].EvidenceID)
		})
	}
}

func TestRecallEvidenceHistoricalExcludesEvidenceRetractedAtKnownAt(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	teamID := createLedgerTeam(t, adminDB, rls, "recall-history-lifecycle-team")
	ownerID := createLedgerProfile(t, adminDB, rls, teamID, "recall-history-lifecycle-owner")
	insertSearchTestContract(t, adminDB, rls, "recall-history-lifecycle", 3, "exact", "")
	ledgerRepo := knowledgepostgres.NewStore(appDB, rls)
	searchRepo := newSearchFixtureStore(appDB, rls)
	content := "lifecyclehistory PostgreSQL evidence was current before it was retracted."
	ingest, err := ledgerRepo.CreateIngestForTest(ctx, CreateIngestInput{
		TeamID:         teamID,
		OwnerProfileID: ownerID,
		Evidence: []EvidenceInput{{
			Content: content,
		}},
	})
	require.NoError(t, err)
	require.Len(t, ingest.Evidence, 1)
	_, err = searchRepo.UpsertSearchDocument(ctx, UpsertSearchDocumentInput{
		TeamID:         teamID,
		OwnerProfileID: ownerID,
		SourceKind:     "evidence",
		SourceID:       ingest.Evidence[0].FragmentID,
		SourceVersion:  1,
		DocumentText:   content,
	})
	require.NoError(t, err)
	beforeRetraction := time.Now().UTC()
	_, err = ledgerRepo.RetractEvidence(ctx, RetractEvidenceInput{
		TeamID:         teamID,
		OwnerProfileID: ownerID,
		EvidenceIDs:    []string{ingest.Evidence[0].FragmentID},
		Reason:         "source was entered in error",
		IdempotencyKey: "recall-history-lifecycle-retract",
		RequestHash:    "sha256:recall-history-lifecycle-retract",
	})
	require.NoError(t, err)

	current, err := searchRepo.RecallEvidence(ctx, RecallEvidenceInput{
		TeamID: teamID,
		Query:  "lifecyclehistory",
		Limit:  10,
	})
	require.NoError(t, err)
	require.Empty(t, current.Results)

	before, err := searchRepo.RecallEvidence(ctx, RecallEvidenceInput{
		TeamID:  teamID,
		Query:   "lifecyclehistory",
		KnownAt: &beforeRetraction,
		Limit:   10,
	})
	require.NoError(t, err)
	require.Len(t, before.Results, 1)
	require.Equal(t, ingest.Evidence[0].FragmentID, before.Results[0].EvidenceID)

	afterRetraction := time.Now().UTC().Add(time.Second)
	after, err := searchRepo.RecallEvidence(ctx, RecallEvidenceInput{
		TeamID:  teamID,
		Query:   "lifecyclehistory",
		KnownAt: &afterRetraction,
		Limit:   10,
	})
	require.NoError(t, err)
	require.Empty(t, after.Results)
}

func serverBoundary(t *testing.T, db *gorm.DB) time.Time {
	t.Helper()
	var at time.Time
	require.NoError(t, db.Raw("SELECT clock_timestamp()").Row().Scan(&at))
	return at
}

func historyReader(t *testing.T, f *recallEquivalenceFixture) (context.Context, string, string) {
	team := createLedgerTeam(t, f.admin, f.rls, "history-outsider")
	profile := createLedgerProfile(t, f.admin, f.rls, team, "history-foreign-reader")
	credential, err := access.NewCredentialRepository(f.admin, f.rls, nil).GetByIDForTeam(t.Context(), uuid.MustParse(team), uuid.MustParse(profile))
	require.NoError(t, err)
	return inventoryCredentialContext(t.Context(), credential, []string{"read"}), team, credential.TeamSharedSpaceID.String()
}

func measureRevisionHistory(t *testing.T) {
	f := newRecallEquivalenceFixture(t)
	owner, reader := f.actor(0, "member"), f.actor(1, "member")
	outsider, foreign, foreignSpace := historyReader(t, f)
	contract, err := f.search.GetActiveSearchContract(reader)
	require.NoError(t, err)
	key := uuid.NewString()
	filter := map[string]string{"literal.key": " A/B "}
	publish := func(token, previous string) (string, string, time.Time) {
		content := "revisionchronicle edition " + token
		result, err := f.knowledge.CreateIngestForTest(owner, CreateIngestInput{TeamID: f.team, OwnerProfileID: f.owners[0], IdempotencyKey: uuid.NewString(), RequestHash: sha256Hex(content), Evidence: []EvidenceInput{{SourceKey: key, SourceType: "document", SourceRevisionToken: token, ExpectedPreviousRevisionToken: previous, SourceRevisionContentHash: sha256Hex(content), Content: content, ForceInsert: true, Metadata: map[string]any{"literal.key": " A/B "}}}})
		require.NoError(t, err)
		id := result.Evidence[0].FragmentID
		doc, err := f.search.UpsertSearchDocument(owner, UpsertSearchDocumentInput{TeamID: f.team, OwnerProfileID: f.owners[0], SourceKind: "evidence", SourceID: id, SourceVersion: 1, DocumentText: content})
		require.NoError(t, err)
		if doc.SearchState == "pending" {
			completeSearchDocumentsForTest(t, f.search, f.team, map[string][]float32{doc.SearchDocumentID: {1, 0, 0}})
		}
		var at time.Time
		require.NoError(t, f.admin.Raw(`SELECT greatest(r.created_at,e.created_at) FROM evidence_fragments e JOIN evidence_source_revisions r ON r.team_id=e.team_id AND r.source_revision_id=e.source_revision_id WHERE e.team_id=?::uuid AND e.fragment_id=?::uuid`, f.team, id).Row().Scan(&at))
		return id, result.IngestID, at
	}
	private := f.credentials[2]
	privateCtx := inventoryCredentialContext(t.Context(), private, []string{"read", "write"})
	hidden, err := f.knowledge.CreateIngestForTest(privateCtx, CreateIngestInput{TeamID: f.team, OwnerProfileID: f.owners[2], SpaceID: private.MemorySpaceID.String(), SpaceGeneration: private.MemorySpaceGeneration, Evidence: []EvidenceInput{{Content: "revisionchronicle hidden", Metadata: map[string]any{"literal.key": " A/B "}}}})
	require.NoError(t, err)
	hiddenID := hidden.Evidence[0].FragmentID
	_, err = f.search.UpsertSearchDocument(privateCtx, UpsertSearchDocumentInput{TeamID: f.team, OwnerProfileID: f.owners[2], SpaceID: private.MemorySpaceID.String(), SpaceGeneration: private.MemorySpaceGeneration, SourceKind: "evidence", SourceID: hiddenID, SourceVersion: 1, DocumentText: "revisionchronicle hidden"})
	require.NoError(t, err)
	before := serverBoundary(t, f.admin)
	a, _, atA := publish("A", "")
	between := serverBoundary(t, f.admin)
	require.True(t, before.Before(atA))
	input := RecallEvidenceInput{TeamID: f.team, SpaceID: f.space, Query: "revisionchronicle", QueryEmbedding: []float32{1, 0, 0}, Limit: 10}
	positive, err := f.search.RecallEvidence(reader, input)
	require.NoError(t, err)
	require.Len(t, positive.Results, 1)
	require.Equal(t, a, positive.Results[0].EvidenceID)
	// Check both sides of creation while A is still the active revision.
	var created time.Time
	require.NoError(t, f.admin.Raw("SELECT created_at FROM evidence_fragments WHERE team_id=? AND fragment_id=?", f.team, a).Row().Scan(&created))
	earlier := created.Add(-time.Microsecond)
	for _, actor := range []context.Context{owner, reader} {
		at := input
		at.KnownAt = &created
		eligible, err := f.search.RecallEvidence(actor, at)
		require.NoError(t, err)
		require.Len(t, eligible.Results, 1)
		require.Equal(t, a, eligible.Results[0].EvidenceID)
		at.KnownAt = &earlier
		absent, err := f.search.RecallEvidence(actor, at)
		require.NoError(t, err)
		require.Empty(t, absent.Results)
	}
	b, ingest, atB := publish("B", "A")
	after := serverBoundary(t, f.admin)
	require.NotEqual(t, a, b)
	require.True(t, between.Before(atB))
	tracer := trace.New(f.app, f.rls)
	for _, id := range []string{a, b} {
		detail, err := tracer.TraceEvidence(reader, tracecontract.Input{TeamID: f.team, EvidenceID: id})
		require.NoError(t, err)
		require.Equal(t, id, detail.Evidence.FragmentID)
		require.Equal(t, key, detail.Evidence.SourceKey)
		require.Equal(t, id == b, detail.Evidence.CurrentRevisionID == detail.Evidence.SourceRevisionID)
		require.Equal(t, f.generation, detail.Evidence.SpaceGeneration)
		var state string
		var vector bool
		require.NoError(t, f.admin.Raw("SELECT search_state,embedding IS NOT NULL AND vector_norm(embedding)>0 FROM search_documents WHERE team_id=?::uuid AND source_id=?::uuid AND space_generation=?", f.team, id, f.generation).Row().Scan(&state, &vector))
		t.Logf("revision=%s projection=%s nonzero=%t trace=true", detail.Evidence.RevisionToken, state, vector)
		_, err = tracer.TraceEvidence(outsider, tracecontract.Input{TeamID: foreign, EvidenceID: id})
		require.ErrorIs(t, err, tracecontract.ErrEvidenceNotFound)
	}
	_, err = tracer.TraceEvidence(reader, tracecontract.Input{TeamID: f.team, EvidenceID: hiddenID})
	require.ErrorIs(t, err, tracecontract.ErrEvidenceNotFound)
	observe := func(t *testing.T, at *time.Time, allowed, required string) {
		for _, metadata := range []map[string]string{nil, filter} {
			in := input
			in.KnownAt = at
			in.MetadataFilter = metadata
			batch, err := f.search.recall.ReadEvidenceCandidates(reader, in, contract, 10)
			require.NoError(t, err)
			hydrated, err := f.search.recall.HydrateEvidence(reader, in, contract, []string{a, b, hiddenID})
			require.NoError(t, err)
			result, err := f.search.RecallEvidence(reader, in)
			require.NoError(t, err)
			require.Empty(t, result.EvidenceConflicts)
			var selected []string
			for _, hit := range result.Results {
				selected = append(selected, hit.EvidenceID)
			}
			var direct []string
			for id := range hydrated {
				direct = append(direct, id)
			}
			for _, ids := range [][]string{recallPlanSourceIDs(batch.TextHits), recallPlanSourceIDs(batch.VectorHits), direct, selected} {
				for _, id := range ids {
					require.NotEmpty(t, allowed)
					require.Equal(t, allowed, id)
				}
				if required != "" {
					require.Equal(t, []string{required}, ids)
				}
			}
			t.Logf("metadata=%t text=%d vector=%d hydration=%d selected=%d conflicts=%d state=%s", metadata != nil, len(batch.TextHits), len(batch.VectorHits), len(hydrated), len(selected), len(result.EvidenceConflicts), batch.SearchState)
		}
	}
	for _, tc := range []struct {
		name              string
		at                *time.Time
		allowed, required string
	}{
		{"before-A", &before, "", ""}, {"at-A", &atA, a, ""}, {"between", &between, a, ""}, {"at-B", &atB, b, ""}, {"after-B", &after, b, b}, {"current", nil, b, b},
	} {
		t.Run(tc.name, func(t *testing.T) { observe(t, tc.at, tc.allowed, tc.required) })
	}
	foreignInput := input
	foreignInput.KnownAt = &after
	foreignInput.TeamID = foreign
	foreignInput.SpaceID = foreignSpace
	absent, err := f.search.RecallEvidence(outsider, foreignInput)
	require.NoError(t, err)
	require.Empty(t, absent.Results)
	require.Empty(t, absent.EvidenceConflicts)
	_, err = f.knowledge.AppendSecurityEvent(owner, knowledgepostgres.SecurityEventInput{TeamID: f.team, OwnerProfileID: f.owners[0], FragmentID: b, IngestID: ingest, SecurityEventDraft: knowledgepostgres.SecurityEventDraft{EventKind: "deterministic_scan", Decision: "quarantine", Reason: "revision fixture"}})
	require.NoError(t, err)
	t.Run("current-quarantine", func(t *testing.T) { observe(t, nil, "", ""); observe(t, &after, "", "") })
}
