//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	evalharness "github.com/markhuangai/dense-mem/internal/testfixture/evaluation"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type recallAccuracyFixture struct {
	*recallOntologyFixture
	cohort    []evalharness.RecallAccuracyCase
	mapping   evalharness.KnowledgeMapping
	sources   map[string]evalharness.RecallAccuracySource
	evidence  map[string]topic.SourceHandle
	vectors   bool
	preserved string
}

func newRecallAccuracyFixture(t *testing.T, reverseIDs, vectors bool) *recallAccuracyFixture {
	t.Helper()
	f := &recallAccuracyFixture{recallOntologyFixture: newRecallOntologyFixture(t), cohort: evalharness.RecallAccuracyCohort(),
		mapping: evalharness.KnowledgeMapping{BySourceDocID: map[string]evalharness.Ref{}},
		sources: map[string]evalharness.RecallAccuracySource{}, evidence: map[string]topic.SourceHandle{},
		vectors: vectors}
	var evidenceTimestampDefault string
	require.NoError(t, f.admin.Raw(`SELECT column_default FROM information_schema.columns
		WHERE table_schema=current_schema() AND table_name='evidence_fragments' AND column_name='created_at'`).Row().Scan(&evidenceTimestampDefault))
	require.NotEmpty(t, evidenceTimestampDefault)
	t.Cleanup(func() {
		require.NoError(t, f.rls.WithSystemTx(context.Background(), f.admin, func(tx *gorm.DB) error {
			return tx.Exec("ALTER TABLE evidence_fragments ALTER COLUMN created_at SET DEFAULT " + evidenceTimestampDefault).Error
		}))
	})
	var sources []evalharness.RecallAccuracySource
	for _, c := range f.cohort {
		sources = append(sources, c.Sources...)
	}
	if reverseIDs {
		slices.Reverse(sources)
	}
	// Stamp the fragment on insert. Its occurrence inherits the same timestamp.
	var lastStamp string
	for index, source := range sources {
		stamp := source.RecordedAt
		if stamp == "" {
			stamp = "2026-01-01T00:00:00Z"
		}
		if stamp != lastStamp {
			require.NoError(t, f.rls.WithSystemTx(t.Context(), f.admin, func(tx *gorm.DB) error {
				var ddl string
				if err := tx.Raw(`SELECT format('ALTER TABLE evidence_fragments ALTER COLUMN created_at SET DEFAULT %L::timestamptz', ?::timestamptz)`, stamp).Row().Scan(&ddl); err != nil {
					return err
				}
				return tx.Exec(ddl).Error
			}))
			lastStamp = stamp
		}
		owner := index % 2
		ctx := f.actor(owner, "member")
		id := fmt.Sprintf("66600000-0000-4000-8000-%012x", index+1)
		ingest, err := f.knowledge.CreateIngestForTest(ctx, knowledge.CreateIngestInput{
			TeamID: f.team, OwnerProfileID: f.owners[owner], SpaceID: f.space, SpaceGeneration: f.generation,
			IdempotencyKey: source.ID, RequestHash: sha256Hex(source.Text),
			Evidence: []knowledge.EvidenceInput{{FragmentID: id, Content: source.Text, SourceType: "document", Authority: "primary", ForceInsert: true}},
		})
		require.NoError(t, err)
		require.Equal(t, id, ingest.Evidence[0].FragmentID)
		f.sources[id] = source
		f.evidence[source.ID] = topic.SourceHandle{Kind: topic.EvidenceSource, ID: id, Version: 1}
		f.mapping.BySourceDocID[source.ID] = evalharness.Ref{Type: "evidence", ID: id, SourceDocID: source.ID}
		for documentIndex, ref := range []topic.SourceHandle{f.evidence[source.ID]} {
			document, err := f.search.UpsertSearchDocument(ctx, knowledge.UpsertSearchDocumentInput{
				TeamID: f.team, OwnerProfileID: f.owners[owner], SpaceID: f.space, SpaceGeneration: f.generation,
				SourceKind: string(ref.Kind), SourceID: ref.ID, SourceVersion: ref.Version, DocumentText: source.Text,
			})
			require.NoError(t, err)
			stableID := fmt.Sprintf("66610000-0000-4000-8000-%012x", index*2+documentIndex+1)
			f.fixSearchDocumentIdentity(t, document.SearchDocumentID, stableID)
			if vectors && document.SearchState == "pending" {
				completeSearchDocumentsForTest(t, f.search, f.team, map[string][]float32{stableID: {1, 0, 0}})
			}
		}
	}
	// Equal timestamps leave the deliberately controlled document UUIDs as the full-text and vector tie breakers.
	require.NoError(t, f.rls.WithSystemTx(context.Background(), f.admin, func(tx *gorm.DB) error {
		return tx.Exec(`UPDATE search_documents SET created_at='2026-01-01T00:00:00Z', updated_at='2026-01-01T00:00:00Z' WHERE team_id=?::uuid`, f.team).Error
	}))
	f.preserved = f.canonicalSnapshot(t)
	var concepts []evalharness.RecallAccuracyConcept
	hubIndex := -1
	for _, c := range f.cohort {
		if c.Case.Slices[0] != "graph_hubs" || hubIndex == -1 {
			if c.Case.Slices[0] == "graph_hubs" {
				hubIndex = len(concepts)
			}
			concepts = append(concepts, c.Concept)
			continue
		}
		// The shared hub alias has one catalog owner, with every case's names and source assignments retained.
		hub := &concepts[hubIndex]
		for _, name := range append([]string{c.Concept.Key}, c.Concept.Aliases...) {
			if name != hub.Key && !slices.Contains(hub.Aliases, name) {
				hub.Aliases = append(hub.Aliases, name)
			}
		}
		hub.SourceIDs = append(hub.SourceIDs, c.Concept.SourceIDs...)
	}
	for _, concept := range concepts {
		definition := topic.Record{ID: uuid.NewString(), Kind: topic.Topic, Definition: &topic.Definition{
			Key: concept.Key, Label: concept.Key, Aliases: concept.Aliases}}
		records := []topic.Record{definition}
		seen := map[string]bool{}
		for _, sourceID := range concept.SourceIDs {
			handle := f.evidence[sourceID]
			key := topic.SourceKey(handle)
			if !seen[key] {
				records = append(records, f.assignment(t, definition.ID, handle))
				seen[key] = true
			}
		}
		f.publication(t, records...)
	}
	require.NoError(t, f.admin.Exec("ANALYZE").Error)
	require.Equal(t, f.preserved, f.canonicalSnapshot(t))
	return f
}

