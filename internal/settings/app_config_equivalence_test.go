package settings

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestEquivalenceSettingsNumericProjectionPreservesBounds(t *testing.T) {
	entries := map[string]domain.AppConfigEntry{}
	for key, value := range map[string]string{domain.AppConfigEquivalenceMaintenanceCadenceHours: "24", domain.AppConfigEquivalenceMaintenanceConcurrency: "8", domain.AppConfigEquivalenceMaintenanceContextWindow: "1000000000"} {
		entries[key] = domain.AppConfigEntry{Value: value}
	}
	settings, err := equivalenceMaintenanceConfigFromEntries(entries, "UTC")
	require.NoError(t, err)
	require.Equal(t, 24, settings.Effective.CadenceHours)
	require.Equal(t, 8, settings.Effective.MaxConcurrency)
	require.EqualValues(t, 1000000000, settings.Effective.ContextWindowTokens)
	for _, key := range []string{domain.AppConfigEquivalenceMaintenanceCadenceHours, domain.AppConfigEquivalenceMaintenanceConcurrency} {
		before := entries[key]
		entries[key] = domain.AppConfigEntry{Value: "4294967320"}
		_, err := equivalenceMaintenanceConfigFromEntries(entries, "UTC")
		require.ErrorIs(t, err, ErrInvalidAppConfig)
		entries[key] = before
	}
}

func TestEquivalenceTeamConcurrencySettings(t *testing.T) {
	const team = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	entries := map[string]domain.AppConfigEntry{}
	settings, err := equivalenceMaintenanceConfigFromEntries(entries, "UTC")
	require.NoError(t, err)
	require.Equal(t, domain.DefaultEquivalenceTeamConcurrency, settings.Effective.TeamMaxConcurrency)
	require.Empty(t, settings.Effective.TeamConcurrencyOverrides)
	entries[domain.AppConfigEquivalenceMaintenanceConcurrency] = domain.AppConfigEntry{Value: "4"}
	entries[domain.AppConfigEquivalenceMaintenanceTeamConcurrency] = domain.AppConfigEntry{Value: "2"}
	entries[domain.AppConfigEquivalenceMaintenanceTeamOverrides] = domain.AppConfigEntry{Value: `[{"team_id":"` + team + `","max_concurrency":8}]`}
	settings, err = equivalenceMaintenanceConfigFromEntries(entries, "UTC")
	require.NoError(t, err)
	require.Equal(t, 4, settings.Effective.TeamConcurrency(team))
	require.Equal(t, 2, settings.Effective.TeamConcurrency("other"))
	for _, raw := range []string{"null", "{}", "[] []", strings.Repeat(" ", 16385) + "[]", `[{"team_id":"unknown","max_concurrency":2}]`, `[{"team_id":"` + team + `","max_concurrency":0}]`, `[{"team_id":"` + team + `","max_concurrency":9}]`, `[{"team_id":"` + team + `","max_concurrency":1.5}]`, `[{"team_id":"` + team + `","max_concurrency":2,"unknown":1}]`, `[{"team_id":"` + team + `","team_id":"` + team + `","max_concurrency":2}]`, fmt.Sprintf(`[{"team_id":%q,"max_concurrency":2},{"team_id":%q,"max_concurrency":3}]`, team, team)} {
		_, err := parseEquivalenceTeamOverrides(raw)
		require.ErrorIs(t, err, ErrInvalidAppConfig, raw)
	}
	_, err = normalizeEquivalenceMaintenanceConfigValues(map[string]string{domain.AppConfigEquivalenceMaintenanceTeamConcurrency: "9"})
	require.ErrorIs(t, err, ErrInvalidAppConfig)
	values, err := normalizeEquivalenceMaintenanceConfigValues(map[string]string{domain.AppConfigEquivalenceMaintenanceTeamOverrides: "[]"})
	require.NoError(t, err)
	require.Equal(t, "[]", values[domain.AppConfigEquivalenceMaintenanceTeamOverrides])
	settings.Effective.TeamConcurrencyOverrides = nil
	settings.Effective.TeamMaxConcurrency = 0
	require.Equal(t, 1, settings.Effective.TeamConcurrency(team), "historical windows retain serial behavior")
}

