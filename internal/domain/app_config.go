package domain

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	AppConfigUpdateTimeKey = "update_time"

	AppConfigTimezone = "APP_TIMEZONE"

	AppConfigPublicBaseURL                 = "PUBLIC_BASE_URL"
	AppConfigSSOPublicBaseURL              = "SSO_PUBLIC_BASE_URL"
	AppConfigSCIMPublicBaseURL             = "SCIM_PUBLIC_BASE_URL"
	AppConfigControlPublicBaseURL          = "CONTROL_PUBLIC_BASE_URL"
	AppConfigSSOEntitlementCacheTTLSeconds = "SSO_ENTITLEMENT_CACHE_TTL_SECONDS"
	AppConfigSSOSessionTTLSeconds          = "SSO_SESSION_TTL_SECONDS"
	AppConfigSSOStateTTLSeconds            = "SSO_STATE_TTL_SECONDS"
	AppConfigSSOHTTPTimeoutSeconds         = "SSO_HTTP_TIMEOUT_SECONDS"
	AppConfigSSOCookieSecure               = "SSO_COOKIE_SECURE"
	AppConfigMCPPublicBaseURL              = "MCP_PUBLIC_BASE_URL"

	AppConfigAuditLogRetentionDays      = "AUDIT_LOG_RETENTION_DAYS"
	DefaultAuditLogRetentionDays        = 30
	AppConfigOperationLogRetentionDays  = "OPERATION_LOG_RETENTION_DAYS"
	AppConfigOperationLogMaxMiB         = "OPERATION_LOG_MAX_MIB"
	DefaultOperationLogRetentionDays    = 30
	DefaultOperationLogMaxMiB           = 1024
	MinOperationLogMaxMiB               = 16
	MaxOperationLogMaxMiB               = 1048576
	AppConfigPrivateMemoryRetentionDays = "PRIVATE_MEMORY_RETENTION_DAYS"

	AppConfigPromptCacheEnabled    = "PROMPT_CACHE_ENABLED"
	AppConfigRecallMultiHopEnabled = "RECALL_MULTI_HOP_ENABLED"

	AppConfigRecallFeedbackEnabled       = "RECALL_FEEDBACK_ENABLED"
	AppConfigRecallFeedbackRetentionDays = "RECALL_FEEDBACK_RETENTION_DAYS"

	AppConfigTelemetryCostVerifierInputUSDPerMillionTokens  = "TELEMETRY_COST_VERIFIER_INPUT_USD_PER_MILLION_TOKENS"
	AppConfigTelemetryCostVerifierOutputUSDPerMillionTokens = "TELEMETRY_COST_VERIFIER_OUTPUT_USD_PER_MILLION_TOKENS"
	AppConfigTelemetryCostEmbeddingInputUSDPerMillionTokens = "TELEMETRY_COST_EMBEDDING_INPUT_USD_PER_MILLION_TOKENS"
	AppConfigTelemetryCostModelPricesJSON                   = "TELEMETRY_COST_MODEL_PRICES_JSON"
)

type AppConfigEntry struct {
	Key       string
	Value     string
	UpdatedAt time.Time
}

// GeneralConfigSettings is the editable runtime configuration shared across
// feature schedulers.
type GeneralConfigSettings struct {
	UpdateTime string               `json:"update_time"`
	Items      []GeneralConfigItem  `json:"items"`
	Effective  GeneralRuntimeConfig `json:"effective"`
}

// AppConfigItem is a non-secret control-panel setting and its effective value.
type AppConfigItem struct {
	Key            string    `json:"key"`
	Value          string    `json:"value"`
	EffectiveValue string    `json:"effective_value"`
	UpdatedAt      time.Time `json:"updated_at"`
}

type GeneralConfigItem = AppConfigItem

// GeneralRuntimeConfig is the effective shared runtime config.
type GeneralRuntimeConfig struct {
	Timezone string `json:"timezone"`
}

type SSOConfigItem struct {
	Key            string
	Value          string
	EffectiveValue string
	UpdatedAt      time.Time
}

type SSOConfigSettings struct {
	UpdateTime string
	Items      []SSOConfigItem
}

// OperationLogConfigSettings is the editable runtime configuration for
// database-backed application log retention.
type OperationLogConfigSettings struct {
	UpdateTime string                    `json:"update_time"`
	Items      []OperationLogConfigItem  `json:"items"`
	Effective  OperationLogRuntimeConfig `json:"effective"`
}

