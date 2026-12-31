package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/observability"
)

// clearEnv clears all config-related environment variables
func clearEnv() {
	envVars := []string{
		"DENSE_MEM_CONFIG_FILE",
		"DENSE_MEM_EVAL_TOPIC_RUN",
		"POSTGRES_DSN",
		"POSTGRES_DSN_FILE",
		"POSTGRES_HOST",
		"POSTGRES_PORT",
		"POSTGRES_USER",
		"POSTGRES_PASSWORD",
		"POSTGRES_DB",
		"POSTGRES_SSLMODE",
		"POSTGRES_READ_DSN",
		"POSTGRES_MAX_OPEN_CONNS",
		"POSTGRES_ADVISORY_LOCK_CONCURRENCY",
		"POSTGRES_MAX_IDLE_CONNS",
		"POSTGRES_CONN_MAX_LIFETIME_SECONDS",
		"POSTGRES_MIGRATION_TIMEOUT_SECONDS",
		"POSTGRES_SLOW_QUERY_THRESHOLD_MS",
		"REDIS_ADDR",
		"REDIS_PASSWORD",
		"REDIS_DB",
		"REDIS_TLS_ENABLED",
		"DISTRIBUTED_COORDINATION_REQUIRED",
		"HTTP_MAX_BODY_BYTES",
		"AUTH_VERIFY_MAX_CONCURRENCY",
		"RATE_LIMIT_PER_MINUTE",
		"SSE_HEARTBEAT_SECONDS",
		"SSE_MAX_DURATION_SECONDS",
		"SSE_MAX_CONCURRENT_STREAMS",
		"RECALL_MULTI_HOP_ENABLED",
		"AI_API_URL",
		"AI_API_KEY",
		"AI_API_KEY_FILE",
		"AI_API_EMBEDDING_MODEL",
		"AI_API_EMBEDDING_DIMENSIONS",
		"AI_API_EMBEDDING_OMIT_DIMENSIONS",
		"AI_API_EMBEDDING_TIMEOUT_SECONDS",
		"AI_API_EMBEDDING_MAX_CONCURRENCY",
		"AI_API_EMBEDDING_MAX_BATCH_ITEMS",
		// Knowledge-pipeline knobs
		"AI_VERIFIER_API_URL",
		"AI_VERIFIER_HEADERS_FILE",
		"AI_VERIFIER_API_KEY",
		"AI_VERIFIER_API_KEY_FILE",
		"AI_DECISION_API_KEY_FILE",
		"AI_VERIFIER_MODEL",
		"AI_REMEMBER_MODEL",
		"AI_CONFLICT_REVIEW_MODEL",
		"AI_DREAM_GRAPH_MODEL",
		"AI_COMMUNITY_SUMMARY_MODEL",
		"AI_VERIFIER_DISABLE_TEMPERATURE",
		"AI_VERIFIER_TIMEOUT_SECONDS",
		"AI_VERIFIER_MAX_CONCURRENCY",
		"AI_VERIFIER_MAX_INPUT_TOKENS",
		"AI_VERIFIER_MAX_OUTPUT_TOKENS",
		"AI_VERIFIER_MAX_CANDIDATE_CONTEXT_TOKENS",
		"AI_VERIFIER_TOKENIZER",
		"MEMORY_AUTO_WRITE_CONFIDENCE_THRESHOLD",
		"AI_VERIFIER_MAX_INPUT_BYTES",
		"AI_VERIFIER_MAX_OUTPUT_BYTES",
		"AI_VERIFIER_MAX_CANDIDATE_CONTEXT_BYTES",
		"AI_ASSESSOR_MODEL",
		"AI_ASSESSOR_MAX_INPUT_TOKENS",
		"CONTROL_HTTP_ADDR",
		"CONTROL_PORTAL_TOKEN",
		"MCP_TRANSPORT",
		"TELEMETRY_ENABLED",
		"TELEMETRY_PROMETHEUS_URL",
		"TELEMETRY_PROMETHEUS_JOB",
		"TELEMETRY_QUERY_TIMEOUT_SECONDS",
		"TELEMETRY_SCRAPE_TOKEN",
		"APP_TIMEZONE",
		"CONFLICT_REVIEW_TTL_DAYS",
		"CONFLICT_REVIEW_START_TIME_LOCAL",
		"CONFLICT_REVIEW_MAX_CONCURRENCY",
		"CONFLICT_REVIEW_BATCH_SIZE",
		"CONFLICT_REVIEW_LEASE_SECONDS",
		"CONFLICT_REVIEW_MAX_ATTEMPTS",
		"CONFLICT_REVIEW_JITTER_SECONDS",
		"SSO_PUBLIC_BASE_URL",
		"SSO_ENTITLEMENT_CACHE_TTL_SECONDS",
		"SSO_SESSION_TTL_SECONDS",
		"SSO_STATE_TTL_SECONDS",
		"SSO_HTTP_TIMEOUT_SECONDS",
		"SSO_COOKIE_SECURE",
		"LOG_LEVEL",
	}
	for _, v := range envVars {
		os.Unsetenv(v)
	}
}

// setRequiredEnv sets the minimum required environment variables for a valid config
func setRequiredEnv() {
	os.Setenv("POSTGRES_DSN", "postgres://user:pass@localhost/db?sslmode=disable")
	os.Setenv("CONTROL_PORTAL_TOKEN", "control-secret")
}

func setRequiredEmbeddingEnv() {
	os.Setenv("AI_API_URL", "https://example.com/v1")
	os.Setenv("AI_API_KEY", "sk-test")
	os.Setenv("AI_API_EMBEDDING_MODEL", "text-embedding-3-small")
	os.Setenv("AI_API_EMBEDDING_DIMENSIONS", "1536")
}

func setRequiredModelEnv() {
	os.Setenv("AI_VERIFIER_MODEL", "verifier-model")
}

