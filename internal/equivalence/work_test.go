package equivalence

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
)

func TestMaintenanceRetryRequiresEveryExchangeToBeTransient(t *testing.T) {
	clientError := func(status int) error {
		return &modelprovider.ProviderError{FailureClass: modelprovider.ProviderFailureClassHTTPClient, StatusCode: status}
	}
	timeout := clientError(408)
	for _, tc := range []struct {
		cause          error
		reason, remedy string
	}{
		{clientError(401), "provider_authentication_failed", "credentials"},
		{clientError(403), "provider_permission_denied", "access"},
		{clientError(429), "provider_quota_exhausted", "credit"},
		{&modelprovider.DecisionInputBudgetError{}, "configured_context_limit", "before dispatch"},
		{&modelprovider.DecisionInputLimit{}, "reported_context_limit", "HTTP 200"},
		{&modelprovider.ProviderError{ContextRejected: true}, "provider_context_rejected", "request size"},
		{contract.ErrAccounting, "accounting_unavailable", "database"},
		{contract.ErrSourceStale, "stale_input", "newer published result"},
		{contract.ErrLeaseLost, "lease_lost", "may have processed"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			mixed := &modelprovider.DecisionExchangeFailures{Primary: timeout, Failures: []error{timeout, fmt.Errorf("second exchange: %w", tc.cause)}}
			failure := workFailure(mixed)
			require.Equal(t, contract.WorkFailure{Reason: tc.reason}, failure)
			require.Contains(t, workRemedy(failure.Reason), tc.remedy)
		})
	}
	require.Equal(t, contract.WorkFailure{Reason: "provider_timeout", Transient: true}, workFailure(&modelprovider.DecisionExchangeFailures{Primary: timeout, Failures: []error{timeout, context.DeadlineExceeded}}))
	require.True(t, workFailure(&modelprovider.ProviderError{StatusCode: 529}).Transient)
	require.False(t, workFailure(&modelprovider.ProviderError{StatusCode: 501}).Transient)
	require.ErrorIs(t, maintenanceStorageError(contract.ErrAccounting, context.DeadlineExceeded), contract.ErrAccounting)
}

func TestDecisionLimitsDeduplicateWithoutDisclosingOtherItems(t *testing.T) {
	budget := &modelprovider.DecisionInputBudgetError{Scope: "question", Observed: 101, Limit: 100}
	reported := &modelprovider.DecisionInputLimit{Exchange: 2, Estimated: 87, Reported: 105, Limit: 100, References: []string{"a"}}
	claim := contract.MaintenanceClaim{}
	captureDecisionLimit(&claim, errors.Join(fmt.Errorf("packing: %w", budget), &modelprovider.DecisionExchangeFailures{Primary: reported, Failures: []error{reported, budget, reported}}))
	require.Len(t, claim.LimitFailures, 2)
	for _, key := range []string{"b", "a"} {
		require.Equal(t, []contract.DecisionLimit{{Scope: "question", Estimated: 101, Limit: 100}, {Exchange: 2, Estimated: 87, Reported: 105, Limit: 100, Affected: key == "a"}}, itemLimits(claim.LimitFailures, key))
	}
	require.Equal(t, []string{"a"}, claim.LimitFailures[1].References)
}

func TestMaintenanceSchedulerProtectsFailureContext(t *testing.T) {
	const secret = "synthetic-operator-secret"
	var output bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&output, nil))
	service := NewMaintenanceService(MaintenanceDependencies{Diagnostics: MaintenanceDiagnosticCapture{protector: observability.NewCredentialProtector(secret)}})
	scheduler := NewMaintenanceScheduler(service, logger)
	for _, code := range []string{"40001", "invalid", "42!00"} {
		output.Reset()
		cause := &pgconn.PgError{Code: code, Message: "transaction aborted " + secret}
		err := wrapMaintenanceTurnError("run", "batch", "team", "discovery", cause)
		scheduler.logTurnFailure(t.Context(), err)
		require.NotContains(t, output.String(), secret)
		var fields map[string]any
		require.NoError(t, json.Unmarshal(output.Bytes(), &fields))
		require.Subset(t, fields, map[string]any{"run_id": "run", "batch_id": "batch", "team_id": "team", "stage": "discovery", "error_code": "maintenance_turn_failed"})
		if code == "40001" {
			require.Equal(t, "postgres", fields["failure_class"])
			require.Equal(t, code, fields["sqlstate"])
		} else {
			require.NotContains(t, fields, "sqlstate")
		}
	}
}
