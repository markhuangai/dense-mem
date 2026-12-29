package settings

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/markhuangai/dense-mem/internal/observability"
	settingscontract "github.com/markhuangai/dense-mem/internal/settings/contract"
	"log/slog"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
)

func TestAppConfigServiceSSOSettingsDefaultsAndUpdate(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 9, 10, 0, 0, 0, time.UTC)
	repo := newAppConfigRepoStub(now, map[string]string{
		domain.AppConfigUpdateTimeKey: now.Format(time.RFC3339Nano),
	})
	svc := NewAppConfigService(repo, nil)
	svc.now = func() time.Time { return now }

	settings, err := svc.GetSSOSettings(ctx)
	require.NoError(t, err)
	assert.Equal(t, now.Format(time.RFC3339Nano), settings.UpdateTime)
	assert.Equal(t, "", appConfigItem(t, settings, domain.AppConfigPublicBaseURL).Value)
	assert.Equal(t, "300", appConfigItem(t, settings, domain.AppConfigSSOEntitlementCacheTTLSeconds).EffectiveValue)
	assert.Equal(t, "28800", appConfigItem(t, settings, domain.AppConfigSSOSessionTTLSeconds).EffectiveValue)
	assert.Equal(t, "600", appConfigItem(t, settings, domain.AppConfigSSOStateTTLSeconds).EffectiveValue)
	assert.Equal(t, "10", appConfigItem(t, settings, domain.AppConfigSSOHTTPTimeoutSeconds).EffectiveValue)
	assert.Equal(t, "false", appConfigItem(t, settings, domain.AppConfigSSOCookieSecure).EffectiveValue)

	runtime, err := svc.SSORuntimeConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, DefaultSSOEntitlementCacheTTL, runtime.EntitlementCacheTTL)
	assert.Equal(t, DefaultSSOSessionTTL, runtime.SessionTTL)
	assert.Equal(t, DefaultSSOStateTTL, runtime.StateTTL)
	assert.Equal(t, DefaultSSOHTTPTimeout, runtime.HTTPTimeout)
	assert.False(t, runtime.CookieSecure)

	now = now.Add(time.Minute)
	updated, err := svc.UpdateSSOSettings(ctx, map[string]string{
		domain.AppConfigPublicBaseURL:        "https://memory.example.com/base/",
		domain.AppConfigSSOSessionTTLSeconds: "3600",
		domain.AppConfigSSOCookieSecure:      "true",
	}, "control", "127.0.0.1", "corr")
	require.NoError(t, err)
	assert.Equal(t, "https://memory.example.com/base", appConfigItem(t, updated, domain.AppConfigPublicBaseURL).Value)
	assert.Equal(t, "3600", appConfigItem(t, updated, domain.AppConfigSSOSessionTTLSeconds).EffectiveValue)
	assert.Equal(t, "true", appConfigItem(t, updated, domain.AppConfigSSOCookieSecure).EffectiveValue)
	assert.Equal(t, now.Format(time.RFC3339Nano), updated.UpdateTime)

	runtime, err = svc.SSORuntimeConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, "https://memory.example.com/base", runtime.PublicBaseURL)
	assert.Equal(t, time.Hour, runtime.SessionTTL)
	assert.True(t, runtime.CookieSecure)
}

func TestAppConfigServiceGeneralSettingsDefaultsAndUpdate(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 16, 9, 0, 0, 0, time.UTC)
	repo := newAppConfigRepoStub(now, map[string]string{
		domain.AppConfigUpdateTimeKey: now.Format(time.RFC3339Nano),
	})
	svc := NewAppConfigService(repo, nil)
	svc.now = func() time.Time { return now }

	settings, err := svc.GetGeneralSettings(ctx)
	require.NoError(t, err)
	assert.Equal(t, now.Format(time.RFC3339Nano), settings.UpdateTime)
	assert.Equal(t, "Local", generalConfigItemForTest(settings, domain.AppConfigTimezone).EffectiveValue)

	runtime, err := svc.GeneralRuntimeConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, "Local", runtime.Timezone)

	now = now.Add(time.Minute)
	updated, err := svc.UpdateGeneralSettings(ctx, map[string]string{
		domain.AppConfigTimezone: "America/New_York",
	}, "control", "127.0.0.1", "corr")
	require.NoError(t, err)
	assert.Equal(t, "America/New_York", generalConfigItemForTest(updated, domain.AppConfigTimezone).EffectiveValue)

	runtime, err = svc.GeneralRuntimeConfig(ctx)
	require.NoError(t, err)

}

func TestAppConfigServiceOperationLogSettingsDefaultsAndUpdate(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 14, 12, 0, 0, 0, time.UTC)
	repo := newAppConfigRepoStub(now, map[string]string{
		domain.AppConfigUpdateTimeKey: now.Format(time.RFC3339Nano),
	})
	svc := NewAppConfigService(repo, nil)
	svc.now = func() time.Time { return now }

	settings, err := svc.GetOperationLogSettings(ctx)
	require.NoError(t, err)
	assert.Equal(t, "30", operationLogConfigItemForTest(settings, domain.AppConfigOperationLogRetentionDays).EffectiveValue)

	runtime, err := svc.OperationLogRuntimeConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, DefaultOperationLogRetentionDays, runtime.RetentionDays)
	assert.Equal(t, DefaultOperationLogMaxMiB, runtime.MaxMiB)
	assert.EqualValues(t, 1<<30, runtime.MaxBytes())
	assert.Equal(t, "1024", operationLogConfigItemForTest(settings, domain.AppConfigOperationLogMaxMiB).EffectiveValue)

	now = now.Add(time.Minute)
	updated, err := svc.UpdateOperationLogSettings(ctx, map[string]string{
		domain.AppConfigOperationLogRetentionDays: "45",
		domain.AppConfigOperationLogMaxMiB:        "256",
	}, "control", "127.0.0.1", "corr")
	require.NoError(t, err)
	assert.Equal(t, "45", operationLogConfigItemForTest(updated, domain.AppConfigOperationLogRetentionDays).EffectiveValue)

	runtime, err = svc.OperationLogRuntimeConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, 45, runtime.RetentionDays)
	assert.EqualValues(t, 256<<20, runtime.MaxBytes())
	for _, value := range []string{"15", "1048577", "bad"} {
		_, err := svc.UpdateOperationLogSettings(ctx, map[string]string{domain.AppConfigOperationLogMaxMiB: value}, "control", "", "")
		require.ErrorIs(t, err, ErrInvalidAppConfig)
	}
}

