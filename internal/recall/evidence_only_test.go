package recall

import (
	"bytes"
	"errors"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	searchcontract "github.com/markhuangai/dense-mem/internal/search/contract"
	"github.com/stretchr/testify/require"
)

func TestRecallRequiresNonblankQuery(t *testing.T) {
	service := NewRecallService(RecallDependencies{})
	for _, query := range []string{"", "  ", "\t"} {
		_, err := service.Recall(t.Context(), RecallRequest{Query: query, KnownEvidenceIDs: []string{uuid.NewString()}})
		require.ErrorIs(t, err, recallcontract.ErrInvalidInput)
	}
}

func TestRecallBindsActorAndMetadata(t *testing.T) {
	team, owner, shared := uuid.New(), uuid.New(), uuid.New()
	evidence := uuid.NewString()
	fixture := &recallSearchStub{
		contract: &searchcontract.ActiveSearchContract{EmbeddingDimensions: 3, EmbeddingModel: "test-model"},
		result:   &recallcontract.RecallEvidenceResult{SearchState: "current", Results: []recallcontract.RecallEvidenceHit{{TeamID: team.String(), EvidenceID: evidence, Context: "exact Evidence", Source: "document:1", SourceType: "document"}}},
	}
	provider := &recallProviderStub{available: true, model: "test-model", dims: 3, vector: []float32{1, 0, 0}}
	var logs bytes.Buffer
	svc := NewRecallService(RecallDependencies{Search: fixture, Provider: provider, EquivalenceMaintenanceConfig: recallEquivalenceConfigStub{enabled: true}, Logger: observability.NewConsoleWithProtector(slog.LevelDebug, nil, &logs)})
	ctx := requestctx.WithActor(t.Context(), requestctx.Actor{TeamID: team, OwnerID: owner, AllowedSpaces: []domain.MemorySpaceAccess{{ID: shared, Kind: domain.MemorySpaceTeamShared}}})
	result, err := svc.Recall(ctx, RecallRequest{Query: " exact ", MetadataFilter: map[string]string{"π.dot/[]": "  Café 🧭  "}})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"π.dot/[]": "  Café 🧭  "}, fixture.input.MetadataFilter)
	require.Contains(t, logs.String(), "recall_metadata_selected")
	require.NotEmpty(t, result.RecallID)
	require.Contains(t, logs.String(), result.RecallID)
	require.Contains(t, logs.String(), evidence)
	require.Contains(t, logs.String(), `"metadata_filter_count":1`)
	require.Contains(t, logs.String(), `"evidence_ids":["`+evidence+`"]`)
	require.Equal(t, team.String(), fixture.input.TeamID)
	require.Equal(t, shared.String(), fixture.input.SpaceID)
	require.Equal(t, []float32{1, 0, 0}, fixture.input.QueryEmbedding)
	require.Equal(t, "exact", provider.query)
	require.Equal(t, "exact Evidence", result.Results[0].Context)
	require.Empty(t, result.Degradations)
}

func TestRecallMetadataRejectsBeforeDependenciesAndClonesInput(t *testing.T) {
	svc := NewRecallService(RecallDependencies{})
	for _, filter := range []map[string]string{{}, {"contract_authority": "primary"}, {"invalid": "\x00"}} {
		_, err := svc.Recall(t.Context(), RecallRequest{Query: "needle", MetadataFilter: filter})
		require.ErrorIs(t, err, recallcontract.ErrInvalidInput)
	}
	original := map[string]string{"key": " exact "}
	normalized := normalizeRecallRequest(RecallRequest{Query: "needle", MetadataFilter: original})
	original["key"] = "changed"
	require.Equal(t, " exact ", normalized.MetadataFilter["key"])
	normalized.MetadataFilter["key"] = "normalized changed"
	require.Equal(t, "changed", original["key"])
	require.Nil(t, normalizeRecallRequest(RecallRequest{Query: "needle"}).MetadataFilter)
}

func TestRecallGroupingConfigurationFailurePreservesEligibleEvidence(t *testing.T) {
	team, owner := uuid.New(), uuid.New()
	id := uuid.NewString()
	for _, kind := range []domain.MemorySpaceKind{domain.MemorySpaceTeamShared, domain.MemorySpacePrivate} {
		t.Run(string(kind), func(t *testing.T) {
			fixture := &recallSearchStub{
				contract: &searchcontract.ActiveSearchContract{},
				result: &recallcontract.RecallEvidenceResult{SearchState: "current", Results: []recallcontract.RecallEvidenceHit{
					{TeamID: team.String(), EvidenceID: id, Context: "Authorized note."},
				}},
			}
			service := NewRecallService(RecallDependencies{
				Search: fixture, DisableQueryEmbedding: true,
				EquivalenceMaintenanceConfig: recallEquivalenceConfigStub{err: errors.New("unavailable settings")},
			})
			ctx := requestctx.WithActor(t.Context(), requestctx.Actor{TeamID: team, OwnerID: owner,
				AllowedSpaces: []domain.MemorySpaceAccess{{ID: uuid.New(), Kind: kind, Generation: 1}}})
			result, err := service.Recall(ctx, RecallRequest{Query: "note"})
			require.NoError(t, err)
			require.False(t, fixture.input.OrganizationEnabled)
			require.Len(t, result.Results, 1)
			require.Equal(t, id, result.Results[0].EvidenceID)
			if kind == domain.MemorySpaceTeamShared {
				require.Len(t, result.Degradations, 1)
				require.Equal(t, "equivalence_unavailable", result.Degradations[0].Code)
				require.True(t, result.Degradations[0].Optional)
			} else {
				require.Empty(t, result.Degradations)
			}
		})
	}
}
