package transfer

import (
	"math"
	"testing"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestTeamTransferEmbeddingEstimateUsesModelRateThenFallback(t *testing.T) {
	fallback, modelRate, other := 0.4, 0.1, 9.0
	config := domain.TelemetryPricingRuntimeConfig{EmbeddingInputUSDPerMillionTokens: &fallback, ModelPrices: []domain.TelemetryModelPrice{{Component: "verifier", Model: "target", InputUSDPerMillionTokens: &other}, {Component: "embedding", Model: "other", InputUSDPerMillionTokens: &other}, {Component: "embedding", Model: "target", InputUSDPerMillionTokens: &modelRate}}}
	cost, reason, err := EstimateEmbeddingCostUSD("target", 12500, config)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.NotNil(t, cost)
	require.InDelta(t, 0.00125, *cost, 1e-12)
	cost, reason, err = EstimateEmbeddingCostUSD("fallback-model", 12500, config)
	require.NoError(t, err)
	require.Empty(t, reason)
	require.NotNil(t, cost)
	require.InDelta(t, 0.005, *cost, 1e-12)
	cost, reason, err = EstimateEmbeddingCostUSD("target", 12500, domain.TelemetryPricingRuntimeConfig{})
	require.NoError(t, err)
	require.Nil(t, cost)
	require.NotEmpty(t, reason)
	zero := 0.0
	cost, reason, err = EstimateEmbeddingCostUSD("target", 12500, domain.TelemetryPricingRuntimeConfig{EmbeddingInputUSDPerMillionTokens: &zero})
	require.NoError(t, err)
	require.NotNil(t, cost)
	require.Zero(t, *cost)
	require.Empty(t, reason)
	_, _, err = EstimateEmbeddingCostUSD("target", -1, config)
	require.ErrorIs(t, err, ErrIntegrity)
	invalid := math.NaN()
	_, _, err = EstimateEmbeddingCostUSD("target", 12500, domain.TelemetryPricingRuntimeConfig{EmbeddingInputUSDPerMillionTokens: &invalid})
	require.ErrorIs(t, err, ErrIntegrity)
}
