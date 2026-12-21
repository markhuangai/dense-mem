package settings

import (
	"errors"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/stretchr/testify/require"
)

func TestReadOnboardingSettingsWillNotProjectStaleBase(t *testing.T) {
	r := newAppConfigRepoStub(time.Now(), map[string]string{domain.AppConfigPublicBaseURL: "https://example.test/lab"})
	s := NewAppConfigService(r, nil)
	good, err := s.ReadOnboardingSettings(t.Context())
	require.NoError(t, err)
	require.Equal(t, "https://example.test/lab", good.PublicBaseURL)
	require.False(t, good.VerifiedAt.IsZero())
	r.getUpdateErr = errors.New("fixture configuration read unavailable")
	bad, err := s.ReadOnboardingSettings(t.Context())
	require.ErrorContains(t, err, "verify onboarding settings")
	require.Empty(t, bad.PublicBaseURL)
	require.True(t, bad.VerifiedAt.IsZero())
	r.getUpdateErr = nil
	again, err := s.ReadOnboardingSettings(t.Context())
	require.NoError(t, err)
	require.Equal(t, good.PublicBaseURL, again.PublicBaseURL)
}
