package settings

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
)

func TestDecisionPreferencesDefaultAndPartialUpdates(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	repo := newAppConfigRepoStub(now, nil)
	svc := NewAppConfigServiceWithDecisions(repo, nil, DecisionSettingsOptions{Provider: domain.DecisionProviderStatus{Configured: true, Provider: "openai", Model: "gpt-6-luna", MaxInputTokens: 32000, MaxQuestionInputTokens: 32000}})
	svc.now = func() time.Time { return now }
	initial, err := svc.GetDecisionSettings(ctx)
	require.NoError(t, err)
	require.Equal(t, domain.DecisionTasks{
		Deduplication:       true,
		SecurityReview:      true,
		ConflictReview:      true,
		RecallReranking:     true,
		EvidenceEquivalence: true,
	}, initial.Effective.Effective)
	for _, item := range initial.Items {
		require.Equal(t, "default", item.Source)
		require.Empty(t, item.Value)
	}
	now = now.Add(time.Second)
	updated, err := svc.UpdateDecisionSettings(ctx, map[string]string{domain.AppConfigDecisionSecurity: "false"}, "control", "", "correlation")
	require.NoError(t, err)
	require.False(t, updated.Effective.Effective.SecurityReview)
	require.True(t, updated.Effective.Effective.Deduplication)
	require.True(t, initial.Effective.Effective.SecurityReview, "running operations retain their snapshot")
	_, exists := repo.entries[domain.AppConfigDecisionDeduplication]
	require.False(t, exists, "save must not persist unsupplied defaults")
	restarted := NewAppConfigServiceWithDecisions(repo, nil, DecisionSettingsOptions{Provider: domain.DecisionProviderStatus{Configured: true, Provider: "typesafe", Model: "jev-1.14.0", MaxInputTokens: 64000, MaxQuestionInputTokens: 32000}})
	snapshot, err := restarted.DecisionRuntimeConfig(ctx)
	require.NoError(t, err)
	require.False(t, snapshot.Effective.SecurityReview)
	require.True(t, snapshot.Overrides.SecurityReview)
	require.True(t, snapshot.Effective.EvidenceEquivalence)
	updated, err = restarted.UpdateDecisionSettings(ctx, map[string]string{domain.AppConfigDecisionEvidenceEquivalence: "false"}, "control", "", "")
	require.NoError(t, err)
	require.False(t, updated.Effective.Effective.EvidenceEquivalence)
	require.True(t, updated.Effective.Overrides.EvidenceEquivalence)
	require.True(t, updated.Effective.Effective.RecallReranking)
	require.False(t, updated.Effective.Effective.SecurityReview)
	disabled, err := NewAppConfigService(repo, nil).DecisionRuntimeConfig(ctx)
	require.NoError(t, err)
	require.Equal(t, domain.DecisionTasks{}, disabled.Effective)
	require.True(t, disabled.Preferences.Deduplication)
	require.False(t, disabled.Preferences.SecurityReview)
}

