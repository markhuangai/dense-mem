package config

import (
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/markhuangai/dense-mem/internal/observability"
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
	secrets = append(secrets, cfg.ExportHeaderSecrets()...)
	if cfg.Sources != nil {
		for _, secret := range secrets {
			if len(secret) > observability.MaxCredentialSecretBytes {
				return nil, &ValidationError{Field: configFileKey, Message: "limit each resolved credential and the encoded PostgreSQL DSN to 8192 bytes"}
			}
		}
	}
	return secrets, nil
}