func (f *recallAccuracyFixture) fixSearchDocumentIdentity(t testing.TB, oldID, stableID string) {
	t.Helper()
	require.NoError(t, f.rls.WithSystemTx(context.Background(), f.admin, func(tx *gorm.DB) error {
		result := tx.Exec(`UPDATE search_documents SET search_document_id=?::uuid WHERE team_id=?::uuid AND search_document_id=?::uuid`, stableID, f.team, oldID)
		if result.Error == nil && result.RowsAffected != 1 {
			return fmt.Errorf("fixture search document %s was not found", oldID)
		}
		return result.Error
	}))
}

func accuracyTime(t testing.TB, value string) *time.Time {
	t.Helper()
	if value == "" {
		return nil
	}
	instant, err := time.Parse(time.RFC3339, value)
	require.NoError(t, err)
	return &instant
}

func (f *recallAccuracyFixture) canonicalSnapshot(t testing.TB) string {
	t.Helper()
	var evidence string
	require.NoError(t, f.rls.WithTeamTx(f.actor(2, "member"), f.app, f.team, func(tx *gorm.DB) error {
		if err := tx.Raw(`SELECT COALESCE(jsonb_agg(to_jsonb(e) ORDER BY fragment_id)::text,'[]') FROM evidence_fragments e WHERE team_id=?::uuid`, f.team).Scan(&evidence).Error; err != nil {
			return err
		}
		return nil
	}))
	return sha256Hex(evidence)
}

type recallAccuracyObservation struct {
	CaseID          string                               `json:"case_id"`
	Variant         string                               `json:"variant"`
	Organization    bool                                 `json:"ontology_enabled"`
	RankedSources   [][]string                           `json:"ranked_sources"`
	Score           evalharness.RetrievalScore           `json:"score"`
	SearchState     string                               `json:"search_state"`
	Degradations    []string                             `json:"degradations"`
	CanonicalIntact bool                                 `json:"canonical_preserved"`
	Branches        map[string][]recallAccuracyBranchHit `json:"branches"`
	RankingScores   []float64                            `json:"ranking_scores"`
}

type recallAccuracyBranchHit struct {
	Source      string  `json:"source"`
	Rank        int     `json:"rank"`
	TextRank    float64 `json:"text_rank"`
	Distance    float64 `json:"distance"`
	SearchState string  `json:"search_state"`
}

