package structured

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/embedding"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
)

func TestGatewayHeadersChatOnlyAndImmutable(t *testing.T) {
	chatCalls, embeddingCalls := 0, 0
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/chat/completions":
			chatCalls++
			if r.Header.Get("Helicone-Auth") != "Bearer gateway-secret" || r.Header.Get("Ocp-Apim-Subscription-Key") != "subscription-secret" {
				http.Error(w, "gateway credential required", http.StatusUnauthorized)
				return
			}
			require.Equal(t, "Bearer provider-key", r.Header.Get("Authorization"))
			require.Equal(t, "application/json", r.Header.Get("Content-Type"))
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{\"ok\":true}"}}]}`)
		case "/embeddings":
			embeddingCalls++
			require.Empty(t, r.Header.Get("Helicone-Auth"))
			require.Empty(t, r.Header.Get("Ocp-Apim-Subscription-Key"))
			_, _ = io.WriteString(w, `{"data":[{"embedding":[0.1,0.2],"index":0}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer gateway.Close()
	cfg := &config.Config{AIVerifierAPIURL: gateway.URL, AIVerifierAPIKey: "provider-key", AIVerifierModel: "chat", AIAPIURL: gateway.URL, AIAPIKey: "embedding-key", AIEmbeddingModel: "embedding", AIEmbeddingDimensions: 2}
	shared := gateway.Client()
	plain := NewOpenAI(cfg, shared)
	_, err := plain.Complete(t.Context(), transportRequest("chat"))
	require.Error(t, err)
	cfg.AIVerifierHeaders = map[string]string{"Helicone-Auth": "Bearer gateway-secret", "Ocp-Apim-Subscription-Key": "subscription-secret"}
	provider := NewOpenAI(cfg, shared)
	cfg.AIVerifierHeaders["Helicone-Auth"] = "mutated"
	require.NotSame(t, shared, provider.httpClient)
	require.Same(t, shared.Transport, provider.httpClient.Transport)
	require.Nil(t, shared.CheckRedirect)
	result, err := provider.Complete(t.Context(), transportRequest("chat"))
	require.NoError(t, err)
	require.JSONEq(t, `{"ok":true}`, string(result.Content))
	_, _, err = embedding.NewOpenAIEmbeddingProvider(cfg, shared).Embed(t.Context(), "example")
	require.NoError(t, err)
	require.Equal(t, 2, chatCalls)
	require.Equal(t, 1, embeddingCalls)
	require.Same(t, shared, plain.httpClient)
}

func TestGatewayHeadersRefuseRedirectsWithoutMutatingSharedClient(t *testing.T) {
	targetCalls, redirectChecks := 0, 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalls++
		require.Empty(t, r.Header.Get("Helicone-Auth"))
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{}"}}]}`)
	}))
	defer target.Close()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer gateway.Close()
	client := gateway.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { redirectChecks++; return nil }
	cfg := transportConfig(gateway.URL, "provider-key", "chat")
	cfg.AIVerifierHeaders = map[string]string{"Helicone-Auth": "gateway-secret"}
	provider := NewOpenAI(cfg, client)
	result, err := provider.Complete(t.Context(), transportRequest("chat"))
	require.Error(t, err)
	require.Equal(t, http.StatusTemporaryRedirect, result.StatusCode)
	require.Equal(t, "response_status", result.Diagnostics.FailurePhase)
	require.Zero(t, targetCalls)
	require.Zero(t, redirectChecks)
	cfg.AIVerifierHeaders = nil
	_, err = NewOpenAI(cfg, client).Complete(t.Context(), transportRequest("chat"))
	require.NoError(t, err)
	require.Equal(t, 1, targetCalls)
	require.Equal(t, 1, redirectChecks)
}

func TestGatewayHeadersRejectionProtectsDiagnostics(t *testing.T) {
	for _, level := range []string{"info", "debug", "trace"} {
		t.Run(level, func(t *testing.T) {
			output, err := os.CreateTemp(t.TempDir(), "console-")
			require.NoError(t, err)
			defer output.Close()
			old := os.Stdout
			os.Stdout = output
			defer func() { os.Stdout = old }()
			cfg := transportConfig("", "provider-key", "chat")
			cfg.PostgresDSN = "postgres://user:password@localhost/db"
			cfg.AIVerifierHeaders = map[string]string{"Helicone-Auth": "Bearer gateway-secret", "Ocp-Apim-Subscription-Key": "subscription-secret"}
			secrets, err := cfg.OperationalSecrets()
			require.NoError(t, err)
			protector := observability.NewCredentialProtector(secrets...)
			logLevel := observability.LevelTrace
			if level == "info" {
				logLevel = slog.LevelInfo
			}
			if level == "debug" {
				logLevel = slog.LevelDebug
			}
			root := observability.NewWithProtector(logLevel, protector)
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "gateway subscription rejected: Bearer gateway-secret gateway-secret subscription-secret", http.StatusUnauthorized)
			}))
			defer gateway.Close()
			cfg.AIVerifierAPIURL = gateway.URL
			client := observability.DiagnosticHTTPClient(gateway.Client(), root.ContextSlog(), protector)
			recorder := observability.NewProviderExchangeRecorder(protector)
			result, failure := NewOpenAI(cfg, client).Complete(modelprovider.WithExchangeRecorder(t.Context(), recorder), transportRequest("chat"))
			require.Error(t, failure)
			var providerFailure *modelprovider.ProviderError
			require.ErrorAs(t, failure, &providerFailure)
			require.Equal(t, http.StatusUnauthorized, result.StatusCode)
			require.Equal(t, modelprovider.ProviderFailureClassHTTPClient, modelprovider.ProviderFailureDetails(failure).Class)
			require.NotContains(t, failure.Error(), "gateway-secret")
			require.NotContains(t, failure.Error(), "subscription-secret")
			require.NotNil(t, result.Diagnostics)
			require.Equal(t, "response_status", result.Diagnostics.FailurePhase)
			require.NotNil(t, result.Diagnostics.HTTPMS)
			require.GreaterOrEqual(t, *result.Diagnostics.HTTPMS, int64(0))
			exchanges := recorder.Snapshot()
			require.Len(t, exchanges, 1)
			for _, body := range [][]byte{exchanges[0].RequestBody, exchanges[0].ResponseBody, exchanges[0].ResponseBodyProjection} {
				require.NotContains(t, string(body), "gateway-secret")
				require.NotContains(t, string(body), "subscription-secret")
			}
			require.Contains(t, string(exchanges[0].ResponseBody), "gateway subscription rejected")
			_, err = output.Seek(0, io.SeekStart)
			require.NoError(t, err)
			logged, err := io.ReadAll(output)
			require.NoError(t, err)
			require.NotContains(t, string(logged), "gateway-secret")
			require.NotContains(t, string(logged), "subscription-secret")
			if level != "info" {
				require.Contains(t, string(logged), `"status_code":401`)
				require.Contains(t, string(logged), "ai_exchange_payload")
				require.Contains(t, string(logged), "gateway subscription rejected")
				require.Contains(t, string(logged), "elapsed_ms")
				require.Contains(t, string(logged), "exchange_id")
			}
			if level == "info" {
				require.Empty(t, string(logged), "payload diagnostics are debug-only")
			}
		})
	}
}