func TestAppConfigServicePrivateMemorySettingsDefaultsAndUpdate(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 17, 12, 0, 0, 0, time.UTC)
	repo := newAppConfigRepoStub(now, map[string]string{
		domain.AppConfigUpdateTimeKey: now.Format(time.RFC3339Nano),
	})
	svc := NewAppConfigService(repo, nil)
	svc.now = func() time.Time { return now }

	settings, err := svc.GetPrivateMemorySettings(ctx)
	require.NoError(t, err)
	require.Len(t, settings.Items, 1)
	assert.Equal(t, "0", settings.Items[0].EffectiveValue)
	assert.Equal(t, "", settings.Items[0].Value)

	runtime, err := svc.PrivateMemoryRuntimeConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, runtime.RetentionDays)

	now = now.Add(time.Minute)
	updated, err := svc.UpdatePrivateMemorySettings(ctx, map[string]string{
		domain.AppConfigPrivateMemoryRetentionDays: "90",
	}, "control", "127.0.0.1", "corr")
	require.NoError(t, err)
	assert.Equal(t, "90", updated.Items[0].Value)
	assert.Equal(t, "90", updated.Items[0].EffectiveValue)
	assert.Equal(t, now.Format(time.RFC3339Nano), updated.UpdateTime)

	runtime, err = svc.PrivateMemoryRuntimeConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, 90, runtime.RetentionDays)

	for _, values := range []map[string]string{
		{domain.AppConfigUpdateTimeKey: "read-only"},
		{"UNKNOWN_PRIVATE_MEMORY_KEY": "1"},
		{domain.AppConfigPrivateMemoryRetentionDays: "not-a-number"},
		{domain.AppConfigPrivateMemoryRetentionDays: "-1"},
		{domain.AppConfigPrivateMemoryRetentionDays: "36501"},
	} {
		_, err := svc.UpdatePrivateMemorySettings(ctx, values, "control", "127.0.0.1", "corr")
		require.ErrorIs(t, err, ErrInvalidAppConfig)
	}

	repo.updateErr = errors.New("private-memory update failed")
	_, err = svc.UpdatePrivateMemorySettings(ctx, map[string]string{
		domain.AppConfigPrivateMemoryRetentionDays: "91",
	}, "control", "127.0.0.1", "corr")
	require.ErrorContains(t, err, "private-memory update failed")
}

func TestAppConfigServiceRecallFeedbackSettingsDefaultsAndUpdate(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 16, 12, 0, 0, 0, time.UTC)
	repo := newAppConfigRepoStub(now, map[string]string{
		domain.AppConfigUpdateTimeKey: now.Format(time.RFC3339Nano),
	})
	svc := NewAppConfigService(repo, nil)
	svc.now = func() time.Time { return now }

	settings, err := svc.GetRecallFeedbackSettings(ctx)
	require.NoError(t, err)
	assert.Equal(t, "false", recallFeedbackConfigItemForTest(settings, domain.AppConfigRecallFeedbackEnabled).EffectiveValue)
	assert.Equal(t, "30", recallFeedbackConfigItemForTest(settings, domain.AppConfigRecallFeedbackRetentionDays).EffectiveValue)

	runtime, err := svc.RecallFeedbackRuntimeConfig(ctx)
	require.NoError(t, err)
	assert.False(t, runtime.Enabled)
	assert.Equal(t, DefaultRecallFeedbackRetentionDays, runtime.RetentionDays)

	now = now.Add(time.Minute)
	updated, err := svc.UpdateRecallFeedbackSettings(ctx, map[string]string{
		domain.AppConfigRecallFeedbackEnabled:       "true",
		domain.AppConfigRecallFeedbackRetentionDays: "45",
	}, "control", "127.0.0.1", "corr")
	require.NoError(t, err)
	assert.Equal(t, "true", recallFeedbackConfigItemForTest(updated, domain.AppConfigRecallFeedbackEnabled).EffectiveValue)
	assert.Equal(t, "45", recallFeedbackConfigItemForTest(updated, domain.AppConfigRecallFeedbackRetentionDays).EffectiveValue)

	runtime, err = svc.RecallFeedbackRuntimeConfig(ctx)
	require.NoError(t, err)
	assert.True(t, runtime.Enabled)
	assert.Equal(t, 45, runtime.RetentionDays)
}

