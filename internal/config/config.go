package config

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
)

const (
	DefaultHTTPPort                            = "8080"
	DefaultHTTPAddr                            = ":" + DefaultHTTPPort
	DefaultPostgresMigrationTimeoutSeconds     = 0
	MaxPostgresMigrationTimeoutSeconds         = 86400
	DefaultPostgresSlowQueryThresholdMS        = 200
	DefaultAIEmbeddingMaxConcurrency           = 8
	DefaultAIEmbeddingMaxBatchItems            = domain.MaxEmbeddingBatchDocuments
	DefaultAIVerifierMaxConcurrency            = 5
	DefaultAIVerifierMaxInputTokens            = 200000
	DefaultAIVerifierMaxOutputTokens           = 65536
	DefaultAIVerifierMaxCandidateContextTokens = 50000
	DefaultAIVerifierTokenizer                 = "o200k_base"
	DefaultMemoryAutoWriteConfidenceThreshold  = 0.7
)

var obsoleteAssessorEnvVars = []string{
	"AI_VERIFIER_MAX_INPUT_BYTES",
	"AI_VERIFIER_MAX_OUTPUT_BYTES",
	"AI_VERIFIER_MAX_CANDIDATE_CONTEXT_BYTES",
}

// ConfigProvider is the companion interface for Config.
// Consumers and tests depend on this abstraction rather than the concrete struct.
type ConfigProvider interface {
	GetPostgresDSN() string
	GetRedisAddr() string
	GetRedisPassword() string
	GetRedisDB() int
	GetHTTPMaxBodyBytes() int
	GetRateLimitPerMinute() int
	GetSSEHeartbeatSeconds() int
	GetSSEMaxDurationSeconds() int
	GetEmbeddingDimensions() int
	GetAIAPIURL() string
	GetAIAPIKey() string
	GetAIEmbeddingModel() string
	GetAIEmbeddingDimensions() int
	GetAIEmbeddingTimeoutSeconds() int
	IsEmbeddingConfigured() bool
	// Knowledge-pipeline knobs (AC-X3)
	GetAIVerifierAPIURL() string
	GetAIVerifierAPIKey() string
	GetAIVerifierModel() string
	GetAIVerifierTimeoutSeconds() int
	GetAIVerifierMaxConcurrency() int
	GetControlHTTPAddr() string
	GetControlPortalToken() string
}

type aiVerifierTemperatureConfig interface {
	GetAIVerifierDisableTemperature() bool
}

type aiEmbeddingConcurrencyConfig interface {
	GetAIEmbeddingMaxConcurrency() int
}

type aiEmbeddingOmitDimensionsConfig interface {
	GetAIEmbeddingOmitDimensions() bool
}

// AIEmbeddingOmitDimensions preserves explicit dimensions for older config providers.
func AIEmbeddingOmitDimensions(cfg ConfigProvider) bool {
	omitConfig, ok := cfg.(aiEmbeddingOmitDimensionsConfig)
	return ok && omitConfig.GetAIEmbeddingOmitDimensions()
}

type aiEmbeddingBatchItemsConfig interface {
	GetAIEmbeddingMaxBatchItems() int
}

// AIVerifierTemperatureDisabled returns true when a config provider exposes
// the verifier temperature omission flag.
func AIVerifierTemperatureDisabled(cfg ConfigProvider) bool {
	if cfg == nil {
		return false
	}
	temperatureConfig, ok := cfg.(aiVerifierTemperatureConfig)
	return ok && temperatureConfig.GetAIVerifierDisableTemperature()
}

// AIEmbeddingMaxConcurrency returns the process-wide embedding request limit.
func AIEmbeddingMaxConcurrency(cfg ConfigProvider) int {
	if cfg == nil {
		return DefaultAIEmbeddingMaxConcurrency
	}
	concurrencyConfig, ok := cfg.(aiEmbeddingConcurrencyConfig)
	if !ok || concurrencyConfig.GetAIEmbeddingMaxConcurrency() <= 0 {
		return DefaultAIEmbeddingMaxConcurrency
	}
	return concurrencyConfig.GetAIEmbeddingMaxConcurrency()
}

func AIEmbeddingMaxBatchItems(cfg ConfigProvider) int {
	if batchConfig, ok := cfg.(aiEmbeddingBatchItemsConfig); ok && batchConfig.GetAIEmbeddingMaxBatchItems() > 0 {
		return batchConfig.GetAIEmbeddingMaxBatchItems()
	}
	return DefaultAIEmbeddingMaxBatchItems
}

// AIVerifierMaxConcurrency returns the process-wide verifier request limit.
func AIVerifierMaxConcurrency(cfg ConfigProvider) int {
	if cfg == nil || cfg.GetAIVerifierMaxConcurrency() <= 0 {
		return DefaultAIVerifierMaxConcurrency
	}
	return cfg.GetAIVerifierMaxConcurrency()
}

