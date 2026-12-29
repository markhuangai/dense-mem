package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func privateFixture(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))
	return path
}

func selectYAML(t *testing.T, body string) {
	t.Helper()
	t.Setenv(configFileKey, privateFixture(t, "version: 2\n"+body))
}

func TestYAMLMappingParity(t *testing.T) {
	clearEnv()
	t.Cleanup(clearEnv)
	headers := privateFixture(t, `{"X-Fixture":"private-marker-header"}`)
	key := privateFixture(t, "private-marker-key\n")
	dsn := "postgres://operator:private-marker-db@localhost/data"
	groups := map[string]map[string]any{
		"logging":      {"level": "info"},
		"app":          {"timezone": "UTC", "user_portal_base_path": "/example"},
		"control":      {"http_addr": ":9090", "portal_token": "private-marker-control"},
		"postgres":     {"host": "localhost", "port": 5433, "user": "operator", "password": "private-marker-db", "db": "data", "sslmode": "disable", "max_open_conns": 30, "max_idle_conns": 8, "advisory_lock_concurrency": 4, "conn_max_lifetime_seconds": 42, "migration_timeout_seconds": 60, "slow_query_threshold_ms": 100},
		"redis":        {"addr": "localhost:6379", "password": "private-marker-redis", "db": 1, "tls_enabled": true},
		"coordination": {"distributed_required": true},
		"http":         {"max_body_bytes": 65536, "auth_verify_max_concurrency": 4, "rate_limit_per_minute": 99},
		"sse":          {"heartbeat_seconds": 17, "max_duration_seconds": 300, "max_concurrent_streams": 8},
		"ai.embedding": {"api_url": "https://example.org/v1", "api_key": "private-marker-embedding", "model": "embedding", "dimensions": 1536, "omit_dimensions": true, "timeout_seconds": 31, "max_concurrency": 3, "max_batch_items": 2},
		"ai.verifier":  {"api_url": "https://example.org/verifier", "api_key": "private-marker-verifier", "headers_file": headers, "model": "verifier", "disable_temperature": true, "timeout_seconds": 35, "max_concurrency": 2, "max_input_tokens": 128000, "max_output_tokens": 16384, "max_candidate_context_tokens": 8192, "tokenizer": DefaultAIVerifierTokenizer},
		"ai.remember":  {"model": "remember"},
		"ai.decision":  {"provider": "openai", "auth_mode": "api_key", "api_url": "https://example.org/decision", "api_key": "private-marker-decision", "model": "decision", "max_input_tokens": 32000, "max_question_input_tokens": 31000, "timeout_seconds": 15, "max_concurrency": 2, "long_context_enabled": false},
		"session":      {"ingest_enabled": true},
		"recall":       {"expansion_enabled": true, "disable_query_embedding": true},
		"memory":       {"auto_write_confidence_threshold": 0.6},
		"telemetry":    {"enabled": true, "scrape_token": "private-marker-scrape"},
		"otlp":         {"enabled": true, "trace_endpoint": "https://example.org/traces", "metric_endpoint": "https://example.org/metrics", "trace_headers_file": headers, "metric_headers_file": headers},
		"exports":      {"audit_enabled": true, "diagnostic_bundle_enabled": true},
	}
	seen := map[string]bool{}
	compare := func() {
		t.Helper()
		doc := map[string]any{"version": 2}
		env := map[string]string{}
		for group, fields := range groups {
			if role, ok := strings.CutPrefix(group, "ai."); ok {
				if doc["ai"] == nil {
					doc["ai"] = map[string]any{}
				}
				doc["ai"].(map[string]any)[role] = fields
			} else {
				doc[group] = fields
			}
			for leaf, value := range fields {
				name := strings.ReplaceAll(group, ".", "_") + "_" + leaf
				switch group {
				case "exports":
					name = leaf
					if leaf == "audit_enabled" {
						name = "audit_export_enabled"
					}
				case "coordination":
					name = "distributed_coordination_required"
				case "http":
					if leaf != "max_body_bytes" {
						name = leaf
					}
				case "app":
					if leaf != "timezone" {
						name = leaf
					}
				case "logging":
					name = "log_level"
				case "ai.embedding":
					if strings.HasPrefix(leaf, "api_") {
						name = "ai_" + leaf
					} else {
						name = "ai_api_embedding_" + leaf
					}
				}
				field := strings.ToUpper(name)
				seen[field] = true
				env[field] = fmt.Sprint(value)
			}
		}
		for field := range yamlFields {
			require.NoError(t, os.Unsetenv(yamlFields[field].key))
		}
		require.NoError(t, os.Unsetenv(configFileKey))
		for field, value := range env {
			t.Setenv(field, value)
		}
		want, err := Load()
		require.NoError(t, err)
		for field := range env {
			require.NoError(t, os.Unsetenv(field))
		}
		encoded, err := json.Marshal(doc)
		require.NoError(t, err)
		path := privateFixture(t, string(encoded))
		values, err := readYAML(path, map[string]position{})
		require.NoError(t, err)
		require.True(t, reflect.DeepEqual(env, map[string]string(values)), "every path must resolve to its v1 key")
		t.Setenv(configFileKey, path)
		got, err := Load()
		require.NoError(t, err)
		require.Nil(t, got.RecallEvaluationHopExpected)
		require.NotNil(t, got.Sources)
		got.Sources = nil
		require.True(t, reflect.DeepEqual(want, got), "v1 and v2 application settings differ")
		data, err := json.Marshal(got)
		require.NoError(t, err)
		require.False(t, strings.Contains(string(data), "private-marker"))
	}
	compare()
	for _, role := range []string{"ai.embedding", "ai.verifier", "ai.decision"} {
		delete(groups[role], "api_key")
		groups[role]["api_key_file"] = key
	}
	groups["postgres"] = map[string]any{"dsn_file": privateFixture(t, dsn)}
	compare()
	groups["postgres"] = map[string]any{"dsn": dsn}
	compare()
	require.Len(t, seen, 76)
	require.NotContains(t, yamlFields, "recall.multi_hop_enabled")
	require.NotContains(t, seen, "RECALL_MULTI_HOP_ENABLED")
	require.Len(t, yamlFields, len(seen))
}

