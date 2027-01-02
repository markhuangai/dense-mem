package settings

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
)

func TestConfigurationRejectsInvalidStoredAndSubmittedValues(t *testing.T) {
	now := time.Now().UTC()
	for key, value := range map[string]string{
		domain.AppConfigUpdateTimeKey:              "",
		domain.AppConfigTimezone:                   "unknown/zone",
		domain.AppConfigOperationLogRetentionDays:  "-1",
		domain.AppConfigPrivateMemoryRetentionDays: "bad",
	} {
		entries := map[string]domain.AppConfigEntry{domain.AppConfigUpdateTimeKey: {Value: now.Format(time.RFC3339Nano)}}
		entries[key] = domain.AppConfigEntry{Value: value}
		cache, err := buildAppConfigCache(entries, now)
		require.ErrorIs(t, err, ErrInvalidAppConfig, key)
		require.Nil(t, cache)
	}
	for _, key := range []string{domain.AppConfigControlPublicBaseURL, domain.AppConfigSCIMPublicBaseURL} {
		for _, url := range []string{"relative", "http://admin.example.test", "https://user@admin.example.test", "https://admin.example.test/?value=1", "https://admin.example.test/#anchor"} {
			_, err := normalizeSSOConfigValues(map[string]string{key: url})
			require.ErrorIs(t, err, ErrInvalidAppConfig)
		}
	}
	for _, normalize := range []func(map[string]string) (map[string]string, error){normalizeOperationLogConfigValues, normalizePrivateMemoryConfigValues, normalizeTelemetryPricingConfigValues, normalizeEquivalenceMaintenanceConfigValues} {
		_, err := normalize(map[string]string{domain.AppConfigUpdateTimeKey: "replaced"})
		require.ErrorIs(t, err, ErrInvalidAppConfig)
	}
	for key, value := range map[string]string{
		domain.AppConfigEquivalenceMaintenanceEnabled: "maybe", domain.AppConfigEquivalenceMaintenanceModel: "line\nbreak",
		domain.AppConfigEquivalenceMaintenanceTeamOverrides: "[{}]", domain.AppConfigEquivalenceMaintenanceCadenceHours: "3",
		domain.AppConfigEquivalenceMaintenanceContextWindow: "-1", domain.AppConfigEquivalenceMaintenanceStartTime: "27:00",
	} {
		_, err := equivalenceMaintenanceSettingsFromEntries(map[string]domain.AppConfigEntry{key: {Value: value}})
		require.ErrorIs(t, err, ErrInvalidAppConfig, key)
	}
}

func TestTelemetryPricingRejectsAmbiguousModelLists(t *testing.T) {
	const entry = `{"component":"embedding","model":"a","input_usd_per_million_tokens":1}`
	second := strings.Replace(entry, `"a"`, `"b"`, 1)
	ordered, err := normalizeTelemetryModelPrices("[" + second + "," + entry + "]")
	require.NoError(t, err)
	require.JSONEq(t, "["+entry+","+second+"]", ordered)
	for _, raw := range []string{strings.Repeat(" ", 16385), "[] []", "[" + strings.Repeat(entry+",", 32) + entry + "]", `[{"component":"other"}]`, `[{"component":"embedding","model":" spaced "}]`} {
		_, err := normalizeTelemetryModelPrices(raw)
		require.ErrorIs(t, err, ErrInvalidAppConfig)
	}
}

func TestRetentionAuditRecordsOnlyEditableValues(t *testing.T) {
	require.Nil(t, privateMemorySettingsPayload(nil))
	const version = "v"
	private := privateMemorySettingsPayload(&domain.PrivateMemoryConfigSettings{UpdateTime: version, Items: []domain.PrivateMemoryConfigItem{{Key: "retention", Value: "", EffectiveValue: "30"}}})
	require.Equal(t, map[string]any{"update_time": version, "items": []map[string]string{{"key": "retention", "value": ""}}}, private)
}
