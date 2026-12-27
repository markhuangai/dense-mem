package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const fixtureMarker = "synthetic@private/marker"

func TestYAMLCommandChild(t *testing.T) {
	command := os.Getenv("YAML_TEST_COMMAND")
	if command == "" {
		return
	}
	os.Args = os.Args[:1]
	if command != "serve" {
		os.Args = append(os.Args, command)
	}
	main()
}

func runYAMLCommand(t *testing.T, command, body string, env ...string) (string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private-config.yaml")
	if body != "" {
		if err := os.WriteFile(path, []byte("version: 2\n"+body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestYAMLCommandChild$")
	child.Env = append([]string{"YAML_TEST_COMMAND=" + command, "DENSE_MEM_CONFIG_FILE=" + path,
		"POSTGRES_DSN=postgres://operator:synthetic%40private%2Fmarker@127.0.0.1:1/data?sslmode=disable&connect_timeout=1",
		"AI_VERIFIER_MAX_CONCURRENCY=5"}, env...)
	// go test gives instrumented children a private counter directory. Without
	// it, os.Exit also emits a coverage warning on the command's JSON stderr.
	if dir := os.Getenv("GOCOVERDIR"); testing.CoverMode() != "" && dir != "" {
		child.Env = append(child.Env, "GOCOVERDIR="+dir)
	}
	var stdout, stderr bytes.Buffer
	child.Stdout, child.Stderr = &stdout, &stderr
	if err := child.Run(); err == nil || ctx.Err() != nil || child.ProcessState == nil || child.ProcessState.ExitCode() != 1 {
		t.Fatal("expected bounded startup failure")
	}
	for _, marker := range []string{fixtureMarker, url.QueryEscape(fixtureMarker), base64.StdEncoding.EncodeToString([]byte(fixtureMarker)), path, "private-config.yaml"} {
		if strings.Contains(stdout.String()+stderr.String(), marker) {
			t.Fatal("startup disclosed a private value")
		}
	}
	return stdout.String(), stderr.String()
}

func TestYAMLCommandRejectsBeforeDatabase(t *testing.T) {
	for _, command := range []string{"serve", "private-memory-preflight", "private-memory-migrate", "migration-control-retirement"} {
		t.Run(command, func(t *testing.T) {
			for _, tc := range []struct{ body, field string }{
				{"", "DENSE_MEM_CONFIG_FILE"},
				{"ai: [" + fixtureMarker, "DENSE_MEM_CONFIG_FILE"},
				{"ai: {" + fixtureMarker + ": true}", "DENSE_MEM_CONFIG_FILE"},
				{"logging: {level: " + fixtureMarker + "}", "LOG_LEVEL"},
				{"logging: {level: fatal}\nai: {verifier: {max_concurrency: 0}}", "AI_VERIFIER_MAX_CONCURRENCY"},
				{"ai: {embedding: {api_key_file: " + fixtureMarker + "}}", "AI_API_KEY_FILE"},
				{"postgres: {dsn: 'postgres://%zz" + fixtureMarker + "'}", "POSTGRES_DSN"},
			} {
				out, stderr := runYAMLCommand(t, command, tc.body, "AI_API_KEY="+fixtureMarker, "AI_API_URL=http://127.0.0.1:1/v1", "AI_API_EMBEDDING_MODEL=test", "AI_API_EMBEDDING_DIMENSIONS=1536", "AI_VERIFIER_MODEL=test", "CONTROL_PORTAL_TOKEN="+fixtureMarker)
				var event map[string]any
				if out != "" || json.Unmarshal([]byte(stderr), &event) != nil || event["msg"] != "config.rejected" || event["level"] != "FATAL" || event["field"] != tc.field || event["source"] != "yaml" || event["command"] != command || event["repair"] == nil || event["reason"] == nil || event["outcome"] != "rejected" {
					t.Fatalf("missing single safe rejection for %s", tc.field)
				}
				if tc.field == "AI_VERIFIER_MAX_CONCURRENCY" && event["line"] != float64(3) {
					t.Fatal("missing winning location")
				}
			}
		})
	}
}

func TestYAMLCommandResolution(t *testing.T) {
	const body = `control: {portal_token: "synthetic@private/marker"}
ai:
  embedding: {api_url: "http://127.0.0.1:1/v1", api_key: "synthetic@private/marker", model: test, dimensions: 1536}
  verifier: {model: test, max_concurrency: 3}
app: {user_portal_base_path: ""}
`
	for _, level := range []string{"TRACE", "INFO", "WARN", "FATAL"} {
		settings := body
		if level != "TRACE" {
			settings += "logging: {level: " + level + "}"
		}
		stdout, stderr := runYAMLCommand(t, "serve", settings, "USER_PORTAL_BASE_PATH=/old")
		if !strings.Contains(stderr, "connect to postgres") || !strings.Contains(stderr, "FATAL") {
			t.Fatal("missing database failure")
		}
		count := 0
		for _, line := range strings.Split(stdout, "\n") {
			var event map[string]any
			if json.Unmarshal([]byte(line), &event) != nil || event["msg"] != "config.resolved" {
				continue
			}
			count++
			if event["log_level"] != level || event["postgres_mode"] != "dsn" || event["verifier_max_concurrency"] != float64(3) || event["yaml_overrides"] != "AI_VERIFIER_MAX_CONCURRENCY,USER_PORTAL_BASE_PATH" || event["empty_keys"] != "USER_PORTAL_BASE_PATH" || event["environment_keys"] != "POSTGRES_DSN" {
				t.Fatal("wrong source report")
			}
		}
		expected := 0
		if level == "TRACE" || level == "INFO" {
			expected = 1
		}
		if count != expected {
			t.Fatalf("wrong number of source reports at %s", level)
		}
	}
	for _, command := range []string{"private-memory-preflight", "private-memory-migrate"} {
		out, stderr := runYAMLCommand(t, command, "logging: {level: info}")
		if out != "" || !strings.Contains(stderr, "FATAL") || strings.Contains(stderr, "config.rejected") {
			t.Fatal("operator command must reach database with clean stdout")
		}
	}
}

func TestYAMLRetiredVariableSource(t *testing.T) {
	out, stderr := runYAMLCommand(t, "serve", "logging: {level: info}", "AI_ASSESSOR_UNTRUSTED_NAME="+fixtureMarker)
	var event map[string]any
	if out != "" || json.Unmarshal([]byte(stderr), &event) != nil || event["source"] != "environment" || event["field"] != "AI_ASSESSOR_*" || strings.Contains(stderr, "UNTRUSTED_NAME") {
		t.Fatal("retired variable needs a bounded environment rejection")
	}
}

func TestYAMLRetirementLevel(t *testing.T) {
	const command = "migration-control-retirement"
	for _, level := range []string{"info", "warn"} {
		out, stderr := runYAMLCommand(t, command, "logging: {level: "+level+"}", "LOG_LEVEL=invalid")
		if !strings.Contains(stderr, "connect to postgres") || !strings.Contains(stderr, "FATAL") || strings.Contains(stderr, "config.rejected") {
			t.Fatal("retirement must reach the database without server-only settings")
		}
		count := 0
		for _, line := range strings.Split(out, "\n") {
			var event map[string]any
			if json.Unmarshal([]byte(line), &event) == nil && event["msg"] == "config.resolved" {
				count++
				if event["command"] != command || event["log_level"] != "INFO" || event["yaml_overrides"] != "LOG_LEVEL" {
					t.Fatal("retirement ignored resolved severity")
				}
			}
		}
		if (level == "info" && count != 1) || (level == "warn" && count != 0) {
			t.Fatal("retirement source event filtering failed")
		}
	}
}
