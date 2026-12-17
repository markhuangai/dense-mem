package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
)

func TestVerifierHeadersAdmission(t *testing.T) {
	file := filepath.Join(t.TempDir(), "private-headers.json")
	t.Setenv("AI_VERIFIER_HEADERS_FILE", file)
	var cfg Config
	require.ErrorContains(t, inputs(nil).loadAIVerifierHeaders(&cfg, false), "AI_VERIFIER_HEADERS_FILE")
	err := inputs(nil).loadAIVerifierHeaders(&cfg, true)
	require.Error(t, err)
	require.NotContains(t, err.Error(), file)
	for _, raw := range []string{`null`, `{`, `{"Helicone-Auth":"one","Helicone-Auth":"two"}`, `{"Helicone-Auth":"one","Helicone-\u0041uth":"two"}`, `{"Helicone-Auth":null}`, `{"Helicone-Auth":"secret\r\nInjected: yes"}`, `{"Helicone-Auth":"one","helicone-auth":"two"}`, `{"Bad Header":"secret"}`, strings.Repeat("a", 8193), `{"Helicone-Auth":"secret"} {}`} {
		require.NoError(t, os.WriteFile(file, []byte(raw), 0600))
		err := inputs(nil).loadAIVerifierHeaders(&cfg, true)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret")
		require.NotContains(t, err.Error(), file)
	}
	for _, headers := range []map[string]string{
		{"Helicone-Auth": strings.Repeat("x", 2049)},
		{strings.Repeat("X", 129): "value"},
		func() map[string]string {
			headers := make(map[string]string)
			for i := range 17 {
				headers[fmt.Sprintf("X-Credential-%d", i)] = "value"
			}
			return headers
		}(),
	} {
		raw, err := json.Marshal(headers)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(file, raw, 0600))
		require.Error(t, inputs(nil).loadAIVerifierHeaders(&cfg, true))
	}
	for _, name := range []string{"hOsT", "authorization", "Content-Type", "Content-Length", "Accept-Encoding", "Connection", "Transfer-Encoding", "cookie", "Cookie2", "Set-Cookie", "Proxy-Authorization", "Proxy-Authenticate", "Proxy-Connection", "WWW-Authenticate", "Keep-Alive", "TE", "Trailer", "Upgrade", "Expect", "Forwarded", "X-Forwarded-Host", "Via", "User-Agent", "X-Original-URL", "X-Rewrite-URL", "X-HTTP-Method-Override", "X-HTTP-Method", "X-Method-Override"} {
		t.Run(name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]string{name: "private-value"})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(file, raw, 0600))
			err = inputs(nil).loadAIVerifierHeaders(&cfg, true)
			require.Error(t, err)
			require.NotContains(t, err.Error(), name)
			require.NotContains(t, err.Error(), "private-value")
		})
	}
	require.NoError(t, os.WriteFile(file, []byte(`{"helicone-auth":"Bearer gateway-secret","ocp-apim-subscription-key":"subscription-secret"}`), 0600))
	require.NoError(t, inputs(nil).loadAIVerifierHeaders(&cfg, true))
	require.Equal(t, map[string]string{"Helicone-Auth": "Bearer gateway-secret", "Ocp-Apim-Subscription-Key": "subscription-secret"}, cfg.AIVerifierHeaders)
	snapshot := cfg.GetAIVerifierHeaders()
	snapshot["Helicone-Auth"] = "changed"
	require.Equal(t, "Bearer gateway-secret", cfg.AIVerifierHeaders["Helicone-Auth"])
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	require.NotContains(t, string(raw), file)
	require.NotContains(t, string(raw), "gateway-secret")
	t.Setenv("AI_VERIFIER_HEADERS_FILE", "")
	cfg = Config{}
	require.NoError(t, inputs(nil).loadAIVerifierHeaders(&cfg, false))
	require.Empty(t, cfg.AIVerifierHeaders)
}

func TestVerifierHeadersLoadRequiresExplicitEndpoint(t *testing.T) {
	clearEnv()
	t.Cleanup(clearEnv)
	setRequiredEnv()
	setRequiredEmbeddingEnv()
	file := filepath.Join(t.TempDir(), "headers.json")
	require.NoError(t, os.WriteFile(file, []byte(`{"Helicone-Auth":"Bearer gateway-secret"}`), 0600))
	t.Setenv("AI_VERIFIER_HEADERS_FILE", file)
	_, err := Load()
	require.ErrorContains(t, err, "AI_VERIFIER_HEADERS_FILE")
	t.Setenv("AI_VERIFIER_API_URL", "https://gateway.example/v1")
	_, err = Load()
	require.ErrorContains(t, err, "AI_VERIFIER_API_KEY")
	t.Setenv("AI_VERIFIER_API_KEY", "verifier-key")
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, "Bearer gateway-secret", cfg.AIVerifierHeaders["Helicone-Auth"])
}

func TestVerifierHeaderSecretsProtectReflectedCredentials(t *testing.T) {
	cfg := Config{PostgresDSN: "postgres://user:password@localhost/db", AIVerifierHeaders: map[string]string{"Helicone-Auth": "bEaReR gateway-secret", "Ocp-Apim-Subscription-Key": "subscription-secret"}}
	secrets, err := cfg.OperationalSecrets()
	require.NoError(t, err)
	require.Contains(t, secrets, "gateway-secret")
	protector := observability.NewCredentialProtector(secrets...)
	protected := protector.Snapshot(map[string]string{"reason": "gateway rejected gateway-secret subscription-secret bEaReR gateway-secret"}, 8192)
	require.Equal(t, observability.CredentialProtectionAvailable, protected.UnavailableReason)
	raw, err := json.Marshal(protected.Value)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "gateway-secret")
	require.NotContains(t, string(raw), "subscription-secret")
	require.Contains(t, string(raw), "gateway rejected")
}

func TestVerifierHeadersRejectNullWhilePreservingExportCompatibility(t *testing.T) {
	file := filepath.Join(t.TempDir(), "headers.json")
	t.Setenv("AI_VERIFIER_HEADERS_FILE", file)
	for _, raw := range []string{`{"Helicone-Auth":null}`, `{"Helicone-Auth":"one","Helicone-Auth":"two"}`} {
		require.NoError(t, os.WriteFile(file, []byte(raw), 0600))
		var cfg Config
		require.Error(t, inputs(nil).loadAIVerifierHeaders(&cfg, true))
		headers, err := readExportHeaders(file, "OTLP_TRACE_HEADERS_FILE")
		require.NoError(t, err)
		if strings.Contains(raw, "null") {
			require.Equal(t, "", headers["Helicone-Auth"])
		} else {
			require.Equal(t, "two", headers["Helicone-Auth"])
		}
	}
	require.NoError(t, os.WriteFile(file, []byte(`{"Helicone-Auth":""}`), 0600))
	var cfg Config
	require.NoError(t, inputs(nil).loadAIVerifierHeaders(&cfg, true))
	require.Equal(t, map[string]string{"Helicone-Auth": ""}, cfg.AIVerifierHeaders)
}
