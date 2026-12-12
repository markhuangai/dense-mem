package settings

import "github.com/markhuangai/dense-mem/internal/domain"

func editableSSOConfigKeys() []string {
	return []string{
		domain.AppConfigPublicBaseURL,
		domain.AppConfigSCIMPublicBaseURL,
		domain.AppConfigControlPublicBaseURL,
		domain.AppConfigSSOEntitlementCacheTTLSeconds,
		domain.AppConfigSSOSessionTTLSeconds,
		domain.AppConfigSSOStateTTLSeconds,
		domain.AppConfigSSOHTTPTimeoutSeconds,
		domain.AppConfigSSOCookieSecure,
	}
}