// Config holds all configuration for the application.
type Config struct {
	Sources                         *SourceReport `json:"-"`
	UserPortalBasePath              string
	Decision                        DecisionProviderConfig
	SessionIngestEnabled            bool
	RecallExpansionEnabled          bool
	RecallEvaluationBindingSHA256   string                           `json:"-"` // Validated private evaluation profile hash.
	RecallEvaluationRerankScope     rerankwire.CallScope             `json:"-"` // Empty outside an attested rerank evaluation.
	RecallEvaluationHopExpected     *bool                            `json:"-"` // Immutable protected-run expectation; never enables Recall.
	RecallEvaluationProfile         recallcontract.EvaluationProfile `json:"-"`
	RecallDisableQueryEmbedding     bool
	DangerouslySkipAISecurityCheck  bool
	PostgresDSN                     string `json:"-"`
	PostgresMaxOpenConns            int
	PostgresAdvisoryLockConcurrency int
	PostgresMaxIdleConns            int
	PostgresConnMaxLifetimeSeconds  int
	PostgresMigrationTimeoutSeconds int
	PostgresSlowQueryThresholdMS    int
	LogLevel                        slog.Level `json:"-"`
	RedisAddr                       string
	RedisPassword                   string `json:"-"`
	RedisDB                         int
	RedisTLSEnabled                 bool
	DistributedCoordinationRequired bool
	HTTPMaxBodyBytes                int
	AuthVerifyMaxConcurrency        int
	RateLimitPerMinute              int
	SSEHeartbeatSeconds             int
	SSEMaxDurationSeconds           int
	SSEMaxConcurrentStreams         int
	EmbeddingDimensions             int
	AIAPIURL                        string
	AIAPIKey                        string `json:"-"`
	AIEmbeddingModel                string
	AIEmbeddingDimensions           int
	AIEmbeddingOmitDimensions       bool
	AIEmbeddingTimeoutSeconds       int
	AIEmbeddingMaxConcurrency       int
	AIEmbeddingMaxBatchItems        int
	// Knowledge-pipeline knobs (AC-X3)
	AIVerifierAPIURL      string
	AIVerifierAPIKey      string            `json:"-"`
	AIVerifierHeadersFile string            `json:"-"`
	AIVerifierHeaders     map[string]string `json:"-"`
	AIVerifierModel       string
	AIRememberModel       string

	AIVerifierDisableTemperature          bool
	AIVerifierTimeoutSeconds              int
	AIVerifierMaxConcurrency              int
	AIVerifierMaxInputTokens              int
	AIVerifierMaxOutputTokens             int
	AIVerifierMaxCandidateContextTokens   int
	AIVerifierTokenizer                   string
	MemoryAutoWriteConfidenceThreshold    float64
	memoryAutoWriteConfidenceThresholdSet bool
	ControlHTTPAddr                       string
	ControlPortalToken                    string `json:"-"`
	TelemetryEnabled                      bool
	TelemetryPrometheusURL                string
	TelemetryPrometheusJob                string
	TelemetryQueryTimeoutSeconds          int
	TelemetryScrapeToken                  string `json:"-"`
	OTLPEnabled                           bool
	OTLPTraceEndpoint                     string
	OTLPMetricEndpoint                    string
	OTLPTraceHeadersFile                  string            `json:"-"`
	OTLPMetricHeadersFile                 string            `json:"-"`
	OTLPTraceHeaders                      map[string]string `json:"-"`
	OTLPMetricHeaders                     map[string]string `json:"-"`
	AuditExportEnabled                    bool
	DiagnosticBundleEnabled               bool
	AppTimezone                           string
}

// Ensure Config implements ConfigProvider
var _ ConfigProvider = (*Config)(nil)

// Getters for ConfigProvider interface
func (c *Config) GetPostgresDSN() string                 { return c.PostgresDSN }
func (c *Config) GetPostgresMaxOpenConns() int           { return c.PostgresMaxOpenConns }
func (c *Config) GetPostgresMaxIdleConns() int           { return c.PostgresMaxIdleConns }
func (c *Config) GetPostgresConnMaxLifetimeSeconds() int { return c.PostgresConnMaxLifetimeSeconds }
func (c *Config) GetPostgresMigrationTimeoutSeconds() int {
	return c.PostgresMigrationTimeoutSeconds
}
func (c *Config) GetPostgresSlowQueryThresholdMS() int {
	if c.PostgresSlowQueryThresholdMS <= 0 {
		return DefaultPostgresSlowQueryThresholdMS
	}
	return c.PostgresSlowQueryThresholdMS
}
func (c *Config) GetLogLevel() slog.Level  { return c.LogLevel }
func (c *Config) GetRedisAddr() string     { return c.RedisAddr }
func (c *Config) GetRedisPassword() string { return c.RedisPassword }
func (c *Config) GetRedisDB() int          { return c.RedisDB }
func (c *Config) GetRedisTLSEnabled() bool { return c.RedisTLSEnabled }
func (c *Config) GetDistributedCoordinationRequired() bool {
	return c.DistributedCoordinationRequired
}
func (c Config) GetHTTPMaxBodyBytes() int            { return c.HTTPMaxBodyBytes }
func (c *Config) GetRateLimitPerMinute() int         { return c.RateLimitPerMinute }
func (c *Config) GetSSEHeartbeatSeconds() int        { return c.SSEHeartbeatSeconds }
func (c *Config) GetSSEMaxDurationSeconds() int      { return c.SSEMaxDurationSeconds }
func (c *Config) GetEmbeddingDimensions() int        { return c.EmbeddingDimensions }
func (c *Config) GetAIAPIURL() string                { return c.AIAPIURL }
func (c *Config) GetAIAPIKey() string                { return c.AIAPIKey }
func (c *Config) GetAIEmbeddingModel() string        { return c.AIEmbeddingModel }
func (c *Config) GetAIEmbeddingOmitDimensions() bool { return c.AIEmbeddingOmitDimensions }
func (c *Config) GetAIEmbeddingDimensions() int      { return c.AIEmbeddingDimensions }
func (c *Config) GetAIEmbeddingTimeoutSeconds() int  { return c.AIEmbeddingTimeoutSeconds }
func (c *Config) GetAIEmbeddingMaxConcurrency() int {
	if c.AIEmbeddingMaxConcurrency <= 0 {
		return DefaultAIEmbeddingMaxConcurrency
	}
	return c.AIEmbeddingMaxConcurrency
}
func (c *Config) GetAIEmbeddingMaxBatchItems() int {
	if c.AIEmbeddingMaxBatchItems <= 0 {
		return DefaultAIEmbeddingMaxBatchItems
	}
	return c.AIEmbeddingMaxBatchItems
}
func (c *Config) IsEmbeddingConfigured() bool {
	return c.AIAPIURL != "" && c.AIAPIKey != "" && c.AIEmbeddingModel != "" && c.AIEmbeddingDimensions > 0
}

