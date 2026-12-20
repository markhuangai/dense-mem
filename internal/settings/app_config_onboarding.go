package settings

import (
	"context"
	"fmt"

	"github.com/markhuangai/dense-mem/internal/service/access"
)

func (s *AppConfigServiceImpl) ReadOnboardingSettings(ctx context.Context) (access.OnboardingSettings, error) {
	cache, err := s.loadCache(ctx, true)
	if err != nil {
		return access.OnboardingSettings{}, err
	}
	if cache.refreshErr != nil {
		return access.OnboardingSettings{}, fmt.Errorf("verify onboarding settings: %w", cache.refreshErr)
	}
	return access.OnboardingSettings{PublicBaseURL: cache.sso.PublicBaseURL, VerifiedAt: cache.verifiedAt}, nil
}
