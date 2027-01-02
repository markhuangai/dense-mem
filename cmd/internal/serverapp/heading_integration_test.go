//go:build integration

package serverapp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/recall"
	pgdriver "gorm.io/driver/postgres"

	"github.com/google/uuid"
	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/domain"
	embeddingcontract "github.com/markhuangai/dense-mem/internal/embedding/contract"
	"github.com/markhuangai/dense-mem/internal/evalharness"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	knowledgepg "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	privacy "github.com/markhuangai/dense-mem/internal/privacy/postgres"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	recallpg "github.com/markhuangai/dense-mem/internal/recall/postgres"
	remember "github.com/markhuangai/dense-mem/internal/remember/service"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/markhuangai/dense-mem/internal/search"
	searchpg "github.com/markhuangai/dense-mem/internal/search/postgres"
	"github.com/markhuangai/dense-mem/internal/service/semanticwrite"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	"github.com/markhuangai/dense-mem/internal/testfixture/pgplan"
	trace "github.com/markhuangai/dense-mem/internal/trace/contract"
	tracepg "github.com/markhuangai/dense-mem/internal/trace/postgres"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type headingProvider struct {
	rememberProcessorIntegrationAssessor
	calls          int
	beforeDecision func(int)
	invalidHeading bool
}

func (p *headingProvider) Complete(ctx context.Context, r modelprovider.StructuredRequest) (modelprovider.StructuredResult, error) {
	switch r.SchemaName {
	case "remember_heading_v2":
		if err := modelprovider.NotifyAdmission(ctx); err != nil {
			return modelprovider.StructuredResult{}, err
		}
		p.calls++
		if p.beforeDecision != nil {
			p.beforeDecision(p.calls)
		}
		if p.invalidHeading {
			return modelprovider.StructuredResult{Content: `{"item_id":"wrong","heading":{"kind":"title","text":""}}`}, nil
		}
		var input struct {
			Passages []string `json:"passages"`
		}
		if err := json.Unmarshal([]byte(r.Messages[1].Content), &input); err != nil {
			return modelprovider.StructuredResult{}, err
		}
		kind, text := "title", ""
		if strings.Contains(input.Passages[0], "Orion moved") {
			kind, text = "generated", "Orion"
		}
		if strings.Contains(input.Passages[0], "Mixed") {
			kind = "skip"
		}
		return modelprovider.StructuredResult{Content: fmt.Sprintf(`{"heading":{"kind":%q,"text":%q}}`, kind, text)}, nil
	case assessor.PartitionSchemaName:
		reuse := strings.Contains(r.Messages[1].Content, "Reused ordinary input")
		result, err := partitionFixtureCompleteWithCuts(r, func(i assessor.PartitionItem) []string {
			var refs []string
			for _, match := range regexp.MustCompile(`\n⟦([^⟧]+)⟧`).FindAllStringSubmatch(i.BoundaryText, -1) {
				refs = append(refs, match[1])
			}
			if reuse {
				if strings.Contains(i.BoundaryText, "Reused ordinary input") {
					return refs[len(refs)-1:]
				}
				return []string{}
			}
			return refs
		})
		if reuse {
			result.Content = strings.Replace(result.Content, `"kind":"skip"`, `"kind":"title"`, 1)
			return result, err
		}
		if !strings.Contains(r.Messages[1].Content, "Mixed subjects") {
			result.Content = strings.ReplaceAll(result.Content, `"kind":"skip"`, `"kind":"title"`)
		}
		return result, err
	default:
		return p.rememberProcessorIntegrationAssessor.Complete(ctx, r)
	}
}

type headingEmbedder struct {
	afterEmbedding func()
	exhausted      bool
	rememberProcessorIntegrationSearchEmbedder
	fail   bool
	inputs []string
}

func (e *headingEmbedder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, string, error) {
	if err := modelprovider.NotifyAdmission(ctx); err != nil {
		return nil, "", err
	}
	e.inputs = append(e.inputs, texts...)
	if e.exhausted {
		return nil, "", &embeddingcontract.ProviderHTTPError{Status: 429, Code: "credit_balance_exhausted", Type: "insufficient_quota"}
	}
	vectors, model, err := e.rememberProcessorIntegrationSearchEmbedder.EmbedBatch(ctx, texts)
	for i, text := range texts {
		if strings.Contains(text, "\n") {
			if e.fail && strings.Contains(text, "Version eight shipped.") {
				return nil, "", errors.New("heading provider unavailable")
			}
			vectors[i][0] = -1
		}
	}
	if e.afterEmbedding != nil {
		e.afterEmbedding()
	}
	return vectors, model, err
}

type headingFixture struct {
	admin, app *gorm.DB
	rls        *storage.RLS
	service    remember.Service
	actor      requestctx.Actor
	ctx        context.Context
	worker     search.HeadingMaintenance
	embed      *headingEmbedder
	provider   *headingProvider
}

func newHeadingFixture(t *testing.T) *headingFixture {
	t.Helper()
	admin, app, rls, cleanup := setupRememberProcessorIntegrationDBAtMigration(t, "")
	t.Cleanup(cleanup)
	team, id := uuid.New(), uuid.New()
	require.NoError(t, access.NewTeamRepository(admin, rls).Create(t.Context(), &domain.Team{ID: team, Name: "heading-" + team.String()}))
	require.NoError(t, access.NewCredentialRepository(admin, rls, nil).CreateCredential(t.Context(), &domain.Credential{ID: id, TeamID: team, Name: "heading actor", Role: "member", KeyHash: id.String(), KeyPrefix: strings.ReplaceAll(id.String(), "-", "")[:24], KeySuffix: "test", Scopes: []string{"read", "write"}}))
	return headingFixtureFor(t, admin, app, rls, team, id)
}

