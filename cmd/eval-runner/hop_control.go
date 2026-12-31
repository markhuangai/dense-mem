package main

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
)

const recallControlKey = "RECALL_MULTI_HOP_ENABLED"

type verifiedHopControl struct {
	origin, token string
	expected      bool
}

func needsHopControl(m evalharness.Manifest) bool {
	return m.Operation == "run" && m.Mode == "live" && m.Phase == "answers"
}

// Before an administrative write, bind the application's DB to the same disposable Postgres container as the runner.
func bindHopControl(m evalharness.Manifest, setting func(string) string, app, pg runtimeContainer, network runtimeNetwork, volume runtimeVolume) (*verifiedHopControl, error) {
	refused := errors.New("hop control target or disposable database could not be verified")
	// Docker resolves these Path/Args when creating the actual container.
	// The pinned image name alone doesn't attest its working startup command:
	// require the production Dockerfile command and the workflow's scoring DB command.
	entry := "seed-postgres-entrypoint.sh"
	if app.Path != "/app/docker-entrypoint.sh" || !slices.Equal(app.Args, []string{"/app/server"}) ||
		pg.Path != entry || !slices.Equal(pg.Args, []string{"postgres", "-c", "max_connections=100"}) {
		return nil, refused
	}
	prefix := "densemem-eval-" + m.RunID
	if network.Name != prefix+"-network" || network.ID == "" || len(network.Containers) != 2 || app.ID == pg.ID ||
		len(app.HostConfig.ExtraHosts)+len(app.HostConfig.Links)+len(app.HostConfig.DNS) != 0 {
		return nil, refused
	}
	for role, c := range map[string]runtimeContainer{"server": app, "postgres": pg} {
		member, ok := network.Containers[c.ID]
		ep := c.NetworkSettings.Networks[network.Name]
		addr, err := netip.ParsePrefix(member.IPv4Address)
		if !ok || c.ID == "" || member.Name != prefix+"-"+role || len(c.NetworkSettings.Networks) != 1 || ep == nil ||
			ep.NetworkID != network.ID || ep.EndpointID == "" || ep.EndpointID != member.EndpointID || err != nil || !addr.Addr().Is4() ||
			ep.IPAddress != addr.Addr().String() || slices.Contains(ep.Aliases, "postgres") != (role == "postgres") {
			return nil, refused
		}
	}
	if len(pg.Mounts) != 1 || len(app.Mounts) != 0 {
		return nil, refused
	}
	// The launcher's default local volume is labeled with this job. Verify
	// what the DB actually mounted; the expected name alone is not ownership.
	mount := pg.Mounts[0]
	if volume.Name != prefix+"-postgres" || volume.Labels["io.dense-mem.eval.run"] != m.RunID ||
		volume.Driver != "local" || volume.Scope != "local" || len(volume.Options) != 0 || !filepath.IsAbs(volume.Mountpoint) ||
		mount.Type != "volume" || mount.Driver != volume.Driver || mount.Name != volume.Name || mount.Source != volume.Mountpoint ||
		mount.Destination != "/var/lib/postgresql" || !mount.RW {
		return nil, refused
	}
	token := setting("EVAL_CONTROL_TOKEN")
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(decoded) != 32 || base64.RawURLEncoding.EncodeToString(decoded) != token {
		return nil, refused
	}
	password := setting("EVAL_DATABASE_PASSWORD")
	common := func() map[string]string {
		return map[string]string{"POSTGRES_USER": "densemem", "POSTGRES_DB": "densemem", "POSTGRES_PASSWORD": password}
	}
	required := common()
	policy := app.Config.Labels["io.dense-mem.heading-policy"]
	if policy != m.HeadingPolicy || (m.BoundSource && (policy == "" || m.SourceRevision != setting("EVAL_IMAGE_REVISION"))) {
		return nil, refused
	}
	if policy != "" {
		revision := app.Config.Labels["org.opencontainers.image.revision"]
		head := app.Config.Labels["io.dense-mem.preview.head"]
		runtimePassword := setting("EVAL_RUNTIME_PASSWORD")
		decoded, err := base64.RawURLEncoding.Strict().DecodeString(runtimePassword)
		if policy != "remember.heading.v1" || revision == "" || revision != setting("EVAL_IMAGE_REVISION") || (head != "" && head != revision) {
			return nil, refused
		}
		{
			if err != nil || len(decoded) != 32 || runtimePassword == password {
				return nil, refused
			}
			required["POSTGRES_USER"] = "eval_runtime"
			required["POSTGRES_PASSWORD"] = runtimePassword
		}
	}
	if m.Operation == "prepare-topics" {
		workers := m.TopicWorkers
		if m.Dataset != "hotpotqa" {
			workers /= 4
		}
		required["DENSE_MEM_EVAL_TOPIC_RUN"] = m.RunID
		required["AI_VERIFIER_MAX_CONCURRENCY"] = strconv.Itoa(workers)
		required["AI_API_EMBEDDING_MAX_CONCURRENCY"] = "2"
	}
	if m.DecisionProvider == "absent" || m.Operation == "prepare-topics" {
		for _, entry := range app.Config.Env {
			if strings.HasPrefix(entry, "AI_DECISION_") {
				return nil, refused
			}
		}
	} else if m.DecisionProvider == "configured" || m.DecisionProvider == "default" {
		required["AI_DECISION_PROVIDER"] = "openai"
		required["AI_DECISION_MODEL"] = "gpt-6-luna"
		required["AI_DECISION_API_URL"] = "https://api.openai.com/v1"
	}
	required["POSTGRES_HOST"], required["POSTGRES_PORT"], required["POSTGRES_SSLMODE"] = "postgres", "5432", "disable"
	required["CONTROL_PORTAL_TOKEN"], required["CONTROL_HTTP_ADDR"] = token, ":8090"
	if !exactBoundSettings(app.Config.Env, required) || !exactBoundSettings(pg.Config.Env, common()) {
		return nil, refused
	}
	for _, entry := range app.Config.Env {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "DENSE_MEM_CONFIG_FILE", "POSTGRES_DSN", "POSTGRES_DSN_FILE", "POSTGRES_READ_DSN":
			return nil, refused
		}
		// A pgx service file may supply alternate connection parameters.
		if strings.HasPrefix(name, "PG") {
			return nil, refused
		}
	}
	port := app.NetworkSettings.Ports["8090/tcp"]
	if len(port) != 1 || port[0].HostIP != "127.0.0.1" {
		return nil, refused
	}
	n, err := strconv.ParseUint(port[0].HostPort, 10, 16)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != port[0].HostPort {
		return nil, refused
	}
	origin := "http://127.0.0.1:" + port[0].HostPort
	if origin != setting("EVAL_CONTROL_URL") {
		return nil, refused
	}
	return &verifiedHopControl{origin: origin, token: token, expected: m.MultiHopEnabled()}, nil
}

