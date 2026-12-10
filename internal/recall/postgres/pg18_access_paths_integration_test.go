//go:build integration

package postgres

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/lib/pq"
	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	recallservice "github.com/markhuangai/dense-mem/internal/recall"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	searchmaintenance "github.com/markhuangai/dense-mem/internal/search/maintenance"
	searchpostgres "github.com/markhuangai/dense-mem/internal/search/postgres"
	"github.com/markhuangai/dense-mem/internal/testfixture/pgplan"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type recallPlanScope struct {
	team, owner, space string
	generation         int64
}

func TestRecallPG18AccessPaths(t *testing.T) {
	f := newRecallOntologyFixtureWithoutSearchContract(t)
	pgplan.Environment(t, f.admin)
	const dimensions = 1024
	result, err := searchpostgres.NewStore(f.admin, f.rls).EnsureActiveSearchContract(t.Context(),
		searchmaintenance.EnsureActiveSearchContractInput{Model: "pg18-recall-fixture", Dimensions: dimensions, CandidateLimit: 100})
	require.NoError(t, err)
	contract := result.Contract
	require.Equal(t, string(domain.VectorIndexVectorHNSW), contract.IndexStrategy)

	shared := recallPlanScope{f.team, f.credentials[0].OwnerID.String(), f.space, f.generation}
	old := seedRecallPlannerDocuments(t, f, shared, t.Context(), contract, 1, 1)
	require.NoError(t, f.admin.Exec("UPDATE memory_spaces SET generation=generation+1 WHERE team_id=?::uuid AND id=?::uuid", f.team, f.space).Error)
	shared.generation++
	f.generation = shared.generation
	live := seedRecallPlannerDocuments(t, f, shared, t.Context(), contract, 256, 2)

	foreign := recallPlanScope{team: createLedgerTeam(t, f.admin, f.rls, "pg18 recall large team")}
	foreignCredential := createLedgerProfile(t, f.admin, f.rls, foreign.team, "pg18 recall large team reader")
	foreignReader, err := access.NewCredentialRepository(f.admin, f.rls, nil).
		GetByIDForTeam(t.Context(), uuid.MustParse(foreign.team), uuid.MustParse(foreignCredential))
	require.NoError(t, err)
	foreign.owner = foreignReader.OwnerID.String()
	require.NoError(t, f.admin.Raw("SELECT id::text,generation FROM memory_spaces WHERE team_id=?::uuid AND kind='team_shared'", foreign.team).
		Row().Scan(&foreign.space, &foreign.generation))
	large := seedRecallPlannerDocuments(t, f, foreign, t.Context(), contract, 2048, 3)

	reader, private := f.credentials[0], f.credentials[1]
	allowed := func(credential *domain.Credential, scope recallPlanScope) context.Context {
		return requestctx.WithActor(t.Context(), requestctx.Actor{
			TeamID: credential.TeamID, OwnerID: credential.OwnerID, IdentityID: credential.ActorIdentityID,
			MembershipID: credential.MembershipID, CredentialID: &credential.ID, AuthMethod: "api_key",
			Grants: credential.Scopes, AllowedSpaces: []domain.MemorySpaceAccess{
				{ID: uuid.MustParse(scope.space), Kind: domain.MemorySpaceTeamShared, Generation: scope.generation},
				{ID: credential.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: credential.MemorySpaceGeneration},
			},
		})
	}
	privateScope := recallPlanScope{f.team, private.OwnerID.String(), private.MemorySpaceID.String(), private.MemorySpaceGeneration}
	privateIDs := seedRecallPlannerDocuments(t, f, privateScope, allowed(private, shared), contract, 1, 4)
	for _, index := range []struct{ expression, operator string }{
		{"embedding::halfvec(1024)", "halfvec_cosine_ops"},
		{"binary_quantize(embedding)::bit(1024)", "bit_hamming_ops"},
	} {
		name := pq.QuoteIdentifier("metadata_planner_" + uuid.NewString())
		contractID, err := recallEmbeddingContractLiteral(contract.EmbeddingContractID)
		require.NoError(t, err)
		require.NoError(t, f.admin.Exec(fmt.Sprintf(`CREATE INDEX %s ON search_documents USING hnsw ((%s) %s)
		WHERE embedding_contract_id=%s::uuid AND embedding_dimensions=1024 AND search_state='current' AND embedding IS NOT NULL`, name, index.expression, index.operator, contractID)).Error)
		t.Cleanup(func() { require.NoError(t, f.admin.Exec("DROP INDEX "+name).Error) })
	}
	require.NoError(t, f.admin.Exec("VACUUM ANALYZE search_documents,evidence_fragments,evidence_occurrences,memory_spaces").Error)
	pgplan.LogRelationSize(t, f.admin, "search_documents")

	scopes := []struct {
		scope     recallPlanScope
		ctx       context.Context
		eligible  []string
		forbidden []string
	}{
		{shared, allowed(reader, shared), live, []string{old[0], large[0], privateIDs[0]}},
		{foreign, allowed(foreignReader, foreign), large, []string{old[0], live[0], privateIDs[0]}},
	}
	for _, fixture := range scopes {
		for _, role := range []struct {
			name   string
			db     *gorm.DB
			bypass bool
		}{{"app", f.app, false}, {"admin", f.admin, true}} {
			for _, mode := range pgplan.CacheModes {
				t.Run(fmt.Sprintf("%d/%s/%s", len(fixture.eligible), role.name, mode), func(t *testing.T) {
					recorder := pgplan.NewRecorder()
					db := role.db.Session(&gorm.Session{Logger: recorder})
					require.NoError(t, f.rls.WithTeamTx(fixture.ctx, db, fixture.scope.team, func(tx *gorm.DB) error {
						pgplan.Configure(t, tx, role.bypass, mode)
						input := RecallEvidenceInput{TeamID: fixture.scope.team, SpaceID: fixture.scope.space, QueryEmbedding: make([]float32, dimensions)}
						input.QueryEmbedding[0] = 1
						measureRecallPlannerScope(t, tx, recorder, input, contract, fixture.eligible, fixture.forbidden)
						return nil
					}))
				})
			}
		}
	}

	service := recallservice.NewRecallService(recallservice.RecallDependencies{Search: f.search.recall, DisableQueryEmbedding: true})
	for _, owner := range []struct {
		credential *domain.Credential
		privateID  string
	}{{reader, ""}, {private, privateIDs[0]}} {
		recalled, err := service.Recall(allowed(owner.credential, shared), recallservice.RecallRequest{Query: "rareplanner", Limit: 10})
		require.NoError(t, err)
		result := make(map[string]string, len(recalled.Results))
		for _, item := range recalled.Results {
			result[item.EvidenceID] = item.SpaceKind
		}
		expected := map[string]string{live[0]: string(domain.MemorySpaceTeamShared)}
		if owner.privateID != "" {
			expected[owner.privateID] = string(domain.MemorySpacePrivate)
		}
		require.Equal(t, expected, result)
	}
}