func TestAppConfigServiceTelemetryPricingSettingsDefaultsAndUpdate(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	repo := newAppConfigRepoStub(now, map[string]string{
		domain.AppConfigUpdateTimeKey: now.Format(time.RFC3339Nano),
	})
	svc := NewAppConfigService(repo, nil)
	svc.now = func() time.Time { return now }

	settings, err := svc.GetTelemetryPricingSettings(ctx)
	require.NoError(t, err)
	assert.Empty(t, telemetryPricingConfigItemForTest(settings, domain.AppConfigTelemetryCostVerifierInputUSDPerMillionTokens).EffectiveValue)
	assert.Nil(t, settings.Effective.VerifierInputUSDPerMillionTokens)
	assert.Nil(t, settings.Effective.VerifierOutputUSDPerMillionTokens)
	assert.Nil(t, settings.Effective.EmbeddingInputUSDPerMillionTokens)

	now = now.Add(time.Minute)
	updated, err := svc.UpdateTelemetryPricingSettings(ctx, map[string]string{
		domain.AppConfigTelemetryCostVerifierInputUSDPerMillionTokens:  "1.25",
		domain.AppConfigTelemetryCostVerifierOutputUSDPerMillionTokens: "2.5",
		domain.AppConfigTelemetryCostEmbeddingInputUSDPerMillionTokens: "0.1",
		domain.AppConfigTelemetryCostModelPricesJSON:                   `[{"component":"verifier","model":"remember-model","input_usd_per_million_tokens":3,"output_usd_per_million_tokens":4}]`,
	}, "control", "127.0.0.1", "corr")
	require.NoError(t, err)
	assert.Equal(t, "1.25", telemetryPricingConfigItemForTest(updated, domain.AppConfigTelemetryCostVerifierInputUSDPerMillionTokens).EffectiveValue)
	assert.Equal(t, "2.5", telemetryPricingConfigItemForTest(updated, domain.AppConfigTelemetryCostVerifierOutputUSDPerMillionTokens).EffectiveValue)
	assert.Equal(t, "0.1", telemetryPricingConfigItemForTest(updated, domain.AppConfigTelemetryCostEmbeddingInputUSDPerMillionTokens).EffectiveValue)
	require.Len(t, updated.Effective.ModelPrices, 1)
	assert.Equal(t, "remember-model", updated.Effective.ModelPrices[0].Model)

	runtime, err := svc.TelemetryPricingRuntimeConfig(ctx)
	require.NoError(t, err)
	require.NotNil(t, runtime.VerifierInputUSDPerMillionTokens)
	require.NotNil(t, runtime.VerifierOutputUSDPerMillionTokens)
	require.NotNil(t, runtime.EmbeddingInputUSDPerMillionTokens)
	assert.Equal(t, 1.25, *runtime.VerifierInputUSDPerMillionTokens)
	assert.Equal(t, 2.5, *runtime.VerifierOutputUSDPerMillionTokens)
	assert.Equal(t, 0.1, *runtime.EmbeddingInputUSDPerMillionTokens)
	require.Len(t, runtime.ModelPrices, 1)

	*runtime.VerifierInputUSDPerMillionTokens = 99
	*runtime.ModelPrices[0].InputUSDPerMillionTokens = 99
	runtime, err = svc.TelemetryPricingRuntimeConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1.25, *runtime.VerifierInputUSDPerMillionTokens)
	assert.Equal(t, 3.0, *runtime.ModelPrices[0].InputUSDPerMillionTokens)
}

func TestTelemetryModelPricesRequireExactBoundedRates(t *testing.T) {
	valid := `[{"component":"verifier","model":"remember-model","input_usd_per_million_tokens":1.25,"output_usd_per_million_tokens":2.5},{"component":"embedding","model":"embed-model","input_usd_per_million_tokens":0.1}]`
	normalized, err := normalizeTelemetryPricingConfigValue(domain.AppConfigTelemetryCostModelPricesJSON, valid)
	require.NoError(t, err)
	require.Contains(t, normalized, `"model":"remember-model"`)
	require.Contains(t, normalized, `"model":"embed-model"`)
	for _, invalid := range []string{
		`{"verifier":1}`,
		`[{"component":"verifier","model":"remember-model","input_usd_per_million_tokens":1.25}]`,
		`[{"component":"embedding","model":"embed-model","input_usd_per_million_tokens":0.1,"output_usd_per_million_tokens":0.1}]`,
		`[{"component":"embedding","model":"embed-model","input_usd_per_million_tokens":0.1},{"component":"embedding","model":"embed-model","input_usd_per_million_tokens":0.2}]`,
		`[{"component":"verifier","model":"remember-model","input_usd_per_million_tokens":-1,"output_usd_per_million_tokens":2}]`,
	} {
		_, err := normalizeTelemetryPricingConfigValue(domain.AppConfigTelemetryCostModelPricesJSON, invalid)
		require.ErrorIs(t, err, ErrInvalidAppConfig, invalid)
	}
}

func TestAppConfigServiceCachedTelemetryPricingRuntimeConfigDoesNotReadRepository(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	repo := newAppConfigRepoStub(now, map[string]string{
		domain.AppConfigUpdateTimeKey:                                 now.Format(time.RFC3339Nano),
		domain.AppConfigTelemetryCostVerifierInputUSDPerMillionTokens: "1.25",
	})
	svc := NewAppConfigService(repo, nil)
	svc.now = func() time.Time { return now }

	_, ok := svc.CachedTelemetryPricingRuntimeConfig()
	assert.False(t, ok)

	_, err := svc.TelemetryPricingRuntimeConfig(ctx)
	require.NoError(t, err)
	updateTimeCalls := repo.updateTimeCalls
	listCalls := repo.listCalls

	runtime, ok := svc.CachedTelemetryPricingRuntimeConfig()
	require.True(t, ok)
	require.NotNil(t, runtime.VerifierInputUSDPerMillionTokens)
	assert.Equal(t, 1.25, *runtime.VerifierInputUSDPerMillionTokens)
	assert.Equal(t, updateTimeCalls, repo.updateTimeCalls)
	assert.Equal(t, listCalls, repo.listCalls)
}

func TestAppConfigServiceTreatsInvalidStoredTelemetryPricingAsUnpriced(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	repo := newAppConfigRepoStub(now, map[string]string{
		domain.AppConfigUpdateTimeKey:                                 now.Format(time.RFC3339Nano),
		domain.AppConfigTelemetryCostVerifierInputUSDPerMillionTokens: "not-a-number",
	})
	svc := NewAppConfigService(repo, nil)
	svc.now = func() time.Time { return now }

	_, err := svc.GetGeneralSettings(ctx)
	require.NoError(t, err)

	settings, err := svc.GetTelemetryPricingSettings(ctx)
	require.NoError(t, err)
	item := telemetryPricingConfigItemForTest(settings, domain.AppConfigTelemetryCostVerifierInputUSDPerMillionTokens)
	require.Equal(t, "not-a-number", item.Value)
	require.Empty(t, item.EffectiveValue)
	require.Equal(t, "TELEMETRY_COST_VERIFIER_INPUT_USD_PER_MILLION_TOKENS must be a number between 0 and 1000000", item.ValidationError)
	require.Nil(t, settings.Effective.VerifierInputUSDPerMillionTokens)
}

