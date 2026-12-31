//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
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
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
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
	// Bootstrap builds three indexes for this generation. Remove them before
	// the ledger reset clears the generation on a reused test database.
	require.True(t, result.CreatedGeneration)
	suffix, ok := strings.CutPrefix(contract.PhysicalIndexName, "search_")
	require.True(t, ok)
	for _, prefix := range []string{"search_", "topic_", "heading_"} {
		name := pq.QuoteIdentifier(prefix + suffix)
		t.Cleanup(func() { require.NoError(t, f.admin.Exec("DROP INDEX public."+name).Error) })
	}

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
			MembershipID: credential.MembershipID, CredentialID: &credential.ID, KeyRevision: credential.KeyRevision, ReadRevision: credential.ReadRevision, AuthMethod: "api_key",
			Grants: credential.Scopes, AllowedSpaces: []domain.MemorySpaceAccess{
				{ID: uuid.MustParse(scope.space), Kind: domain.MemorySpaceTeamShared, Generation: scope.generation},
				{ID: credential.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: credential.MemorySpaceGeneration},
			},
		})
	}
	privateScope := recallPlanScope{f.team, private.OwnerID.String(), private.MemorySpaceID.String(), private.MemorySpaceGeneration}
	privateIDs := seedRecallPlannerDocuments(t, f, privateScope, allowed(private, shared), contract, 16, 4)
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

	t.Run("metadata/2048/app/force_custom_plan", func(t *testing.T) {
		recorder := pgplan.NewRecorder()
		db := f.app.Session(&gorm.Session{Logger: recorder})
		require.NoError(t, f.rls.WithTeamTx(allowed(foreignReader, foreign), db, foreign.team, func(tx *gorm.DB) error {
			pgplan.Configure(t, tx, false, "force_custom_plan")
			input := RecallEvidenceInput{TeamID: foreign.team, SpaceID: foreign.space, QueryEmbedding: make([]float32, dimensions)}
			input.QueryEmbedding[0] = 1
			measureRecallMetadataPlannerScope(t, tx, recorder, input, contract, large)
			return nil
		}))
	})

	definition := topic.Record{ID: uuid.NewString(), Kind: topic.Topic, Definition: &topic.Definition{Key: "planner-tail", Label: "Planner tail"}}
	records := []topic.Record{definition}
	for _, id := range live[240:] {
		records = append(records, f.assignment(t, definition.ID, topic.SourceHandle{Kind: topic.EvidenceSource, ID: id, Version: 1}))
	}
	f.publication(t, records...)
	for _, sample := range []struct {
		name     string
		ctx      context.Context
		scope    recallPlanScope
		pool     []string
		known    []string
		topics   []string
		metadata map[string]string
	}{
		{"dense", allowed(foreignReader, foreign), foreign, large, nil, nil, nil},
		{"ordinary", allowed(reader, shared), shared, live, nil, nil, nil},
		{"private", allowed(private, shared), privateScope, privateIDs, nil, nil, nil},
		{"known", allowed(reader, shared), shared, live[50:], live[:50], nil, nil},
		{"topic", allowed(reader, shared), shared, live[240:], nil, []string{definition.ID}, nil},
		{"metadata", allowed(reader, shared), shared, live[255:], nil, nil, map[string]string{"planner_selection": "255"}},
	} {
		t.Run("selection/"+sample.name, func(t *testing.T) {
			recorder := pgplan.NewRecorder()
			db := f.app.Session(&gorm.Session{Logger: recorder})
			require.NoError(t, f.rls.WithTeamReadOnlyRepeatableTx(sample.ctx, db, sample.scope.team, func(tx *gorm.DB) error {
				pgplan.Configure(t, tx, false, "force_custom_plan")
				input := RecallEvidenceInput{TeamID: sample.scope.team, SpaceID: sample.scope.space, QueryEmbedding: make([]float32, dimensions), KnownEvidenceIDs: sample.known, TopicIDs: sample.topics, OrganizationEnabled: sample.topics != nil, MetadataFilter: sample.metadata}
				if sample.name == "private" {
					input.SpaceKind = string(domain.MemorySpacePrivate)
				}
				input.QueryEmbedding[0] = 1
				if input.TopicIDs != nil {
					require.NoError(t, f.search.recall.resolveTopicFilter(sample.ctx, tx, &input))
					require.ElementsMatch(t, sample.pool, input.TopicEvidenceIDs)
				}
				measureFilteredVector(t, tx, recorder, input, contract, sample.pool, sample.name)
				return nil
			}))
		})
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
	pgplan.Log(t, "recall_exact_default", pgplan.Explain(t, tx, recorder.One(t, "scored AS MATERIALIZED"), 1)[0])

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
	annStmt := recorder.One(t, "ann_candidates AS MATERIALIZED")
	pgplan.Log(t, "recall_ann_default", pgplan.Explain(t, tx, annStmt, 1)[0])
	pgplan.CompareOrder(t, "recall", exactIDs, annIDs)

	hydrated, err := hydrateRecallEvidence(ctx, tx, input, contract, append(slices.Clone(annIDs), forbidden...))
	require.NoError(t, err)
	require.Len(t, hydrated, len(annIDs))
	for _, id := range annIDs {
		require.Contains(t, hydrated, id)
	}

	require.NoError(t, tx.Exec("SET LOCAL enable_sort = off").Error)
	pgplan.Log(t, "recall_ann_sort_off", pgplan.Explain(t, tx, annStmt, 1)[0])
}

