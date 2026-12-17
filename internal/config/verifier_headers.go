package config

import (
	"maps"
	"strings"
)

func (in inputs) loadAIVerifierHeaders(cfg *Config, explicitEndpoint bool) error {
	const field = "AI_VERIFIER_HEADERS_FILE"
	cfg.AIVerifierHeadersFile = in.get(field)
	if cfg.AIVerifierHeadersFile == "" {
		return nil
	}
	if !explicitEndpoint {
		return &ValidationError{Field: field, Message: "requires an explicit AI_VERIFIER_API_URL"}
	}
	headers, err := readHTTPHeaders(cfg.AIVerifierHeadersFile, field, true)
	if err != nil {
		return err
	}
	for name := range headers {
		switch name {
		case "Authorization", "Cookie", "Cookie2", "Set-Cookie", "Proxy-Authorization", "Proxy-Authenticate", "Www-Authenticate", "Keep-Alive", "Te", "Trailer", "Upgrade", "Expect", "Forwarded", "Via", "User-Agent", "X-Original-Url", "X-Rewrite-Url", "X-Http-Method-Override", "X-Http-Method", "X-Method-Override":
			return &ValidationError{Field: field, Message: "contains a reserved HTTP header"}
		}
		if strings.HasPrefix(name, "Proxy-") || strings.HasPrefix(name, "X-Forwarded-") {
			return &ValidationError{Field: field, Message: "contains a reserved HTTP header"}
		}
	}
	cfg.AIVerifierHeaders = headers
	return nil
}

// GetAIVerifierHeaders returns a detached snapshot of startup gateway credentials.
func (c *Config) GetAIVerifierHeaders() map[string]string {
	return maps.Clone(c.AIVerifierHeaders)
}