func TestTopicSeedGenerationConfiguration(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	defer clearEnv()
	t.Setenv("AI_VERIFIER_MODEL", "dense-mem-testing")
	t.Setenv("AI_API_EMBEDDING_MAX_CONCURRENCY", "2")
	prefix := "local-" + strings.Repeat("a", 32) + "-"
	for _, tc := range []struct {
		run, workers string
		valid        bool
	}{
		{prefix + "hotpotqa", "64", true}, {prefix + "musique", "16", true},
		{prefix + "hotpotqa", "33", false}, {prefix + "musique", "64", false},
		{"42-hotpotqa", "4", false}, {prefix + "unknown", "4", false},
	} {
		t.Setenv("DENSE_MEM_EVAL_TOPIC_RUN", tc.run)
		t.Setenv("AI_VERIFIER_MAX_CONCURRENCY", tc.workers)
		cfg, err := Load()
		if tc.valid {
			require.NoError(t, err)
			require.Equal(t, tc.run, cfg.TopicSeedRun)
		} else {
			require.ErrorContains(t, err, "DENSE_MEM_EVAL_TOPIC_RUN")
		}
	}
}

func TestLoadDefaults(t *testing.T) {
	clearEnv()
	setRequiredEnv()

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}
	// Test listener defaults
	if DefaultHTTPPort != "8080" {
		t.Errorf("DefaultHTTPPort = %q, want %q", DefaultHTTPPort, "8080")
	}
	if DefaultHTTPAddr != ":8080" {
		t.Errorf("DefaultHTTPAddr = %q, want %q", DefaultHTTPAddr, ":8080")
	}

	// Test integer defaults
	if cfg.RateLimitPerMinute != 100 {
		t.Errorf("RateLimitPerMinute default = %d, want %d", cfg.RateLimitPerMinute, 100)
	}
	if cfg.HTTPMaxBodyBytes != 1048576 {
		t.Errorf("HTTPMaxBodyBytes default = %d, want %d", cfg.HTTPMaxBodyBytes, 1048576)
	}
	if cfg.GetPostgresSlowQueryThresholdMS() != DefaultPostgresSlowQueryThresholdMS {
		t.Errorf("PostgresSlowQueryThresholdMS default = %d, want %d", cfg.GetPostgresSlowQueryThresholdMS(), DefaultPostgresSlowQueryThresholdMS)
	}
	if cfg.AuthVerifyMaxConcurrency != 8 {
		t.Errorf("AuthVerifyMaxConcurrency default = %d, want %d", cfg.AuthVerifyMaxConcurrency, 8)
	}
	if cfg.SSEHeartbeatSeconds != 30 {
		t.Errorf("SSEHeartbeatSeconds default = %d, want %d", cfg.SSEHeartbeatSeconds, 30)
	}
	if cfg.SSEMaxDurationSeconds != 300 {
		t.Errorf("SSEMaxDurationSeconds default = %d, want %d", cfg.SSEMaxDurationSeconds, 300)
	}
	if cfg.SSEMaxConcurrentStreams != 10 {
		t.Errorf("SSEMaxConcurrentStreams default = %d, want %d", cfg.SSEMaxConcurrentStreams, 10)
	}
	if cfg.EmbeddingDimensions != 3072 {
		t.Errorf("EmbeddingDimensions default = %d, want %d", cfg.EmbeddingDimensions, 3072)
	}
	if cfg.GetAIEmbeddingMaxConcurrency() != DefaultAIEmbeddingMaxConcurrency {
		t.Errorf("AIEmbeddingMaxConcurrency default = %d, want %d", cfg.GetAIEmbeddingMaxConcurrency(), DefaultAIEmbeddingMaxConcurrency)
	}
	if cfg.GetAIEmbeddingMaxBatchItems() != DefaultAIEmbeddingMaxBatchItems {
		t.Errorf("AIEmbeddingMaxBatchItems default = %d, want %d", cfg.GetAIEmbeddingMaxBatchItems(), DefaultAIEmbeddingMaxBatchItems)
	}
	budget := AIVerifierAssessmentBudgetFor(&cfg)
	if budget.MaxInputTokens != DefaultAIVerifierMaxInputTokens ||
		budget.MaxOutputTokens != DefaultAIVerifierMaxOutputTokens ||
		budget.MaxCandidateContextTokens != DefaultAIVerifierMaxCandidateContextTokens ||
		budget.Tokenizer != DefaultAIVerifierTokenizer {
		t.Fatalf("default assessor budget = %#v", budget)
	}
	if cfg.GetAppTimezone() != "Local" {
		t.Errorf("AppTimezone default = %q, want Local", cfg.GetAppTimezone())
	}

	// Test other defaults
	if cfg.RedisDB != 0 {
		t.Errorf("RedisDB default = %d, want %d", cfg.RedisDB, 0)
	}
	if cfg.ControlHTTPAddr != ":8090" {
		t.Errorf("ControlHTTPAddr default = %q, want %q", cfg.ControlHTTPAddr, ":8090")
	}
	if cfg.GetLogLevel() != observability.LevelTrace {
		t.Errorf("LogLevel default = %v, want TRACE", cfg.GetLogLevel())
	}
}

func TestLoadValidatesSharedLogLevel(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	t.Setenv("LOG_LEVEL", "fatal")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}
	if cfg.GetLogLevel() != observability.LevelFatal {
		t.Fatalf("LogLevel = %v, want FATAL", cfg.GetLogLevel())
	}
	t.Setenv("LOG_LEVEL", "invalid")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "parse log level") {
		t.Fatalf("invalid LOG_LEVEL error = %v", err)
	}
}

func TestLoadRejectsRemovedMCPTransportsAndAcceptsSDKNoop(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	t.Setenv("MCP_TRANSPORT", "sdk")
	if _, err := Load(); err != nil {
		t.Fatalf("Load() with sdk MCP compatibility value: %v", err)
	}
	t.Setenv("MCP_TRANSPORT", "legacy")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "only supported MCP transport") {
		t.Fatalf("Load() legacy error = %v, want removed transport guidance", err)
	}
	t.Setenv("MCP_TRANSPORT", "unsupported")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "MCP_TRANSPORT") {
		t.Fatalf("Load() error = %v, want MCP_TRANSPORT validation", err)
	}
}

func TestLoadIgnoresRetiredWorkerEnvironment(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	t.Setenv("EMBEDDING_WORKER_COUNT", "not-a-number")
	t.Setenv("EMBEDDING_BATCH_SIZE", "not-a-number")
	t.Setenv("EMBEDDING_JOB_POLL_SECONDS", "not-a-number")
	t.Setenv("MEMORY_PLACEMENT_WORKER_COUNT", "not-a-number")
	t.Setenv("MEMORY_PLACEMENT_POLL_SECONDS", "not-a-number")

	if _, err := Load(); err != nil {
		t.Fatalf("Load() rejected retired worker settings: %v", err)
	}
}

