package serverapp

import (
	"context"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	settingscontract "github.com/markhuangai/dense-mem/internal/settings/contract"
	"github.com/stretchr/testify/require"
	"testing"
)

type generationCacheRepo struct {
	settingscontract.AppConfigRepository
}

func (generationCacheRepo) SelectEntries(context.Context, ...string) (map[string]domain.AppConfigEntry, error) {
	return map[string]domain.AppConfigEntry{domain.AppConfigPromptCacheEnabled: {Value: "true"}, domain.AppConfigUpdateTimeKey: {Value: "fixture"}}, nil
}

func TestPromptCacheGenerationOnlyComposition(t *testing.T) {
	cfg := config.Config{AIVerifierAPIURL: "https://api.openai.com/v1", AIRememberModel: "gpt-5.6"}
	svc := buildDecisionConfigurationApplication(generationCacheRepo{}, nil, cfg, nil)
	view, err := svc.GetPromptCacheSettings(t.Context())
	require.NoError(t, err)
	require.True(t, view.GenerationSupported)
	require.False(t, view.DecisionSupported)
	ctx := modelprovider.FreezePromptCache(t.Context(), svc)
	require.True(t, modelprovider.CachePolicy(ctx).Enabled)
}
