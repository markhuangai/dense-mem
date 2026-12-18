package config

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"syscall"

	"go.yaml.in/yaml/v3"
)

const maxConfigBytes = 64 << 10

type yamlField struct{ key, kind string }

var yamlFields = map[string]yamlField{
	"logging.level":                            {"LOG_LEVEL", "string"},
	"app.timezone":                             {"APP_TIMEZONE", "string"},
	"app.user_portal_base_path":                {"USER_PORTAL_BASE_PATH", "string"},
	"control.http_addr":                        {"CONTROL_HTTP_ADDR", "string"},
	"control.portal_token":                     {"CONTROL_PORTAL_TOKEN", "string"},
	"postgres.dsn":                             {"POSTGRES_DSN", "string"},
	"postgres.dsn_file":                        {"POSTGRES_DSN_FILE", "string"},
	"postgres.host":                            {"POSTGRES_HOST", "string"},
	"postgres.port":                            {"POSTGRES_PORT", "integer"},
	"postgres.user":                            {"POSTGRES_USER", "string"},
	"postgres.password":                        {"POSTGRES_PASSWORD", "string"},
	"postgres.db":                              {"POSTGRES_DB", "string"},
	"postgres.sslmode":                         {"POSTGRES_SSLMODE", "string"},
	"postgres.max_open_conns":                  {"POSTGRES_MAX_OPEN_CONNS", "integer"},
	"postgres.max_idle_conns":                  {"POSTGRES_MAX_IDLE_CONNS", "integer"},
	"postgres.advisory_lock_concurrency":       {"POSTGRES_ADVISORY_LOCK_CONCURRENCY", "integer"},
	"postgres.conn_max_lifetime_seconds":       {"POSTGRES_CONN_MAX_LIFETIME_SECONDS", "integer"},
	"postgres.migration_timeout_seconds":       {"POSTGRES_MIGRATION_TIMEOUT_SECONDS", "integer"},
	"postgres.slow_query_threshold_ms":         {"POSTGRES_SLOW_QUERY_THRESHOLD_MS", "integer"},
	"redis.addr":                               {"REDIS_ADDR", "string"},
	"redis.password":                           {"REDIS_PASSWORD", "string"},
	"redis.db":                                 {"REDIS_DB", "integer"},
	"redis.tls_enabled":                        {"REDIS_TLS_ENABLED", "boolean"},
	"coordination.distributed_required":        {"DISTRIBUTED_COORDINATION_REQUIRED", "boolean"},
	"http.max_body_bytes":                      {"HTTP_MAX_BODY_BYTES", "integer"},
	"http.auth_verify_max_concurrency":         {"AUTH_VERIFY_MAX_CONCURRENCY", "integer"},
	"http.rate_limit_per_minute":               {"RATE_LIMIT_PER_MINUTE", "integer"},
	"sse.heartbeat_seconds":                    {"SSE_HEARTBEAT_SECONDS", "integer"},
	"sse.max_duration_seconds":                 {"SSE_MAX_DURATION_SECONDS", "integer"},
	"sse.max_concurrent_streams":               {"SSE_MAX_CONCURRENT_STREAMS", "integer"},
	"ai.embedding.api_url":                     {"AI_API_URL", "string"},
	"ai.embedding.api_key":                     {"AI_API_KEY", "string"},
	"ai.embedding.api_key_file":                {"AI_API_KEY_FILE", "string"},
	"ai.embedding.model":                       {"AI_API_EMBEDDING_MODEL", "string"},
	"ai.embedding.dimensions":                  {"AI_API_EMBEDDING_DIMENSIONS", "integer"},
	"ai.embedding.omit_dimensions":             {"AI_API_EMBEDDING_OMIT_DIMENSIONS", "boolean"},
	"ai.embedding.timeout_seconds":             {"AI_API_EMBEDDING_TIMEOUT_SECONDS", "integer"},
	"ai.embedding.max_concurrency":             {"AI_API_EMBEDDING_MAX_CONCURRENCY", "integer"},
	"ai.embedding.max_batch_items":             {"AI_API_EMBEDDING_MAX_BATCH_ITEMS", "integer"},
	"ai.verifier.api_url":                      {"AI_VERIFIER_API_URL", "string"},
	"ai.verifier.api_key":                      {"AI_VERIFIER_API_KEY", "string"},
	"ai.verifier.api_key_file":                 {"AI_VERIFIER_API_KEY_FILE", "string"},
	"ai.verifier.headers_file":                 {"AI_VERIFIER_HEADERS_FILE", "string"},
	"ai.verifier.model":                        {"AI_VERIFIER_MODEL", "string"},
	"ai.verifier.disable_temperature":          {"AI_VERIFIER_DISABLE_TEMPERATURE", "boolean"},
	"ai.verifier.timeout_seconds":              {"AI_VERIFIER_TIMEOUT_SECONDS", "integer"},
	"ai.verifier.max_concurrency":              {"AI_VERIFIER_MAX_CONCURRENCY", "integer"},
	"ai.verifier.max_input_tokens":             {"AI_VERIFIER_MAX_INPUT_TOKENS", "integer"},
	"ai.verifier.max_output_tokens":            {"AI_VERIFIER_MAX_OUTPUT_TOKENS", "integer"},
	"ai.verifier.max_candidate_context_tokens": {"AI_VERIFIER_MAX_CANDIDATE_CONTEXT_TOKENS", "integer"},
	"ai.verifier.tokenizer":                    {"AI_VERIFIER_TOKENIZER", "string"},
	"ai.remember.model":                        {"AI_REMEMBER_MODEL", "string"},
	"ai.decision.auth_mode":                    {"AI_DECISION_AUTH_MODE", "string"},
	"ai.decision.provider":                     {"AI_DECISION_PROVIDER", "string"},
	"ai.decision.api_url":                      {"AI_DECISION_API_URL", "string"},
	"ai.decision.api_key":                      {"AI_DECISION_API_KEY", "string"},
	"ai.decision.api_key_file":                 {"AI_DECISION_API_KEY_FILE", "string"},
	"ai.decision.model":                        {"AI_DECISION_MODEL", "string"},
	"ai.decision.max_input_tokens":             {"AI_DECISION_MAX_INPUT_TOKENS", "integer"},
	"ai.decision.max_question_input_tokens":    {"AI_DECISION_MAX_QUESTION_INPUT_TOKENS", "integer"},
	"ai.decision.timeout_seconds":              {"AI_DECISION_TIMEOUT_SECONDS", "integer"},
	"ai.decision.max_concurrency":              {"AI_DECISION_MAX_CONCURRENCY", "integer"},
	"ai.decision.long_context_enabled":         {"AI_DECISION_LONG_CONTEXT_ENABLED", "boolean"},
	"session.ingest_enabled":                   {"SESSION_INGEST_ENABLED", "boolean"},
	"recall.multi_hop_enabled":                 {"RECALL_MULTI_HOP_ENABLED", "boolean"},
	"recall.expansion_enabled":                 {"RECALL_EXPANSION_ENABLED", "boolean"},
	"recall.disable_query_embedding":           {"RECALL_DISABLE_QUERY_EMBEDDING", "boolean"},
	"memory.auto_write_confidence_threshold":   {"MEMORY_AUTO_WRITE_CONFIDENCE_THRESHOLD", "number"},
	"telemetry.enabled":                        {"TELEMETRY_ENABLED", "boolean"},
	"telemetry.prometheus_url":                 {"TELEMETRY_PROMETHEUS_URL", "string"},
	"telemetry.prometheus_job":                 {"TELEMETRY_PROMETHEUS_JOB", "string"},
	"telemetry.query_timeout_seconds":          {"TELEMETRY_QUERY_TIMEOUT_SECONDS", "integer"},
	"telemetry.scrape_token":                   {"TELEMETRY_SCRAPE_TOKEN", "string"},
	"otlp.enabled":                             {"OTLP_ENABLED", "boolean"},
	"otlp.trace_endpoint":                      {"OTLP_TRACE_ENDPOINT", "string"},
	"otlp.metric_endpoint":                     {"OTLP_METRIC_ENDPOINT", "string"},
	"otlp.trace_headers_file":                  {"OTLP_TRACE_HEADERS_FILE", "string"},
	"otlp.metric_headers_file":                 {"OTLP_METRIC_HEADERS_FILE", "string"},
	"exports.audit_enabled":                    {"AUDIT_EXPORT_ENABLED", "boolean"},
	"exports.diagnostic_bundle_enabled":        {"DIAGNOSTIC_BUNDLE_ENABLED", "boolean"},
}