// Knowledge-pipeline getters (AC-X3)
func (c *Config) GetAIVerifierAPIURL() string {
	if c.AIVerifierAPIURL != "" {
		return c.AIVerifierAPIURL
	}
	return c.AIAPIURL
}
func (c *Config) GetAIVerifierAPIKey() string {
	if c.AIVerifierAPIKey != "" {
		return c.AIVerifierAPIKey
	}
	return c.AIAPIKey
}
func (c *Config) GetAIVerifierModel() string { return c.AIVerifierModel }
func (c *Config) GetAIRememberModel() string {
	return effectiveAISessionModel(c.AIRememberModel, c.AIVerifierModel)
}

func effectiveAISessionModel(override, fallback string) string {
	if override = strings.TrimSpace(override); override != "" {
		return override
	}
	return strings.TrimSpace(fallback)
}
func (c *Config) GetAIVerifierDisableTemperature() bool {
	return c.AIVerifierDisableTemperature
}
func (c *Config) GetAIVerifierTimeoutSeconds() int {
	if c.AIVerifierTimeoutSeconds > 0 {
		return c.AIVerifierTimeoutSeconds
	}
	return 60
}
func (c *Config) GetAIVerifierMaxConcurrency() int  { return c.AIVerifierMaxConcurrency }
func (c *Config) GetControlHTTPAddr() string        { return c.ControlHTTPAddr }
func (c *Config) GetControlPortalToken() string     { return c.ControlPortalToken }
func (c *Config) GetTelemetryEnabled() bool         { return c.TelemetryEnabled }
func (c *Config) GetTelemetryPrometheusURL() string { return c.TelemetryPrometheusURL }
func (c *Config) GetTelemetryPrometheusJob() string { return c.TelemetryPrometheusJob }
func (c *Config) GetTelemetryQueryTimeoutSeconds() int {
	if c.TelemetryQueryTimeoutSeconds > 0 {
		return c.TelemetryQueryTimeoutSeconds
	}
	return 5
}
func (c *Config) GetTelemetryScrapeToken() string { return c.TelemetryScrapeToken }
func (c *Config) GetAppTimezone() string {
	if strings.TrimSpace(c.AppTimezone) == "" {
		return "Local"
	}
	return c.AppTimezone
}

// ValidationError represents a configuration validation failure.
type ValidationError struct {
	Line, Column int
	Field        string
	Message      string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("config validation error for %s: %s", e.Field, e.Message)
}

// ValidateServerStartup checks the config required to boot the main dense-mem
// server process. This is intentionally stricter than Load() so auxiliary
// binaries such as migrations can still reuse the shared loader.
func (c *Config) ValidateServerStartup() error {
	if err := validateUserPortalBasePath(c.UserPortalBasePath); err != nil {
		return err
	}
	required := []struct {
		field string
		value string
	}{
		{"AI_API_URL", c.AIAPIURL},
		{"AI_API_KEY", c.AIAPIKey},
		{"AI_API_EMBEDDING_MODEL", c.AIEmbeddingModel},
		{"AI_VERIFIER_MODEL", c.AIVerifierModel},
		{"CONTROL_PORTAL_TOKEN", c.ControlPortalToken},
	}
	for _, item := range required {
		if strings.TrimSpace(item.value) == "" {
			return &ValidationError{
				Field:   item.field,
				Message: "required for server startup",
			}
		}
	}
	if c.AIEmbeddingDimensions <= 0 {
		return &ValidationError{
			Field:   "AI_API_EMBEDDING_DIMENSIONS",
			Message: "required for server startup",
		}
	}
	if c.AIEmbeddingDimensions > domain.MaxEmbeddingDimensions {
		return &ValidationError{
			Field:   "AI_API_EMBEDDING_DIMENSIONS",
			Message: fmt.Sprintf("must be at most %d", domain.MaxEmbeddingDimensions),
		}
	}
	budget := AIVerifierAssessmentBudgetFor(c)
	if err := assessor.ValidateSemanticAssessmentLimits(assessor.SemanticAssessmentLimits{
		Tokenizer:                   budget.Tokenizer,
		ProviderModel:               c.GetAIRememberModel(),
		ProviderSchemaName:          assessor.SemanticAssessmentSchemaName,
		ProviderTemperatureDisabled: AIVerifierTemperatureDisabled(c),
		MaxInputTokens:              budget.MaxInputTokens,
		MaxOutputTokens:             budget.MaxOutputTokens,
		MaxCandidateContextTokens:   budget.MaxCandidateContextTokens,
	}); err != nil {
		field := "AI_VERIFIER_MAX_INPUT_TOKENS"
		var limitErr *assessor.SemanticAssessmentLimitValidationError
		if errors.As(err, &limitErr) && limitErr != nil {
			switch limitErr.Field {
			case "output_tokens":
				field = "AI_VERIFIER_MAX_OUTPUT_TOKENS"
			case "candidate_context_tokens":
				field = "AI_VERIFIER_MAX_CANDIDATE_CONTEXT_TOKENS"
			case "tokenizer":
				field = "AI_VERIFIER_TOKENIZER"
			}
		}
		return &ValidationError{Field: field, Message: err.Error()}
	}
	return nil
}

