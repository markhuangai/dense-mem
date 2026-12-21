package main

import (
	"encoding/json"
	"testing"

	"github.com/markhuangai/dense-mem/internal/evalharness"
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
	// Fixtures never require the privileged control preflight.
	manifest.Mode, manifest.Phase = "fixtures", "answers"
	network := runtimeNetwork{Labels: map[string]string{"io.dense-mem.eval.run": manifest.RunID}}
	target, err := verifyRuntimeTargets(manifest, get, server, postgres, network, func(string) (runtimeVolume, error) {
		t.Fatal("fixture runtime attempted a hop-specific volume inspect")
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
