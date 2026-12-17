//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/embedding"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/recall"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type heldQuery struct {
	started, release chan struct{}
	model            string
}

func (p heldQuery) ModelName() string { return p.model }
func (heldQuery) Dimensions() int     { return 3 }
func (heldQuery) IsAvailable() bool   { return true }
func (p heldQuery) Embed(ctx context.Context, _ string) ([]float32, string, error) {
	close(p.started)
	select {
	case <-ctx.Done():
		return nil, "", ctx.Err()
	case <-p.release:
		return []float32{1, 0, 0}, p.model, nil
	}
}
func (heldQuery) EmbedBatch(context.Context, []string) ([][]float32, string, error) {
	panic("unexpected batch")
}

type failingHeldQuery struct{ heldQuery }

func (p failingHeldQuery) Embed(ctx context.Context, query string) ([]float32, string, error) {
	if _, _, err := p.heldQuery.Embed(ctx, query); err != nil {
		return nil, "", err
	}
	return nil, "", context.DeadlineExceeded
}

type observedLexicalStore struct {
	*Store
	finished chan struct{}
}

func (r observedLexicalStore) ReadLexicalCandidates(ctx context.Context, in RecallEvidenceInput, c *ActiveSearchContract, n int) (*rc.LexicalCandidates, error) {
	result, err := r.Store.ReadLexicalCandidates(ctx, in, c, n)
	close(r.finished)
	return result, err
}

// Keep the synthetic provider open while the real scoped PostgreSQL read runs.
type timedLexicalStore struct {
	observedLexicalStore
	started <-chan struct{}
}

