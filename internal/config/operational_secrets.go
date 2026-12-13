package config

import (
	"github.com/jackc/pgx/v5/pgconn"
	"strings"
)

// OperationalSecrets supplies the same resolved credentials to server logging and operator diagnostics.
func (cfg Config) OperationalSecrets() ([]string, error) {
	postgresConfig, err := pgconn.ParseConfig(cfg.PostgresDSN)
	if err != nil {
		return nil, &ValidationError{Field: "POSTGRES_DSN", Message: "invalid connection configuration"}
	}
	secrets := []string{
		cfg.PostgresDSN,
		postgresConfig.Password,
		cfg.RedisPassword,
		cfg.AIAPIKey,
		cfg.AIVerifierAPIKey,
		cfg.Decision.APIKey,
		cfg.ControlPortalToken,
		cfg.TelemetryScrapeToken,
	}
	for _, value := range cfg.AIVerifierHeaders {
		secrets = append(secrets, value)
		if parts := strings.Fields(value); len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			secrets = append(secrets, parts[1])
		}
	}
	secrets = append(secrets, zitadelOperationalSecrets()...)
	return append(secrets, cfg.ExportHeaderSecrets()...), nil
}