// OperationLogConfigItem is one control-panel editable operation log config entry.
type OperationLogConfigItem struct {
	Key            string    `json:"key"`
	Value          string    `json:"value"`
	EffectiveValue string    `json:"effective_value"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// OperationLogRuntimeConfig is the effective operation log runtime config.
type OperationLogRuntimeConfig struct {
	RetentionDays int `json:"retention_days"`
	MaxMiB        int `json:"max_mib"`
}

func (cfg OperationLogRuntimeConfig) MaxBytes() int64 {
	return int64(cfg.MaxMiB) << 20
}

func ParseOperationLogSetting(key, value string) (int, error) {
	minValue, maxValue := 1, 365
	if key == AppConfigOperationLogMaxMiB {
		minValue, maxValue = MinOperationLogMaxMiB, MaxOperationLogMaxMiB
	}
	number, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || number < minValue || number > maxValue {
		return 0, fmt.Errorf("%s must be between %d and %d", key, minValue, maxValue)
	}
	return number, nil
}

type PrivateMemoryConfigSettings struct {
	UpdateTime string                     `json:"update_time"`
	Items      []PrivateMemoryConfigItem  `json:"items"`
	Effective  PrivateMemoryRuntimeConfig `json:"effective"`
}

type PrivateMemoryConfigItem struct {
	Key            string    `json:"key"`
	Value          string    `json:"value"`
	EffectiveValue string    `json:"effective_value"`
	UpdatedAt      time.Time `json:"updated_at"`
}

type PrivateMemoryRuntimeConfig struct {
	RetentionDays int `json:"retention_days"`
}

// RecallConfigSettings is the private control panel's current, repairable snapshot.
// A missing or invalid stored value is presented as an empty string, never as raw data.
type PromptCacheSettings struct {
	UpdateTime          string          `json:"update_time"`
	Items               []AppConfigItem `json:"items"`
	Enabled             bool            `json:"enabled"`
	InvalidStoredValue  bool            `json:"invalid_stored_value"`
	DecisionSupported   bool            `json:"decision_supported"`
	GenerationSupported bool            `json:"generation_supported"`
}
type RecallConfigSettings struct {
	UpdateTime         string              `json:"update_time"`
	Items              []AppConfigItem     `json:"items"`
	Effective          RecallRuntimeConfig `json:"effective"`
	InvalidStoredValue bool                `json:"invalid_stored_value"`
}
type RecallRuntimeConfig struct {
	MultiHopEnabled bool `json:"multi_hop_enabled"`
}

// RecallFeedbackConfigSettings is the editable runtime configuration for
// host-LLM recall feedback telemetry.
type RecallFeedbackConfigSettings struct {
	UpdateTime string                      `json:"update_time"`
	Items      []RecallFeedbackConfigItem  `json:"items"`
	Effective  RecallFeedbackRuntimeConfig `json:"effective"`
}

// RecallFeedbackConfigItem is one control-panel editable recall feedback config entry.
type RecallFeedbackConfigItem struct {
	Key            string    `json:"key"`
	Value          string    `json:"value"`
	EffectiveValue string    `json:"effective_value"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// RecallFeedbackRuntimeConfig is the effective recall feedback runtime config.
type RecallFeedbackRuntimeConfig struct {
	Enabled       bool `json:"enabled"`
	RetentionDays int  `json:"retention_days"`
}

// TelemetryPricingConfigSettings contains editable token pricing used only for
// operational cost telemetry.
type TelemetryPricingConfigSettings struct {
	UpdateTime string                        `json:"update_time"`
	Items      []TelemetryPricingConfigItem  `json:"items"`
	Effective  TelemetryPricingRuntimeConfig `json:"effective"`
}

// TelemetryPricingConfigItem is one editable telemetry pricing entry.
type TelemetryPricingConfigItem struct {
	Key             string    `json:"key"`
	Value           string    `json:"value"`
	EffectiveValue  string    `json:"effective_value"`
	ValidationError string    `json:"validation_error,omitempty"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// TelemetryPricingRuntimeConfig is the effective pricing used to estimate
// provider operation cost. A nil value means that operation is unpriced.
type TelemetryPricingRuntimeConfig struct {
	VerifierInputUSDPerMillionTokens  *float64              `json:"verifier_input_usd_per_million_tokens"`
	VerifierOutputUSDPerMillionTokens *float64              `json:"verifier_output_usd_per_million_tokens"`
	EmbeddingInputUSDPerMillionTokens *float64              `json:"embedding_input_usd_per_million_tokens"`
	ModelPrices                       []TelemetryModelPrice `json:"model_prices"`
}

type TelemetryModelPrice struct {
	Component                 string   `json:"component"`
	Model                     string   `json:"model"`
	InputUSDPerMillionTokens  *float64 `json:"input_usd_per_million_tokens"`
	OutputUSDPerMillionTokens *float64 `json:"output_usd_per_million_tokens,omitempty"`
}

// AuditLogSettings never projects a corrupt value as an effective deadline.
type AuditLogSettings struct {
	UpdateTime         string          `json:"update_time"`
	Items              []AppConfigItem `json:"items"`
	InvalidStoredValue bool            `json:"invalid_stored_value"`
}

// AuditLogRetentionDays validates the canonical stored representation. Only
// absence means default. A present empty string must not authorize a purge.
func AuditLogRetentionDays(raw string) (int, bool) {
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 365 || strconv.Itoa(n) != raw {
		return 0, false
	}
	return n, true
}
