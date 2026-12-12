package config_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/embedding"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	decisionprovider "github.com/markhuangai/dense-mem/internal/provider/decision"
	"github.com/markhuangai/dense-mem/internal/provider/structured"
	"github.com/stretchr/testify/require"
)

func TestProviderCredentialFilesRealAdaptersAndSink(t *testing.T) {
	keys := map[string]string{"embedding": "synthetic-file-embedding", "verifier": "synthetic-file-verifier", "decision": "synthetic-file-decision"}
	var mu sync.Mutex
	seen := map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.URL.Path] = r.Header.Get("Authorization")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/embedding/embeddings":
			_, _ = io.WriteString(w, `{"model":"fixture","data":[{"index":0,"embedding":[1,0,0]}]}`)
		case "/verifier/chat/completions":
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"{}"}}]}`)
		case "/decision/decisions":
			_, _ = io.WriteString(w, `{"model":"fixture","answers":[{"name":"safe","type":"predicate","probability":0.001}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	var credentialPaths []string
	for field, value := range map[string]string{
		"POSTGRES_DSN": "postgres://fixture:synthetic-postgres-password-only-97284@invalid/fixture?sslmode=disable", "CONTROL_PORTAL_TOKEN": "synthetic-control",
		"AI_API_URL": server.URL + "/embedding", "AI_API_EMBEDDING_MODEL": "fixture", "AI_API_EMBEDDING_DIMENSIONS": "3",
		"AI_VERIFIER_API_URL": server.URL + "/verifier", "AI_VERIFIER_MODEL": "fixture",
		"AI_DECISION_PROVIDER": "openai", "AI_DECISION_API_URL": server.URL + "/decision", "AI_DECISION_MODEL": "fixture",
		"AI_DECISION_MAX_INPUT_TOKENS": "32000", "AI_DECISION_MAX_QUESTION_INPUT_TOKENS": "32000",
		"AI_DECISION_LONG_CONTEXT_ENABLED": "false", "LOG_LEVEL": "",
	} {
		t.Setenv(field, value)
	}
	for field, role := range map[string]string{"AI_API_KEY": "embedding", "AI_VERIFIER_API_KEY": "verifier", "AI_DECISION_API_KEY": "decision"} {
		path := filepath.Join(t.TempDir(), role)
		require.NoError(t, os.WriteFile(path, []byte(keys[role]+"\n"), 0600))
		t.Setenv(field, "")
		t.Setenv(field+"_FILE", path)
		credentialPaths = append(credentialPaths, path)
	}
	cfg, err := config.Load()
	require.NoError(t, err)
	for _, path := range credentialPaths {
		require.NoError(t, os.WriteFile(path, []byte("rotated-synthetic-key\n"), 0600))
	}
	secrets, err := cfg.OperationalSecrets()
	require.NoError(t, err)
	protector := observability.NewCredentialProtector(secrets...)
	var logs bytes.Buffer
	logger := observability.NewConsoleWithProtector(cfg.LogLevel, protector, &logs)
	_, _, err = embedding.NewOpenAIEmbeddingProvider(&cfg, server.Client()).Embed(context.Background(), "fixture")
	require.NoError(t, err)
	_, err = structured.NewOpenAI(&cfg, server.Client()).Complete(context.Background(), modelprovider.StructuredRequest{Model: "fixture", Schema: map[string]any{}})
	require.NoError(t, err)
	provider, err := decisionprovider.New(cfg.Decision, cfg.AIVerifierTokenizer, server.Client(), logger, protector, nil)
	require.NoError(t, err)
	_, err = provider.Decide(context.Background(), modelprovider.DecisionRequest{Workload: "credential-fixture", Groups: []modelprovider.DecisionGroup{{ID: "fixture", Input: map[string]string{"text": "fixture"}, Questions: []modelprovider.DecisionQuestion{{Name: "safe", Type: modelprovider.DecisionPredicate, Instructions: "Is this unsafe?"}}}}})
	require.NoError(t, err)
	for role, key := range keys {
		logger.DebugContext(context.Background(), "credential.fixture", observability.String("role", role), observability.String("echo", key))
	}
	redactedRoles := map[string]string{}
	decisionCompleted := false
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var record struct {
			Message string `json:"msg"`
			Level   string `json:"level"`
			Role    string `json:"role"`
			Echo    string `json:"echo"`
		}
		require.NoError(t, json.Unmarshal(line, &record))
		if record.Message == "credential.fixture" {
			require.Equal(t, "DEBUG", record.Level)
			require.NotContains(t, redactedRoles, record.Role)
			redactedRoles[record.Role] = record.Echo
		}
		if record.Message == "decision.exchange.completed" {
			decisionCompleted = true
		}
	}
	require.Equal(t, map[string]string{
		"embedding": observability.CredentialProtectionRedacted,
		"verifier":  observability.CredentialProtectionRedacted,
		"decision":  observability.CredentialProtectionRedacted,
	}, redactedRoles)
	require.True(t, decisionCompleted)
	for _, key := range keys {
		require.NotContains(t, logs.String(), key)
	}
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, map[string]string{
		"/embedding/embeddings":      "Bearer " + keys["embedding"],
		"/verifier/chat/completions": "Bearer " + keys["verifier"],
		"/decision/decisions":        "Bearer " + keys["decision"],
	}, seen)
}