func measureRecallMetadataPlannerScope(t *testing.T, tx *gorm.DB, recorder *pgplan.Recorder, input RecallEvidenceInput, contract *ActiveSearchContract, eligible []string) {
	t.Helper()
	ctx := tx.Statement.Context
	const limit = 10
	var initialIterative, initialSort, initialBudget string
	require.NoError(t, tx.Raw("SELECT current_setting('hnsw.iterative_scan'), current_setting('enable_sort'), current_setting('hnsw.max_scan_tuples')").Row().Scan(&initialIterative, &initialSort, &initialBudget))
	var hnswIndexes []string
	require.NoError(t, tx.Raw(`SELECT index_relation.relname FROM pg_index AS entry
        JOIN pg_class AS index_relation ON index_relation.oid=entry.indexrelid
        JOIN pg_am AS method ON method.oid=index_relation.relam
        WHERE entry.indrelid='search_documents'::regclass AND method.amname='hnsw'`).Scan(&hnswIndexes).Error)
	require.NotEmpty(t, hnswIndexes)
	exactContract := *contract
	exactContract.IndexStrategy = string(domain.VectorIndexExact)
	tail := fmt.Sprint(len(eligible) - 1)
	references := map[string][]string{}
	for _, selection := range []string{tail, "absent"} {
		input.MetadataFilter = map[string]string{"planner_selection": selection}
		recorder.Statements = nil
		hits, err := searchRecallVector(ctx, tx, input, &exactContract, limit)
		require.NoError(t, err)
		references[selection] = recallPlanSourceIDs(hits)
		if selection == tail {
			statement := recorder.One(t, "scored AS MATERIALIZED")
			logRecallMetadataOccurrencePlan(t, pgplan.Explain(t, tx, statement, 1)[0])
		}
	}
	require.Equal(t, []string{eligible[len(eligible)-1]}, references[tail])
	require.Empty(t, references["absent"])
	require.NoError(t, tx.Exec("SET LOCAL enable_sort = off").Error)
	for _, strategy := range []string{string(domain.VectorIndexVectorHNSW), string(domain.VectorIndexHalfvecHNSW), string(domain.VectorIndexBinaryHNSW)} {
		filteredContract := *contract
		filteredContract.IndexStrategy = strategy
		input.MetadataFilter = map[string]string{"planner_selection": tail}
		recorder.Statements = nil
		hits, err := searchRecallVector(ctx, tx, input, &filteredContract, limit)
		require.NoError(t, err)
		require.Equal(t, references[tail], recallPlanSourceIDs(hits))
		annStatement := recorder.One(t, "ann_candidates AS MATERIALIZED")
		var restored string
		require.NoError(t, tx.Raw("SELECT current_setting('hnsw.iterative_scan')").Scan(&restored).Error)
		require.Equal(t, initialIterative, restored)
		require.NoError(t, tx.Exec("SET LOCAL hnsw.iterative_scan = relaxed_order").Error)
		plan := pgplan.Explain(t, tx, annStatement, 1)[0]
		usedHNSW := executedRecallHNSW(t, plan, hnswIndexes)
		require.True(t, usedHNSW, "forced %s plan must use a real HNSW index", strategy)
		t.Logf("pg18_metadata strategy=%s scope=%d forced_hnsw=true execution_ms=%g", strategy, len(eligible), plan.ExecutionTime)
		require.NoError(t, tx.Exec("SELECT set_config('hnsw.iterative_scan', ?, true)", initialIterative).Error)
		require.NoError(t, tx.Exec("SET LOCAL hnsw.max_scan_tuples = 1").Error)
		for _, selection := range []string{tail, "absent"} {
			input.MetadataFilter = map[string]string{"planner_selection": selection}
			recorder.Statements = nil
			completed, err := searchRecallVector(ctx, tx, input, &filteredContract, limit)
			require.NoError(t, err)
			require.Equal(t, references[selection], recallPlanSourceIDs(completed))
			require.Equal(t, 2, strings.Count(recorder.One(t, "ann_candidates AS MATERIALIZED").SQL, "CASE WHEN full_list THEN 0"))
			require.NoError(t, tx.Raw("SELECT current_setting('hnsw.iterative_scan')").Scan(&restored).Error)
			require.Equal(t, initialIterative, restored)
			t.Logf("pg18_metadata strategy=%s selection=%s scan_budget=1 exact_fallback=true", strategy, selection)
		}
		require.NoError(t, tx.Exec("SELECT set_config('hnsw.max_scan_tuples', ?, true)", initialBudget).Error)
	}
	require.NoError(t, tx.Exec("SELECT set_config('enable_sort', ?, true)", initialSort).Error)
	var restoredIterative, restoredSort, restoredBudget string
	require.NoError(t, tx.Raw("SELECT current_setting('hnsw.iterative_scan'), current_setting('enable_sort'), current_setting('hnsw.max_scan_tuples')").Row().Scan(&restoredIterative, &restoredSort, &restoredBudget))
	require.Equal(t, []string{initialIterative, initialSort, initialBudget}, []string{restoredIterative, restoredSort, restoredBudget})
}

