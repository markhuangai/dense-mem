//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/recall"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	equivalence "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
	evalharness "github.com/markhuangai/dense-mem/internal/testfixture/evaluation"
	"github.com/stretchr/testify/require"
)

func accuracyFrozenLock(t *testing.T) evalharness.RecallAccuracyLock {
	t.Helper()
	actual, err := evalharness.GenerateRecallAccuracy(filepath.Join(t.TempDir(), "cohort"))
	require.NoError(t, err)
	data, err := os.ReadFile("../../testfixture/evaluation/testdata/recall_accuracy_v2.json")
	require.NoError(t, err)
	var frozen evalharness.RecallAccuracyLock
	require.NoError(t, json.Unmarshal(data, &frozen))
	frozen.GeneratorHashes = nil
	require.Equal(t, frozen, actual)
	t.Logf("RECALL_ACCURACY_LOCK %s", data)
	return frozen
}

func TestRecallAccuracyCohort(t *testing.T) {
	// Shared-DSN fixtures truncate their database, so only disposable containers may run concurrently.
	if storagepostgres.GetTestDSN() == "" && os.Getenv("DENSE_MEM_REPOSITORY_TESTCONTAINERS") == "1" {
		t.Parallel()
	}
	lock := accuracyFrozenLock(t)
	var repetitions [2][]recallAccuracyObservation
	for repetition := range repetitions {
		t.Run([]string{"first_fixture", "fresh_fixture"}[repetition], func(t *testing.T) {
			f := newRecallAccuracyFixture(t, false, true)
			for _, enabled := range []bool{false, true} {
				scores := []evalharness.RetrievalScore{}
				cases, suite := []evalharness.Case{}, []evalharness.SuiteCase{}
				for _, c := range f.cohort {
					t.Run(c.Case.CaseID+map[bool]string{false: "/ordinary", true: "/equivalence"}[enabled], func(t *testing.T) {
						observation := f.observe(t, c, enabled, "constant_vectors")
						repetitions[repetition] = append(repetitions[repetition], observation)
						scores = append(scores, observation.Score)
					})
					cases = append(cases, c.Case)
					suite = append(suite, evalharness.SuiteCase{CaseID: c.Case.CaseID, Weight: 1, Slices: c.Case.Slices})
				}
				require.Len(t, scores, 24)
				summary := evalharness.SummarizeScores("recall-accuracy", "baseline", lock.SeedID, lock.SeedHash, "suite.jsonl", suite, evalharness.IndexCases(cases), scores)
				encoded, err := json.Marshal(map[string]any{"repetition": repetition, "equivalence_enabled": enabled, "embedding_fixture": "constant unit vectors [1,0,0], dimensions 3; retrieval logic only", "summary": summary})
				require.NoError(t, err)
				t.Logf("RECALL_ACCURACY_SUMMARY %s", encoded)
			}
			require.Equal(t, f.preserved, f.canonicalSnapshot(t))
		})
	}
	require.Len(t, repetitions[0], 48)
	require.Equal(t, repetitions[0], repetitions[1], "fresh fixtures must reproduce source rankings and every metric")
	t.Log(`RECALL_ACCURACY_REPEATABILITY {"fresh_runs":2,"normalized_observations_equal":true}`)
}

