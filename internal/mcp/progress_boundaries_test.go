package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	remember "github.com/markhuangai/dense-mem/internal/remember/service"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

func TestProgressStageMessages(t *testing.T) {
	// Each stage of a single operation needs a distinct, nonterminal label.
	for operation, stages := range map[string]string{
		"remember": "validating_input checking_replay returning_replay idempotency_wait preparing_intake preparing_boundaries partitioning validating_partitions regenerating_partitions checking_duplicates duplicate_embeddings assessing_evidence validating_assessment regenerating_assessment topic_assignment validating_topic_assignment preparing_search committing preparing_result recording_failure",
		"session":  "session_lock session_windows session_window_wait session_extraction session_validation session_regeneration session_checkpoint",
		"recall":   "recall_policy recall_contract recall_embedding recall_search recall_expansion recall_hydration recall_conflicts recall_hop_assessment recall_hop_search recall_reranking recall_topics recall_snapshot",
		"other":    "reading_evidence trace_read retraction_apply feedback_record",
	} {
		t.Run(operation, func(t *testing.T) {
			labels := map[string]bool{}
			for _, stage := range strings.Fields(stages) {
				label := progressMessage(remember.ProgressStage(stage))
				require.NotEmpty(t, label, stage)
				require.False(t, labels[label], stage)
				require.NotContains(t, label, "completed")
				labels[label] = true
			}
		})
	}
	require.Empty(t, progressMessage("untrusted-provider-output"))
}

func TestProgressTokenPrecisionAndDeliveryFailure(t *testing.T) {
	token, ok := sdkProgressToken(json.RawMessage("9007199254740993"))
	require.True(t, ok)
	require.Equal(t, json.Number("9007199254740993"), token)
	for _, raw := range []string{"1.2", "1e12", "{}", "true", "null", "["} {
		_, ok := sdkProgressToken(json.RawMessage(raw))
		require.False(t, ok, raw)
	}
	// An unsupported write deadline must disable notification delivery on
	// this request only. No later provider update can reopen the stream.
	p := sdkRememberProgress{server: &Server{}, token: token, http: sdkProgressHTTP{controller: http.NewResponseController(httptest.NewRecorder())}}
	p.emitUpdate(t.Context(), requestctx.ProgressUpdate{Stage: "unknown"})
	require.Zero(t, p.sequence)
	p.emitUpdate(t.Context(), requestctx.ProgressUpdate{Stage: "provider_wait", Operation: "assessment", Attempt: 1, Total: 3})
	require.True(t, p.closed)
	p.emitUpdate(t.Context(), requestctx.ProgressUpdate{Stage: "embedding_batch", Operation: "embedding", Batch: 2, Batches: 4})
	require.Equal(t, 1, p.sequence)
}