func logRecallMetadataOccurrencePlan(t *testing.T, result pgplan.Result) {
	t.Helper()
	type node struct {
		Kind          string  `json:"Node Type"`
		Relation      string  `json:"Relation Name"`
		Index         string  `json:"Index Name"`
		IndexCond     string  `json:"Index Cond"`
		Rows          float64 `json:"Actual Rows"`
		Loops         float64 `json:"Actual Loops"`
		RemovedFilter float64 `json:"Rows Removed by Filter"`
		Plans         []node  `json:"Plans"`
	}
	var plan node
	require.NoError(t, json.Unmarshal(result.Plan, &plan))
	var nodes int
	var loops, rows, removed float64
	var visit func(node)
	visit = func(current node) {
		if current.Relation == "evidence_occurrences" {
			nodes++
			loops += current.Loops
			rows += current.Rows * current.Loops
			removed += current.RemovedFilter * current.Loops
			if nodes <= 8 {
				t.Logf("pg18_metadata_exact_occurrence node=%s index=%s rows_per_loop=%g loops=%g removed_per_loop=%g index_cond=%.256s", current.Kind, current.Index, current.Rows, current.Loops, current.RemovedFilter, current.IndexCond)
			}
		}
		for _, child := range current.Plans {
			visit(child)
		}
	}
	visit(plan)
	t.Logf("pg18_metadata_exact_tail execution_ms=%g occurrence_nodes=%d occurrence_loops=%g occurrence_rows_approx=%g occurrence_filtered_approx=%g", result.ExecutionTime, nodes, loops, rows, removed)
}

func recallPlanSourceIDs(hits []SearchHit) []string {
	ids := make([]string, 0, len(hits))
	for _, hit := range hits {
		ids = append(ids, hit.SourceID)
	}
	return ids
}

