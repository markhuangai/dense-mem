//go:build integration

package postgres

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	recallservice "github.com/markhuangai/dense-mem/internal/recall"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRecallMetadataBeforeCandidateLimits(t *testing.T) {
	f := newRecallOntologyFixture(t)
	ctx := f.actor(2, "member")
	ids := []string{}
	for index := range 5 {
		ids = append(ids, f.evidence(t, index%2, fmt.Sprintf("metadatafilter needle document %d", index), map[string]any{"item": fmt.Sprint(index), "π.dot/[]": "  Café 🧭  ", "number": 1, "null": nil, "array": []string{"1"}, "object": map[string]string{"value": "1"}}).ID)
	}
	contract, err := f.search.GetActiveSearchContract(ctx)
	require.NoError(t, err)
	input := RecallEvidenceInput{TeamID: f.team, SpaceID: f.space, Query: "metadatafilter needle", QueryEmbedding: []float32{1, 0, 0}, Limit: 1}
	unfiltered, err := f.search.recall.ReadEvidenceCandidates(ctx, input, contract, 1)
	require.NoError(t, err)
	require.Len(t, unfiltered.TextHits, 1)
	require.Len(t, unfiltered.VectorHits, 1)
	selected := -1
	for index, id := range ids {
		if id != unfiltered.TextHits[0].SourceID && id != unfiltered.VectorHits[0].SourceID {
			selected = index
			break
		}
	}
	require.GreaterOrEqual(t, selected, 0)
	input.MetadataFilter = map[string]string{"item": fmt.Sprint(selected), "π.dot/[]": "  Café 🧭  "}
	for _, strategy := range []string{"exact", "vector_hnsw", "halfvec_hnsw", "binary_hnsw"} {
		t.Run(strategy, func(t *testing.T) {
			active := *contract
			active.IndexStrategy = strategy
			active.CandidateLimit = 1
			batch, err := f.search.recall.ReadEvidenceCandidates(ctx, input, &active, 1)
			require.NoError(t, err)
			require.Len(t, batch.TextHits, 1)
			require.Len(t, batch.VectorHits, 1)
			require.Equal(t, ids[selected], batch.TextHits[0].SourceID)
			require.Equal(t, ids[selected], batch.VectorHits[0].SourceID)
			hydrated, err := f.search.recall.HydrateEvidence(ctx, input, &active, ids)
			require.NoError(t, err)
			require.Len(t, hydrated, 1)
			require.Contains(t, hydrated, ids[selected])
			for _, filter := range []map[string]string{{"number": "1"}, {"null": ""}, {"missing": ""}, {"array": "1"}, {"object": "1"}, {"π.dot/[]": "Café 🧭"}} {
				rejected := input
				rejected.MetadataFilter = filter
				empty, err := f.search.recall.ReadEvidenceCandidates(ctx, rejected, &active, 1)
				require.NoError(t, err)
				require.Empty(t, empty.TextHits)
				require.Empty(t, empty.VectorHits)
			}
		})
	}
}