func TestYAMLDecisionManagedIdentity(t *testing.T) {
	clearEnv()
	t.Cleanup(clearEnv)
	setRequiredEnv()
	decisionEnvironment(t)
	t.Setenv("AI_DECISION_AUTH_MODE", "api_key")
	t.Setenv("AI_DECISION_API_KEY_FILE", "/missing")
	const settings = `ai:
  decision:
    provider: microsoft
    auth_mode: managed_identity
    api_url: https://example.services.ai.azure.com/providers/microsoft/v1
    model: alias
    max_input_tokens: 32000
    max_question_input_tokens: 32000`
	selectYAML(t, settings)
	_, err := Load()
	require.ErrorContains(t, err, "must be empty for managed identity")
	selectYAML(t, settings+"\n    api_key_file: \"\"")
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, DecisionManagedIdentity, cfg.Decision.AuthMode)
	require.True(t, cfg.Decision.Configured())
}

func TestYAMLStrictDocument(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	t.Cleanup(clearEnv)
	for _, raw := range []string{"", "{}", "[]", "---", "version: 1", "version: '2'", "version: 2\nversion: 2", "version: 2\n---\n{}", "version: 2\n---\n[", "version: 2\nai: [", "version: 2\n!!str app: {}"} {
		t.Setenv(configFileKey, privateFixture(t, raw))
		_, err := Load()
		require.Error(t, err)
	}
	for _, bad := range []string{"private-marker: x", "ai: {verifier: {private-marker: y}}", "ai.verifier.model: x", "app: {timezone: UTC, timezone: UTC}", "redis: &r {}", "app: &r {}\nredis: *r", "app: {<<: {timezone: UTC}}", "app: []", "ai: {embedding: null}", "control: {portal_token: null}", "control: {portal_token: 42}", "control: {portal_token: !!str true}", `control: {portal_token: "x\0y"}`, "logging: {level: [info]}", "postgres: {port: '5432'}", "postgres: {port: 0x12}", "session: {ingest_enabled: yes}", "redis: {tls_enabled: FALSE}", "memory: {auto_write_confidence_threshold: .nan}", "memory: {auto_write_confidence_threshold: .inf}", "http: {addr: ':80'}", "dangerously_skip_ai_security_check: true", "dense_mem_eval_recall_run: x", "public_base_url: x"} {
		selectYAML(t, bad)
		_, err := Load()
		var fail *ValidationError
		require.ErrorAs(t, err, &fail)
		require.Equal(t, configFileKey, fail.Field)
		require.Positive(t, fail.Line)
		require.NotContains(t, err.Error(), "private-marker")
	}
}

