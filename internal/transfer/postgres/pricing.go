package postgres

import (
	"context"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/transfer"
)

func (r *store) priceRebuild(ctx context.Context, model string, tokens int64) (*float64, string, string, error) {
	if r.settings == nil {
		return nil, "", "", transfer.ErrBlocked
	}
	settings, err := r.settings.GetTelemetryPricingSettings(ctx)
	if err != nil {
		return nil, "", "", err
	}
	if settings == nil {
		return nil, "", "", transfer.ErrBlocked
	}
	for _, item := range settings.Items {
		if item.ValidationError != "" && (item.Key == domain.AppConfigTelemetryCostEmbeddingInputUSDPerMillionTokens || item.Key == domain.AppConfigTelemetryCostModelPricesJSON) {
			return nil, "", "", transfer.ErrBlocked
		}
	}
	cost, reason, err := transfer.EstimateEmbeddingCostUSD(model, tokens, settings.Effective)
	if err != nil {
		return nil, "", "", err
	}
	currency := ""
	if cost != nil {
		currency = "USD"
	}
	return cost, currency, reason, nil
}

func sameEstimatedCost(a, b *float64) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func (r *store) priceReview(ctx context.Context, review *transfer.RebuildReview) error {
	var err error
	review.EstimatedCost, review.CostCurrency, review.UnpricedReason, err = r.priceRebuild(ctx, review.Contract.Model, review.InputTokens)
	review.TokenEstimateMethod = transfer.EmbeddingTokenEstimateMethod
	return err
}

func (r *store) checkReviewPricing(ctx context.Context, review transfer.RebuildReview) error {
	current := review
	if err := r.priceReview(ctx, &current); err != nil {
		return err
	}
	if !sameEstimatedCost(current.EstimatedCost, review.EstimatedCost) || current.CostCurrency != review.CostCurrency || current.UnpricedReason != review.UnpricedReason || current.TokenEstimateMethod != review.TokenEstimateMethod {
		return transfer.ErrStale
	}
	return nil
}
