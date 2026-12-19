package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
)

type runtimeEndpoint struct {
	NetworkID, EndpointID, IPAddress string
	Aliases                          []string
}

type runtimeNetwork struct {
	ID, Name   string
	Labels     map[string]string
	Containers map[string]struct{ Name, EndpointID, IPv4Address string }
}

type runtimeVolume struct {
	Name, Driver, Mountpoint, Scope string
	Labels, Options                 map[string]string
}

type runtimeMount struct {
	Type, Source, Destination, Name, Driver string
	RW                                      bool
}

type runtimeContainer struct {
	ID         string
	Path       string
	Args       []string
	HostConfig struct{ ExtraHosts, DNS, Links []string }
	Mounts     []runtimeMount
	Config     struct {
		Env    []string
		Image  string
		Labels map[string]string
	}
	State           struct{ Running bool }
	NetworkSettings struct {
		Ports    map[string][]struct{ HostIP, HostPort string }
		Networks map[string]*runtimeEndpoint
	}
}

func verifyRuntime(ctx context.Context, manifest evalharness.Manifest) (*verifiedHopControl, error) {
	prefix := "densemem-eval-" + manifest.RunID
	containers := make([]runtimeContainer, 2)
	for index, kind := range []string{"server", "postgres"} {
		body, err := exec.CommandContext(ctx, "docker", "container", "inspect", "--format", "{{json .}}", prefix+"-"+kind).Output()
		if err != nil || json.Unmarshal(body, &containers[index]) != nil {
			return nil, errors.New("runner container identity cannot be verified")
		}
	}
	body, err := exec.CommandContext(ctx, "docker", "network", "inspect", "--format", "{{json .}}", prefix+"-network").Output()
	var network runtimeNetwork
	if err != nil || json.Unmarshal(body, &network) != nil || network.Labels["io.dense-mem.eval.run"] != manifest.RunID {
		return nil, errors.New("runner network ownership cannot be verified")
	}
	if manifest.Phase == "retrieval" {
		profile, _, _ := strings.Cut(manifest.Pass, "-")
		var binding, expansion string
		for _, v := range containers[0].Config.Env {
			if strings.HasPrefix(v, "DENSE_MEM_EVAL_RECALL_RUN=") {
				binding = strings.TrimPrefix(v, "DENSE_MEM_EVAL_RECALL_RUN=")
			}
			if strings.HasPrefix(v, "RECALL_EXPANSION_ENABLED=") {
				expansion = strings.TrimPrefix(v, "RECALL_EXPANSION_ENABLED=")
			}
		}
		if profile == "default" {
			if binding != "" || (expansion != "" && expansion != "false") {
				return nil, errors.New("shipping default overridden")
			}
		} else if binding != manifest.RunID || expansion != strconv.FormatBool(recallcontract.EvaluationProfile(profile).Expansion()) {
			return nil, errors.New("retrieval pass runtime differs from manifest")
		}
	}
	fixture := manifest.RecallTrial == "split" && manifest.Mode == "fixtures"
	if strings.Contains(manifest.Pass, "-fixed-") || fixture {
		var provider runtimeContainer
		body, err := exec.CommandContext(ctx, "docker", "container", "inspect", "--format", "{{json .}}", prefix+"-provider").Output()
		if err != nil || json.Unmarshal(body, &provider) != nil || !provider.State.Running || provider.Config.Labels["io.dense-mem.eval.run"] != manifest.RunID || provider.NetworkSettings.Networks[prefix+"-network"] == nil || provider.Config.Image != "node:24-bookworm-slim" {
			return nil, errors.New("unverified owned evaluation provider")
		}
		if fixture {
			ports := provider.NetworkSettings.Ports["8787/tcp"]
			if len(ports) != 1 || ports[0].HostIP != "127.0.0.1" || ports[0].HostPort == "" ||
				os.Getenv("DENSE_MEM_EVAL_VERIFIER_URL") != "http://127.0.0.1:"+ports[0].HostPort+"/v1" {
				return nil, errors.New("unverified synthetic reader endpoint")
			}
		}
	}
	return verifyRuntimeTargets(manifest, os.Getenv, containers[0], containers[1], network, func(name string) (runtimeVolume, error) {
		var volume runtimeVolume
		body, err := exec.CommandContext(ctx, "docker", "volume", "inspect", "--format", "{{json .}}", name).Output()
		if err != nil {
			return volume, err
		}
		err = json.Unmarshal(body, &volume)
		return volume, err
	})
}