func TestRecallMetadataSameOccurrenceAndHistoricalAlias(t *testing.T) {
	f := newRecallOntologyFixture(t)
	ctx := f.actor(2, "member")
	legacyEvidence := func(metadata map[string]any) topic.SourceHandle {
		ingest, err := f.knowledge.CreateIngestForTest(t.Context(), knowledge.CreateIngestInput{TeamID: f.team, OwnerProfileID: f.owners[0], IdempotencyKey: uuid.NewString(), RequestHash: sha256Hex(uuid.NewString()), Evidence: []knowledge.EvidenceInput{{Content: "metadatafilter canonical needle", SourceType: "document", Metadata: metadata}}})
		require.NoError(t, err)
		id := ingest.Evidence[0].FragmentID
		_, err = f.search.UpsertSearchDocument(t.Context(), knowledge.UpsertSearchDocumentInput{TeamID: f.team, OwnerProfileID: f.owners[0], SourceKind: "evidence", SourceID: id, SourceVersion: 1, DocumentText: "metadatafilter canonical needle"})
		require.NoError(t, err)
		return topic.SourceHandle{Kind: topic.EvidenceSource, ID: id, Version: 1}
	}
	root := legacyEvidence(map[string]any{"left": "yes"})
	peer := legacyEvidence(map[string]any{"right": "yes"})
	var beforeAlias time.Time
	require.NoError(t, f.admin.Raw(`SELECT clock_timestamp()`).Row().Scan(&beforeAlias))
	require.NoError(t, f.rls.WithSystemTx(t.Context(), f.admin, func(tx *gorm.DB) error {
		return tx.Exec(`INSERT INTO evidence_exact_aliases(team_id,alias_fragment_id,alias_owner_profile_id,canonical_fragment_id,canonical_owner_profile_id,space_id,space_generation)
   VALUES (?::uuid,?::uuid,?::uuid,?::uuid,?::uuid,?::uuid,?)`, f.team, peer.ID, f.owners[0], root.ID, f.owners[0], f.space, f.generation).Error
	}))
	input := RecallEvidenceInput{TeamID: f.team, SpaceID: f.space, Query: "metadatafilter", Limit: 10, MetadataFilter: map[string]string{"right": "yes"}}
	current, err := f.search.RecallEvidence(ctx, input)
	require.NoError(t, err)
	require.Len(t, current.Results, 1)
	require.Equal(t, root.ID, current.Results[0].EvidenceID)
	require.Equal(t, "metadatafilter canonical needle", current.Results[0].Context)
	input.KnownAt = &beforeAlias
	historical, err := f.search.RecallEvidence(ctx, input)
	require.NoError(t, err)
	require.Len(t, historical.Results, 1)
	require.Equal(t, peer.ID, historical.Results[0].EvidenceID)
	input.KnownAt = nil
	input.MetadataFilter = map[string]string{"left": "yes", "right": "yes"}
	split, err := f.search.RecallEvidence(ctx, input)
	require.NoError(t, err)
	require.Empty(t, split.Results)
	input.MetadataFilter = map[string]string{"right": "yes"}
	_, err = f.knowledge.RetractEvidence(f.actor(0, "member"), knowledge.RetractEvidenceInput{TeamID: f.team, OwnerProfileID: f.owners[0], EvidenceIDs: []string{peer.ID}, Reason: "Withdraw duplicate", IdempotencyKey: uuid.NewString(), RequestHash: sha256Hex("Withdraw duplicate")})
	require.NoError(t, err)
	withdrawn, err := f.search.RecallEvidence(ctx, input)
	require.NoError(t, err)
	require.Empty(t, withdrawn.Results)
	input.KnownAt = &beforeAlias
	retained, err := f.search.RecallEvidence(ctx, input)
	require.NoError(t, err)
	require.Len(t, retained.Results, 1)
	require.Equal(t, peer.ID, retained.Results[0].EvidenceID)
	t.Run("alias-and-retraction", func(t *testing.T) {
		contract, err := f.search.GetActiveSearchContract(ctx)
		require.NoError(t, err)
		for _, at := range []*time.Time{&beforeAlias, nil} {
			for _, metadata := range []map[string]string{nil, {"right": "yes"}} {
				probe := input
				probe.KnownAt = at
				probe.MetadataFilter = metadata
				probe.QueryEmbedding = []float32{1, 0, 0}
				batch, err := f.search.recall.ReadEvidenceCandidates(ctx, probe, contract, 10)
				require.NoError(t, err)
				rows, err := f.search.recall.HydrateEvidence(ctx, probe, contract, []string{root.ID, peer.ID})
				require.NoError(t, err)
				if at == nil {
					require.NotContains(t, rows, peer.ID)
				} else {
					require.Contains(t, rows, peer.ID)
				}
				t.Logf("historical=%t filtered=%t lexical=%d vector=%d hydrated=%d", at != nil, metadata != nil, len(batch.TextHits), len(batch.VectorHits), len(rows))
			}
		}
	})
}

