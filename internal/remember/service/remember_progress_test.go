package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/embedding"
	knowledgecontract "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/service/semanticwrite"
	"github.com/stretchr/testify/require"
)

func TestRememberProgressFollowsReachedStagesAndReplay(t *testing.T) { testRememberProgress(t, false) }
func TestMCPStageTimingRemember(t *testing.T)                        { testRememberProgress(t, true) }
func testRememberProgress(t *testing.T, timed bool) {
	all := []ProgressStage{ProgressCheckingReplay, ProgressPreparingIntake,
		ProgressPreparingBoundaries, ProgressPartitioning, ProgressValidatingPartitions,
		ProgressDuplicateEmbeddings, ProgressCheckingDuplicates, ProgressAssessingEvidence,
		ProgressValidatingAssessment, ProgressPreparingSearch, ProgressCommitting, ProgressPreparingResult}
	for _, outcome := range []string{"success", "duplicate", "assessment", "embedding", "commit", "replay", "conflict", "security"} {
		t.Run(outcome, func(t *testing.T) {
			input := RememberProcessRequest{TeamID: "team", OwnerProfileID: "owner",
				IdempotencyKey: "key", RequestHash: "hash", Evidence: []EvidenceInput{{Content: "Exact admitted Evidence.", ForceInsert: true}}}
			public := map[string]any{"contract_version": domain.ContractVersion, "submission_id": "original",
				"processing_state": "completed", "search_state": "not_required", "evidence": []any{}, "errors": []any{}}
			ledger := &rememberPipelineLedgerStub{rememberFailureLedgerStub: &rememberFailureLedgerStub{},
				commitResult: &knowledgecontract.SynchronousRememberCommitResult{IngestID: "original", Outcome: "completed", Receipt: mustTestRememberReceipt(t, public)}}
			provider := &processorAssessmentProviderStub{}
			want := all
			switch outcome {
			case "duplicate":
				ledger.duplicatePlanErr = errors.New("duplicate plan unavailable")
				want = append(append([]ProgressStage{}, all[:6]...), ProgressRecordingFailure)
			case "assessment":
				provider.invalid = true
				want = append(append([]ProgressStage{}, all[:8]...), ProgressValidatingAssessment, ProgressRegeneratingAssessment, ProgressValidatingAssessment, ProgressRegeneratingAssessment, ProgressValidatingAssessment, ProgressRecordingFailure)
			case "embedding":
				ledger.planErr = errors.New("embedding plan unavailable")
				want = append(append([]ProgressStage{}, all[:10]...), ProgressRecordingFailure)
			case "commit":
				ledger.commitErr = errors.New("commit unavailable")
				want = append(append([]ProgressStage{}, all[:11]...), ProgressRecordingFailure)
			case "replay", "conflict":
				hash := "hash"
				if outcome == "conflict" {
					hash = "changed"
				}
				ledger.load = &knowledgecontract.RememberAttempt{AttemptID: "original", RequestHash: hash,
					ContractVersion: domain.ContractVersion, Outcome: "completed", PublicResult: public}
				want = []ProgressStage{ProgressCheckingReplay}
				if outcome == "replay" {
					want = append(want, ProgressReturningReplay)
				}
			case "security":
				input.SecurityRejected = true
				want = []ProgressStage{ProgressCheckingReplay, ProgressRecordingFailure}
			}
			var reached []ProgressStage
			ctx := WithProgressObserver(t.Context(), func(_ context.Context, stage ProgressStage) {
				reached = append(reached, stage)
				if stage == ProgressCommitting {
					require.Empty(t, ledger.commitInput.TeamID, "notification must precede the semantic transaction")
				}
			})
			var call *observability.MCPCall
			metrics := observability.NewPrometheusMetrics()
			if timed {
				ctx, call = observability.NewMCPObserver([]string{"remember"}, metrics, nil).Start(ctx, "remember", time.Now(), nil)
			}
			_, err := (&rememberSynchronousProcessor{ledger: ledger, provider: provider}).ProcessRemember(ctx, input)
			if timed {
				terminal := "success"
				if err != nil {
					terminal = "tool_error"
				}
				call.Finish(ctx, time.Now(), terminal)
				w := httptest.NewRecorder()
				metrics.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
				body := ""
				for line := range strings.SplitSeq(w.Body.String(), "\n") {
					if strings.HasPrefix(line, "densemem_mcp_stage_duration_seconds_count{") {
						body += line + "\n"
					}
				}
				require.Contains(t, body, "stage=\"lock_wait\"")
				if outcome != "security" {
					require.Contains(t, body, "stage=\"replay_lookup\"")
				}
				for _, stage := range []string{"partition", "duplicate_preparation", "assessment", "embedding", "commit"} {
					if outcome == "success" {
						require.Contains(t, body, "stage=\""+stage+"\"")
					}
					if outcome == "replay" {
						require.NotContains(t, body, "stage=\""+stage+"\"")
					}
				}
				if outcome == "replay" {
					require.NotContains(t, body, "stage=\"provider_attempt\"")
				}
				if outcome == "assessment" || outcome == "commit" || outcome == "duplicate" || outcome == "embedding" {
					require.Contains(t, body, "stage=\"failure_record\"")
				}
			}
			if outcome == "success" || outcome == "replay" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.Equal(t, want, reached)
			if outcome == "replay" || outcome == "conflict" || outcome == "security" || outcome == "duplicate" {
				require.Zero(t, provider.assessCalls)
			}
			if outcome == "assessment" {
				require.Positive(t, provider.repairCalls)
			}
		})
	}
}