func TestRecallAccuracyVariations(t *testing.T) {
	if storagepostgres.GetTestDSN() == "" && os.Getenv("DENSE_MEM_REPOSITORY_TESTCONTAINERS") == "1" {
		t.Parallel()
	}
	accuracyFrozenLock(t)
	for _, variant := range []struct {
		name             string
		reverse, vectors bool
	}{{"reversed_uuid_order", true, true}, {"missing_embeddings", false, false}} {
		t.Run(variant.name, func(t *testing.T) {
			f := newRecallAccuracyFixture(t, variant.reverse, variant.vectors)
			for _, c := range f.cohort {
				for _, enabled := range []bool{false, true} {
					f.observe(t, c, enabled, variant.name)
				}
			}
			if !variant.vectors {
				for _, c := range f.cohort {
					synonym := c.Case.Slices[0] == "synonyms"
					if synonym {
						ordinary := f.observe(t, c, false, "alias_only_control")
						require.Zero(t, ordinary.Score.RelevantAtK)
						f.groupAccuracySources(t, c.Sources[:2])
						// Grouping must not invent an alias match for a query with no lexical hits.
						grouped := f.observe(t, c, true, "alias_only_control")
						require.Zero(t, grouped.Score.RelevantAtK)
					} else if c.Case.CaseID == evalharness.RecallAccuracyCasePrefix+"predicate_meaningful_predicate" || c.Case.CaseID == evalharness.RecallAccuracyCasePrefix+"name_common_word" {
						ordinary := f.observe(t, c, false, "meaningful_query_control")
						grouped := f.observe(t, c, true, "meaningful_query_control")
						require.Equal(t, ordinary.RankedSources, grouped.RankedSources)
					} else {
						continue
					}
					// Check a direct lexical match separately. Keep the frozen query
					// and judgments unchanged in every measured observation.
					visible, err := f.search.RecallEvidence(f.actor(2, "member"), RecallEvidenceInput{
						TeamID: f.team, SpaceID: f.space, Query: c.Sources[0].Subject + " " + c.Sources[0].Object,
						Limit: 10, OrganizationEnabled: true,
					})
					require.NoError(t, err)
					require.Len(t, visible.Results, 1)
					hit := visible.Results[0]
					if synonym {
						require.ElementsMatch(t, []string{f.evidence[c.Sources[0].ID].ID, f.evidence[c.Sources[1].ID].ID},
							append([]string{hit.EvidenceID}, hit.EquivalentEvidenceIDs...))
					} else {
						require.Equal(t, f.evidence[c.Sources[0].ID].ID, hit.EvidenceID)
					}
				}
			}
		})
	}
}

func flattenedAccuracySources(observation recallAccuracyObservation) []string {
	var ids []string
	for _, slot := range observation.RankedSources {
		ids = append(ids, slot...)
	}
	return ids
}

func (f *recallAccuracyFixture) groupAccuracySources(t *testing.T, sources []evalharness.RecallAccuracySource) {
	t.Helper()
	meanings := map[string]string{}
	var handles []equivalence.SourceHandle
	for _, source := range sources {
		meanings[source.Text] = "paraphrase"
		handles = append(handles, f.evidence[source.ID])
	}
	organizer, calls := f.organizer(t, meanings)
	result, err := organizer.Organize(context.Background(), f.team, equivalence.OrganizationInput{EquivalenceOnly: true, OperationKey: "equivalence:" + uuid.NewString(), Sources: handles})
	require.NoError(t, err)
	require.Empty(t, result.FailureCode)
	require.NotNil(t, result.Publication)
	require.Positive(t, calls.Load())
}

