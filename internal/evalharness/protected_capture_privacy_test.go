package evalharness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProtectedScoreFailuresOmitRawExchangeIDsAtEveryWriteBoundary(t *testing.T) {
	for _, trial := range []string{"hop", "rerank", "split", ""} {
		t.Run(trial, func(t *testing.T) {
			var report Report
			report.Identity.RecallTrial = trial
			failure := CaptureFailure{Kind: "ai_exchange_payload", Reason: "unavailable_fixture", Source: "server_log",
				Sequence: 3, ExchangeID: "33fe1340-82b6-4ad7-8d81-ecfd4cbe8030"}
			report.CaptureFailure = &failure
			private := trial == "hop" || trial == "rerank"
			output := filepath.Join(t.TempDir(), "public")
			checkpoint, err := newScoreCheckpoint(output, report)
			require.NoError(t, err)
			capture := &Capture{failureTrial: trial}
			capture.checkpoint.Store(checkpoint)
			capture.RecordRuntimeLogFailure(failure)
			require.NotNil(t, capture.FirstFailure())
			require.NoError(t, checkpoint.saveFailure(failure), "the writer must independently sanitize a preexisting receipt")
			body, err := json.Marshal(report)
			require.NoError(t, err)
			header, err := os.ReadFile(filepath.Join(checkpoint.directory, scoreCheckpointHeader))
			require.NoError(t, err)
			receipt, err := os.ReadFile(filepath.Join(checkpoint.directory, scoreCheckpointFailure))
			require.NoError(t, err)
			for _, data := range [][]byte{body, header, receipt} {
				require.Contains(t, string(data), failure.Reason)
				if private {
					require.NotContains(t, string(data), failure.ExchangeID)
					require.NotContains(t, string(data), "\"exchange_id\"")
				} else {
					require.Contains(t, string(data), failure.ExchangeID)
				}
			}
			if private {
				require.Empty(t, capture.FirstFailure().ExchangeID)
			} else {
				require.Equal(t, failure.ExchangeID, capture.FirstFailure().ExchangeID)
			}
		})
	}
}
