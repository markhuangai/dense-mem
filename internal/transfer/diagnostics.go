package transfer

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

type rejectionDiagnostic struct {
	Name, Stage, Reason, NextAction                                  string
	Admitted                                                         bool
	Actor                                                            Actor
	PairingID, ReviewID, JobID, OperationID, SourceID, DestinationID uuid.UUID
	ExpectedVersion, ObservedVersion, ExpectedSchema, ObservedSchema string
	ExpectedFingerprint, ObservedFingerprint                         string
	ObservedFingerprintVerified                                      bool
	ExpectedPhase, ObservedPhase                                     Phase
	Purpose, ObservedProtocol                                        string
	ExpectedSnapshot, ObservedSnapshot                               uuid.UUID
	HasOrdinal                                                       bool
	ExpectedOrdinalKnown                                             bool
	ExpectedOrdinal, ObservedOrdinal                                 int
	CompatibilityAccepted, ScopeAccepted                             bool
	HasAcknowledgements                                              bool
	RequiredAcknowledgements, Acknowledgements                       []string
}

func diagnosticReason(err error) string {
	switch {
	case errors.Is(err, ErrDenied):
		return "authorization_denied"
	case errors.Is(err, ErrInvalid):
		return "invalid_request"
	case errors.Is(err, ErrStale):
		return "review_changed"
	case errors.Is(err, ErrBlocked):
		return "compatibility_blocked"
	case errors.Is(err, ErrConflict):
		return "state_conflict"
	case errors.Is(err, ErrIntegrity):
		return "integrity_failed"
	case errors.Is(err, ErrNotFound):
		return "not_admitted"
	default:
		return "required_step_failed"
	}
}

func diagnosticPhase(phase Phase) string {
	switch phase {
	case AwaitingSource, ReviewRequired, Snapshotting, Downloading, Validating, AwaitingRebuild, Rebuilding, Preparing, AwaitingHandoff, Released, Completed, Aborted, Interrupted, Attention:
		return string(phase)
	}
	return "unsupported"
}

func diagnosticPurpose(purpose string) string {
	switch purpose {
	case "hello", "choices", "inventory", "compare", "confirm", "status", "part", "prepared", "acknowledge":
		return purpose
	}
	return "unsupported"
}

func diagnosticHash(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, character := range value {
		if !(character >= '0' && character <= '9' || character >= 'a' && character <= 'f') {
			return false
		}
	}
	return true
}

func diagnosticAcknowledgement(code string) bool {
	switch code {
	case "search_rebuild", "directory_local_setup", "preserved_access_denials", "retention_difference":
		return true
	}
	for _, prefix := range []string{"sso_secret_setup_", "sso_directory_entitlement_", "sso_setup_"} {
		if strings.HasPrefix(code, prefix) {
			_, err := uuid.Parse(strings.TrimPrefix(code, prefix))
			return err == nil
		}
	}
	return false
}

func appendDiagnosticComparison(attrs []observability.LogAttr, name, expected, observed string, verified bool) []observability.LogAttr {
	if expected != "" && diagnosticHash(expected) {
		attrs = append(attrs, observability.String("expected_"+name, expected))
	}
	if observed == "" {
		return attrs
	}
	if diagnosticHash(observed) && (observed == expected || verified) {
		return append(attrs, observability.String("observed_"+name, observed))
	}
	return append(attrs, observability.String("observed_"+name, "omitted"), observability.String("observed_"+name+"_state", "mismatch_or_unverified"))
}