func TestLoadAllowsPostgresOnlyConfig(t *testing.T) {
	clearEnv()
	os.Setenv("POSTGRES_DSN", "postgres://user:pass@localhost/db?sslmode=disable")
	os.Setenv("CONTROL_PORTAL_TOKEN", "control-secret")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error with Postgres-only config: %v", err)
	}
	if cfg.PostgresDSN == "" {
		t.Fatal("PostgresDSN was not loaded")
	}
}

func TestLoadIgnoresRetiredDatabaseAndWorkerEnvironment(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	os.Setenv("NEO4J_URI", "bolt://neo4j:7687")
	os.Setenv("EMBEDDING_JOB_MAX_ATTEMPTS", "not-a-number")
	os.Setenv("PROMOTE_TX_TIMEOUT_SECONDS", "not-a-number")

	if _, err := Load(); err != nil {
		t.Fatalf("Load() rejected retired environment: %v", err)
	}
}

func TestLoadTelemetryConfig(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	os.Setenv("TELEMETRY_ENABLED", "true")
	os.Setenv("TELEMETRY_PROMETHEUS_URL", "http://prometheus:9090")
	os.Setenv("TELEMETRY_PROMETHEUS_JOB", " dense-mem-custom ")
	// Removed read settings from a previous deployment cannot affect the scrape listener.
	t.Setenv("TELEMETRY_QUERY_TIMEOUT_SECONDS", "invalid")
	os.Setenv("TELEMETRY_SCRAPE_TOKEN", "scrape-secret")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}

	if !cfg.GetTelemetryEnabled() {
		t.Fatal("GetTelemetryEnabled() = false, want true")
	}
	if got := cfg.GetTelemetryScrapeToken(); got != "scrape-secret" {
		t.Errorf("GetTelemetryScrapeToken() = %q", got)
	}
}

func TestLoadTelemetryConfigRequiresScrapeToken(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	os.Setenv("TELEMETRY_ENABLED", "true")

	_, err := Load()
	if err == nil {
		t.Fatal("Load() expected error for missing telemetry scrape token, got nil")
	}
	validationErr, ok := err.(*ValidationError)
	if !ok {
		t.Fatalf("expected *ValidationError, got %T", err)
	}
	if validationErr.Field != "TELEMETRY_SCRAPE_TOKEN" {
		t.Errorf("ValidationError.Field = %q, want TELEMETRY_SCRAPE_TOKEN", validationErr.Field)
	}
}

func TestLoadValidation_MissingPostgresDSN(t *testing.T) {
	clearEnv()

	_, err := Load()
	if err == nil {
		t.Fatal("Load() expected error for missing POSTGRES_DSN, got nil")
	}

	validationErr, ok := err.(*ValidationError)
	if !ok {
		t.Fatalf("expected *ValidationError, got %T", err)
	}
	if validationErr.Field != "POSTGRES_DSN" {
		t.Errorf("ValidationError.Field = %q, want %q", validationErr.Field, "POSTGRES_DSN")
	}
}

func TestLoadWithPostgresDSNUsesOperatorResolvedDSN(t *testing.T) {
	clearEnv()
	t.Cleanup(clearEnv)
	t.Setenv("POSTGRES_DSN", "invalid-direct-secret")
	t.Setenv("POSTGRES_DSN_FILE", filepath.Join(t.TempDir(), "missing-secret"))

	const resolvedDSN = "postgres://operator:resolved@localhost:5432/dense_mem?sslmode=disable"
	cfg, err := LoadWithPostgresDSN(resolvedDSN)
	if err != nil {
		t.Fatalf("LoadWithPostgresDSN returned error: %v", err)
	}
	if cfg.PostgresDSN != resolvedDSN {
		t.Fatalf("PostgresDSN = %q, want resolved operator DSN", cfg.PostgresDSN)
	}
}

func TestLoadPostgresDSNFile(t *testing.T) {
	const uri = "postgresql://user:p%40ss%20word%2F%3F@localhost/db?sslmode=disable"
	const keyword = "host=localhost user=user password=' significant secret ' dbname=db sslmode=disable "
	for _, test := range []struct {
		name     string
		raw      string
		want     string
		password string
	}{
		{"single line", uri, uri, "p@ss word/?"},
		{"LF", uri + "\n", uri, "p@ss word/?"},
		{"CRLF", uri + "\r\n", uri, "p@ss word/?"},
		{"keyword spaces", keyword, keyword, " significant secret "},
	} {
		t.Run(test.name, func(t *testing.T) {
			clearEnv()
			t.Cleanup(clearEnv)
			dir := t.TempDir()
			t.Setenv("PGPASSFILE", filepath.Join(dir, "unused-passfile"))
			t.Setenv("PGSERVICEFILE", filepath.Join(dir, "unused-servicefile"))
			t.Setenv("PGSERVICE", "")
			path := filepath.Join(dir, "dsn")
			require.NoError(t, os.WriteFile(path, []byte(test.raw), 0400))
			t.Setenv("POSTGRES_DSN_FILE", path)
			cfg, err := Load()
			require.NoError(t, err)
			require.Equal(t, test.want, cfg.PostgresDSN)
			parsed, err := pgconn.ParseConfig(cfg.PostgresDSN)
			require.NoError(t, err)
			require.Equal(t, test.password, parsed.Password)
			secrets, err := cfg.OperationalSecrets()
			require.NoError(t, err)
			require.Contains(t, secrets, test.want)
			require.Contains(t, secrets, test.password)
			protected := observability.NewCredentialProtector(secrets...).Snapshot(test.password, 8192)
			require.Equal(t, observability.CredentialProtectionAvailable, protected.UnavailableReason)
			require.NotContains(t, protected.Value, test.password)
			if test.want == uri {
				protected = observability.NewCredentialProtector(secrets...).Snapshot(test.want, 8192)
				require.Equal(t, observability.CredentialProtectionAvailable, protected.UnavailableReason)
				require.NotContains(t, protected.Value, "p%40ss%20word%2F%3F")
			}
		})
	}
}

