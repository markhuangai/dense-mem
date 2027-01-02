package equivalence

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
)

var errEquivalenceDiagnosticRecordBudget = errors.New("equivalence diagnostic metadata exceeds record budget")

// packDiagnosticChunks merges consecutive captured chunks of one protected
// body while fits accepts the merged record, then renumbers index and count.
// The body digest is unchanged, so a reader reassembles the same bytes.
func packDiagnosticChunks(chunks []observability.DiagnosticBodyChunk, fits func(observability.DiagnosticBodyChunk) bool) []observability.DiagnosticBodyChunk {
	if len(chunks) < 2 {
		return chunks
	}
	packed := []observability.DiagnosticBodyChunk{chunks[0]}
	for _, next := range chunks[1:] {
		current := &packed[len(packed)-1]
		candidate := *current
		candidate.Body += next.Body
		if current.State == "captured" && next.State == "captured" && fits(candidate) {
			*current = candidate
			continue
		}
		packed = append(packed, next)
	}
	for index := range packed {
		packed[index].Index, packed[index].Count = index, len(packed)
	}
	return packed
}

func MaintenanceDiagnostics(sink observability.LogSink, protector *observability.CredentialProtector, logger *slog.Logger) MaintenanceDiagnosticCapture {
	return MaintenanceDiagnosticCapture{
		protector:   protector,
		Observe:     organizationAssessmentDiagnostics(logger, protector),
		NewRecorder: func() modelprovider.SnapshotRecorder { return observability.NewProviderExchangeRecorder(protector) },
		RecordFailure: func(ctx context.Context, claim contract.MaintenanceClaim, result contract.OrganizationResult, exchanges []modelprovider.ProviderExchange) error {
			if sink == nil || protector == nil {
				return errors.New("equivalence diagnostic sink unavailable")
			}
			if _, err := uuid.Parse(claim.TeamID); err != nil {
				return err
			}
			captureID := uuid.NewString()
			base := map[string]any{"reference_type": "equivalence_run", "reference_id": claim.RunID, "run_id": claim.RunID, "batch_id": claim.ID, "assessment_id": result.AssessmentID, "attempt_id": captureID}
			// record builds the protected operation-log attributes for one
			// event and fails when they exceed the metadata record budget.
			record := func(attrs map[string]any, chunk *observability.DiagnosticBodyChunk) (map[string]any, error) {
				if chunk != nil {
					metadata := *chunk
					metadata.Body = ""
					attrs["payload_chunk"] = metadata
				}
				for key, value := range base {
					attrs[key] = value
				}
				body, err := json.Marshal(attrs)
				if err != nil {
					return nil, err
				}
				body, reason := protector.ProtectDiagnosticBytes(body, observability.MaxOperationMetadataBytes, observability.AuthenticationSecretsFromContext(ctx)...)
				if reason != observability.CredentialProtectionAvailable {
					return nil, errors.New("equivalence diagnostic metadata unavailable")
				}
				var protected map[string]any
				if err := json.Unmarshal(body, &protected); err != nil {
					return nil, err
				}
				if chunk != nil {
					metadata, ok := protected["payload_chunk"].(map[string]any)
					if !ok || metadata["body"] != "" {
						return nil, errors.New("equivalence diagnostic chunk metadata unavailable")
					}
					// Complete bodies are protected before splitting so credential matches cannot cross chunk boundaries.
					metadata["body"] = chunk.Body
					body, err = json.Marshal(protected)
					if err != nil || len(body) > observability.MaxOperationMetadataBytes {
						return nil, errEquivalenceDiagnosticRecordBudget
					}
				}
				return protected, nil
			}
			var sinkErr error
			write := func(event string, attrs map[string]any, chunk *observability.DiagnosticBodyChunk) error {
				protected, err := record(attrs, chunk)
				if err != nil {
					return err
				}
				if logger != nil && logger.Enabled(ctx, slog.LevelDebug) {
					// Bodies and provider metadata belong only in the private record.
					// The console can correlate it without copying the payload again.
					logger.LogAttrs(observability.WithSinkSuppressed(ctx), slog.LevelDebug, event,
						slog.String("attempt_id", captureID), slog.String("team_id", claim.TeamID),
						slog.String("run_id", claim.RunID), slog.String("batch_id", claim.ID))
				}
				if sinkErr == nil {
					sinkErr = sink.WriteLog(ctx, observability.LogRecord{Timestamp: time.Now().UTC(), Severity: "DEBUG", Message: event, TeamID: claim.TeamID, Attrs: protected, Contextual: true})
				}
				return nil
			}
			records := 0
			for index, exchange := range exchanges {
				for _, direction := range []string{"request", "response"} {
					body := exchange.RequestBody
					if direction == "response" {
						body = exchange.ResponseBody
					}
					attrs := func() map[string]any {
						return map[string]any{"exchange": index, "direction": direction, "component": exchange.Component, "model": exchange.Model,
							"status_code": exchange.StatusCode, "outcome": exchange.Outcome, "capture_state": exchange.CaptureState, "capture_reason": exchange.CaptureReason}
					}
					chunks := packDiagnosticChunks(observability.ChunkProtectedDiagnosticBody(body, modelprovider.MaxProviderDiagnosticBodyBytes),
						func(candidate observability.DiagnosticBodyChunk) bool {
							_, err := record(attrs(), &candidate)
							return err == nil
						})
					for _, chunk := range chunks {
						if err := write("equivalence_failure_payload", attrs(), &chunk); err != nil {
							return err
						}
						records++
					}
				}
			}
			manifest := map[string]any{"failure_code": result.FailureCode, "exchange_count": len(exchanges), "record_count": records, "attempts": result.Attempts}
			detail := failureDiagnosticDetailFromContext(ctx)
			stage := detail.Stage
			if stage == "" {
				stage = claim.Kind
			}
			if stage == "" {
				stage = "equivalence"
			}
			manifest["stage"] = stage
			if detail.Error != "" {
				manifest["error"] = detail.Error
			}
			if result.FreshnessRejection != nil {
				if !result.FreshnessRejection.Valid() {
					return errors.New("equivalence freshness diagnostics invalid")
				}
				body, err := json.Marshal(result.FreshnessRejection)
				if err != nil {
					return err
				}
				chunks := observability.CaptureDiagnosticBody(ctx, protector, body, contract.MaxPublicationBytes)
				for _, chunk := range chunks {
					if err := write("equivalence_freshness_payload", map[string]any{"check": result.FreshnessRejection.Check}, &chunk); err != nil {
						return err
					}
				}
				summary := *result.FreshnessRejection
				summary.ExpectedContext, summary.ObservedContext, summary.Dependencies = nil, nil, nil
				manifest["freshness_rejection"], manifest["freshness_record_count"] = summary, len(chunks)
			}
			return errors.Join(write("equivalence_failure_capture", manifest, nil), sinkErr)
		},
	}
}
