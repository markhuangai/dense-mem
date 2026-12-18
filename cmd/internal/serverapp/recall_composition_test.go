package serverapp

import (
	"context"
	"github.com/markhuangai/dense-mem/internal/assessor"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

func TestEvalProfileComposition(t *testing.T) {
	normal := recallApplicationDependencies{}.recallDependencies()
	require.Empty(t, normal.EvaluationProfile)
	require.False(t, normal.ExpansionEnabled)
	control := recallApplicationDependencies{EvaluationProfile: "e", ExpansionEnabled: true}.recallDependencies()
	require.True(t, control.ExpansionEnabled)
	require.False(t, control.EvaluationProfile.Relax() || control.EvaluationProfile.Refine() || control.EvaluationProfile.Overlap())
}

func TestRecallHopStartupComposition(t *testing.T) {
	cfg := config.Config{AIVerifierModel: "verifier", AIVerifierTimeoutSeconds: 23}
	limits := assessor.SemanticAssessmentLimits{Tokenizer: "o200k_base", MaxInputTokens: 12000, MaxOutputTokens: 512, ProviderTemperatureDisabled: true}
	absent := recallHopConfig(cfg, nil, limits, nil, nil)
	require.Nil(t, absent.ReadEnabled)
	require.Nil(t, absent.EvaluationExpected)
	require.False(t, absent.Decision.Configured)
	require.Equal(t, "verifier", absent.Model)
	expected := true
	cfg.RecallEvaluationHopExpected = &expected
	cfg.AIRememberModel = "remember"
	cfg.Decision = config.DecisionProviderConfig{Provider: "openai", Model: "decision", APIURL: "http://127.0.0.1:1/v1", APIKey: "synthetic-startup-test", TimeoutSeconds: 2, MaxConcurrency: 1, MaxInputTokens: 30000, MaxQuestionInputTokens: 15000}
	actual := (recallApplicationDependencies{Hop: recallHopConfig(cfg, nil, limits, nil, func(context.Context) (bool, error) { return false, nil })}).recallDependencies()
	enabled, err := actual.Hop.ReadEnabled(t.Context())
	require.NoError(t, err)
	require.False(t, enabled)
	require.Equal(t, &expected, actual.Hop.EvaluationExpected)
	require.False(t, actual.ExpansionEnabled)
	require.Equal(t, "remember", actual.Hop.Model)
	require.Equal(t, 23*time.Second, actual.Hop.Timeout)
	require.Equal(t, "o200k_base", actual.Hop.Tokenizer)
	require.Equal(t, 12000, actual.Hop.MaxInputTokens)
	require.Equal(t, 512, actual.Hop.MaxOutputTokens)
	require.True(t, actual.Hop.DisableTemperature)
	require.True(t, actual.Hop.Decision.Configured)
	require.Equal(t, "decision", actual.Hop.Decision.Model)
}
