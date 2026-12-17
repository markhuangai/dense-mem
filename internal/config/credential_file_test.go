package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
)

func TestCredentialFile(t *testing.T) {
	for _, field := range []string{"AI_API_KEY", "AI_VERIFIER_API_KEY", "AI_DECISION_API_KEY"} {
		t.Run(field, func(t *testing.T) {
			for _, tc := range []struct {
				name, content, direct string
				valid                 bool
			}{
				{"exact", "synthetic-key", "", true},
				{"lf", "synthetic-key\n", "", true},
				{"crlf", "synthetic-key\r\n", "", true},
				{"http-allowed", "key\t\xffother", "", true},
				{"maximum", strings.Repeat("k", observability.MaxCredentialSecretBytes) + "\r\n", "", true},
				{"oversize", strings.Repeat("k", observability.MaxCredentialSecretBytes+1), "", false},
				{"empty", "", "", false},
				{"blank", " \n", "", false},
				{"leading", " key", "", false},
				{"trailing", "key \n", "", false},
				{"multiline", "key\nother", "", false},
				{"nul", "key\x00other", "", false},
				{"control", "key\x01other", "", false},
				{"delete", "key\x7fother", "", false},
				{"cr", "key\r", "", false},
				{"conflict", "file-private", "direct-private", false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					path := filepath.Join(t.TempDir(), "private-path")
					require.NoError(t, os.WriteFile(path, []byte(tc.content), 0600))
					t.Setenv(field+"_FILE", path)
					key, err := inputs(nil).loadCredentialFile(field, tc.direct)
					if tc.valid {
						require.NoError(t, err)
						require.Equal(t, strings.TrimSuffix(strings.TrimSuffix(tc.content, "\n"), "\r"), key)
						return
					}
					var typed *ValidationError
					require.ErrorAs(t, err, &typed)
					require.Equal(t, field+"_FILE", typed.Field)
					if tc.direct != "" {
						require.Contains(t, typed.Message, "choose one credential source")
					} else {
						require.Contains(t, typed.Message, "provide one nonempty HTTP header credential line")
					}
					require.NotContains(t, err.Error(), path)
					require.NotContains(t, err.Error(), "private")
					require.Empty(t, key)
				})
			}
			t.Setenv(field+"_FILE", "")
			key, err := inputs(nil).loadCredentialFile(field, "")
			require.NoError(t, err)
			require.Empty(t, key)
			key, err = inputs(nil).loadCredentialFile(field, " exact direct value ")
			require.NoError(t, err)
			require.Equal(t, " exact direct value ", key)
			path := filepath.Join(t.TempDir(), "missing-private")
			for _, invalid := range []string{path, t.TempDir()} {
				t.Setenv(field+"_FILE", invalid)
				_, err := inputs(nil).loadCredentialFile(field, "")
				var typed *ValidationError
				require.ErrorAs(t, err, &typed)
				require.Equal(t, field+"_FILE", typed.Field)
				require.Contains(t, typed.Message, "mount a readable regular credential file")
				require.NotContains(t, err.Error(), invalid)
			}
			target := filepath.Join(t.TempDir(), "key")
			require.NoError(t, os.WriteFile(target, []byte("projected-key\n"), 0600))
			link := filepath.Join(t.TempDir(), "projected")
			require.NoError(t, os.Symlink(target, link))
			t.Setenv(field+"_FILE", link)
			key, err = inputs(nil).loadCredentialFile(field, "")
			require.NoError(t, err)
			require.Equal(t, "projected-key", key)
		})
	}
}

func TestLoadProviderCredentialFiles(t *testing.T) {
	clearEnv()
	t.Cleanup(clearEnv)
	setRequiredEnv()
	setRequiredEmbeddingEnv()
	for _, field := range []string{"AI_API_KEY", "AI_VERIFIER_API_KEY", "AI_DECISION_API_KEY"} {
		t.Setenv(field, "")
		path := filepath.Join(t.TempDir(), field)
		require.NoError(t, os.WriteFile(path, []byte(field+"-fixture\n"), 0600))
		t.Setenv(field+"_FILE", path)
	}
	t.Setenv("AI_VERIFIER_API_URL", "https://example.com/v1")
	t.Setenv("AI_DECISION_PROVIDER", "openai")
	t.Setenv("AI_DECISION_API_URL", "https://decision.invalid/v1")
	t.Setenv("AI_DECISION_MODEL", "fixture")
	t.Setenv("AI_DECISION_MAX_INPUT_TOKENS", "32000")
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, "AI_API_KEY-fixture", cfg.AIAPIKey)
	require.Equal(t, "AI_VERIFIER_API_KEY-fixture", cfg.AIVerifierAPIKey)
	require.Equal(t, "AI_DECISION_API_KEY-fixture", cfg.Decision.APIKey)
	secrets, err := cfg.OperationalSecrets()
	require.NoError(t, err)
	for _, key := range []string{cfg.AIAPIKey, cfg.AIVerifierAPIKey, cfg.Decision.APIKey} {
		require.Contains(t, secrets, key)
	}
	t.Setenv("AI_VERIFIER_API_URL", "")
	cfg, err = Load()
	require.NoError(t, err)
	require.Equal(t, "AI_VERIFIER_API_KEY-fixture", cfg.AIVerifierAPIKey)
	require.NotEqual(t, cfg.AIAPIKey, cfg.AIVerifierAPIKey)
	require.Equal(t, cfg.AIAPIURL, cfg.AIVerifierAPIURL)
	t.Setenv("AI_VERIFIER_API_URL", cfg.AIAPIURL)
	t.Setenv("AI_VERIFIER_API_KEY_FILE", "")
	_, err = Load()
	require.ErrorContains(t, err, "AI_VERIFIER_API_KEY")
	t.Setenv("AI_VERIFIER_API_URL", "")
	cfg, err = Load()
	require.NoError(t, err)
	require.Equal(t, cfg.AIAPIKey, cfg.AIVerifierAPIKey)
	t.Setenv("AI_DECISION_PROVIDER", "disabled")
	t.Setenv("AI_DECISION_API_KEY_FILE", "/missing/synthetic-key")
	t.Setenv("AI_DECISION_API_KEY", " residual-key ")
	cfg, err = Load()
	require.NoError(t, err)
	require.Equal(t, "residual-key", cfg.Decision.APIKey)
}
