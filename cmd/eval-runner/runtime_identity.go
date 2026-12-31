package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/markhuangai/dense-mem/internal/evalharness"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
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
	if strings.Contains(manifest.Pass, "-fixed-") {
		var provider runtimeContainer
		body, err := exec.CommandContext(ctx, "docker", "container", "inspect", "--format", "{{json .}}", prefix+"-provider").Output()
		if err != nil || json.Unmarshal(body, &provider) != nil || !provider.State.Running || provider.Config.Labels["io.dense-mem.eval.run"] != manifest.RunID || provider.NetworkSettings.Networks[prefix+"-network"] == nil || provider.Config.Image != "node:24-bookworm-slim" {
			return nil, errors.New("unverified owned evaluation provider")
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
	if !needsHopControl(m) && !(m.HeadingPolicy != "" && (m.Operation == "backfill-headings" || m.Operation == "prepare-topics" || m.Operation == "verify-seed")) {
		return nil, nil
	}
	volume, err := inspectVolume("densemem-eval-" + m.RunID + "-postgres")
	if err != nil {
		return nil, errors.New("owned runner database volume could not be verified")
	}
	return bindHopControl(m, setting, server, postgres, network, volume)
}

func validateRuntime(manifest evalharness.Manifest, setting func(string) string, server, postgres runtimeContainer) error {
	for _, entry := range server.Config.Env {
		if strings.HasPrefix(entry, "DENSE_MEM_EVAL_TOPIC_RUN=") && manifest.Operation != "prepare-topics" {
			return errors.New("unexpected Topic generation pacing outside preparation")
		}
	}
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