func (in inputs) valueOrDefault(key, defaultValue string) string {
	value := in.get(key)
	if value == "" {
		return defaultValue
	}
	return value
}

func (in inputs) parseIntOrDefault(key string, defaultValue int) (int, error) {
	value := in.get(key)
	if value == "" {
		return defaultValue, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return 0, &ValidationError{
			Field:   key,
			Message: "invalid integer value",
		}
	}
	return parsed, nil
}

func (in inputs) parseFloatOrDefault(key string, defaultValue float64) (float64, error) {
	value := in.get(key)
	if value == "" {
		return defaultValue, nil
	}
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, &ValidationError{
			Field:   key,
			Message: "invalid float value",
		}
	}
	return parsed, nil
}

func (in inputs) parseBoolOrDefault(key string, defaultValue bool) (bool, error) {
	value := in.get(key)
	if value == "" {
		return defaultValue, nil
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return false, &ValidationError{
			Field:   key,
			Message: "invalid boolean value",
		}
	}
	return parsed, nil
}

type intSpec struct {
	key          string
	defaultValue int
	apply        func(*Config, int)
}

func (in inputs) applyIntSpecs(cfg *Config, specs []intSpec) error {
	for _, spec := range specs {
		value, err := in.parseIntOrDefault(spec.key, spec.defaultValue)
		if err != nil {
			return err
		}
		spec.apply(cfg, value)
	}
	return nil
}

// Load resolves startup settings, giving explicitly selected YAML precedence over the environment.
// Returns a typed ValidationError for any validation failures.
func Load() (Config, error) {
	return loadWithPostgresDSN("")
}

// LoadWithPostgresDSN validates the normal startup configuration while
// using a PostgreSQL DSN already resolved by an operator entry point.
func LoadWithPostgresDSN(postgresDSN string) (Config, error) {
	return loadWithPostgresDSN(strings.TrimSpace(postgresDSN))
}