// Nothing can use the private control token until the ordinary data-job,
// manifest binding, endpoint, image and network checks have all succeeded.
func verifyRuntimeTargets(m evalharness.Manifest, setting func(string) string, server, postgres runtimeContainer, network runtimeNetwork,
	inspectVolume func(string) (runtimeVolume, error)) (*verifiedHopControl, error) {
	if network.Labels["io.dense-mem.eval.run"] != m.RunID {
		return nil, errors.New("runner network ownership cannot be verified")
	}
	if err := validateRuntime(m, setting, server, postgres); err != nil {
		return nil, err
	}
	if m.Operation != "run" || (m.RecallTrial != "hop" && m.RecallTrial != rerankwire.Trial) {
		return nil, nil
	}
	volume, err := inspectVolume("densemem-eval-" + m.RunID + "-postgres")
	if err != nil {
		return nil, errors.New("owned runner database volume could not be verified")
	}
	return bindHopControl(m, setting, server, postgres, network, volume)
}

func validateRuntime(manifest evalharness.Manifest, setting func(string) string, server, postgres runtimeContainer) error {
	if manifest.RunID != manifest.DatasetRunID() || setting("EVAL_SERVER_CONTAINER") != "densemem-eval-"+manifest.RunID+"-server" {
		return errors.New("runtime does not belong to this dataset job")
	}
	for _, container := range []runtimeContainer{server, postgres} {
		if !container.State.Running || container.Config.Labels["io.dense-mem.eval.run"] != manifest.RunID || container.NetworkSettings.Networks["densemem-eval-"+manifest.RunID+"-network"] == nil {
			return errors.New("runtime container ownership differs from this dataset job")
		}
	}
	if server.Config.Image != manifest.Image || postgres.Config.Image != manifest.PostgresRuntimeImage() {
		return errors.New("runtime images differ from the workflow manifest")
	}
	if manifest.RecallTrial != rerankwire.Trial && manifest.RerankBinding != (rerankwire.JobBinding{}) {
		return errors.New("unexpected rerank runtime binding")
	}
	if manifest.RecallTrial != "" {
		if err := validateSplitRuntime(manifest, setting, server); err != nil {
			return err
		}
	}
	port := func(container runtimeContainer, internal string) string {
		bindings := container.NetworkSettings.Ports[internal+"/tcp"]
		if len(bindings) != 1 || bindings[0].HostIP != "127.0.0.1" || bindings[0].HostPort == "" {
			return ""
		}
		return bindings[0].HostPort
	}
	for _, endpoint := range []struct{ Name, Port string }{{"EVAL_MCP_URL", "8080"}, {"EVAL_CONTROL_URL", "8090"}} {
		bound := port(server, endpoint.Port)
		if bound == "" || setting(endpoint.Name) != "http://127.0.0.1:"+bound {
			return errors.New("runtime endpoint differs from its owned loopback port")
		}
	}
	bound := port(postgres, "5432")
	database, err := url.Parse(setting("EVAL_DATABASE_URL"))
	if err != nil || bound == "" || database.Scheme != "postgres" || database.Host != "127.0.0.1:"+bound || database.Path != "/densemem" || database.RawQuery != "sslmode=disable" || database.Fragment != "" || database.User == nil || database.User.Username() != "densemem" {
		return errors.New("database endpoint differs from the owned runner database")
	}
	password, _ := database.User.Password()
	if password == "" || password != setting("EVAL_DATABASE_PASSWORD") || strings.ContainsAny(password, "\r\n") {
		return errors.New("database credential differs from this dataset job")
	}
	return nil
}