func TestRecallMetadataDiscoveryFiltersBeforeAssignmentLimit(t *testing.T) {
	f := newRecallOntologyFixture(t)
	selected := f.evidence(t, 0, "metadatafilter eligible source", map[string]any{"batch": "yes"})
	handles := []topic.SourceHandle{selected}
	for index := range 4 {
		handles = append(handles, f.evidence(t, 1, fmt.Sprintf("metadatafilter distraction %d", index), map[string]any{"batch": "no"}))
	}
	definition := topic.Record{ID: uuid.NewString(), Kind: topic.Topic, Definition: &topic.Definition{Key: "metadatafilter-topic", Label: "Metadatafilter topic"}}
	records := []topic.Record{definition}
	for index, handle := range handles {
		assignment := f.assignment(t, definition.ID, handle)
		ordinal := index
		if index == 0 {
			ordinal = 99
		}
		assignment.ID = fmt.Sprintf("30000000-0000-4000-8000-%012d", ordinal)
		records = append(records, assignment)
	}
	f.publication(t, records...)
	contract, err := f.search.GetActiveSearchContract(f.actor(2, "member"))
	require.NoError(t, err)
	name := definition.Definition.Key
	input := RecallEvidenceInput{TeamID: f.team, SpaceID: f.space, Query: name, Limit: 1, OrganizationEnabled: true, MetadataFilter: map[string]string{"batch": "yes"}}
	unfiltered := input
	unfiltered.MetadataFilter = nil
	bounded, err := f.search.recall.ReadEvidenceCandidates(f.actor(2, "member"), unfiltered, contract, 1)
	require.NoError(t, err)
	require.Equal(t, "ontology_bound_exceeded", bounded.OrganizationDegradation)
	batch, err := f.search.recall.ReadEvidenceCandidates(f.actor(2, "member"), input, contract, 1)
	require.NoError(t, err)
	require.Empty(t, batch.OrganizationDegradation)
	require.Len(t, batch.OrganizationHits, 1)
	require.Equal(t, selected.ID, batch.OrganizationHits[0].SourceID)
	input.Query = ""
	input.TopicIDs = []string{definition.ID}
	scoped, err := f.search.RecallEvidence(f.actor(2, "member"), input)
	require.NoError(t, err)
	require.Len(t, scoped.Results, 1)
	require.Equal(t, selected.ID, scoped.Results[0].EvidenceID)
	related, err := f.search.recall.RelatedEvidenceTopics(f.actor(2, "member"), input, []string{selected.ID}, 3)
	require.NoError(t, err)
	require.Len(t, related.Topics, 1)
	require.Equal(t, 1, related.Topics[0].EligibleEvidenceCount)
	require.Equal(t, 1, related.Topics[0].MatchingResultCount)
	require.Zero(t, related.Topics[0].AdditionalEvidenceCount)
	input.KnownEvidenceIDs = []string{selected.ID}
	suppressed, err := f.search.RecallEvidence(f.actor(2, "member"), input)
	require.NoError(t, err)
	require.Empty(t, suppressed.Results)
}