func (in inputs) load(postgresDSN string) (Config, error) {
	cfg := Config{}
	cfg.UserPortalBasePath = in.get("USER_PORTAL_BASE_PATH")
	if cfg.UserPortalBasePath == "/" {
		cfg.UserPortalBasePath = ""
	}
	if err := validateUserPortalBasePath(cfg.UserPortalBasePath); err != nil {
		return cfg, err
	}
	var err error
	if err := in.rejectObsoleteAssessorConfig(); err != nil {
		return cfg, err
	}
	cfg.LogLevel, err = observability.ParseLevel(in.get("LOG_LEVEL"))
	if err != nil {
		return cfg, &ValidationError{Field: "LOG_LEVEL", Message: "parse log level: use trace, debug, info, warn, error or fatal"}
	}

	// String fields with defaults
	cfg.PostgresDSN = postgresDSN
	if cfg.PostgresDSN == "" {
		cfg.PostgresDSN, err = in.loadPostgresDSN()
		if err != nil {
			return cfg, err
		}
	}
	if strings.TrimSpace(in.get("POSTGRES_READ_DSN")) != "" {
		return cfg, &ValidationError{
			Field:   "POSTGRES_READ_DSN",
			Message: "replica reads are not supported in this release",
		}
	}
	cfg.RedisAddr = in.get("REDIS_ADDR")
	cfg.RedisPassword = in.get("REDIS_PASSWORD")

	// Integer fields with defaults.
	if err := in.applyIntSpecs(&cfg, []intSpec{
		{"REDIS_DB", 0, func(c *Config, value int) { c.RedisDB = value }},
		{"POSTGRES_MAX_OPEN_CONNS", 25, func(c *Config, value int) { c.PostgresMaxOpenConns = value }},
		{"POSTGRES_ADVISORY_LOCK_CONCURRENCY", 0, func(c *Config, value int) { c.PostgresAdvisoryLockConcurrency = value }},
		{"POSTGRES_MAX_IDLE_CONNS", 10, func(c *Config, value int) { c.PostgresMaxIdleConns = value }},
		{"POSTGRES_CONN_MAX_LIFETIME_SECONDS", 1800, func(c *Config, value int) { c.PostgresConnMaxLifetimeSeconds = value }},
		{"POSTGRES_MIGRATION_TIMEOUT_SECONDS", DefaultPostgresMigrationTimeoutSeconds, func(c *Config, value int) { c.PostgresMigrationTimeoutSeconds = value }},
		{"POSTGRES_SLOW_QUERY_THRESHOLD_MS", DefaultPostgresSlowQueryThresholdMS, func(c *Config, value int) { c.PostgresSlowQueryThresholdMS = value }},
		{"HTTP_MAX_BODY_BYTES", 1048576, func(c *Config, value int) { c.HTTPMaxBodyBytes = value }},
		{"AUTH_VERIFY_MAX_CONCURRENCY", 8, func(c *Config, value int) { c.AuthVerifyMaxConcurrency = value }},
		{"RATE_LIMIT_PER_MINUTE", 100, func(c *Config, value int) { c.RateLimitPerMinute = value }},
		{"SSE_HEARTBEAT_SECONDS", 30, func(c *Config, value int) { c.SSEHeartbeatSeconds = value }},
		{"SSE_MAX_DURATION_SECONDS", 300, func(c *Config, value int) { c.SSEMaxDurationSeconds = value }},
		{"SSE_MAX_CONCURRENT_STREAMS", 10, func(c *Config, value int) { c.SSEMaxConcurrentStreams = value }},
		{"AI_API_EMBEDDING_DIMENSIONS", 0, func(c *Config, value int) { c.AIEmbeddingDimensions = value }},
		{"AI_API_EMBEDDING_TIMEOUT_SECONDS", 30, func(c *Config, value int) { c.AIEmbeddingTimeoutSeconds = value }},
		{"AI_API_EMBEDDING_MAX_CONCURRENCY", DefaultAIEmbeddingMaxConcurrency, func(c *Config, value int) { c.AIEmbeddingMaxConcurrency = value }},
		{"AI_API_EMBEDDING_MAX_BATCH_ITEMS", DefaultAIEmbeddingMaxBatchItems, func(c *Config, value int) { c.AIEmbeddingMaxBatchItems = value }},
	}); err != nil {
		return cfg, err
	}
	cfg.AIEmbeddingOmitDimensions, err = in.parseBoolOrDefault("AI_API_EMBEDDING_OMIT_DIMENSIONS", false)
	if err != nil {
		return cfg, &ValidationError{Field: "AI_API_EMBEDDING_OMIT_DIMENSIONS", Message: "must be a boolean"}
	}
	cfg.RedisTLSEnabled, err = in.parseBoolOrDefault("REDIS_TLS_ENABLED", false)
	if err != nil {
		return cfg, err
	}
	cfg.DistributedCoordinationRequired, err = in.parseBoolOrDefault("DISTRIBUTED_COORDINATION_REQUIRED", false)
	if err != nil {
		return cfg, err
	}
	cfg.SessionIngestEnabled, err = in.parseBoolOrDefault("SESSION_INGEST_ENABLED", false)
	if err != nil {
		return cfg, err
	}
	cfg.RecallExpansionEnabled, err = in.parseBoolOrDefault("RECALL_EXPANSION_ENABLED", false)
	if err != nil {
		return cfg, err
	}
	cfg.RecallEvaluationProfile, cfg.RecallEvaluationHopExpected, err = loadEvaluationProfile(in.get("DENSE_MEM_EVAL_RECALL_RUN"), "/run/dense-mem-recall.json", cfg.RecallExpansionEnabled, &cfg.RecallEvaluationRerankScope)
	if err != nil {
		return cfg, &ValidationError{Field: "DENSE_MEM_EVAL_RECALL_RUN", Message: err.Error()}
	}
	cfg.RecallDisableQueryEmbedding, err = in.parseBoolOrDefault("RECALL_DISABLE_QUERY_EMBEDDING", false)
	if err != nil {
		return cfg, err
	}
	cfg.DangerouslySkipAISecurityCheck, err = in.parseBoolOrDefault("DANGEROUSLY_SKIP_AI_SECURITY_CHECK", false)
	if err != nil {
		return cfg, err
	}

	// AI embedding configuration
	cfg.AIAPIURL = in.get("AI_API_URL")
	cfg.AIAPIKey, err = in.loadCredentialFile("AI_API_KEY", in.get("AI_API_KEY"))
	if err != nil {
		return cfg, err
	}
	cfg.AIEmbeddingModel = in.get("AI_API_EMBEDDING_MODEL")

	if cfg.AIEmbeddingDimensions > 0 {
		cfg.EmbeddingDimensions = cfg.AIEmbeddingDimensions
	} else {
		cfg.EmbeddingDimensions = 3072
	}

	// Knowledge-pipeline knobs (AC-X3)
	verifierAPIURLSet := strings.TrimSpace(in.get("AI_VERIFIER_API_URL")) != ""
	cfg.AIVerifierAPIURL = in.get("AI_VERIFIER_API_URL")
	if cfg.AIVerifierAPIURL == "" {
		cfg.AIVerifierAPIURL = cfg.AIAPIURL
	}
	cfg.AIVerifierAPIKey, err = in.loadCredentialFile("AI_VERIFIER_API_KEY", in.get("AI_VERIFIER_API_KEY"))
	if err != nil {
		return cfg, err
	}
	verifierAPIKeySet := strings.TrimSpace(cfg.AIVerifierAPIKey) != ""
	if cfg.AIVerifierAPIKey == "" && !verifierAPIURLSet {
		cfg.AIVerifierAPIKey = cfg.AIAPIKey
	}
	if err := in.loadAIVerifierHeaders(&cfg, verifierAPIURLSet); err != nil {
		return cfg, err
	}
	cfg.AIVerifierModel = in.get("AI_VERIFIER_MODEL")
	cfg.AIRememberModel = in.get("AI_REMEMBER_MODEL")
	cfg.AIVerifierDisableTemperature, err = in.parseBoolOrDefault("AI_VERIFIER_DISABLE_TEMPERATURE", false)
	if err != nil {
		return cfg, err
	}

	if err := in.applyIntSpecs(&cfg, []intSpec{
		{"AI_VERIFIER_TIMEOUT_SECONDS", 60, func(c *Config, value int) { c.AIVerifierTimeoutSeconds = value }},
		{"AI_VERIFIER_MAX_CONCURRENCY", DefaultAIVerifierMaxConcurrency, func(c *Config, value int) { c.AIVerifierMaxConcurrency = value }},
		{"AI_VERIFIER_MAX_INPUT_TOKENS", DefaultAIVerifierMaxInputTokens, func(c *Config, value int) { c.AIVerifierMaxInputTokens = value }},
		{"AI_VERIFIER_MAX_OUTPUT_TOKENS", DefaultAIVerifierMaxOutputTokens, func(c *Config, value int) { c.AIVerifierMaxOutputTokens = value }},
		{"AI_VERIFIER_MAX_CANDIDATE_CONTEXT_TOKENS", DefaultAIVerifierMaxCandidateContextTokens, func(c *Config, value int) { c.AIVerifierMaxCandidateContextTokens = value }},
	}); err != nil {
		return cfg, err
	}
	cfg.AIVerifierTokenizer = strings.TrimSpace(in.valueOrDefault("AI_VERIFIER_TOKENIZER", DefaultAIVerifierTokenizer))
	budgetExpected := cfg.RecallEvaluationHopExpected
	if cfg.RecallEvaluationRerankScope.JobID != "" {
		cfg.RecallEvaluationBindingSHA256 = os.Getenv("DENSE_MEM_EVAL_BINDING_SHA256")
		budgetExpected = new(true)
	}
	if err := checkHopEvaluationVerifierBudget(budgetExpected, cfg.AIVerifierMaxInputTokens, cfg.AIVerifierMaxOutputTokens, cfg.AIVerifierTokenizer); err != nil {
		return cfg, &ValidationError{Field: "DENSE_MEM_EVAL_RECALL_RUN", Message: err.Error()}
	}

	cfg.Decision, err = in.loadDecisionProviderConfig()
	if err != nil {
		return cfg, err
	}

	if cfg.RecallEvaluationRerankScope.JobID != "" {
		if err := verifyRerankProvider(cfg.Decision, cfg.AIAPIKey, cfg.GetAIVerifierAPIKey()); err != nil {
			return cfg, &ValidationError{Field: "DENSE_MEM_EVAL_RECALL_RUN", Message: err.Error()}
		}
	}

	cfg.MemoryAutoWriteConfidenceThreshold, err = in.parseFloatOrDefault("MEMORY_AUTO_WRITE_CONFIDENCE_THRESHOLD", DefaultMemoryAutoWriteConfidenceThreshold)
	if err != nil {
		return cfg, err
	}
	cfg.memoryAutoWriteConfidenceThresholdSet = true
	cfg.AppTimezone = in.valueOrDefault("APP_TIMEZONE", "Local")
	cfg.ControlHTTPAddr = in.valueOrDefault("CONTROL_HTTP_ADDR", ":8090")
	cfg.ControlPortalToken = in.get("CONTROL_PORTAL_TOKEN")
	if transport := strings.ToLower(strings.TrimSpace(in.get("MCP_TRANSPORT"))); transport != "" && transport != "sdk" {
		return cfg, &ValidationError{Field: "MCP_TRANSPORT", Message: "must be unset or sdk; the official SDK is the only supported MCP transport"}
	}
	cfg.TelemetryEnabled, err = in.parseBoolOrDefault("TELEMETRY_ENABLED", false)
	if err != nil {
		return cfg, err
	}
	cfg.TelemetryPrometheusURL = in.get("TELEMETRY_PROMETHEUS_URL")
	cfg.TelemetryPrometheusJob = strings.TrimSpace(in.get("TELEMETRY_PROMETHEUS_JOB"))
	if err := in.applyIntSpecs(&cfg, []intSpec{
		{"TELEMETRY_QUERY_TIMEOUT_SECONDS", 5, func(c *Config, value int) { c.TelemetryQueryTimeoutSeconds = value }},
	}); err != nil {
		return cfg, err
	}
	cfg.TelemetryScrapeToken = in.get("TELEMETRY_SCRAPE_TOKEN")
	if err := in.loadExports(&cfg); err != nil {
		return cfg, err
	}
	// Validation
	if cfg.PostgresDSN == "" {
		return cfg, &ValidationError{
			Field:   "POSTGRES_DSN",
			Message: "required field is empty",
		}
	}

	if cfg.TelemetryEnabled && strings.TrimSpace(cfg.TelemetryScrapeToken) == "" {
		return cfg, &ValidationError{
			Field:   "TELEMETRY_SCRAPE_TOKEN",
			Message: "required when TELEMETRY_ENABLED=true",
		}
	}
	if cfg.DistributedCoordinationRequired && strings.TrimSpace(cfg.RedisAddr) == "" {
		return cfg, &ValidationError{
			Field:   "DISTRIBUTED_COORDINATION_REQUIRED",
			Message: "REDIS_ADDR is required when distributed coordination is required",
		}
	}

	// Validate numeric limits > 0
	numericFields := []struct {
		name  string
		value int
	}{
		{"POSTGRES_MAX_OPEN_CONNS", cfg.PostgresMaxOpenConns},
		{"POSTGRES_MAX_IDLE_CONNS", cfg.PostgresMaxIdleConns},
		{"POSTGRES_CONN_MAX_LIFETIME_SECONDS", cfg.PostgresConnMaxLifetimeSeconds},
		{"POSTGRES_SLOW_QUERY_THRESHOLD_MS", cfg.PostgresSlowQueryThresholdMS},
		{"HTTP_MAX_BODY_BYTES", cfg.HTTPMaxBodyBytes},
		{"AUTH_VERIFY_MAX_CONCURRENCY", cfg.AuthVerifyMaxConcurrency},
		{"RATE_LIMIT_PER_MINUTE", cfg.RateLimitPerMinute},
		{"SSE_HEARTBEAT_SECONDS", cfg.SSEHeartbeatSeconds},
		{"SSE_MAX_DURATION_SECONDS", cfg.SSEMaxDurationSeconds},
		{"SSE_MAX_CONCURRENT_STREAMS", cfg.SSEMaxConcurrentStreams},
		{"AI_API_EMBEDDING_TIMEOUT_SECONDS", cfg.AIEmbeddingTimeoutSeconds},
		{"AI_API_EMBEDDING_MAX_CONCURRENCY", cfg.AIEmbeddingMaxConcurrency},
		{"AI_API_EMBEDDING_MAX_BATCH_ITEMS", cfg.AIEmbeddingMaxBatchItems},
		{"AI_VERIFIER_TIMEOUT_SECONDS", cfg.AIVerifierTimeoutSeconds},
		{"AI_VERIFIER_MAX_CONCURRENCY", cfg.AIVerifierMaxConcurrency},
		{"AI_VERIFIER_MAX_INPUT_TOKENS", cfg.AIVerifierMaxInputTokens},
		{"AI_VERIFIER_MAX_OUTPUT_TOKENS", cfg.AIVerifierMaxOutputTokens},
		{"AI_VERIFIER_MAX_CANDIDATE_CONTEXT_TOKENS", cfg.AIVerifierMaxCandidateContextTokens},
		{"TELEMETRY_QUERY_TIMEOUT_SECONDS", cfg.TelemetryQueryTimeoutSeconds},
	}

	for _, field := range numericFields {
		if field.value <= 0 {
			return cfg, &ValidationError{
				Field:   field.name,
				Message: "must be greater than 0",
			}
		}
	}
	if cfg.PostgresAdvisoryLockConcurrency != 0 || in.get("POSTGRES_ADVISORY_LOCK_CONCURRENCY") != "" {
		if cfg.PostgresAdvisoryLockConcurrency < 1 || cfg.PostgresAdvisoryLockConcurrency >= cfg.PostgresMaxOpenConns {
			return cfg, &ValidationError{Field: "POSTGRES_ADVISORY_LOCK_CONCURRENCY", Message: "must be positive and leave at least one PostgreSQL query connection"}
		}
	}
	if cfg.AIEmbeddingMaxBatchItems > domain.MaxEmbeddingBatchDocuments {
		return cfg, &ValidationError{
			Field:   "AI_API_EMBEDDING_MAX_BATCH_ITEMS",
			Message: fmt.Sprintf("must be at most %d", domain.MaxEmbeddingBatchDocuments),
		}
	}
	if cfg.AIVerifierMaxCandidateContextTokens > cfg.AIVerifierMaxInputTokens {
		return cfg, &ValidationError{
			Field:   "AI_VERIFIER_MAX_CANDIDATE_CONTEXT_TOKENS",
			Message: "must be less than or equal to AI_VERIFIER_MAX_INPUT_TOKENS",
		}
	}

	if math.IsNaN(cfg.MemoryAutoWriteConfidenceThreshold) ||
		math.IsInf(cfg.MemoryAutoWriteConfidenceThreshold, 0) ||
		cfg.MemoryAutoWriteConfidenceThreshold < 0 ||
		cfg.MemoryAutoWriteConfidenceThreshold > 1 {
		return cfg, &ValidationError{
			Field:   "MEMORY_AUTO_WRITE_CONFIDENCE_THRESHOLD",
			Message: "must be between 0 and 1",
		}
	}
	if !supportedAIVerifierTokenizer(cfg.AIVerifierTokenizer) {
		return cfg, &ValidationError{
			Field:   "AI_VERIFIER_TOKENIZER",
			Message: "unsupported tokenizer",
		}
	}
	if _, err := time.LoadLocation(cfg.GetAppTimezone()); err != nil {
		return cfg, &ValidationError{
			Field:   "APP_TIMEZONE",
			Message: "invalid timezone",
		}
	}

	if cfg.PostgresMaxIdleConns > cfg.PostgresMaxOpenConns {
		return cfg, &ValidationError{
			Field:   "POSTGRES_MAX_IDLE_CONNS",
			Message: "must be less than or equal to POSTGRES_MAX_OPEN_CONNS",
		}
	}
	if cfg.PostgresMigrationTimeoutSeconds < 0 || cfg.PostgresMigrationTimeoutSeconds > MaxPostgresMigrationTimeoutSeconds {
		return cfg, &ValidationError{
			Field:   "POSTGRES_MIGRATION_TIMEOUT_SECONDS",
			Message: fmt.Sprintf("must be between 0 (no deadline) and %d", MaxPostgresMigrationTimeoutSeconds),
		}
	}
	if cfg.PostgresSlowQueryThresholdMS <= 0 {
		return cfg, &ValidationError{
			Field:   "POSTGRES_SLOW_QUERY_THRESHOLD_MS",
			Message: "must be positive",
		}
	}
	maxSlowQueryMS := int64(time.Duration(1<<63-1) / time.Millisecond)
	if int64(cfg.PostgresSlowQueryThresholdMS) > maxSlowQueryMS {
		return cfg, &ValidationError{
			Field:   "POSTGRES_SLOW_QUERY_THRESHOLD_MS",
			Message: fmt.Sprintf("must be less than or equal to %d", maxSlowQueryMS),
		}
	}

	if verifierAPIURLSet && !verifierAPIKeySet {
		return cfg, &ValidationError{
			Field:   "AI_VERIFIER_API_KEY",
			Message: "required when AI_VERIFIER_API_URL is set",
		}
	}
	if verifierAPIKeySet && strings.TrimSpace(cfg.AIVerifierAPIURL) == "" {
		return cfg, &ValidationError{
			Field:   "AI_VERIFIER_API_URL",
			Message: "required when AI_VERIFIER_API_KEY is set and AI_API_URL is empty",
		}
	}

	// AI embedding configuration validation: all-or-nothing
	// If any of URL, Key, Model, Dimensions is set, all must be set
	hasAIAPIURL := cfg.AIAPIURL != ""
	hasAIAPIKey := cfg.AIAPIKey != ""
	hasAIEmbeddingModel := cfg.AIEmbeddingModel != ""
	hasAIEmbeddingDimensions := cfg.AIEmbeddingDimensions > 0

	if hasAIAPIURL || hasAIAPIKey || hasAIEmbeddingModel || hasAIEmbeddingDimensions {
		if !hasAIAPIURL {
			return cfg, &ValidationError{
				Field:   "AI_API_URL",
				Message: "required for embedding configuration (all-or-nothing)",
			}
		}
		if !hasAIAPIKey {
			return cfg, &ValidationError{
				Field:   "AI_API_KEY",
				Message: "required for embedding configuration (all-or-nothing)",
			}
		}
		if !hasAIEmbeddingModel {
			return cfg, &ValidationError{
				Field:   "AI_API_EMBEDDING_MODEL",
				Message: "required for embedding configuration (all-or-nothing)",
			}
		}
		if !hasAIEmbeddingDimensions {
			return cfg, &ValidationError{
				Field:   "AI_API_EMBEDDING_DIMENSIONS",
				Message: "required for embedding configuration (all-or-nothing)",
			}
		}
		if cfg.AIEmbeddingDimensions > domain.MaxEmbeddingDimensions {
			return cfg, &ValidationError{
				Field:   "AI_API_EMBEDDING_DIMENSIONS",
				Message: fmt.Sprintf("must be at most %d", domain.MaxEmbeddingDimensions),
			}
		}
	}

	return cfg, nil
}