func readYAML(path string, locations map[string]position) (inputs, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, yamlError(nil, "mount a readable regular YAML file")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, yamlError(nil, "mount a readable regular YAML file")
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxConfigBytes+1))
	if err != nil {
		return nil, yamlError(nil, "could not read YAML file")
	}
	if len(raw) > maxConfigBytes {
		return nil, yamlError(nil, "limit YAML file to 65536 bytes")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	var doc yaml.Node
	if err := decoder.Decode(&doc); err != nil {
		// Parser messages can include untrusted key names and values.
		failure := yamlError(nil, "provide a valid YAML document")
		_, _ = fmt.Sscanf(err.Error(), "yaml: line %d:", &failure.Line)
		return nil, failure
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, yamlError(&extra, "provide exactly one YAML document")
	}
	values := make(inputs)
	if err := values.readMapping(doc.Content[0], "", locations); err != nil {
		return nil, err
	}
	return values, nil
}

func yamlError(n *yaml.Node, message string) *ValidationError {
	err := &ValidationError{Field: configFileKey, Message: message}
	if n != nil {
		err.Line, err.Column = n.Line, n.Column
	}
	return err
}

func plainNode(n *yaml.Node) bool {
	return n.Anchor == "" && n.Kind != yaml.AliasNode && n.Style&yaml.TaggedStyle == 0
}

