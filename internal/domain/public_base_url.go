package domain

import (
	"fmt"
	"net"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// publicBasePathPattern admits only unreserved path segments, whose decoded
// and escaped forms are identical, so the consent cookie Path, the consent
// redirect, and the portal route all see the same bytes.
var publicBasePathPattern = regexp.MustCompile(`^(?:/[A-Za-z0-9._~-]+)*/?$`)

// NormalizePublicBaseURL validates the public SSO and MCP address and returns its canonical issuer representation.
func NormalizePublicBaseURL(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if len(raw) > 2048 || raw != strings.TrimSpace(raw) {
		return "", fmt.Errorf("PUBLIC_BASE_URL must be a bounded exact URL")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.Hostname() == "" || parsed.User != nil || strings.ContainsAny(raw, "?#") || parsed.Opaque != "" {
		return "", fmt.Errorf("PUBLIC_BASE_URL must be an absolute URL without credentials, query, or fragment")
	}
	if parsed.Scheme != "https" && !(parsed.Scheme == "http" && publicBaseLoopbackHost(parsed.Hostname())) {
		return "", fmt.Errorf("PUBLIC_BASE_URL must use https except for loopback http")
	}
	if strings.HasSuffix(parsed.Host, ":") {
		return "", fmt.Errorf("PUBLIC_BASE_URL has an invalid port")
	}
	if port := parsed.Port(); port != "" {
		value, err := strconv.ParseUint(port, 10, 16)
		if err != nil || value == 0 {
			return "", fmt.Errorf("PUBLIC_BASE_URL has an invalid port")
		}
	}
	basePath := strings.TrimSuffix(parsed.Path, "/")
	if parsed.RawPath != "" || !publicBasePathPattern.MatchString(parsed.Path) || (parsed.Path != "" && parsed.Path != "/" && path.Clean(parsed.Path) != basePath) {
		return "", fmt.Errorf("PUBLIC_BASE_URL path must be canonical, and segments may contain only letters, digits, '.', '_', '~' and '-'")
	}
	parsed.Path = basePath
	return parsed.String(), nil
}

func publicBaseLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
