package settings

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
)

const DefaultEquivalenceCadenceHours = 12
const DefaultEquivalenceStartTime = "03:00"

func (s *AppConfigServiceImpl) GetEquivalenceMaintenanceSettings(ctx context.Context) (*domain.EquivalenceMaintenanceSettings, error) {
	cache, err := s.loadCache(ctx, true)
	if err != nil {
		return nil, err
	}
	if cache.refreshErr != nil {
		return nil, fmt.Errorf("verify current equivalence maintenance settings: %w", cache.refreshErr)
	}
	value, err := equivalenceMaintenanceSettingsFromEntries(cache.entries)
	return &value, err
}

func equivalenceMaintenanceSettingsFromEntries(entries map[string]domain.AppConfigEntry) (domain.EquivalenceMaintenanceSettings, error) {
	general, err := generalRuntimeConfigFromEntries(entries)
	if err != nil {
		return domain.EquivalenceMaintenanceSettings{}, err
	}
	return equivalenceMaintenanceConfigFromEntries(entries, general.Effective.Timezone)
}

func (s *AppConfigServiceImpl) EquivalenceMaintenanceRuntimeConfig(ctx context.Context) (domain.EquivalenceMaintenanceConfig, error) {
	settings, err := s.GetEquivalenceMaintenanceSettings(ctx)
	if err != nil {
		return domain.EquivalenceMaintenanceConfig{}, err
	}
	return settings.Effective, nil
}

func (s *AppConfigServiceImpl) UpdateEquivalenceMaintenanceSettings(ctx context.Context, values map[string]string, actorRole, clientIP, correlationID string) (*domain.EquivalenceMaintenanceSettings, error) {
	normalized, err := normalizeEquivalenceMaintenanceConfigValues(values)
	if err != nil {
		s.logConfigUpdate(ctx, configSectionUpdate{"equivalence_maintenance", values, actorRole, clientIP, correlationID}, nil, nil, err)
		return nil, err
	}
	updated, _, err := updateConfigSection(ctx, s,
		configSectionUpdate{"equivalence_maintenance", normalized, actorRole, clientIP, correlationID}, equivalenceMaintenanceSettingsFromEntries, equivalenceMaintenanceSettingsPayload)
	return updated, err
}

func editableEquivalenceMaintenanceConfigKeys() []string {
	return []string{domain.AppConfigEquivalenceMaintenanceEnabled, domain.AppConfigEquivalenceMaintenanceCadenceHours, domain.AppConfigEquivalenceMaintenanceStartTime, domain.AppConfigEquivalenceMaintenanceModel, domain.AppConfigEquivalenceMaintenanceConcurrency, domain.AppConfigEquivalenceMaintenanceTeamConcurrency, domain.AppConfigEquivalenceMaintenanceTeamOverrides, domain.AppConfigEquivalenceMaintenanceContextWindow}
}

func normalizeEquivalenceMaintenanceConfigValues(values map[string]string) (map[string]string, error) {
	allowed := map[string]bool{}
	for _, key := range editableEquivalenceMaintenanceConfigKeys() {
		allowed[key] = true
	}
	result := map[string]string{}
	for key, raw := range values {
		if !allowed[key] {
			return nil, fmt.Errorf("%w: unknown or read-only key %s", ErrInvalidAppConfig, key)
		}
		value := strings.TrimSpace(raw)
		switch key {
		case domain.AppConfigEquivalenceMaintenanceTeamOverrides:
			overrides, err := parseEquivalenceTeamOverrides(value)
			if err != nil {
				return nil, err
			}
			encoded, err := json.Marshal(overrides)
			if err != nil {
				return nil, err
			}
			value = string(encoded)
		case domain.AppConfigEquivalenceMaintenanceEnabled:
			if value == "" {
				value = "false"
			}
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return nil, fmt.Errorf("%w: %s must be true or false", ErrInvalidAppConfig, key)
			}
			value = strconv.FormatBool(parsed)
		case domain.AppConfigEquivalenceMaintenanceStartTime:
			if value == "" {
				value = DefaultEquivalenceStartTime
			}
			var err error
			value, err = normalizeStrictHHMM(key, value)
			if err != nil {
				return nil, err
			}
		case domain.AppConfigEquivalenceMaintenanceContextWindow:
			if value != "" {
				parsed, err := strconv.ParseInt(value, 10, 64)
				if err != nil || parsed < 1 || parsed > 1000000000 {
					return nil, fmt.Errorf("%w: context window must be 1..1000000000 tokens", ErrInvalidAppConfig)
				}
				value = strconv.FormatInt(parsed, 10)
			}
		case domain.AppConfigEquivalenceMaintenanceModel:
			if len(value) > 128 || strings.ContainsAny(value, "\x00\r\n") {
				return nil, fmt.Errorf("%w: invalid maintenance model", ErrInvalidAppConfig)
			}
		default:
			fallback, maximum := int64(1), int64(8)
			switch key {
			case domain.AppConfigEquivalenceMaintenanceTeamConcurrency:
				fallback = domain.DefaultEquivalenceTeamConcurrency
			case domain.AppConfigEquivalenceMaintenanceCadenceHours:
				fallback, maximum = DefaultEquivalenceCadenceHours, 24
			}
			if value == "" {
				value = strconv.FormatInt(fallback, 10)
			}
			parsed, err := strconv.ParseInt(value, 10, 64)
			if err != nil || parsed < 1 || parsed > maximum || (key == domain.AppConfigEquivalenceMaintenanceCadenceHours && parsed != 12 && parsed != 24) {
				return nil, fmt.Errorf("%w: invalid maintenance limit %s", ErrInvalidAppConfig, key)
			}
			value = strconv.FormatInt(parsed, 10)
		}
		result[key] = value
	}
	return result, nil
}