func exactBoundSettings(env []string, want map[string]string) bool {
	seen := make(map[string]bool, len(want))
	for _, entry := range env {
		key, value, has := strings.Cut(entry, "=")
		if bound, ok := want[key]; ok {
			if seen[key] || !has || value == "" || value != bound {
				return false
			}
			seen[key] = true
		}
	}
	return len(seen) == len(want)
}

func prepareHopControl(ctx context.Context, command string, m evalharness.Manifest, target *verifiedHopControl) error {
	if command != "run" || !needsHopControl(m) {
		return nil
	}
	if target == nil {
		return errors.New("verified hop control target is missing")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// Only direct, fixed loopback requests. Do not inherit proxy settings, follow
	// redirects, or reuse a connection that might transparently retry the GET.
	tr := &http.Transport{DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 8192}
	client := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer tr.CloseIdleConnections()
	value := strconv.FormatBool(target.expected)
	for _, method := range []string{http.MethodPatch, http.MethodGet} {
		var body io.Reader
		if method == http.MethodPatch {
			body = strings.NewReader(`{"items":[{"key":"` + recallControlKey + `","value":"` + value + `"}]}`)
		}
		req, err := http.NewRequestWithContext(ctx, method, target.origin+"/control/api/config/recall", body)
		if err != nil {
			return errors.New("invalid verified hop control origin")
		}
		req.Header.Set("Authorization", "Bearer "+target.token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errors.New("hop control request failed")
		}
		ok := resp.StatusCode == http.StatusOK && verifyRecallProjection(resp.Body, target.expected)
		_ = resp.Body.Close()
		if !ok {
			return errors.New("hop control " + method + " did not confirm the expected committed setting (HTTP " + strconv.Itoa(resp.StatusCode) + ")")
		}
	}
	return nil
}

// Decode exact wire keys: absent, null, wrongly typed, duplicated and
// noncanonical values cannot masquerade as a healthy false read-back.
func verifyRecallProjection(r io.Reader, expected bool) bool {
	var envelope map[string]any
	if jsonstrict.Decode(r, &envelope, 8192) != nil || len(envelope) != 1 {
		return false
	}
	data, _ := envelope["data"].(map[string]any)
	effective, _ := data["effective"].(map[string]any)
	actual, has := effective["multi_hop_enabled"].(bool)
	invalid, marked := data["invalid_stored_value"].(bool)
	items, _ := data["items"].([]any)
	if len(data) != 4 || len(effective) != 1 || !has || actual != expected || !marked || invalid ||
		!validRecallControlTime(data["update_time"], true) || len(items) != 1 {
		return false
	}
	item, _ := items[0].(map[string]any)
	value := strconv.FormatBool(expected)
	return len(item) == 4 && validRecallControlTime(item["updated_at"], false) && item["key"] == recallControlKey &&
		item["value"] == value && item["effective_value"] == value
}

// The item time uses time.Time JSON (including valid numeric offsets). The
// revision uses UTC and can retain the fixed-six-digit SQL migration format
// from 20261013010000 when an otherwise valid write is a no-op.
func validRecallControlTime(v any, revision bool) bool {
	value, ok := v.(string)
	if !ok || (revision && !strings.HasSuffix(value, "Z")) {
		return false
	}
	timestamp, err := time.Parse(time.RFC3339Nano, value)
	if err != nil || timestamp.IsZero() {
		return false
	}
	// Parse can fall back to permissive forms such as +24:00. Check that
	// the real time serializer accepts the timestamp before matching formats.
	canonical, err := timestamp.MarshalText()
	if err != nil {
		return false
	}
	const legacyRevisionLayout = "2006-01-02T15:04:05.000000Z"
	return value == string(canonical) || (revision && value == timestamp.UTC().Format(legacyRevisionLayout))
}