func (in inputs) loadPostgresDSN() (string, error) {
	dsn, path := in.get("POSTGRES_DSN"), in.get("POSTGRES_DSN_FILE")
	if dsn != "" && path != "" {
		return "", &ValidationError{Field: "POSTGRES_DSN_FILE", Message: "cannot be combined with POSTGRES_DSN"}
	}
	if path == "" {
		if dsn != "" {
			return dsn, nil
		}
		return in.buildPostgresDSNFromComponents()
	}
	f, err := os.Open(path)
	if err != nil {
		return "", &ValidationError{Field: "POSTGRES_DSN_FILE", Message: "connection file is unavailable"}
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, observability.MaxCredentialSecretBytes+3))
	if err != nil {
		return "", &ValidationError{Field: "POSTGRES_DSN_FILE", Message: "connection file could not be read"}
	}
	dsn = string(raw)
	if strings.HasSuffix(dsn, "\n") {
		dsn = strings.TrimSuffix(strings.TrimSuffix(dsn, "\n"), "\r")
	}
	if len(dsn) > observability.MaxCredentialSecretBytes {
		return "", &ValidationError{Field: "POSTGRES_DSN_FILE", Message: fmt.Sprintf("connection string exceeds %d bytes", observability.MaxCredentialSecretBytes)}
	}
	if strings.TrimSpace(dsn) == "" || strings.ContainsAny(dsn, "\x00\r\n") {
		return "", &ValidationError{Field: "POSTGRES_DSN_FILE", Message: "must contain one nonempty connection-string line"}
	}
	if _, err := pgconn.ParseConfig(dsn); err != nil {
		return "", &ValidationError{Field: "POSTGRES_DSN_FILE", Message: "invalid connection configuration"}
	}
	return dsn, nil
}