func TestLoadPostgresDSNFileRejectsAuthoritativeInput(t *testing.T) {
	for _, test := range []struct {
		name      string
		raw       string
		missing   bool
		directory bool
	}{
		{name: "missing", missing: true},
		{name: "unreadable directory", directory: true},
		{name: "empty"},
		{name: "blank", raw: " \t\r\n"},
		{name: "invalid", raw: "postgres://user:private%zz@localhost/db"},
		{name: "invalid keyword", raw: "password='private"},
		{name: "NUL", raw: "host=localhost password=private\x00"},
		{name: "embedded LF", raw: "host=localhost\npassword=private"},
		{name: "embedded CR", raw: "host=localhost\rpassword=private"},
		{name: "extra newline", raw: "host=localhost\n\n"},
		{name: "lone CR", raw: "host=localhost\r"},
		{name: "oversized", raw: "host=localhost password=private " + strings.Repeat(" ", observability.MaxCredentialSecretBytes)},
		{name: "one byte oversized", raw: "host=localhost password=private" + strings.Repeat(" ", observability.MaxCredentialSecretBytes+1-len("host=localhost password=private"))},
		{name: "one byte oversized LF", raw: "host=localhost password=private" + strings.Repeat(" ", observability.MaxCredentialSecretBytes+1-len("host=localhost password=private")) + "\n"},
		{name: "one byte oversized CRLF", raw: "host=localhost password=private" + strings.Repeat(" ", observability.MaxCredentialSecretBytes+1-len("host=localhost password=private")) + "\r\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			clearEnv()
			t.Cleanup(clearEnv)
			dir := t.TempDir()
			t.Setenv("PGPASSFILE", filepath.Join(dir, "unused-passfile"))
			t.Setenv("PGSERVICEFILE", filepath.Join(dir, "unused-servicefile"))
			t.Setenv("PGSERVICE", "")
			path := filepath.Join(dir, "private-path")
			if test.directory {
				path = dir
			} else if !test.missing {
				require.NoError(t, os.WriteFile(path, []byte(test.raw), 0600))
			}
			t.Setenv("POSTGRES_DSN_FILE", path)
			t.Setenv("POSTGRES_HOST", "localhost")
			t.Setenv("POSTGRES_USER", "component-user")
			t.Setenv("POSTGRES_PASSWORD", "component-password")
			t.Setenv("POSTGRES_DB", "component-db")
			cfg, err := Load()
			var validation *ValidationError
			require.ErrorAs(t, err, &validation)
			require.Equal(t, "POSTGRES_DSN_FILE", validation.Field)
			if strings.Contains(test.name, "oversized") {
				require.Contains(t, validation.Message, "connection string exceeds")
			}
			require.Empty(t, cfg.PostgresDSN)
			require.NotContains(t, err.Error(), path)
			require.NotContains(t, err.Error(), "private")
		})
	}
}

func TestLoadPostgresDSNFileRawCeiling(t *testing.T) {
	for _, terminator := range []string{"", "\n", "\r\n"} {
		t.Run(terminator, func(t *testing.T) {
			clearEnv()
			t.Cleanup(clearEnv)
			dir := t.TempDir()
			t.Setenv("PGPASSFILE", filepath.Join(dir, "unused-passfile"))
			t.Setenv("PGSERVICEFILE", filepath.Join(dir, "unused-servicefile"))
			t.Setenv("PGSERVICE", "")
			const prefix = "host=localhost password=synthetic sslmode=disable"
			dsn := prefix + strings.Repeat(" ", observability.MaxCredentialSecretBytes-len(prefix))
			path := filepath.Join(dir, "dsn")
			require.NoError(t, os.WriteFile(path, []byte(dsn+terminator), 0600))
			t.Setenv("POSTGRES_DSN_FILE", path)
			cfg, err := Load()
			require.NoError(t, err)
			require.Equal(t, dsn, cfg.PostgresDSN)
			secrets, err := cfg.OperationalSecrets()
			require.NoError(t, err)
			require.Contains(t, secrets, dsn)
			require.Contains(t, secrets, "synthetic")
			protector := observability.NewCredentialProtector(secrets...)
			ordinary := protector.Snapshot("ordinary diagnostic", 8192)
			require.Equal(t, observability.CredentialProtectionAvailable, ordinary.UnavailableReason)
			require.Equal(t, "ordinary diagnostic", ordinary.Value)
			protected := protector.Snapshot("synthetic", 8192)
			require.Equal(t, observability.CredentialProtectionAvailable, protected.UnavailableReason)
			require.Equal(t, observability.CredentialProtectionRedacted, protected.Value)
		})
	}
}

func TestLoadPostgresDSNFileConflict(t *testing.T) {
	clearEnv()
	t.Cleanup(clearEnv)
	t.Setenv("POSTGRES_DSN", "postgres://user:private@localhost/db")
	t.Setenv("POSTGRES_DSN_FILE", filepath.Join(t.TempDir(), "missing-private"))
	_, err := Load()
	var validation *ValidationError
	require.ErrorAs(t, err, &validation)
	require.Equal(t, "POSTGRES_DSN_FILE", validation.Field)
	require.Equal(t, "cannot be combined with POSTGRES_DSN", validation.Message)
	require.NotContains(t, err.Error(), "private")
}

func TestLoadPostgresDSNFileSymlink(t *testing.T) {
	clearEnv()
	t.Cleanup(clearEnv)
	dir := t.TempDir()
	t.Setenv("PGPASSFILE", filepath.Join(dir, "unused-passfile"))
	t.Setenv("PGSERVICEFILE", filepath.Join(dir, "unused-servicefile"))
	t.Setenv("PGSERVICE", "")
	const dsn = "postgres://user:synthetic@localhost/db?sslmode=disable"
	target := filepath.Join(dir, "mounted-secret")
	require.NoError(t, os.WriteFile(target, []byte(dsn), 0400))
	link := filepath.Join(dir, "dsn")
	require.NoError(t, os.Symlink(target, link))
	t.Setenv("POSTGRES_DSN_FILE", link)
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, dsn, cfg.PostgresDSN)
}

func TestLoadPostgresDSNFilePermissionDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses file read permissions")
	}
	clearEnv()
	t.Cleanup(clearEnv)
	path := filepath.Join(t.TempDir(), "private-path")
	require.NoError(t, os.WriteFile(path, []byte("host=localhost password=private"), 0000))
	t.Setenv("POSTGRES_DSN_FILE", path)
	_, err := Load()
	var validation *ValidationError
	require.ErrorAs(t, err, &validation)
	require.Equal(t, "POSTGRES_DSN_FILE", validation.Field)
	require.Equal(t, "connection file is unavailable", validation.Message)
	require.NotContains(t, err.Error(), "private")
}