func equivalenceMaintenanceConfigFromEntries(entries map[string]domain.AppConfigEntry, timezone string) (domain.EquivalenceMaintenanceSettings, error) {
	values := map[string]string{}
	for _, key := range editableEquivalenceMaintenanceConfigKeys() {
		values[key] = entries[key].Value
	}
	values, err := normalizeEquivalenceMaintenanceConfigValues(values)
	if err != nil {
		return domain.EquivalenceMaintenanceSettings{}, err
	}
	integer := func(key string) int { n, _ := strconv.Atoi(values[key]); return n }
	enabled, _ := strconv.ParseBool(values[domain.AppConfigEquivalenceMaintenanceEnabled])
	policy := domain.EquivalenceMaintenanceConfig{Enabled: enabled, CadenceHours: integer(domain.AppConfigEquivalenceMaintenanceCadenceHours), StartTimeLocal: values[domain.AppConfigEquivalenceMaintenanceStartTime], Timezone: timezone, Model: values[domain.AppConfigEquivalenceMaintenanceModel], MaxConcurrency: integer(domain.AppConfigEquivalenceMaintenanceConcurrency), ContextWindowTokens: int64(integer(domain.AppConfigEquivalenceMaintenanceContextWindow)), SettingsVersion: entries[domain.AppConfigUpdateTimeKey].Value}
	policy.TeamMaxConcurrency = integer(domain.AppConfigEquivalenceMaintenanceTeamConcurrency)
	policy.TeamConcurrencyOverrides, err = parseEquivalenceTeamOverrides(values[domain.AppConfigEquivalenceMaintenanceTeamOverrides])
	if err != nil {
		return domain.EquivalenceMaintenanceSettings{}, err
	}
	items := []domain.EquivalenceMaintenanceConfigItem{}
	for _, key := range editableEquivalenceMaintenanceConfigKeys() {
		entry := entries[key]
		items = append(items, domain.EquivalenceMaintenanceConfigItem{Key: key, Value: strings.TrimSpace(entry.Value), EffectiveValue: values[key], UpdatedAt: entry.UpdatedAt})
	}
	return domain.EquivalenceMaintenanceSettings{UpdateTime: policy.SettingsVersion, Items: items, Effective: policy}, nil
}

func parseEquivalenceTeamOverrides(raw string) ([]domain.EquivalenceTeamConcurrencyOverride, error) {
	if raw == "" {
		return []domain.EquivalenceTeamConcurrencyOverride{}, nil
	}
	var overrides []domain.EquivalenceTeamConcurrencyOverride
	if err := jsonstrict.Decode(strings.NewReader(raw), &overrides, 16384); err != nil || overrides == nil || len(overrides) > 128 {
		return nil, fmt.Errorf("%w: team overrides require an array of at most 128 entries and 16384 bytes", ErrInvalidAppConfig)
	}
	seen := map[string]bool{}
	for _, override := range overrides {
		id, err := uuid.Parse(override.TeamID)
		if err != nil || id == uuid.Nil || id.String() != override.TeamID || seen[override.TeamID] || override.MaxConcurrency < 1 || override.MaxConcurrency > 8 {
			return nil, fmt.Errorf("%w: team overrides require unique canonical team UUIDs and limits 1..8", ErrInvalidAppConfig)
		}
		seen[override.TeamID] = true
	}
	sort.Slice(overrides, func(i, j int) bool { return overrides[i].TeamID < overrides[j].TeamID })
	return overrides, nil
}

func equivalenceMaintenanceSettingsPayload(settings *domain.EquivalenceMaintenanceSettings) map[string]any {
	items := []map[string]string{}
	for _, item := range settings.Items {
		items = append(items, map[string]string{"key": item.Key, "value": item.Value})
	}
	sortPayloadItems(items)
	return map[string]any{"update_time": settings.UpdateTime, "items": items}
}
