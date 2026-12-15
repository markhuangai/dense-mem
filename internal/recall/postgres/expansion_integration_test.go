//go:build integration

package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/recall"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
)

func testScopedEvidenceExpansion(t *testing.T) {
	f := newRecallOntologyFixture(t)
	seed := f.evidence(t, 0, "Launchcode cytomorphism hyperthermia characteristically intercontinental internationalization", nil)
	objection := f.evidence(t, 1, "Cytomorphism disproves the original hypothesis through bridgingtest.", nil)
	f.evidence(t, 1, "Bridgingtest appears only past the first hop.", nil)
	for i := range peersPerBridge + 1 {
		f.evidence(t, 2, fmt.Sprintf("Hyperthermia characteristically intercontinental internationalization also occurs in unrelated work %d.", i), nil)
	}
	topicPeer := f.evidence(t, 2, "Independent trial observation.", nil)
	def := topic.Record{ID: uuid.NewString(), Kind: topic.Topic, Definition: &topic.Definition{Key: "clinical trial", Label: "Clinical trial"}}
	f.publication(t, def, f.assignment(t, def.ID, seed), f.assignment(t, def.ID, topicPeer))
	private := &domain.Credential{
		ID: uuid.New(), TeamID: uuid.MustParse(f.team), Name: "private bridge fixture",
		KeyHash: "synthetic-" + uuid.NewString(), KeyPrefix: uuid.NewString()[:24],
		KeySuffix: "test", Scopes: []string{"read", "write"},
	}
	require.NoError(t, access.NewCredentialRepository(f.admin, f.rls, nil).CreateCredential(t.Context(), private))
	privateScope := requestctx.WithAllowedSpaces(t.Context(), []domain.MemorySpaceAccess{
		{ID: private.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: private.MemorySpaceGeneration},
	})
	forbiddenPrivate := addExpansionDocument(t, privateScope, f, f.team, private.OwnerID.String(),
		private.MemorySpaceID.String(), private.MemorySpaceGeneration, "Cytomorphism is under embargo in Private.")
	foreign := createLedgerTeam(t, f.admin, f.rls, "foreign bridge fixture")
	foreignOwner := createLedgerProfile(t, f.admin, f.rls, foreign, "foreign source owner")
	forbiddenForeign := addExpansionDocument(t, t.Context(), f, foreign, foreignOwner, "", 0, "Cytomorphism in another team.")
	input := RecallEvidenceInput{TeamID: f.team, SpaceKind: "team_shared", SpaceID: f.space, Query: "Launchcode", Limit: 10, OrganizationEnabled: true}
	ctx := f.actor(0, "member")
	ordinary, err := f.search.RecallEvidence(ctx, input)
	require.NoError(t, err)
	require.Len(t, ordinary.Results, 1)
	require.Equal(t, seed.ID, ordinary.Results[0].EvidenceID)

	input.ExpansionEnabled = true
	input.LengthFirst = true
	legacy, err := f.search.RecallEvidence(ctx, input)
	require.NoError(t, err)
	var legacyIDs []string
	for _, hit := range legacy.Results {
		legacyIDs = append(legacyIDs, hit.EvidenceID)
	}
	require.Contains(t, legacyIDs, seed.ID)
	require.NotContains(t, legacyIDs, objection.ID)
	input.LengthFirst = false
	expanded, err := f.search.RecallEvidence(ctx, input)
	require.NoError(t, err)
	paths := map[string]string{}
	for _, hit := range expanded.Results {
		require.NotContains(t, []string{forbiddenPrivate, forbiddenForeign}, hit.EvidenceID)
		if hit.Bridge != nil {
			require.Equal(t, seed.ID, hit.Bridge.SeedID)
			require.Equal(t, "Launchcode cytomorphism hyperthermia characteristically intercontinental internationalization", hit.Bridge.SeedExcerpt)
			paths[hit.EvidenceID] = hit.Bridge.TopicID + hit.Bridge.Term
		}
	}
	require.Equal(t, map[string]string{objection.ID: "cytomorphism", topicPeer.ID: def.ID}, paths)
	require.Len(t, expanded.Results, 3)

	input.KnownEvidenceIDs = []string{objection.ID}
	input.TopicIDs = []string{def.ID}
	filtered, err := f.search.RecallEvidence(ctx, input)
	require.NoError(t, err)
	require.Len(t, filtered.Results, 2)
	require.ElementsMatch(t, []string{seed.ID, topicPeer.ID}, []string{filtered.Results[0].EvidenceID, filtered.Results[1].EvidenceID})

	input.KnownEvidenceIDs, input.TopicIDs = nil, nil
	now := time.Now().UTC()
	input.KnownAt = &now
	historical, err := f.search.RecallEvidence(ctx, input)
	require.NoError(t, err)
	var ids []string
	for _, hit := range historical.Results {
		ids = append(ids, hit.EvidenceID)
	}
	require.ElementsMatch(t, []string{seed.ID, objection.ID}, ids)
	testExpansionPressure(t, f, forbiddenPrivate, forbiddenForeign)
}