func (s *Service) rejection(ctx context.Context, started time.Time, diagnostic rejectionDiagnostic, cause error) {
	if s.logger == nil || cause == nil {
		return
	}
	reason := diagnostic.Reason
	if reason == "" {
		reason = diagnosticReason(cause)
	}
	action := diagnostic.NextAction
	if action == "" {
		action = "review_transfer_state"
	}
	attrs := []observability.LogAttr{observability.String("stage", diagnostic.Stage), observability.String("reason", reason), observability.String("cause_class", diagnosticReason(cause)), observability.String("outcome", "rejected"), observability.String("next_action", action), observability.Int("elapsed_ms", int(time.Since(started)/time.Millisecond))}
	if diagnostic.Admitted {
		ctx = requestctx.WithAuthenticationVerified(ctx)
		ctx = observability.WithControlOperator(ctx, observability.ControlOperatorContext{IdentityID: diagnostic.Actor.IdentityID, Class: diagnostic.Actor.Class})
		ctx = observability.WithTransferContext(ctx, observability.TransferContext{PairingID: diagnostic.PairingID, JobID: diagnostic.JobID, OperationID: diagnostic.OperationID, SourceID: diagnostic.SourceID, DestinationID: diagnostic.DestinationID})
		attrs = append(attrs, observability.String("protocol", Protocol))
		for key, id := range map[string]uuid.UUID{"review_id": diagnostic.ReviewID, "pairing_id": diagnostic.PairingID, "transfer_id": diagnostic.JobID, "job_id": diagnostic.JobID, "operation_id": diagnostic.OperationID, "expected_snapshot_id": diagnostic.ExpectedSnapshot, "observed_snapshot_id": diagnostic.ObservedSnapshot} {
			if id != uuid.Nil {
				attrs = append(attrs, observability.String(key, id.String()))
			}
		}
		attrs = appendDiagnosticComparison(attrs, "version", diagnostic.ExpectedVersion, diagnostic.ObservedVersion, false)
		attrs = appendDiagnosticComparison(attrs, "schema", diagnostic.ExpectedSchema, diagnostic.ObservedSchema, false)
		attrs = appendDiagnosticComparison(attrs, "fingerprint", diagnostic.ExpectedFingerprint, diagnostic.ObservedFingerprint, diagnostic.ObservedFingerprintVerified)
		if diagnostic.ExpectedPhase != "" {
			attrs = append(attrs, observability.String("expected_phase", diagnosticPhase(diagnostic.ExpectedPhase)))
		}
		if diagnostic.ObservedPhase != "" {
			attrs = append(attrs, observability.String("observed_phase", diagnosticPhase(diagnostic.ObservedPhase)))
		}
		if diagnostic.Purpose != "" {
			attrs = append(attrs, observability.String("operation", diagnosticPurpose(diagnostic.Purpose)))
		}
		if diagnostic.ObservedProtocol != "" {
			observed := "unsupported"
			if diagnostic.ObservedProtocol == Protocol {
				observed = Protocol
			}
			attrs = append(attrs, observability.String("expected_protocol", Protocol), observability.String("observed_protocol", observed))
		}
		if diagnostic.HasOrdinal {
			attrs = append(attrs, observability.Int("observed_ordinal", diagnostic.ObservedOrdinal))
			if diagnostic.ExpectedOrdinalKnown {
				attrs = append(attrs, observability.Int("expected_ordinal", diagnostic.ExpectedOrdinal))
			}
		}
		if diagnostic.HasAcknowledgements {
			accepted := []string{}
			allowed := map[string]bool{}
			seen := map[string]bool{}
			unknown, duplicates, omitted := 0, 0, 0
			for _, code := range diagnostic.RequiredAcknowledgements {
				allowed[code] = true
			}
			for _, code := range diagnostic.Acknowledgements {
				if !allowed[code] {
					unknown++
					continue
				}
				if seen[code] {
					duplicates++
					continue
				}
				seen[code] = true
				if diagnosticAcknowledgement(code) {
					accepted = append(accepted, code)
				} else {
					omitted++
				}
			}
			sort.Strings(accepted)
			attrs = append(attrs, observability.LogAttr{Key: "acknowledgements", Value: accepted}, observability.Int("required_acknowledgements", len(allowed)), observability.Int("provided_acknowledgements", len(diagnostic.Acknowledgements)), observability.Int("unknown_acknowledgements", unknown), observability.Int("duplicate_acknowledgements", duplicates), observability.Int("acknowledgements_omitted", omitted), observability.LogAttr{Key: "compatibility_accepted", Value: diagnostic.CompatibilityAccepted}, observability.LogAttr{Key: "scope_accepted", Value: diagnostic.ScopeAccepted})
		}
	}
	if logger, ok := s.logger.(observability.ContextLogProvider); ok {
		logger.WarnContext(ctx, diagnostic.Name, attrs...)
		return
	}
	s.logger.Warn(diagnostic.Name, attrs...)
}