func TestLoadBuildsEscapedPostgresDSNFromComponents(t *testing.T) {
	clearEnv()
	t.Cleanup(clearEnv)
	os.Setenv("POSTGRES_HOST", "2001:db8::10")
	os.Setenv("POSTGRES_PORT", "5432")
	os.Setenv("POSTGRES_USER", "user:name")
	os.Setenv("POSTGRES_PASSWORD", "p@ss word/?")
	os.Setenv("POSTGRES_DB", "dense mem")
	os.Setenv("POSTGRES_SSLMODE", "disable")
	os.Setenv("CONTROL_PORTAL_TOKEN", "control-secret")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}
	want := "postgres://user%3Aname:p%40ss%20word%2F%3F@[2001:db8::10]:5432/dense%20mem?sslmode=disable"
	if cfg.PostgresDSN != want {
		t.Fatalf("PostgresDSN = %q, want %q", cfg.PostgresDSN, want)
	}
}

func TestLoadValidation_InvalidInteger(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	os.Setenv("RATE_LIMIT_PER_MINUTE", "not-a-number")

	_, err := Load()
	if err == nil {
		t.Fatal("Load() expected error for invalid integer, got nil")
	}

	validationErr, ok := err.(*ValidationError)
	if !ok {
		t.Fatalf("expected *ValidationError, got %T", err)
	}
	if validationErr.Field != "RATE_LIMIT_PER_MINUTE" {
		t.Errorf("ValidationError.Field = %q, want %q", validationErr.Field, "RATE_LIMIT_PER_MINUTE")
	}
}

func TestLoadValidation_ZeroOrNegativeInteger(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	os.Setenv("RATE_LIMIT_PER_MINUTE", "0")

	_, err := Load()
	if err == nil {
		t.Fatal("Load() expected error for zero value, got nil")
	}

	validationErr, ok := err.(*ValidationError)
	if !ok {
		t.Fatalf("expected *ValidationError, got %T", err)
	}
	if validationErr.Field != "RATE_LIMIT_PER_MINUTE" {
		t.Errorf("ValidationError.Field = %q, want %q", validationErr.Field, "RATE_LIMIT_PER_MINUTE")
	}
}

func TestLoadValidation_NegativeInteger(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	os.Setenv("RATE_LIMIT_PER_MINUTE", "-5")

	_, err := Load()
	if err == nil {
		t.Fatal("Load() expected error for negative value, got nil")
	}

	validationErr, ok := err.(*ValidationError)
	if !ok {
		t.Fatalf("expected *ValidationError, got %T", err)
	}
	if validationErr.Field != "RATE_LIMIT_PER_MINUTE" {
		t.Errorf("ValidationError.Field = %q, want %q", validationErr.Field, "RATE_LIMIT_PER_MINUTE")
	}
}

func TestLoadOverrides(t *testing.T) {
	clearEnv()
	setRequiredEnv()

	// Override all values
	os.Setenv("REDIS_PASSWORD", "redispass")
	os.Setenv("REDIS_DB", "5")
	os.Setenv("HTTP_MAX_BODY_BYTES", "2097152")
	os.Setenv("AUTH_VERIFY_MAX_CONCURRENCY", "12")
	os.Setenv("RATE_LIMIT_PER_MINUTE", "200")
	os.Setenv("SSE_HEARTBEAT_SECONDS", "60")
	os.Setenv("SSE_MAX_DURATION_SECONDS", "600")
	os.Setenv("SSE_MAX_CONCURRENT_STREAMS", "20")
	os.Setenv("CONTROL_HTTP_ADDR", "localhost:9091")
	os.Setenv("CONTROL_PORTAL_TOKEN", "control-secret")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}

	if cfg.RedisPassword != "redispass" {
		t.Errorf("RedisPassword = %q, want %q", cfg.RedisPassword, "redispass")
	}

	// Integer overrides
	if cfg.RedisDB != 5 {
		t.Errorf("RedisDB = %d, want %d", cfg.RedisDB, 5)
	}
	if cfg.HTTPMaxBodyBytes != 2097152 {
		t.Errorf("HTTPMaxBodyBytes = %d, want %d", cfg.HTTPMaxBodyBytes, 2097152)
	}
	if cfg.AuthVerifyMaxConcurrency != 12 {
		t.Errorf("AuthVerifyMaxConcurrency = %d, want %d", cfg.AuthVerifyMaxConcurrency, 12)
	}
	if cfg.RateLimitPerMinute != 200 {
		t.Errorf("RateLimitPerMinute = %d, want %d", cfg.RateLimitPerMinute, 200)
	}
	if cfg.SSEHeartbeatSeconds != 60 {
		t.Errorf("SSEHeartbeatSeconds = %d, want %d", cfg.SSEHeartbeatSeconds, 60)
	}
	if cfg.SSEMaxDurationSeconds != 600 {
		t.Errorf("SSEMaxDurationSeconds = %d, want %d", cfg.SSEMaxDurationSeconds, 600)
	}
	if cfg.SSEMaxConcurrentStreams != 20 {
		t.Errorf("SSEMaxConcurrentStreams = %d, want %d", cfg.SSEMaxConcurrentStreams, 20)
	}
	if cfg.ControlHTTPAddr != "localhost:9091" {
		t.Errorf("ControlHTTPAddr = %q, want %q", cfg.ControlHTTPAddr, "localhost:9091")
	}
	if cfg.ControlPortalToken != "control-secret" {
		t.Errorf("ControlPortalToken = %q, want control-secret", cfg.ControlPortalToken)
	}
}

