//go:build integration

package serverapp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	accesspg "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	knowledgepg "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	operations "github.com/markhuangai/dense-mem/internal/operations"
	operationspg "github.com/markhuangai/dense-mem/internal/operations/postgres"
	"github.com/markhuangai/dense-mem/internal/provider/structured"
	"github.com/markhuangai/dense-mem/internal/settings"
	settingspg "github.com/markhuangai/dense-mem/internal/settings/postgres"
	"github.com/markhuangai/dense-mem/internal/topics"
	topicpg "github.com/markhuangai/dense-mem/internal/topics/postgres"
	"github.com/stretchr/testify/require"
)

func TestOntologyFailureCapturePersistsAtInfoAndScopesControlReads(t *testing.T) {
	for _, mode := range []string{"invalid_response", "canceled", "success", "repair_success", "repair_exhausted", "quote_exhausted", "stale_source"} {
		t.Run(mode, func(t *testing.T) {
			admin, app, rls, cleanup := setupRememberProcessorIntegrationDB(t)
			defer cleanup()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			teamID, ownerID := uuid.New(), uuid.New()
			require.NoError(t, accesspg.NewTeamRepository(admin, rls).Create(ctx, &domain.Team{ID: teamID, Name: "diagnostic-" + uuid.NewString()}))
			credential := &domain.Credential{ID: ownerID, TeamID: teamID, Name: "diagnostic owner", KeyHash: "synthetic", KeyPrefix: strings.ReplaceAll(ownerID.String(), "-", "")[:24], KeySuffix: "test", Scopes: []string{"read", "write"}}
			require.NoError(t, accesspg.NewCredentialRepository(admin, rls, nil).CreateCredential(ctx, credential))
			store := knowledgepg.NewStore(app, rls)
			var sharedSpaceID string
			var generation int64
			require.NoError(t, admin.Raw(`SELECT id::text,generation FROM memory_spaces WHERE team_id=?::uuid AND kind='team_shared'`, teamID).Row().Scan(&sharedSpaceID, &generation))
			content := "Diagnostic source canary uses PostgreSQL."
			contentHash := sha256.Sum256([]byte(content))
			evidenceID := uuid.NewString()
			_, err := store.CreateIngestForTest(ctx, knowledge.CreateIngestInput{TeamID: teamID.String(), OwnerProfileID: ownerID.String(),
				SpaceID: sharedSpaceID, SpaceGeneration: generation, IdempotencyKey: uuid.NewString(), RequestHash: hex.EncodeToString(contentHash[:]),
				Evidence: []knowledge.EvidenceInput{{FragmentID: evidenceID, Content: content, ForceInsert: true}}})
			require.NoError(t, err)
			configuration := settings.NewAppConfigService(settingspg.NewAppConfigRepository(app, rls), nil)
			_, err = configuration.UpdateTopicMaintenanceSettings(ctx, map[string]string{domain.AppConfigTopicMaintenanceEnabled: "true", domain.AppConfigTopicMaintenanceModel: "fixture-model", domain.AppConfigTopicMaintenanceContextWindow: "300000"}, "control", "", "")
			require.NoError(t, err)
			const secret = "known-provider-secret"
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var envelope struct {
					Messages []modelprovider.Message `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil || len(envelope.Messages) < 2 {
					http.Error(w, "invalid fixture input", 400)
					return
				}
				if mode == "canceled" {
					cancel()
					return
				}
				if mode == "success" || mode == "stale_source" || mode == "quote_exhausted" || strings.HasPrefix(mode, "repair_") {
					answer, err := runnerTopicProcessResponse("topic_assignment_v1", []byte(envelope.Messages[1].Content))
					require.NoError(t, err)
					var response struct {
						RequestID string              `json:"request_id"`
						Status    string              `json:"status"`
						Matches   []map[string]string `json:"matches"`
						Proposals []map[string]string `json:"proposals"`
					}
					require.NoError(t, json.Unmarshal(answer, &response))
					if mode == "stale_source" && calls.Load() == 1 {
						_, err := store.RetractEvidence(context.Background(), knowledge.RetractEvidenceInput{TeamID: teamID.String(), OwnerProfileID: ownerID.String(),
							EvidenceIDs: []string{evidenceID}, Reason: "withdrawn during provider exchange", IdempotencyKey: uuid.NewString(), RequestHash: hex.EncodeToString(contentHash[:])})
						require.NoError(t, err)
					}
					if strings.HasPrefix(mode, "repair_") || mode == "quote_exhausted" {
						if calls.Load() > 1 {
							var feedback struct {
								ValidationErrors []assessor.SemanticValidationError `json:"validation_errors"`
							}
							require.NoError(t, json.Unmarshal([]byte(envelope.Messages[len(envelope.Messages)-1].Content), &feedback))
							require.Len(t, feedback.ValidationErrors, 1)
							if mode == "quote_exhausted" {
								require.Equal(t, "proposals[0].quote", feedback.ValidationErrors[0].Field)
							} else {
								require.Equal(t, "matches", feedback.ValidationErrors[0].Field)
							}
						}
						switch {
						case mode == "quote_exhausted":
							require.Len(t, response.Proposals, 1)
							response.Proposals[0]["quote"] = fmt.Sprintf("unknown quote %d", calls.Load())
						case mode == "repair_exhausted" || calls.Load() < 3:
							response.Matches = []map[string]string{{"id": uuid.NewString(), "quote": content}}
						}
					}
					body, err := json.Marshal(response)
					if err != nil {
						http.Error(w, "invalid fixture response", 500)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": string(body)}}}})
					return
				}
				// A multi-MiB malformed answer exercises packed payload capture.
				_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": `{"canary":"malformed assessment ` + secret + ` ` + strings.Repeat("payload", 2<<20/7) + `"}`}}}})
			}))
			defer upstream.Close()
			protector := observability.NewCredentialProtector(secret)
			level := slog.LevelInfo
			if mode == "stale_source" || mode == "repair_exhausted" || mode == "quote_exhausted" {
				level = slog.LevelDebug
			}
			logger := observability.NewWithProtector(level, protector)
			logs := operations.NewOperationLogService(operationspg.NewOperationLogRepository(app, rls), nil)
			require.NoError(t, logger.AttachSink(logs))
			client := observability.DiagnosticHTTPClient(upstream.Client(), rootDiagnosticLogger(logger), protector)
			provider := structured.NewOpenAI(&config.Config{AIVerifierAPIURL: upstream.URL, AIVerifierAPIKey: secret, AIVerifierModel: "fixture-model"}, client)
			topicStore := topicpg.NewStore(app, rls)
			limits := assessor.DefaultSemanticAssessmentLimits()
			assigner := topics.NewAssignmentService(topicStore, configuration, provider, nil, limits, "fixture-model", rootDiagnosticLogger(logger))
			maintenance := buildTopicMaintenance(topicStore, configuration, provider, limits, "fixture-model", time.Minute, 0, nil, rootSlogLogger(logger), topics.MaintenanceDiagnostics(logs, protector, rootDiagnosticLogger(logger)))
			maintenance.WithTopicProcessing(assigner, struct{ topics.IncrementalAssignments }{topicStore}, nil, topics.CommunityAssessor{}, nil)
			var failure *domain.OperationLog
			for range 12 {
				_, runErr := maintenance.RunTurn(ctx)
				if mode == "success" || mode == "repair_success" {
					require.NoError(t, runErr)
				}
				page, err := logs.ListOperationLogs(context.Background(), domain.OperationLogFilter{Event: "topic_failure_capture", TeamID: &teamID})
				require.NoError(t, err)
				if len(page.Items) > 0 {
					failure = &page.Items[0]
					break
				}
				if mode == "success" || mode == "repair_success" {
					if calls.Load() > 0 {
						break
					}
				}
			}
			require.Positive(t, calls.Load())
			if mode == "success" || mode == "repair_success" {
				require.Nil(t, failure, "successful exchanges must not enter the failure panel")
				if mode == "repair_success" {
					require.Equal(t, int32(3), calls.Load())
				}
				return
			}
			require.NotNil(t, failure, "native maintenance must retain the failed provider exchanges")
			if mode == "stale_source" {
				warnings, err := logs.ListOperationLogs(context.Background(), domain.OperationLogFilter{Event: "topic_maintenance.item_commit_rejected", TeamID: &teamID})
				require.NoError(t, err)
				require.Len(t, warnings.Items, 1)
				require.Equal(t, "WARN", warnings.Items[0].Severity)
				require.Equal(t, evidenceID, warnings.Items[0].Attrs["evidence_id"])
				require.Equal(t, "stale_input", warnings.Items[0].Attrs["reason"])
				require.Equal(t, failure.Attrs["batch_id"], warnings.Items[0].Attrs["batch_id"])
			}
			if mode == "invalid_response" || mode == "repair_exhausted" || mode == "quote_exhausted" {
				failed, err := logs.ListOperationLogs(context.Background(), domain.OperationLogFilter{Event: "topic_assignment.generation_failed", TeamID: &teamID})
				require.NoError(t, err)
				require.Len(t, failed.Items, 1)
				require.Equal(t, evidenceID, failed.Items[0].Attrs["evidence_id"])
				require.Equal(t, "provider_response_invalid", failed.Items[0].Attrs["reason_code"])
				require.Equal(t, failure.Attrs["batch_id"], failed.Items[0].Attrs["operation_id"])
				require.EqualValues(t, 3, failure.Attrs["exchange_count"])
				finalized, err := logs.ListOperationLogs(context.Background(), domain.OperationLogFilter{Event: "topic_maintenance.batch_finalized", TeamID: &teamID})
				require.NoError(t, err)
				require.Len(t, finalized.Items, 1)
				require.Equal(t, failure.Attrs["run_id"], finalized.Items[0].Attrs["run_id"])
				require.EqualValues(t, 1, finalized.Items[0].Attrs["failed_count"])
				require.Equal(t, true, finalized.Items[0].Attrs["run_retryable"])
			} else {
				require.NotEmpty(t, failure.Attrs["failure_code"])
			}
			filter := domain.OperationLogFilter{Event: "topic_failure_payload", TeamID: &teamID, ReferenceType: "topic_run", ReferenceID: failure.Attrs["reference_id"].(string), AttemptID: failure.Attrs["attempt_id"].(string), Limit: 500}
			page, err := logs.ListOperationLogs(context.Background(), filter)
			require.NoError(t, err)
			require.EqualValues(t, failure.Attrs["record_count"], page.Total)
			minimumRecords := int64(6)
			if mode == "canceled" || mode == "stale_source" {
				minimumRecords = 2
			}
			require.GreaterOrEqual(t, page.Total, minimumRecords)
			encoded, err := json.Marshal(page.Items)
			require.NoError(t, err)
			if mode == "invalid_response" {
				require.Contains(t, string(encoded), "malformed assessment")
				assertPackedResponsePayloads(t, page.Items)
			}
			if mode == "repair_exhausted" {
				require.Contains(t, string(encoded), "validation_errors")
				require.Contains(t, string(encoded), "unknown or repeated topic id")
			}
			if mode == "quote_exhausted" {
				require.Contains(t, string(encoded), "validation_errors")
				require.Contains(t, string(encoded), "quote must be a bounded exact passage")
				require.Contains(t, string(encoded), "unknown quote 3")
			}
			require.NotContains(t, string(encoded), secret)
			otherTeam := uuid.New()
			filter.TeamID = &otherTeam
			other, err := logs.ListOperationLogs(context.Background(), filter)
			require.NoError(t, err)
			require.Zero(t, other.Total)
			filter.TeamID = &teamID
			filter.AttemptID = uuid.NewString()
			other, err = logs.ListOperationLogs(context.Background(), filter)
			require.NoError(t, err)
			require.Zero(t, other.Total)
		})
	}
}

// assertPackedResponsePayloads reassembles every captured multi-MiB response
// from its packed records: the bytes match the recorded digest and size, and
// far fewer records were written than 2 KiB chunks would need.
func assertPackedResponsePayloads(t *testing.T, items []domain.OperationLog) {
	t.Helper()
	type part struct {
		index, count, original int
		body, digest           string
	}
	byExchange := map[string][]part{}
	for _, item := range items {
		encoded, err := json.Marshal(item.Attrs)
		require.NoError(t, err)
		require.LessOrEqual(t, len(encoded), observability.MaxOperationMetadataBytes)
		if item.Attrs["direction"] != "response" {
			continue
		}
		chunk, ok := item.Attrs["payload_chunk"].(map[string]any)
		require.True(t, ok)
		key := fmt.Sprint(item.Attrs["exchange"])
		byExchange[key] = append(byExchange[key], part{index: int(chunk["index"].(float64)), count: int(chunk["count"].(float64)),
			original: int(chunk["original_bytes"].(float64)), body: chunk["body"].(string), digest: chunk["sha256"].(string)})
	}
	require.NotEmpty(t, byExchange)
	for exchange, parts := range byExchange {
		slices.SortFunc(parts, func(left, right part) int { return left.index - right.index })
		var body strings.Builder
		for index, piece := range parts {
			require.Equal(t, index, piece.index, exchange)
			require.Equal(t, len(parts), piece.count, exchange)
			require.Equal(t, parts[0].digest, piece.digest, exchange)
			body.WriteString(piece.body)
		}
		require.GreaterOrEqual(t, body.Len(), 2<<20, "exchange %s must carry the multi-MiB response", exchange)
		require.Equal(t, parts[0].original, body.Len(), exchange)
		digest := sha256.Sum256([]byte(body.String()))
		require.Equal(t, hex.EncodeToString(digest[:]), parts[0].digest, exchange)
		require.Less(t, len(parts), body.Len()/2048/4, "exchange %s must pack its 2 KiB chunks", exchange)
	}
}