func (r timedLexicalStore) ReadLexicalCandidates(ctx context.Context, in RecallEvidenceInput, c *ActiveSearchContract, n int) (*rc.LexicalCandidates, error) {
	select {
	case <-r.started:
		return r.observedLexicalStore.ReadLexicalCandidates(ctx, in, c, n)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func testScopedLexicalOverlap(t *testing.T) {
	t.Run("rare_name_displacement", func(t *testing.T) {
		f := newRecallOntologyFixture(t)
		ctx := f.actor(0, "member")
		rare := f.evidence(t, 0, "Elara Voss worked here.", nil)
		require.NoError(t, f.rls.WithSystemTx(ctx, f.admin, func(tx *gorm.DB) error {
			return tx.Exec("UPDATE search_documents SET search_state='failed', embedding_error='fixture timeout' WHERE team_id=?::uuid AND source_id=?::uuid", f.team, rare.ID).Error
		}))
		for range 25 {
			f.evidence(t, 0, "Another vector candidate.", nil)
		}
		in := RecallEvidenceInput{TeamID: f.team, SpaceID: f.space, SpaceKind: "team_shared", Query: "Elara Voss biography", QueryEmbedding: []float32{1, 0, 0}, Limit: 10,
			TextPlan: rc.TextPlan{Terms: []string{"elara", "voss", "biography"}, Pairs: []string{"elara voss"}, Phrases: []string{"elara voss"}}}
		run := func() []string {
			result, err := f.search.RecallEvidence(ctx, in)
			require.NoError(t, err)
			var ids []string
			for _, item := range result.Results {
				ids = append(ids, item.EvidenceID)
			}
			return ids
		}
		reduced := run()
		require.Len(t, reduced, 10)
		require.NotContains(t, reduced, rare.ID)
		in.FullRelaxedVote = true
		require.Contains(t, run(), rare.ID)
		in.FullRelaxedVote = false
		in.QueryEmbedding = nil
		require.Equal(t, []string{rare.ID}, run())
	})

	f := newRecallOntologyFixture(t)
	ctx, cancel := context.WithTimeout(f.actor(0, "member"), 60*time.Second)
	defer cancel()
	contract, err := f.search.GetActiveSearchContract(ctx)
	require.NoError(t, err)
	strict := f.evidence(t, 1, "Where was Ada Lovelace born in 1815?", nil)
	peer := f.evidence(t, 0, "Ada Lovelace lived in London in 1815.", nil)
	f.evidence(t, 2, "Ada Lovelace worked on mathematics in 1843.", nil)
	input := RecallEvidenceInput{TeamID: f.team, SpaceID: f.space, SpaceKind: "team_shared", Query: "Where was Ada Lovelace born in 1815?", Limit: 10,
		TextPlan: rc.TextPlan{Terms: []string{"ada", "lovelace", "1815"}, Pairs: []string{"ada lovelace"}, Phrases: []string{"ada lovelace"}, Required: []string{"1815"}}}
	store := f.search.recall
	foreign := createLedgerTeam(t, f.admin, f.rls, "lexical foreign")
	owner := createLedgerProfile(t, f.admin, f.rls, foreign, "lexical foreign owner")
	foreignID := addExpansionDocument(t, t.Context(), f, foreign, owner, "", 0, "Foreign Ada Lovelace in 1815.")
	for i, cred := range f.credentials[:2] {
		space := domain.MemorySpaceAccess{ID: cred.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: cred.MemorySpaceGeneration}
		actor, ok := requestctx.ActorFromContext(f.actor(i, "member"))
		require.True(t, ok)
		actor.AllowedSpaces = []domain.MemorySpaceAccess{space}
		scoped := requestctx.WithActor(ctx, actor)
		id := addExpansionDocument(t, scoped, f, f.team, f.owners[i], space.ID.String(), space.Generation, "Private Ada Lovelace in 1815.")
		private := input
		private.SpaceKind = "private"
		private.SpaceID = space.ID.String()
		hits, err := store.ReadLexicalCandidates(scoped, private, contract, 60)
		require.NoError(t, err)
		require.Zero(t, hits.Strict)
		require.Len(t, hits.Hits, 1)
		require.Equal(t, id, hits.Hits[0].SourceID)
		private.PreparedText = hits
		private.PreparedContract = contract
		result, err := f.search.RecallEvidence(scoped, private)
		require.NoError(t, err)
		require.Len(t, result.Results, 1)
		require.Equal(t, id, result.Results[0].EvidenceID)
		require.InDelta(t, 1.0/61, result.Results[0].Score, 1e-12)
		other := f.actor(1-i, "member")
		shared := input
		shared.PreparedText = hits
		shared.PreparedContract = contract
		refreshed, err := f.search.RecallEvidence(other, shared)
		require.NoError(t, err)
		require.Len(t, refreshed.Results, 2)
		require.Equal(t, strict.ID, refreshed.Results[0].EvidenceID)
		require.Equal(t, peer.ID, refreshed.Results[1].EvidenceID)
	}
	t.Run("matched_exclusions", func(t *testing.T) {
		type serialSearch struct{ rc.SearchRepository }
		var plan rc.TextPlan
		run := func(search rc.SearchRepository, overlap bool, known ...string) []string {
			var logs bytes.Buffer
			protector := observability.NewCredentialProtector()
			logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &logs)
			embed := heldQuery{make(chan struct{}), make(chan struct{}), contract.EmbeddingModel}
			close(embed.release)
			service := recall.NewRecallService(recall.RecallDependencies{Search: search, Provider: embed, Logger: logger, DiagnosticProtector: protector})
			result, err := service.Recall(ctx, recall.RecallRequest{Query: input.Query, Limit: 10, KnownEvidenceIDs: known})
			require.NoError(t, err)
			var ids []string
			for _, h := range result.Results {
				ids = append(ids, h.EvidenceID)
			}
			require.Equal(t, overlap, bytes.Contains(logs.Bytes(), []byte(`"msg":"recall_overlap"`)))
			found := false
			var body bytes.Buffer
			for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
				var event struct {
					Msg      string
					Skip     *bool                             `json:"skip_refinement"`
					Chunk    observability.DiagnosticBodyChunk `json:"payload_chunk"`
					Overlap  bool
					Returned int
				}
				require.NoError(t, json.Unmarshal(line, &event))
				if event.Msg == "recall_ranked_candidates" {
					require.Equal(t, "captured", event.Chunk.State)
					body.WriteString(event.Chunk.Body)
				}
				if event.Msg != "recall_ranking" {
					continue
				}
				found = true
				require.NotNil(t, event.Skip)
				require.False(t, *event.Skip)
				require.Equal(t, overlap, event.Overlap)
				require.Equal(t, len(ids), event.Returned)
			}
			require.True(t, found)
			var packet recall.RankingPacket
			require.NoError(t, json.Unmarshal(body.Bytes(), &packet))
			require.Equal(t, ids, packet.Selected)
			require.NotContains(t, body.String(), foreignID)
			require.Equal(t, 60, packet.CandidateLimit)
			if len(packet.Vector) > 0 {
				require.Equal(t, recall.RelaxedTextWeight, packet.RelaxedWeight)
			} else {
				require.Equal(t, 1.0, packet.RelaxedWeight)
			}
			require.NotEmpty(t, packet.Plan.Terms)
			if plan.Terms == nil {
				plan = packet.Plan
			}
			require.Equal(t, plan, packet.Plan)
			return ids
		}
		concurrent := run(store, true)
		require.Equal(t, concurrent, run(serialSearch{store}, false))
		require.Contains(t, concurrent, strict.ID)
		unseen := run(store, false, strict.ID)
		require.Equal(t, unseen, run(serialSearch{store}, false, strict.ID))
		require.NotContains(t, unseen, strict.ID)
		require.Contains(t, unseen, peer.ID)
	})
	t.Run("measured_provider_sql_overlap", func(t *testing.T) {
		type record struct {
			Message    string                            `json:"msg"`
			ID         string                            `json:"correlation_id"`
			Team       string                            `json:"team_id"`
			SQL        [][2]int64                        `json:"sql_offsets_us"`
			Omitted    int                               `json:"omitted"`
			SQLOmitted int                               `json:"sql_omitted"`
			Chunk      observability.DiagnosticBodyChunk `json:"payload_chunk"`
			Intervals  []struct {
				Stage    string `json:"stage"`
				Offset   int64  `json:"offset_us"`
				Duration int64  `json:"duration_us"`
			} `json:"intervals"`
		}
		type runResult struct {
			result  *recall.RecallResult
			ranking recall.RankingPacket
			timing  []record
			id      string
		}
		// Keep both arms on the same Search store, request, and deterministic HTTP
		// provider path. Only the per-call timing observer is toggled.
		run := func(measure bool) runResult {
			started, finished := make(chan struct{}), make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(started)
				select {
				case <-finished:
					_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0,0]}]}`))
				case <-r.Context().Done():
				case <-ctx.Done():
				}
			}))
			defer upstream.Close()
			var log bytes.Buffer
			cfg := &config.Config{AIAPIURL: upstream.URL, AIAPIKey: "synthetic-embedding-key", AIEmbeddingModel: contract.EmbeddingModel, AIEmbeddingDimensions: 3}
			protector := observability.NewCredentialProtector(cfg.AIAPIKey)
			logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &log)
			provider := embedding.NewOpenAIEmbeddingProvider(cfg, observability.DiagnosticHTTPClient(upstream.Client(), logger.ContextSlog(), protector))
			search := timedLexicalStore{observedLexicalStore{store, finished}, started}
			service := recall.NewRecallService(recall.RecallDependencies{Search: search, Provider: provider, Logger: logger, DiagnosticProtector: protector})
			out := runResult{id: uuid.NewString()}
			callCtx := correlation.WithID(ctx, out.id)
			var call *observability.MCPCall
			if measure {
				callCtx, call = observability.NewMCPObserver([]string{"recall_memory"}, nil, nil).Start(callCtx, "recall_memory", time.Now(), logger.ContextSlog())
				require.NotNil(t, call)
			}
			result, err := service.Recall(callCtx, recall.RecallRequest{Query: input.Query, Limit: input.Limit})
			require.NoError(t, err)
			if call != nil {
				call.Finish(callCtx, time.Now(), "success")
			}
			out.result = result
			require.NotContains(t, log.String(), cfg.AIAPIKey)
			var body bytes.Buffer
			chunks := 0
			for _, line := range bytes.Split(bytes.TrimSpace(log.Bytes()), []byte("\n")) {
				var event record
				require.NoError(t, json.Unmarshal(line, &event))
				switch event.Message {
				case "mcp_tool_timing", "eval_sql_intervals":
					out.timing = append(out.timing, event)
				case "recall_ranked_candidates":
					require.Equal(t, "captured", event.Chunk.State)
					require.Equal(t, chunks, event.Chunk.Index)
					chunks++
					body.WriteString(event.Chunk.Body)
				}
			}
			require.NoError(t, json.Unmarshal(body.Bytes(), &out.ranking))
			return out
		}
		control, measured := run(false), run(true)
		require.Empty(t, control.timing)
		// Both arms omit topic maintenance configuration, so optional discovery is unavailable.
		require.Equal(t, []recall.RecallDegradationResult{{
			Frontier: "topics", Optional: true, Code: "topic_unavailable", Message: "Related topics are unavailable.",
		}}, control.result.Degradations)
		require.Equal(t, control.result.Degradations, measured.result.Degradations)
		require.Equal(t, control.result.SearchStates, measured.result.SearchStates)
		require.Equal(t, control.result.RankingMethod, measured.result.RankingMethod)
		// Results include the ordered Evidence IDs and public ranks. The protected
		// packet also proves matching underlying selection and numeric scores.
		require.Equal(t, control.result.Results, measured.result.Results)
		require.Len(t, control.ranking.Scores, len(control.result.Results))
		require.Len(t, control.ranking.Selected, len(control.result.Results))
		require.Contains(t, control.ranking.Selected, strict.ID)
		require.Contains(t, control.ranking.Selected, peer.ID)
		require.NotEmpty(t, control.ranking.Vector)
		for i, item := range control.result.Results {
			require.Equal(t, control.ranking.Selected[i], item.EvidenceID)
		}
		require.Equal(t, control.ranking.Order, measured.ranking.Order)
		require.Equal(t, control.ranking.Selected, measured.ranking.Selected)
		require.Equal(t, control.ranking.Scores, measured.ranking.Scores)
		var sql [][2]int64
		var begin, end int64
		require.Len(t, measured.timing, 2)
		for _, record := range measured.timing {
			require.Equal(t, measured.id, record.ID)
			require.Equal(t, f.team, record.Team)
			require.Zero(t, record.Omitted)
			require.Zero(t, record.SQLOmitted)
			if record.Message == "eval_sql_intervals" {
				sql = record.SQL
			}
			for _, span := range record.Intervals {
				if span.Stage == "embedding_http" {
					begin, end = span.Offset, span.Offset+span.Duration
				}
			}
		}
		intersected := false
		for _, span := range sql {
			if max(begin, span[0]) < min(end, span[1]) {
				intersected = true
			}
		}
		require.True(t, intersected, "expected overlapping client SQL and HTTP intervals")
	})
	testOverlapBranchErrors(t, ctx, f, contract)
	early, err := store.ReadLexicalCandidates(ctx, input, contract, 60)
	require.NoError(t, err)
	require.Equal(t, 1, early.Strict)
	require.Len(t, early.Hits, 2)
	require.Equal(t, strict.ID, early.Hits[0].SourceID)
	require.Equal(t, peer.ID, early.Hits[1].SourceID)
	serial, err := f.search.RecallEvidence(ctx, input)
	require.NoError(t, err)
	input.PreparedText = early
	input.PreparedContract = contract
	reused, err := f.search.RecallEvidence(ctx, input)
	require.NoError(t, err)
	require.Equal(t, serial, reused)
	stale := *contract
	stale.SearchIndexGenerationID = uuid.NewString()
	input.PreparedContract = &stale
	input.PreparedText = &rc.LexicalCandidates{Hits: early.Hits[:1], Strict: 1}
	replaced, err := f.search.RecallEvidence(ctx, input)
	require.NoError(t, err)
	require.Equal(t, serial, replaced)
	vector := input
	vector.QueryEmbedding = []float32{1, 0, 0}
	vector.PreparedText, vector.PreparedContract = nil, nil
	current, err := f.search.RecallEvidence(ctx, vector)
	require.NoError(t, err)
	for _, prepared := range []*rc.LexicalCandidates{nil, input.PreparedText} {
		vector.PreparedText, vector.PreparedContract = prepared, &stale
		rotated, err := f.search.RecallEvidence(ctx, vector)
		require.NoError(t, err)
		require.Equal(t, current, rotated)
	}
	input.PreparedText = early
	stale.QueryFormatVersion++
	_, err = f.search.RecallEvidence(ctx, input)
	require.ErrorIs(t, err, knowledge.ErrSearchContractMismatch)
	input.PreparedContract = contract
	provider := heldQuery{make(chan struct{}), make(chan struct{}), contract.EmbeddingModel}
	observer := observedLexicalStore{store, make(chan struct{})}
	service := recall.NewRecallService(recall.RecallDependencies{Search: observer, Provider: provider})
	db, err := f.app.DB()
	require.NoError(t, err)
	before := db.Stats().InUse
	type outcome struct {
		result *recall.RecallResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := service.Recall(ctx, recall.RecallRequest{Query: input.Query, Limit: 10})
		done <- outcome{res, err}
	}()
	for _, ready := range []chan struct{}{provider.started, observer.finished} {
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	require.Equal(t, before, db.Stats().InUse)
	require.NoError(t, f.rls.WithSystemTx(ctx, f.admin, func(tx *gorm.DB) error {
		return tx.Exec(`UPDATE search_documents SET document_version=document_version+1 WHERE team_id=?::uuid AND source_id=?::uuid`, f.team, strict.ID).Error
	}))
	partial := input
	partial.QueryEmbedding = []float32{1, 0, 0}
	revised, err := store.ReadEvidenceCandidates(ctx, partial, contract, 60)
	require.NoError(t, err)
	require.Len(t, revised.TextHits, 2)
	require.Equal(t, 1, revised.StrictTextCount)
	require.Equal(t, strict.ID, revised.TextHits[0].SourceID)
	require.Greater(t, revised.TextHits[0].DocumentVersion, early.Hits[0].DocumentVersion)
	require.Equal(t, peer.ID, revised.TextHits[1].SourceID)
	_, err = f.knowledge.RetractEvidence(ctx, knowledge.RetractEvidenceInput{TeamID: f.team, OwnerProfileID: f.owners[0], EvidenceIDs: []string{peer.ID}, Reason: "withdraw during embedding", IdempotencyKey: uuid.NewString(), RequestHash: sha256Hex("withdraw during embedding")})
	require.NoError(t, err)
	close(provider.release)
	got := <-done
	require.NoError(t, got.err)
	require.NotEmpty(t, got.result.Results)
	for _, h := range got.result.Results {
		require.NotEqual(t, peer.ID, h.EvidenceID)
	}
	after, err := f.search.RecallEvidence(ctx, input)
	require.NoError(t, err)
	require.Len(t, after.Results, 1)
	require.Equal(t, strict.ID, after.Results[0].EvidenceID)
	fresh, err := store.ReadLexicalCandidates(ctx, input, contract, 60)
	require.NoError(t, err)
	require.Len(t, fresh.Hits, 1)
	require.Greater(t, fresh.Hits[0].DocumentVersion, early.Hits[0].DocumentVersion)
	checkFallback := func(query string, survivors ...string) {
		t.Helper()
		failed := failingHeldQuery{heldQuery{make(chan struct{}), make(chan struct{}), contract.EmbeddingModel}}
		observed := observedLexicalStore{store, make(chan struct{})}
		fallback := recall.NewRecallService(recall.RecallDependencies{Search: observed, Provider: failed})
		go func() {
			res, err := fallback.Recall(ctx, recall.RecallRequest{Query: query, Limit: 10})
			done <- outcome{res, err}
		}()
		for _, ready := range []chan struct{}{failed.started, observed.finished} {
			select {
			case <-ready:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		late := f.evidence(t, 0, query+" appeared during embedding.", nil)
		close(failed.release)
		recovered := <-done
		require.NoError(t, recovered.err)
		require.Len(t, recovered.result.Results, len(survivors)+1)
		require.Equal(t, late.ID, recovered.result.Results[0].EvidenceID)
		for i, id := range survivors {
			require.Equal(t, id, recovered.result.Results[i+1].EvidenceID)
		}
		require.Equal(t, "full_text", recovered.result.RankingMethod)
		require.NotEmpty(t, recovered.result.Degradations)
	}
	checkFallback("Latelexicalmatch")
	relaxed := f.evidence(t, 0, "Silver Birch grows nearby.", nil)
	checkFallback("Silver Birch habitat", relaxed.ID)

	input.PreparedText = fresh
	delayed := heldQuery{make(chan struct{}), make(chan struct{}), contract.EmbeddingModel}
	second := observedLexicalStore{store, make(chan struct{})}
	next := recall.NewRecallService(recall.RecallDependencies{Search: second, Provider: delayed})
	go func() {
		res, err := next.Recall(ctx, recall.RecallRequest{Query: input.Query, Limit: 10})
		done <- outcome{res, err}
	}()
	for _, ready := range []chan struct{}{delayed.started, second.finished} {
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	require.NoError(t, f.rls.WithSystemTx(ctx, f.admin, func(tx *gorm.DB) error {
		return tx.Exec(`UPDATE memory_spaces SET generation=generation+1 WHERE team_id=?::uuid AND id=?::uuid`, f.team, f.space).Error
	}))
	close(delayed.release)
	staleSpace := <-done
	require.NoError(t, staleSpace.err)
	require.Empty(t, staleSpace.result.Results)
	expired, err := f.search.RecallEvidence(ctx, input)
	require.NoError(t, err)
	require.Empty(t, expired.Results)
}

type cancelledBranchStore struct {
	*Store
	kind string
}

func (r cancelledBranchStore) ReadLexicalCandidates(ctx context.Context, in RecallEvidenceInput, c *ActiveSearchContract, n int) (*rc.LexicalCandidates, error) {
	if in.SpaceKind == r.kind {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		cancel()
	}
	return r.Store.ReadLexicalCandidates(ctx, in, c, n)
}
func testOverlapBranchErrors(t *testing.T, ctx context.Context, f *recallOntologyFixture, c *ActiveSearchContract) {
	actor, ok := requestctx.ActorFromContext(ctx)
	require.True(t, ok)
	cred := f.credentials[0]
	actor.AllowedSpaces = append(actor.AllowedSpaces, domain.MemorySpaceAccess{ID: cred.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: cred.MemorySpaceGeneration})
	for _, kind := range []string{"private", "team_shared"} {
		p := heldQuery{make(chan struct{}), make(chan struct{}), c.EmbeddingModel}
		close(p.release)
		service := recall.NewRecallService(recall.RecallDependencies{Search: cancelledBranchStore{f.search.recall, kind}, Provider: p})
		result, err := service.Recall(requestctx.WithActor(ctx, actor), recall.RecallRequest{Query: "Ada Lovelace", Limit: 10})
		if kind == "team_shared" {
			require.ErrorIs(t, err, context.Canceled)
			continue
		}
		require.NoError(t, err)
		require.NotEmpty(t, result.Results)
		for _, h := range result.Results {
			require.Equal(t, "team_shared", h.SpaceKind)
		}
		require.NotEmpty(t, result.Degradations)
		require.Equal(t, "space_branch_unavailable", result.Degradations[0].Code)
	}
}