func headingFixtureFor(t *testing.T, admin, app *gorm.DB, rls *storage.RLS, team, id uuid.UUID) *headingFixture {
	t.Helper()
	model, width := ensureRememberProcessorIntegrationSearchContract(t, admin, rls)
	ctx := rememberProcessorActorContext(t, t.Context(), admin, rls, team, id)
	actor, _ := requestctx.ActorFromContext(ctx)
	ledger := knowledgepg.NewStore(app, rls)
	p := &headingProvider{}
	e := &headingEmbedder{rememberProcessorIntegrationSearchEmbedder: rememberProcessorIntegrationSearchEmbedder{model: model, dimensions: width}}
	executor := semanticwrite.NewProviderExecutor(e)
	limits := assessor.DefaultSemanticAssessmentLimits()
	limits.ProviderModel = p.ModelName()
	svc := remember.NewService(remember.Dependencies{Synchronous: remember.NewSynchronousProcessor(remember.ProcessorDependencies{Ledger: ledger, Assessor: p, Limits: limits, CommitFailureStage: knowledgepg.RememberCommitFailureStage, EmbeddingExecutor: executor})})
	worker := search.HeadingMaintenance{Repository: ledger, Transport: p, Limits: limits, Executor: executor, Logger: slog.Default()}
	return &headingFixture{admin, app, rls, svc, actor, ctx, worker, e, p}
}
func headingRequest(title string, space domain.MemorySpaceKind) remember.RememberRequest {
	return remember.RememberRequest{TargetSpace: space, IdempotencyKey: uuid.NewString(), Evidence: []remember.RememberEvidenceInput{{Content: title + "\nStorage moved.\nVersion eight shipped.", SourceType: "manual", ForceInsert: true}}}
}
func (f *headingFixture) exec(t *testing.T, query string) {
	t.Helper()
	require.NoError(t, f.rls.WithSystemTx(t.Context(), f.admin, func(tx *gorm.DB) error { return tx.Exec(query, f.actor.TeamID).Error }))
}
func (f *headingFixture) count(t *testing.T, table string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, f.rls.WithSystemTx(t.Context(), f.admin, func(tx *gorm.DB) error { return tx.Table(table).Where("team_id=?", f.actor.TeamID).Count(&n).Error }))
	return n
}
func (f *headingFixture) historical(t *testing.T) {
	f.exec(t, "DELETE FROM recall_heading_vectors WHERE team_id=?")
	f.exec(t, "DELETE FROM remember_headings WHERE team_id=?")
}
func TestHeadingAtomicRemember(t *testing.T) {
	t.Run("reuse_duplicate_embedding", func(t *testing.T) {
		f := newHeadingFixture(t)
		req := headingRequest("Atlas", domain.MemorySpacePrivate)
		const shared = "Atlas\nStorage moved."
		req.Evidence = []remember.RememberEvidenceInput{
			{Content: "Atlas\nReused ordinary input.\nStorage moved.", SourceType: "manual"},
			{Content: shared, SourceType: "manual"},
		}
		_, err := f.service.Remember(f.ctx, req)
		require.NoError(t, err)
		calls := 0
		for _, text := range f.embed.inputs {
			if text == shared {
				calls++
			}
		}
		require.Equal(t, 1, calls)
		require.EqualValues(t, 1, f.count(t, "recall_heading_vectors"))
	})
	t.Run("same_batch_duplicate", func(t *testing.T) {
		f := newHeadingFixture(t)
		f.embed.fail = true
		req := headingRequest("Atlas", domain.MemorySpacePrivate)
		req.Evidence = []remember.RememberEvidenceInput{
			{Content: "Atlas\nVersion eight shipped.", SourceType: "manual"},
			{Content: "Boreal\nVersion eight shipped.", SourceType: "manual"},
		}
		_, err := f.service.Remember(f.ctx, req)
		require.NoError(t, err)
		require.EqualValues(t, 4, f.count(t, "evidence_occurrences"))
		require.EqualValues(t, 3, f.count(t, "evidence_fragments"))
		require.EqualValues(t, 2, f.count(t, "remember_headings"))
		require.Zero(t, f.count(t, "recall_heading_vectors"))
		for _, text := range f.embed.inputs {
			require.NotContains(t, text, "\nVersion eight shipped.")
		}
	})
	t.Run("durable_skip", func(t *testing.T) {
		f := newHeadingFixture(t)
		_, err := f.service.Remember(f.ctx, headingRequest("Mixed subjects", domain.MemorySpacePrivate))
		require.NoError(t, err)
		require.EqualValues(t, 1, f.count(t, "remember_headings"))
		require.Zero(t, f.count(t, "recall_heading_vectors"))
		n, err := f.worker.Run(t.Context())
		require.NoError(t, err)
		require.Zero(t, n)
		require.Zero(t, f.provider.calls)
	})
	t.Run("populated_upgrade", func(t *testing.T) {
		// Start at the reversible heading migration, before the forward-only schema upgrade.
		admin, app, rls, key := historicalHeadingFixture(t, "headings")
		req := headingRequest("Atlas", domain.MemorySpacePrivate)
		storage.LegacyEvidenceItem{}.Seed(t, admin, key, domain.MemorySpacePrivate, strings.SplitAfter(req.Evidence[0].Content, "\n")...)
		// Return the populated fixture to the schema immediately before headings.
		require.NoError(t, storage.RunV2Fixture(t.Context(), admin, "down"))
		snapshot := func() string {
			var state string
			require.NoError(t, rls.WithSystemTx(t.Context(), app, func(tx *gorm.DB) error {
				return tx.Raw(`SELECT jsonb_agg(jsonb_build_array(i.content,i.content_hash,p.span_start,p.span_end,
        o.occurrence_id,o.content,d.document_hash,d.embedding::text) ORDER BY p.partition_index)::text
        FROM remember_submitted_items i JOIN remember_item_partitions p USING(team_id,source_item_id)
        JOIN evidence_occurrences o USING(team_id,occurrence_id)
        JOIN search_documents d ON d.team_id=o.team_id AND d.source_id=o.canonical_fragment_id
        WHERE i.team_id=? AND d.search_state='current'`, key.TeamID).Row().Scan(&state)
			}))
			return state
		}
		before := snapshot()
		require.Contains(t, before, knowledge.EvidenceContentHash(req.Evidence[0].Content))
		require.NoError(t, storage.RunV2Checkpoint(t.Context(), admin))
		require.Equal(t, before, snapshot())
		require.NoError(t, storage.RunUp(t.Context(), admin))
		require.NoError(t, admin.Exec("GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO "+rememberProcessorIntegrationRole).Error)
		f := headingFixtureFor(t, admin, app, rls, key.TeamID, key.ID)
		require.Zero(t, f.count(t, "remember_headings"))
		require.Equal(t, before, snapshot())
		n, err := f.worker.Run(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, n)
		require.Equal(t, 1, f.provider.calls)
		require.EqualValues(t, 2, f.count(t, "recall_heading_vectors"))
		require.Equal(t, before, snapshot())
	})
	f := newHeadingFixture(t)
	t.Run("late_failure", func(t *testing.T) {
		require.NoError(t, f.admin.Exec(`CREATE FUNCTION reject_heading_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'late heading failure'; END $$;
 CREATE CONSTRAINT TRIGGER reject_heading_commit AFTER INSERT ON recall_heading_vectors DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION reject_heading_commit()`).Error)
		_, err := f.service.Remember(f.ctx, headingRequest("Late", domain.MemorySpaceTeamShared))
		require.Error(t, err)
		for _, table := range []string{"remember_submitted_items", "remember_headings", "recall_heading_vectors", "search_documents"} {
			require.Zero(t, f.count(t, table))
		}
		require.NoError(t, f.admin.Exec("DROP TRIGGER reject_heading_commit ON recall_heading_vectors; DROP FUNCTION reject_heading_commit()").Error)
	})
	t.Run("required_embedding_failure", func(t *testing.T) {
		f.embed.fail = true
		_, err := f.service.Remember(f.ctx, headingRequest("Atlas", domain.MemorySpaceTeamShared))
		require.Error(t, err)
		for _, table := range []string{"remember_submitted_items", "remember_headings", "recall_heading_vectors", "search_documents"} {
			require.Zero(t, f.count(t, table))
		}
		f.embed.fail = false
	})
	t.Run("publish_and_replay", func(t *testing.T) {
		req := headingRequest("Atlas", domain.MemorySpaceTeamShared)
		got, err := f.service.Remember(f.ctx, req)
		require.NoError(t, err)
		require.Len(t, got.Evidence, 3)
		require.EqualValues(t, 2, f.count(t, "recall_heading_vectors"))
		require.Contains(t, f.embed.inputs, "Atlas\nStorage moved.")
		require.Contains(t, f.embed.inputs, "Atlas\nVersion eight shipped.")
		traced, err := tracepg.New(f.app, f.rls).TraceEvidence(f.ctx, trace.NormalizeInput(trace.Input{TeamID: f.actor.TeamID.String(), EvidenceID: got.Evidence[2].EvidenceID, MaxFragmentContentRunes: 16384}))
		require.NoError(t, err)
		require.Equal(t, "Version eight shipped.", traced.Evidence.Content)
		require.NotNil(t, traced.Evidence.Partition)
		require.Equal(t, knowledge.EvidenceContentHash(req.Evidence[0].Content), traced.Evidence.Partition.OriginalContentHash)
		repo, c, in := f.sharedSearch(t)
		batch, err := repo.ReadEvidenceCandidates(f.ctx, in, c, 3)
		require.NoError(t, err)
		require.Len(t, batch.VectorHits, 3)
		require.NotEmpty(t, batch.VectorHits[0].HeadingVersion)
		inputs := len(f.embed.inputs)
		replay, err := f.service.Remember(f.ctx, req)
		require.NoError(t, err)
		require.Equal(t, got.Evidence, replay.Evidence)
		require.Len(t, f.embed.inputs, inputs)
		done := make(chan error, 2)
		for range 2 {
			go func() {
				repeat, e := f.service.Remember(f.ctx, req)
				if e == nil && repeat.SubmissionID != got.SubmissionID {
					e = errors.New("duplicate submission")
				}
				done <- e
			}()
		}
		for range 2 {
			require.NoError(t, <-done)
		}
		require.EqualValues(t, 2, f.count(t, "recall_heading_vectors"))
		require.Len(t, f.embed.inputs, inputs)
	})
}
func headingModelChange(t *testing.T) {
	f := newHeadingFixture(t)
	_, err := f.service.Remember(f.ctx, headingRequest("Atlas", domain.MemorySpacePrivate))
	require.NoError(t, err)
	f.historical(t)
	_, err = f.worker.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, f.provider.calls)
	f.worker.Limits.ProviderModel = "replacement-text"
	f.embed.inputs = nil
	generation := uuid.New()
	require.NoError(t, f.rls.WithSystemTx(t.Context(), f.admin, func(tx *gorm.DB) error {
		if err := tx.Exec("UPDATE search_index_generations SET activation_state='deprecated' WHERE activation_state='active'").Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO search_index_generations(search_index_generation_id,generation,embedding_contract_id,
 embedding_dimensions,ann_strategy,operator_class,indexed_expression,physical_index_name,exact_max_rows,allow_exact_fallback,activation_state,activated_at)
 SELECT ?,2,embedding_contract_id,dimensions,'exact','','','',10000,false,'active',now() FROM embedding_contracts WHERE lifecycle_state='active'`, generation).Error
	}))
	original := f.embed.model
	f.embed.model = "replacement-embedding"
	_, err = f.worker.Run(t.Context())
	require.NoError(t, err)
	require.Empty(t, f.embed.inputs)
	require.NoError(t, f.rls.WithSystemTx(t.Context(), f.admin, func(tx *gorm.DB) error {
		retry := tx.Exec("UPDATE remember_headings SET retry_at=now() WHERE team_id=? AND status='failed' AND reason='embedding_failed'", f.actor.TeamID)
		require.EqualValues(t, 1, retry.RowsAffected)
		return retry.Error
	}))
	f.embed.model = original
	_, err = f.worker.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, f.provider.calls)
	require.Len(t, f.embed.inputs, 2)
	var rebuilt int
	require.NoError(t, f.rls.WithSystemTx(t.Context(), f.admin, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM recall_heading_vectors v JOIN remember_headings h USING(team_id,decision_id)
 WHERE v.team_id=? AND v.search_index_generation_id=? AND h.model=?`, f.actor.TeamID, generation, f.provider.ModelName()).Row().Scan(&rebuilt)
	}))
	require.Equal(t, 2, rebuilt)
}

// Run consecutive fixture startups on one server so leaked trigger functions
// and synthetic ANN indexes would fail the next catalog check.
func shareHeadingTestServer(t *testing.T) {
	t.Helper()
	if storage.GetTestDSN() != "" || os.Getenv("DENSE_MEM_REPOSITORY_TESTCONTAINERS") != "1" {
		return
	}
	withLifecyclePostgres(t, func(t *testing.T) {
		t.Setenv("DATABASE_URL", os.Getenv("POSTGRES_DSN"))
		t.Setenv("DENSE_MEM_ALLOW_DESTRUCTIVE_POSTGRES_TESTS", "1")
	})
}