func TestRecallAccuracyIsolation(t *testing.T) {
	t.Run("diagnostic_isolation", testDiagnosticIsolation)
	t.Run("bounded_one_hop", testScopedEvidenceExpansion)
	t.Run("scoped_lexical_overlap", testScopedLexicalOverlap)
	accuracyFrozenLock(t)
	f := newRecallEquivalenceFixture(t)
	source := evalharness.RecallAccuracyCohort()[0].Sources[0]
	shared := f.evidence(t, 0, source.Text, nil)
	privateIDs := []string{}
	privateContexts := []context.Context{}
	for owner, credential := range f.credentials {
		ctx := requestctx.WithActor(context.Background(), requestctx.Actor{
			TeamID: credential.TeamID, OwnerID: credential.OwnerID, IdentityID: credential.ActorIdentityID, MembershipID: credential.MembershipID,
			CredentialID: &credential.ID, KeyRevision: credential.KeyRevision, ReadRevision: credential.ReadRevision, AuthMethod: "api_key", Role: "member", Grants: []string{"read", "write"},
			AllowedSpaces: []domain.MemorySpaceAccess{{ID: credential.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: credential.MemorySpaceGeneration}},
		})
		ingest, err := f.knowledge.CreateIngestForTest(ctx, knowledge.CreateIngestInput{TeamID: f.team, OwnerProfileID: f.owners[owner],
			SpaceID: credential.MemorySpaceID.String(), SpaceGeneration: credential.MemorySpaceGeneration,
			IdempotencyKey: uuid.NewString(), RequestHash: sha256Hex(source.Text), Evidence: []knowledge.EvidenceInput{{Content: source.Text, ForceInsert: true}}})
		require.NoError(t, err)
		id := ingest.Evidence[0].FragmentID
		privateIDs = append(privateIDs, id)
		privateContexts = append(privateContexts, ctx)
		_, err = f.search.UpsertSearchDocument(ctx, knowledge.UpsertSearchDocumentInput{TeamID: f.team, OwnerProfileID: f.owners[owner],
			SpaceID: credential.MemorySpaceID.String(), SpaceGeneration: credential.MemorySpaceGeneration,
			SourceKind: "evidence", SourceID: id, SourceVersion: 1, DocumentText: source.Text})
		require.NoError(t, err)
	}
	for owner, credential := range f.credentials {
		result, err := f.search.RecallEvidence(privateContexts[owner], RecallEvidenceInput{TeamID: f.team, SpaceID: credential.MemorySpaceID.String(), SpaceKind: "private", Query: "Atlas PostgreSQL", Limit: 10, OrganizationEnabled: true, ExpansionEnabled: true})
		require.NoError(t, err)
		require.Len(t, result.Results, 1)
		require.Equal(t, privateIDs[owner], result.Results[0].EvidenceID)
	}
	foreign := createLedgerTeam(t, f.admin, f.rls, "recall accuracy foreign")
	foreignOwner := createLedgerProfile(t, f.admin, f.rls, foreign, "foreign owner")
	foreignIngest, err := f.knowledge.CreateIngestForTest(context.Background(), knowledge.CreateIngestInput{TeamID: foreign, OwnerProfileID: foreignOwner,
		IdempotencyKey: uuid.NewString(), RequestHash: sha256Hex(source.Text), Evidence: []knowledge.EvidenceInput{{Content: source.Text, ForceInsert: true}}})
	require.NoError(t, err)
	foreignID := foreignIngest.Evidence[0].FragmentID
	document, err := f.search.UpsertSearchDocument(context.Background(), knowledge.UpsertSearchDocumentInput{TeamID: foreign, OwnerProfileID: foreignOwner,
		SourceKind: "evidence", SourceID: foreignID, SourceVersion: 1, DocumentText: source.Text})
	require.NoError(t, err)
	completeSearchDocumentsForTest(t, f.search, foreign, map[string][]float32{document.SearchDocumentID: {1, 0, 0}})
	for owner := range f.owners {
		for _, known := range append(privateIDs, foreignID) {
			result, err := f.search.RecallEvidence(f.actor(owner, "member"), RecallEvidenceInput{TeamID: f.team, SpaceID: f.space,
				Query: "Atlas PostgreSQL", QueryEmbedding: []float32{1, 0, 0}, Limit: 10, OrganizationEnabled: true, ExpansionEnabled: true, KnownEvidenceIDs: []string{known}})
			require.NoError(t, err)
			require.Len(t, result.Results, 1)
			require.Equal(t, shared.ID, result.Results[0].EvidenceID)
			require.Empty(t, result.Results[0].EquivalentEvidenceIDs)
		}
	}
	_, err = f.knowledge.RetractEvidence(f.actor(1, "member"), knowledge.RetractEvidenceInput{TeamID: f.team, OwnerProfileID: f.owners[1],
		EvidenceIDs: []string{shared.ID}, IdempotencyKey: uuid.NewString(), RequestHash: sha256Hex("wrong-owner"), Reason: "wrong-owner preservation control"})
	require.Error(t, err)
	result, err := f.search.RecallEvidence(f.actor(2, "member"), RecallEvidenceInput{TeamID: f.team, SpaceID: f.space, Query: "Atlas PostgreSQL", Limit: 10})
	require.NoError(t, err)
	require.Len(t, result.Results, 1)
	require.Equal(t, shared.ID, result.Results[0].EvidenceID)
	t.Log(`RECALL_ACCURACY_ISOLATION {"actors":3,"private_owner_reads":3,"shared_foreign_hint_checks":12,"wrong_owner_retraction_rejected":true,"source_preserved":true}`)
}