func TestEquivalenceSettingsDefaultsValidationAndFreshReads(t *testing.T) {
	now := time.Now().UTC()
	repo := newAppConfigRepoStub(now, map[string]string{domain.AppConfigUpdateTimeKey: now.Format(time.RFC3339Nano)})
	audit := &appConfigAuditStub{}
	service := NewAppConfigService(repo, audit)
	ctx := context.Background()
	initial, err := service.EquivalenceMaintenanceRuntimeConfig(ctx)
	require.NoError(t, err)
	require.False(t, initial.Enabled)
	require.Equal(t, 12, initial.CadenceHours)
	require.Equal(t, "03:00", initial.StartTimeLocal)
	require.Zero(t, initial.ContextWindowTokens)
	require.Equal(t, 1, initial.MaxConcurrency)
	for key, value := range map[string]string{domain.AppConfigEquivalenceMaintenanceCadenceHours: "18", domain.AppConfigEquivalenceMaintenanceStartTime: "25:00", domain.AppConfigEquivalenceMaintenanceConcurrency: "9", domain.AppConfigEquivalenceMaintenanceContextWindow: "0", domain.AppConfigEquivalenceMaintenanceInputTokens: "250000", domain.AppConfigEquivalenceMaintenanceOutputTokens: "100000", domain.AppConfigEquivalenceMaintenanceModel: "model\nheader", "unknown": "true"} {
		_, err := service.UpdateEquivalenceMaintenanceSettings(ctx, map[string]string{key: value}, "control", "", "")
		require.ErrorIs(t, err, ErrInvalidAppConfig)
	}
	_, err = service.UpdateEquivalenceMaintenanceSettings(ctx, map[string]string{domain.AppConfigEquivalenceMaintenanceEnabled: "true", domain.AppConfigEquivalenceMaintenanceCadenceHours: "24", domain.AppConfigEquivalenceMaintenanceModel: "operator-model", domain.AppConfigEquivalenceMaintenanceStartTime: "3:00"}, "control", "", "")
	require.NoError(t, err)
	require.Len(t, audit.entries, 1)
	require.Equal(t, "equivalence_maintenance", audit.entries[0].EntityID)
	require.Equal(t, initial.SettingsVersion, audit.entries[0].BeforePayload["update_time"])
	require.Contains(t, audit.entries[0].AfterPayload["items"], map[string]string{"key": domain.AppConfigEquivalenceMaintenanceEnabled, "value": "true"})
	_, err = service.UpdateGeneralSettings(ctx, map[string]string{domain.AppConfigTimezone: "America/New_York"}, "control", "", "")
	require.NoError(t, err)
	updated, err := service.EquivalenceMaintenanceRuntimeConfig(ctx)
	require.NoError(t, err)
	require.True(t, updated.Enabled)
	require.Equal(t, 24, updated.CadenceHours)
	require.Equal(t, "03:00", updated.StartTimeLocal)
	require.Equal(t, "operator-model", updated.Model)
	require.Equal(t, "America/New_York", updated.Timezone)
	_, err = repo.UpdateValues(ctx, map[string]string{domain.AppConfigEquivalenceMaintenanceEnabled: "false"}, now.Add(time.Hour).Format(time.RFC3339Nano), now.Add(time.Hour))
	require.NoError(t, err)
	updated, err = service.EquivalenceMaintenanceRuntimeConfig(ctx)
	require.NoError(t, err)
	require.False(t, updated.Enabled, "disable must bypass the settings cache")
}

func TestEquivalenceContextSettingsPreserveRetiredSavedValues(t *testing.T) {
	entries := map[string]domain.AppConfigEntry{
		domain.AppConfigEquivalenceMaintenanceInputTokens:  {Value: "invalid historical input"},
		domain.AppConfigEquivalenceMaintenanceOutputTokens: {Value: "100"},
	}
	settings, err := equivalenceMaintenanceConfigFromEntries(entries, "UTC")
	require.NoError(t, err)
	require.Zero(t, settings.Effective.ContextWindowTokens)
	for _, item := range settings.Items {
		require.NotEqual(t, domain.AppConfigEquivalenceMaintenanceInputTokens, item.Key)
		require.NotEqual(t, domain.AppConfigEquivalenceMaintenanceOutputTokens, item.Key)
	}
	for _, raw := range []string{"0", "-1", "1.5", "1000000001", "9223372036854775808"} {
		_, err := normalizeEquivalenceMaintenanceConfigValues(map[string]string{domain.AppConfigEquivalenceMaintenanceContextWindow: raw})
		require.ErrorIs(t, err, ErrInvalidAppConfig)
	}
	values, err := normalizeEquivalenceMaintenanceConfigValues(map[string]string{domain.AppConfigEquivalenceMaintenanceContextWindow: " 262144 "})
	require.NoError(t, err)
	require.Equal(t, "262144", values[domain.AppConfigEquivalenceMaintenanceContextWindow])
}
