package topics

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/assessor"
	embedding "github.com/markhuangai/dense-mem/internal/embedding/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/service/semanticwrite"
	contract "github.com/markhuangai/dense-mem/internal/topics/contract"
	"net"
	"slices"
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

// Protected log sinks accept primitive maps and slices, not nested structs.
func loggedDecisionLimits(limits []contract.DecisionLimit, key string) []map[string]any {
	var entries []map[string]any
	for _, l := range itemLimits(limits, key) {
		entry := map[string]any{"affected": l.Affected, "exchange": l.Exchange, "estimated": l.Estimated, "reported": l.Reported, "limit": l.Limit}
		if l.Scope != "" {
			entry["scope"] = l.Scope
		}
		entries = append(entries, entry)
	}
	return entries
}

func retryableServerStatus(status int) bool {
	switch status {
	case 500, 502, 503, 504, 529:
		return true
	}
	return false
}

var errPublicationUnconfirmed = errors.New("topic publication unconfirmed")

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
	if errors.Is(err, errPublicationUnconfirmed) {
		return contract.WorkFailure{Reason: "publication_unconfirmed"}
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
			combined.RetryAfter = max(combined.RetryAfter, failure.RetryAfter)
		}
		return combined
	}
	if !errors.Is(err, context.Canceled) && (errors.Is(err, semanticwrite.ErrProviderUnavailable) || errors.Is(err, semanticwrite.ErrProviderTimeout)) {
		e := embedding.ClassifyFailure(err)
		if e.Code != "unknown_embedding_failure" {
			// The embedding transport also classifies permanent net.Errors
			// (including TLS verification failures) as network errors.
			if e.Code == "provider_network_error" && modelprovider.TransientNetworkFailure(err) == "" {
				return contract.WorkFailure{Reason: "embedding_connection_failed"}
			}
			if e.Code == "provider_server_error" && !retryableServerStatus(e.StatusCode) {
				return contract.WorkFailure{Reason: "provider_server_rejected"}
			}
			var httpFailure *embedding.ProviderHTTPError
			if e.Class == "transient" && errors.As(err, &httpFailure) {
				e.RetryAfter = max(e.RetryAfter, embedding.BoundedRetryAfter(httpFailure.RetryAfter))
			}
			return contract.WorkFailure{Reason: e.Code, Transient: e.Class == "transient", RetryAfter: e.RetryAfter}
		}
	}
	var execution *semanticwrite.ExecutionError
	if errors.As(err, &execution) && execution.Reason == semanticwrite.ReasonContractMismatch {
		return contract.WorkFailure{Reason: "provider_contract_mismatch"}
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
		return contract.WorkFailure{Reason: "provider_timeout", Transient: true, RetryAfter: details.RetryAfter}
	}
	var network net.Error
	transient := details.Class == modelprovider.ProviderFailureClassRateLimited ||
		details.Class == modelprovider.ProviderFailureClassTimeout ||
		modelprovider.TransientNetworkFailure(err) != "" || retryableServerStatus(details.StatusCode) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Is(err, semanticwrite.ErrProviderTimeout) ||
		errors.As(err, &network) && network.Timeout()
	return contract.WorkFailure{Reason: maintenanceDiagnosticError(err), Transient: transient, RetryAfter: details.RetryAfter}
}

func (s *MaintenanceService) Work(ctx context.Context, stage, run, state string, offset, limit int) (contract.WorkPage, error) {
	if !slices.Contains([]string{"", "pending", "failed", "waiting", "blocked", "ambiguous"}, state) || limit < 1 || limit > 50 || offset < 0 || offset > 1000000 || stage != "" && !slices.Contains(maintenanceStageNames[:], stage) {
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
	page, err := s.deps.Repository.ListTopicWork(ctx, stage, run, state, offset, limit)
	for n := range page.Items {
		i := &page.Items[n]
		if i.LimitFailures != nil {
			key := i.ID
			if i.Peer != "" {
				key += ":" + i.Peer
			}
			i.LimitFailures = itemLimits(i.LimitFailures, key)
		}
		if i.Stage == "community" && i.State == "failed" && i.RunID == "" && i.ConflictParent == "" {
			i.Remedy = "No local retry run or rejected parent is recorded. Ask a team manager to review the child and its current parent in Topics. Save a material correction only if needed. Otherwise leave the hold in place."
		} else {
			i.Remedy = workRemedy(i.Reason)
		}
	}
	return page, err
}

func workRemedy(reason string) string {
	switch reason {
	case "equivalence_transitivity":
		return "The proposed group contains contradictory comparisons. Review the model responses before retrying the failed run."
	case "evidence_embedding_unavailable":
		return "A current Evidence vector is unavailable. Check indexing and the active embedding contract."
	case "ambiguous_assignment":
		return "No single assignment was established. Review the Evidence and Topic definitions. This result is not a failed run."
	case "accounting_unavailable":
		return "Check database availability, the recorded usage and the publication result before retrying the failed run."
	case "pending_assignment":
		return "Assignment awaits a maintenance slot. A new source or a dependency change may require assessment."
	case "pending_equivalence":
		return "Check the current Evidence vector and the maintenance window before expecting comparisons."
	case "provider_server_rejected":
		return "Check the provider endpoint and supported request protocol before retrying the failed run."
	case "embedding_connection_failed":
		return "Check the embedding endpoint, DNS and TLS certificate before retrying the failed run."
	case "embedding_input_rejected":
		return "Check the rejected embedding request against the provider input and batch size limits before retrying the failed run."
	case "embedding_batch_blocked":
		return "This embedding succeeded, but a later request blocked publication. Check the batch failure and retry schedule before retrying the failed run."
	case "in_progress":
		return "A worker has claimed this item. Wait for the current batch to finish."
	case "missing_vector":
		return "No current vector exists for this Topic definition and embedding contract. Prior provider contact is unknown."
	case "pending_seed":
		return "The current vector awaits neighbor selection. Completed pairs are reused."
	case "pending_placement":
		return "Placement awaits a maintenance slot and current hierarchy checks."
	case "pending_publication":
		return "Assignment repair is complete. The next available maintenance turn can recheck and publish the merge locally without another model call."
	case "membership_repair":
		return "Check the dependent assignment and repair its failed run first. The merge can then resume locally."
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
	case "community_hierarchy_conflict":
		return "Inspect the proposed parent for cycles and hierarchy depth in Topic management."
	case "provider_rate_limited", "provider_server_error", "provider_network_error", "provider_timeout", "rate_limited", "timeout", "http_5xx", "request_timeout":
		return "Check provider capacity and the next eligible time before retrying."
	case "provider_contract_rejected":
		return "The provider rejected the request. Verify the configured provider, model, dimensions and request contract before retrying."
	case "provider_contract_mismatch":
		return "Align the embedding provider model and dimensions with the active contract before retrying. No request was sent."
	case "provider_response_invalid", "provider_protocol":
		return "Check response completeness, the model contract and vector dimensions."
	case "provider_quota_exhausted", "provider_authentication_failed", "provider_permission_denied", "authentication_failed":
		return "Verify credentials, model access and available credit."
	case "stale_input":
		return "Check for a newer published result and verify the current source."
	case "lease_lost", "publication_unconfirmed":
		return "Check the batch logs and current output before retrying. A provider may have processed the request."
	default:
		return "Detailed cause unavailable. Check protected logs for this ID and run before retrying."
	}
}