func testDiagnosticIsolation(t *testing.T) {
	f := newRecallEquivalenceFixture(t)
	ctx := f.actor(0, "member")
	actor, _ := requestctx.ActorFromContext(ctx)
	private := f.credentials[0]
	actor.AllowedSpaces = append(actor.AllowedSpaces, domain.MemorySpaceAccess{ID: private.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: private.MemorySpaceGeneration})
	ctx = requestctx.WithActor(ctx, actor)
	other := f.credentials[1]
	denied := addExpansionDocument(t, f.actor(1, "member"), f, f.team, f.owners[1], other.MemorySpaceID.String(), other.MemorySpaceGeneration, "Ada Lovelace")
	foreign := createLedgerTeam(t, f.admin, f.rls, "diagnostic foreign")
	owner := createLedgerProfile(t, f.admin, f.rls, foreign, "other")
	hidden := addExpansionDocument(t, t.Context(), f, foreign, owner, "", 0, "Ada Lovelace")
	var ids []string
	for i, content := range []string{"first", "second", "Ada Lovelace"} {
		ingest, err := f.knowledge.CreateIngestForTest(ctx, knowledge.CreateIngestInput{TeamID: f.team, OwnerProfileID: f.owners[0], IdempotencyKey: uuid.NewString(), RequestHash: sha256Hex(content), Evidence: []knowledge.EvidenceInput{{Content: content, ForceInsert: true}}})
		require.NoError(t, err)
		id := ingest.Evidence[0].FragmentID
		ids = append(ids, id)
		doc, err := f.search.UpsertSearchDocument(ctx, knowledge.UpsertSearchDocumentInput{TeamID: f.team, OwnerProfileID: f.owners[0], SourceKind: "evidence", SourceID: id, SourceVersion: 1, DocumentText: "indexed " + id})
		require.NoError(t, err)
		completeSearchDocumentsForTest(t, f.search, f.team, map[string][]float32{doc.SearchDocumentID: {1, float32(i), 0}})
	}
	contract, err := f.search.GetActiveSearchContract(ctx)
	require.NoError(t, err)
	for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo} {
		started := time.Now()
		var logs bytes.Buffer
		protector := observability.NewCredentialProtector("configured-canary")
		logger := observability.NewConsoleWithProtector(level, protector, &logs)
		embed := heldQuery{make(chan struct{}), make(chan struct{}), contract.EmbeddingModel}
		close(embed.release)
		api := recall.NewRecallService(recall.RecallDependencies{Search: f.search.recall, Logger: logger, DiagnosticProtector: protector, Provider: embed})
		got, err := api.Recall(observability.WithAuthenticationSecrets(ctx, "request-canary"), recall.RecallRequest{Query: "Ada Lovelace configured-canary request-canary", Limit: 10})
		require.NoError(t, err)
		require.Len(t, got.Results, 3)
		require.Equal(t, ids[2], got.Results[1].EvidenceID)
		require.NotContains(t, logs.String(), "configured-canary")
		require.NotContains(t, logs.String(), "request-canary")
		require.NotContains(t, logs.String(), hidden)
		require.NotContains(t, logs.String(), denied)
		if level == slog.LevelInfo {
			require.NotContains(t, logs.String(), "recall_rank")
			continue
		}
		packets := map[string][]observability.DiagnosticBodyChunk{}
		summaries := map[string]string{}
		for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
			var event struct {
				Msg     string
				Space   string                            `json:"space_id"`
				Capture string                            `json:"diagnostic_capture_id"`
				Chunk   observability.DiagnosticBodyChunk `json:"payload_chunk"`
			}
			require.NoError(t, json.Unmarshal(line, &event))
			switch event.Msg {
			case "recall_ranking":
				summaries[event.Capture] = event.Space
			case "recall_ranked_candidates":
				packets[event.Capture] = append(packets[event.Capture], event.Chunk)
			}
		}
		require.Len(t, packets, 2)
		require.Len(t, summaries, 2)
		for capture, chunks := range packets {
			var body bytes.Buffer
			for i, c := range chunks {
				require.Equal(t, "captured", c.State)
				require.Equal(t, i, c.Index)
				require.Equal(t, len(chunks), c.Count)
				require.LessOrEqual(t, len(c.Body), 2048)
				require.Equal(t, chunks[0].SHA256, c.SHA256)
				body.WriteString(c.Body)
			}
			require.Equal(t, chunks[0].SHA256, sha256Hex(body.String())[7:])
			var p recall.RankingPacket
			require.NoError(t, json.Unmarshal(body.Bytes(), &p))
			require.Contains(t, p.Query, observability.CredentialProtectionRedacted)
			require.Contains(t, p.Query, "Ada Lovelace")
			require.Equal(t, capture, p.Capture)
			require.Equal(t, summaries[capture], p.Space)
			require.Len(t, p.Expected, 2)
			require.Equal(t, p.Generation, p.Expected[p.Space])
			if p.Space == f.space {
				require.Equal(t, ids, p.Pool)
				require.Equal(t, []string{ids[0], ids[2], ids[1]}, p.Order)
				require.Equal(t, p.Order, p.Selected)
			} else {
				require.Equal(t, private.MemorySpaceID.String(), p.Space)
				require.Empty(t, p.Pool)
				require.True(t, p.VectorRun)
			}
		}
		t.Logf("verified branches=%d bytes=%d failures=0 elapsed=%s", len(packets), logs.Len(), time.Since(started))
	}
}
