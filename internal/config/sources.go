package config

import (
	"os"
	"slices"
	"strings"
)

const configFileKey = "DENSE_MEM_CONFIG_FILE"

type inputs map[string]string

func (in inputs) get(key string) string {
	if value, ok := in[key]; ok {
		return value
	}
	return os.Getenv(key)
}

// SourceReport retains only recognized names and locations, never the input values.
type SourceReport struct {
	YAML, Environment, Overrides, Empty []string
	PostgresMode                        string
	locations                           map[string]position
}

type position struct{ line, column int }

func (r *SourceReport) Origin(field string) (string, int, int) {
	if field == configFileKey {
		return "yaml", 0, 0
	}
	if r != nil {
		if field == "POSTGRES_DSN" && r.PostgresMode == "file" {
			field = "POSTGRES_DSN_FILE"
		}
		if field == "POSTGRES_DSN" && r.PostgresMode == "components" {
			return "components", 0, 0
		}
		if p, ok := r.locations[field]; ok {
			return "yaml", p.line, p.column
		}
	}
	if _, ok := os.LookupEnv(field); !ok {
		return "unset", 0, 0
	}
	return "environment", 0, 0
}

func loadWithPostgresDSN(postgresDSN string) (Config, error) {
	path := os.Getenv(configFileKey)
	if path == "" {
		return inputs(nil).load(postgresDSN)
	}
	report := &SourceReport{locations: make(map[string]position)}
	in, err := readYAML(path, report.locations)
	if err != nil {
		return Config{Sources: report}, err
	}
	for _, field := range yamlFields {
		key := field.key
		value, supplied := in[key]
		env, present := os.LookupEnv(key)
		switch {
		case supplied:
			report.YAML = append(report.YAML, key)
			if present {
				report.Overrides = append(report.Overrides, key)
			}
		case present:
			report.Environment = append(report.Environment, key)
			value = env
			in[key] = env
		default:
			continue
		}
		if value == "" {
			report.Empty = append(report.Empty, key)
		}
	}
	for _, keys := range [][]string{report.YAML, report.Environment, report.Overrides, report.Empty} {
		slices.Sort(keys)
	}
	switch {
	case postgresDSN != "":
		report.PostgresMode = "operator"
	case in["POSTGRES_DSN"] != "":
		report.PostgresMode = "dsn"
	case in["POSTGRES_DSN_FILE"] != "":
		report.PostgresMode = "file"
	case strings.TrimSpace(in["POSTGRES_HOST"]) != "" || in["POSTGRES_USER"] != "" || in["POSTGRES_PASSWORD"] != "" || in["POSTGRES_DB"] != "":
		report.PostgresMode = "components"
	}
	cfg, err := in.load(postgresDSN)
	cfg.Sources = report
	return cfg, err
}