func seedRecallPlannerDocuments(t *testing.T, f *recallOntologyFixture, scope recallPlanScope, ctx context.Context, contract *ActiveSearchContract, count, prefix int) []string {
	t.Helper()
	items := make([]knowledge.EvidenceInput, count)
	ids := make([]string, count)
	for index := range items {
		var term string
		switch {
		case index == 0:
			term = "rareplanner commonplanner"
		case index%8 == 0:
			term = "commonplanner"
		default:
			term = "fillerplanner"
		}
		id := fmt.Sprintf("20000000-0000-400%d-8000-%012d", prefix, index+1)
		ids[index] = id
		items[index] = knowledge.EvidenceInput{FragmentID: id, Content: fmt.Sprintf("%s cohort %d document %04d", term, prefix, index),
			ForceInsert: true, SourceType: "document", Metadata: map[string]any{"planner_selection": fmt.Sprint(index)}}
	}
	for batch := range slices.Chunk(items, 64) {
		_, err := f.knowledge.CreateIngestForTest(ctx, knowledge.CreateIngestInput{
			TeamID: scope.team, OwnerProfileID: scope.owner, SpaceID: scope.space, SpaceGeneration: scope.generation, Evidence: batch,
		})
		require.NoError(t, err)
	}
	require.NoError(t, f.rls.WithTeamProfileTx(ctx, f.app, scope.team, scope.owner, func(tx *gorm.DB) error {
		inserted := tx.Exec(`INSERT INTO search_documents(team_id, search_document_id, owner_profile_id, source_kind, source_id, source_version,
		embedding_contract_id, embedding_dimensions, document_text, document_hash, space_id, space_generation, search_state, embedding)
		SELECT f.team_id, f.fragment_id, f.owner_profile_id, 'evidence', f.fragment_id, 1,
		   ?::uuid, ?, f.content, f.content_hash, f.space_id, f.space_generation, 'current',
		   ('[1,' || (1 + source.ordinal/1000.0)::text || repeat(',0', ?::int - 2) || ']')::vector
		FROM unnest(?::uuid[]) WITH ORDINALITY AS source(id, ordinal)
		JOIN evidence_fragments AS f ON f.fragment_id=source.id WHERE f.team_id=?::uuid`,
			contract.EmbeddingContractID, contract.EmbeddingDimensions, contract.EmbeddingDimensions, pq.Array(ids), scope.team)
		if inserted.Error != nil {
			return inserted.Error
		}
		require.EqualValues(t, count, inserted.RowsAffected)
		return nil
	}))
	return ids
}

