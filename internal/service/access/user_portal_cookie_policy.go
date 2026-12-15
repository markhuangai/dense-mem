package access

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// UserPortalCookiePolicy isolates public mounts without trusting browser paths.
type UserPortalCookiePolicy struct {
	SSOSessionName string
	SSOCSRFName    string
	SessionName    string
	CSRFName       string
	SSOPath        string
	SessionPath    string
}

func NewUserPortalCookiePolicy(basePath string) UserPortalCookiePolicy {
	basePath = strings.TrimSuffix(basePath, "/")
	suffix := ""
	if basePath != "" {
		sum := sha256.Sum256([]byte(basePath))
		suffix = "_" + hex.EncodeToString(sum[:6])
	}
	ssoPath := basePath
	if ssoPath == "" {
		ssoPath = "/"
	}
	return UserPortalCookiePolicy{
		SSOSessionName: SSOSessionCookieName + suffix, SSOCSRFName: SSOCSRFCookieName + suffix,
		SessionName: UserPortalSessionCookieName + suffix, CSRFName: UserPortalCSRFCookieName + suffix,
		SSOPath: ssoPath, SessionPath: basePath + "/ui",
	}
}

func IsUserPortalSessionCookieName(name string) bool {
	for _, base := range []string{SSOSessionCookieName, UserPortalSessionCookieName} {
		if name == base {
			return true
		}
		suffix, ok := strings.CutPrefix(name, base+"_")
		if ok && len(suffix) == 12 {
			if _, err := hex.DecodeString(suffix); err == nil {
				return true
			}
		}
	}
	return false
}