func TestConfigProviderInterface(t *testing.T) {
	clearEnv()
	setRequiredEnv()

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}

	// Verify Config implements ConfigProvider
	var provider ConfigProvider = &cfg

	// Test all getter methods
	_ = provider.GetPostgresDSN()
	_ = provider.GetRedisAddr()
	_ = provider.GetRedisPassword()
	_ = provider.GetRedisDB()
	_ = provider.GetHTTPMaxBodyBytes()
	_ = provider.GetRateLimitPerMinute()
	_ = provider.GetSSEHeartbeatSeconds()
	_ = provider.GetSSEMaxDurationSeconds()
	_ = provider.GetEmbeddingDimensions()
	_ = provider.GetAIAPIURL()
	_ = provider.GetAIAPIKey()
	_ = provider.GetAIEmbeddingModel()
	_ = provider.GetAIEmbeddingDimensions()
	_ = provider.GetAIEmbeddingTimeoutSeconds()
	_ = provider.IsEmbeddingConfigured()
	_ = provider.GetAIVerifierAPIURL()
	_ = provider.GetAIVerifierAPIKey()
	_ = provider.GetAIVerifierModel()
	_ = provider.GetAIVerifierTimeoutSeconds()
	_ = provider.GetAIVerifierMaxConcurrency()
	_ = provider.GetControlHTTPAddr()
	_ = provider.GetControlPortalToken()
}

func TestConfigGetterFallbacksAndParsers(t *testing.T) {
	cfg := &Config{
		HTTPMaxBodyBytes:         2048,
		AIAPIURL:                 "https://shared.example/v1",
		AIAPIKey:                 "shared-key",
		AIVerifierModel:          "verifier-model",
		AIVerifierTimeoutSeconds: 0,
	}

	if got := cfg.GetHTTPMaxBodyBytes(); got != 2048 {
		t.Fatalf("GetHTTPMaxBodyBytes() = %d, want 2048", got)
	}
	if got := cfg.GetAIVerifierTimeoutSeconds(); got != 60 {
		t.Fatalf("GetAIVerifierTimeoutSeconds() fallback = %d, want 60", got)
	}

	clearEnv()
	if got, err := inputs(nil).parseBoolOrDefault("FEATURE_FLAG", true); err != nil || !got {
		t.Fatalf("parseBoolOrDefault default = %v, %v; want true, nil", got, err)
	}
	t.Setenv("FEATURE_FLAG", "false")
	if got, err := inputs(nil).parseBoolOrDefault("FEATURE_FLAG", true); err != nil || got {
		t.Fatalf("parseBoolOrDefault false = %v, %v; want false, nil", got, err)
	}
	t.Setenv("FEATURE_FLAG", "not-bool")
	if _, err := inputs(nil).parseBoolOrDefault("FEATURE_FLAG", true); err == nil {
		t.Fatal("parseBoolOrDefault invalid value: want error")
	}
}

func TestValidationError_Error(t *testing.T) {
	err := &ValidationError{
		Field:   "TEST_FIELD",
		Message: "test message",
	}

	expected := "config validation error for TEST_FIELD: test message"
	if err.Error() != expected {
		t.Errorf("ValidationError.Error() = %q, want %q", err.Error(), expected)
	}
}

func TestLoad_WithoutRedis_Succeeds(t *testing.T) {
	clearEnv()
	os.Setenv("POSTGRES_DSN", "postgres://user:pass@localhost/db?sslmode=disable")
	os.Setenv("CONTROL_PORTAL_TOKEN", "control-secret")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}
	if cfg.RedisAddr != "" {
		t.Errorf("RedisAddr = %q, want %q", cfg.RedisAddr, "")
	}
}

func TestLoad_WithRedis_Succeeds(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	os.Setenv("REDIS_ADDR", "localhost:6379")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}
	if cfg.RedisAddr != "localhost:6379" {
		t.Errorf("RedisAddr = %q, want %q", cfg.RedisAddr, "localhost:6379")
	}
}

func TestLoad_EmbeddingConfig_AllOrNothing(t *testing.T) {
	clearEnv()
	os.Setenv("POSTGRES_DSN", "postgres://user:pass@localhost/db?sslmode=disable")
	os.Setenv("CONTROL_PORTAL_TOKEN", "control-secret")
	os.Setenv("AI_API_URL", "https://example.com/v1")
	// Missing AI_API_KEY intentionally
	os.Setenv("AI_API_EMBEDDING_MODEL", "text-embedding-3-small")
	os.Setenv("AI_API_EMBEDDING_DIMENSIONS", "1536")

	_, err := Load()
	if err == nil {
		t.Fatal("Load() expected error for partial embedding config, got nil")
	}

	validationErr, ok := err.(*ValidationError)
	if !ok {
		t.Fatalf("expected *ValidationError, got %T", err)
	}
	if validationErr.Field != "AI_API_KEY" {
		t.Errorf("ValidationError.Field = %q, want %q", validationErr.Field, "AI_API_KEY")
	}
}

func TestLoad_EmbeddingConfig_Complete(t *testing.T) {
	clearEnv()
	os.Setenv("POSTGRES_DSN", "postgres://user:pass@localhost/db?sslmode=disable")
	os.Setenv("CONTROL_PORTAL_TOKEN", "control-secret")
	setRequiredEmbeddingEnv()

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}
	if !cfg.IsEmbeddingConfigured() {
		t.Error("IsEmbeddingConfigured() = false, want true")
	}
	if cfg.GetAIEmbeddingDimensions() != 1536 {
		t.Errorf("GetAIEmbeddingDimensions() = %d, want %d", cfg.GetAIEmbeddingDimensions(), 1536)
	}
	if cfg.GetEmbeddingDimensions() != 1536 {
		t.Errorf("GetEmbeddingDimensions() = %d, want %d", cfg.GetEmbeddingDimensions(), 1536)
	}
	if cfg.GetAIEmbeddingTimeoutSeconds() != 30 {
		t.Errorf("GetAIEmbeddingTimeoutSeconds() = %d, want %d", cfg.GetAIEmbeddingTimeoutSeconds(), 30)
	}
}

func TestLoadEmbeddingDimensions_DefaultsToAIEmbeddingDimensions(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	os.Setenv("AI_API_URL", "https://example.com/v1")
	os.Setenv("AI_API_KEY", "sk-test")
	os.Setenv("AI_API_EMBEDDING_MODEL", "text-embedding-nomic-embed-text-v2-moe")
	os.Setenv("AI_API_EMBEDDING_DIMENSIONS", "1024")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}
	if got := cfg.GetEmbeddingDimensions(); got != 1024 {
		t.Errorf("GetEmbeddingDimensions() = %d, want 1024", got)
	}
}

