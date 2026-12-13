package config

import (
	"errors"
	"net/url"
	"os"
	"regexp"
	"strings"
)

var zitadelAliasPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

type ZITADELServiceCredential struct {
	Issuer       string
	ClientID     string
	ClientSecret string
}

func ZITADELServiceCredentialFor(alias string) (ZITADELServiceCredential, error) {
	if !zitadelAliasPattern.MatchString(alias) {
		return ZITADELServiceCredential{}, errors.New("invalid ZITADEL credential alias")
	}
	prefix := "DENSE_MEM_ZITADEL_" + alias
	c := ZITADELServiceCredential{Issuer: strings.TrimSpace(os.Getenv(prefix + "_ISSUER")), ClientID: strings.TrimSpace(os.Getenv(prefix + "_CLIENT_ID")), ClientSecret: os.Getenv(prefix + "_CLIENT_SECRET")}
	u, err := url.Parse(c.Issuer)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.TrimSpace(c.ClientSecret) == "" || c.ClientID == "" {
		return ZITADELServiceCredential{}, errors.New("ZITADEL service credential is unavailable")
	}
	return c, nil
}

func zitadelOperationalSecrets() []string {
	var secrets []string
	for _, pair := range os.Environ() {
		name, value, ok := strings.Cut(pair, "=")
		if ok && strings.HasPrefix(name, "DENSE_MEM_ZITADEL_") && strings.HasSuffix(name, "_CLIENT_SECRET") && value != "" {
			secrets = append(secrets, value)
		}
	}
	return secrets
}