func TestRememberReplayDoesNotDispatchOrCountEmbedding(t *testing.T) {
	var dispatches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		dispatches.Add(1)
		_, _ = writer.Write([]byte(`{"data":[{"embedding":[0.1,0.2]}]}`))
	}))
	defer server.Close()
	metrics := observability.NewPrometheusMetrics()
	provider := embedding.NewOpenAIEmbeddingProvider(&config.Config{
		AIAPIURL: server.URL, AIAPIKey: "key", AIEmbeddingModel: "embedding-model", AIEmbeddingDimensions: 2,
	}, server.Client())
	provider.SetMetrics(metrics)
	_, _, err := provider.Embed(t.Context(), "baseline")
	require.NoError(t, err)
	before := rememberMetricsText(t, metrics)
	public := map[string]any{"contract_version": domain.ContractVersion, "submission_id": "original",
		"processing_state": "completed", "search_state": "not_required", "evidence": []any{}, "errors": []any{}}
	ledger := &rememberPipelineLedgerStub{rememberFailureLedgerStub: &rememberFailureLedgerStub{
		load: &knowledgecontract.RememberAttempt{AttemptID: "original", RequestHash: "hash",
			ContractVersion: domain.ContractVersion, Outcome: "completed", PublicResult: public},
	}}
	processor := NewSynchronousProcessor(ProcessorDependencies{
		Ledger: ledger, Assessor: &processorAssessmentProviderStub{},
		EmbeddingExecutor: semanticwrite.NewProviderExecutor(provider), Metrics: metrics,
	})
	_, err = processor.ProcessRemember(t.Context(), RememberProcessRequest{
		TeamID: "team", OwnerProfileID: "owner", IdempotencyKey: "key", RequestHash: "hash",
		Evidence: []EvidenceInput{{Content: "Exact admitted Evidence.", ForceInsert: true}},
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, dispatches.Load())
	embeddingSamples := func(text string) []string {
		var samples []string
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(line, "densemem_embedding_") {
				samples = append(samples, line)
			}
		}
		return samples
	}
	require.NotEmpty(t, embeddingSamples(before))
	require.Equal(t, embeddingSamples(before), embeddingSamples(rememberMetricsText(t, metrics)))
}