func TestDecisionSettingsRetainStaleOverridesAndLogCause(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	var logs bytes.Buffer
	repo := newAppConfigRepoStub(now, map[string]string{domain.AppConfigDecisionDeduplication: "false"})
	logger := observability.NewWithHandler(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc := NewAppConfigServiceWithDecisions(repo, nil, DecisionSettingsOptions{Provider: domain.DecisionProviderStatus{Configured: true, Provider: "openai", MaxInputTokens: 32000, MaxQuestionInputTokens: 32000}, Logger: logger})
	svc.now = func() time.Time { return now }
	valid, err := svc.DecisionRuntimeConfig(ctx)
	require.NoError(t, err)
	repo.getUpdateErr = errors.New("settings database unavailable")
	now = now.Add(6 * time.Second)
	stale, err := svc.DecisionRuntimeConfig(ctx)
	require.NoError(t, err)
	require.True(t, stale.Stale)
	require.False(t, stale.Effective.Deduplication)
	require.Equal(t, valid.Revision, stale.Revision)
	require.Equal(t, valid.LastVerifiedAt, stale.LastVerifiedAt)
	require.Contains(t, logs.String(), "decision.settings.stale")
	require.Contains(t, logs.String(), "settings database unavailable")
	_, err = svc.UpdateDecisionSettings(ctx, map[string]string{domain.AppConfigDecisionSecurity: "false"}, "control", "", "")
	require.ErrorContains(t, err, "stale")
	fresh := NewAppConfigServiceWithDecisions(repo, nil, DecisionSettingsOptions{Provider: domain.DecisionProviderStatus{Configured: true, Provider: "openai", MaxInputTokens: 32000, MaxQuestionInputTokens: 32000}, Logger: logger})
	_, err = fresh.DecisionRuntimeConfig(ctx)
	require.Error(t, err)
	require.Contains(t, logs.String(), "no_valid_snapshot")
	repo.getUpdateErr = nil
	now = now.Add(6 * time.Second)
	recovered, err := svc.DecisionRuntimeConfig(ctx)
	require.NoError(t, err)
	require.False(t, recovered.Stale)
	require.False(t, recovered.Effective.Deduplication)
	repo.entries[domain.AppConfigDecisionDeduplication] = domain.AppConfigEntry{Key: domain.AppConfigDecisionDeduplication, Value: "invalid"}
	repo.entries[domain.AppConfigUpdateTimeKey] = domain.AppConfigEntry{Value: "invalid-revision"}
	now = now.Add(6 * time.Second)
	retained, err := svc.DecisionRuntimeConfig(ctx)
	require.NoError(t, err)
	require.True(t, retained.Stale)
	require.Equal(t, recovered.Revision, retained.Revision)
	require.False(t, retained.Preferences.Deduplication)
}

func TestDecisionBudgetOverridesAndProviderSwitch(t *testing.T) {
	ctx := context.Background()
	var logs bytes.Buffer
	logger := observability.NewWithHandler(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	repo := newAppConfigRepoStub(time.Now(), nil)
	openAI := domain.DecisionProviderStatus{Configured: true, Provider: "openai", Model: "decision-model", MaxInputTokens: 32000, MaxQuestionInputTokens: 32000}
	svc := NewAppConfigServiceWithDecisions(repo, nil, DecisionSettingsOptions{Provider: openAI, QuestionInputInheritsRequest: true, Logger: logger})
	initial, err := svc.GetDecisionSettings(ctx)
	require.NoError(t, err)
	require.Len(t, initial.Items, 7)
	require.Equal(t, "default", initial.Items[5].Source)
	require.Equal(t, "32000", initial.Items[5].EffectiveValue)
	updated, err := svc.UpdateDecisionSettings(ctx, map[string]string{domain.AppConfigDecisionMaxInputTokens: "922000"}, "control", "", "budget-change")
	require.NoError(t, err)
	require.Equal(t, 922000, updated.Effective.Provider.MaxInputTokens)
	require.Equal(t, 922000, updated.Effective.Provider.MaxQuestionInputTokens)
	require.Equal(t, "override", updated.Items[5].Source)
	typeSafe := domain.DecisionProviderStatus{Configured: true, Provider: "typesafe", Model: "jev", MaxInputTokens: 64000, MaxQuestionInputTokens: 32000}
	switched := NewAppConfigServiceWithDecisions(repo, nil, DecisionSettingsOptions{Provider: typeSafe, Logger: logger})
	invalid, err := switched.GetDecisionSettings(ctx)
	require.NoError(t, err)
	require.Contains(t, invalid.Effective.ConfigurationError, "TypeSafe")
	require.NotEmpty(t, invalid.Items[5].ValidationError)
	require.Contains(t, logs.String(), "decision.configuration.invalid")
	require.Contains(t, logs.String(), "exceeds_provider_ceiling")
	_, err = switched.UpdateDecisionSettings(ctx, map[string]string{domain.AppConfigDecisionMaxInputTokens: "65000"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)
	cleared, err := switched.UpdateDecisionSettings(ctx, map[string]string{domain.AppConfigDecisionMaxInputTokens: ""}, "control", "", "")
	require.NoError(t, err)
	require.Empty(t, cleared.Effective.ConfigurationError)
	require.Equal(t, "default", cleared.Items[5].Source)
	require.Equal(t, 64000, cleared.Effective.Provider.MaxInputTokens)
	_, err = switched.UpdateDecisionSettings(ctx, map[string]string{domain.AppConfigDecisionMaxInputTokens: "64000", domain.AppConfigDecisionMaxQuestionInputTokens: "64001"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)
	unconfigured := NewAppConfigService(newAppConfigRepoStub(time.Now(), nil), nil)
	_, err = unconfigured.UpdateDecisionSettings(ctx, map[string]string{domain.AppConfigDecisionMaxInputTokens: "100", domain.AppConfigDecisionMaxQuestionInputTokens: "101"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)
	_, err = unconfigured.UpdateDecisionSettings(ctx, map[string]string{domain.AppConfigDecisionMaxQuestionInputTokens: "101"}, "control", "", "")
	require.ErrorIs(t, err, ErrInvalidAppConfig)
}

func TestDecisionRequestOverrideRespectsQuestionLimitOrigin(t *testing.T) {
	for _, vendor := range []string{"openai", "gemini"} {
		for _, tc := range []struct {
			name      string
			inherited bool
			want      int
		}{
			{name: "inherited", inherited: true, want: 64000},
			{name: "explicit equal", want: 32000},
		} {
			t.Run(vendor+"/"+tc.name, func(t *testing.T) {
				ctx := context.Background()
				repo := newAppConfigRepoStub(time.Now(), nil)
				provider := domain.DecisionProviderStatus{Configured: true, Provider: vendor, MaxInputTokens: 32000, MaxQuestionInputTokens: 32000}
				svc := NewAppConfigServiceWithDecisions(repo, nil, DecisionSettingsOptions{Provider: provider, QuestionInputInheritsRequest: tc.inherited})
				updated, err := svc.UpdateDecisionSettings(ctx, map[string]string{domain.AppConfigDecisionMaxInputTokens: "64000"}, "control", "", "")
				require.NoError(t, err)
				require.Equal(t, 64000, updated.Effective.Provider.MaxInputTokens)
				require.Equal(t, tc.want, updated.Effective.Provider.MaxQuestionInputTokens)
				updated, err = svc.UpdateDecisionSettings(ctx, map[string]string{domain.AppConfigDecisionMaxQuestionInputTokens: "48000"}, "control", "", "")
				require.NoError(t, err)
				require.Equal(t, 48000, updated.Effective.Provider.MaxQuestionInputTokens)
				updated, err = svc.UpdateDecisionSettings(ctx, map[string]string{domain.AppConfigDecisionMaxQuestionInputTokens: ""}, "control", "", "")
				require.NoError(t, err)
				require.Equal(t, tc.want, updated.Effective.Provider.MaxQuestionInputTokens)
				updated, err = svc.UpdateDecisionSettings(ctx, map[string]string{domain.AppConfigDecisionMaxInputTokens: "16000"}, "control", "", "")
				if tc.inherited {
					require.NoError(t, err)
					require.Equal(t, 16000, updated.Effective.Provider.MaxQuestionInputTokens)
				} else {
					require.ErrorIs(t, err, ErrInvalidAppConfig)
				}
			})
		}
	}
}

func TestDecisionSettingsRejectNonBooleanAndUnknownValues(t *testing.T) {
	for _, values := range []map[string]string{nil, {"AI_DECISION_WORKLOADS": "all"}, {"update_time": "forged"}, {domain.AppConfigDecisionSecurity: ""}, {domain.AppConfigDecisionSecurity: "1"}, {domain.AppConfigDecisionSecurity: "TRUE"}, {domain.AppConfigDecisionSecurity: " false "}} {
		_, err := NewAppConfigService(newAppConfigRepoStub(time.Now(), nil), nil).UpdateDecisionSettings(context.Background(), values, "control", "", "")
		require.ErrorIs(t, err, ErrInvalidAppConfig)
	}
}

func TestDecisionMicrosoftOverrides(t *testing.T) {
	opts := DecisionSettingsOptions{Provider: domain.DecisionProviderStatus{Configured: true, Provider: "microsoft", MaxInputTokens: 64000, MaxQuestionInputTokens: 32000}}
	for _, limit := range []string{"32769", "32768", ""} {
		s, err := decisionSettingsFromEntries(map[string]domain.AppConfigEntry{domain.AppConfigDecisionMaxQuestionInputTokens: {Value: limit}}, opts)
		require.NoError(t, err)
		require.Equal(t, limit == "32769", s.Items[6].ValidationError != "")
		require.Empty(t, s.Items[5].ValidationError)
		require.Equal(t, limit == "32769", s.Effective.ConfigurationError != "")
	}
}
