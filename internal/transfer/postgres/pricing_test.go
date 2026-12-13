package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"github.com/stretchr/testify/require"
)

type failedTransferPricingSettings struct {
	transferTeamSettings
	failure error
}

func (s failedTransferPricingSettings) GetTelemetryPricingSettings(context.Context) (*domain.TelemetryPricingConfigSettings, error) {
	return nil, s.failure
}

func TestTeamTransferPricingRequiresSettingsAndPreservesReadErrors(t *testing.T) {
	repository := &store{}
	cost, currency, reason, err := repository.priceRebuild(t.Context(), "embedding-model", 1000)
	require.ErrorIs(t, err, transfer.ErrBlocked)
	require.Nil(t, cost)
	require.Empty(t, currency)
	require.Empty(t, reason)
	failure := errors.New("pricing configuration unavailable")
	repository.settings = failedTransferPricingSettings{failure: failure}
	cost, currency, reason, err = repository.priceRebuild(t.Context(), "embedding-model", 1000)
	require.ErrorIs(t, err, failure)
	require.Nil(t, cost)
	require.Empty(t, currency)
	require.Empty(t, reason)
}