func TestYAMLFiles(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	t.Cleanup(clearEnv)
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("config.yaml", []byte("invalid"), 0600))
	for _, path := range []string{"", "config.yaml", ".", "missing"} {
		t.Setenv(configFileKey, path)
		cfg, err := Load()
		if path == "" {
			require.NoError(t, err)
			require.Nil(t, cfg.Sources)
		} else {
			require.Error(t, err)
		}
	}
	raw := "version: 2\n#"
	raw += strings.Repeat("x", maxConfigBytes-len(raw))
	require.NoError(t, os.Symlink(privateFixture(t, raw), "mounted"))
	t.Setenv(configFileKey, "mounted")
	_, err := Load()
	require.NoError(t, err)
	t.Setenv(configFileKey, privateFixture(t, raw+"x"))
	_, err = Load()
	require.ErrorContains(t, err, "65536")
}

func TestYAMLResolution(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	t.Cleanup(clearEnv)
	t.Setenv("AI_API_KEY", "synthetic")
	t.Setenv("AI_VERIFIER_MAX_CONCURRENCY", "invalid")
	t.Setenv(configFileKey, "../../examples/config.example.yaml")
	cfg, err := Load()
	require.NoError(t, err)
	require.NoError(t, cfg.ValidateServerStartup())
	require.Equal(t, 3, cfg.AIVerifierMaxConcurrency)
	require.Equal(t, "invalid", os.Getenv("AI_VERIFIER_MAX_CONCURRENCY"))
	require.Contains(t, cfg.Sources.Overrides, "AI_VERIFIER_MAX_CONCURRENCY")
	t.Setenv("AI_VERIFIER_MAX_CONCURRENCY", "7")
	setRequiredEmbeddingEnv()
	t.Setenv("SESSION_INGEST_ENABLED", "true")
	t.Setenv("REDIS_DB", "1")
	selectYAML(t, `control: {portal_token: ""}
session: {ingest_enabled: false}
redis: {db: 0}
ai:
  verifier: {model: test}
  decision: {api_key_file: missing}`)
	cfg, err = Load()
	require.NoError(t, err)
	require.Empty(t, cfg.ControlPortalToken)
	require.ErrorContains(t, cfg.ValidateServerStartup(), "CONTROL_PORTAL_TOKEN")
	require.Equal(t, []string{"CONTROL_PORTAL_TOKEN"}, cfg.Sources.Empty)
	require.False(t, cfg.SessionIngestEnabled)
	require.Zero(t, cfg.RedisDB)
	require.Equal(t, 7, cfg.AIVerifierMaxConcurrency)
	require.True(t, cfg.AIVerifierAPIKey == cfg.AIAPIKey)
	selectYAML(t, `ai:
  decision: {provider: openai, api_url: https://example.org/v1, api_key: synthetic, model: test, max_input_tokens: 4000}`)
	cfg, err = Load()
	require.NoError(t, err)
	require.True(t, cfg.Decision.QuestionInputInheritsRequest)
	require.Equal(t, 4000, cfg.Decision.MaxQuestionInputTokens)
	for body, field := range map[string]string{
		"ai: {verifier: {max_concurrency: 0}}":           "AI_VERIFIER_MAX_CONCURRENCY",
		"ai: {verifier: {api_url: https://example.org}}": "AI_VERIFIER_API_KEY",
		"ai: {verifier: {headers_file: missing}}":        "AI_VERIFIER_HEADERS_FILE",
		"ai: {embedding: {api_key_file: missing}}":       "choose one credential source",
		"otlp: {enabled: true}":                          "OTLP_ENABLED",
		"coordination: {distributed_required: true}":     "REDIS_ADDR",
	} {
		selectYAML(t, body)
		_, err = Load()
		require.ErrorContains(t, err, field)
	}
	t.Setenv("AI_API_KEY_FILE", "missing")
	selectYAML(t, "ai: {embedding: {api_key: direct}}")
	_, err = Load()
	require.ErrorContains(t, err, "choose one credential source")
	t.Setenv("AI_API_KEY_FILE", "")
	t.Setenv("AI_ASSESSOR_MODEL", "retired")
	_, err = Load()
	require.ErrorContains(t, err, "AI_ASSESSOR")
	t.Setenv("AI_ASSESSOR_MODEL", "")
	t.Setenv("DENSE_MEM_EVAL_RECALL_RUN", "invalid")
	_, err = Load()
	require.ErrorContains(t, err, "invalid CI Recall")
}

