//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	auditapp "github.com/markhuangai/dense-mem/internal/audit"
	auditpostgres "github.com/markhuangai/dense-mem/internal/audit/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	organization "github.com/markhuangai/dense-mem/internal/equivalence"
	"github.com/markhuangai/dense-mem/internal/equivalence/assessment"
	equivalence "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	recallservice "github.com/markhuangai/dense-mem/internal/recall"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/settings"
	settingspostgres "github.com/markhuangai/dense-mem/internal/settings/postgres"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type equivalenceRetryDecision struct{}

func (*equivalenceRetryDecision) DecisionRuntimeConfig(context.Context) (domain.DecisionRuntimeConfig, error) {
	return domain.DecisionRuntimeConfig{Revision: "equivalence-retry", Effective: domain.DecisionTasks{EvidenceEquivalence: true}}, nil
}

func (d *equivalenceRetryDecision) Decide(_ context.Context, request modelprovider.DecisionRequest) (modelprovider.DecisionResult, error) {
	answers := make(map[string]modelprovider.DecisionAnswer)
	for _, group := range request.Groups {
		for _, question := range group.Questions {
			probability := 0.99
			answers[question.Name] = modelprovider.DecisionAnswer{Type: modelprovider.DecisionPredicate, Probability: &probability}
		}
	}
	return modelprovider.DecisionResult{Answers: answers}, nil
}

func TestRecallEquivalenceMaintenanceFailureRetryAndCoverage(t *testing.T) {
	f := newRecallEquivalenceFixture(t)
	ctx := context.Background()
	texts := []string{"Atlas stores data in PostgreSQL.", "PostgreSQL is Atlas's data store."}
	handles := []equivalence.SourceHandle{f.evidence(t, 0, texts[0], nil), f.evidence(t, 1, texts[1], nil)}
	config := settings.NewAppConfigService(settingspostgres.NewAppConfigRepository(f.app, f.rls), nil)
	_, err := config.UpdateEquivalenceMaintenanceSettings(ctx, map[string]string{
		domain.AppConfigEquivalenceMaintenanceEnabled: "true", domain.AppConfigEquivalenceMaintenanceModel: "fixture-model",
		domain.AppConfigEquivalenceMaintenanceContextWindow: "300000",
	}, "control", "", "")
	require.NoError(t, err)
	_, err = config.UpdateGeneralSettings(ctx, map[string]string{domain.AppConfigTimezone: "UTC"}, "control", "", "")
	require.NoError(t, err)
	policy, err := config.EquivalenceMaintenanceRuntimeConfig(ctx)
	require.NoError(t, err)
	window, err := f.groupStore.EnsureMaintenanceWindow(ctx, policy, time.Now().UTC())
	require.NoError(t, err)
	turn, err := f.groupStore.ClaimMaintenanceTurn(ctx, window.ID, time.Now().UTC(), time.Minute)
	require.NoError(t, err)
	require.NotNil(t, turn)
	_, err = f.groupStore.DiscoverMaintenance(ctx, *turn, equivalence.MaintenancePageSize)
	require.NoError(t, err)
	require.NoError(t, f.groupStore.ReleaseMaintenanceTurn(ctx, *turn))
	var missingDocument string
	require.NoError(t, f.rls.WithSystemTx(ctx, f.app, func(tx *gorm.DB) error {
		return tx.Raw(`UPDATE search_documents SET embedding=NULL,search_state='pending'
			WHERE team_id=?::uuid AND source_id=?::uuid RETURNING search_document_id::text`, f.team, handles[0].ID).Row().Scan(&missingDocument)
	}))
	decisions := &equivalenceRetryDecision{}
	service := organization.NewMaintenanceService(organization.MaintenanceDependencies{
		Repository: f.groupStore, Config: config, DefaultModel: "fixture-model", ProviderTimeout: time.Minute,
		Equivalence: f.groupStore, Decisions: decisions, DecisionSettings: decisions,
		Audit: auditapp.New(auditpostgres.NewStore(f.app, f.rls)),
		Organizer: func(_ string, _ int64, accounting assessment.AttemptAccounting) *organization.Service {
			organizer, _ := f.organizerWithAccounting(t, nil, false, accounting)
			return organizer
		},
	})
	failed, err := service.Command(ctx, domain.EquivalenceMaintenanceCommand{Action: "run", OperationKey: uuid.NewString(), MaxBatches: 1}, "", "")
	require.NoError(t, err)
	progress, err := service.RunTurn(ctx)
	require.True(t, progress)
	require.Error(t, err)
	status, err := service.Status(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, status.Equivalence.Failed)
	require.EqualValues(t, 1, status.Equivalence.Completed, "a missing vector cannot fail a healthy sibling")
	require.False(t, status.CoverageComplete)
	retryable, err := f.groupStore.MaintenanceRunRetryable(ctx, failed.ID)
	require.NoError(t, err)
	require.True(t, retryable)
	completeSearchDocumentsForTest(t, f.search, f.team, map[string][]float32{missingDocument: {1, 0, 0}})
	retry, err := service.Command(ctx, domain.EquivalenceMaintenanceCommand{Action: "retry", OperationKey: uuid.NewString(), RetryRunID: failed.ID, MaxBatches: 1}, "", "")
	require.NoError(t, err)
	progress, err = service.RunTurn(ctx)
	require.True(t, progress)
	require.NoError(t, err)
	var selected []byte
	require.NoError(t, f.admin.Raw(`SELECT sources FROM equivalence_maintenance_batches WHERE run_id=?::uuid AND batch_kind='equivalence'`, retry.ID).Row().Scan(&selected))
	var retried []equivalence.SourceHandle
	require.NoError(t, json.Unmarshal(selected, &retried))
	require.Equal(t, []equivalence.SourceHandle{handles[0]}, retried)
	status, err = service.Status(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 2, status.Equivalence.Completed)
	require.True(t, status.CoverageComplete)
	grouped, err := f.search.RecallEvidence(f.actor(2, "member"), RecallEvidenceInput{TeamID: f.team, SpaceID: f.space, Query: "PostgreSQL", Limit: 3, OrganizationEnabled: true})
	require.NoError(t, err)
	require.Len(t, grouped.Results, 1)
	require.Len(t, grouped.Results[0].EquivalentEvidenceIDs, 1)
	require.ElementsMatch(t, []string{handles[0].ID, handles[1].ID}, []string{grouped.Results[0].EvidenceID, grouped.Results[0].EquivalentEvidenceIDs[0]})
}