func measureRecallPlannerScope(t *testing.T, tx *gorm.DB, recorder *pgplan.Recorder, input RecallEvidenceInput, contract *ActiveSearchContract, eligible, forbidden []string) {
	t.Helper()
	ctx := tx.Statement.Context
	const limit = 10
	for _, term := range []string{"rareplanner", "commonplanner"} {
		input.Query = term
		recorder.Statements = nil
		hits, err := searchRecallFullText(ctx, tx, input, contract, limit)
		require.NoError(t, err)
		expected := []string{eligible[0]}
		if term == "commonplanner" {
			for index := 8; index < len(eligible) && len(expected) < limit; index += 8 {
				expected = append(expected, eligible[index])
			}
		}
		require.Equal(t, expected, recallPlanSourceIDs(hits))
		stmt := recorder.One(t, "search_documents.search_tsv @@")
		pgplan.Log(t, "recall_"+term, pgplan.Explain(t, tx, stmt, 1)[0])
	}
	input.Query = ""
	exactContract := *contract
	exactContract.IndexStrategy = string(domain.VectorIndexExact)
	recorder.Statements = nil
	exact, err := searchRecallVector(ctx, tx, input, &exactContract, limit)
	require.NoError(t, err)
	exactIDs := recallPlanSourceIDs(exact)
	require.Equal(t, eligible[:limit], exactIDs)
	pgplan.Log(t, "recall_exact_default", pgplan.Explain(t, tx, recorder.One(t, "search_documents.embedding <=>"), 1)[0])

	recorder.Statements = nil
	ann, err := searchRecallVector(ctx, tx, input, contract, limit)
	require.NoError(t, err)
	require.NotEmpty(t, ann)
	annIDs := recallPlanSourceIDs(ann)
	require.Subset(t, eligible, annIDs)
	require.True(t, slices.IsSortedFunc(ann, func(a, b SearchHit) int {
		if a.Distance < b.Distance {
			return -1
		}
		if a.Distance > b.Distance {
			return 1
		}
		return 0
	}))
	annStmt := recorder.One(t, "WITH ann_candidates AS MATERIALIZED")
	pgplan.Log(t, "recall_ann_default", pgplan.Explain(t, tx, annStmt, 1)[0])
	pgplan.CompareOrder(t, "recall", exactIDs, annIDs)

	hydrated, err := hydrateRecallEvidence(ctx, tx, input, contract, append(slices.Clone(annIDs), forbidden...))
	require.NoError(t, err)
	require.Len(t, hydrated, len(annIDs))
	for _, id := range annIDs {
		require.Contains(t, hydrated, id)
	}
	for _, strategy := range []string{string(domain.VectorIndexVectorHNSW), string(domain.VectorIndexHalfvecHNSW), string(domain.VectorIndexBinaryHNSW)} {
		filteredContract := *contract
		filteredContract.IndexStrategy = strategy
		for _, selection := range []string{"0", fmt.Sprint(len(eligible) - 1), fmt.Sprint(len(eligible) - 8), "absent"} {
			filtered := input
			filtered.MetadataFilter = map[string]string{"planner_selection": selection}
			recorder.Statements = nil
			exact, err := searchRecallVector(ctx, tx, filtered, &exactContract, limit)
			require.NoError(t, err)
			pgplan.Log(t, "recall_metadata_exact_"+selection, pgplan.Explain(t, tx, recorder.One(t, "search_documents.embedding <=>"), 1)[0])
			recorder.Statements = nil
			ann, err := searchRecallVector(ctx, tx, filtered, &filteredContract, limit)
			require.NoError(t, err)
			var iterativeScan string
			require.NoError(t, tx.Raw("SELECT current_setting('hnsw.iterative_scan')").Scan(&iterativeScan).Error)
			require.Equal(t, "off", iterativeScan)
			filteredANNStmt := recorder.One(t, "WITH ann_candidates AS MATERIALIZED")
			require.NoError(t, tx.Exec("SET LOCAL hnsw.iterative_scan = relaxed_order").Error)
			pgplan.Log(t, "recall_metadata_ann_"+strategy+"_"+selection, pgplan.Explain(t, tx, filteredANNStmt, 1)[0])
			require.NoError(t, tx.Exec("SET LOCAL enable_sort = off").Error)
			pgplan.Log(t, "recall_metadata_ann_sort_off_"+strategy+"_"+selection, pgplan.Explain(t, tx, filteredANNStmt, 1)[0])
			require.NoError(t, tx.Exec("SET LOCAL hnsw.iterative_scan = off").Error)
			require.NoError(t, tx.Exec("SET LOCAL enable_sort = on").Error)
			require.Equal(t, recallPlanSourceIDs(exact), recallPlanSourceIDs(ann))
			if selection == "absent" {
				require.Empty(t, ann)
			} else {
				var index int
				_, err := fmt.Sscan(selection, &index)
				require.NoError(t, err)
				require.Equal(t, []string{eligible[index]}, recallPlanSourceIDs(ann))
			}
			filtered.Query = "commonplanner"
			recorder.Statements = nil
			lexical, err := searchRecallFullText(ctx, tx, filtered, contract, limit)
			require.NoError(t, err)
			if selection == fmt.Sprint(len(eligible)-1) {
				require.Empty(t, lexical)
			} else {
				require.Equal(t, recallPlanSourceIDs(exact), recallPlanSourceIDs(lexical))
			}
			pgplan.Log(t, "recall_metadata_lexical_"+selection, pgplan.Explain(t, tx, recorder.One(t, "search_documents.search_tsv @@"), 1)[0])
		}
		// Force an exhausted iterative budget while keeping a match beyond the initial neighbor pool.
		bounded := input
		bounded.MetadataFilter = map[string]string{"planner_selection": fmt.Sprint(len(eligible) - 1)}
		require.NoError(t, tx.Exec("SET LOCAL enable_sort = off").Error)
		require.NoError(t, tx.Exec("SET LOCAL hnsw.max_scan_tuples = 1").Error)
		recorder.Statements = nil
		completed, err := searchRecallVector(ctx, tx, bounded, &filteredContract, limit)
		require.NoError(t, err)
		require.Equal(t, []string{eligible[len(eligible)-1]}, recallPlanSourceIDs(completed))
		recorder.One(t, "ORDER BY search_documents.embedding <=>")
		require.NoError(t, tx.Exec("SET LOCAL hnsw.max_scan_tuples = DEFAULT").Error)
		require.NoError(t, tx.Exec("SET LOCAL enable_sort = on").Error)
	}

	require.NoError(t, tx.Exec("SET LOCAL enable_sort = off").Error)
	pgplan.Log(t, "recall_ann_sort_off", pgplan.Explain(t, tx, annStmt, 1)[0])
}

func recallPlanSourceIDs(hits []SearchHit) []string {
	ids := make([]string, 0, len(hits))
	for _, hit := range hits {
		ids = append(ids, hit.SourceID)
	}
	return ids
}
