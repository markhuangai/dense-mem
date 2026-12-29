package access

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/markhuangai/dense-mem/internal/domain"
)

func (s *SSOService) UpdateProvider(ctx context.Context, provider domain.SSOProvider) (*domain.SSOProvider, error) {
	return s.UpdateProviderConfig(ctx, provider, provider.EntitlementLookup == nil)
}

func (s *SSOService) UpdateProviderConfig(ctx context.Context, provider domain.SSOProvider, preserveLookup bool) (result *domain.SSOProvider, resultErr error) {
	if s == nil || s.repo == nil {
		return nil, fmt.Errorf("sso provider repository is unavailable")
	}
	defer func() {
		logged := provider
		if result != nil {
			logged = *result
		}
		s.logSSOProviderChange(ctx, logged, "update", resultErr)
	}()
	if provider.ID == uuid.Nil {
		err := fmt.Errorf("sso provider ID is required")
		s.debugSSOProviderFailure("sso update provider validation failed", err, &provider)
		return nil, err
	}
	if preserveLookup {
		stored, err := s.repo.GetProvider(ctx, provider.ID)
		if err != nil {
			return nil, err
		}
		if stored != nil {
			provider.EntitlementLookup = stored.EntitlementLookup
		}
	}
	if err := normalizeSSOProviderForWrite(&provider); err != nil {
		s.debugSSOProviderFailure("sso update provider validation failed", err, &provider)
		return nil, err
	}
	err := s.repo.UpdateProviderSettings(ctx, &provider, preserveLookup)
	if err != nil {
		s.debugSSOProviderFailure("sso update provider query failed", err, &provider)
		return nil, err
	}
	updated, err := s.repo.GetProvider(ctx, provider.ID)
	if err != nil {
		s.debugSSOProviderFailure("sso update provider reload failed", err, &provider)
		return nil, err
	}
	updated.InvalidatedEntitlements = provider.InvalidatedEntitlements
	return updated, nil
}
