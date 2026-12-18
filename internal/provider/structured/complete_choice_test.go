package structured

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/stretchr/testify/require"
)

func TestStructuredCompletedOpenAIChoice(t *testing.T) {
	const valid = `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"synthetic","refusal":null,"function_call":null,"tool_calls":[]}}]}`
	for _, tc := range []struct {
		name, wire, class string
		status            int
	}{
		{"complete", valid, "", 200},
		{"non-success", valid, ProviderFailureClassProtocol, 503},
		{"duplicate-choices", `{"choices":[],"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"synthetic"}}]}`, ProviderFailureClassProtocol, 200},
		{"null-finish", `{"choices":[{"finish_reason":null,"message":{"role":"assistant","content":"synthetic"}}]}`, ProviderFailureClassProtocol, 200},
		{"wrong-role", `{"choices":[{"finish_reason":"stop","message":{"role":"user","content":"synthetic"}}]}`, ProviderFailureClassProtocol, 200},
		{"refusal", `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"synthetic","refusal":"fixture refusal"}}]}`, "refusal", 200},
		{"function-call", `{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"synthetic","function_call":{}}}]}`, ProviderFailureClassProtocol, 200},
		{"surrounding-error", `{"error":{},"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"synthetic"}}]}`, ProviderFailureClassProtocol, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CompletedOpenAIChoice(tc.status, []byte(tc.wire))
			if tc.class == "" {
				require.NoError(t, err)
				require.Equal(t, "synthetic", got)
				return
			}
			require.Error(t, err)
			require.Empty(t, got)
			require.Equal(t, tc.class, modelprovider.ProviderFailureDetails(err).Class)
		})
	}
}

func TestStructuredCompleteChoiceGuardIsOptIn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{
			{"finish_reason": "length", "message": map[string]string{"role": "assistant", "content": `{"value":"first"}`}},
			{"finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": `{"value":"second"}`}},
		}})
	}))
	defer srv.Close()
	transport := NewOpenAIWithModel(&config.Config{AIVerifierAPIURL: srv.URL, AIVerifierAPIKey: "synthetic-local"}, srv.Client(), nil, "fixture")
	request := modelprovider.StructuredRequest{Model: "fixture", SchemaName: "fixture_legacy", Messages: []modelprovider.Message{{Role: "user", Content: "synthetic request"}},
		Schema: map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}, "required": []string{"value"}, "additionalProperties": false}}
	ordinary, err := transport.Complete(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, `{"value":"first"}`, ordinary.Content)
	request.RequireCompleteChoice = true
	rejected, err := transport.Complete(t.Context(), request)
	require.Error(t, err)
	require.Empty(t, rejected.Content)
}
