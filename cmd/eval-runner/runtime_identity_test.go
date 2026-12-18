package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/markhuangai/dense-mem/internal/evalharness"
	rc "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/stretchr/testify/require"
)

func TestRuntimeEndpointsMustBelongToThisJobsProductionContainers(t *testing.T) {
	manifest := evalharness.Manifest{RunID: "42-hotpotqa", WorkflowRunID: "42", Dataset: "hotpotqa", Image: "pinned-production-image"}
	decode := func(image string) runtimeContainer {
		var container runtimeContainer
		require.NoError(t, json.Unmarshal([]byte(`{"Config":{"Image":"`+image+`","Labels":{"io.dense-mem.eval.run":"`+manifest.RunID+`"}},"State":{"Running":true},"NetworkSettings":{"Ports":{"8080/tcp":[{"HostIP":"127.0.0.1","HostPort":"10080"}],"8090/tcp":[{"HostIP":"127.0.0.1","HostPort":"10090"}],"5432/tcp":[{"HostIP":"127.0.0.1","HostPort":"15432"}]},"Networks":{"densemem-eval-`+manifest.RunID+`-network":{}}}}`), &container))
		return container
	}
	server, postgres := decode(manifest.Image), decode("pgvector/pgvector:0.8.2-pg18-trixie")
	settings := map[string]string{"EVAL_SERVER_CONTAINER": "densemem-eval-42-hotpotqa-server", "EVAL_MCP_URL": "http://127.0.0.1:10080", "EVAL_CONTROL_URL": "http://127.0.0.1:10090", "EVAL_DATABASE_URL": "postgres://densemem:generated@127.0.0.1:15432/densemem?sslmode=disable", "EVAL_DATABASE_PASSWORD": "generated"}
	get := func(key string) string { return settings[key] }
	require.NoError(t, validateRuntime(manifest, get, server, postgres))
	for _, key := range []string{"EVAL_SERVER_CONTAINER", "EVAL_MCP_URL", "EVAL_CONTROL_URL", "EVAL_DATABASE_URL", "EVAL_DATABASE_PASSWORD"} {
		t.Run(key, func(t *testing.T) {
			original := settings[key]
			settings[key] = "arbitrary-prepared-runtime"
			require.Error(t, validateRuntime(manifest, get, server, postgres))
			settings[key] = original
		})
	}
	manifest.Operation, manifest.SeedImage = "run", "pinned-postgres-seed"
	require.ErrorContains(t, validateRuntime(manifest, get, server, postgres), "images")
	postgres = decode(manifest.SeedImage)
	require.NoError(t, validateRuntime(manifest, get, server, postgres))
	// Ordinary scoring neither requires the hop container launch fields nor
	// inspects the database's data volume for the privileged control preflight.
	network := runtimeNetwork{Labels: map[string]string{"io.dense-mem.eval.run": manifest.RunID}}
	target, err := verifyRuntimeTargets(manifest, get, server, postgres, network, func(string) (runtimeVolume, error) {
		t.Fatal("ordinary runtime attempted a hop-specific volume inspect")
		return runtimeVolume{}, nil
	})
	require.NoError(t, err)
	require.Nil(t, target)
	require.ErrorContains(t, validateRuntime(manifest, get, server, decode("another-dataset-seed")), "images")
	server.Config.Labels["io.dense-mem.eval.run"] = "another-job"
	require.ErrorContains(t, validateRuntime(manifest, get, server, postgres), "ownership")
	server = decode("wrong-image")
	require.ErrorContains(t, validateRuntime(manifest, get, server, postgres), "images")
	server = decode(manifest.Image)
	server.NetworkSettings.Ports["8080/tcp"][0].HostIP = "0.0.0.0"
	require.ErrorContains(t, validateRuntime(manifest, get, server, postgres), "loopback")

	for _, condition := range []string{"off", "on"} {
		manifest.Condition = condition
		manifest.RunID = "42-hotpotqa-" + condition
		settings["EVAL_SERVER_CONTAINER"] = "densemem-eval-" + manifest.RunID + "-server"
		server, postgres := decode(manifest.Image), decode(manifest.SeedImage)
		require.NoError(t, validateRuntime(manifest, get, server, postgres))
		server.Config.Labels["io.dense-mem.eval.run"] = "42-hotpotqa"
		require.ErrorContains(t, validateRuntime(manifest, get, server, postgres), "ownership")
	}
}

