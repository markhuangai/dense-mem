package transfer

import (
	"math"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
)

const EmbeddingTokenEstimateMethod = "cl100k_base"

const RebuildDisclosure = "Approval sends the listed current Evidence and Topic search documents, including private memory and heading-prefixed passages, to B's configured embedding provider. Different vectors can change retrieval scores and ranking; accepted Evidence, provenance and Topic organization stay intact. Declining starts no provider calls and keeps the import waiting. Cancellation stops future batches but cannot undo an in-flight request. Cancellation cannot recall disclosed text or reverse charges already incurred. Token counts and configured USD rates are estimates; provider billing and retention terms can differ."

func EstimateEmbeddingInputTokens(text string) (int64, error) {
	tokens, err := modelprovider.CountTokens(text, EmbeddingTokenEstimateMethod)
	return int64(tokens), err
}

func EstimateEmbeddingCostUSD(model string, inputTokens int64, config domain.TelemetryPricingRuntimeConfig) (*float64, string, error) {
	if model == "" || inputTokens < 0 {
		return nil, "", ErrIntegrity
	}
	pricing := observability.AIPricing{EmbeddingModel: model, EmbeddingInputUSDPerMillionTokens: config.EmbeddingInputUSDPerMillionTokens}
	for _, price := range config.ModelPrices {
		pricing.ModelPrices = append(pricing.ModelPrices, observability.AIModelPrice{Component: price.Component, Model: price.Model, InputUSDPerMillionTokens: price.InputUSDPerMillionTokens, OutputUSDPerMillionTokens: price.OutputUSDPerMillionTokens})
	}
	cost, known := observability.EstimateAIOperationCostUSD(observability.AIComponentEmbedding, observability.AIOperationUsage{Model: model, InputTokens: inputTokens}, pricing)
	if !known {
		return nil, "No embedding input price is configured on B for this model.", nil
	}
	if math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 {
		return nil, "", ErrIntegrity
	}
	return &cost, "", nil
}