func TestRecallEquivalenceGroupingKnownIDsAndStaleSources(t *testing.T) {
	f := newRecallEquivalenceFixture(t)
	texts := []string{"Atlas stores data in PostgreSQL.", "PostgreSQL is Atlas's datastore.", "Atlas stores data in PostgreSQL and Redis."}
	handles := []equivalence.SourceHandle{}
	meanings := map[string]string{}
	for i, text := range texts {
		handles = append(handles, f.evidence(t, i, text, nil))
		meanings[text] = "storage"
	}
	meanings[texts[2]] = "storage-and-cache"
	service, calls := f.organizer(t, meanings)
	_, err := service.Organize(context.Background(), f.team, equivalence.OrganizationInput{EquivalenceOnly: true, OperationKey: "equivalence:" + uuid.NewString(), Sources: handles})
	require.NoError(t, err)
	beforeCalls := calls.Load()
	input := RecallEvidenceInput{TeamID: f.team, Query: "PostgreSQL", Limit: 3, SpaceID: f.space, OrganizationEnabled: true}
	grouped, err := f.search.RecallEvidence(f.actor(2, "member"), input)
	require.NoError(t, err)
	require.Len(t, grouped.Results, 2)
	var duplicateID string
	for _, hit := range grouped.Results {
		if len(hit.EquivalentEvidenceIDs) > 0 {
			require.Len(t, hit.EquivalentEvidenceIDs, 1)
			duplicateID = hit.EquivalentEvidenceIDs[0]
		}
	}
	require.NotEmpty(t, duplicateID)
	for _, knownID := range []string{duplicateID, strings.ToUpper(duplicateID), strings.ReplaceAll(duplicateID, "-", ""), "{" + duplicateID + "}", "urn:uuid:" + duplicateID} {
		input.KnownEvidenceIDs = []string{knownID}
		known, err := f.search.RecallEvidence(f.actor(2, "member"), input)
		require.NoError(t, err)
		require.Empty(t, known.Degradations)
		require.Len(t, known.Results, 1)
		require.Equal(t, handles[2].ID, known.Results[0].EvidenceID)
	}
	input.KnownEvidenceIDs = []string{uuid.NewString()}
	unknown, err := f.search.RecallEvidence(f.actor(2, "member"), input)
	require.NoError(t, err)
	require.Len(t, unknown.Results, 2)
	_, err = f.knowledge.RetractEvidence(f.actor(2, "member"), knowledge.RetractEvidenceInput{TeamID: f.team, OwnerProfileID: f.owners[2], EvidenceIDs: []string{handles[0].ID}, Reason: "wrong owner regression", IdempotencyKey: uuid.NewString(), RequestHash: sha256Hex("wrong owner")})
	require.Error(t, err)
	_, err = f.knowledge.RetractEvidence(f.actor(0, "member"), knowledge.RetractEvidenceInput{TeamID: f.team, OwnerProfileID: f.owners[0], EvidenceIDs: []string{handles[0].ID}, Reason: "withdraw source", IdempotencyKey: uuid.NewString(), RequestHash: sha256Hex("withdraw source")})
	require.NoError(t, err)
	input.KnownEvidenceIDs = []string{handles[0].ID}
	stale, err := f.search.RecallEvidence(f.actor(2, "member"), input)
	require.NoError(t, err)
	require.Len(t, stale.Results, 2)
	for _, hit := range stale.Results {
		require.Empty(t, hit.EquivalentEvidenceIDs)
		require.NotEqual(t, handles[0].ID, hit.EvidenceID)
	}
	require.Contains(t, degradationCodes(stale.Degradations), "equivalence_stale")
	require.Equal(t, beforeCalls, calls.Load(), "Recall cannot invoke organization assessment")
}