func TestRecallHopRuntimeBindsReadOnlyScopeAndEffectiveConfiguration(t *testing.T) {
	for _, policy := range []string{"single", "multi_turn"} {
		m, server, bound := syntheticHopRuntime(t, policy)
		setting := func(string) string { return "example" }
		require.NoError(t, validateSplitRuntime(m, setting, server))
		for _, k := range bound {
			bad := server
			bad.Config.Env = append([]string(nil), server.Config.Env...)
			for i, pair := range bad.Config.Env {
				if strings.HasPrefix(pair, k+"=") {
					bad.Config.Env[i] = k + "=wrong"
				}
			}
			require.Error(t, validateSplitRuntime(m, setting, bad))
		}
		bad := server
		bad.Config.Env = append(append([]string(nil), server.Config.Env...), server.Config.Env[len(server.Config.Env)-1])
		require.Error(t, validateSplitRuntime(m, setting, bad))
		bad = server
		bad.Mounts = append(bad.Mounts, bad.Mounts[0])
		require.Error(t, validateSplitRuntime(m, setting, bad))
		bad = server
		bad.Mounts[0].RW = true
		require.Error(t, validateSplitRuntime(m, setting, bad))
		server.Mounts[0].RW = false
		m.HopMappingHash = m.HopCanonicalHash
		require.Error(t, validateSplitRuntime(m, setting, server))
	}
}

// Pure Docker-inspect and immutable binding fixtures, never a live evaluation.
func syntheticHopRuntime(t *testing.T, policy string) (evalharness.Manifest, runtimeContainer, []string) {
	t.Helper()
	dir := t.TempDir()
	m := evalharness.Manifest{Version: 3, Dataset: "hotpotqa", PR: "81", SourceRevision: strings.Repeat("1", 40),
		Image: "preview-image", RegistryHash: strings.Repeat("2", 64), SeedImage: "pinned-seed", Mode: "live",
		OutputDir: filepath.Join(dir, "public"), Model: "dense-mem-testing", EmbeddingModel: "text-embedding-3-small", EmbeddingDimensions: 1536,
		HopMappingHash: strings.Repeat("3", 64), HopCanonicalHash: strings.Repeat("4", 64),
		TrialIdentity: evalharness.TrialIdentity{RecallTrial: "hop", ReaderPolicy: policy, ManifestHash: strings.Repeat("5", 64),
			BaseRevision: strings.Repeat("6", 40), SeedVersion: "20261215T154439000Z-v2.9.6"}}
	m.RunID = "42-hotpotqa-off-" + policy
	m.Strategy, _ = rc.TrialStrategy("hop", policy)
	b := rc.SplitBinding{RunID: m.RunID, Trial: "hop", ReaderPolicy: policy, Strategy: m.Strategy, ManifestHash: m.ManifestHash,
		HopPreviewBinding: rc.HopPreviewBinding{Dataset: m.Dataset, PR: m.PR, Source: m.SourceRevision, Base: m.BaseRevision, Image: m.Image,
			Registry: m.RegistryHash, SeedVersion: m.SeedVersion, SeedImage: m.SeedImage, Mapping: m.HopMappingHash, Canonical: m.HopCanonicalHash}}
	data, err := json.Marshal(b)
	require.NoError(t, err)
	profile := filepath.Join(dir, "profile.json")
	require.NoError(t, os.WriteFile(profile, data, 0600))
	var server runtimeContainer
	require.NoError(t, json.Unmarshal([]byte(`{"Mounts":[{"Type":"bind","Destination":"/run/dense-mem-recall.json","RW":false}]}`), &server))
	server.Mounts[0].Source = profile
	server.Config.Env = []string{"DENSE_MEM_EVAL_RECALL_RUN=" + m.RunID, "RECALL_EXPANSION_ENABLED=false", "LOG_LEVEL=debug", "AI_VERIFIER_MODEL=" + m.Model,
		"AI_API_EMBEDDING_MODEL=" + m.EmbeddingModel, "AI_API_EMBEDDING_DIMENSIONS=1536", "AI_API_URL=example", "AI_VERIFIER_API_URL=example",
		"AI_DECISION_PROVIDER=disabled", "AI_REMEMBER_MODEL=" + m.Model,
		fmt.Sprintf("DENSE_MEM_EVAL_BINDING_SHA256=%x", sha256.Sum256(data))}
	bound := []string{"AI_DECISION_PROVIDER", "AI_REMEMBER_MODEL", "DENSE_MEM_EVAL_BINDING_SHA256"}
	if policy == "single" {
		server.Config.Env = append(server.Config.Env, "AI_VERIFIER_MAX_INPUT_TOKENS=491808", "AI_VERIFIER_MAX_OUTPUT_TOKENS=8192", "AI_VERIFIER_TOKENIZER=o200k_base", "AI_VERIFIER_DISABLE_TEMPERATURE=true")
		bound = append(bound, "AI_VERIFIER_MAX_INPUT_TOKENS", "AI_VERIFIER_MAX_OUTPUT_TOKENS", "AI_VERIFIER_TOKENIZER", "AI_VERIFIER_DISABLE_TEMPERATURE")
	}
	return m, server, bound
}
