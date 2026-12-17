package compose_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestDockerComposeBaseExample_LocalOnly(t *testing.T) {
	text := readExample(t, "docker-compose.base.yml")
	compose := readComposeExample(t, "docker-compose.base.yml")
	server := requireComposeService(t, compose, "server")

	assert.Contains(t, text, "127.0.0.1:${DENSE_MEM_PORT:-8080}:8080")
	assert.Contains(t, text, "127.0.0.1:${CONTROL_PORTAL_PORT:-8090}:8090")
	assert.NotContains(t, text, "\n      HTTP_ADDR:")
	assert.NotContains(t, text, "traefik")
	assert.NotContains(t, compose.Services, "redis")
	assert.NotContains(t, compose.Services, "migrate")
	assert.NotContains(t, compose.Services, removedGraphServiceName())
	assert.NotContains(t, server.Environment, removedGraphEnvKey())
	assert.NotContains(t, server.Environment, "AI_REVIEWER_MODEL")
	assert.Contains(t, server.Environment["AI_VERIFIER_MODEL"], "AI_VERIFIER_MODEL must be set")
	assertSessionModelOverrideEnvironment(t, server.Environment)
}

func TestDockerComposeDemoAllowsImageOverride(t *testing.T) {
	text := readExample(t, "docker-compose.demo.yml")
	compose := readComposeExample(t, "docker-compose.demo.yml")
	demo := requireComposeService(t, compose, "demo")

	assert.Equal(t, "${DENSE_MEM_DEMO_IMAGE:-ghcr.io/markhuangai/dense-mem:demo-latest}", demo.Image)
	assert.Contains(t, text, "DENSE_MEM_DEMO_IMAGE")
	assert.NotContains(t, text, "DENSE_MEM_DEMO_VERSION")
	assert.NotContains(t, text, "DENSE_MEM_DEMO_REPOSITORY")
	assert.NotContains(t, text, "dense-mem:demo\n")
	assertSessionModelOverrideEnvironment(t, demo.Environment)
}

func TestDockerComposeExpertExample_HasOptionalProfiles(t *testing.T) {
	text := readExample(t, "docker-compose.expert.yml")
	compose := readComposeExample(t, "docker-compose.expert.yml")
	server := requireComposeService(t, compose, "server")

	assert.ElementsMatch(t, []string{"traefik"}, requireComposeService(t, compose, "traefik").Profiles)
	assert.ElementsMatch(t, []string{"redis"}, requireComposeService(t, compose, "redis").Profiles)
	assert.NotContains(t, compose.Services, removedGraphServiceName())
	assert.Contains(t, text, "Redis")
	assert.Contains(t, text, "--entrypoints.websecure.http3")
	assert.Contains(t, text, "${TRAEFIK_HTTPS_PORT:-443}:443/udp")
	assert.Contains(t, text, "--providers.file.filename=/etc/traefik/dense-mem.yml")
	assert.Contains(t, text, "http://server:8080")
	assert.NotContains(t, text, "--providers.docker")
	assert.NotContains(t, text, "docker.sock")
	assert.NotContains(t, text, "\n      HTTP_ADDR:")
	assert.NotContains(t, server.Environment, removedGraphEnvKey())
	assert.NotContains(t, server.Environment, "AI_REVIEWER_MODEL")
	assert.Contains(t, server.Environment["AI_VERIFIER_MODEL"], "AI_VERIFIER_MODEL must be set")
	assertSessionModelOverrideEnvironment(t, server.Environment)
	assert.NotContains(t, server.DependsOn, "redis")
}

func TestDockerComposeExpertExample_PreservesUiPathForCustomDomain(t *testing.T) {
	text := strings.ToLower(readExample(t, "docker-compose.expert.yml"))

	assert.Contains(t, text, "rule: \"host(`${dense_mem_domain:-localhost}`)\"")
	assert.Contains(t, text, "url: http://server:8080")
	assert.NotContains(t, text, "stripprefix")
	assert.NotContains(t, text, "replacepath")
}

// TestDockerComposePostgresTuning pins the tunable PostgreSQL server settings
// and shared memory size in every Compose example with a postgres service.
func TestDockerComposePostgresTuning(t *testing.T) {
	expected := []string{
		"postgres",
		"-c", "shared_buffers=${POSTGRES_SHARED_BUFFERS:-256MB}",
		"-c", "effective_cache_size=${POSTGRES_EFFECTIVE_CACHE_SIZE:-1GB}",
		"-c", "work_mem=${POSTGRES_WORK_MEM:-8MB}",
		"-c", "maintenance_work_mem=${POSTGRES_MAINTENANCE_WORK_MEM:-128MB}",
		"-c", "shared_preload_libraries=${POSTGRES_SHARED_PRELOAD_LIBRARIES:-pg_stat_statements}",
	}
	for _, name := range []string{"docker-compose.base.yml", "docker-compose.expert.yml", "docker-compose.demo.yml", "docker-compose.config-v2.yml"} {
		t.Run(name, func(t *testing.T) {
			postgres := requireComposeService(t, readComposeExample(t, name), "postgres")
			var command []string
			require.NoError(t, postgres.Command.Decode(&command))
			assert.Equal(t, expected, command)
			assert.Equal(t, "${POSTGRES_SHM_SIZE:-256mb}", postgres.ShmSize)
		})
	}
}

func removedGraphServiceName() string {
	return "neo" + "4j"
}

func removedGraphEnvKey() string {
	return "NEO" + "4J_URI"
}

func assertSessionModelOverrideEnvironment(t *testing.T, environment map[string]string) {
	t.Helper()
	assert.Equal(t, "${AI_REMEMBER_MODEL:-}", environment["AI_REMEMBER_MODEL"])
	for _, key := range []string{
		"AI_CONFLICT_REVIEW_MODEL",
		"AI_DREAM_GRAPH_MODEL",
		"AI_COMMUNITY_SUMMARY_MODEL",
	} {
		assert.NotContains(t, environment, key)
	}
}

func readExample(t *testing.T, name string) string {
	t.Helper()

	b, err := os.ReadFile(filepath.Join("../../examples", name))
	require.NoError(t, err)
	return string(b)
}

func readComposeExample(t *testing.T, name string) composeExample {
	t.Helper()

	b, err := os.ReadFile(filepath.Join("../../examples", name))
	require.NoError(t, err)
	var out composeExample
	require.NoError(t, yaml.Unmarshal(b, &out))
	return out
}

func requireComposeService(t *testing.T, compose composeExample, name string) composeService {
	t.Helper()

	service, ok := compose.Services[name]
	require.True(t, ok, "compose service %q missing", name)
	return service
}

type composeExample struct {
	Services map[string]composeService `yaml:"services"`
}

type composeService struct {
	Image       string                      `yaml:"image"`
	Command     yaml.Node                   `yaml:"command"`
	ShmSize     string                      `yaml:"shm_size"`
	Profiles    []string                    `yaml:"profiles"`
	Environment map[string]string           `yaml:"environment"`
	DependsOn   map[string]composeDependsOn `yaml:"depends_on"`
}

type composeDependsOn struct {
	Condition string `yaml:"condition"`
}