func TestAppConfigServiceSSOCookieSecureEffectiveDefault(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 9, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name          string
		publicBaseURL string
		cookieSecure  string
		wantSecure    bool
		wantEffective string
	}{
		{
			name:          "https public URL defaults secure cookies",
			publicBaseURL: "https://portal.example.com",
			wantSecure:    true,
			wantEffective: "true",
		},
		{
			name:          "http public URL defaults insecure cookies",
			publicBaseURL: "http://localhost:8080",
			wantSecure:    false,
			wantEffective: "false",
		},
		{
			name:          "explicit false overrides https public URL",
			publicBaseURL: "https://portal.example.com",
			cookieSecure:  "false",
			wantSecure:    false,
			wantEffective: "false",
		},
		{
			name:          "explicit true overrides http public URL",
			publicBaseURL: "http://localhost:8080",
			cookieSecure:  "true",
			wantSecure:    true,
			wantEffective: "true",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newAppConfigRepoStub(now, map[string]string{
				domain.AppConfigUpdateTimeKey:   now.Format(time.RFC3339Nano),
				domain.AppConfigPublicBaseURL:   tt.publicBaseURL,
				domain.AppConfigSSOCookieSecure: tt.cookieSecure,
			})
			svc := NewAppConfigService(repo, nil)
			svc.now = func() time.Time { return now }

			settings, err := svc.GetSSOSettings(ctx)
			require.NoError(t, err)
			assert.Equal(t, tt.wantEffective, appConfigItem(t, settings, domain.AppConfigSSOCookieSecure).EffectiveValue)

			runtime, err := svc.SSORuntimeConfig(ctx)
			require.NoError(t, err)
			assert.Equal(t, tt.publicBaseURL, runtime.PublicBaseURL)
			assert.Equal(t, tt.wantSecure, runtime.CookieSecure)
		})
	}
}

func TestAppConfigServiceCachesUntilUpdateTimeChanges(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 9, 10, 0, 0, 0, time.UTC)
	repo := newAppConfigRepoStub(now, map[string]string{
		domain.AppConfigUpdateTimeKey:        "v1",
		domain.AppConfigSSOSessionTTLSeconds: "3600",
	})
	svc := NewAppConfigService(repo, nil)
	svc.now = func() time.Time { return now }

	runtime, err := svc.SSORuntimeConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, time.Hour, runtime.SessionTTL)
	assert.Equal(t, 1, repo.listCalls)
	assert.Equal(t, 1, repo.updateTimeCalls)

	repo.entries[domain.AppConfigSSOSessionTTLSeconds] = domain.AppConfigEntry{Key: domain.AppConfigSSOSessionTTLSeconds, Value: "7200", UpdatedAt: now}
	now = now.Add(time.Second)
	runtime, err = svc.SSORuntimeConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, time.Hour, runtime.SessionTTL)
	assert.Equal(t, 1, repo.updateTimeCalls)
	assert.Equal(t, 1, repo.listCalls)

	now = now.Add(5 * time.Second)
	runtime, err = svc.SSORuntimeConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, time.Hour, runtime.SessionTTL)
	assert.Equal(t, 2, repo.updateTimeCalls)
	assert.Equal(t, 1, repo.listCalls)

	repo.entries[domain.AppConfigUpdateTimeKey] = domain.AppConfigEntry{Key: domain.AppConfigUpdateTimeKey, Value: "canonical", UpdatedAt: now}
	now = now.Add(5 * time.Second)
	runtime, err = svc.SSORuntimeConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2*time.Hour, runtime.SessionTTL)
	assert.Equal(t, 3, repo.updateTimeCalls)
	assert.Equal(t, 2, repo.listCalls)
}

func TestAppConfigServiceKeepsLastKnownGoodWhenReloadIsInvalid(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 9, 10, 0, 0, 0, time.UTC)
	repo := newAppConfigRepoStub(now, map[string]string{
		domain.AppConfigUpdateTimeKey:         "v1",
		domain.AppConfigSSOHTTPTimeoutSeconds: "15",
	})
	svc := NewAppConfigService(repo, nil)
	svc.now = func() time.Time { return now }

	runtime, err := svc.SSORuntimeConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, 15*time.Second, runtime.HTTPTimeout)

	repo.entries[domain.AppConfigUpdateTimeKey] = domain.AppConfigEntry{Key: domain.AppConfigUpdateTimeKey, Value: "canonical", UpdatedAt: now}
	repo.entries[domain.AppConfigSSOHTTPTimeoutSeconds] = domain.AppConfigEntry{Key: domain.AppConfigSSOHTTPTimeoutSeconds, Value: "bad", UpdatedAt: now}
	now = now.Add(5 * time.Second)

	runtime, err = svc.SSORuntimeConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, 15*time.Second, runtime.HTTPTimeout)
}