func TestLoadVerifierConfig_DefaultsToSharedAIConfig(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	setRequiredEmbeddingEnv()
	setRequiredModelEnv()

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}

	if got := cfg.GetAIVerifierAPIURL(); got != "https://example.com/v1" {
		t.Errorf("GetAIVerifierAPIURL() = %q, want %q", got, "https://example.com/v1")
	}
	if got := cfg.GetAIVerifierAPIKey(); got != "sk-test" {
		t.Errorf("GetAIVerifierAPIKey() = %q, want %q", got, "sk-test")
	}
	if got := cfg.GetAIVerifierTimeoutSeconds(); got != 60 {
		t.Errorf("GetAIVerifierTimeoutSeconds() = %d, want %d", got, 60)
	}
}

func TestLoadVerifierConfig_SeparateEndpoint(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	setRequiredEmbeddingEnv()
	os.Setenv("AI_VERIFIER_API_URL", "https://verifier.example.com/v1")
	os.Setenv("AI_VERIFIER_API_KEY", "verifier-key")
	os.Setenv("AI_VERIFIER_MODEL", "local-verifier")
	os.Setenv("AI_VERIFIER_TIMEOUT_SECONDS", "45")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}

	if got := cfg.GetAIAPIURL(); got != "https://example.com/v1" {
		t.Errorf("GetAIAPIURL() = %q, want %q", got, "https://example.com/v1")
	}
	if got := cfg.GetAIVerifierAPIURL(); got != "https://verifier.example.com/v1" {
		t.Errorf("GetAIVerifierAPIURL() = %q, want %q", got, "https://verifier.example.com/v1")
	}
	if got := cfg.GetAIVerifierAPIKey(); got != "verifier-key" {
		t.Errorf("GetAIVerifierAPIKey() = %q, want %q", got, "verifier-key")
	}
	if got := cfg.GetAIVerifierModel(); got != "local-verifier" {
		t.Errorf("GetAIVerifierModel() = %q, want %q", got, "local-verifier")
	}
	if cfg.GetAIVerifierDisableTemperature() {
		t.Error("GetAIVerifierDisableTemperature() = true, want false")
	}
	if got := cfg.GetAIVerifierTimeoutSeconds(); got != 45 {
		t.Errorf("GetAIVerifierTimeoutSeconds() = %d, want %d", got, 45)
	}
}

func TestLoadVerifierConfig_DisableTemperature(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	setRequiredEmbeddingEnv()
	setRequiredModelEnv()
	os.Setenv("AI_VERIFIER_DISABLE_TEMPERATURE", "true")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}

	if !cfg.GetAIVerifierDisableTemperature() {
		t.Fatal("GetAIVerifierDisableTemperature() = false, want true")
	}
	if !AIVerifierTemperatureDisabled(&cfg) {
		t.Fatal("AIVerifierTemperatureDisabled() = false, want true")
	}
}

func TestLoadVerifierConfig_SeparateURLRequiresSeparateKey(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	setRequiredEmbeddingEnv()
	os.Setenv("AI_VERIFIER_API_URL", "https://verifier.example.com/v1")

	_, err := Load()
	if err == nil {
		t.Fatal("Load() expected error for verifier URL without verifier key, got nil")
	}

	validationErr, ok := err.(*ValidationError)
	if !ok {
		t.Fatalf("expected *ValidationError, got %T", err)
	}
	if validationErr.Field != "AI_VERIFIER_API_KEY" {
		t.Errorf("ValidationError.Field = %q, want %q", validationErr.Field, "AI_VERIFIER_API_KEY")
	}
}

func TestValidateServerStartup_RequiresEmbeddingConfig(t *testing.T) {
	clearEnv()
	setRequiredEnv()

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}

	err = cfg.ValidateServerStartup()
	if err == nil {
		t.Fatal("ValidateServerStartup() expected error for missing embedding config, got nil")
	}

	validationErr, ok := err.(*ValidationError)
	if !ok {
		t.Fatalf("expected *ValidationError, got %T", err)
	}
	if validationErr.Field != "AI_API_URL" {
		t.Errorf("ValidationError.Field = %q, want %q", validationErr.Field, "AI_API_URL")
	}
}

func TestValidateServerStartup_SucceedsWithEmbeddingConfig(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	setRequiredEmbeddingEnv()
	setRequiredModelEnv()

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}

	if err := cfg.ValidateServerStartup(); err != nil {
		t.Fatalf("ValidateServerStartup() returned unexpected error: %v", err)
	}
}

func TestValidateServerStartupRejectsAssessorBudgetWithoutRepairRoom(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	setRequiredEmbeddingEnv()
	setRequiredModelEnv()
	t.Setenv("AI_VERIFIER_MAX_INPUT_TOKENS", "50000")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}
	err = cfg.ValidateServerStartup()
	validationErr, ok := err.(*ValidationError)
	if !ok || validationErr.Field != "AI_VERIFIER_MAX_OUTPUT_TOKENS" {
		t.Fatalf("ValidateServerStartup() error = %v, want assessor output budget validation error", err)
	}
}

func TestPromptCacheStartupMinimum(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	setRequiredEmbeddingEnv()
	setRequiredModelEnv()
	cfg, err := Load()
	require.NoError(t, err)
	cfg.AIVerifierAPIURL = "https://api.openai.com/v1"
	cfg.AIRememberModel = "gpt-5.6"
	require.NoError(t, cfg.ValidateServerStartup())
	low, high := 1, cfg.AIVerifierMaxInputTokens
	for low < high {
		mid := (low + high) / 2
		cfg.AIVerifierMaxInputTokens = mid
		if cfg.ValidateServerStartup() != nil {
			low = mid + 1
		} else {
			high = mid
		}
	}
	cfg.AIVerifierMaxInputTokens = low
	require.NoError(t, cfg.ValidateServerStartup())
	cfg.AIVerifierMaxInputTokens--
	require.Error(t, cfg.ValidateServerStartup())
	cfg.AIVerifierAPIURL = "https://gateway.invalid/v1"
	require.NoError(t, cfg.ValidateServerStartup())
}

func TestValidateServerStartupReportsInputBudgetWhenFramingCannotFit(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	setRequiredEmbeddingEnv()
	setRequiredModelEnv()
	t.Setenv("AI_VERIFIER_MAX_INPUT_TOKENS", "100")
	t.Setenv("AI_VERIFIER_MAX_CANDIDATE_CONTEXT_TOKENS", "100")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}
	err = cfg.ValidateServerStartup()
	validationErr, ok := err.(*ValidationError)
	if !ok || validationErr.Field != "AI_VERIFIER_MAX_INPUT_TOKENS" {
		t.Fatalf("ValidateServerStartup() error = %v, want assessor input budget validation error", err)
	}
}

