package equivalence

import (
	"context"
	"errors"
	"net"
	"slices"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/assessor"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
)

func captureDecisionLimit(c *contract.MaintenanceClaim, err error) {
	// Joined item errors may point at the same atomic task. Retain each
	// rejected exchange only once, including concurrent non-primary failures.
	switch e := err.(type) {
	case *modelprovider.DecisionExchangeFailures:
		for _, cause := range e.Failures {
			captureDecisionLimit(c, cause)
		}
	case interface{ Unwrap() []error }:
		for _, cause := range e.Unwrap() {
			captureDecisionLimit(c, cause)
		}
	case *modelprovider.DecisionInputBudgetError:
		for _, previous := range c.LimitFailures {
			if previous.Scope == e.Scope && previous.Estimated == e.Observed && previous.Limit == e.Limit {
				return
			}
		}
		c.LimitFailures = append(c.LimitFailures, contract.DecisionLimit{Scope: e.Scope, Estimated: e.Observed, Limit: e.Limit})
	case *modelprovider.DecisionInputLimit:
		for _, previous := range c.LimitFailures {
			if previous.Exchange == e.Exchange && previous.Estimated == e.Estimated && previous.Reported == e.Reported && previous.Limit == e.Limit && slices.Equal(previous.References, e.References) {
				return
			}
		}
		c.LimitFailures = append(c.LimitFailures, contract.DecisionLimit{Exchange: e.Exchange, Estimated: e.Estimated, Reported: e.Reported, Limit: e.Limit, References: e.References})
	default:
		if cause := errors.Unwrap(err); cause != nil {
			captureDecisionLimit(c, cause)
		}
	}
}

func itemLimits(limits []contract.DecisionLimit, key string) []contract.DecisionLimit {
	result := slices.Clone(limits)
	for i := range result {
		result[i].Affected = slices.Contains(result[i].References, key)
		result[i].References = nil
	}
	return result
}

func retryableServerStatus(status int) bool {
	switch status {
	case 500, 502, 503, 504, 529:
		return true
	}
	return false
}

// Storage and provider transports can return the same network errors.
// Only the provider boundary can authorize an automatic repeat.
func maintenanceStorageError(stage, err error) error {
	if err != nil && workFailure(err).Transient {
		return errors.Join(stage, err)
	}
	return err
}

func workFailure(err error) contract.WorkFailure {
	if err == nil {
		return contract.WorkFailure{}
	}
	if errors.Is(err, contract.ErrAccounting) {
		return contract.WorkFailure{Reason: "accounting_unavailable"}
	}
	var validation *assessor.SemanticAssessmentResponseValidationError
	if errors.As(err, &validation) {
		for _, issue := range validation.Errors {
			if issue.Code == "equivalence_transitivity" {
				return contract.WorkFailure{Reason: issue.Code}
			}
		}
	}
	var exchanges *modelprovider.DecisionExchangeFailures
	if errors.As(err, &exchanges) {
		// Retrying sends the entire task. Every failure must permit a retry.
		combined := workFailure(exchanges.Primary)
		for _, cause := range exchanges.Failures {
			failure := workFailure(cause)
			if !failure.Transient && combined.Transient {
				combined = failure
			}
		}
		return combined
	}
	details := modelprovider.ProviderFailureDetails(err)
	var limit *modelprovider.DecisionInputLimit
	if errors.As(err, &limit) {
		return contract.WorkFailure{Reason: "reported_context_limit"}
	}
	var budget *modelprovider.DecisionInputBudgetError
	if errors.As(err, &budget) {
		return contract.WorkFailure{Reason: "configured_context_limit"}
	}
	var provider *modelprovider.ProviderError
	if errors.As(err, &provider) && provider.ContextRejected {
		return contract.WorkFailure{Reason: "provider_context_rejected"}
	}
	if details.Class == modelprovider.ProviderFailureClassHTTPClient {
		switch details.StatusCode {
		case 401:
			return contract.WorkFailure{Reason: "provider_authentication_failed"}
		case 403:
			return contract.WorkFailure{Reason: "provider_permission_denied"}
		case 429:
			return contract.WorkFailure{Reason: "provider_quota_exhausted"}
		}
	}
	if details.StatusCode == 408 {
		return contract.WorkFailure{Reason: "provider_timeout", Transient: true}
	}
	var network net.Error
	transient := details.Class == modelprovider.ProviderFailureClassRateLimited ||
		details.Class == modelprovider.ProviderFailureClassTimeout ||
		modelprovider.TransientNetworkFailure(err) != "" || retryableServerStatus(details.StatusCode) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.As(err, &network) && network.Timeout()
	return contract.WorkFailure{Reason: maintenanceDiagnosticError(err), Transient: transient}
}

