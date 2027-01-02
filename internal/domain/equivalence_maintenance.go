package domain

import "time"

const (
	AppConfigEquivalenceMaintenanceEnabled         = "EQUIVALENCE_MAINTENANCE_ENABLED"
	AppConfigEquivalenceMaintenanceCadenceHours    = "EQUIVALENCE_MAINTENANCE_CADENCE_HOURS"
	AppConfigEquivalenceMaintenanceStartTime       = "EQUIVALENCE_MAINTENANCE_START_TIME_LOCAL"
	AppConfigEquivalenceMaintenanceModel           = "EQUIVALENCE_MAINTENANCE_MODEL"
	AppConfigEquivalenceMaintenanceConcurrency     = "EQUIVALENCE_MAINTENANCE_MAX_CONCURRENCY"
	AppConfigEquivalenceMaintenanceTeamConcurrency = "EQUIVALENCE_MAINTENANCE_TEAM_MAX_CONCURRENCY"
	AppConfigEquivalenceMaintenanceTeamOverrides   = "EQUIVALENCE_MAINTENANCE_TEAM_OVERRIDES_JSON"
	AppConfigEquivalenceMaintenanceContextWindow   = "EQUIVALENCE_MAINTENANCE_CONTEXT_WINDOW_TOKENS"
	AppConfigEquivalenceMaintenanceInputTokens     = "EQUIVALENCE_MAINTENANCE_INPUT_TOKENS"
	AppConfigEquivalenceMaintenanceOutputTokens    = "EQUIVALENCE_MAINTENANCE_OUTPUT_TOKENS"
)

const DefaultEquivalenceTeamConcurrency = 1

type EquivalenceTeamConcurrencyOverride struct {
	TeamID         string `json:"team_id"`
	MaxConcurrency int    `json:"max_concurrency"`
}

type EquivalenceMaintenanceConfig struct {
	Enabled                  bool                                 `json:"enabled"`
	CadenceHours             int                                  `json:"cadence_hours"`
	StartTimeLocal           string                               `json:"start_time_local"`
	Timezone                 string                               `json:"timezone"`
	Model                    string                               `json:"model"`
	MaxConcurrency           int                                  `json:"max_concurrency"`
	TeamMaxConcurrency       int                                  `json:"team_max_concurrency"`
	TeamConcurrencyOverrides []EquivalenceTeamConcurrencyOverride `json:"team_concurrency_overrides"`
	ContextWindowTokens      int64                                `json:"context_window_tokens"`
	SettingsVersion          string                               `json:"settings_version"`
}

func (c EquivalenceMaintenanceConfig) TeamConcurrency(teamID string) int {
	limit := c.TeamMaxConcurrency
	if limit == 0 {
		limit = DefaultEquivalenceTeamConcurrency
	}
	for _, override := range c.TeamConcurrencyOverrides {
		if override.TeamID == teamID {
			limit = override.MaxConcurrency
			break
		}
	}
	return min(limit, c.MaxConcurrency)
}

type EquivalenceMaintenanceConfigItem struct {
	Key            string    `json:"key"`
	Value          string    `json:"value"`
	EffectiveValue string    `json:"effective_value"`
	UpdatedAt      time.Time `json:"updated_at"`
}

type EquivalenceMaintenanceSettings struct {
	UpdateTime string                             `json:"update_time"`
	Items      []EquivalenceMaintenanceConfigItem `json:"items"`
	Effective  EquivalenceMaintenanceConfig       `json:"effective"`
}

type EquivalenceMaintenanceCommand struct {
	OperationKey string `json:"operation_key"`
	Action       string `json:"action"`
	MaxBatches   int    `json:"max_batches"`
	RetryRunID   string `json:"retry_run_id,omitempty"`
}
