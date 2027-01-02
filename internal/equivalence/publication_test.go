package equivalence

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/equivalence/assessment"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"github.com/stretchr/testify/require"
)

func unitSource(key, text string) contract.SourceSnapshot {
	return contract.SourceSnapshot{SourceHandle: contract.SourceHandle{Kind: contract.EvidenceSource, ID: uuid.NewSHA1(uuid.NameSpaceURL, []byte(key)).String(), Version: 1}, TeamID: uuid.NewString(), SpaceID: uuid.NewString(), Generation: 1, OwnerID: "owner", Eligible: true, State: map[string]string{"content": text, "metadata": "{}"}, MeaningKey: key}
}

func unitReceipt(t *testing.T, sources []contract.SourceSnapshot) contract.OrganizationReceipt {
	t.Helper()
	receipt := contract.OrganizationReceipt{ID: uuid.NewString(), OperationKey: "unit"}
	for _, source := range sources {
		fingerprint, err := contract.SourceFingerprint(source)
		require.NoError(t, err)
		receipt.Sources = append(receipt.Sources, contract.SourceDependency{SourceHandle: source.SourceHandle, Fingerprint: fingerprint})
		receipt.Result.Outcomes = append(receipt.Result.Outcomes, contract.OrganizationOutcome{Source: source.SourceHandle, Status: "unchanged"})
	}
	return receipt
}

func TestIncompleteGroupUsesMaterializedMembership(t *testing.T) {
	a, b := unitSource("a", "Atlas uses PostgreSQL."), unitSource("b", "Atlas uses PostgreSQL.")
	group := contract.Record{ID: uuid.NewString(), Kind: contract.EvidenceGroup, Group: &contract.Group{Members: []contract.SourceHandle{a.SourceHandle, b.SourceHandle}}}
	keys := map[string]bool{contract.SourceKey(a.SourceHandle): true}
	require.False(t, incompleteGroup(a, []contract.RecordView{{Record: group}}, keys))
	require.True(t, incompleteGroup(a, []contract.RecordView{{Record: group, Current: true}}, keys))
}

func TestOrganizationDependenciesHonorTheirBound(t *testing.T) {
	ctx := contract.OrganizationContext{}
	for i := 0; i < contract.MaxDependencyRecords; i++ {
		ctx.Records = append(ctx.Records, contract.RecordView{Record: contract.Record{ID: uuid.NewSHA1(uuid.NameSpaceURL, []byte(fmt.Sprintf("dependency-%d", i))).String(), Version: 1}, Current: true})
	}
	ctx.Records = append(ctx.Records, ctx.Records[:20]...)
	ctx.Records = append(ctx.Records, contract.RecordView{Record: contract.Record{ID: uuid.NewString(), Version: 1}})
	dependencies, err := contract.OrganizationDependencies(ctx)
	require.NoError(t, err)
	require.Len(t, dependencies, contract.MaxDependencyRecords)
	for i, dependency := range dependencies {
		require.Equal(t, contract.RevisionRef{ID: ctx.Records[i].ID, Version: 1}, dependency)
	}
	ctx.Records = append(ctx.Records, contract.RecordView{Record: contract.Record{ID: uuid.NewString(), Version: 1}, Current: true})
	dependencies, err = contract.OrganizationDependencies(ctx)
	require.ErrorIs(t, err, contract.ErrInvalid)
	require.Empty(t, dependencies)
}

func TestOrganizationRequestReservesRepairBudgetForAdmittedSources(t *testing.T) {
	ctx := contract.OrganizationContext{Sources: []contract.SourceSnapshot{unitSource("large", strings.Repeat("large evidence ", 6000)), unitSource("small", "Atlas uses PostgreSQL.")}}
	limits := assessor.DefaultSemanticAssessmentLimits()
	initialProvider := assessment.NewProvider(nil, "model", limits, 300000)
	receipt := unitReceipt(t, ctx.Sources)
	full, _, err := NewService(nil, initialProvider).request(ctx, &receipt)
	require.NoError(t, err)
	measurement, err := initialProvider.Measure(full)
	require.NoError(t, err)
	limits.MaxInputTokens = measurement + 50
	limits.MaxOutputTokens = 1024
	provider := assessment.NewProvider(nil, "model", limits, 300000)
	receipt = unitReceipt(t, ctx.Sources)
	request, _, err := NewService(nil, provider).request(ctx, &receipt)
	require.NoError(t, err)
	require.Len(t, request.Items, 1)
	require.Equal(t, "s1", request.Items[0].Ref)
	require.Equal(t, "oversized", receipt.Result.Outcomes[0].Status)
	require.Equal(t, "organization_input_budget", receipt.Result.Outcomes[0].Reason)
	require.Equal(t, "unchanged", receipt.Result.Outcomes[1].Status)
	admitted, err := provider.Measure(request)
	require.NoError(t, err)
	require.LessOrEqual(t, admitted, provider.MaxInitialInputTokens())
}

func TestOrganizationFailurePreservesOnlyPreflightAmbiguity(t *testing.T) {
	receipt := unitReceipt(t, []contract.SourceSnapshot{unitSource("excluded-group", "a"), unitSource("assessed", "c")})
	receipt.Result.Outcomes[0].Status, receipt.Result.Outcomes[0].Reason = "ambiguous", "resubmit_complete_group"
	receipt.Result.Outcomes[1].Status, receipt.Result.Outcomes[1].Reason = "ambiguous", "equivalence_ambiguous"
	receipt.Result.Outcomes[1].RecordIDs = []string{uuid.NewString()}
	markFailure(&receipt, contract.ErrSourceStale)
	require.Equal(t, "stale_input", receipt.Result.FailureCode)
	require.Equal(t, "ambiguous", receipt.Result.Outcomes[0].Status)
	require.Equal(t, "resubmit_complete_group", receipt.Result.Outcomes[0].Reason)
	require.Equal(t, "failed", receipt.Result.Outcomes[1].Status)
	require.Equal(t, "stale_input", receipt.Result.Outcomes[1].Reason)
	require.Empty(t, receipt.Result.Outcomes[1].RecordIDs)
}

func TestOrganizationRejectsRequestAuthorityAndMissingConfiguration(t *testing.T) {
	service := NewService(nil, nil)
	_, err := service.Organize(requestctx.WithActor(context.Background(), requestctx.Actor{}), uuid.NewString(), contract.OrganizationInput{})
	require.ErrorIs(t, err, contract.ErrUnauthorized)
	_, err = service.Organize(context.Background(), uuid.NewString(), contract.OrganizationInput{})
	var organizationError *OrganizationError
	require.ErrorAs(t, err, &organizationError)
	require.Equal(t, "configuration_invalid", organizationError.Code)
	receipt := unitReceipt(t, []contract.SourceSnapshot{unitSource("a", "a")})
	markFailure(&receipt, contract.ErrConflict)
	require.Equal(t, "commit_conflict", receipt.Result.FailureCode)
	require.Equal(t, "failed", receipt.Result.Outcomes[0].Status)
}