func TestHeadingMaintenancePublication(t *testing.T) {
	shareHeadingTestServer(t)
	t.Run("credit_balance_exhausted", func(t *testing.T) {
		f := newHeadingFixture(t)
		_, err := f.service.Remember(f.ctx, headingRequest("Atlas", domain.MemorySpaceTeamShared))
		require.NoError(t, err)
		f.historical(t)
		f.embed.exhausted = true
		_, err = f.worker.Run(t.Context())
		require.NoError(t, err)
		f.embed.exhausted = false
		f.embed.inputs = nil
		for range 2 {
			n, err := f.worker.Run(t.Context())
			require.NoError(t, err)
			require.Zero(t, n)
		}
		require.Empty(t, f.embed.inputs)
		require.Equal(t, 1, f.provider.calls)
		require.NoError(t, f.rls.WithSystemTx(t.Context(), f.admin, func(tx *gorm.DB) error {
			var attempts int
			if err := tx.Raw("SELECT attempts FROM remember_headings WHERE team_id=? AND status='failed' AND reason='credit_balance_exhausted' AND retry_at IS NULL", f.actor.TeamID).Row().Scan(&attempts); err != nil {
				return err
			}
			require.Equal(t, 1, attempts)
			return nil
		}))
		repo, c, in := f.sharedSearch(t)
		batch, err := repo.ReadEvidenceCandidates(f.ctx, in, c, 3)
		require.NoError(t, err)
		require.Len(t, batch.VectorHits, 3)
		for _, hit := range batch.VectorHits {
			require.Empty(t, hit.HeadingVersion)
		}
	})
	t.Run("model_change", headingModelChange)
	t.Run("publication_diagnostics", headingPublicationDiagnostics)
	t.Run("revoked_before_publication", headingRevocation)
	t.Run("historical_provider_permissions", headingProviderPermissions)
	t.Run("independent_commits", headingIndependentCommits)
	t.Run("interrupted_lease", headingLostLease)
	t.Run("backend_loss", headingBackendLoss)
	t.Run("timeout_exhaustion", headingTimeouts)
	t.Run("bounded_discovery", headingDiscovery)
	t.Run("healthy_recheck", headingHealthyRecheck)
	f := newHeadingFixture(t)
	_, err := f.service.Remember(f.ctx, headingRequest("  Atlas", domain.MemorySpacePrivate))
	require.NoError(t, err)
	require.Contains(t, f.embed.inputs, "  Atlas\nStorage moved.")
	f.historical(t)
	t.Run("checkpoint_and_resume", func(t *testing.T) {
		f.embed.fail = true
		_, err := f.worker.Run(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, f.provider.calls)
		require.Zero(t, f.count(t, "recall_heading_vectors"))
		f.embed.fail = false
		f.exec(t, "UPDATE remember_headings SET retry_at=now() WHERE team_id=?")
		_, err = f.worker.Run(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, f.provider.calls)
		require.EqualValues(t, 2, f.count(t, "recall_heading_vectors"))
	})
	t.Run("repair_one_link", func(t *testing.T) {
		f.exec(t, "DELETE FROM recall_heading_vectors WHERE team_id=? AND partition_index=1")

		f.embed.inputs = nil
		_, err := f.worker.Run(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, f.provider.calls)
		require.Equal(t, []string{"  Atlas\nStorage moved."}, f.embed.inputs)
	})
}
func TestHeadingRecallAccessPaths(t *testing.T) {
	shareHeadingTestServer(t)
	t.Run("isolated_owners", headingOwners)
	t.Run("sparse_shortlist", headingSparseShortlist)
	for _, mode := range []string{"rerank_stale", "hop_stale", "grant_revoked", "hop_expansion"} {
		t.Run(mode, func(t *testing.T) { headingDecisionRead(t, mode) })
	}
	f := newHeadingFixture(t)
	result, err := f.service.Remember(f.ctx, headingRequest("Atlas", domain.MemorySpaceTeamShared))
	require.NoError(t, err)
	repo := recallpg.NewStore(f.app, f.rls, searchpg.NewStore(f.app, f.rls), recallpg.LoadRecallEvidenceConflictRecords)
	c, err := repo.GetActiveSearchContract(f.ctx)
	require.NoError(t, err)
	input := rc.RecallEvidenceInput{TeamID: f.actor.TeamID.String(), QueryEmbedding: make([]float32, c.EmbeddingDimensions), Limit: 3}
	input.QueryEmbedding[0] = -1
	for _, space := range f.actor.AllowedSpaces {
		if space.Kind == domain.MemorySpaceTeamShared {
			input.SpaceID = space.ID.String()
			input.SpaceKind = string(space.Kind)
		}
	}
	for _, strategy := range []domain.VectorIndexStrategy{domain.VectorIndexExact, domain.VectorIndexVectorHNSW, domain.VectorIndexHalfvecHNSW, domain.VectorIndexBinaryHNSW} {
		t.Run(string(strategy), func(t *testing.T) {
			c.IndexStrategy = string(strategy)
			f.createANNIndexes(t, c)
			recorder := pgplan.NewRecorder()
			recording := recallpg.NewStore(f.app.Session(&gorm.Session{Logger: recorder}), f.rls, searchpg.NewStore(f.app, f.rls), recallpg.LoadRecallEvidenceConflictRecords)
			batch, err := recording.ReadEvidenceCandidates(f.ctx, input, c, 3)
			require.NoError(t, err)
			fragment := "ann_candidates AS MATERIALIZED"
			if strategy == domain.VectorIndexExact {
				fragment = "scored AS MATERIALIZED"
			}
			stmt := recorder.One(t, fragment)
			require.NoError(t, f.rls.WithTeamTx(f.ctx, f.app, input.TeamID, func(tx *gorm.DB) error {
				pgplan.Configure(t, tx, false, "force_custom_plan")
				require.NoError(t, tx.Exec("SET LOCAL enable_sort=off; SET LOCAL enable_seqscan=off").Error)
				plan := pgplan.Explain(t, tx, stmt, 1)[0]
				pgplan.Log(t, "heading_"+string(strategy), plan)
				require.Contains(t, string(plan.Plan), "recall_heading_vectors")
				if strategy != domain.VectorIndexExact {
					var node struct {
						Index string            `json:"Index Name"`
						Loops float64           `json:"Actual Loops"`
						Plans []json.RawMessage `json:"Plans"`
					}
					var uses func(json.RawMessage) bool
					uses = func(raw json.RawMessage) bool {
						node.Plans = nil
						node.Index = ""
						node.Loops = 0
						require.NoError(t, json.Unmarshal(raw, &node))
						if node.Index == "recall_heading_vectors_"+string(strategy) && node.Loops > 0 {
							return true
						}
						for _, child := range node.Plans {
							if uses(child) {
								return true
							}
						}
						return false
					}
					require.True(t, uses(plan.Plan), "heading HNSW must execute")
				}
				return nil
			}))
			require.NoError(t, err)
			require.Len(t, batch.VectorHits, 3)
			require.NotEmpty(t, batch.VectorHits[0].HeadingVersion)
			require.Zero(t, batch.VectorHits[0].Distance)
			unique := map[string]bool{}
			for _, hit := range batch.VectorHits {
				require.False(t, unique[hit.SourceID])
				unique[hit.SourceID] = true
			}
			before := time.Unix(1, 0)
			historical := input
			historical.KnownAt = &before
			empty, err := repo.ReadEvidenceCandidates(f.ctx, historical, c, 3)
			require.NoError(t, err)
			require.Empty(t, empty.VectorHits)
			sparse := input
			sparse.MetadataFilter = map[string]string{"subject": "absent"}
			empty, err = repo.ReadEvidenceCandidates(f.ctx, sparse, c, 3)
			require.NoError(t, err)
			require.Empty(t, empty.VectorHits)
			filtered := input
			filtered.KnownEvidenceIDs = []string{result.Evidence[0].EvidenceID}
			batch, err = repo.ReadEvidenceCandidates(f.ctx, filtered, c, 3)
			require.NoError(t, err)
			require.Len(t, batch.VectorHits, 2)
			for _, hit := range batch.VectorHits {
				require.Empty(t, hit.HeadingVersion)
				require.Equal(t, float64(2), hit.Distance)
			}
		})
	}
}
func headingAccessLoss(t *testing.T, erase bool) {
	f := newHeadingFixture(t)
	_, err := f.service.Remember(f.ctx, headingRequest("Atlas", domain.MemorySpacePrivate))
	require.NoError(t, err)
	f.historical(t)
	repo := privacy.NewPrivateMemoryRepository(f.app, f.rls)
	require.NoError(t, repo.Prepare(t.Context()))
	called := false
	requested := make(chan error, 1)
	requestCtx, cancel := context.WithTimeout(f.ctx, 15*time.Second)
	defer cancel()
	_, _, err = f.worker.Repository.WithHeadingPass(t.Context(), f.provider.ModelName(), func(ctx context.Context, w knowledge.HeadingWork, item knowledge.HeadingItem) error {
		called = true
		require.NoError(t, w.Check(ctx, item))
		if erase {
			go func() {
				_, _, err := repo.RequestCredentialErasure(requestCtx, privacy.PrivateMemoryErasureRequest{TeamID: f.actor.TeamID, OwnerID: f.actor.OwnerID, CredentialID: *f.actor.CredentialID, IdempotencyScopeHash: strings.Repeat("c", 64), RequestHash: strings.Repeat("b", 64), ReasonCode: "owner_requested"})
				requested <- err
			}()
			require.Eventually(t, func() bool {
				var blocked bool
				return f.admin.Raw(`SELECT EXISTS(SELECT FROM pg_locks waiting JOIN pg_locks holder USING(locktype,classid,objid,objsubid)
 WHERE waiting.locktype='advisory' AND NOT waiting.granted AND holder.granted AND holder.mode='ShareLock' AND waiting.mode='ExclusiveLock')`).Row().Scan(&blocked) == nil && blocked
			}, 5*time.Second, 10*time.Millisecond)
			return errors.New("release heading admission for erasure")
		} else {
			n, err := access.NewCredentialRepository(f.admin, f.rls, nil).RevokeForTeam(ctx, f.actor.TeamID, *f.actor.CredentialID)
			require.NoError(t, err)
			require.EqualValues(t, 1, n)
		}
		require.Error(t, w.Check(ctx, item))
		require.Error(t, w.Checkpoint(ctx, item, knowledge.Heading{Kind: "skip", Model: f.provider.ModelName()}))
		require.Error(t, w.Publish(ctx, item, nil))
		return errors.New("access withdrawn")
	})
	require.NoError(t, err)
	require.True(t, called)
	require.Zero(t, f.count(t, "recall_heading_vectors"))
	if erase {
		require.NoError(t, <-requested)
		// Force immediate reconsideration, so backoff cannot explain a
		// skipped item. The sealed space must prevent provider dispatch.
		f.exec(t, "UPDATE remember_headings SET retry_at=now() WHERE team_id=?")
		_, _, err = f.worker.Repository.WithHeadingPass(t.Context(), f.provider.ModelName(), func(context.Context, knowledge.HeadingWork, knowledge.HeadingItem) error {
			t.Error("sealed heading was admitted")
			return nil
		})
		require.NoError(t, err)
		require.Zero(t, f.count(t, "recall_heading_vectors"))
		claim, err := repo.ClaimNext(t.Context(), "heading", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, claim)
		result, err := repo.ExecuteClaim(t.Context(), claim.ID, "heading", claim.Fence, nil)
		require.NoError(t, err)
		require.Equal(t, domain.PrivateMemoryErasureCompleted, result.Status)
		_, err = f.worker.Run(t.Context())
		require.NoError(t, err)
		require.Zero(t, f.count(t, "recall_heading_vectors"))
		require.Zero(t, f.count(t, "remember_headings"))
	}
}