func TestYAMLDatabaseAndProtection(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	t.Cleanup(clearEnv)
	selectYAML(t, "postgres: {host: alternate}")
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, "dsn", cfg.Sources.PostgresMode)
	require.True(t, cfg.PostgresDSN == os.Getenv("POSTGRES_DSN"))
	selectYAML(t, "postgres: {dsn_file: missing}")
	_, err = Load()
	require.ErrorContains(t, err, "cannot be combined")
	cfg, err = LoadWithPostgresDSN("postgres://operator/db")
	require.NoError(t, err)
	require.Equal(t, "operator", cfg.Sources.PostgresMode)
	require.Equal(t, "postgres://operator/db", cfg.PostgresDSN)
	t.Setenv("POSTGRES_DSN_FILE", "missing")
	selectYAML(t, "postgres: {dsn: 'postgres://alternate/db'}")
	_, err = Load()
	require.ErrorContains(t, err, "cannot be combined")
	t.Setenv("POSTGRES_DSN_FILE", "")
	for _, password := range []string{"a@b# ?", strings.Repeat("@", 3000)} {
		selectYAML(t, `postgres: {dsn: "", host: localhost, user: operator, password: "`+password+`", db: data}`)
		cfg, err = Load()
		require.NoError(t, err)
		require.Equal(t, "components", cfg.Sources.PostgresMode)
		parsed, err := pgconn.ParseConfig(cfg.PostgresDSN)
		require.NoError(t, err)
		require.True(t, parsed.Password == password)
		_, err = cfg.OperationalSecrets()
		if len(password) > 100 {
			require.ErrorContains(t, err, "8192")
		} else {
			require.NoError(t, err)
		}
	}
	selectYAML(t, "control: {portal_token: "+strings.Repeat("x", 8193)+"}")
	cfg, err = Load()
	require.NoError(t, err)
	_, err = cfg.OperationalSecrets()
	require.ErrorContains(t, err, "8192")
}

func TestYAMLMissingPostgresOrigin(t *testing.T) {
	clearEnv()
	t.Cleanup(clearEnv)
	selectYAML(t, "")
	cfg, err := Load()
	require.ErrorContains(t, err, "POSTGRES_DSN")
	source, _, _ := cfg.Sources.Origin("POSTGRES_DSN")
	require.Equal(t, "unset", source)
	t.Setenv("POSTGRES_DSN", "postgres://localhost/data")
	selectYAML(t, `postgres: {dsn: ""}`)
	cfg, err = Load()
	require.ErrorContains(t, err, "POSTGRES_DSN")
	source, line, column := cfg.Sources.Origin("POSTGRES_DSN")
	require.Equal(t, "yaml", source)
	require.Equal(t, 2, line)
	require.Positive(t, column)
}

func TestYAMLRejectsRetiredRecallHop(t *testing.T) {
	for _, value := range []string{"true", "false"} {
		path := privateFixture(t, "version: 2\nrecall:\n  multi_hop_enabled: "+value+"\n")
		_, err := readYAML(path, map[string]position{})
		require.ErrorContains(t, err, "unknown setting under recall")
	}
}

func TestYAMLRejectsRetiredTelemetryQueries(t *testing.T) {
	for _, key := range []string{"prometheus_url", "prometheus_job", "query_timeout_seconds"} {
		for _, value := range []string{`""`, "5"} {
			path := privateFixture(t, "version: 2\ntelemetry:\n  enabled: false\n  "+key+": "+value+"\n")
			_, err := readYAML(path, map[string]position{})
			require.ErrorContains(t, err, "unknown setting under telemetry")
		}
	}
}