func TestRecallMetadataOccurrenceIsolationAndObservation(t *testing.T) {
	f := newRecallOntologyFixture(t)
	root := f.evidence(t, 0, "metadatafilter canonical shared", map[string]any{"left": "yes"})
	reader := f.actor(2, "member")
	contract, err := f.search.GetActiveSearchContract(reader)
	require.NoError(t, err)
	input := RecallEvidenceInput{TeamID: f.team, SpaceID: f.space, Query: "metadatafilter", Limit: 10, MetadataFilter: map[string]string{"left": "yes", "right": "yes"}}
	hydrate := func(input RecallEvidenceInput) map[string]RecallEvidenceHit {
		hits, err := f.search.recall.HydrateEvidence(reader, input, contract, []string{root.ID})
		require.NoError(t, err)
		return hits
	}
	private := f.credentials[0]
	actor, ok := requestctx.ActorFromContext(f.actor(0, "member"))
	require.True(t, ok)
	actor.AllowedSpaces = append(actor.AllowedSpaces, domain.MemorySpaceAccess{ID: private.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: private.MemorySpaceGeneration})
	privateCtx := requestctx.WithActor(t.Context(), actor)
	admitted, err := f.knowledge.CreateIngestForTest(privateCtx, knowledge.CreateIngestInput{TeamID: f.team, OwnerProfileID: f.owners[0], SpaceID: private.MemorySpaceID.String(), SpaceGeneration: private.MemorySpaceGeneration, Evidence: []knowledge.EvidenceInput{{Content: "metadatafilter private", Metadata: map[string]any{"left": "yes", "right": "yes"}}}})
	require.NoError(t, err)
	_, err = f.search.UpsertSearchDocument(privateCtx, knowledge.UpsertSearchDocumentInput{TeamID: f.team, OwnerProfileID: f.owners[0], SpaceID: private.MemorySpaceID.String(), SpaceGeneration: private.MemorySpaceGeneration, SourceKind: "evidence", SourceID: admitted.Evidence[0].FragmentID, SourceVersion: 1, DocumentText: "metadatafilter private"})
	require.NoError(t, err)
	privateInput := input
	privateInput.SpaceID = private.MemorySpaceID.String()
	privateInput.SpaceKind = "private"
	owned, err := f.search.recall.HydrateEvidence(privateCtx, privateInput, contract, []string{admitted.Evidence[0].FragmentID})
	require.NoError(t, err)
	require.Len(t, owned, 1)
	service := recallservice.NewRecallService(recallservice.RecallDependencies{Search: f.search.recall, DisableQueryEmbedding: true})
	request := recallservice.RecallRequest{Query: input.Query, Limit: input.Limit, MetadataFilter: input.MetadataFilter}
	for owner := range f.credentials {
		credential := f.credentials[owner]
		actor, ok := requestctx.ActorFromContext(f.actor(owner, "member"))
		require.True(t, ok)
		actor.AllowedSpaces = append(actor.AllowedSpaces, domain.MemorySpaceAccess{ID: credential.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: credential.MemorySpaceGeneration})
		recalled, err := service.Recall(requestctx.WithActor(t.Context(), actor), request)
		require.NoError(t, err)
		if owner == 0 {
			require.Len(t, recalled.Results, 1)
			require.Equal(t, admitted.Evidence[0].FragmentID, recalled.Results[0].EvidenceID)
			require.Equal(t, "private", recalled.Results[0].SpaceKind)
		} else {
			require.Empty(t, recalled.Results, "other owners cannot select A's private branch")
		}
	}
	require.Empty(t, hydrate(input), "another private occurrence must not qualify the shared root")
	foreignTeam := createLedgerTeam(t, f.admin, f.rls, "metadatafilter foreign team")
	foreignOwner := createLedgerProfile(t, f.admin, f.rls, foreignTeam, "metadatafilter foreign owner")
	foreign, err := f.knowledge.CreateIngestForTest(t.Context(), knowledge.CreateIngestInput{TeamID: foreignTeam, OwnerProfileID: foreignOwner, Evidence: []knowledge.EvidenceInput{{Content: "metadatafilter foreign shared", Metadata: map[string]any{"left": "yes", "right": "yes"}}}})
	require.NoError(t, err)
	_, err = f.search.UpsertSearchDocument(t.Context(), knowledge.UpsertSearchDocumentInput{TeamID: foreignTeam, OwnerProfileID: foreignOwner, SourceKind: "evidence", SourceID: foreign.Evidence[0].FragmentID, SourceVersion: 1, DocumentText: "metadatafilter foreign shared"})
	require.NoError(t, err)
	isolated, err := f.search.RecallEvidence(reader, input)
	require.NoError(t, err)
	require.Empty(t, isolated.Results, "matching private and foreign metadata cannot enter C's shared shortlist")
	addOccurrence := func(source topic.SourceHandle) {
		require.NoError(t, f.rls.WithTeamProfileTx(f.actor(1, "member"), f.app, f.team, f.owners[1], func(tx *gorm.DB) error {
			return tx.Exec(`INSERT INTO evidence_occurrences(team_id,occurrence_id,canonical_fragment_id,canonical_owner_profile_id,ingest_id,owner_profile_id,space_id,space_generation,evidence_index,content,content_hash,source_type,authority,source_ref,source_id,source_revision_id,labels,metadata,created_at)
     SELECT team_id,?::uuid,?::uuid,?::uuid,ingest_id,owner_profile_id,space_id,space_generation,evidence_index+1000,content,content_hash,source_type,authority,source_ref,source_id,source_revision_id,labels,metadata,clock_timestamp()
     FROM evidence_occurrences WHERE team_id=?::uuid AND occurrence_id=?::uuid`, uuid.NewString(), root.ID, f.owners[0], f.team, source.ID).Error
		}))
	}
	split := f.evidence(t, 1, "metadatafilter shared duplicate partial", map[string]any{"right": "yes"})
	addOccurrence(split)
	require.Empty(t, hydrate(input), "equalities cannot be composed across occurrences")
	complete := f.evidence(t, 1, "metadatafilter shared duplicate complete", map[string]any{"left": "yes", "right": "yes"})
	var beforeObservation time.Time
	require.NoError(t, f.admin.Raw(`SELECT clock_timestamp()`).Row().Scan(&beforeObservation))
	addOccurrence(complete)
	require.Contains(t, hydrate(input), root.ID, "C may match B's authorized shared occurrence of A's root")
	input.KnownAt = &beforeObservation
	require.Empty(t, hydrate(input), "a later observed occurrence cannot qualify historical recall")
	input.KnownAt = nil
	require.NoError(t, f.rls.WithSystemTx(t.Context(), f.admin, func(tx *gorm.DB) error {
		return tx.Exec(`UPDATE memory_spaces SET generation=generation+1 WHERE team_id=?::uuid AND id=?::uuid`, f.team, f.space).Error
	}))
	require.Empty(t, hydrate(input), "old root and occurrence generations remain fenced")
}

