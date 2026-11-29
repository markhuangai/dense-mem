package registry

import (
	"context"
	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	session "github.com/markhuangai/dense-mem/internal/session/contract"
	service "github.com/markhuangai/dense-mem/internal/session/service"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestSessionPrivateScopeAllowsTeamReadOnlyAndRejectsSharedOrMissingRead(t *testing.T) {
	team, owner, space := uuid.New(), uuid.New(), uuid.New()
	for _, test := range []struct {
		kind    domain.MemorySpaceKind
		grants  []string
		allowed bool
	}{
		{domain.MemorySpacePrivate, []string{"read", "write"}, true},
		{domain.MemorySpacePrivate, []string{"write"}, false},
		{domain.MemorySpaceTeamShared, []string{"read", "write"}, false},
		{domain.MemorySpacePrivate, []string{"read"}, true},
	} {
		ctx := requestctx.WithActor(context.Background(), requestctx.Actor{TeamID: team, OwnerID: owner, Grants: test.grants, AllowedSpaces: []domain.MemorySpaceAccess{{ID: space, Kind: test.kind, Generation: 1}}})
		scope, err := service.PrivateScope(ctx)
		if test.allowed {
			require.NoError(t, err)
			require.Equal(t, space.String(), scope.SpaceID)
		} else {
			require.ErrorIs(t, err, session.ErrUnauthorized)
		}
	}
	_, err := service.PrivateScope(context.Background())
	require.ErrorIs(t, err, session.ErrUnauthorized)
}
func TestSessionDiscoveryAndInvocationUseSameUnavailablePredicate(t *testing.T) {
	api := service.NewService(service.Dependencies{Enabled: false})
	tool := bindSessionTool(Tool{Name: ToolIngestSession, InputSchema: sessionInputSchema(), OutputSchema: sessionOutputSchema()}, Dependencies{SessionBindings: SessionBindings{Service: api}})
	require.False(t, ToolVisible(context.Background(), tool, RuntimeToolPolicy{}))
	_, err := tool.Invoke(context.Background(), "ignored", map[string]any{})
	require.ErrorIs(t, err, ErrToolDisabled)
	require.True(t, ContractToolRuntimeOptional(ToolIngestSession))
}

func TestSessionAdvertisesOrderedClosedErrorCodes(t *testing.T) {
	schema := toolMap(t)[ToolIngestSession].OutputSchema
	errorItem := schemaProperties(schema)["errors"]["items"].(map[string]any)
	require.Equal(t, []string{
		"submission_policy_rejected", "stale_input", "provider_unavailable", "provider_response_invalid",
		"input_budget_exceeded", "configuration_invalid", "idempotency_conflict", "retired_contract",
		"embedding_unavailable", "embedding_response_invalid", "commit_conflict", "database_failure",
		"request_timeout", "request_cancelled", "internal_failure",
	}, schemaProperties(errorItem)["code"]["enum"])
	failure := map[string]any{
		"code": "provider_response_invalid", "message": "Invalid provider response",
		"retryable": false, "next_action": "contact_operator", "remediation": "Contact the operator.",
	}
	receipt := map[string]any{
		"contract_version": domain.ContractVersion, "submission_id": "submission", "submission_kind": "session_ingest",
		"correlation_id": "correlation", "accepted_event_count": 1, "duplicate_event_count": 0,
		"processing_state": "failed", "search_state": "not_required", "memory_outcome": "failed",
		"events": []any{map[string]any{
			"event_id": "event", "disposition": "accepted", "processing_state": "failed", "evidence_ids": []string{},
		}},
		"errors": []any{failure},
	}
	require.NoError(t, ValidateInput(Tool{InputSchema: schema}, receipt))
	failure["code"] = "unknown_code"
	require.Error(t, ValidateInput(Tool{InputSchema: schema}, receipt))
}