func (in inputs) buildPostgresDSNFromComponents() (string, error) {
	host := strings.TrimSpace(in.get("POSTGRES_HOST"))
	user := in.get("POSTGRES_USER")
	password := in.get("POSTGRES_PASSWORD")
	database := in.get("POSTGRES_DB")
	if host == "" && user == "" && password == "" && database == "" {
		return "", nil
	}
	missing := []struct {
		field string
		value string
	}{
		{"POSTGRES_HOST", host},
		{"POSTGRES_USER", user},
		{"POSTGRES_PASSWORD", password},
		{"POSTGRES_DB", database},
	}
	for _, item := range missing {
		if item.value == "" {
			return "", &ValidationError{Field: item.field, Message: "required when POSTGRES_DSN is not set"}
		}
	}
	port := strings.TrimSpace(in.get("POSTGRES_PORT"))
	if port == "" {
		port = "5432"
	}
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	dsnURL := &url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(user, password),
		Host:     net.JoinHostPort(host, port),
		Path:     "/" + strings.TrimPrefix(database, "/"),
		RawQuery: url.Values{"sslmode": []string{in.valueOrDefault("POSTGRES_SSLMODE", "disable")}}.Encode(),
	}
	return dsnURL.String(), nil
}

func (in inputs) rejectObsoleteAssessorConfig() *ValidationError {
	for _, raw := range os.Environ() {
		name, value, found := strings.Cut(raw, "=")
		if found && strings.HasPrefix(name, "AI_ASSESSOR_") && strings.TrimSpace(value) != "" {
			return &ValidationError{
				Field:   name,
				Message: "AI_ASSESSOR_* configuration is unsupported; use AI_VERIFIER_*",
			}
		}
	}
	for _, name := range obsoleteAssessorEnvVars {
		if strings.TrimSpace(in.get(name)) != "" {
			return &ValidationError{
				Field:   name,
				Message: "byte budgets are unsupported; use the corresponding AI_VERIFIER_*_TOKENS setting",
			}
		}
	}
	return nil
}

func supportedAIVerifierTokenizer(value string) bool {
	switch strings.TrimSpace(value) {
	case "o200k_base", "cl100k_base", "p50k_base", "p50k_edit", "r50k_base":
		return true
	default:
		return false
	}
}

func validateUserPortalBasePath(value string) error {
	if value == "" || value == "/" {
		return nil
	}
	invalid := func() error {
		return &ValidationError{Field: "USER_PORTAL_BASE_PATH", Message: "must be empty, /, or an absolute path of unreserved segments without a trailing slash, empty segment, or dot segment"}
	}
	if len(value) > 1024 || !strings.HasPrefix(value, "/") || strings.HasSuffix(value, "/") {
		return invalid()
	}
	for _, segment := range strings.Split(value[1:], "/") {
		if segment == "" || segment == "." || segment == ".." {
			return invalid()
		}
		for _, ch := range segment {
			if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || strings.ContainsRune("._~-", ch)) {
				return invalid()
			}
		}
	}
	return nil
}
