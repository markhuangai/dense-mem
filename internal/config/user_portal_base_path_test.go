package config

import (
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestUserPortalBasePathValidation(t *testing.T) {
	for _, value := range []string{"", "/", "/lab", "/lab/knowledge-1.2_~"} {
		require.NoError(t, validateUserPortalBasePath(value), value)
	}
	for _, value := range []string{"lab", "//evil", "/lab/", "/lab//ui", "/.", "/lab/..", "/lab?x=1", "/lab#fragment", "/lab%2fui", "/lab\\ui", " /lab", "/lab\n"} {
		require.Error(t, validateUserPortalBasePath(value), value)
	}
}

func TestLoadUserPortalBasePath(t *testing.T) {
	for _, value := range []string{"", "/", "/lab", "/" + strings.Repeat("a", 1023)} {
		t.Run("valid_"+value[:min(len(value), 12)], func(t *testing.T) {
			clearEnv()
			setRequiredEnv()
			t.Setenv("USER_PORTAL_BASE_PATH", value)
			cfg, err := Load()
			require.NoError(t, err)
			want := value
			if want == "/" {
				want = ""
			}
			require.Equal(t, want, cfg.UserPortalBasePath)
		})
	}
	for _, value := range []string{"/" + strings.Repeat("a", 1024), "/lab/", "//evil", "/lab%2Fui", "/lab?x=1"} {
		t.Run("invalid_"+value[:min(len(value), 12)], func(t *testing.T) {
			clearEnv()
			setRequiredEnv()
			t.Setenv("USER_PORTAL_BASE_PATH", value)
			_, err := Load()
			var validation *ValidationError
			require.ErrorAs(t, err, &validation)
			require.Equal(t, "USER_PORTAL_BASE_PATH", validation.Field)
		})
	}
}