func TestAppConfigServiceValidation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 9, 10, 0, 0, 0, time.UTC)
	repo := newAppConfigRepoStub(now, map[string]string{domain.AppConfigUpdateTimeKey: "v1"})
	svc := NewAppConfigService(repo, nil)
	svc.now = func() time.Time { return now }

	_, err := svc.UpdateSSOSettings(ctx, map[string]string{"unknown": "value"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)

	_, err = svc.UpdateGeneralSettings(ctx, map[string]string{"unknown": "value"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)

	_, err = svc.UpdateGeneralSettings(ctx, map[string]string{domain.AppConfigUpdateTimeKey: "canonical"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)

	_, err = svc.UpdateGeneralSettings(ctx, map[string]string{domain.AppConfigTimezone: "Nope/Zone"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)
	require.ErrorContains(t, err, "APP_TIMEZONE must be a valid IANA timezone or Local")

	_, err = svc.UpdateGeneralSettings(ctx, map[string]string{"EMBEDDING_RECONCILIATION_START_TIME_LOCAL": "4:30"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)

	for _, retired := range []string{domain.AppConfigSSOPublicBaseURL, domain.AppConfigMCPPublicBaseURL} {
		_, err = svc.UpdateSSOSettings(ctx, map[string]string{retired: "https://old.example", domain.AppConfigPublicBaseURL: "https://new.example"}, "control", "", "")
		require.ErrorIs(t, err, ErrInvalidAppConfig)
		require.ErrorContains(t, err, "use PUBLIC_BASE_URL")
	}

	_, err = svc.UpdateSSOSettings(ctx, map[string]string{domain.AppConfigUpdateTimeKey: "canonical"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)

	_, err = svc.UpdateSSOSettings(ctx, map[string]string{domain.AppConfigSSOSessionTTLSeconds: "0"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)

	_, err = svc.UpdateSSOSettings(ctx, map[string]string{domain.AppConfigSSOCookieSecure: "maybe"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)

	_, err = svc.UpdateSSOSettings(ctx, map[string]string{domain.AppConfigPublicBaseURL: "://bad"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)

	for _, value := range []string{
		"http://memory.example.com",
		"https://user:pass@memory.example.com",
		"https://memory.example.com/path?query=1",
		"https://memory.example.com/path?",
		"https://memory.example.com/path#",
		"https://memory.example.com:",
		"https://memory.example.com/path#fragment",
		"https://memory.example.com:0",
		"https://memory.example.com:65536",
		"https://memory.example.com/a/../b",
		"https://memory.example.com/{team}",
	} {
		_, err = svc.UpdateSSOSettings(ctx, map[string]string{domain.AppConfigPublicBaseURL: value}, "control", "", "")
		require.ErrorIs(t, err, ErrInvalidAppConfig, value)
	}

	localMCP, err := svc.UpdateSSOSettings(ctx, map[string]string{domain.AppConfigPublicBaseURL: "http://127.0.0.1:8080/"}, "control", "", "")
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:8080", appConfigItem(t, localMCP, domain.AppConfigPublicBaseURL).EffectiveValue)

	_, err = svc.UpdateOperationLogSettings(ctx, map[string]string{"unknown": "value"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)

	_, err = svc.UpdateOperationLogSettings(ctx, map[string]string{domain.AppConfigOperationLogRetentionDays: "0"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)

	_, err = svc.UpdateRecallFeedbackSettings(ctx, map[string]string{"unknown": "value"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)

	_, err = svc.UpdateRecallFeedbackSettings(ctx, map[string]string{domain.AppConfigRecallFeedbackEnabled: "maybe"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)

	_, err = svc.UpdateRecallFeedbackSettings(ctx, map[string]string{domain.AppConfigRecallFeedbackRetentionDays: "0"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)

	_, err = svc.UpdateRecallFeedbackSettings(ctx, map[string]string{domain.AppConfigRecallFeedbackRetentionDays: "366"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)

	for _, value := range []string{"-1", "NaN", "Inf", "1000000.01"} {
		_, err = svc.UpdateTelemetryPricingSettings(ctx, map[string]string{domain.AppConfigTelemetryCostVerifierInputUSDPerMillionTokens: value}, "control", "", "")
		require.ErrorIs(t, err, ErrInvalidAppConfig)
	}
	_, err = svc.UpdateTelemetryPricingSettings(ctx, map[string]string{"unknown": "1"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)
}

// TestMCPPublicBaseURLPathsMatchPortalRoute reads the fixture that the portal's
// consent route test also reads, so the two path rules cannot drift apart.
func TestMCPPublicBaseURLPathsMatchPortalRoute(t *testing.T) {
	raw, err := os.ReadFile("../../web/src/user/oauth-base-paths.json")
	require.NoError(t, err)
	var paths struct {
		Accepted []string `json:"accepted"`
		Rejected []string `json:"rejected"`
	}
	require.NoError(t, json.Unmarshal(raw, &paths))
	require.NotEmpty(t, paths.Accepted)
	require.NotEmpty(t, paths.Rejected)

	ctx := context.Background()
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	svc := NewAppConfigService(newAppConfigRepoStub(now, map[string]string{domain.AppConfigUpdateTimeKey: "v1"}), nil)
	svc.now = func() time.Time { return now }
	for _, basePath := range paths.Accepted {
		value := "https://memory.example.com" + basePath
		updated, err := svc.UpdateSSOSettings(ctx, map[string]string{domain.AppConfigPublicBaseURL: value}, "control", "", "")
		require.NoError(t, err, value)
		require.Equal(t, value, appConfigItem(t, updated, domain.AppConfigPublicBaseURL).Value)
	}
	for _, basePath := range paths.Rejected {
		value := "https://memory.example.com" + basePath
		_, err := svc.UpdateSSOSettings(ctx, map[string]string{domain.AppConfigPublicBaseURL: value}, "control", "", "")
		require.ErrorIs(t, err, ErrInvalidAppConfig, value)
	}
}

func TestPublicBaseURLInvalidStoredPathFailsLoadUntilRepaired(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	repo := newAppConfigRepoStub(now, map[string]string{
		domain.AppConfigUpdateTimeKey: "v1",
		domain.AppConfigPublicBaseURL: "https://memory.example.com/tenant:one",
	})
	svc := NewAppConfigService(repo, nil)
	svc.now = func() time.Time { return now }

	_, err := svc.SSORuntimeConfig(ctx)
	require.ErrorIs(t, err, ErrInvalidAppConfig)
	require.ErrorContains(t, err, "PUBLIC_BASE_URL path must be canonical, and segments may contain only letters, digits")
	_, err = svc.DecisionRuntimeConfig(ctx)
	require.ErrorIs(t, err, ErrInvalidAppConfig)
	require.ErrorContains(t, err, "PUBLIC_BASE_URL path must be canonical")

	_, err = svc.UpdateSSOSettings(ctx, map[string]string{domain.AppConfigPublicBaseURL: "https://memory.example.com/tenant-one"}, "control", "", "")
	require.NoError(t, err)
	runtime, err := svc.SSORuntimeConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, "https://memory.example.com/tenant-one", runtime.PublicBaseURL)
}

func TestAppConfigServiceAuditNoopAndUnavailableBranches(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 9, 10, 0, 0, 0, time.UTC)
	repo := newAppConfigRepoStub(now, map[string]string{domain.AppConfigUpdateTimeKey: "v1"})
	audit := &appConfigAuditStub{}
	svc := NewAppConfigService(repo, audit)
	svc.now = func() time.Time { return now }

	updated, err := svc.UpdateSSOSettings(ctx, map[string]string{
		domain.AppConfigPublicBaseURL: "https://portal.example.com",
	}, "", "203.0.113.10", "corr")
	require.NoError(t, err)
	assert.Equal(t, "https://portal.example.com", appConfigItem(t, updated, domain.AppConfigPublicBaseURL).Value)
	require.Len(t, audit.entries, 1)
	assert.Equal(t, "APP_CONFIG_UPDATE", audit.entries[0].Operation)
	assert.Equal(t, "system", audit.entries[0].ActorRole)
	assert.Equal(t, "203.0.113.10", audit.entries[0].ClientIP)
	assert.Equal(t, "corr", audit.entries[0].CorrelationID)

	_, err = svc.UpdateSSOSettings(ctx, map[string]string{
		domain.AppConfigPublicBaseURL: "https://portal.example.com",
	}, "control", "", "")
	require.NoError(t, err)
	assert.Len(t, audit.entries, 1)

	repo.updateErr = errors.New("update failed")
	_, err = svc.UpdateSSOSettings(ctx, map[string]string{
		domain.AppConfigPublicBaseURL: "https://other.example.com",
	}, "control", "", "")
	require.ErrorContains(t, err, "update failed")

	_, err = (*AppConfigServiceImpl)(nil).SSORuntimeConfig(ctx)
	require.ErrorContains(t, err, "unavailable")

	assert.Equal(t, DefaultAppConfigCacheCheckInterval, (&AppConfigServiceImpl{checkInterval: -time.Second}).cacheInterval())
	assert.Nil(t, cloneAppConfigCache(nil))
	assert.Nil(t, generalSettingsPayload(nil))
	assert.Nil(t, ssoSettingsPayload(nil))
	assert.Nil(t, operationLogSettingsPayload(nil))
	assert.Nil(t, recallFeedbackSettingsPayload(nil))
	assert.Nil(t, telemetryPricingSettingsPayload(nil))
}

func TestAppConfigServiceUnavailableMethods(t *testing.T) {
	ctx := context.Background()
	var svc *AppConfigServiceImpl

	_, err := svc.GetGeneralSettings(ctx)
	require.ErrorContains(t, err, "app config service is unavailable")
	_, err = svc.GeneralRuntimeConfig(ctx)
	require.ErrorContains(t, err, "app config service is unavailable")
	_, err = svc.GetOperationLogSettings(ctx)
	require.ErrorContains(t, err, "app config service is unavailable")
	_, err = svc.OperationLogRuntimeConfig(ctx)
	require.ErrorContains(t, err, "app config service is unavailable")
	_, err = svc.GetRecallFeedbackSettings(ctx)
	require.ErrorContains(t, err, "app config service is unavailable")
	_, err = svc.RecallFeedbackRuntimeConfig(ctx)
	require.ErrorContains(t, err, "app config service is unavailable")
	_, err = svc.GetTelemetryPricingSettings(ctx)
	require.ErrorContains(t, err, "app config service is unavailable")
	_, err = svc.TelemetryPricingRuntimeConfig(ctx)
	require.ErrorContains(t, err, "app config service is unavailable")
}

func TestAppConfigServiceInitialLoadAndRefreshErrors(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 9, 10, 0, 0, 0, time.UTC)

	missingUpdate := newAppConfigRepoStub(now, map[string]string{})
	delete(missingUpdate.entries, domain.AppConfigUpdateTimeKey)
	svc := NewAppConfigService(missingUpdate, nil)
	svc.now = func() time.Time { return now }
	_, err := svc.GetSSOSettings(ctx)
	require.Error(t, err)

	getUpdateErr := newAppConfigRepoStub(now, map[string]string{domain.AppConfigUpdateTimeKey: "v1"})
	getUpdateErr.getUpdateErr = errors.New("update time failed")
	svc = NewAppConfigService(getUpdateErr, nil)
	svc.now = func() time.Time { return now }
	_, err = svc.GetSSOSettings(ctx)
	require.ErrorContains(t, err, "update time failed")

	listErr := newAppConfigRepoStub(now, map[string]string{domain.AppConfigUpdateTimeKey: "v1"})
	listErr.listErr = errors.New("list failed")
	svc = NewAppConfigService(listErr, nil)
	svc.now = func() time.Time { return now }
	_, err = svc.GetSSOSettings(ctx)
	require.ErrorContains(t, err, "list failed")

	refreshRepo := newAppConfigRepoStub(now, map[string]string{
		domain.AppConfigUpdateTimeKey:        "v1",
		domain.AppConfigSSOSessionTTLSeconds: "3600",
	})
	svc = NewAppConfigService(refreshRepo, nil)
	svc.now = func() time.Time { return now }
	runtime, err := svc.SSORuntimeConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, time.Hour, runtime.SessionTTL)

	now = now.Add(6 * time.Second)
	refreshRepo.getUpdateErr = errors.New("temporary failure")
	runtime, err = svc.SSORuntimeConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, time.Hour, runtime.SessionTTL)

	assert.ErrorIs(t, runtime.RefreshError, refreshRepo.getUpdateErr)

	refreshRepo.getUpdateErr = nil
	refreshRepo.entries[domain.AppConfigUpdateTimeKey] = domain.AppConfigEntry{Key: domain.AppConfigUpdateTimeKey, Value: "canonical", UpdatedAt: now}
	refreshRepo.listErr = errors.New("temporary list failure")
	now = now.Add(6 * time.Second)
	runtime, err = svc.SSORuntimeConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, time.Hour, runtime.SessionTTL)
	assert.ErrorIs(t, runtime.RefreshError, refreshRepo.listErr)
}

func TestSSOConfigInterruptedRefreshDoesNotDelayNextReader(t *testing.T) {
	for _, stage := range []string{"update_time", "list"} {
		for _, interruption := range []string{"cancel", "deadline"} {
			t.Run(stage+"/"+interruption, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					now := time.Now()
					repo := newAppConfigRepoStub(now, map[string]string{domain.AppConfigUpdateTimeKey: "v1", domain.AppConfigPublicBaseURL: "https://old.example.test"})
					svc := NewAppConfigService(repo, nil)
					_, err := svc.SSORuntimeConfig(t.Context())
					require.NoError(t, err)
					time.Sleep(DefaultAppConfigCacheCheckInterval)
					repo.entries[domain.AppConfigUpdateTimeKey] = domain.AppConfigEntry{Key: domain.AppConfigUpdateTimeKey, Value: "v2", UpdatedAt: time.Now()}
					repo.entries[domain.AppConfigPublicBaseURL] = domain.AppConfigEntry{Key: domain.AppConfigPublicBaseURL, Value: "https://new.example.test", UpdatedAt: time.Now()}
					ctx, cancel := context.WithTimeout(t.Context(), time.Second)
					defer cancel()
					repo.beforeRead = func(read string) {
						if read == stage {
							if interruption == "cancel" {
								cancel()
							}
							<-ctx.Done()
						}
					}
					_, err = svc.SSORuntimeConfig(ctx)
					require.Error(t, ctx.Err())
					require.ErrorIs(t, err, ctx.Err())
					repo.beforeRead = nil
					calls := repo.updateTimeCalls
					fresh, err := svc.SSORuntimeConfig(t.Context())
					require.NoError(t, err)
					require.NoError(t, fresh.RefreshError)
					require.Equal(t, calls+1, repo.updateTimeCalls)
					require.Equal(t, "https://new.example.test", fresh.PublicBaseURL)
				})
			})
		}
	}
}

type appConfigRepoStub struct {
	beforeRead      func(string)
	entries         map[string]domain.AppConfigEntry
	updateTimeCalls int
	listCalls       int
	getUpdateErr    error
	listErr         error
	updateErr       error
}

func newAppConfigRepoStub(now time.Time, values map[string]string) *appConfigRepoStub {
	entries := make(map[string]domain.AppConfigEntry)
	for _, key := range editableGeneralConfigKeys() {
		entries[key] = domain.AppConfigEntry{Key: key, Value: "", UpdatedAt: now}
	}
	for _, key := range editableSSOConfigKeys() {
		entries[key] = domain.AppConfigEntry{Key: key, Value: "", UpdatedAt: now}
	}

	for _, key := range editableOperationLogConfigKeys() {
		entries[key] = domain.AppConfigEntry{Key: key, Value: "", UpdatedAt: now}
	}
	for _, key := range editablePrivateMemoryConfigKeys() {
		entries[key] = domain.AppConfigEntry{Key: key, Value: "", UpdatedAt: now}
	}
	for _, key := range editableRecallFeedbackConfigKeys() {
		entries[key] = domain.AppConfigEntry{Key: key, Value: "", UpdatedAt: now}
	}
	for _, key := range editableTelemetryPricingConfigKeys() {
		entries[key] = domain.AppConfigEntry{Key: key, Value: "", UpdatedAt: now}
	}
	entries[domain.AppConfigUpdateTimeKey] = domain.AppConfigEntry{Key: domain.AppConfigUpdateTimeKey, Value: now.Format(time.RFC3339Nano), UpdatedAt: now}
	for key, value := range values {
		entries[key] = domain.AppConfigEntry{Key: key, Value: value, UpdatedAt: now}
	}
	return &appConfigRepoStub{entries: entries}
}

func (r *appConfigRepoStub) GetUpdateTime(ctx context.Context) (string, error) {
	r.updateTimeCalls++
	if r.beforeRead != nil {
		r.beforeRead("update_time")
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	if r.getUpdateErr != nil {
		return "", r.getUpdateErr
	}
	entry, ok := r.entries[domain.AppConfigUpdateTimeKey]
	if !ok {
		return "", errors.New("missing update_time")
	}
	return entry.Value, nil
}

func (r *appConfigRepoStub) SelectEntries(ctx context.Context, keys ...string) (map[string]domain.AppConfigEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.listErr != nil {
		return nil, r.listErr
	}
	result := make(map[string]domain.AppConfigEntry, len(keys))
	for _, key := range keys {
		if entry, ok := r.entries[key]; ok {
			result[key] = entry
		}
	}
	return result, nil
}

func (r *appConfigRepoStub) List(ctx context.Context) (map[string]domain.AppConfigEntry, error) {
	r.listCalls++
	if r.beforeRead != nil {
		r.beforeRead("list")
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if r.listErr != nil {
		return nil, r.listErr
	}
	copy := make(map[string]domain.AppConfigEntry, len(r.entries))
	for key, value := range r.entries {
		copy[key] = value
	}
	return copy, nil
}

func (r *appConfigRepoStub) UpdateValues(_ context.Context, values map[string]string, updateTime string, now time.Time, prepare ...settingscontract.PrepareConfigUpdate) (bool, error) {
	if r.updateErr != nil {
		return false, r.updateErr
	}
	before := cloneAppConfigEntries(r.entries)
	changed := false
	for key, value := range values {
		current := r.entries[key]
		if current.Value == value {
			continue
		}
		r.entries[key] = domain.AppConfigEntry{Key: key, Value: value, UpdatedAt: now}
		changed = true
	}
	if changed {
		r.entries[domain.AppConfigUpdateTimeKey] = domain.AppConfigEntry{Key: domain.AppConfigUpdateTimeKey, Value: updateTime, UpdatedAt: now}
	}
	if len(prepare) != 0 {
		if _, err := prepare[0](before, r.entries, changed); err != nil {
			r.entries = before
			return false, err
		}
	}
	return changed, nil
}

func appConfigItem(t *testing.T, settings *domain.SSOConfigSettings, key string) domain.SSOConfigItem {
	t.Helper()
	for _, item := range settings.Items {
		if item.Key == key {
			return item
		}
	}
	require.Failf(t, "missing app config item", "key %s not found", key)
	return domain.SSOConfigItem{}
}

func generalConfigItemForTest(settings *domain.GeneralConfigSettings, key string) domain.GeneralConfigItem {
	for _, item := range settings.Items {
		if item.Key == key {
			return item
		}
	}
	return domain.GeneralConfigItem{}
}

func operationLogConfigItemForTest(settings *domain.OperationLogConfigSettings, key string) domain.OperationLogConfigItem {
	for _, item := range settings.Items {
		if item.Key == key {
			return item
		}
	}
	return domain.OperationLogConfigItem{}
}

func recallFeedbackConfigItemForTest(settings *domain.RecallFeedbackConfigSettings, key string) domain.RecallFeedbackConfigItem {
	for _, item := range settings.Items {
		if item.Key == key {
			return item
		}
	}
	return domain.RecallFeedbackConfigItem{}
}

func telemetryPricingConfigItemForTest(settings *domain.TelemetryPricingConfigSettings, key string) domain.TelemetryPricingConfigItem {
	for _, item := range settings.Items {
		if item.Key == key {
			return item
		}
	}
	return domain.TelemetryPricingConfigItem{}
}

type configDiagnosticSink struct{ count int }

func (s *configDiagnosticSink) WriteLog(context.Context, observability.LogRecord) error {
	s.count++
	return nil
}

func TestAppConfigServiceOperationLogSettingsDiagnostics(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelDebug, slog.LevelInfo} {
		var console strings.Builder
		const sensitive = "synthetic-config-credential"
		root := observability.NewConsoleWithProtector(level, observability.NewCredentialProtector(sensitive), &console)
		sink := &configDiagnosticSink{}
		require.NoError(t, root.AttachSink(sink))
		key := domain.AppConfigOperationLogRetentionDays
		svc := NewAppConfigService(newAppConfigRepoStub(time.Now(), map[string]string{key: "21"}), nil)
		svc.decisionOptions.Logger = root
		_, err := svc.UpdateOperationLogSettings(context.Background(), map[string]string{key: "366"}, "control", "", "rejected")
		require.Error(t, err)
		_, err = svc.UpdateOperationLogSettings(context.Background(), map[string]string{key: "45"}, "control", "", "corrected-"+sensitive)
		require.NoError(t, err)
		require.Zero(t, sink.count)
		require.NotContains(t, console.String(), sensitive)
		if level == slog.LevelInfo {
			require.NotContains(t, console.String(), "control_config_update")
			continue
		}
		lines := strings.Split(strings.TrimSpace(console.String()), "\n")
		require.Len(t, lines, 2)
		for i, line := range lines {
			var event map[string]any
			require.NoError(t, json.Unmarshal([]byte(line), &event))
			require.Equal(t, "control_config_update", event["msg"])
			require.Equal(t, []string{"failed", "success"}[i], event["outcome"])
			require.Equal(t, map[string]any{key: []string{"366", "45"}[i]}, event["supplied"])
			if i == 0 {
				require.NotEmpty(t, event["cause"])
			} else {
				require.Equal(t, map[string]any{key: "21"}, event["previous"])
				settings, ok := event["effective"].(map[string]any)
				require.True(t, ok)
				runtime, ok := settings["effective"].(map[string]any)
				require.True(t, ok)
				require.Equal(t, float64(45), runtime["retention_days"])
			}
		}
	}
}

func TestAppConfigServiceOperationLogSettingsRejectedDiagnostics(t *testing.T) {
	var console strings.Builder
	svc := NewAppConfigService(newAppConfigRepoStub(time.Now(), nil), nil)
	svc.decisionOptions.Logger = observability.NewConsoleWithProtector(slog.LevelDebug, observability.NewCredentialProtector(), &console)
	for _, key := range []string{domain.AppConfigControlPublicBaseURL, domain.AppConfigSCIMPublicBaseURL, domain.AppConfigPublicBaseURL} {
		console.Reset()
		_, err := svc.UpdateSSOSettings(context.Background(), map[string]string{key: "https://fixture:unregistered-value@example.org"}, "control", "", "rejected")
		require.ErrorIs(t, err, ErrInvalidAppConfig)
		require.False(t, strings.Contains(console.String(), "unregistered-value"))
		var event map[string]any
		require.NoError(t, json.Unmarshal([]byte(console.String()), &event))
		require.Equal(t, "failed", event["outcome"])
		require.NotEmpty(t, event["cause"])
		require.Equal(t, map[string]any{key: "[REDACTED]"}, event["supplied"])
	}
}