func TestHeadingLifecycleAndErasure(t *testing.T) {
	t.Run("credential_revoked", func(t *testing.T) { headingAccessLoss(t, false) })
	t.Run("sealed_and_erased", func(t *testing.T) { headingAccessLoss(t, true) })
	for _, action := range []string{"quarantine", "supersede", "retract"} {
		t.Run(action, func(t *testing.T) { headingLifecycle(t, action) })
	}
	f := newHeadingFixture(t)
	_, err := f.service.Remember(f.ctx, headingRequest("Atlas", domain.MemorySpacePrivate))
	require.NoError(t, err)
	var space uuid.UUID
	for _, s := range f.actor.AllowedSpaces {
		if s.Kind == domain.MemorySpacePrivate {
			space = s.ID
		}
	}
	repo := privacy.NewPrivateMemoryRepository(f.app, f.rls)
	require.NoError(t, repo.Prepare(t.Context()))
	erase := privacy.PrivateMemoryErasureRequest{TeamID: f.actor.TeamID, OwnerID: f.actor.OwnerID, CredentialID: *f.actor.CredentialID, IdempotencyScopeHash: strings.Repeat("e", 64), RequestHash: strings.Repeat("f", 64), ReasonCode: "owner_requested"}
	t.Run("hold_and_erase", func(t *testing.T) {
		f.exec(t, `UPDATE heading_maintenance SET (cursor_team,cursor_item,retry_team,retry_item,retry_time)=(SELECT team_id,source_item_id,team_id,source_item_id,now() FROM remember_submitted_items WHERE team_id=?)`)
		require.NotEqual(t, uuid.Nil, space)
		require.EqualValues(t, 2, f.count(t, "recall_heading_vectors"))
		_, _, err := repo.RequestCredentialErasure(f.ctx, erase)
		require.NoError(t, err)
		claim, err := repo.ClaimNext(t.Context(), "heading", time.Minute)
		require.NoError(t, err)
		require.NotNil(t, claim)
		_, err = repo.ExecuteClaim(t.Context(), claim.ID, "heading", claim.Fence+1, nil)
		require.ErrorIs(t, err, privacy.ErrPrivateMemoryClaimLost)
		require.EqualValues(t, 2, f.count(t, "recall_heading_vectors"))
		erased, err := repo.ExecuteClaim(t.Context(), claim.ID, "heading", claim.Fence, nil)
		require.NoError(t, err)
		require.Equal(t, domain.PrivateMemoryErasureCompleted, erased.Status)
		var cleared bool
		require.NoError(t, f.rls.WithSystemTx(t.Context(), f.app, func(tx *gorm.DB) error {
			return tx.Raw("SELECT cursor_team IS NULL AND cursor_item IS NULL AND retry_team IS NULL AND retry_item IS NULL FROM heading_maintenance").Row().Scan(&cleared)
		}))
		require.True(t, cleared)
		_, err = f.worker.Run(t.Context())
		require.NoError(t, err)
		require.Zero(t, f.count(t, "remember_headings"))
		require.Zero(t, f.count(t, "recall_heading_vectors"))
	})
}
func TestHeadingRestoredSeedReadiness(t *testing.T) {
	t.Run("startup_to_freeze", func(t *testing.T) {
		headingStartupToFreeze(t, []string{"Atlas", "Boreal"}, 2, 0)
	})
	t.Run("lost_guard", headingGuardLoss)
	t.Run("terminal_before_discovery", headingTerminalBeforeDiscovery)
	f := newHeadingFixture(t)
	_, err := f.service.Remember(f.ctx, headingRequest("Atlas", domain.MemorySpaceTeamShared))
	require.NoError(t, err)
	f.historical(t)
	for _, title := range []string{"Mixed subjects", "Orion moved.", "Saved"} {
		req := headingRequest(title, domain.MemorySpaceTeamShared)
		req.Evidence[0].Content = title + "\nLater " + title + " update.\nRelease " + title + " completed."
		_, err = f.service.Remember(f.ctx, req)
		require.NoError(t, err)
	}
	f.exec(t, "DELETE FROM recall_heading_vectors v USING remember_headings h WHERE v.team_id=? AND h.team_id=v.team_id AND h.decision_id=v.decision_id AND (h.heading<>'Saved' OR v.partition_index=1)")
	f.exec(t, "DELETE FROM remember_headings WHERE team_id=? AND heading<>'Saved'")
	t.Run("admission_and_freeze", func(t *testing.T) {
		db, err := f.app.DB()
		require.NoError(t, err)
		conn, err := db.Conn(t.Context())
		require.NoError(t, err)
		defer conn.Close()
		lock := func() {
			_, err := conn.ExecContext(t.Context(), "SELECT pg_advisory_lock(hashtext('dense-mem.heading.v1'))")
			require.NoError(t, err)
		}
		unlock := func() {
			_, err := conn.ExecContext(t.Context(), "SELECT pg_advisory_unlock(hashtext('dense-mem.heading.v1'))")
			require.NoError(t, err)
		}
		lock()
		// One saved link remains, but the other eligible items are undecided.
		require.EqualValues(t, 1, f.count(t, "recall_heading_vectors"))
		_, err = evalharness.MeasureFrozenHeadings(t.Context(), conn)
		require.Error(t, err)
		_, err = f.worker.Run(t.Context())
		require.NoError(t, err)
		require.Zero(t, f.provider.calls)
		unlock()
		_, err = f.worker.Run(t.Context())
		require.NoError(t, err)
		require.Equal(t, 3, f.provider.calls)
		require.EqualValues(t, 6, f.count(t, "recall_heading_vectors"))
		_, err = evalharness.MeasureFrozenHeadings(t.Context(), conn)
		require.Error(t, err)
		lock()
		defer unlock()
		ready, err := evalharness.MeasureFrozenHeadings(t.Context(), conn)
		require.NoError(t, err)
		require.Equal(t, 2, ready.Titles)
		require.Equal(t, 1, ready.Generated)
		require.Equal(t, 1, ready.Skipped)
		require.Equal(t, 6, ready.Vectors)
		f.exec(t, "UPDATE remember_headings SET vector_count=1 WHERE team_id=? AND status='skipped'")
		_, err = evalharness.MeasureFrozenHeadings(t.Context(), conn)
		require.ErrorContains(t, err, "vector count mismatch")
		f.exec(t, "UPDATE remember_headings SET vector_count=0 WHERE team_id=? AND status='skipped'")
		unlock()
		f.exec(t, "UPDATE remember_headings SET checked_at=now()-interval '2 days' WHERE team_id=? AND status='skipped'")
		_, err = f.worker.Run(t.Context())
		lock()
		require.NoError(t, err)
		require.Equal(t, 3, f.provider.calls)
		again, err := evalharness.MeasureFrozenHeadings(t.Context(), conn)
		require.NoError(t, err)
		ready.Scans++
		ready.Inspected += 4
		require.Equal(t, ready, again)
		unlock()
		native := evalharness.Native{DB: db}
		stopped := false
		native.StopRuntime = func(ctx context.Context, cutoff bool) error {
			require.False(t, cutoff)
			count, err := f.worker.Run(ctx)
			require.NoError(t, err)
			require.Zero(t, count)
			stopped = true
			return nil
		}
		require.NoError(t, native.FinishFreshHeadingsForTest(t.Context(), t.TempDir()))
		require.True(t, stopped)
		lock()
		require.NoError(t, again.VerifyFrozenForTest(t.Context(), conn))
		unlock()
		// The same body from two different originals has no unique heading.
		req := headingRequest("Pair", domain.MemorySpaceTeamShared)
		req.Evidence = []remember.RememberEvidenceInput{
			{Content: "Pearl\nShared passage.", SourceType: "manual"},
			{Content: "Opal\nShared passage.", SourceType: "manual"},
		}
		_, err = f.service.Remember(f.ctx, req)
		require.NoError(t, err)
		require.Equal(t, f.count(t, "evidence_fragments")+1, f.count(t, "evidence_occurrences"))
		lock()
		mixed, err := evalharness.MeasureFrozenHeadings(t.Context(), conn)
		require.NoError(t, err)
		require.Equal(t, 4, mixed.Titles)
		require.Equal(t, 6, mixed.Vectors)
		headingLinkDrift(t, f, conn, mixed)
		f.exec(t, "UPDATE recall_heading_vectors SET input_hash=repeat('0',64) WHERE team_id=? AND partition_index=1")
		_, err = evalharness.MeasureFrozenHeadings(t.Context(), conn)
		require.ErrorContains(t, err, "stale or missing")
	})
}
func headingPublicationDiagnostics(t *testing.T) {
	f := newHeadingFixture(t)
	_, err := f.service.Remember(f.ctx, headingRequest("Atlas", domain.MemorySpacePrivate))
	require.NoError(t, err)
	f.historical(t)
	var logs bytes.Buffer
	f.worker.Logger = slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.embed.afterEmbedding = func() {
		f.exec(t, "UPDATE credentials SET scopes=ARRAY['write'] WHERE team_id=?")
	}
	_, err = f.worker.Run(t.Context())
	require.NoError(t, err)
	require.Zero(t, f.count(t, "recall_heading_vectors"))
	require.Contains(t, logs.String(), "heading_publication_discarded")
	require.Contains(t, logs.String(), "access_unavailable")
	f.exec(t, "UPDATE credentials SET scopes=ARRAY['read','write'] WHERE team_id=?")
	f.exec(t, "UPDATE remember_headings SET retry_at=now() WHERE team_id=?")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.embed.afterEmbedding = cancel
	_, err = f.worker.Run(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, f.count(t, "recall_heading_vectors"))
	f.embed.afterEmbedding = nil
	f.exec(t, "UPDATE remember_headings SET retry_at=now() WHERE team_id=?")
	_, err = f.worker.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, f.provider.calls)
	require.EqualValues(t, 2, f.count(t, "recall_heading_vectors"))
	var decision string
	require.NoError(t, f.admin.Raw("SELECT decision_id FROM remember_headings WHERE team_id=?", f.actor.TeamID).Row().Scan(&decision))
	var events []string
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var event struct {
			Msg      string
			Decision string `json:"decision_id"`
			Attempt  int
			Reason   json.RawMessage
		}
		require.NoError(t, json.Unmarshal([]byte(line), &event))
		if event.Decision == decision && (event.Msg == "heading_preparation_failed" || event.Msg == "heading_publication_committed") {
			events = append(events, fmt.Sprintf("%s/%d/%s", event.Msg, event.Attempt, event.Reason))
		}
	}
	require.Equal(t, []string{"heading_preparation_failed/1/\"access_unavailable\"", "heading_preparation_failed/2/\"worker_interrupted\"", "heading_publication_committed/3/"}, events)
}

func historicalHeadingFixture(t *testing.T, step string) (*gorm.DB, *gorm.DB, *storage.RLS, *domain.Credential) {
	t.Helper()
	admin, app, rls, cleanup := setupRememberProcessorIntegrationDBAtMigration(t, step)
	t.Cleanup(cleanup)
	ensureRememberProcessorIntegrationSearchContract(t, admin, rls)
	team := &domain.Team{ID: uuid.New(), Name: "historical headings"}
	require.NoError(t, access.NewTeamRepository(admin, rls).Create(t.Context(), team))
	key := &domain.Credential{ID: uuid.New(), TeamID: team.ID, Name: "heading actor", KeyHash: uuid.NewString(),
		KeyPrefix: uuid.NewString()[:20], KeySuffix: "test", Scopes: []string{"read", "write"}}
	require.NoError(t, testfixture.CreateLegacyCredential(t.Context(), admin, rls, key))
	return admin, app, rls, key
}