func TestValidateServerStartup_RequiresVerifierModel(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	setRequiredEmbeddingEnv()

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}
	if err := cfg.ValidateServerStartup(); err == nil {
		t.Fatal("ValidateServerStartup() expected missing verifier model error, got nil")
	} else if validationErr, ok := err.(*ValidationError); !ok || validationErr.Field != "AI_VERIFIER_MODEL" {
		t.Fatalf("ValidateServerStartup() error = %v, want AI_VERIFIER_MODEL validation error", err)
	}

	os.Setenv("AI_VERIFIER_MODEL", "verifier-model")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() with verifier model returned unexpected error: %v", err)
	}
	if err := cfg.ValidateServerStartup(); err != nil {
		t.Fatalf("ValidateServerStartup() with verifier model returned unexpected error: %v", err)
	}
}

// TestLoadKnowledgeConfigDefaults verifies that all knowledge-pipeline knobs
// have their expected default values when no environment variables are set (AC-X3).
func TestLoadKnowledgeConfigDefaults(t *testing.T) {
	clearEnv()
	setRequiredEnv()

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}

	if got := cfg.GetAIVerifierModel(); got != "" {
		t.Errorf("GetAIVerifierModel() = %q, want empty", got)
	}
	if cfg.GetAIVerifierDisableTemperature() {
		t.Error("GetAIVerifierDisableTemperature() = true, want false")
	}
	if got := cfg.GetAIVerifierMaxConcurrency(); got != 5 {
		t.Errorf("GetAIVerifierMaxConcurrency() = %d, want %d", got, 5)
	}
}

func TestLoadControlPortalValidation(t *testing.T) {
	t.Run("server startup requires token", func(t *testing.T) {
		clearEnv()
		setRequiredEnv()
		setRequiredEmbeddingEnv()
		setRequiredModelEnv()
		os.Unsetenv("CONTROL_PORTAL_TOKEN")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() returned unexpected error: %v", err)
		}

		err = cfg.ValidateServerStartup()
		if err == nil {
			t.Fatal("ValidateServerStartup() expected error for missing control token, got nil")
		}
		validationErr, ok := err.(*ValidationError)
		if !ok {
			t.Fatalf("expected *ValidationError, got %T", err)
		}
		if validationErr.Field != "CONTROL_PORTAL_TOKEN" {
			t.Errorf("ValidationError.Field = %q, want CONTROL_PORTAL_TOKEN", validationErr.Field)
		}
	})

	t.Run("allows explicit network bind", func(t *testing.T) {
		clearEnv()
		setRequiredEnv()
		os.Setenv("CONTROL_HTTP_ADDR", "0.0.0.0:8090")

		cfg, err := Load()
		if err != nil {
			t.Fatalf("Load() returned unexpected error: %v", err)
		}
		if cfg.ControlHTTPAddr != "0.0.0.0:8090" {
			t.Errorf("ControlHTTPAddr = %q, want 0.0.0.0:8090", cfg.ControlHTTPAddr)
		}
	})
}

func TestAppTimezoneUsesDefaultAndConfiguredValue(t *testing.T) {
	var defaults Config
	if got := defaults.GetAppTimezone(); got != "Local" {
		t.Fatalf("GetAppTimezone default=%q", got)
	}
	configured := Config{AppTimezone: "UTC"}
	if got := configured.GetAppTimezone(); got != "UTC" {
		t.Fatalf("GetAppTimezone configured=%q", got)
	}
}

func TestLoadEmbeddingOmitDimensions(t *testing.T) {
	for _, value := range []string{"", "false", "true", "invalid", strings.Repeat("x", 1024)} {
		t.Run(value, func(t *testing.T) {
			clearEnv()
			t.Cleanup(clearEnv)
			setRequiredEnv()
			setRequiredEmbeddingEnv()
			setRequiredModelEnv()
			t.Setenv("AI_API_EMBEDDING_OMIT_DIMENSIONS", value)
			cfg, err := Load()
			if value != "" && value != "false" && value != "true" {
				validation, ok := err.(*ValidationError)
				if !ok || validation.Field != "AI_API_EMBEDDING_OMIT_DIMENSIONS" || validation.Message != "must be a boolean" {
					t.Fatalf("expected bounded boolean validation error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := AIEmbeddingOmitDimensions(&cfg); got != (value == "true") {
				t.Fatalf("omit dimensions = %v", got)
			}
			if cfg.AIEmbeddingDimensions != 1536 || cfg.EmbeddingDimensions != 1536 {
				t.Fatal("wire option changed configured dimensions")
			}
		})
	}
}

func TestLoadEmbeddingOmissionStillRequiresDimensions(t *testing.T) {
	clearEnv()
	t.Cleanup(clearEnv)
	setRequiredEnv()
	setRequiredEmbeddingEnv()
	setRequiredModelEnv()
	t.Setenv("AI_API_EMBEDDING_OMIT_DIMENSIONS", "true")
	t.Setenv("AI_API_EMBEDDING_DIMENSIONS", "")
	_, err := Load()
	validation, ok := err.(*ValidationError)
	if !ok || validation.Field != "AI_API_EMBEDDING_DIMENSIONS" {
		t.Fatalf("expected required dimensions error, got %v", err)
	}
}

type legacyEmbeddingConfig struct{ ConfigProvider }

func TestEmbeddingOmissionDefaultsForLegacyConfigProvider(t *testing.T) {
	cfg := &Config{AIEmbeddingOmitDimensions: true}
	if AIEmbeddingOmitDimensions(legacyEmbeddingConfig{cfg}) || AIEmbeddingOmitDimensions(nil) {
		t.Fatal("legacy and absent config providers must preserve explicit dimensions")
	}
}

func TestRecallHopConfiguration(t *testing.T) {
	clearEnv()
	setRequiredEnv()
	t.Setenv("RECALL_EXPANSION_ENABLED", "false")
	for _, retired := range []string{"", "true", "false", "not-a-boolean"} {
		t.Setenv("RECALL_MULTI_HOP_ENABLED", retired)
		cfg, err := Load()
		if err != nil || cfg.RecallEvaluationHopExpected != nil || cfg.RecallExpansionEnabled {
			t.Fatal("retired environment input must not configure ordinary Recall", err)
		}
	}
}