func validateSplitRuntime(m evalharness.Manifest, setting func(string) string, server runtimeContainer) error {
	want := map[string]string{
		"DENSE_MEM_EVAL_RECALL_RUN": m.RunID, "RECALL_EXPANSION_ENABLED": "false",
		"AI_VERIFIER_MODEL": m.Model, "AI_API_EMBEDDING_MODEL": m.EmbeddingModel,
		"AI_API_EMBEDDING_DIMENSIONS": strconv.Itoa(m.EmbeddingDimensions),
		"AI_VERIFIER_API_URL":         setting("DENSE_MEM_EVAL_VERIFIER_URL"), "AI_API_URL": setting("DENSE_MEM_EVAL_EMBED_URL"),
		"LOG_LEVEL": "debug",
	}
	if m.Mode == "fixtures" {
		want["AI_VERIFIER_API_URL"], want["AI_API_URL"] = "http://fixture-provider:8787/v1", "http://fixture-provider:8787/v1"
	}
	protected := m.RecallTrial == "hop" || m.RecallTrial == rerankwire.Trial
	if m.RecallTrial != rerankwire.Trial && m.RerankBinding != (rerankwire.JobBinding{}) {
		return errors.New("unexpected rerank runtime binding")
	}
	if protected {
		strategy, ok := recallcontract.TrialStrategy(m.RecallTrial, m.ReaderPolicy)
		if !ok || m.Strategy != strategy {
			return errors.New("invalid live hop strategy")
		}
		want["AI_REMEMBER_MODEL"] = m.Model
		if m.RecallTrial == rerankwire.Trial {
			if m.Mode != "live" || !m.RerankBinding.ValidFor(m.WorkflowRunID, m.SourceRevision) {
				return errors.New("invalid rerank native job")
			}
			want["AI_DECISION_PROVIDER"] = rerankwire.DecisionProvider
			want["AI_DECISION_API_URL"] = rerankwire.DecisionEndpoint
			want["AI_DECISION_MODEL"] = rerankwire.DecisionModel
			want["AI_DECISION_MAX_INPUT_TOKENS"] = strconv.Itoa(rerankwire.DecisionInputTokens)
			want["AI_DECISION_MAX_QUESTION_INPUT_TOKENS"] = strconv.Itoa(rerankwire.DecisionQuestionTokens)
			want["AI_DECISION_TIMEOUT_SECONDS"] = strconv.Itoa(rerankwire.DecisionTimeoutSeconds)
			want["AI_DECISION_MAX_CONCURRENCY"] = strconv.Itoa(rerankwire.DecisionConcurrency)
			var credentials int
			for _, pair := range server.Config.Env {
				key, value, _ := strings.Cut(pair, "=")
				switch key {
				case "AI_DECISION_API_KEY":
					sum := sha256.Sum256([]byte(value))
					if value == "" || hex.EncodeToString(sum[:]) != setting("EVAL_DECISION_KEY_SHA256") {
						return errors.New("bound Decision credential differs from the scoring step")
					}
					credentials++
				case "AI_DECISION_API_KEY_FILE", "AI_DECISION_LONG_CONTEXT_ENABLED", "AI_DECISION_AUTH_MODE":
					return errors.New("unexpected Decision configuration override")
				}
				switch strings.ToUpper(key) {
				case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY":
					if value != "" {
						return errors.New("unexpected proxy on the bound Decision runtime")
					}
				}
			}
			if credentials != 1 {
				return errors.New("missing or duplicate dedicated Decision credential")
			}
		} else {
			want["AI_DECISION_PROVIDER"] = "disabled"
		}
		if strategy == "generation_hop" || m.RecallTrial == rerankwire.Trial {
			want["AI_VERIFIER_MAX_INPUT_TOKENS"] = strconv.Itoa(config.HopEvaluationInputTokens)
			want["AI_VERIFIER_MAX_OUTPUT_TOKENS"] = strconv.Itoa(config.HopEvaluationOutputTokens)
			want["AI_VERIFIER_TOKENIZER"] = config.HopEvaluationTokenizer
			want["AI_VERIFIER_DISABLE_TEMPERATURE"] = "true"
		}
	}
	required := make(map[string]bool, len(want))
	for key := range want {
		required[key] = true
	}
	for _, pair := range server.Config.Env {
		k, v, _ := strings.Cut(pair, "=")
		if expected, bound := want[k]; bound {
			if v == "" || v != expected {
				return errors.New("split server configuration differs: " + k)
			}
			delete(want, k)
		} else if required[k] {
			return errors.New("duplicate bound server setting")
		}
	}
	if len(want) != 0 {
		return errors.New("missing split server configuration")
	}
	profile := filepath.Join(filepath.Dir(m.OutputDir), "profile.json")
	expected := recallcontract.SplitBinding{RunID: m.RunID, Trial: m.RecallTrial, Strategy: m.Strategy, ReaderPolicy: m.ReaderPolicy, ManifestHash: m.ManifestHash}
	if protected {
		expected.RerankBinding = m.RerankBinding
		expected.HopPreviewBinding = recallcontract.HopPreviewBinding{Dataset: m.Dataset, PR: m.PR, Source: m.SourceRevision,
			Base: m.BaseRevision, Image: m.Image, Registry: m.RegistryHash, SeedVersion: m.SeedVersion, SeedImage: m.SeedImage,
			Mapping: m.HopMappingHash, Canonical: m.HopCanonicalHash}
	}
	found := false
	for _, mount := range server.Mounts {
		if mount.Destination != "/run/dense-mem-recall.json" {
			continue
		}
		if found || mount.Type != "bind" || mount.Source != profile || mount.RW {
			return errors.New("split job binding is not the owned read-only mount")
		}
		data, err := os.ReadFile(profile)
		var binding recallcontract.SplitBinding
		if err != nil || jsonstrict.Decode(bytes.NewReader(data), &binding, 4096) != nil || binding != expected {
			return errors.New("split server binding differs from the job manifest")
		}
		if protected {
			sum := sha256.Sum256(data)
			key := "DENSE_MEM_EVAL_BINDING_SHA256="
			matches := 0
			for _, env := range server.Config.Env {
				if strings.HasPrefix(env, key) {
					if env != key+hex.EncodeToString(sum[:]) {
						return errors.New("hop binding digest differs from started server")
					}
					matches++
				}
			}
			if matches != 1 {
				return errors.New("missing or duplicate hop binding digest")
			}
		}
		found = true
	}
	if found {
		return nil
	}
	return errors.New("missing split server binding")
}
