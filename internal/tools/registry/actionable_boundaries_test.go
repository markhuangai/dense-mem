package registry

import (
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/httperr"
	"github.com/markhuangai/dense-mem/internal/knowledge/contract"
	recall "github.com/markhuangai/dense-mem/internal/recall/contract"
)

func TestActionableErrorBoundaries(t *testing.T) {
	for _, tc := range []struct {
		err            error
		reason, action string
	}{
		{recall.ErrInventoryInvalidInput, "invalid_request", actionCorrectInput},
		{recall.ErrInventoryAccessDenied, "authorization_required", actionAuthorization},
		{recall.ErrInvalidInput, "invalid_request", actionCorrectInput},
		{recall.ErrTopicUnavailable, "topic_unavailable", actionRefreshState},
		{domain.ErrMemoryTargetInvalid, "memory_target_required", actionCorrectInput},
		{domain.ErrMemoryWriteDenied, "memory_write_denied", actionAuthorization},
		{domain.ErrMemoryOperationErased, "operation_erased", actionStop},
		{contract.ErrSearchContractMismatch, "search_not_ready", actionContactOperator},
	} {
		data := ActionableErrorData(t.Context(), "recall_memory", fmt.Errorf("internal context: %w", tc.err))
		require.Equal(t, tc.reason, data["reason_code"])
		require.Equal(t, tc.action, data["next_action"])
		require.False(t, data["retryable"].(bool))
		require.NotContains(t, fmt.Sprint(data), "internal context")
		require.NoError(t, uuid.Validate(data["correlation_id"].(string)))
	}
	for _, tc := range []struct {
		api  httperr.ErrorCode
		want string
	}{
		{httperr.FORBIDDEN, string(domain.ErrorUnauthorizedScope)},
		{httperr.NOT_FOUND, string(domain.ErrorInvalidInput)},
		{httperr.CONFLICT, string(domain.ErrorConflict)},
		{httperr.SERVICE_UNAVAILABLE, string(domain.ErrorProviderUnavailable)},
		{httperr.VALIDATION_ERROR, string(domain.ErrorInvalidInput)},
	} {
		err := httperr.New(tc.api, "fixture diagnostic")
		err.NextAction, err.ReasonCode, err.Remediation = actionContactOperator, "operator_required", "Contact the operator."
		data := ActionableErrorData(t.Context(), "remember", err)
		require.Equal(t, tc.want, data["code"])
		require.Equal(t, err.ReasonCode, data["reason_code"])
		require.Equal(t, err.Remediation, data["remediation"])
		if tc.api == httperr.SERVICE_UNAVAILABLE {
			require.NotContains(t, data["message"], "fixture diagnostic")
		}
	}
}

func TestValidationIssueNestedPaths(t *testing.T) {
	const fallback = "/request"
	require.Equal(t, fallback, contractIssuePath(nil, fallback))
	for message, want := range map[string]string{
		"/request/evidence/0: invalid":          "/request/evidence/0",
		"/request.evidence[2].content: invalid": "/request/evidence/2/content",
		"evidence[0].a/b~c missing":             "/evidence/0/a~1b~0c",
		"/request.evidence[]: invalid":          fallback,
		"evidence[42: incomplete":               fallback,
		"operator-only-field: unknown":          fallback,
	} {
		require.Equal(t, want, contractIssuePath(errors.New(message), fallback), message)
	}
}