func TestRecallEquivalenceOptionalFailureAndRequiredFailureRemainDistinct(t *testing.T) {
	f := newRecallEquivalenceFixture(t)
	f.evidence(t, 0, "Atlas uses PostgreSQL.", nil)
	input := RecallEvidenceInput{TeamID: f.team, Query: "PostgreSQL", Limit: 1, SpaceID: f.space, OrganizationEnabled: true}
	reader := f.search.recall.organizationReader
	f.search.recall.WithOrganizationReader(func() OrganizationReader {
		return func(ctx context.Context, tx *gorm.DB, team string, input equivalence.RecallReadInput) (equivalence.RecallOrganization, error) {
			return equivalence.RecallOrganization{}, tx.Exec("SELECT deliberately_missing_equivalence_function()").Error
		}
	})
	result, err := f.search.RecallEvidence(f.actor(2, "member"), input)
	require.NoError(t, err)
	require.Len(t, result.Results, 1)
	require.Contains(t, degradationCodes(result.Degradations), "equivalence_unavailable")
	f.search.recall.WithOrganizationReader(reader)
	ctx, cancel := context.WithCancel(f.actor(2, "member"))
	cancel()
	result, err = f.search.RecallEvidence(ctx, input)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, result)
	_, err = reader()(f.actor(2, "member"), nil, f.team, equivalence.RecallReadInput{SpaceID: f.space})
	require.Error(t, err)
	foreignTeam := createLedgerTeam(t, f.admin, f.rls, "foreign equivalence recall")
	result, err = f.search.RecallEvidence(f.actor(2, "member"), RecallEvidenceInput{TeamID: foreignTeam, Query: "PostgreSQL", OrganizationEnabled: true})
	require.True(t, result == nil || len(result.Results) == 0)
	if err != nil {
		require.False(t, errors.Is(err, context.Canceled))
	}
}

func degradationCodes(values []recallcontract.RecallDegradationResult) []string {
	codes := []string{}
	for _, value := range values {
		codes = append(codes, value.Code)
	}
	return codes
}

func TestRecallEquivalenceAlternatesDoNotInflateResults(t *testing.T) {
	f := newRecallEquivalenceFixture(t)
	handles := []equivalence.SourceHandle{f.evidence(t, 0, "Atlas stores data in PostgreSQL.", nil), f.evidence(t, 1, "PostgreSQL is Atlas's datastore.", nil)}
	producer, _ := f.organizer(t, map[string]string{"Atlas stores data in PostgreSQL.": "same", "PostgreSQL is Atlas's datastore.": "same"})
	_, err := producer.Organize(context.Background(), f.team, equivalence.OrganizationInput{EquivalenceOnly: true, OperationKey: "equivalence:" + uuid.NewString(), Sources: handles})
	require.NoError(t, err)
	result, err := f.search.RecallEvidence(f.actor(2, "member"), RecallEvidenceInput{TeamID: f.team, SpaceID: f.space, Query: "PostgreSQL", Limit: 1, OrganizationEnabled: true})
	require.NoError(t, err)
	require.Len(t, result.Results, 1)
	hit := result.Results[0]
	refs := recallservice.SelectionRefs(&recallcontract.RecallResult{Results: []recallcontract.RecallResultItem{{EvidenceID: hit.EvidenceID, EquivalentEvidenceIDs: hit.EquivalentEvidenceIDs, Rank: hit.Rank}}})
	require.Len(t, hit.EquivalentEvidenceIDs, 1)
	require.Len(t, refs, 2)
	require.Equal(t, hit.EvidenceID, refs[0].ID)
	require.Equal(t, hit.EvidenceID, refs[1].EquivalentTo)
	require.Equal(t, hit.EquivalentEvidenceIDs[0], refs[1].ID)
}