func headingProviderPermissions(t *testing.T) {
	admin, app, rls, key := historicalHeadingFixture(t, "checkpoint")
	for _, title := range []string{"Inherited", "Missing", "Local"} {
		storage.LegacyEvidenceItem{}.Seed(t, admin, key, domain.MemorySpaceTeamShared,
			title+"\n", "Storage moved for "+title+".\n", "Version shipped for "+title+".")
	}
	// Only the last heading was admitted locally. Seed the historical
	// decisions directly so the live worker runs only after the v3 upgrade.
	require.NoError(t, rls.WithSystemTx(t.Context(), admin, func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO remember_headings(team_id,source_item_id,owner_profile_id,space_id,space_generation,
 decision_id,original_hash,policy_version,model,kind,heading,status,local_heading_intake)
 SELECT team_id,source_item_id,owner_profile_id,space_id,space_generation,gen_random_uuid(),content_hash,
 'remember.heading.v1','test',CASE WHEN content LIKE 'Local%' THEN 'undecided' ELSE 'title' END,
 CASE WHEN content LIKE 'Local%' THEN '' ELSE 'Inherited' END,
 CASE WHEN content LIKE 'Local%' THEN 'pending' ELSE 'ready' END,content LIKE 'Local%'
 FROM remember_submitted_items WHERE team_id=? AND content NOT LIKE 'Missing%'`, key.TeamID).Error
	}))
	require.NoError(t, rls.WithSystemTx(t.Context(), admin, func(tx *gorm.DB) error {
		return tx.Exec(`WITH pairing AS (
 INSERT INTO team_transfer_pairings(id,direction,body,expires_at) VALUES(gen_random_uuid(),'destination','{}',now()) RETURNING id
 ), job AS (
 INSERT INTO team_transfer_jobs(id,pairing_id,team_id,direction,phase,body,expires_at)
 SELECT gen_random_uuid(),pairing.id,team.id,'destination','completed',
 jsonb_build_object('activated',true,'review',jsonb_build_object('inventory',jsonb_build_object('team_id',team.id,
 'categories','[{"name":"private_memory_migration_records","rows":0}]'::jsonb))),now()
 FROM pairing CROSS JOIN (SELECT ?::uuid AS id) team RETURNING id,team_id
 ) INSERT INTO team_transfer_fences(team_id,job_id,direction,state) SELECT team_id,id,'destination','active' FROM job`, key.TeamID).Error
	}))
	require.NoError(t, storage.RunUp(t.Context(), admin))
	require.NoError(t, admin.Exec("GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO "+rememberProcessorIntegrationRole).Error)
	f := headingFixtureFor(t, admin, app, rls, key.TeamID, key.ID)
	n, err := f.worker.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, 1, f.provider.calls)
	require.NotEmpty(t, f.embed.inputs)
	for _, input := range f.embed.inputs {
		require.Contains(t, input, "Local")
	}
	require.NoError(t, f.rls.WithSystemReadOnlyRepeatableTx(t.Context(), f.app, func(tx *gorm.DB) error {
		var valid bool
		err := tx.Raw(`SELECT count(*)=3 AND bool_and(CASE split_part(i.content,chr(10),1)
   WHEN 'Inherited' THEN h.status='ready' AND h.reason='provider_not_authorized' AND h.heading='Inherited'
   WHEN 'Missing' THEN h.status='excluded' AND h.reason='provider_not_authorized' AND h.attempts=5
   WHEN 'Local' THEN h.status='ready' AND h.heading='Local' ELSE false END)
   FROM remember_submitted_items i JOIN remember_headings h USING(team_id,source_item_id) WHERE i.team_id=?`, f.actor.TeamID).Row().Scan(&valid)
		require.NoError(t, err)
		require.True(t, valid)
		return nil
	}))
}

func headingRevocation(t *testing.T) {
	f := newHeadingFixture(t)
	_, err := f.service.Remember(f.ctx, headingRequest("Atlas", domain.MemorySpaceTeamShared))
	require.NoError(t, err)
	f.historical(t)
	{
		var called bool
		_, _, err := f.worker.Repository.WithHeadingPass(t.Context(), f.provider.ModelName(), func(ctx context.Context, w knowledge.HeadingWork, item knowledge.HeadingItem) error {
			if item.TeamID != f.actor.TeamID.String() {
				return nil
			}
			called = true
			f.exec(t, "UPDATE team_memberships SET status='revoked' WHERE team_id=?")
			require.Error(t, w.Check(ctx, item))
			require.Error(t, w.Checkpoint(ctx, item, knowledge.Heading{Kind: "skip", Model: "test"}))
			return errors.New("membership revoked")
		})
		require.NoError(t, err)
		require.True(t, called)
		_, err = f.worker.Run(t.Context())
		require.NoError(t, err)
		require.Zero(t, f.provider.calls)
		require.Zero(t, f.count(t, "recall_heading_vectors"))
	}
}

func headingIndependentCommits(t *testing.T) {
	f := newHeadingFixture(t)
	for _, space := range []domain.MemorySpaceKind{domain.MemorySpacePrivate, domain.MemorySpaceTeamShared} {
		_, err := f.service.Remember(f.ctx, headingRequest("Atlas "+string(space), space))
		require.NoError(t, err)
	}
	f.historical(t)
	f.provider.beforeDecision = func(n int) {
		if n != 2 {
			return
		}
		require.EqualValues(t, 2, f.count(t, "recall_heading_vectors"))
		require.EqualValues(t, 6, f.count(t, "search_documents"))
		other, err := f.worker.Run(t.Context())
		require.NoError(t, err)
		require.Zero(t, other)
		repo := recallpg.NewStore(f.app, f.rls, searchpg.NewStore(f.app, f.rls), recallpg.LoadRecallEvidenceConflictRecords)
		c, err := repo.GetActiveSearchContract(f.ctx)
		require.NoError(t, err)
		contextual := 0
		for _, space := range f.actor.AllowedSpaces {
			in := rc.RecallEvidenceInput{TeamID: f.actor.TeamID.String(), SpaceID: space.ID.String(), SpaceKind: string(space.Kind), QueryEmbedding: make([]float32, c.EmbeddingDimensions), Limit: 3}
			in.QueryEmbedding[0] = -1
			batch, err := repo.ReadEvidenceCandidates(f.ctx, in, c, 3)
			require.NoError(t, err)
			require.Len(t, batch.VectorHits, 3)
			for _, hit := range batch.VectorHits {
				if hit.HeadingVersion != "" {
					contextual++
				}
			}
		}
		require.Equal(t, 2, contextual)
	}
	n, err := f.worker.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Equal(t, 2, f.provider.calls)
	require.EqualValues(t, 4, f.count(t, "recall_heading_vectors"))
	_, err = f.worker.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 2, f.provider.calls)
}

func (f *headingFixture) sharedSearch(t *testing.T) (*recallpg.Store, *recallpg.ActiveSearchContract, rc.RecallEvidenceInput) {
	t.Helper()
	repo := recallpg.NewStore(f.app, f.rls, searchpg.NewStore(f.app, f.rls), recallpg.LoadRecallEvidenceConflictRecords)
	c, err := repo.GetActiveSearchContract(f.ctx)
	require.NoError(t, err)
	in := rc.RecallEvidenceInput{TeamID: f.actor.TeamID.String(), QueryEmbedding: make([]float32, c.EmbeddingDimensions), Limit: 3}
	in.QueryEmbedding[0] = -1
	for _, space := range f.actor.AllowedSpaces {
		if space.Kind == domain.MemorySpaceTeamShared {
			in.SpaceID = space.ID.String()
			in.SpaceKind = string(space.Kind)
		}
	}
	require.NotEmpty(t, in.SpaceID)
	return repo, c, in
}
func (f *headingFixture) createANNIndexes(t *testing.T, c *recallpg.ActiveSearchContract) {
	t.Helper()
	if c.IndexStrategy == "exact" {
		return
	}
	expression, op := fmt.Sprintf("embedding::vector(%d)", c.EmbeddingDimensions), "vector_cosine_ops"
	switch c.IndexStrategy {
	case "halfvec_hnsw":
		expression, op = fmt.Sprintf("embedding::halfvec(%d)", c.EmbeddingDimensions), "halfvec_cosine_ops"
	case "binary_hnsw":
		expression, op = fmt.Sprintf("binary_quantize(embedding)::bit(%d)", c.EmbeddingDimensions), "bit_hamming_ops"
	}
	for _, table := range []string{"search_documents", "recall_heading_vectors"} {
		require.NoError(t, f.admin.Exec(fmt.Sprintf("CREATE INDEX %s_%s ON %s USING hnsw ((%s) %s)", table, c.IndexStrategy, table, expression, op)).Error)
	}
}
func headingOwners(t *testing.T) {
	f := newHeadingFixture(t)
	other := func(team uuid.UUID) context.Context {
		if team == uuid.Nil {
			team = uuid.New()
			require.NoError(t, access.NewTeamRepository(f.admin, f.rls).Create(t.Context(), &domain.Team{ID: team, Name: "heading-" + team.String()}))
		}
		id := uuid.New()
		require.NoError(t, access.NewCredentialRepository(f.admin, f.rls, nil).CreateCredential(t.Context(), &domain.Credential{ID: id, TeamID: team, Name: "reader-" + id.String(), Role: "member", KeyHash: id.String(), KeyPrefix: strings.ReplaceAll(id.String(), "-", "")[:24], KeySuffix: "test", Scopes: []string{"read", "write"}}))
		return rememberProcessorActorContext(t, t.Context(), f.admin, f.rls, team, id)
	}
	b, c := other(f.actor.TeamID), other(uuid.Nil)
	for i, ctx := range []context.Context{f.ctx, b, c} {
		_, err := f.service.Remember(ctx, headingRequest(fmt.Sprintf("Private %d", i), domain.MemorySpacePrivate))
		require.NoError(t, err)
	}
	_, err := f.service.Remember(f.ctx, headingRequest("Shared", domain.MemorySpaceTeamShared))
	require.NoError(t, err)
	repo, contract, input := f.sharedSearch(t)
	for _, ctx := range []context.Context{f.ctx, b, c} {
		actor, _ := requestctx.ActorFromContext(ctx)
		require.NoError(t, f.rls.WithTeamTx(ctx, f.app, actor.TeamID.String(), func(tx *gorm.DB) error {
			var titles []string
			if err := tx.Raw("SELECT heading FROM remember_headings ORDER BY heading").Scan(&titles).Error; err != nil {
				return err
			}
			switch ctx {
			case f.ctx:
				require.Equal(t, []string{"Private 0", "Shared"}, titles)
			case b:
				require.Equal(t, []string{"Private 1", "Shared"}, titles)
			default:
				require.Equal(t, []string{"Private 2"}, titles)
			}
			return nil
		}))
		if ctx != c {
			batch, err := repo.ReadEvidenceCandidates(ctx, input, contract, 3)
			require.NoError(t, err)
			require.Len(t, batch.VectorHits, 3)
			require.NotEmpty(t, batch.VectorHits[0].HeadingVersion)
		}
	}
}
func headingLifecycle(t *testing.T, action string) {
	f := newHeadingFixture(t)
	got, err := f.service.Remember(f.ctx, headingRequest("Atlas", domain.MemorySpaceTeamShared))
	require.NoError(t, err)
	repo, c, in := f.sharedSearch(t)
	in.Query = "Storage"
	batch, err := repo.ReadEvidenceCandidates(f.ctx, in, c, 3)
	require.NoError(t, err)
	require.Len(t, batch.VectorHits, 3)
	version := batch.VectorHits[0].HeadingVersion
	require.NotEmpty(t, version)
	parent := got.Evidence[0].EvidenceID
	switch action {
	case "quarantine":
		f.exec(t, `INSERT INTO evidence_quarantines (team_id,fragment_id,ingest_id,owner_profile_id,reason)
 SELECT team_id,fragment_id,ingest_id,owner_profile_id,'test stale parent' FROM evidence_fragments WHERE team_id=? AND content LIKE 'Atlas%'`)
	case "retract":
		_, err = knowledgepg.NewStore(f.app, f.rls).RetractEvidence(f.ctx, knowledge.RetractEvidenceInput{TeamID: in.TeamID, OwnerProfileID: f.actor.OwnerID.String(), EvidenceIDs: []string{parent}, Reason: "test", IdempotencyKey: uuid.NewString(), RequestHash: strings.Repeat("a", 64)})
		require.NoError(t, err)
	case "supersede":
		req := headingRequest("Nova", domain.MemorySpaceTeamShared)
		req.Evidence[0].Content = "Nova\nService closed.\nRelease cancelled."
		req.Evidence[0].SupersedesEvidenceIDs = []string{parent}
		_, err = f.service.Remember(f.ctx, req)
		require.NoError(t, err)
	}
	ok, err := repo.HeadingsCurrent(f.ctx, in, *c, []string{version})
	require.NoError(t, err)
	require.False(t, ok)
	batch, err = repo.ReadEvidenceCandidates(f.ctx, in, c, 10)
	require.NoError(t, err)
	require.NotEmpty(t, batch.TextHits)
	ordinary := 0
	for _, hit := range batch.VectorHits {
		if hit.HeadingVersion == "" && hit.Distance == 2 {
			ordinary++
		}
		require.NotEqual(t, version, hit.HeadingVersion)
	}
	require.GreaterOrEqual(t, ordinary, 2)
}

func headingBackendLoss(t *testing.T) {
	f := newHeadingFixture(t)
	_, err := f.service.Remember(f.ctx, headingRequest("Atlas", domain.MemorySpacePrivate))
	require.NoError(t, err)
	f.historical(t)
	replica := f.worker
	replica.Repository = knowledgepg.NewStore(f.app, f.rls)
	db, err := f.admin.DB()
	require.NoError(t, err)
	native := evalharness.Native{DB: db}
	for n := 1; n <= 5; n++ {
		if n > 1 {
			f.exec(t, "UPDATE remember_headings SET retry_at=now() WHERE team_id=?")
		}
		entered := false
		_, _, err = f.worker.Repository.WithHeadingPass(f.ctx, f.provider.ModelName(), func(ctx context.Context, w knowledge.HeadingWork, item knowledge.HeadingItem) error {
			entered = true
			require.Equal(t, n, item.Attempts)
			if n == 1 {
				require.NoError(t, w.Record(ctx, knowledge.HeadingUsage{Assessments: 1, Unknown: 1}))
				require.NoError(t, w.Checkpoint(ctx, item, knowledge.Heading{Kind: "title", Text: "Atlas", Model: f.provider.ModelName()}))
			} else {
				require.Equal(t, "Atlas", item.Decision.Text)
			}
			require.NoError(t, w.Record(ctx, knowledge.HeadingUsage{Embeddings: 1, Unknown: 1}))
			_, reason, err := native.HeadingReadinessForTest(ctx)
			require.NoError(t, err)
			require.Empty(t, reason, "active reservation must be allowed to finish")
			var killed bool
			require.NoError(t, f.admin.Raw("SELECT pg_terminate_backend(backend,5000) FROM heading_maintenance WHERE run_id=?", item.RunID).Row().Scan(&killed))
			require.True(t, killed)
			_, reason, err = native.HeadingReadinessForTest(ctx)
			require.NoError(t, err)
			if n == 5 {
				require.Equal(t, "worker_interrupted", reason)
			} else {
				require.Empty(t, reason)
			}
			return context.Canceled
		})
		require.True(t, entered)
		require.Error(t, err)
		count, err := replica.Run(f.ctx)
		require.NoError(t, err)
		require.Zero(t, count)
		require.Zero(t, f.provider.calls)
	}
	var exhausted bool
	require.NoError(t, f.admin.Raw("SELECT attempts=5 AND status='failed' AND retry_at IS NULL AND heading='Atlas' FROM remember_headings WHERE team_id=?", f.actor.TeamID).Row().Scan(&exhausted))
	require.True(t, exhausted)
}

func headingLostLease(t *testing.T) {
	f := newHeadingFixture(t)
	_, err := f.service.Remember(f.ctx, headingRequest("Atlas", domain.MemorySpaceTeamShared))
	require.NoError(t, err)
	f.historical(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var old knowledge.HeadingWork
	var stale knowledge.HeadingItem
	_, _, err = f.worker.Repository.WithHeadingPass(ctx, f.provider.ModelName(), func(ctx context.Context, w knowledge.HeadingWork, item knowledge.HeadingItem) error {
		old, stale = w, item
		require.Error(t, w.Checkpoint(ctx, item, knowledge.Heading{Kind: "skip", Model: "other"}))
		require.NoError(t, w.Check(ctx, item))
		cancel()
		return ctx.Err()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.NotNil(t, old)
	require.Error(t, old.Check(t.Context(), stale))
	f.exec(t, "UPDATE remember_headings SET retry_at=now() WHERE team_id=?")
	_, err = f.worker.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, f.provider.calls)
	require.Error(t, old.Publish(t.Context(), stale, nil))
	require.EqualValues(t, 2, f.count(t, "recall_heading_vectors"))
}

func headingHealthyRecheck(t *testing.T) {
	f := newHeadingFixture(t)
	_, err := f.service.Remember(f.ctx, headingRequest("Atlas", domain.MemorySpaceTeamShared))
	require.NoError(t, err)
	repo, c, in := f.sharedSearch(t)
	read := func() string {
		hits, err := repo.ReadEvidenceCandidates(f.ctx, in, c, 3)
		require.NoError(t, err)
		require.NotEmpty(t, hits.VectorHits)
		require.NotEmpty(t, hits.VectorHits[0].HeadingVersion)
		return hits.VectorHits[0].HeadingVersion
	}
	version := read()
	f.exec(t, "UPDATE remember_headings SET checked_at=now()-interval '2 days' WHERE team_id=?")
	require.NoError(t, f.admin.Exec(`CREATE FUNCTION stall_recheck() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN PERFORM pg_advisory_xact_lock(1082,73); RETURN NEW; END $$;
 CREATE TRIGGER stall_recheck BEFORE UPDATE ON remember_headings FOR EACH ROW EXECUTE FUNCTION stall_recheck()`).Error)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	require.NoError(t, f.admin.Transaction(func(lock *gorm.DB) error {
		require.NoError(t, lock.Exec("SELECT pg_advisory_xact_lock(1082,73)").Error)
		done := make(chan error, 1)
		go func() { _, err := f.worker.Run(ctx); done <- err }()
		var pid int
		require.Eventually(t, func() bool {
			return lock.Raw("SELECT pid FROM pg_locks WHERE locktype='advisory' AND classid=1082 AND objid=73 AND NOT granted AND pg_backend_pid()=ANY(pg_blocking_pids(pid))").Row().Scan(&pid) == nil
		}, 5*time.Second, 20*time.Millisecond)
		require.Equal(t, version, read())
		require.NoError(t, lock.Exec("SELECT pg_terminate_backend(?,5000)", pid).Error)
		require.Error(t, <-done)
		return nil
	}))
	require.Equal(t, version, read())
	n, err := f.worker.Run(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
	require.Equal(t, version, read())
	require.Zero(t, f.provider.calls)
	var fresh bool
	require.NoError(t, f.admin.Raw("SELECT attempts=0 AND status='ready' AND checked_at>now()-interval '1 hour' FROM remember_headings WHERE team_id=?", f.actor.TeamID).Row().Scan(&fresh))
	require.True(t, fresh)
}

func headingDiscovery(t *testing.T) {
	f := newHeadingFixture(t)
	for i := range 44 {
		req := headingRequest(fmt.Sprintf("Plan %d", i), domain.MemorySpacePrivate)
		req.Evidence[0].Content = fmt.Sprintf("Plan %d\nMoved %d.\nShipped %d.", i, i, i)
		_, err := f.service.Remember(f.ctx, req)
		require.NoError(t, err)
	}
	// A full page of healthy originals must advance even without provider calls.
	f.exec(t, `DELETE FROM recall_heading_vectors WHERE team_id=? AND source_item_id=(SELECT max_id FROM (SELECT source_item_id AS max_id FROM remember_headings ORDER BY source_item_id DESC LIMIT 1) q)`)
	rec := pgplan.NewRecorder()
	f.worker.Repository = knowledgepg.NewStore(f.app.Session(&gorm.Session{Logger: rec}), f.rls)
	n, err := f.worker.Run(t.Context())
	require.NoError(t, err)
	require.Zero(t, n)
	stmt := rec.One(t, "page AS MATERIALIZED")
	require.NoError(t, f.rls.WithSystemTx(t.Context(), f.app, func(tx *gorm.DB) error {
		var advanced bool
		require.NoError(t, tx.Raw("SELECT inspected=20 AND NOT discovered AND cursor_item IS NOT NULL FROM heading_maintenance").Row().Scan(&advanced))
		require.True(t, advanced)
		require.NoError(t, tx.Exec("SET LOCAL enable_seqscan=off").Error)
		plan := pgplan.Explain(t, tx, stmt, 1)[0]
		require.Contains(t, string(plan.Plan), "Index Cond")
		require.Contains(t, string(plan.Plan), "remember_submitted_items")
		pgplan.Log(t, "heading_discovery", plan)
		return nil
	}))
	// Five inaccessible items sort ahead of an authorized retry behind
	// the discovery cursor. They must not monopolize every priority page.
	f.exec(t, `UPDATE remember_headings SET status='failed', retry_at=now() WHERE team_id=? AND source_item_id=(SELECT source_item_id FROM remember_headings ORDER BY source_item_id LIMIT 1)`)
	team, id := uuid.New(), uuid.New()
	require.NoError(t, access.NewTeamRepository(f.admin, f.rls).Create(t.Context(), &domain.Team{ID: team, Name: "inaccessible-" + team.String()}))
	require.NoError(t, access.NewCredentialRepository(f.admin, f.rls, nil).CreateCredential(t.Context(), &domain.Credential{ID: id, TeamID: team, Name: "denied", Role: "member", KeyHash: id.String(), KeyPrefix: strings.ReplaceAll(id.String(), "-", "")[:24], KeySuffix: "test", Scopes: []string{"read", "write"}}))
	other := rememberProcessorActorContext(t, t.Context(), f.admin, f.rls, team, id)
	for i := range 5 {
		_, err := f.service.Remember(other, headingRequest(fmt.Sprintf("Denied %d", i), domain.MemorySpacePrivate))
		require.NoError(t, err)
	}
	require.NoError(t, f.rls.WithSystemTx(t.Context(), f.admin, func(tx *gorm.DB) error {
		if err := tx.Exec("UPDATE remember_headings SET status='failed',retry_at=now()-interval '1 hour' WHERE team_id=?", team).Error; err != nil {
			return err
		}
		return tx.Exec("UPDATE actor_identities SET active=false WHERE id=?", id).Error
	}))
	n, err = f.worker.Run(t.Context())
	require.NoError(t, err)
	require.Zero(t, n)
	n, err = f.worker.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Zero(t, f.provider.calls)
	require.EqualValues(t, 88, f.count(t, "recall_heading_vectors"))
	n, err = f.worker.Run(t.Context())
	require.NoError(t, err)
	require.Zero(t, n)
}

func headingSparseShortlist(t *testing.T) {
	f := newHeadingFixture(t)
	// Give the ordinary list more now-covered near neighbors than the scan depth.
	for i := range 32 {
		req := headingRequest(fmt.Sprintf("Heading %d", i), domain.MemorySpaceTeamShared)
		req.Evidence[0].Content = fmt.Sprintf("Heading %d\nStorage moved %d.\nVersion shipped %d.", i, i, i)
		_, err := f.service.Remember(f.ctx, req)
		require.NoError(t, err)
	}
	_, c, in := f.sharedSearch(t)
	require.EqualValues(t, 64, f.count(t, "recall_heading_vectors"))
	// A single query expansion must not materialize all 64 headings.
	rec := pgplan.NewRecorder()
	require.NoError(t, f.rls.WithTeamTx(f.ctx, f.app.Session(&gorm.Session{Logger: rec}), in.TeamID, func(tx *gorm.DB) error {
		pgplan.Configure(t, tx, false, "force_custom_plan")
		var id string
		require.NoError(t, tx.Raw("SELECT fragment_id FROM recall_heading_vectors WHERE team_id=? LIMIT 1", in.TeamID).Row().Scan(&id))
		hits, err := recallpg.ScoreExpandedSourcesForTest(f.ctx, tx, in, c, []string{id})
		require.NoError(t, err)
		require.Len(t, hits, 1)
		require.Equal(t, id, hits[0].SourceID)
		require.NotEmpty(t, hits[0].HeadingVersion)
		stmt := rec.One(t, "scored AS MATERIALIZED")
		require.Contains(t, stmt.SQL, "v.fragment_id = ANY(")
		plan := pgplan.Explain(t, tx, stmt, 1)[0]
		pgplan.Log(t, "heading_expansion", plan)
		require.Contains(t, string(plan.Plan), "recall_heading_vectors")
		return nil
	}))
	c.CandidateLimit = 10
	in.QueryEmbedding[0] = 1
	for _, strategy := range []string{"vector_hnsw", "halfvec_hnsw", "binary_hnsw"} {
		c.IndexStrategy = strategy
		f.createANNIndexes(t, c)
		require.NoError(t, f.app.Connection(func(db *gorm.DB) error {
			require.NoError(t, db.Exec("SET enable_sort=off; SET enable_seqscan=off; SET hnsw.max_scan_tuples=1").Error)
			defer func() {
				require.NoError(t, db.Exec("RESET enable_sort; RESET enable_seqscan; RESET hnsw.max_scan_tuples").Error)
			}()
			repo := recallpg.NewStore(db, f.rls, searchpg.NewStore(db, f.rls), recallpg.LoadRecallEvidenceConflictRecords)
			for _, direction := range []float32{1, -1} {
				in.QueryEmbedding[0] = direction
				batch, err := repo.ReadEvidenceCandidates(f.ctx, in, c, 10)
				require.NoError(t, err)
				require.Len(t, batch.VectorHits, 10)
				seen := map[string]bool{}
				for _, h := range batch.VectorHits {
					require.False(t, seen[h.SourceID])
					seen[h.SourceID] = true
					require.Zero(t, h.Distance)
					require.Equal(t, direction < 0, h.HeadingVersion != "")
				}
			}
			return nil
		}))
	}
}

type headingDecisionProvider struct {
	mode               string
	mutate             func() error
	ranks, assessments int
}

func (p *headingDecisionProvider) DecisionRuntimeConfig(context.Context) (domain.DecisionRuntimeConfig, error) {
	return domain.DecisionRuntimeConfig{Revision: "heading-test", Effective: domain.DecisionTasks{RecallReranking: true}, LastVerifiedAt: time.Now().UTC(), Provider: domain.DecisionProviderStatus{Configured: true, Provider: "openai", Model: "fixture", MaxInputTokens: 16000, MaxQuestionInputTokens: 16000}}, nil
}
func (p *headingDecisionProvider) Decide(ctx context.Context, req modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
	if err := modelprovider.NotifyAdmission(ctx); err != nil {
		return modelprovider.DecisionResult{}, err
	}
	result := modelprovider.DecisionResult{Answers: map[string]modelprovider.DecisionAnswer{}}
	switch req.Workload {
	case "recall_reranking":
		p.ranks++
		if p.ranks == 1 && p.mutate != nil {
			if err := p.mutate(); err != nil {
				return result, err
			}
		}
		for _, group := range req.Groups {
			q := group.Questions[0]
			prob := map[string]float64{}
			for i := range q.Levels {
				prob[strconv.Itoa(i)] = 0
			}
			prob["0"] = 1
			score, confidence := 0.0, 1.0
			result.Answers[q.Name] = modelprovider.DecisionAnswer{Type: q.Type, Score: &score, Confidence: &confidence, Probabilities: prob}
		}
	case "recall_evidence_assessment":
		p.assessments++
		group := req.Groups[0]
		q := group.Questions[0]
		choice := "sufficient"
		if p.assessments == 1 && p.mode == "hop_expansion" {
			raw, err := json.Marshal(group.Input)
			if err != nil {
				return result, err
			}
			var packet struct {
				Items []struct{ Clues []struct{ ID, Text string } }
			}
			if err = json.Unmarshal(raw, &packet); err != nil {
				return result, err
			}
			for _, item := range packet.Items {
				for _, o := range item.Clues {
					if o.Text == "Arin Tan" {
						choice = o.ID
						break
					}
				}
			}
		}
		prob := map[string]float64{}
		for _, o := range q.Choices {
			prob[o.Value] = 0
		}
		prob[choice] = 1
		confidence := 1.0
		result.Answers[q.Name] = modelprovider.DecisionAnswer{Type: modelprovider.DecisionChoice, Choice: choice, Confidence: &confidence, Probabilities: prob}
	default:
		return result, errors.New("unexpected Decision workload")
	}
	return result, nil
}

func headingDecisionRead(t *testing.T, mode string) {
	f := newHeadingFixture(t)
	req := headingRequest("Atlas", domain.MemorySpaceTeamShared)
	req.Evidence[0].Content = "Atlas\ncitrine project Arin Tan\nVersion eight shipped."
	saved, err := f.service.Remember(f.ctx, req)
	require.NoError(t, err)
	repo, c, in := f.sharedSearch(t)
	actor := f.actor
	for _, space := range actor.AllowedSpaces {
		if space.Kind == domain.MemorySpaceTeamShared {
			actor.AllowedSpaces = []domain.MemorySpaceAccess{space}
		}
	}
	ctx := requestctx.WithAuthenticationVerified(requestctx.WithActor(t.Context(), actor))
	ctx = requestctx.WithRecallReadAuthority(ctx, func(ctx context.Context) (requestctx.Actor, error) {
		key, err := access.NewCredentialRepository(f.app, f.rls, nil).GetByIDForTeam(ctx, actor.TeamID, *actor.CredentialID)
		if err != nil {
			return requestctx.Actor{}, err
		}
		if key == nil || key.RevokedAt != nil {
			return requestctx.Actor{}, requestctx.ErrRecallReadDenied
		}
		live := actor
		live.Grants = key.EffectiveMemoryGrants
		live.AllowedSpaces = key.MemorySpaces()
		return live, nil
	})
	require.NoError(t, requestctx.RecheckRecallRead(ctx, actor.AllowedSpaces[0]))
	original, err := repo.ReadEvidenceCandidates(ctx, in, c, 3)
	require.NoError(t, err)
	require.NotEmpty(t, original.VectorHits[0].HeadingVersion)
	p := &headingDecisionProvider{mode: mode}
	if mode != "hop_expansion" {
		p.mutate = func() error {
			if mode == "grant_revoked" {
				_, err := access.NewCredentialRepository(f.admin, f.rls, nil).RevokeForTeam(t.Context(), actor.TeamID, *actor.CredentialID)
				return err
			}
			return f.rls.WithSystemTx(t.Context(), f.admin, func(tx *gorm.DB) error {
				return tx.Exec("DELETE FROM recall_heading_vectors WHERE team_id=?", actor.TeamID).Error
			})
		}
	}
	deps := recall.RecallDependencies{Search: repo, Provider: f.embed, Decisions: p, DecisionSettings: p, ExpansionEnabled: true}
	if mode != "rerank_stale" {
		deps.Hop = recall.HopConfig{ReadEnabled: func(context.Context) (bool, error) { return true, nil }, Timeout: 30 * time.Second}
	}

	query := recall.RecallRequest{Query: "citrine project", Limit: 3}
	result, err := recall.NewRecallService(deps).Recall(ctx, query)
	require.Positive(t, p.ranks)
	if mode == "grant_revoked" {
		require.ErrorIs(t, err, requestctx.ErrRecallReadRecheck)
		require.Nil(t, result)
		return
	}
	require.NoError(t, err)
	require.NotEmpty(t, result.Results)
	require.LessOrEqual(t, len(result.Results), 3)
	ids := func(r *recall.RecallResult) []string {
		var ids []string
		for _, hit := range r.Results {
			ids = append(ids, hit.EvidenceID)
		}
		return ids
	}
	require.Contains(t, ids(result), saved.Evidence[1].EvidenceID)
	if mode == "hop_expansion" {
		require.Positive(t, p.assessments)
		require.LessOrEqual(t, p.assessments, 3)
		return
	}
	require.Equal(t, 1, p.ranks)
	require.Zero(t, f.count(t, "recall_heading_vectors"))
	require.NotEmpty(t, result.Degradations)
	ordinary, err := recall.NewRecallService(recall.RecallDependencies{Search: repo, Provider: f.embed, ExpansionEnabled: true}).Recall(ctx, query)
	require.NoError(t, err)
	require.Equal(t, ids(ordinary), ids(result))
}

func headingTimeouts(t *testing.T) {
	f := newHeadingFixture(t)
	_, err := f.service.Remember(f.ctx, headingRequest("Atlas", domain.MemorySpacePrivate))
	require.NoError(t, err)
	f.historical(t)
	for n := range 5 {
		if n > 0 {
			f.exec(t, "UPDATE remember_headings SET retry_at=now() WHERE team_id=?")
		}
		ctx, cancel := context.WithCancel(t.Context())
		_, _, err = f.worker.Repository.WithHeadingPass(ctx, f.provider.ModelName(), func(ctx context.Context, w knowledge.HeadingWork, item knowledge.HeadingItem) error {
			require.Equal(t, n+1, item.Attempts)
			require.NoError(t, w.Record(ctx, knowledge.HeadingUsage{Embeddings: 1, Unknown: 1}))
			cancel()
			return context.DeadlineExceeded
		})
		cancel()
		require.ErrorIs(t, err, context.Canceled)
		count, err := f.worker.Run(t.Context())
		require.NoError(t, err)
		require.Zero(t, count)
	}
	require.NoError(t, f.rls.WithSystemTx(t.Context(), f.app, func(tx *gorm.DB) error {
		var exhausted bool
		err := tx.Raw(`SELECT attempts=5 AND status='failed' AND retry_at IS NULL AND reason='timeout_usage_unknown'
 AND unknown_usage=5 AND embedding_batches=5 FROM remember_headings CROSS JOIN heading_maintenance WHERE team_id=?`, f.actor.TeamID).Row().Scan(&exhausted)
		require.True(t, exhausted)
		return err
	}))
}

// Exercise the same bootstrap SQL as the Docker launcher on an actual migrated
// restore. A broken ordinary index must never cause early provider traffic.
func headingGuardLoss(t *testing.T) {
	f := newHeadingFixture(t)
	_, err := f.service.Remember(f.ctx, headingRequest("Atlas", domain.MemorySpaceTeamShared))
	require.NoError(t, err)
	f.historical(t)
	f.embed.inputs = nil
	require.NoError(t, f.admin.Exec(strings.ReplaceAll(evalharness.HeadingGuardSQL, "eval_runtime", rememberProcessorIntegrationRole)).Error)
	db, err := f.admin.DB()
	require.NoError(t, err)
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	_, err = conn.ExecContext(t.Context(), "SELECT pg_advisory_lock(hashtext('dense-mem.search-reconciliation')),pg_advisory_lock(hashtext('dense-mem.heading.v1'))")
	require.NoError(t, err)
	f.exec(t, "DELETE FROM search_documents WHERE team_id=? AND source_kind='evidence'")
	repair := search.NewSearchReconciliationService(search.SearchReconciliationDependencies{Repository: searchpg.NewStore(f.app, f.rls), Projection: knowledgepg.NewStore(f.app, f.rls), Executor: semanticwrite.NewProviderExecutor(f.embed)})
	first, err := repair.Run(t.Context())
	require.NoError(t, err)
	require.True(t, first.Skipped)
	_, err = f.worker.Run(t.Context())
	require.NoError(t, err)
	var guardPID int
	require.NoError(t, conn.QueryRowContext(t.Context(), "SELECT pg_backend_pid()").Scan(&guardPID))
	require.NoError(t, storage.DiscardAdvisoryLockConnection(conn))
	// A local close can return before PostgreSQL releases the session locks.
	// Until then the workers skip the reservation instead of exercising the triggers.
	require.Eventually(t, func() bool {
		var released bool
		return db.QueryRowContext(t.Context(), "SELECT NOT EXISTS (SELECT FROM pg_locks WHERE pid=$1 AND locktype='advisory' AND granted)", guardPID).Scan(&released) == nil && released
	}, 5*time.Second, 20*time.Millisecond)
	_, err = repair.Run(t.Context())
	require.Error(t, err)
	_, err = f.worker.Run(t.Context())
	require.Error(t, err)
	require.Empty(t, f.embed.inputs)
	require.Zero(t, f.provider.calls)
}

func headingStartupToFreeze(t *testing.T, openings []string, titles, generated int) {
	f := newHeadingFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for i, title := range openings {
		req := headingRequest(title, domain.MemorySpaceTeamShared)
		req.Evidence[0].Content = fmt.Sprintf("%s\nStorage moved %d.\nVersion shipped %d.", title, i, i)
		_, err := f.service.Remember(f.ctx, req)
		require.NoError(t, err)
	}
	f.historical(t)
	f.embed.inputs = nil
	db, err := f.admin.DB()
	require.NoError(t, err)
	var progress bytes.Buffer
	n := evalharness.Native{DB: db, Client: &evalharness.HTTPClient{Capture: &evalharness.Capture{
		RunID: "heading-readiness", Logger: slog.New(slog.NewJSONHandler(&progress, nil)),
	}}}
	require.NoError(t, db.QueryRowContext(ctx, "SELECT team_id,owner_profile_id,space_id,space_generation FROM remember_submitted_items WHERE team_id=$1 LIMIT 1", f.actor.TeamID).Scan(&n.Scope.TeamID, &n.Scope.OwnerID, &n.Scope.SpaceID, &n.Scope.Generation))
	ordinary, err := n.SearchFingerprint(ctx)
	require.NoError(t, err)
	// Use a separate restricted login, including FORCE RLS on tables it owns.
	dsn, err := url.Parse(f.admin.Dialector.(*pgdriver.Dialector).Config.DSN)
	require.NoError(t, err)
	password := uuid.NewString()
	_, err = db.ExecContext(ctx, "CREATE ROLE eval_runtime LOGIN NOSUPERUSER NOBYPASSRLS PASSWORD '"+password+"' IN ROLE "+rememberProcessorIntegrationRole)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, f.admin.Exec("DROP EVENT TRIGGER IF EXISTS eval_heading_install; DROP SCHEMA IF EXISTS eval_guard CASCADE; REASSIGN OWNED BY eval_runtime TO CURRENT_USER; DROP OWNED BY eval_runtime; DROP ROLE eval_runtime").Error)
	})
	for _, table := range []string{"remember_headings", "recall_heading_vectors", "remember_submitted_items", "search_documents", "evidence_fragments"} {
		require.NoError(t, f.admin.Exec("ALTER TABLE "+table+" OWNER TO eval_runtime").Error)
	}
	require.NoError(t, f.admin.Exec("UPDATE heading_maintenance SET scans=21,inspected=45,assessments=12,embedding_batches=14,retries=7,input_tokens=123,output_tokens=9,unknown_usage=8,discovered=true").Error)
	require.NoError(t, f.admin.Exec(evalharness.HeadingGuardSQL).Error)
	dsn.User = url.UserPassword("eval_runtime", password)
	runtime, err := gorm.Open(pgdriver.Open(dsn.String()), &gorm.Config{})
	require.NoError(t, err)
	pool, err := runtime.DB()
	require.NoError(t, err)
	defer pool.Close()
	f.worker.Repository = knowledgepg.NewStore(runtime, f.rls)
	guard, err := db.Conn(ctx)
	require.NoError(t, err)
	defer guard.Close()
	_, err = guard.ExecContext(ctx, "SET application_name='heading_seed_guard'; SELECT pg_advisory_lock(hashtext('dense-mem.search-reconciliation')); SELECT pg_advisory_lock(hashtext('dense-mem.heading.v1'))")
	require.NoError(t, err)
	wrong := n
	wrong.Scope.Generation++
	_, _, err = wrong.PrepareHeadingsForTest(ctx)
	require.ErrorContains(t, err, "identity or isolation")
	_, err = f.worker.Run(ctx)
	require.NoError(t, err)
	require.Zero(t, f.provider.calls)
	require.Empty(t, f.embed.inputs)
	type receipt struct {
		lock        *sql.Conn
		measurement *evalharness.HeadingMeasurement
		err         error
	}
	result := make(chan receipt, 1)
	go func() {
		lock, m, err := n.PrepareHeadingsForTest(ctx)
		result <- receipt{lock, m, err}
	}()
	require.Eventually(t, func() bool {
		var open bool
		return db.QueryRowContext(ctx, "SELECT NOT EXISTS(SELECT FROM pg_trigger WHERE tgname='heading_admission')").Scan(&open) == nil && open
	}, 5*time.Second, 20*time.Millisecond)
	f.provider.beforeDecision = func(call int) {
		if call != 2 {
			return
		}
		require.EqualValues(t, 2, f.count(t, "recall_heading_vectors"))
		repo, contract, input := f.sharedSearch(t)
		hits, err := repo.ReadEvidenceCandidates(f.ctx, input, contract, 6)
		require.NoError(t, err)
		require.Len(t, hits.VectorHits, 6)
		contextual := 0
		for _, hit := range hits.VectorHits {
			if hit.HeadingVersion != "" {
				contextual++
			}
		}
		require.Equal(t, 2, contextual)
		require.Empty(t, result, "scoring must remain blocked until both items publish")
	}
	count, err := f.worker.Run(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, count)
	r := <-result
	require.NoError(t, r.err)

	require.Contains(t, progress.String(), `"msg":"eval_heading_progress"`)
	require.Contains(t, progress.String(), `"inspected":2`)
	require.Contains(t, progress.String(), `"ready":true`)
	require.EqualValues(t, 1, r.measurement.Scans)
	require.EqualValues(t, 2, r.measurement.Inspected)
	require.EqualValues(t, 2, r.measurement.Assessments)
	require.EqualValues(t, 2, r.measurement.Batches)
	require.Zero(t, r.measurement.Retries)
	require.Zero(t, r.measurement.InputTokens)
	require.Zero(t, r.measurement.OutputTokens)
	require.Equal(t, 4, r.measurement.Vectors)
	require.Equal(t, titles, r.measurement.Titles)
	require.Equal(t, generated, r.measurement.Generated)
	after, err := n.SearchFingerprint(ctx)
	require.NoError(t, err)
	require.Equal(t, ordinary, after)
	again, err := evalharness.MeasureFrozenHeadings(ctx, r.lock)
	require.NoError(t, err)
	require.Equal(t, r.measurement, again)
	require.NoError(t, storage.DiscardAdvisoryLockConnection(r.lock))
	// Restore the startup guard and verify twice. Neither verification
	// may clear discovery, change counters or admit a maintenance pass.
	require.NoError(t, f.admin.Exec("DROP SCHEMA eval_guard CASCADE").Error)
	require.NoError(t, f.admin.Exec(evalharness.HeadingGuardSQL).Error)
	for i := range 3 {
		session, err := db.Conn(ctx)
		require.NoError(t, err)
		_, err = session.ExecContext(ctx, "SET application_name='heading_seed_guard'; SELECT pg_advisory_lock(hashtext('dense-mem.heading.v1'))")
		require.NoError(t, err)
		proof := again.Proof()
		if i == 2 {
			proof.Digest = strings.Repeat("0", 64)
		}
		locked, m, err := n.VerifyHeadingsForTest(ctx, proof)
		require.NoError(t, storage.DiscardAdvisoryLockConnection(session))
		if i == 2 {
			require.ErrorContains(t, err, "differ from pinned seed proof")
			require.Nil(t, locked)
			break
		}
		require.NoError(t, err)
		require.Equal(t, again, m)
		count, err := f.worker.Run(ctx)
		require.NoError(t, err)
		require.Zero(t, count)
		require.Equal(t, 2, f.provider.calls)
		require.NoError(t, storage.DiscardAdvisoryLockConnection(locked))
	}
}

func headingTerminalBeforeDiscovery(t *testing.T) {
	f := newHeadingFixture(t)
	_, err := f.service.Remember(f.ctx, headingRequest("Atlas", domain.MemorySpaceTeamShared))
	require.NoError(t, err)
	db, err := f.admin.DB()
	require.NoError(t, err)
	n := evalharness.Native{DB: db}
	check := func(want string) {
		t.Helper()
		pending, reason, err := n.HeadingReadinessForTest(t.Context())
		require.NoError(t, err)
		require.Positive(t, pending)
		require.Equal(t, want, reason)
	}
	f.exec(t, "DELETE FROM recall_heading_vectors WHERE team_id=?")
	f.exec(t, "UPDATE remember_headings SET kind='undecided',heading='',model='',status='failed',attempts=4,retry_at=now()-interval '1 minute',reason='assessment_failed' WHERE team_id=?")
	check("")
	f.provider.beforeDecision = func(int) { check("") }
	count, err := f.worker.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.Equal(t, 1, f.provider.calls)
	require.EqualValues(t, 2, f.count(t, "recall_heading_vectors"))
	require.NoError(t, f.admin.Exec("UPDATE heading_maintenance SET discovered=false,started_at=now(),backend=pg_backend_pid()").Error)
	f.exec(t, "DELETE FROM recall_heading_vectors WHERE team_id=?")
	f.exec(t, "UPDATE remember_headings SET kind='undecided',heading='',model='',status='failed',vector_count=0,attempts=4,retry_at=now()-interval '1 minute',reason='assessment_failed' WHERE team_id=?")
	f.provider.invalidHeading = true
	count, err = f.worker.Run(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.Equal(t, 4, f.provider.calls, "all three invalid replies consumed within the final reservation")
	require.Zero(t, f.count(t, "recall_heading_vectors"))
	require.NoError(t, f.admin.Exec("UPDATE heading_maintenance SET discovered=false").Error)
	check("assessment_failed")
	_, err = f.service.Remember(f.ctx, headingRequest("Later failure", domain.MemorySpaceTeamShared))
	require.NoError(t, err)
	f.exec(t, "UPDATE remember_headings SET status='excluded',reason='source_unavailable',checked_at=clock_timestamp() WHERE team_id=? AND heading='Later failure'")
	require.EqualValues(t, 2, f.count(t, "remember_headings"))
	var progress bytes.Buffer
	n.Client = &evalharness.HTTPClient{Capture: &evalharness.Capture{RunID: "terminal", Logger: slog.New(slog.NewJSONHandler(&progress, nil))}}
	n.StopRuntime = func(context.Context, bool) error { return errors.New("unexpected successful freeze") }
	poll, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	require.ErrorContains(t, n.FinishFreshHeadingsForTest(poll, t.TempDir()), "heading maintenance stopped: assessment_failed")
	require.Contains(t, progress.String(), `"failure_reason":"assessment_failed"`)
	require.Contains(t, progress.String(), `"ready":false`)
	f.exec(t, "UPDATE remember_headings SET status='ready',reason='' WHERE team_id=? AND heading='Later failure'")
	f.exec(t, "UPDATE remember_headings SET attempts=1,reason='credit_balance_exhausted' WHERE team_id=? AND status='failed'")
	check("credit_balance_exhausted")
	f.exec(t, "UPDATE remember_headings SET retry_at=now()+interval '1 minute' WHERE team_id=?")
	check("")
	lease, err := db.Conn(t.Context())
	require.NoError(t, err)
	defer lease.Close()
	_, err = lease.ExecContext(t.Context(), `SELECT pg_advisory_lock(hashtext('dense-mem.heading.v1'));
 UPDATE heading_maintenance SET backend=pg_backend_pid(),started_at=clock_timestamp(),discovered=false`)
	require.NoError(t, err)
	f.exec(t, "UPDATE remember_headings SET attempts=5,reason='worker_interrupted',retry_at=NULL,checked_at=now()-interval '1 hour' WHERE team_id=? AND status='failed'")
	check("worker_interrupted")
	f.exec(t, "UPDATE remember_headings SET checked_at=clock_timestamp() WHERE team_id=? AND status='failed'")
	check("")
	// A stale backend ID without the owning advisory lock is terminal too.
	_, err = lease.ExecContext(t.Context(), "SELECT pg_advisory_unlock(hashtext('dense-mem.heading.v1'))")
	require.NoError(t, err)
	check("worker_interrupted")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = n.HeadingReadinessForTest(canceled)
	require.ErrorIs(t, err, context.Canceled)
	f.exec(t, "UPDATE remember_headings SET policy_version='old' WHERE team_id=?")
	check("")
	f.exec(t, "UPDATE remember_headings SET policy_version='remember.heading.v1',status='excluded',reason='source_unavailable' WHERE team_id=?")
	check("source_unavailable")
}

func headingLinkDrift(t *testing.T, f *headingFixture, lock *sql.Conn, before *evalharness.HeadingMeasurement) {
	t.Helper()
	ctx := t.Context()
	admin, err := f.admin.DB()
	require.NoError(t, err)
	writer, err := admin.Conn(ctx)
	require.NoError(t, err)
	defer writer.Close()
	exec := func(q string) {
		t.Helper()
		_, err := writer.ExecContext(ctx, q)
		require.NoError(t, err)
	}
	exec("CREATE TEMP TABLE saved_links AS SELECT * FROM recall_heading_vectors")
	defer exec("DROP TABLE saved_links")
	for _, tc := range []struct{ change, reason string }{
		{"UPDATE recall_heading_vectors SET search_index_generation_id=gen_random_uuid()", "stale or missing"},
		{"DELETE FROM recall_heading_vectors WHERE occurrence_id=(SELECT occurrence_id FROM saved_links LIMIT 1)", "stale or missing"},
		{`INSERT INTO recall_heading_vectors
 SELECT h.team_id,h.source_item_id,h.owner_profile_id,h.space_id,h.space_generation,h.decision_id,
 p.partition_index,p.occurrence_id,o.canonical_fragment_id,v.document_version,v.document_hash,v.input_hash,
 v.embedding_contract_id,v.embedding_dimensions,v.search_index_generation_id,v.embedding
 FROM remember_headings h JOIN remember_item_partitions p USING(team_id,source_item_id)
 JOIN evidence_occurrences o USING(team_id,occurrence_id) CROSS JOIN saved_links v
 WHERE h.status='skipped' AND p.partition_index=1 LIMIT 1`, "heading"},
		{"UPDATE recall_heading_vectors SET embedding=embedding+embedding", "frozen heading membership changed"},
	} {
		exec(tc.change)
		require.ErrorContains(t, before.VerifyFrozenForTest(ctx, lock), tc.reason)
		exec("DELETE FROM recall_heading_vectors; INSERT INTO recall_heading_vectors SELECT * FROM saved_links")
		require.NoError(t, before.VerifyFrozenForTest(ctx, lock))
	}
}