func (f *recallAccuracyFixture) branchTrace(t *testing.T, batch *recallcontract.RecallCandidateBatch) map[string][]recallAccuracyBranchHit {
	t.Helper()
	branches := map[string][]recallAccuracyBranchHit{}
	for name, hits := range map[string][]SearchHit{"text": batch.TextHits, "vector": batch.VectorHits, "explicit": batch.ExpansionHits, "ontology": batch.OrganizationHits} {
		require.LessOrEqual(t, len(hits), 60)
		branches[name] = []recallAccuracyBranchHit{}
		for index, hit := range hits {
			require.Contains(t, f.sources, hit.SourceID)
			branches[name] = append(branches[name], recallAccuracyBranchHit{Source: f.sources[hit.SourceID].ID, Rank: index + 1, TextRank: hit.TextRank, Distance: hit.Distance, SearchState: hit.SearchState})
		}
	}
	return branches
}

func (f *recallAccuracyFixture) observe(t *testing.T, c evalharness.RecallAccuracyCase, organization bool, variant string) recallAccuracyObservation {
	t.Helper()
	input := RecallEvidenceInput{TeamID: f.team, SpaceID: f.space, Query: c.Case.Query, Limit: c.Case.Limit,
		OrganizationEnabled: organization, KnownAt: accuracyTime(t, c.Case.KnownAt)}
	if f.vectors {
		input.QueryEmbedding = []float32{1, 0, 0}
	}
	require.Equal(t, 10, input.Limit)
	contract, err := f.search.GetActiveSearchContract(f.actor(2, "member"))
	require.NoError(t, err)
	batch, err := f.search.ReadEvidenceCandidates(f.actor(2, "member"), input, contract, 60)
	require.NoError(t, err)
	result, err := f.search.RecallEvidence(f.actor(2, "member"), input)
	require.NoError(t, err)
	observation := recallAccuracyObservation{CaseID: c.Case.CaseID, Variant: variant, Organization: organization,
		RankedSources: [][]string{}, SearchState: result.SearchState, Degradations: degradationCodes(result.Degradations),
		Branches: f.branchTrace(t, batch), RankingScores: []float64{}}
	trace := evalharness.RecallTrace{CaseID: c.Case.CaseID, Query: input.Query, RankedRefs: []evalharness.Ref{}}
	for index, hit := range result.Results {
		require.Equal(t, index+1, hit.Rank)
		require.Contains(t, f.sources, hit.EvidenceID)
		require.Equal(t, f.sources[hit.EvidenceID].Text, hit.Context)
		ids := append([]string{hit.EvidenceID}, hit.EquivalentEvidenceIDs...)
		var sources []string
		for _, id := range ids {
			require.Contains(t, f.sources, id, "unmapped or foreign evidence")
			sources = append(sources, f.sources[id].ID)
		}
		observation.RankedSources = append(observation.RankedSources, sources)
		observation.RankingScores = append(observation.RankingScores, hit.Score)
		trace.RankedRefs = append(trace.RankedRefs, evalharness.Ref{Type: "evidence", ID: hit.EvidenceID, Rank: hit.Rank, EquivalentEvidenceIDs: hit.EquivalentEvidenceIDs})
	}
	if input.KnownAt != nil {
		ids := flattenedAccuracySources(observation)
		require.Contains(t, ids, c.QRel.RequiredRefs[0].SourceDocID)
		require.NotContains(t, ids, c.QRel.BadRefs[0].SourceDocID)
		// The later report must qualify without a cutoff, even in the text-only variant.
		input.KnownAt = nil
		current, err := f.search.RecallEvidence(f.actor(2, "member"), input)
		require.NoError(t, err)
		laterID := f.evidence[c.QRel.BadRefs[0].SourceDocID].ID
		require.True(t, slices.ContainsFunc(current.Results, func(hit recallcontract.RecallEvidenceHit) bool { return hit.EvidenceID == laterID }))
	}
	observation.Score = evalharness.ScoreTrace(c.Case.CaseID, c.Case.Limit, c.QRel, trace, f.mapping)
	require.Empty(t, observation.Score.UnmappedSourceRefs)
	observation.CanonicalIntact = f.preserved == f.canonicalSnapshot(t)
	require.True(t, observation.CanonicalIntact)
	encoded, err := json.Marshal(observation)
	require.NoError(t, err)
	t.Logf("RECALL_ACCURACY_CASE %s", encoded)
	return observation
}