func (in inputs) readMapping(node *yaml.Node, prefix string, locations map[string]position) error {
	if node.Kind != yaml.MappingNode || !plainNode(node) {
		return yamlError(node, "expected a mapping without anchors or tags")
	}
	seen := make(map[string]bool)
	for i := 0; i < len(node.Content); i += 2 {
		k, v := node.Content[i], node.Content[i+1]
		if k.Kind != yaml.ScalarNode || !plainNode(k) || k.ShortTag() != "!!str" || strings.Contains(k.Value, ".") {
			return yamlError(k, "use plain nested setting names")
		}
		if seen[k.Value] {
			return yamlError(k, "remove duplicate setting under "+groupName(prefix))
		}
		seen[k.Value] = true
		if !plainNode(v) {
			return yamlError(v, "remove YAML anchors, aliases and explicit tags")
		}
		path := prefix + k.Value
		if path == "version" {
			if v.Kind != yaml.ScalarNode || v.ShortTag() != "!!int" || v.Value != "2" {
				return yamlError(v, "use integer version 2")
			}
			continue
		}
		if field, ok := yamlFields[path]; ok {
			if !field.accepts(v) {
				return yamlError(v, "expected "+field.kind+" for "+path)
			}
			in[field.key] = v.Value
			locations[field.key] = position{k.Line, k.Column}
			continue
		}
		if !knownGroup(path) {
			return yamlError(k, "unknown setting under "+groupName(prefix))
		}
		if err := in.readMapping(v, path+".", locations); err != nil {
			return err
		}
	}
	if prefix == "" && !seen["version"] {
		return yamlError(node, "set version to 2")
	}
	return nil
}

func groupName(prefix string) string {
	if prefix == "" {
		return "root"
	}
	return strings.TrimSuffix(prefix, ".")
}

func knownGroup(path string) bool {
	for name := range yamlFields {
		if strings.HasPrefix(name, path+".") {
			return true
		}
	}
	return false
}

func (field yamlField) accepts(v *yaml.Node) bool {
	if v.Kind != yaml.ScalarNode || strings.IndexByte(v.Value, 0) >= 0 {
		return false
	}
	switch field.kind {
	case "string":
		return v.ShortTag() == "!!str"
	case "boolean":
		return v.ShortTag() == "!!bool" && (v.Value == "true" || v.Value == "false")
	case "integer":
		_, err := strconv.Atoi(v.Value)
		return v.ShortTag() == "!!int" && err == nil
	case "number":
		value, err := strconv.ParseFloat(v.Value, 64)
		return (v.ShortTag() == "!!int" || v.ShortTag() == "!!float") && !strings.ContainsAny(v.Value, "_xX") && err == nil && !math.IsInf(value, 0) && !math.IsNaN(value)
	}
	return false
}