func addExpansionDocument(t *testing.T, ctx context.Context, f *recallOntologyFixture, team, owner, space string, generation int64, content string) string {
	t.Helper()
	ingest, err := f.knowledge.CreateIngestForTest(ctx, knowledge.CreateIngestInput{TeamID: team, OwnerProfileID: owner, SpaceID: space, SpaceGeneration: generation,
		IdempotencyKey: uuid.NewString(), RequestHash: sha256Hex(content),
		Evidence: []knowledge.EvidenceInput{{Content: content, SourceType: "document", ForceInsert: true}}})
	require.NoError(t, err)
	id := ingest.Evidence[0].FragmentID
	_, err = f.search.UpsertSearchDocument(ctx, knowledge.UpsertSearchDocumentInput{TeamID: team, OwnerProfileID: owner, SpaceID: space, SpaceGeneration: generation,
		SourceKind: "evidence", SourceID: id, SourceVersion: 1, DocumentText: content})
	require.NoError(t, err)
	return id
}

func testExpansionPressure(t *testing.T, f *recallOntologyFixture, private, foreign string) {
	ctx := f.actor(0, "member")
	for i := range 198 {
		f.evidence(t, i%3, fmt.Sprintf("Pressurecode %d", i), nil)
	}
	first := f.evidence(t, 0, "Pressurecode pressurecode pressurecode cytomorphism unmatchedprobe hyperthermia distinctprobe", nil)
	second := f.evidence(t, 1, "Pressurecode pressurecode cytomorphism distinctprobe", nil)
	peer := f.evidence(t, 2, "Cytomorphism distinctprobe", nil)
	other := f.evidence(t, 1, "Distinctprobe measured.", nil)
	run := func(profile recallcontract.EvaluationProfile, known ...string) ([]string, string) {
		var buf bytes.Buffer
		protector := observability.NewCredentialProtector()
		logger := observability.NewConsoleWithProtector(slog.LevelDebug, protector, &buf)
		api := recall.NewRecallService(recall.RecallDependencies{Search: f.search.recall, Logger: logger, DiagnosticProtector: protector, DisableQueryEmbedding: true, ExpansionEnabled: profile.Expansion(), EvaluationProfile: profile, TopicMaintenanceConfig: evidenceOnlyTopicConfig(true)})
		result, err := api.Recall(ctx, recall.RecallRequest{Query: "Pressurecode", Limit: 50, KnownEvidenceIDs: known})
		require.NoError(t, err)
		var ids []string
		for _, hit := range result.Results {
			ids = append(ids, hit.EvidenceID)
		}
		for _, id := range []string{private, foreign} {
			require.NotContains(t, ids, id)
			require.NotContains(t, buf.String(), id)
		}
		return ids, buf.String()
	}
	control, _ := run("b")
	require.Len(t, control, 50)
	require.Equal(t, []string{first.ID, second.ID}, control[:2])
	require.NotContains(t, control, peer.ID)
	ids, logs := run("e")
	require.Len(t, ids, 50)
	require.Equal(t, control[:4], ids[:4])
	require.Contains(t, []string{peer.ID, other.ID}, ids[4])
	require.NotContains(t, ids[:5], control[4])
	require.NotContains(t, ids[:10], control[9])
	chunks := map[string][]observability.DiagnosticBodyChunk{}
	events := map[string]string{}
	selected := false
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		var row struct {
			Event string                            `json:"msg"`
			Level string                            `json:"level"`
			Team  string                            `json:"team_id"`
			Space string                            `json:"space_id"`
			ID    string                            `json:"diagnostic_capture_id"`
			Chunk observability.DiagnosticBodyChunk `json:"payload_chunk"`
			IDs   []string                          `json:"evidence_ids"`
		}
		require.NoError(t, json.Unmarshal([]byte(line), &row))
		switch row.Event {
		case "recall_expansion_candidates", "recall_ranked_candidates":
			require.Equal(t, "DEBUG", row.Level)
			require.Equal(t, f.team, row.Team)
			require.Equal(t, f.space, row.Space)
			require.NotEmpty(t, row.ID)
			events[row.ID] = row.Event
			chunks[row.ID] = append(chunks[row.ID], row.Chunk)
		case "recall_expansion_selected":
			require.Equal(t, "DEBUG", row.Level)
			require.Equal(t, ids, row.IDs)
			selected = true
		}
	}
	require.True(t, selected)
	payload := map[string]string{}
	for id, parts := range chunks {
		var body strings.Builder
		for i, part := range parts {
			require.Equal(t, i, part.Index)
			require.Equal(t, len(parts), part.Count)
			require.Equal(t, "captured", part.State)
			require.LessOrEqual(t, len(part.Body), 2048)
			require.Equal(t, parts[0].SHA256, part.SHA256)
			body.WriteString(part.Body)
		}
		require.Equal(t, parts[0].OriginalBytes, body.Len())
		require.LessOrEqual(t, body.Len(), 16<<20)
		require.Equal(t, parts[0].SHA256, strings.TrimPrefix(sha256Hex(body.String()), "sha256:"))
		payload[events[id]] = body.String()
	}
	var candidates struct {
		Seeds []string                        `json:"seed_ids"`
		Paths []recallcontract.EvidenceBridge `json:"paths"`
	}
	raw := payload["recall_expansion_candidates"]
	require.Contains(t, raw, "no_eligible_peer")
	require.Contains(t, raw, "high_fanout")
	require.NoError(t, json.Unmarshal([]byte(raw), &candidates))
	require.Equal(t, control[:5], candidates.Seeds)
	support := map[string]int{}
	for _, path := range candidates.Paths {
		if path.EvidenceID == peer.ID {
			support[path.SeedID]++
		}
	}
	require.Equal(t, map[string]int{first.ID: 2, second.ID: 2}, support)
	var ranked struct{ Order, Selected []string }
	require.NoError(t, json.Unmarshal([]byte(payload["recall_ranked_candidates"]), &ranked))
	require.Len(t, ranked.Order, 200)
	require.Equal(t, ids, ranked.Selected)
	require.Contains(t, ranked.Order, peer.ID)
	organizer, _ := f.organizer(t, map[string]string{"Cytomorphism distinctprobe": "same", "Distinctprobe measured.": "same"})
	publication, err := organizer.Organize(t.Context(), f.team, topic.OrganizationInput{OperationKey: uuid.NewString(), Sources: []topic.SourceHandle{peer, other}})
	require.NoError(t, err)
	require.Empty(t, publication.FailureCode)
	require.NotNil(t, publication.Publication)
	grouped, _ := run("e")
	require.NotEqual(t, slices.Contains(grouped, peer.ID), slices.Contains(grouped, other.ID))
	excluded, _ := run("e", peer.ID)
	require.NotContains(t, excluded, peer.ID)
	require.NotContains(t, excluded, other.ID)
}