func TestRecallMetadataKeepsAuthorizedConflictContext(t *testing.T) {
	f := newRecallOntologyFixture(t)
	submitted := citedEvidenceRememberInput(f.team, f.owners[0], uuid.NewString(), "Alice approved the metadatafilter change.", "Alice rejected the metadatafilter change.", f.space, f.generation)
	submitted.Evidence[0].Metadata = map[string]any{"decision": "approved"}
	submitted.Evidence[1].Metadata = map[string]any{"decision": "rejected"}
	commitCitedEvidenceFixture(t, f.actor(0, "member"), f.knowledge, submitted)
	input := RecallEvidenceInput{TeamID: f.team, SpaceID: f.space, Query: "metadatafilter", Limit: 10, MetadataFilter: map[string]string{"decision": "approved"}}
	result, err := f.search.RecallEvidence(f.actor(2, "member"), input)
	require.NoError(t, err)
	require.Len(t, result.Results, 1)
	require.Equal(t, submitted.Evidence[0].FragmentID, result.Results[0].EvidenceID)
	require.Len(t, result.EvidenceConflicts, 1)
	require.Len(t, result.EvidenceConflicts[0].Positions, 2)
	t.Run("conflicting-time-inputs", func(t *testing.T) { measureConflictTimes(t, f, submitted, result.EvidenceConflicts[0]) })
}

func TestRecallMetadataEquivalenceAndKnownEvidence(t *testing.T) {
	f := newRecallOntologyFixture(t)
	texts := []string{"Atlas metadatafilter retains PostgreSQL.", "PostgreSQL retains Atlas metadatafilter.", "Atlas metadatafilter uses PostgreSQL."}
	handles := []topic.SourceHandle{
		f.evidence(t, 0, texts[0], map[string]any{"collection": "yes"}),
		f.evidence(t, 1, texts[1], map[string]any{"collection": "no"}),
		f.evidence(t, 1, texts[2], map[string]any{"collection": "yes"}),
	}
	producer, _ := f.organizer(t, map[string]string{texts[0]: "same", texts[1]: "same", texts[2]: "same"})
	_, err := producer.Organize(t.Context(), f.team, topic.OrganizationInput{OperationKey: uuid.NewString(), Sources: handles})
	require.NoError(t, err)
	input := RecallEvidenceInput{TeamID: f.team, SpaceID: f.space, Query: "metadatafilter", Limit: 10, OrganizationEnabled: true, MetadataFilter: map[string]string{"collection": "yes"}}
	for _, known := range [][]string{nil, {handles[1].ID}} {
		input.KnownEvidenceIDs = known
		result, err := f.search.RecallEvidence(f.actor(2, "member"), input)
		require.NoError(t, err)
		require.Len(t, result.Results, 1)
		hit := result.Results[0]
		require.ElementsMatch(t, []string{handles[0].ID, handles[2].ID}, append([]string{hit.EvidenceID}, hit.EquivalentEvidenceIDs...))
		require.NotContains(t, hit.EquivalentEvidenceIDs, handles[1].ID)
	}
	input.KnownEvidenceIDs = []string{handles[0].ID}
	suppressed, err := f.search.RecallEvidence(f.actor(2, "member"), input)
	require.NoError(t, err)
	require.Empty(t, suppressed.Results)
}