func (s *MaintenanceService) Work(ctx context.Context, stage, run, state string, offset, limit int) (contract.WorkPage, error) {
	if !slices.Contains([]string{"", "pending", "failed", "blocked"}, state) || limit < 1 || limit > 50 || offset < 0 || offset > 1000000 || stage != "" && stage != "equivalence" {
		return contract.WorkPage{}, contract.ErrInvalid
	}
	if run != "" {
		if id, err := uuid.Parse(run); err != nil || id.String() != run {
			return contract.WorkPage{}, contract.ErrInvalid
		}
	}
	if _, err := s.policy(ctx); err != nil {
		return contract.WorkPage{}, err
	}
	page, err := s.deps.Repository.ListEquivalenceWork(ctx, stage, run, state, offset, limit)
	for n := range page.Items {
		i := &page.Items[n]
		if i.LimitFailures != nil {
			i.LimitFailures = itemLimits(i.LimitFailures, i.ID)
		}
		i.Remedy = workRemedy(i.Reason)
	}
	return page, err
}

func workRemedy(reason string) string {
	switch reason {
	case "equivalence_transitivity":
		return "The proposed group contains contradictory comparisons. Review the model responses before retrying the failed run."
	case "evidence_embedding_unavailable":
		return "A current Evidence vector is unavailable. Check indexing and the active embedding contract."
	case "accounting_unavailable":
		return "Check database availability, the recorded usage and the publication result before retrying the failed run."
	case "pending_equivalence":
		return "Check the current Evidence vector and the maintenance window before expecting comparisons."
	case "provider_server_rejected":
		return "Check the provider endpoint and supported request protocol before retrying the failed run."
	case "in_progress":
		return "A worker has claimed this item. Wait for the current batch to finish."
	case "configured_context_limit":
		return "Check the indicated request or per-question input limits in Model decisions before retrying. Packing stopped before dispatch."
	case "reported_context_limit":
		return "A Decision exchange exceeded the reported input limit after HTTP 200. The whole task failed. Check Model decisions and the exchange diagnostics before retrying."
	case "http_4xx":
		return "Inspect the rejected request and provider response in failure diagnostics before retrying."
	case "provider_context_rejected":
		return "The provider rejected the request size or context. Check the model input limits and exchange diagnostics before retrying."
	case "request_invalid", "input_budget":
		return "Check the request size and model input limits in Service settings before retrying."
	case "provider_rate_limited", "provider_server_error", "provider_network_error", "provider_timeout", "rate_limited", "timeout", "http_5xx", "request_timeout":
		return "Check provider capacity and the next eligible time before retrying."
	case "provider_contract_rejected":
		return "The provider rejected the request. Verify the configured provider, model and request contract before retrying."
	case "provider_response_invalid", "provider_protocol":
		return "Check response completeness and the model contract."
	case "provider_quota_exhausted", "provider_authentication_failed", "provider_permission_denied", "authentication_failed":
		return "Verify credentials, model access and available credit."
	case "stale_input":
		return "Check for a newer published result and verify the current source."
	case "lease_lost":
		return "Check the batch logs and current output before retrying. A provider may have processed the request."
	default:
		return "Detailed cause unavailable. Check protected logs for this ID and run before retrying."
	}
}
