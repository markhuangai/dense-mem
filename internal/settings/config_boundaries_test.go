package settings

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
)

func TestIncomingTeamConcurrencyDoesNotReplaceHostPolicy(t *testing.T) {
	service := NewAppConfigService(nil, nil)
	const local, team = "10000000-0000-4000-8000-000000000001", "20000000-0000-4000-8000-000000000002"
	capacity, overrides := domain.AppConfigTopicMaintenanceConcurrency, domain.AppConfigTopicMaintenanceTeamOverrides
	entries := map[string]domain.AppConfigEntry{capacity: {Value: "3"}, overrides: {Value: fmt.Sprintf(`[{"team_id":%q,"max_concurrency":1}]`, local)}}
	limit := 2
	update, err := service.PrepareTeamTransferOverride(entries, team, &limit)
	require.NoError(t, err)
	require.Len(t, update, 1)
	require.JSONEq(t, fmt.Sprintf(`[{"team_id":%q,"max_concurrency":1},{"team_id":%q,"max_concurrency":2}]`, local, team), update[overrides])
	entries[overrides] = domain.AppConfigEntry{Value: update[overrides]}
	for _, unchanged := range []*int{nil, &limit} {
		same, err := service.PrepareTeamTransferOverride(entries, team, unchanged)
		require.NoError(t, err)
		require.Nil(t, same)
	}
	for _, input := range []struct {
		id    string
		limit int
	}{{team, 3}, {uuid.NewString(), 4}, {uuid.NewString(), 0}, {uuid.Nil.String(), 1}, {"invalid", 1}} {
		change, err := service.PrepareTeamTransferOverride(entries, input.id, &input.limit)
		require.ErrorIs(t, err, ErrInvalidAppConfig)
		require.Nil(t, change)
	}
	entries[overrides] = domain.AppConfigEntry{Value: "null"}
	_, err = service.PrepareTeamTransferOverride(entries, team, &limit)
	require.ErrorIs(t, err, ErrInvalidAppConfig)
}

func TestConfigurationRejectsInvalidStoredAndSubmittedValues(t *testing.T) {
	now := time.Now().UTC()
	for key, value := range map[string]string{
		domain.AppConfigUpdateTimeKey:               "",
		domain.AppConfigTimezone:                    "unknown/zone",
		domain.AppConfigOperationLogRetentionDays:   "-1",
		domain.AppConfigPrivateMemoryRetentionDays:  "bad",
		domain.AppConfigRecallFeedbackRetentionDays: "-1",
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
	for _, normalize := range []func(map[string]string) (map[string]string, error){normalizeOperationLogConfigValues, normalizePrivateMemoryConfigValues, normalizeTelemetryPricingConfigValues, normalizeRecallFeedbackConfigValues, normalizeTopicMaintenanceConfigValues} {
		_, err := normalize(map[string]string{domain.AppConfigUpdateTimeKey: "replaced"})
		require.ErrorIs(t, err, ErrInvalidAppConfig)
	}
	for key, value := range map[string]string{
		domain.AppConfigTopicMaintenanceEnabled: "maybe", domain.AppConfigTopicMaintenanceModel: "line\nbreak",
		domain.AppConfigTopicMaintenanceTeamOverrides: "[{}]", domain.AppConfigTopicMaintenanceCadenceHours: "3",
		domain.AppConfigTopicMaintenanceContextWindow: "-1", domain.AppConfigTopicMaintenanceStartTime: "27:00",
	} {
		_, err := topicMaintenanceSettingsFromEntries(map[string]domain.AppConfigEntry{key: {Value: value}})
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
	feedback := recallFeedbackSettingsPayload(&domain.RecallFeedbackConfigSettings{UpdateTime: version, Items: []domain.RecallFeedbackConfigItem{{Key: "retention", Value: "", EffectiveValue: "30"}}})
	for _, payload := range []map[string]any{private, feedback} {
		require.Equal(t, map[string]any{"update_time": version, "items": []map[string]string{{"key": "retention", "value": ""}}}, payload)
	}
}