func executedRecallHNSW(t *testing.T, result pgplan.Result, indexes []string) bool {
	type node struct {
		Index string  `json:"Index Name"`
		Loops float64 `json:"Actual Loops"`
		Plans []node
	}
	var root node
	require.NoError(t, json.Unmarshal(result.Plan, &root))
	var visit func(node) bool
	visit = func(n node) bool {
		if n.Loops > 0 && slices.Contains(indexes, n.Index) {
			return true
		}
		return slices.ContainsFunc(n.Plans, visit)
	}
	return visit(root)
}

func measureFilteredVector(t *testing.T, tx *gorm.DB, recorder *pgplan.Recorder, input RecallEvidenceInput, contract *ActiveSearchContract, pool []string, label string) {
	var indexes []string
	require.NoError(t, tx.Raw(`SELECT c.relname FROM pg_index i JOIN pg_class c ON c.oid=i.indexrelid JOIN pg_am a ON a.oid=c.relam WHERE i.indrelid='search_documents'::regclass AND a.amname='hnsw'`).Scan(&indexes).Error)
	require.NotEmpty(t, indexes)
	exact := *contract
	exact.IndexStrategy = string(domain.VectorIndexExact)
	ctx := tx.Statement.Context
	for _, limit := range []int{10, 100} {
		recorder.Statements = nil
		reference, err := searchRecallVector(ctx, tx, input, &exact, limit)
		require.NoError(t, err)
		ids := recallPlanSourceIDs(reference)
		require.Equal(t, pool[:min(limit, len(pool))], ids)
		plan := pgplan.Explain(t, tx, recorder.One(t, "scored AS MATERIALIZED"), 1)[0]
		require.False(t, executedRecallHNSW(t, plan, indexes))
		recorder.Statements = nil
		hits, err := searchRecallVector(ctx, tx, input, contract, limit)
		require.NoError(t, err)
		observed := recallPlanSourceIDs(hits)
		require.Subset(t, pool, observed)
		require.LessOrEqual(t, len(observed), len(ids))
		require.Len(t, slices.Compact(slices.Sorted(slices.Values(observed))), len(observed))
		stmt := recorder.One(t, "ann_candidates AS MATERIALIZED")
		fallback := len(observed) < limit
		if fallback {
			require.Less(t, len(observed), limit)
			require.Equal(t, ids, observed)
		}
		var ef int
		var initial string
		require.NoError(t, tx.Raw("SELECT current_setting('hnsw.ef_search')::int,current_setting('hnsw.iterative_scan')").Row().Scan(&ef, &initial))
		depth := recallANNCandidateLimit(contract, limit)
		require.Equal(t, recallANNQueryEFSearch(contract, depth), ef)
		if input.MetadataFilter != nil {
			require.NoError(t, tx.Exec("SET LOCAL hnsw.iterative_scan = relaxed_order").Error)
		}
		ann := pgplan.Explain(t, tx, stmt, 1)[0]
		if input.MetadataFilter != nil {
			require.NoError(t, tx.Exec("SELECT set_config('hnsw.iterative_scan',?,true)", initial).Error)
		}
		indexed := executedRecallHNSW(t, ann, indexes)
		pgplan.Log(t, "natural_"+label, ann)
		first := 0
		for i, id := range ids {
			if !slices.Contains(observed, id) {
				first = i + 1
				break
			}
		}
		t.Logf("vector scope=%s requested=%d depth=%d ef_search=%d eligible=%d exact=%d returned=%d shortfall=%d insufficient=%t first_missing=%d reordered=%t executed_hnsw=%t metadata_fallback=%t", label, limit, depth, ef, len(pool), len(ids), len(observed), len(ids)-len(observed), len(pool) < limit, first, first == 0 && !slices.Equal(ids, observed), indexed, fallback)
		for _, k := range []int{1, 5, 10} {
			pgplan.CompareOrder(t, fmt.Sprintf("%s@%d", label, k), ids[:min(k, len(ids))], observed[:min(k, len(observed))])
		}
	}
}
